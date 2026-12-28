package oauth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The feedback audience (grantFeedback; DESIGN-COMPUTE §28.10, §28.11; SUP-M13-08): an admitted member device gets
// every feedback scope it asks, in its member's thread; a revoked sidecar, a client bound to none and a forwarding
// client get no token; and a repo scope at feedback is granted nothing.
func TestExchangeScopesGrantFeedbackByItsTable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newExchangeScopesWorld(t)
		setExchangeScopeClientTaggedOrEphemeral(t, untaggedExchangeClient)
		revokedSidecarId := server.NewId()
		self.admitOwnerDevice(revokedSidecarId, false, 0, 0)
		self.revoke(revokedSidecarId)
		repoId := self.createGeneralRepo()
		snapshot := self.load()
		source := self.source()
		scopes := []string{
			sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember,
		}

		grant, err := source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grant.Scopes, scopes)
		connect.AssertEqual(t, grant.ProjVersion, snapshot.Pin.GetVersion())
		if grant.MemberId == nil || *grant.MemberId != self.ownerMemberId || grant.SidecarId != nil {
			t.Fatalf("the device's grant names member %v, sidecar %v", grant.MemberId, grant.SidecarId)
		}
		// each scope judged alone: a repo scope beside them is not granted
		grant, err = source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, sidecar.AclFeedbackScopeSend, repoScope(repoId, "r")))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grant.Scopes, []string{sidecar.AclFeedbackScopeSend})
		_, err = source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, repoScope(repoId, "r")))
		requireExchangeRefused(t, "a repo scope alone at feedback", err, ErrInvalidScope)

		_, err = source.Grant(self.ctx, self.request(&revokedSidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
		requireExchangeRefused(t, "a revoked sidecar", err, ErrInvalidGrant)
		unboundSidecarId := server.NewId()
		for name, sidecarId := range map[string]*server.Id{"no sidecar": nil, "a sidecar the state does not hold": &unboundSidecarId} {
			_, err := source.Grant(self.ctx, self.request(sidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
			requireExchangeRefused(t, name, err, ErrInvalidGrant)
		}

		forwardingClientId := server.NewId()
		setExchangeScopeForwarding(t, map[server.Id]*server.Id{forwardingClientId: &self.ownerSidecarId})
		forwarding := self.request(nil, self.ownerMemberId, exchangeFeedbackAudience, scopes...)
		forwarding.ClientId = forwardingClientId
		_, err = source.Grant(self.ctx, forwarding)
		requireExchangeRefused(t, "a forwarding client", err, ErrInvalidGrant)

		if !IsServiceTokenAudience(exchangeFeedbackAudience) {
			t.Fatal("feedback is no service audience")
		}
	})
}

// The owner row the exchange reads of its client until the test ends, in a network whose members are its users.
func setExchangeClientOwner(t testing.TB, owner func() (*model.ClientOwner, error)) {
	previousOwner, previousSponsor := exchangeClientOwner, exchangeSponsorMember
	exchangeClientOwner = func(ctx context.Context, networkId server.Id, clientId server.Id) (*model.ClientOwner, error) {
		return owner()
	}
	exchangeSponsorMember = func(ctx context.Context, networkId server.Id, userId server.Id) (server.Id, error) {
		return userId, nil
	}
	t.Cleanup(func() {
		exchangeClientOwner, exchangeSponsorMember = previousOwner, previousSponsor
	})
}

// A network whose log is in a local store, on Community or on Pro without a compute plan, takes support's token and no
// more of our storage (number 1552 of the release's record, which ends the rule that it took none): a member's device
// every scope of support's in its member's thread, a tagged client send and its own items in its sponsor's, proj_v 0,
// in a downgrade's grace as well. The installed source, which stands for api's projections, is never asked.
func TestExchangeCommunityIssuesSupportsTokenByTheClientsOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		source := &countingSource{}
		defer SetExchangeScopeSource(source)()
		all := []string{
			sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember,
		}
		sponsorId := server.NewId()
		device := &model.ClientOwner{MemberId: &self.userId}
		tagged := &model.ClientOwner{SponsorUserId: &sponsorId, Tagged: true}
		enclave := &model.ClientOwner{SponsorUserId: &sponsorId, Tagged: true, Ephemeral: true}
		var owner *model.ClientOwner
		var ownerErr error
		setExchangeClientOwner(t, func() (*model.ClientOwner, error) { return owner, ownerErr })

		for _, inGrace := range []bool{false, true} {
			self.community(t, func() (bool, bool, error) { return true, inGrace, nil }, false)
			for _, c := range []struct {
				name     string
				owner    *model.ClientOwner
				memberId server.Id
				scopes   []string
			}{
				{name: "a member's device", owner: device, memberId: self.userId, scopes: all},
				{name: "a tagged client", owner: tagged, memberId: sponsorId, scopes: []string{sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn}},
				{name: "an agents' enclave", owner: enclave, memberId: sponsorId, scopes: []string{sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn}},
			} {
				owner = c.owner
				// each scope judged alone: a repo scope beside them is not granted
				asked := append(slices.Clone(all), repoScope(server.NewId(), "r"))
				result, err := Exchange(t.Context(), self.args(exchangeFeedbackAudience, strings.Join(asked, " ")))
				if err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, exchangeFeedbackAudience)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, claims.Scopes(), c.scopes)
				connect.AssertEqual(t, result.Scope, strings.Join(c.scopes, " "))
				connect.AssertEqual(t, claims.NetworkId, self.networkId)
				connect.AssertEqual(t, *claims.SidecarId, self.sidecarId)
				connect.AssertEqual(t, claims.ProjVersion, uint64(0))
				if claims.MemberId == nil || *claims.MemberId != c.memberId {
					t.Fatalf("%s: the token names member %v", c.name, claims.MemberId)
				}
				// a feedback token is one at feedback alone
				if _, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "evs"); err == nil {
					t.Fatalf("%s: support's token passes at evs", c.name)
				}
			}
		}

		self.community(t, func() (bool, bool, error) { return true, false, nil }, false)
		owner = device
		// no scope but support's, and no scope of support's at another audience
		for _, scope := range []string{"", repoScope(server.NewId(), "r"), recoveryScope(self.userId), "feedback:triage"} {
			_, err := Exchange(t.Context(), self.args(exchangeFeedbackAudience, scope))
			requireExchangeRefused(t, "feedback "+scope, err, ErrInvalidScope)
		}
		for _, audience := range []string{"evs", "gkm", "api"} {
			_, err := Exchange(t.Context(), self.args(audience, sidecar.AclFeedbackScopeSend))
			requireExchangeRefused(t, "a feedback scope at "+audience, err, ErrInvalidTarget)
		}
		for _, audience := range []string{"sockets", "dns", "certs", "mail", "compute"} {
			_, err := Exchange(t.Context(), self.args(audience, sidecar.AclFeedbackScopeSend))
			requireExchangeRefused(t, "a feedback scope at "+audience, err, ErrInvalidScope)
		}
		// a tagged client that asks for the member's thread alone
		owner = tagged
		_, err := Exchange(t.Context(), self.args(exchangeFeedbackAudience, sidecar.AclFeedbackScopeReadMember))
		requireExchangeRefused(t, "a tagged client's read of the member's thread", err, ErrInvalidScope)

		// who takes none: nobody's client, an ephemeral device, which is read-only, and one of a sponsor who left
		send := func() error {
			_, err := Exchange(t.Context(), self.args(exchangeFeedbackAudience, sidecar.AclFeedbackScopeSend))
			return err
		}
		for name, refused := range map[string]*model.ClientOwner{
			"no owner row":          nil,
			"a row naming nobody":   {},
			"no sponsor":            {Tagged: true},
			"an ephemeral device":   {MemberId: &self.userId, Ephemeral: true},
			"a tagged row's member": {MemberId: &self.userId, Tagged: true},
			"a device with sponsor": {SponsorUserId: &sponsorId},
		} {
			owner = refused
			requireExchangeRefused(t, name, send(), ErrInvalidGrant)
		}
		owner = tagged
		exchangeSponsorMember = func(ctx context.Context, networkId server.Id, userId server.Id) (server.Id, error) {
			return server.Id{}, ErrUnauthorizedUser
		}
		requireExchangeRefused(t, "a sponsor who left", send(), ErrInvalidGrant)

		// a failed read grants nothing
		owner, ownerErr = nil, errors.New("no database")
		requireExchangeRefused(t, "an unreadable owner", send(), ErrExchangeUnavailable)
		owner, ownerErr = device, nil

		previousSidecarId := exchangeClientSidecarId
		exchangeClientSidecarId = func(ctx context.Context, networkId server.Id, clientId server.Id) *server.Id {
			return nil
		}
		err = send()
		exchangeClientSidecarId = previousSidecarId
		requireExchangeRefused(t, "an unbound client", err, ErrInvalidGrant)

		self.community(t, func() (bool, bool, error) { return true, false, nil }, true)
		requireExchangeRefused(t, "a forwarding client", send(), ErrInvalidGrant)
		connect.AssertEqual(t, source.count(), 0)
	})
}
