//go:build sidecar_pending

package model

// QD-1421's egress windows (owner decision 797; DESIGN.md 20.8; FETCH-M13-01): a declared no-egress sidecar's window
// minted for its compute tools inherits every mark of the sidecar's client but the declaration, so its owner row, its
// token and the relationship CreateContract reads all say it may take a Public contract, while the sidecar's own client
// and its bridge windows, which inherit the declaration, stay refused. Every client here is minted through
// AuthNetworkClient as production mints it. MG0 holds the owner row, so these run under -tags sidecar_pending, through
// .stack/server-test.sh.

import (
	"bytes"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A declared sidecar, its bridge window and its egress window, and a provider of another network offering Public.
type egressWindowFixture struct {
	*clientOwnerFixture
	sidecar        *AuthNetworkClientResult
	sidecarSession *session.ClientSession
	bridge         *AuthNetworkClientResult
	egress         *AuthNetworkClientResult
	provider       server.Id
}

func newEgressWindowFixture(t testing.TB) *egressWindowFixture {
	t.Helper()
	owner := newClientOwnerFixture(t)
	owner.pushPreview(t)
	self := &egressWindowFixture{clientOwnerFixture: owner}
	self.sidecar = owner.mint(t, owner.root, &AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
	self.sidecarSession = owner.sessionOf(t, self.sidecar)
	self.bridge = owner.mint(t, self.sidecarSession, &AuthNetworkClientArgs{
		SourceClientId:   self.sidecar.ClientId,
		Description:      "ur bridge link",
		DeviceSpec:       "ur-bridge",
		DeclaresNoEgress: true,
	})
	self.egress = owner.mint(t, self.sidecarSession, &AuthNetworkClientArgs{
		SourceClientId: self.sidecar.ClientId,
		Description:    "ur egress",
		DeviceSpec:     "ur-egress",
		EgressWindow:   true,
	})
	providerNetwork := server.NewId()
	Testing_CreateNetwork(owner.ctx, providerNetwork, "egress-provider-"+providerNetwork.String(), server.NewId())
	self.provider = server.NewId()
	Testing_CreateDevice(owner.ctx, providerNetwork, server.NewId(), self.provider, "synthetic", "synthetic")
	SetProvide(owner.ctx, self.provider, map[ProvideMode][]byte{ProvideModePublic: bytes.Repeat([]byte{42}, 32)})
	return self
}

// The egress window's marks are its parent's but the declaration: its answer, its owner row and its token say so, and
// the relationship CreateContract reads refuses Public to the sidecar and its bridge window alone.
func TestEgressWindowCarriesNoDeclaration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg0Linked() {
			t.Fatal("a pending build does not link MG0")
		}
		self := newEgressWindowFixture(t)
		connect.AssertEqual(t, self.sidecar.DeclaresNoEgress, true)
		connect.AssertEqual(t, self.bridge.DeclaresNoEgress, true)
		connect.AssertEqual(t, self.bridge.EgressWindow, false)
		connect.AssertEqual(t, self.egress.DeclaresNoEgress, false)
		connect.AssertEqual(t, self.egress.EgressWindow, true)
		connect.AssertEqual(t, self.egress.StrictExp, true)
		connect.AssertEqual(t, self.egress.AdminRefused, true)

		for _, c := range []struct {
			name     string
			result   *AuthNetworkClientResult
			declared bool
			egress   bool
		}{
			{name: "sidecar", result: self.sidecar, declared: true},
			{name: "bridge window", result: self.bridge, declared: true},
			{name: "egress window", result: self.egress, declared: false, egress: true},
		} {
			marks := func() (marks clientMarks) {
				server.Tx(self.ctx, func(tx server.PgTx) {
					marks = readClientMarksInTx(self.ctx, tx, self.networkId, *c.result.ClientId)
				})
				return
			}()
			if marks.declaresNoEgress != c.declared || !marks.strictExp || !marks.adminRefused {
				t.Errorf("%s: owner row %+v", c.name, marks)
			}
			byJwt, err := session.ParseByJwt(self.ctx, *c.result.ByClientJwt)
			if err != nil {
				t.Fatal(err)
			}
			if byJwt.DeclaresNoEgress != c.declared || byJwt.EgressWindow != c.egress {
				t.Errorf("%s: token declares %t, egress window %t", c.name, byJwt.DeclaresNoEgress, byJwt.EgressWindow)
			}
			details := GetProvideRelationshipDetails(self.ctx, *c.result.ClientId, self.provider)
			if details.DeclaredSourceRefused(ProvideModePublic) != c.declared {
				t.Errorf("%s: a Public contract refused %t", c.name, details.DeclaredSourceRefused(ProvideModePublic))
			}
		}
	})
}

// An egress window is a sidecar's child with no other mark: one asked with the declaration, a forwarding mark, an
// ephemeral lease or as a top-level client is refused, as is one under a parent that is no sidecar's client; a re-auth
// names it again only for a window whose own row is an egress window's.
func TestEgressWindowRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newEgressWindowFixture(t)
		refused := func(caller *session.ClientSession, args *AuthNetworkClientArgs) bool {
			t.Helper()
			result, err := AuthNetworkClient(args, caller)
			if err != nil {
				t.Fatal(err)
			}
			return result.Error != nil && result.Error.Message == clientEgressWindowMessage
		}
		for _, args := range []*AuthNetworkClientArgs{
			{SourceClientId: self.sidecar.ClientId, Description: "w", DeviceSpec: "test", EgressWindow: true, DeclaresNoEgress: true},
			{SourceClientId: self.sidecar.ClientId, Description: "w", DeviceSpec: "test", EgressWindow: true, Ephemeral: true},
			{Description: "w", DeviceSpec: "test", EgressWindow: true},
		} {
			if !refused(self.sidecarSession, args) {
				t.Errorf("%+v was not refused", args)
			}
		}
		// under an app device, which is no sidecar's client
		appDevice := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "app", DeviceSpec: "test", AdminRefused: true})
		if !refused(self.sessionOf(t, appDevice), &AuthNetworkClientArgs{SourceClientId: appDevice.ClientId, Description: "w", DeviceSpec: "test", EgressWindow: true}) {
			t.Errorf("an egress window under an app device was not refused")
		}
		// a re-auth of the egress window names it again; one of the bridge window cannot
		reissued, err := AuthNetworkClient(&AuthNetworkClientArgs{ClientId: self.egress.ClientId, Description: "ur egress", DeviceSpec: "ur-egress", EgressWindow: true}, self.sidecarSession)
		if err != nil || reissued.Error != nil || !reissued.EgressWindow || reissued.DeclaresNoEgress {
			t.Fatalf("the egress window's re-auth: %+v %v", reissued, err)
		}
		if !refused(self.sidecarSession, &AuthNetworkClientArgs{ClientId: self.bridge.ClientId, Description: "ur bridge link", DeviceSpec: "ur-bridge", EgressWindow: true}) {
			t.Errorf("the bridge window's re-auth as an egress window was not refused")
		}
	})
}
