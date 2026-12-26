package controller

// The address an extender is activated from (extender_activate_address.go). The
// public addresses here are of the AS112 service (RFC 7534, RFC 7535), which no
// extender or host of ours has: a documentation address is refused like a
// private one.

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

const testExtenderActivateServicesYaml = `
domain: synthetic.example
versions:
-   lb:
        interfaces:
            alpha-edge-0.synthetic.example:
                eno1:
                    ipv4: 192.175.48.10
                    ipv6: "2620:4f:8000:1::10"
            relay.synthetic.example:
                eno1:
                    transparent: true
                    ipv4: 192.175.48.20
`

// The production rule over a synthetic host: its own network is
// 192.31.196.32/27, and its operator's hosts are those of the services above.
func newTestExtenderActivateAddresses() *extenderActivateAddresses {
	ownNetwork := netip.MustParsePrefix("192.31.196.32/27")
	addresses := newExtenderActivateAddresses()
	addresses.ownNetworkAddr = func(addr netip.Addr) (bool, error) {
		return ownNetwork.Contains(addr), nil
	}
	addresses.loadInventory = func() (*server.ServicesLbInventory, error) {
		return server.ParseServicesLbInventory([]byte(testExtenderActivateServicesYaml))
	}
	return addresses
}

var testExtenderActivateRefusedIps = []string{
	// this host's network
	"192.31.196.40",
	"::ffff:192.31.196.40",
	// the operator's hosts, edge or not
	"192.175.48.10",
	"::ffff:192.175.48.10",
	"192.175.48.20",
	"2620:4f:8000:1::10",
	"2620:4f:8000:1::99",
	// not public
	"127.0.0.1",
	"::1",
	"10.0.0.7",
	"172.16.0.7",
	"192.168.0.7",
	"::ffff:192.168.0.7",
	"100.64.0.7",
	"169.254.0.7",
	"fe80::7",
	"fd00::7",
	"224.0.0.7",
	"ff02::7",
	"0.0.0.7",
	"64:ff9b::c0a8:7",
	"2002:c0a8:7::7",
	// documentation
	"192.0.2.7",
	"198.51.100.7",
	"203.0.113.7",
	"2001:db8::7",
}

var testExtenderActivateAllowedIps = []string{
	"192.31.196.7",
	"192.175.48.11",
	"2620:4f:8000:2::10",
}

func TestExtenderActivateAddresses(t *testing.T) {
	addresses := newTestExtenderActivateAddresses()
	for _, ip := range testExtenderActivateRefusedIps {
		if addresses.allowed(netip.MustParseAddr(ip)) {
			t.Errorf("%s is allowed", ip)
		}
	}
	for _, ip := range testExtenderActivateAllowedIps {
		if !addresses.allowed(netip.MustParseAddr(ip)) {
			t.Errorf("%s is refused", ip)
		}
	}

	addresses.ownNetworkAddr = func(netip.Addr) (bool, error) {
		return false, errors.New("no interfaces")
	}
	for _, ip := range testExtenderActivateAllowedIps {
		addr := netip.MustParseAddr(ip)
		if addresses.allowed(addr) {
			t.Errorf("%s is allowed while this host's own are unknown", ip)
		}
		// which is told apart from a refusal
		if _, err := addresses.check(addr); err == nil {
			t.Errorf("%s is refused while this host's own are unknown, want an error", ip)
		}
	}
	// a private address is refused whatever this host's own are
	allowed, err := addresses.check(netip.MustParseAddr("10.0.0.7"))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, allowed, false)
}

// One read of the hosts is reused until it expires, and a read that fails keeps
// the last one.
func TestExtenderActivateAddressesReadTheHostsAgain(t *testing.T) {
	addresses := newTestExtenderActivateAddresses()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	addresses.now = func() time.Time { return now }
	readCount := 0
	var readErr error
	loadInventory := addresses.loadInventory
	addresses.loadInventory = func() (*server.ServicesLbInventory, error) {
		readCount += 1
		if readErr != nil {
			return nil, readErr
		}
		return loadInventory()
	}
	hostIp := netip.MustParseAddr("192.175.48.10")
	allowedIp := netip.MustParseAddr(testExtenderActivateAllowedIps[0])

	// before the first good read, no host is known, and each call reads
	readErr = errors.New("unreadable")
	for range 2 {
		connect.AssertEqual(t, addresses.allowed(allowedIp), true)
	}
	connect.AssertEqual(t, readCount, 2)

	readErr = nil
	for range 3 {
		connect.AssertEqual(t, addresses.allowed(hostIp), false)
	}
	connect.AssertEqual(t, readCount, 3)

	now = now.Add(extenderActivateHostsTimeout)
	readErr = errors.New("unreadable")
	connect.AssertEqual(t, addresses.allowed(hostIp), false)
	connect.AssertEqual(t, readCount, 4)
	readErr = nil
	connect.AssertEqual(t, addresses.allowed(hostIp), false)
	connect.AssertEqual(t, addresses.allowed(hostIp), false)
	connect.AssertEqual(t, readCount, 5)
}

// An activation from any other address is answered with the one sentence, before
// a probe or a budget. One from a public address is probed, and its refusal
// keeps the probe's own words.
func TestExtenderActivateIsFromAPublicAddressOfItsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderConfig(t, nil)
		restore := Testing_SetExtenderActivateAddresses(newTestExtenderActivateAddresses().allowed)
		defer restore()

		probeCount := 0
		var probeErr error
		service := newExtenderActivateService(DefaultExtenderActivateSettings())
		service.testProbes = func(clientIp netip.Addr, ipVersion int) *extenderActivationProbes {
			probeCount += 1
			return testFakeExtenderProbes(probeErr)(clientIp, ipVersion)
		}
		account := newTestExtenderAccount(ctx)

		for _, ip := range testExtenderActivateRefusedIps {
			host := account.newHost(t, ctx)
			result := testActivateHost(t, ctx, service, host, ip)
			if result.Activated || result.Error != extenderActivateAddressRefusal {
				t.Errorf("%s: activated %t, error %q", ip, result.Activated, result.Error)
			}
			if len(result.ProbeSteps) != 0 || result.RetryAfterSeconds != 0 {
				t.Errorf("%s: %d probe steps, retry after %d s, want neither", ip, len(result.ProbeSteps), result.RetryAfterSeconds)
			}
			connect.AssertEqual(t, testAccountActionAttemptCount(t, ctx, *host.byJwt.ClientId), 0)
		}
		connect.AssertEqual(t, probeCount, 0)

		for _, ip := range testExtenderActivateAllowedIps {
			host := account.newHost(t, ctx)
			if result := testActivateHost(t, ctx, service, host, ip); !result.Activated {
				t.Errorf("%s was refused: %s", ip, result.Error)
			}
			connect.AssertEqual(t, testAccountActionAttemptCount(t, ctx, *host.byJwt.ClientId), 1)
		}
		connect.AssertEqual(t, probeCount, len(testExtenderActivateAllowedIps))

		probeErr = errors.New("synthetic probe error")
		host := account.newHost(t, ctx)
		result := testActivateHost(t, ctx, service, host, testExtenderActivateAllowedIps[0])
		if result.Activated || !strings.Contains(result.Error, probeErr.Error()) || len(result.ProbeSteps) == 0 {
			t.Errorf("a failed probe answered activated %t, %q, %d steps", result.Activated, result.Error, len(result.ProbeSteps))
		}
	})
}
