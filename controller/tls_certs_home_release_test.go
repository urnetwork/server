//go:build !sidecar_pending

package controller

// The certificate routes of a binary with main's migrations alone, which links neither the dns and tls tables (MG2,
// MG5) nor the sidecars' identities (MG1).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// With the switch on and every file there, api's own install has no tables to run on: it says so once by name, builds
// no gate, and an order answers 503.
func TestTlsCertsInstallWithoutItsTablesLeavesItUninstalled(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()
	lines := []string{}
	install := NewTlsCertsInstall(&TlsCertsInstallDeps{
		SwitchOn:       func() bool { return true },
		ReadConfigFile: func(string) ([]byte, error) { return world.certsConfig, nil },
		Gate: func(ctx context.Context) (*TlsCertsGate, error) {
			t.Error("a gate was built for certificates that have no tables")
			return nil, errors.New("no gate")
		},
	}, nil)
	defer install.Close()
	install.Testing_SetLog(func(format string, arguments ...any) {
		lines = append(lines, fmt.Sprintf(format, arguments...))
	})
	for range 3 {
		if install.Sync(world.ctx) {
			t.Fatal("installed with no dns or tls tables")
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "links no dns or tls tables") {
		t.Fatalf("no tables said %q", lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with no tables answered %v", err)
	}
}

// In a network whose log is at home nothing here says who its sidecars are, so an order and a custom domain's caller
// are answered that nobody knows, never refused as a stranger's and never granted.
func TestTlsCertSubjectWhereTheLogIsAtHomeIsUnknownWithoutIdentities(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	world.home[network.networkId] = true
	device := network.device(nil)
	world.identities[server.Id(device.clientId)] = &model.SidecarIdentityView{
		SidecarId:         server.Id(device.sidecarId),
		NetworkId:         server.Id(network.networkId),
		IdentityPublicKey: device.identityKey.PublicKey(),
		Status:            model.SidecarIdentityStatusActive,
	}
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Errorf("an order answered %v, not 503", err)
	}
	if len(world.nameReads) != 0 || len(world.store.Rows()) != 0 {
		t.Errorf("an order of nobody known read names %v or wrote a row", world.nameReads)
	}

	source := &tlsCertSubjectSource{
		states:         world.states,
		view:           sidecar.NewAclGateView(world.states, world.abuse, nil),
		abuse:          world.abuse,
		logStates:      world.logStates,
		clientIdentity: world.clientIdentity,
	}
	sidecarId := connect.Id(device.sidecarId)
	if caller, err := source.customCaller(world.ctx, &sidecar.Principal{
		NetworkId: connect.Id(device.networkId),
		ClientId:  connect.Id(device.clientId),
		SidecarId: &sidecarId,
		Audience:  TlsCertsAudience,
	}, world.host.Clock.Now()); caller != nil || !errors.Is(err, ErrTlsCertSubjectUnavailable) {
		t.Errorf("a custom domain's caller: %+v, %v", caller, err)
	}
}
