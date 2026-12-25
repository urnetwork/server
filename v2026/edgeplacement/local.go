// The local preference: an arrival of a process that runs on an edge host is
// placed on that host while the balance allows it.
//
// The hosted proxy runs on the edges beside connect and the api. A dial from an
// edge to one of its own lb addresses never leaves the host: the kernel routes
// it over loopback, and the host's lb split DNATs it to one of the host's
// connect blocks. A dial to another edge crosses the LAN or the routers in
// front of the edges, in both directions, for the life of the connection. So a
// process with a `LocalHost` prefers it:
//
//   - The host is preferred while it would take arrivals anyway: it is in the
//     fleet (a fresh load record, not evacuating), it has headroom below the
//     band's upper edge, and its CPU is below the ceiling. Above the band its
//     arrivals are drawn over the fleet by headroom, as every other process's
//     are, so the preference never makes its host a balance source and gives
//     way as a host fills. It gives way over the last `LocalTaper` of the mean
//     below the edge, in proportion to the headroom left: the load table is
//     seconds old, so a host that took all of its arrivals up to the edge and
//     none past it would swing around the edge.
//   - An address is preferred only when a flow from the host to it is safe.
//     The kernel sources such a flow from the address itself, so the address
//     must be on this host's own interfaces, the lb must split the address's
//     flows over the blocks by port (lb.lb_alt_port_hash_sources; by address
//     alone every one of them lands on one block), and connect's per-address
//     limits must exempt it (connect rate_limit.exclude_subnets; they admit 200
//     new connections a minute from one address). Each comes from services.yml
//     or the host, so an address that is not ready is simply not preferred.
//     The interfaces' DNS weights do not matter to a flow that never reaches
//     one, so the preferable addresses are drawn alike, which also spreads the
//     source ports of the flows.
//   - A dial of the local host names fallbacks (connect
//     PlatformPlacementFallback), one other edge's addresses, so a local
//     connect that refuses, stalls or drains costs the dial a moment.
//   - A dial that failed on the local host holds the preference back, for
//     `LocalFailHold` and twice as long each time it fails again, so a local
//     fault that the lists above do not show, such as a limit exempted in
//     services.yml but not yet in the running connect, costs each process one
//     dial per hold. The held process places its arrivals on the other hosts.
//
// The same preference answers the process's dials of the api name (connect
// DialPreference), without the balance rules: they are few, and no load record
// describes the api.
package edgeplacement

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The local host as one read of the model saw it.
type placementLocal struct {
	// in the fleet; nil when it takes no arrivals
	host *placementHost
	// the local host's interfaces with their preferable addresses only, each
	// of weight one
	interfaces []placementInterface
	// every address of the local host in the inventory, preferable or not
	addresses map[netip.Addr]bool
	// why no address is preferred (placementLocalAbsent and the rest), empty
	// when some is
	miss string
}

// Whether a host of the inventory is the one a process's WARP_HOST names,
// either as the inventory name or qualified with the services domain.
func isPlacementHostNamed(host string, warpHost string, domain string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	warpHost = strings.ToLower(strings.TrimSpace(warpHost))
	if host == "" || warpHost == "" {
		return false
	}
	return warpHost == host || (domain != "" && warpHost == host+"."+strings.ToLower(domain))
}

// The local host of a process whose WARP_HOST is localHost, over the fleet and
// the inventory, with the addresses of this host's own interfaces. Nil without
// a localHost. A process on no edge of the inventory has a local host that is
// always absent.
func computePlacementLocal(
	fleet *placementFleet,
	inventory *server.ServicesLbInventory,
	localHost string,
	ownAddresses map[netip.Addr]bool,
) *placementLocal {
	if strings.TrimSpace(localHost) == "" {
		return nil
	}
	local := &placementLocal{
		addresses: map[netip.Addr]bool{},
	}
	for host, interfaces := range inventory.Interfaces {
		if !isPlacementHostNamed(host, localHost, inventory.Domain) {
			continue
		}
		for _, inventoryInterface := range interfaces {
			for _, text := range []string{inventoryInterface.Ipv4, inventoryInterface.Ipv6} {
				if address, err := netip.ParseAddr(strings.TrimSpace(text)); err == nil {
					local.addresses[address.Unmap()] = true
				}
			}
		}
	}
	for _, host := range fleet.hosts {
		if isPlacementHostNamed(host.host, localHost, inventory.Domain) {
			local.host = host
		}
	}
	if local.host == nil {
		local.miss = placementLocalAbsent
		return local
	}
	// the furthest an address got, for the reason when none gets through
	local.miss = placementLocalUnbound
	preferable := func(address netip.Addr) netip.Addr {
		switch {
		case !address.IsValid() || !ownAddresses[address]:
			return netip.Addr{}
		case !inventory.IsPortHashSource(address):
			if local.miss == placementLocalUnbound {
				local.miss = placementLocalUnsplit
			}
			return netip.Addr{}
		case !inventory.IsConnectRateLimitExempt(address):
			local.miss = placementLocalLimited
			return netip.Addr{}
		default:
			return address
		}
	}
	for _, placeable := range local.host.interfaces {
		candidate := placementInterface{
			ipv4:      preferable(placeable.ipv4),
			ipv6:      preferable(placeable.ipv6),
			dnsWeight: 1,
		}
		if candidate.ipv4.IsValid() || candidate.ipv6.IsValid() {
			local.interfaces = append(local.interfaces, candidate)
		}
	}
	if 0 < len(local.interfaces) {
		local.miss = ""
	}
	return local
}

// The share of its process's arrivals the local host takes by the balance
// rules, in [0, 1], and the reason for the rest: headroom below the band's
// upper edge, all of it above the last `taper` of the mean, and a measured CPU
// below maxCpu.
func (self *placementLocal) share(fleet *placementFleet, maxCpu float64, taper float64) (float64, string) {
	headroom := placementHeadroom(fleet, self.host)
	if !(0 < headroom) {
		return 0, placementLocalBand
	}
	if self.host.cpuBusy < 0 || !(self.host.cpuBusy < maxCpu) {
		return 0, placementLocalCpu
	}
	taperHeadroom := taper * fleet.mean * self.host.capacity
	if headroom < taperHeadroom {
		return headroom / taperHeadroom, placementLocalBand
	}
	return 1, ""
}

// The preferable addresses for one dial, at most one per family: among the
// addresses that are not held, or among all of them when every one is, since
// the local hold decides when the host is dialed again.
func (self *placementLocal) chooseAddresses(held func(netip.Addr) bool, random placementRandom) []netip.Addr {
	interfaces := unheldPlacementInterfaces(self.interfaces, held)
	if len(interfaces) == 0 {
		interfaces = self.interfaces
	}
	return choosePlacementAddresses(interfaces, random)
}

// Residents a host can take before it reaches the band's upper edge. Negative
// above it, and never infinite or NaN.
func placementHeadroom(fleet *placementFleet, host *placementHost) float64 {
	headroom := fleet.bandEdge*host.capacity - float64(host.residents)
	if math.IsNaN(headroom) || math.IsInf(headroom, 0) {
		return 0
	}
	return headroom
}

// The fleet without one host's arrivals: its load stays in the mean and the
// band.
func (self *placementFleet) without(host *placementHost) *placementFleet {
	if host == nil {
		return self
	}
	others := *self
	others.hosts = slices.DeleteFunc(slices.Clone(self.hosts), func(h *placementHost) bool {
		return h.host == host.host
	})
	return &others
}

// Holds the local preference back after failed local dials. Owned by the
// placement's stateLock.
type placementLocalHold struct {
	endTime time.Time
	// holds in a row, each twice the one before
	strikes int
}

func (self *placementLocalHold) held(now time.Time) bool {
	return now.Before(self.endTime)
}

// Records a failed local dial, and reports whether it began a hold. A dial that
// fails during a hold began before it and lengthens nothing. A failure
// `LocalFailHoldReset` after the last hold ended starts over at
// `LocalFailHold`.
func (self *placementLocalHold) failed(now time.Time, settings *EdgePlacementSettings) bool {
	if settings.LocalFailHold <= 0 || self.held(now) {
		return false
	}
	if self.endTime.IsZero() || settings.LocalFailHoldReset <= now.Sub(self.endTime) {
		self.strikes = 0
	}
	hold := settings.LocalFailHold
	for range self.strikes {
		if settings.LocalFailHoldMax <= hold {
			break
		}
		hold *= 2
	}
	if 0 < settings.LocalFailHoldMax {
		hold = min(hold, settings.LocalFailHoldMax)
	}
	self.strikes += 1
	self.endTime = now.Add(hold)
	return true
}

// The addresses of this host's own interfaces.
func interfaceAddresses() (map[netip.Addr]bool, error) {
	interfaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	addresses := map[netip.Addr]bool{}
	for _, interfaceAddr := range interfaceAddrs {
		ipNet, ok := interfaceAddr.(*net.IPNet)
		if !ok {
			continue
		}
		if address, ok := netip.AddrFromSlice(ipNet.IP); ok {
			addresses[address.Unmap()] = true
		}
	}
	return addresses, nil
}

// The label of why a local dial did not carry its client.
func placementFailureCause(err error) string {
	var upgradeErr *connect.HTTPUpgradeError
	var certificateVerificationErr *tls.CertificateVerificationError
	var hostnameErr x509.HostnameError
	var unknownAuthorityErr x509.UnknownAuthorityError
	var recordHeaderErr tls.RecordHeaderError
	var alertErr tls.AlertError
	var netErr net.Error
	switch {
	case err == nil:
		return placementCauseOther
	case errors.As(err, &upgradeErr) && upgradeErr.StatusCode == http.StatusTooManyRequests:
		return placementCauseLimited
	case errors.As(err, &upgradeErr) && upgradeErr.StatusCode != 0:
		return placementCauseUpgrade
	case errors.Is(err, syscall.ECONNREFUSED):
		return placementCauseRefused
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return placementCauseNoPort
	case errors.As(err, &certificateVerificationErr),
		errors.As(err, &hostnameErr),
		errors.As(err, &unknownAuthorityErr),
		errors.As(err, &recordHeaderErr),
		errors.As(err, &alertErr):
		return placementCauseTls
	case errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return placementCauseTimeout
	default:
		return placementCauseOther
	}
}
