package proxy

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A hosted device's resolver gives up a silent connection well inside a
// request's dial budget, connect and handshakes together, and the wait for a
// hello under the operator's name leaves most of that for the dial without
// one. Nonpositive settings keep connect's own bounds.
func TestHostedResolverDialEndsInsideARequestsBudget(t *testing.T) {
	settings := DefaultProxyDeviceSettings()
	tunSettings := proxyDeviceTunSettings(settings)
	if tunSettings.DohNamedTlsTimeout != 1500*time.Millisecond || tunSettings.DohDialTlsTimeout != 8*time.Second {
		t.Errorf("a hosted tun's resolver has a named handshake wait of %s and a dial bound of %s, want 1.5s and 8s", tunSettings.DohNamedTlsTimeout, tunSettings.DohDialTlsTimeout)
	}
	// the hello takes the round trip that the connect took; after a wait for
	// one that never came, the dial without the name takes two more, each with
	// the same room
	if named, dial := tunSettings.DohNamedTlsConnectMultiple, tunSettings.DohDialTlsConnectMultiple; named != 1.5 || dial < 1+3*named {
		t.Errorf("over a slow exit a connection has %v times its connect for the named hello and %v in all, want 1.5 and at least 5.5", named, dial)
	}
	// more than one connection fits in the dial budget
	if tunSettings.DialTimeout < 2*tunSettings.DohDialTlsTimeout {
		t.Errorf("a resolver connection may take %s of a dial's %s", tunSettings.DohDialTlsTimeout, tunSettings.DialTimeout)
	}
	if defaults := connect.DefaultDohSettings(); defaults.NamedTlsTimeout <= tunSettings.DohNamedTlsTimeout {
		t.Errorf("the hosted wait %s is not below connect's default %s", tunSettings.DohNamedTlsTimeout, defaults.NamedTlsTimeout)
	}

	settings.ResolverNamedTlsTimeout = 0
	settings.ResolverNamedTlsConnectMultiple = 0
	settings.ResolverDialTimeout = 0
	settings.ResolverDialConnectMultiple = 0
	tunSettings = proxyDeviceTunSettings(settings)
	if tunSettings.DohNamedTlsTimeout != 0 || tunSettings.DohNamedTlsConnectMultiple != 0 || tunSettings.DohDialTlsTimeout != 0 || tunSettings.DohDialTlsConnectMultiple != 0 {
		t.Errorf("a tun without the bounds has %s, %v, %s and %v", tunSettings.DohNamedTlsTimeout, tunSettings.DohNamedTlsConnectMultiple, tunSettings.DohDialTlsTimeout, tunSettings.DohDialTlsConnectMultiple)
	}
}
