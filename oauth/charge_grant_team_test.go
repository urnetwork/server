//go:build sidecar_pending

package oauth

// Against the database and Redis: a sign-in that lets a team pay for its visitor, beside the removal of that member
// (model's tls_charge_grant_model.go, left). Whichever of the two gets there first, the team pays for nobody it removed.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A site whose visitors must pay, and a plain member of a team signed in for the team, with a network of its own.
type chargeTeamSite struct {
	*testChargeSite
	teamNetworkId server.Id
	memberId      server.Id
}

func newChargeTeamSite(t testing.TB, ctx context.Context) *chargeTeamSite {
	t.Helper()
	installTestSignerKeys(t)
	_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
	_, owner := testEdgeNetwork(t, ctx)
	created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{
		NetworkName: "charge-team-" + strings.ReplaceAll(server.NewId().String(), "-", "")[24:32],
	}, testApplicationSession(ctx, owner, nil))
	if err != nil || created.Error != nil || created.NetworkId == nil {
		t.Fatalf("team-create: %v %+v", err, created)
	}
	self := &chargeTeamSite{testChargeSite: newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED), teamNetworkId: *created.NetworkId}
	self.visitor.NetworkId = self.teamNetworkId
	self.join(ctx)
	return self
}

// Adds the visitor to the team, as a new member each time.
func (self *chargeTeamSite) join(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.teamNetworkId, UserId: self.visitor.UserId, Role: model.NetworkMemberRoleMember})
		server.Raise(err)
		self.memberId = member.MemberId
	})
}

// Removes the member as a team's removal does. beforeCommit runs once everything of it is written.
func (self *chargeTeamSite) remove(ctx context.Context, beforeCommit func()) (returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.DenyNetworkMemberInTx(ctx, tx, &model.NetworkMemberDenial{
				NetworkId: self.teamNetworkId,
				MemberId:  self.memberId,
				Time:      server.NowUtc(),
				Event: &model.AdminEvent{
					NetworkId: self.teamNetworkId, ActorKind: model.AdminEventActorSystem, Action: model.AdminEventActionMemberRemove,
					TargetKind: model.AdminEventTargetMember, TargetId: &self.memberId, Result: model.AdminEventResultOk,
				},
			})
			server.Raise(err)
			beforeCommit()
		})
	}, func(err error) { returnErr = err })
	return
}

// The team pays for nothing of the visitor's: no grant of it stands, and each one's mark stops tlsedge.
func (self *chargeTeamSite) checkTeamPaysNothing(t testing.TB, ctx context.Context, grantCount int) {
	t.Helper()
	grants := model.ListTlsChargeGrants(ctx, self.visitor.UserId, self.teamNetworkId, server.NowUtc())
	connect.AssertEqual(t, len(grants), grantCount)
	for _, grant := range grants {
		if grant.RevokeTime == nil || testChargeMarkTtl(t, ctx, sidecar.Id(grant.GrantId)) <= 0 {
			t.Errorf("the team still pays for a removed member: revoked %v", grant.RevokeTime)
		}
	}
	if signIn := model.GetTlsSignIn(ctx, self.visitor.UserId, self.origin); signIn != nil && signIn.AcceptCharge {
		t.Error("the site remembers the removed member's consent")
	}
}

// Answers once a statement on the table waits for a row that another transaction holds.
func testWaitForLockOn(t testing.TB, ctx context.Context, table string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		waiting := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1
				)`,
				"%"+table+"%",
			).Scan(&waiting))
		})
		if waiting {
			return
		}
	}
	t.Errorf("nothing ever waited for a row of %s", table)
}

func testRedeemInBackground(ctx context.Context, origin string, code string) chan error {
	exchanged := make(chan error, 1)
	go func() {
		var err error
		server.HandleError(func() { _, err = testEdgeRedeem(ctx, origin, code) }, func(failure error) { err = failure })
		exchanged <- err
	}()
	return exchanged
}

// The sign-in first: it has written its grant and not committed when the removal begins. The removal waits for it, and
// ends the grant it could not have seen when it began.
func TestRemovalEndsTheChargeOfTheSignInBesideIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		site := newChargeTeamSite(t, ctx)
		accepted := true
		code := site.consent(t, ctx, &accepted)

		written, release := make(chan struct{}), make(chan struct{})
		var writtenOnce sync.Once
		exchanged := testRedeemInBackground(context.WithValue(ctx, edgeBeforeRememberSignInKey{}, func() {
			writtenOnce.Do(func() { close(written) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		}), site.origin, code)
		select {
		case <-written:
		case err := <-exchanged:
			close(release)
			t.Fatalf("the sign-in ended before it wrote its grant: %v", err)
		}
		removed := make(chan error, 1)
		go func() { removed <- site.remove(ctx, func() {}) }()
		testWaitForLockOn(t, ctx, "network_member")
		close(release)
		connect.AssertEqual(t, <-exchanged, nil)
		connect.AssertEqual(t, <-removed, nil)
		site.checkTeamPaysNothing(t, ctx, 1)
	})
}

// The removal first: it has ended everything and not committed when the sign-in, whose code is redeemed already, comes
// to write its grant. The sign-in waits for it and is refused, and leaves no row.
func TestASignInBesideTheRemovalWritesNoCharge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		site := newChargeTeamSite(t, ctx)
		accepted := true
		codeStr := site.consent(t, ctx, &accepted)
		origin, isOrigin, err := resolveEdgeOrigin(ctx, site.origin)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, isOrigin, true)
		endpoint, err := edgeOriginEndpoint(ctx, origin, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		code, err := RedeemAuthorizationCode(ctx, codeStr, site.origin, origin.RedirectUri(), testCodeVerifier, site.origin, false)
		connect.AssertEqual(t, err, nil)
		visitor := &edgeVisitor{audience: EdgeAudienceAccounts, userId: code.UserId, subjectId: code.UserId, networkId: code.NetworkId}

		signedIn := make(chan error, 1)
		connect.AssertEqual(t, site.remove(ctx, func() {
			go func() {
				var err error
				server.HandleError(func() {
					_, err = completeEdgeSignIn(ctx, origin, endpoint, visitor, codeStr, code, true)
				}, func(failure error) { err = failure })
				signedIn <- err
			}()
			testWaitForLockOn(t, ctx, "network_member")
		}), nil)
		if err := <-signedIn; !errors.Is(err, ErrEdgeVisitorRefused) {
			t.Errorf("a removed member's sign-in answered %v", err)
		}
		site.checkTeamPaysNothing(t, ctx, 0)
	})
}

// A consent given before the removal is worth nothing after it, not even once the same person has joined again: its
// code answers nothing, and the site asks anew.
func TestAConsentDoesNotOutliveTheMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		site := newChargeTeamSite(t, ctx)
		before := site.signIn(t, ctx)
		connect.AssertEqual(t, before.ChargeGrant != "", true)
		pendingCode := site.consent(t, ctx, nil)

		connect.AssertEqual(t, site.remove(ctx, func() {}), nil)
		site.checkTeamPaysNothing(t, ctx, 1)
		if _, err := testEdgeRedeem(ctx, site.origin, pendingCode); err == nil {
			t.Error("a removed member's code signed it in")
		}

		site.join(ctx)
		if _, err := testEdgeRedeem(ctx, site.origin, pendingCode); err == nil {
			t.Error("a code from before the removal signed the member in again")
		}
		if _, err := Authorize(ctx, testEdgeRequest(site.origin, "nonce"), site.visitor); !errors.Is(err, ErrEdgeAcceptChargeRequired) {
			t.Errorf("the site did not ask again: %v", err)
		}
		// a new consent is a new grant, which the earlier one's mark does not touch
		connect.AssertEqual(t, site.signIn(t, ctx).ChargeGrant != "", true)
		active := 0
		for _, grant := range model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.teamNetworkId, server.NowUtc()) {
			if grant.Active(server.NowUtc()) {
				active += 1
				connect.AssertEqual(t, testChargeMarkTtl(t, ctx, sidecar.Id(grant.GrantId)) <= 0, true)
			}
		}
		connect.AssertEqual(t, active, 1)
	})
}
