//go:build sidecar_pending

package oauth

// Against the database and Redis: who may end the charges at a network's endpoint, and when (charge_grant.go's
// endpointChargesEndRefusal). An end moves the visitors' bytes to the network's own balance, so it follows the
// endpoint's published terms and no member's word.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The test's source with reads that fail: a failed read of the name answers beside what the name reads as.
type testFailingEdgeLoginSource struct {
	*testEdgeLoginSource
	resolveErr  error
	endpointErr error
}

func (self *testFailingEdgeLoginSource) ResolveOrigin(ctx context.Context, originHost string) (server.Id, string, bool, error) {
	networkId, host, ok, err := self.testEdgeLoginSource.ResolveOrigin(ctx, originHost)
	if err == nil {
		err = self.resolveErr
	}
	return networkId, host, ok, err
}

func (self *testFailingEdgeLoginSource) EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error) {
	if self.endpointErr != nil {
		return nil, self.endpointErr
	}
	return self.testEdgeLoginSource.EdgeEndpoint(ctx, networkId, host, port, now)
}

// A site that a team publishes, asking its visitors to pay, and a visitor whose grant stands there.
type chargeEndSite struct {
	*testChargeSite
	grantId sidecar.Id
}

func newChargeEndSite(t testing.TB, ctx context.Context) *chargeEndSite {
	t.Helper()
	installTestSignerKeys(t)
	_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
	_, owner := testEdgeNetwork(t, ctx)
	created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{
		NetworkName: "charge-end-" + strings.ReplaceAll(server.NewId().String(), "-", "")[24:32],
	}, testApplicationSession(ctx, owner, nil))
	if err != nil || created.Error != nil || created.NetworkId == nil {
		t.Fatalf("team-create: %v %+v", err, created)
	}
	site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
	site.siteNetworkId = *created.NetworkId
	site.source.add("shop.net1.root.example", site.siteNetworkId, "shop", false)
	site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
	claims, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &chargeEndSite{testChargeSite: site, grantId: claims.GrantId}
}

// The sign-in of a new member of the team, in the role.
func (self *chargeEndSite) member(t testing.TB, ctx context.Context, role model.NetworkMemberRole) *session.ClientSession {
	t.Helper()
	_, user := testEdgeNetwork(t, ctx)
	var memberId server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.siteNetworkId, UserId: user.UserId, Role: role})
		server.Raise(err)
		memberId = member.MemberId
	})
	user.NetworkId = self.siteNetworkId
	return testApplicationSession(ctx, user, &memberId)
}

func (self *chargeEndSite) end(caller *session.ClientSession) (*EndEndpointChargesResult, error) {
	return EndEndpointCharges(&EndEndpointChargesArgs{Host: "shop.net1.root.example", Port: 443}, caller)
}

// The end is refused with the status, and the visitor goes on paying.
func (self *chargeEndSite) checkRefused(t testing.TB, ctx context.Context, caller *session.ClientSession, status int, what string) {
	t.Helper()
	if _, err := self.end(caller); err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", status)) {
		t.Errorf("%s: %v, want %d", what, err, status)
	}
	grants := model.ListTlsChargeGrants(ctx, self.visitor.UserId, self.visitor.NetworkId, server.NowUtc())
	if len(grants) != 1 || grants[0].RevokeTime != nil || testChargeMarkTtl(t, ctx, self.grantId) != 0 {
		t.Fatalf("%s: the refused end stopped the visitor's charge: %+v", what, grants)
	}
}

func (self *chargeEndSite) checkEnds(t testing.TB, ctx context.Context, caller *session.ClientSession, what string) {
	t.Helper()
	ended, err := self.end(caller)
	if err != nil || len(ended.GrantIds) != 1 || ended.GrantIds[0] != server.Id(self.grantId) || testChargeMarkTtl(t, ctx, self.grantId) <= 0 {
		t.Fatalf("%s: %+v, %v", what, ended, err)
	}
}

// No member ends the charges while the endpoint asks visitors to pay, whatever the role: the team would pay for every
// visitor until each signs in again. Once the change to off is current any member's call ends them, as the member's
// whose device publishes the site.
func TestChargeGrantEndpointEndIsRefusedWhileTheSiteAsks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		site := newChargeEndSite(t, ctx)
		member := site.member(t, ctx, model.NetworkMemberRoleMember)
		owner := site.member(t, ctx, model.NetworkMemberRoleOwner)
		for _, visitorPays := range []protocol.AclVisitorPays{protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED} {
			site.setVisitorPays(visitorPays)
			site.checkRefused(t, ctx, member, 409, "a member's end under "+visitorPays.String())
			site.checkRefused(t, ctx, owner, 409, "an owner's end under "+visitorPays.String())
		}
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)
		site.checkEnds(t, ctx, member, "a member's end once the site asks nothing")
	})
}

// A name that publishes nothing asks nothing, so its charges end.
func TestChargeGrantEndpointEndTakesANameThatPublishesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		site := newChargeEndSite(t, ctx)
		site.source.setEndpoint(site.siteNetworkId, "shop", 443, nil)
		site.checkEnds(t, ctx, site.member(t, ctx, model.NetworkMemberRoleMember), "the end of a name that publishes nothing")
	})
}

// Terms that cannot be read end nothing: with no source, a name or an endpoint whose read fails, the answer is 503 and
// the visitors go on paying. A name refused to sign-ins that the network still holds, a retiring alias, is judged by
// its endpoint like any other, and one that nobody holds has no endpoint to ask.
func TestChargeGrantEndpointEndWaitsForTermsItCanRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		site := newChargeEndSite(t, ctx)
		member := site.member(t, ctx, model.NetworkMemberRoleMember)
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)

		SetEdgeLoginSource(nil)
		site.checkRefused(t, ctx, member, 503, "with no source")
		SetEdgeLoginSource(&testFailingEdgeLoginSource{testEdgeLoginSource: site.source, resolveErr: errors.New("the name was not read")})
		site.checkRefused(t, ctx, member, 503, "with a name that does not read")
		SetEdgeLoginSource(&testFailingEdgeLoginSource{testEdgeLoginSource: site.source, endpointErr: ErrExchangeUnavailable})
		site.checkRefused(t, ctx, member, 503, "with an endpoint that does not read")

		SetEdgeLoginSource(&testFailingEdgeLoginSource{testEdgeLoginSource: site.source, resolveErr: ErrEdgeOriginRefused})
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		site.checkRefused(t, ctx, member, 409, "at a retiring alias that asks")
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)
		site.checkEnds(t, ctx, member, "at a retiring alias that asks nothing")
	})
}

// api holds no terms of an endpoint whose log is in a local store, so in a team only those who set what the team pays
// end its charges: a plain member's call and an API key's are refused. A personal network's owner ends its own.
func TestChargeGrantEndpointEndOfALocalLogAsksWhoSetsTheTeamsCharges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		site := newChargeEndSite(t, ctx)
		site.source.setEndpoint(site.siteNetworkId, "shop", 443, CommunityEdgeEndpoint("shop", 443))
		for _, role := range []model.NetworkMemberRole{
			model.NetworkMemberRoleMember, model.NetworkMemberRoleAuditor, model.NetworkMemberRoleItAdmin, model.NetworkMemberRoleNetworkAdmin,
		} {
			site.checkRefused(t, ctx, site.member(t, ctx, role), 403, "a "+string(role)+"'s end")
		}
		apiKey := site.member(t, ctx, model.NetworkMemberRoleOwner)
		apiKey.ApiKeyAuthenticated = true
		site.checkRefused(t, ctx, apiKey, 403, "an owner's API key's end")
		// a sign-in from before the network became a team names no member; the role is still the member's
		early := site.member(t, ctx, model.NetworkMemberRoleMember)
		early.ByJwt.MemberId = nil
		site.checkRefused(t, ctx, early, 403, "a member's end by a sign-in that names no member")
		site.checkEnds(t, ctx, site.member(t, ctx, model.NetworkMemberRoleBillingAdmin), "a billing admin's end")

		personalId, owner := testEdgeNetwork(t, ctx)
		site.source.add("blog.net2.root.example", personalId, "blog", false)
		site.source.setEndpoint(personalId, "blog", 443, CommunityEdgeEndpoint("blog", 443))
		ended, err := EndEndpointCharges(&EndEndpointChargesArgs{Host: "blog.net2.root.example", Port: 443}, testChargeSession(ctx, owner))
		if err != nil || len(ended.GrantIds) != 0 {
			t.Fatalf("a personal network's owner's end: %+v, %v", ended, err)
		}
	})
}

// The projection's source names the network and host of a retiring alias beside the refusal, so an end there is judged
// by the endpoint, and names nobody where no network holds the label.
func TestProjectionEdgeLoginSourceNamesARetiringAliassNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		networkId, _ := testEdgeNetwork(t, ctx)
		const root = "edge.example"
		server.Raise(model.EnsureDnsRoot(ctx, root))
		label, err := model.EnsureNetworkLabel(ctx, networkId, root)
		server.Raise(err)
		alias := "old-" + strings.ReplaceAll(networkId.String(), "-", "")[20:]
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, $6)`,
				root+".", alias, networkId, model.DnsLabelKindAlias, model.DnsLabelStateRetiring, server.NowUtc(),
			))
		})
		source := NewProjectionEdgeLoginSource(nil)
		for _, c := range []struct {
			host    string
			network server.Id
			name    string
			refused bool
		}{
			{host: "shop." + label + "." + root, network: networkId, name: "shop"},
			{host: "shop." + alias + "." + root, network: networkId, name: "shop", refused: true},
			{host: "shop.nobody-" + alias + "." + root, refused: true},
		} {
			named, name, under, err := source.ResolveOrigin(ctx, c.host)
			if named != c.network || name != c.name || !under || errors.Is(err, ErrEdgeOriginRefused) != c.refused || (err != nil) != c.refused {
				t.Errorf("%s names %s, %q, %v, %v", c.host, named, name, under, err)
			}
			// no sign-in at a refused one
			_, isOrigin, err := func() (*EdgeOrigin, bool, error) {
				SetEdgeLoginSource(source)
				defer SetEdgeLoginSource(nil)
				return resolveEdgeOrigin(ctx, "https://"+c.host)
			}()
			connect.AssertEqual(t, isOrigin, true)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), c.refused)
		}
	})
}
