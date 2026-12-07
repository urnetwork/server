package tlsedgehost

// The block's clients' sessions with sidecars hold §6.9's group (C24; D-PROTO-29; sig-kem-edges): NewEdgeClients on the
// block's own pool settings opens each client Required on X25519MLKEM768 alone, even where the settings name X25519,
// so no setting turns it off. The TLS of the clients' platform transports is connect's own still, as a sidecar's is,
// until question sig-plan-chrome-hello is answered.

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
		t.Fatalf("clients opened on a platform that opens none: %v", err)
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
