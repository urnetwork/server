package smtpedgehost

// The block's client's sessions with sidecars hold §6.9's group (C24; D-PROTO-29; sig-kem-edges): NewEdgeClients on the
// block's own pool settings opens its client Required on X25519MLKEM768 alone, even where the settings name X25519, so
// no setting turns it off. The TLS of the client's platform transports follows the pool's ServiceKeyExchange switch, as
// a sidecar's does: connect's, with Chrome's hello, by default, and §6.9's rule in post-quantum mode.

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/connect"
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

func TestEdgeClientsSessionsHoldX25519Mlkem768Alone(t *testing.T) {
	settings := DefaultHostSettings(nil).Clients
	encryptionSettings := connect.DefaultEncryptionSettings()
	encryptionSettings.KeyExchangeGroups = []tls.CurveID{tls.X25519}
	settings.ClientSettings.EncryptionSettings = encryptionSettings
	platform := &serviceTlsTestPlatform{}
	clients, err := NewEdgeClients(t.Context(), sidecar.EdgeClientPoolArgs{
		Source:   sidecartest.NewFakeServiceClientSource(sidecartest.NewFaultQueue(), nil),
		Platform: platform,
		Settings: settings,
	})
	if !errors.Is(err, sidecar.ErrEdgeClientPool) || clients != nil {
		t.Fatalf("a client opened on a platform that opens none: %v", err)
	}
	opened := platform.openedArgs()
	if len(opened) != 1 {
		t.Fatalf("%d clients asked of the platform", len(opened))
	}
	sessionSettings := opened[0].ClientSettings.EncryptionSettings
	if sessionSettings == nil || sessionSettings.Mode != connect.EncryptionModeRequired || !slices.Equal(sessionSettings.KeyExchangeGroups, []tls.CurveID{tls.X25519MLKEM768}) {
		t.Fatalf("sessions on %+v", sessionSettings)
	}
}

// The block's client's platform transports follow the pool's ServiceKeyExchange switch, as a sidecar's do (sidecar's
// service_tls_connect.go; question sig-plan-chrome-hello). The block's own settings are in the default mode, where the
// strategy and the h3 carriers dial on the pool settings' own TLS, connect's, on which connect sends Chrome's hello; in
// post-quantum mode both dial on copies held to §6.9's rule, TLS 1.3 and X25519MLKEM768 alone with the chain check,
// and the pool settings' own are left as they were.
func TestEdgeClientPlatformTransportsFollowTheSwitch(t *testing.T) {
	if mode := DefaultHostSettings(nil).Clients.ServiceKeyExchange.PlatformTransports; mode != sidecar.ServicePlatformTransportsChromeHello {
		t.Fatalf("the block's mode is %q", mode)
	}
	for _, mode := range []sidecar.ServicePlatformTransports{sidecar.ServicePlatformTransportsChromeHello, sidecar.ServicePlatformTransportsPostQuantum} {
		settings := DefaultHostSettings(nil).Clients
		settings.ServiceKeyExchange.PlatformTransports = mode
		hostTls, hostQuicTls := settings.ClientStrategySettings.TlsConfig, settings.PlatformTransportSettings.QuicTlsConfig
		platform := &serviceTlsTestPlatform{}
		if clients, err := NewEdgeClients(t.Context(), sidecar.EdgeClientPoolArgs{
			Source:   sidecartest.NewFakeServiceClientSource(sidecartest.NewFaultQueue(), nil),
			Platform: platform,
			Settings: settings,
		}); !errors.Is(err, sidecar.ErrEdgeClientPool) || clients != nil {
			t.Fatalf("%s: a client opened on a platform that opens none: %v", mode, err)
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
