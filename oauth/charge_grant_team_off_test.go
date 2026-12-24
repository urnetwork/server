//go:build sidecar_pending

package oauth

// Against the database and Redis: a team that doesn't pay at other networks' sites (owner decision 1145; model's
// network_team_charges_model.go), as a member's sign-in there meets it, and the sign-in beside the change.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Turns the team's payments on or off as its Owner. beforeCommit runs once the change is written.
func (self *chargeTeamSite) setCharges(ctx context.Context, allowed bool, beforeCommit func()) (returnErr error) {
	owners := []*model.NetworkMember{}
	for _, member := range model.ListNetworkMembers(ctx, self.teamNetworkId) {
		if member.Role == model.NetworkMemberRoleOwner {
			owners = append(owners, member)
		}
	}
	if len(owners) == 0 {
		return errors.New("the team has no Owner")
	}
	ownerSession := testChargeSession(ctx, &AuthorizingUser{NetworkId: self.teamNetworkId, UserId: owners[0].UserId})
	defer ownerSession.Cancel()
	server.HandleError(func() {
		_, returnErr = model.Testing_SetNetworkTeamCharges(&model.SetNetworkTeamChargesArgs{Allowed: &allowed}, ownerSession, beforeCommit)
	}, func(err error) { returnErr = err })
	return
}

func (self *chargeTeamSite) describe(t testing.TB, ctx context.Context) *ConsentResult {
	t.Helper()
	origin, isOrigin, err := resolveEdgeOrigin(ctx, self.origin)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, isOrigin, true)
	consent, err := describeEdgeConsent(ctx, origin, testEdgeRequest(self.origin, "nonce"), self.visitor, "")
	if err != nil {
		t.Fatal(err)
	}
	return consent
}

// A site that asks: the page is told, the site pays, and an approval that says the visitor pays is refused. A site that
// requires it: the page is always shown, and no one signs in. Turned on again, both ask anew.
func TestASignInWhileTheTeamDoesNotPay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		site := newChargeTeamSite(t, ctx)
		connect.AssertEqual(t, site.describe(t, ctx).TeamChargesOff, false)
		connect.AssertEqual(t, site.signIn(t, ctx).ChargeGrant != "", true)
		connect.AssertEqual(t, site.setCharges(ctx, false, func() {}), nil)
		site.checkTeamPaysNothing(t, ctx, 1)
		accepted, declined := true, false

		// required, where the visitor signed in before and would otherwise not be asked
		consent := site.describe(t, ctx)
		connect.AssertEqual(t, consent.TeamChargesOff, true)
		connect.AssertEqual(t, consent.VisitorPays, "required")
		connect.AssertEqual(t, consent.ConsentRequired, true)
		connect.AssertEqual(t, consent.AcceptChargeUnavailable, false)
		for _, acceptCharge := range []*bool{nil, &accepted, &declined} {
			request := testEdgeRequest(site.origin, "nonce")
			request.AcceptCharge = acceptCharge
			if _, err := Authorize(ctx, request, site.visitor); !errors.Is(err, ErrEdgeTeamChargesOff) {
				t.Errorf("a site that requires a charge the team doesn't pay answered %v", err)
			}
		}

		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		consent = site.describe(t, ctx)
		connect.AssertEqual(t, consent.TeamChargesOff, true)
		connect.AssertEqual(t, consent.VisitorPays, "ask")
		request := testEdgeRequest(site.origin, "nonce")
		request.AcceptCharge = &accepted
		if _, err := Authorize(ctx, request, site.visitor); !errors.Is(err, ErrEdgeTeamChargesOff) {
			t.Errorf("an approval that lets the team pay answered %v", err)
		}
		for _, acceptCharge := range []*bool{nil, &declined} {
			response, err := testEdgeRedeem(ctx, site.origin, site.consent(t, ctx, acceptCharge))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, response.IdToken != "", true)
			connect.AssertEqual(t, response.ChargeGrant, "")
		}
		site.checkTeamPaysNothing(t, ctx, 1)

		connect.AssertEqual(t, site.setCharges(ctx, true, func() {}), nil)
		consent = site.describe(t, ctx)
		connect.AssertEqual(t, consent.TeamChargesOff, false)
		connect.AssertEqual(t, consent.ConsentRequired, true)
		site.checkTeamPaysNothing(t, ctx, 1)
		connect.AssertEqual(t, site.signIn(t, ctx).ChargeGrant != "", true)
	})
}

// The page reads the refusal's own code.
func TestTeamChargesOffHasItsOwnCode(t *testing.T) {
	w := httptest.NewRecorder()
	writeGrantError(w, ErrEdgeTeamChargesOff)
	var body struct {
		Error string `json:"error"`
	}
	connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), &body), nil)
	connect.AssertEqual(t, w.Code, http.StatusForbidden)
	connect.AssertEqual(t, body.Error, "team_charges_off")
}

// The sign-in first: it has written its grant and not committed when the setting is turned off. The change waits for
// it, and ends the grant.
func TestTurningOffEndsTheChargeOfTheSignInBesideIt(t *testing.T) {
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
		changed := make(chan error, 1)
		go func() { changed <- site.setCharges(ctx, false, func() {}) }()
		testWaitForLockOn(t, ctx, "network_team")
		close(release)
		connect.AssertEqual(t, <-exchanged, nil)
		connect.AssertEqual(t, <-changed, nil)
		site.checkTeamPaysNothing(t, ctx, 1)
	})
}

// The change first: it is written and not committed when a sign-in, whose code is redeemed already, comes to write its
// grant. The sign-in waits for it and writes none. A site that requires the charge refuses it, and one that only asks
// signs the visitor in and pays itself.
func TestASignInBesideTheTurningOffWritesNoCharge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		site := newChargeTeamSite(t, ctx)
		for _, visitorPays := range []protocol.AclVisitorPays{protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK} {
			site.setVisitorPays(visitorPays)
			connect.AssertEqual(t, site.setCharges(ctx, true, func() {}), nil)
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

			type answer struct {
				chargeGrant string
				err         error
			}
			signedIn := make(chan *answer, 1)
			connect.AssertEqual(t, site.setCharges(ctx, false, func() {
				go func() {
					found := &answer{}
					server.HandleError(func() {
						found.chargeGrant, found.err = completeEdgeSignIn(ctx, origin, endpoint, visitor, codeStr, code, true)
					}, func(failure error) { found.err = failure })
					signedIn <- found
				}()
				testWaitForLockOn(t, ctx, "network_team")
			}), nil)
			found := <-signedIn
			connect.AssertEqual(t, found.chargeGrant, "")
			if visitorPays == protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED {
				if !errors.Is(found.err, ErrInvalidCode) {
					t.Errorf("a site that requires the charge answered %v", found.err)
				}
			} else {
				connect.AssertEqual(t, found.err, nil)
			}
			site.checkTeamPaysNothing(t, ctx, 0)
		}
	})
}

// A consent given before the turning off is worth nothing once the team pays again: its code writes no grant.
func TestAConsentDoesNotOutliveTheTurningOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		site := newChargeTeamSite(t, ctx)
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		accepted := true
		codeStr := site.consent(t, ctx, &accepted)
		connect.AssertEqual(t, site.setCharges(ctx, false, func() {}), nil)
		connect.AssertEqual(t, site.setCharges(ctx, true, func() {}), nil)
		response, err := testEdgeRedeem(ctx, site.origin, codeStr)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, response.ChargeGrant, "")
		site.checkTeamPaysNothing(t, ctx, 0)

		grantId := func() sidecar.Id {
			claims, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
			connect.AssertEqual(t, err, nil)
			return claims.GrantId
		}()
		connect.AssertEqual(t, testChargeMarkTtl(t, ctx, grantId), time.Duration(0))
	})
}
