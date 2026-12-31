package controller

import (
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// An extender is activated from a public address of its own: the address its
// record publishes, which clients dial. A private or reserved address is
// nothing a client could dial, and an address of the operator's own hosts is
// no extender's.

// The answer to an activation from any other address.
const extenderActivateAddressRefusal = "an extender is activated from a public address of its own"

// How long one read of the operator's hosts is reused. A new host is known
// without a deploy.
const extenderActivateHostsTimeout = 5 * time.Minute

// The production rule's one instance, so its read of the operator's hosts is
// shared.
var outsideAddresses = newExtenderActivateAddresses()

// Whether an extender may be activated from addr. A test whose extenders are on
// loopback replaces it (Testing_SetExtenderActivateAddresses).
var extenderActivateAddressAllowed = outsideAddresses.allowed

// Whether addr is a public address that is none of this operator's own: the
// rule of an extender's address, for the other checks a host makes itself.
func IsOutsideAddress(addr netip.Addr) bool {
	return outsideAddresses.allowed(addr)
}

// IsOutsideAddress for a check whose refusal counts against the address. An
// error means that this host's own addresses couldn't be read, which says
// nothing about addr.
func CheckOutsideAddress(addr netip.Addr) (outside bool, err error) {
	return outsideAddresses.check(addr)
}

// Testing_SetOutsideAddressReads replaces what IsOutsideAddress and
// CheckOutsideAddress read: whether an address is this host's own or its site's,
// the operator's hosts, and the clock their reads expire by. Call it while no
// check runs, and call the restore when the test ends.
func Testing_SetOutsideAddressReads(
	ownNetworkAddr func(addr netip.Addr) (bool, error),
	loadInventory func() (*server.ServicesLbInventory, error),
	now func() time.Time,
) (restore func()) {
	previousAddresses := outsideAddresses
	outsideAddresses = &extenderActivateAddresses{
		ownNetworkAddr: ownNetworkAddr,
		loadInventory:  loadInventory,
		now:            now,
	}
	return func() {
		outsideAddresses = previousAddresses
	}
}

// Testing_SetExtenderActivateAddresses replaces the addresses an extender may be
// activated from, for a test whose extenders are on loopback or on
// documentation addresses. Call it while no activation runs, and call the
// restore when the test ends.
func Testing_SetExtenderActivateAddresses(allowed func(addr netip.Addr) bool) (restore func()) {
	previousAllowed := extenderActivateAddressAllowed
	extenderActivateAddressAllowed = allowed
	return func() {
		extenderActivateAddressAllowed = previousAllowed
	}
}

// The addresses extenders are activated from. Safe for concurrent use.
type extenderActivateAddresses struct {
	// whether an address is this host's own or its site's
	ownNetworkAddr func(addr netip.Addr) (bool, error)
	// reads the operator's hosts
	loadInventory func() (*server.ServicesLbInventory, error)
	now           func() time.Time

	stateLock sync.Mutex
	// the last read of the operator's hosts, nil before the first good one
	inventory  *server.ServicesLbInventory
	expireTime time.Time
}

func newExtenderActivateAddresses() *extenderActivateAddresses {
	return &extenderActivateAddresses{
		ownNetworkAddr: server.IsOwnNetworkAddr,
		loadInventory:  loadExtenderActivateInventory,
		now:            server.NowUtc,
	}
}

// Whether addr is allowed, and not while that can't be told.
func (self *extenderActivateAddresses) allowed(addr netip.Addr) bool {
	allowed, err := self.check(addr)
	return err == nil && allowed
}

// Whether addr is allowed. An error means that nothing is known of this host's
// own addresses, so addr may be one of them.
func (self *extenderActivateAddresses) check(addr netip.Addr) (bool, error) {
	addr = addr.Unmap()
	if !server.IsPublicAddr(addr) || server.IsDocumentationAddr(addr) {
		return false, nil
	}
	own, err := self.ownNetworkAddr(addr)
	if err != nil {
		return false, err
	}
	return !own && !self.hosts().IsHostAddr(addr), nil
}

// The operator's hosts, read again once the last read expired. An operator that
// lists none has none, and one whose list can't be read keeps the last one, and
// is read again at the next activation.
func (self *extenderActivateAddresses) hosts() *server.ServicesLbInventory {
	now := self.now()
	inventory, expired := func() (*server.ServicesLbInventory, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.inventory, !now.Before(self.expireTime)
	}()
	if inventory != nil && !expired {
		return inventory
	}

	nextInventory, err := self.loadInventory()
	if err != nil {
		glog.Errorf("[extender]the operator's hosts could not be read, so the last ones are kept. err = %s\n", err)
		if inventory == nil {
			return &server.ServicesLbInventory{}
		}
		return inventory
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.inventory = nextInventory
	self.expireTime = now.Add(extenderActivateHostsTimeout)
	return nextInventory
}

// The hosts of the vault's services.yml, and none where there is no such file.
func loadExtenderActivateInventory() (*server.ServicesLbInventory, error) {
	resource, err := server.Vault.SimpleResource("services.yml")
	if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
		return &server.ServicesLbInventory{}, nil
	}
	if err != nil {
		return nil, err
	}
	servicesYamlBytes, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return server.ParseServicesLbInventory(servicesYamlBytes)
}
