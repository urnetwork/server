package proxy

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// A placement that offers nothing; the tests compare its identity only.
type testProxyPlatformPlacement struct{}

func (self *testProxyPlatformPlacement) PlatformPlacementTargets(host string) []netip.Addr {
	return nil
}

func (self *testProxyPlatformPlacement) PlatformPlacementFailed(host string, targetIps []netip.Addr) {
}

// The manager's placement reaches every device it opens, and each device hands
// it to its DeviceLocal, whose windows dial the edge it chooses
// (connect/MOVE.md §13). Without one, the windows resolve the platform host.
func TestProxyDevicesCarryTheManagerPlacement(t *testing.T) {
	placement := &testProxyPlatformPlacement{}
	managerSettings := DefaultProxyDeviceManagerSettings()
	managerSettings.PlatformPlacement = placement
	manager := NewProxyDeviceManager(context.Background(), managerSettings)
	defer manager.cancel()

	deviceSettings := manager.proxyDeviceSettings()
	if deviceSettings.PlatformPlacement != connect.PlatformPlacement(placement) {
		t.Fatalf("device placement = %v, want the manager's", deviceSettings.PlatformPlacement)
	}
	deviceSettings.DisableWindowIdentityPersistence = true
	local := newProxyDeviceLocalSettings(context.Background(), &model.ProxyDeviceConfig{}, deviceSettings, false)
	if local.PlatformPlacement != connect.PlatformPlacement(placement) {
		t.Fatalf("DeviceLocal placement = %v, want the manager's", local.PlatformPlacement)
	}

	unplaced := DefaultProxyDeviceSettings()
	unplaced.DisableWindowIdentityPersistence = true
	if local := newProxyDeviceLocalSettings(context.Background(), &model.ProxyDeviceConfig{}, unplaced, false); local.PlatformPlacement != nil {
		t.Fatalf("a device without a placement places its windows with %v", local.PlatformPlacement)
	}
}

// A dial preference of one address that records what it was asked.
type testProxyDialPreference struct {
	stateLock sync.Mutex
	addr      netip.Addr
	hosts     []string
	errs      []error
}

func (self *testProxyDialPreference) PreferredDialAddrs(host string) []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hosts = append(self.hosts, host)
	return []netip.Addr{self.addr}
}

func (self *testProxyDialPreference) PreferredDialEnded(host string, addr netip.Addr, err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.errs = append(self.errs, err)
}

// The manager's dial preference is in the connect settings of the space its
// devices share, above the ipv4 wrapper: a dial of a name reaches the preferred
// address, and the preference is asked and told once.
func TestProxyDevicesCarryTheManagerDialPreference(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	preference := &testProxyDialPreference{addr: netip.MustParseAddr("127.0.0.1")}
	settings := newProxyDeviceConnectSettings(preference)
	conn, err := settings.DialContext(t.Context(), "tcp", net.JoinHostPort("api.space.example", port))
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if conn.RemoteAddr().String() != listener.Addr().String() {
		t.Fatalf("the dial reached %s, want the preferred %s", conn.RemoteAddr(), listener.Addr())
	}
	if !slices.Equal(preference.hosts, []string{"api.space.example"}) || !slices.Equal(preference.errs, []error{nil}) {
		t.Fatalf("the preference was asked for %v and told %v, want once each", preference.hosts, preference.errs)
	}
	if settings := newProxyDeviceConnectSettings(nil); settings.DialPreference != nil {
		t.Fatalf("a manager without a preference has %v", settings.DialPreference)
	}
}
