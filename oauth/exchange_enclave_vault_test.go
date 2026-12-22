// The real scope source on a signed agents' admission (QD-1987).

package oauth

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A verified runner can ask for the vault's two scopes, and for dns and compute with no scope, without obtaining another
// audience or the sponsor's identity. Each ends with its signed interval.
func TestExchangeScopesAgentsVaultOnly(t *testing.T) {
	net := sidecartest.NewNet(t.Context(), nil)
	t.Cleanup(net.Close)
	tier, err := net.AdmissionTier()
	if err != nil {
		t.Fatal(err)
	}
	tier.AclCompile = sidecartest.AclAdmissionCompile
	network := sidecartest.NewAdmissionNet(t, tier)
	t.Cleanup(network.Close)
	vaultId, runner := network.AdmitVaultRunner()
	state := network.State()
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := &sidecar.AclGateSnapshot{Pin: state.Pin(), Config: state, Acl: acl}
	gate := &testExchangeGate{snapshot: snapshot, status: sidecar.AclGateLoaded}
	source := NewProjectionExchangeScopeSource(gate, &ExchangeScopeSettings{Clock: network.Clock()})
	setExchangeScopeForwarding(t, nil)
	deviceId := server.Id(runner.SidecarId)
	world := &exchangeScopesWorld{networkId: server.Id(network.NetworkId())}
	read := repoScope(server.Id(vaultId), "r")
	write := repoScope(server.Id(vaultId), "rw")
	admin := repoScope(server.Id(vaultId), "admin")
	other := repoScope(server.Id(network.Id("another vault")), "rw")
	for _, audience := range []string{"evs", "gkm"} {
		request := world.request(&deviceId, server.Id{}, audience, read, write, admin, other)
		request.MemberId = nil
		grant, err := source.Grant(t.Context(), request)
		if err != nil || grant.MemberId != nil || grant.ProjVersion != state.Pin().GetVersion() ||
			!slices.Equal(grant.Scopes, []string{read, write}) {
			t.Fatalf("%s: wrong runner scopes %+v, %v", audience, grant, err)
		}
		request.Scopes = []string{admin, other}
		if _, err := source.Grant(t.Context(), request); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("%s: asked for unrelated scopes, got %v", audience, err)
		}
	}
	request := world.request(&deviceId, server.Id{}, "dns")
	request.MemberId = nil
	// the zone's reads, and the broker's read of the runner's own row (QD-1808)
	for _, audience := range []string{"dns", "compute"} {
		request.Audience = audience
		request.Scopes = nil
		if grant, err := source.Grant(t.Context(), request); err != nil || grant.MemberId != nil || len(grant.Scopes) != 0 {
			t.Errorf("%s: %+v, %v", audience, grant, err)
		}
		request.Scopes = []string{read}
		if _, err := source.Grant(t.Context(), request); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("a repo's scope at %s: %v", audience, err)
		}
	}
	request.Scopes = nil
	for _, audience := range []string{"sockets", "certs", "mail"} {
		request.Audience = audience
		if _, err := source.Grant(t.Context(), request); !errors.Is(err, ErrInvalidGrant) {
			t.Errorf("%s: %v", audience, err)
		}
	}
	request.Audience = "evs"
	request.Scopes = []string{write}
	network.Clock().Advance(time.Hour)
	if _, err := source.Grant(t.Context(), request); !errors.Is(err, ErrInvalidGrant) {
		t.Errorf("grant beyond the signed interval: %v", err)
	}
	request.Scopes = nil
	for _, audience := range []string{"dns", "compute"} {
		request.Audience = audience
		if _, err := source.Grant(t.Context(), request); !errors.Is(err, ErrInvalidGrant) {
			t.Errorf("%s beyond the signed interval: %v", audience, err)
		}
	}
}
