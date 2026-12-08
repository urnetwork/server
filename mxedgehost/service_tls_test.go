package mxedgehost

// The router's clients' platform transports follow the pool's ServiceKeyExchange switch, as a sidecar's do (§6.9;
// sig-kem-edges; sidecar's service_tls_connect.go; question sig-plan-chrome-hello): connect's, with Chrome's hello, by
// default, and §6.9's rule in post-quantum mode. The clients' sessions with sidecars are the pool's, on
// X25519MLKEM768 alone (C24), and the router's other calls are server's service TLS (host.go).

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A platform that keeps what each client is opened with, and opens none.
type serviceTlsTestPlatform struct {
	stateLock sync.Mutex
	opened    []*sidecar.SidecarPlatformClientArgs
}

func (self *serviceTlsTestPlatform) OpenClient(ctx context.Context, args *sidecar.SidecarPlatformClientArgs) (*sidecar.SidecarPlatformClient, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.opened = append(self.opened, args)
	return nil, errors.New("synthetic platform: no client opened")
}

func (self *serviceTlsTestPlatform) openedArgs() []*sidecar.SidecarPlatformClientArgs {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.opened)
}

// The router's pool settings are in the default mode, where the strategy and the h3 carriers dial on the pool
// settings' own TLS, connect's, on which connect sends Chrome's hello; in post-quantum mode both dial on copies held to
// §6.9's rule, TLS 1.3 and X25519MLKEM768 alone with the chain check, and the pool settings' own are left as they were.
func TestRouterClientsPlatformTransportsFollowTheSwitch(t *testing.T) {
	if mode := DefaultRouterSettings(nil).Clients.ServiceKeyExchange.PlatformTransports; mode != sidecar.ServicePlatformTransportsChromeHello {
		t.Fatalf("the router's mode is %q", mode)
	}
	for _, mode := range []sidecar.ServicePlatformTransports{sidecar.ServicePlatformTransportsChromeHello, sidecar.ServicePlatformTransportsPostQuantum} {
		settings := DefaultRouterSettings(nil).Clients
		settings.ServiceKeyExchange.PlatformTransports = mode
		hostTls, hostQuicTls := settings.ClientStrategySettings.TlsConfig, settings.PlatformTransportSettings.QuicTlsConfig
		platform := &serviceTlsTestPlatform{}
		if pool, err := sidecar.NewEdgeClientPool(t.Context(), &sidecar.EdgeClientPoolArgs{
			Source:   sidecartest.NewFakeServiceClientSource(sidecartest.NewFaultQueue(), nil),
			Platform: platform,
			Settings: settings,
		}); !errors.Is(err, sidecar.ErrEdgeClientPool) || pool != nil {
			t.Fatalf("%s: clients opened on a platform that opens none: %v", mode, err)
		}
		opened := platform.openedArgs()
		if len(opened) != 1 {
			t.Fatalf("%s: %d clients asked of the platform", mode, len(opened))
		}
		strategyTls, quicTls := opened[0].ClientStrategy.ConnectSettings().TlsConfig, opened[0].PlatformTransportSettings.QuicTlsConfig
		if settings.ClientStrategySettings.TlsConfig != hostTls || len(hostTls.CurvePreferences) != 0 || hostTls.MinVersion != tls.VersionTLS12 || hostTls.VerifyConnection != nil ||
			settings.PlatformTransportSettings.QuicTlsConfig != hostQuicTls || len(hostQuicTls.CurvePreferences) != 0 || hostQuicTls.VerifyConnection != nil {
			t.Fatalf("%s: the pool settings' own TLS was written", mode)
		}
		switch mode {
		case sidecar.ServicePlatformTransportsChromeHello:
			if strategyTls != hostTls || quicTls != hostQuicTls {
				t.Errorf("%s: the platform transports do not dial on the pool settings' own TLS", mode)
			}
		case sidecar.ServicePlatformTransportsPostQuantum:
			for name, config := range map[string]*tls.Config{"the strategy's": strategyTls, "the h3 carriers'": quicTls} {
				if config == hostTls || config == hostQuicTls || config.MinVersion != tls.VersionTLS13 || config.MaxVersion != tls.VersionTLS13 ||
					!slices.Equal(config.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768}) || config.VerifyConnection == nil {
					t.Errorf("%s: %s TLS %+v", mode, name, config)
				}
			}
		}
	}
}
