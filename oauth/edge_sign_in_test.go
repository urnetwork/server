package oauth

// Sign-in at the TLS edge for outside accounts (edge_sign_in.go; owner decisions 811 to 813): accounts admits an
// outside account and refuses a guest; invited admits a listed verified email and refuses another; the ID token's
// claims per audience; remembered consent, skipped on the next sign-in and asked again for more; accept_charge's
// rules; a code of another audience redeems nothing; the signing-in client; and what the consent page reads.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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

// An endpoint of the given audience and visitor_pays.
func testEdgeEndpoint(audience protocol.AclAudience, visitorPays protocol.AclVisitorPays) *EdgeEndpoint {
	return &EdgeEndpoint{Audience: audience, VisitorPays: visitorPays}
}

// A personal network whose owner holds email as its one email sign-in, verified or not, and that owner signed in to
// it.
func testEdgeAccount(t testing.TB, ctx context.Context, email string, verified bool) (server.Id, *AuthorizingUser) {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	networkName := "edge-" + networkId.String()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type, user_auth, verified) VALUES ($1, 'edge-visitor', 'password', $2, $3)`,
			userId,
			email,
			verified,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user_auth_password (user_id, user_auth, auth_type, verified) VALUES ($1, $2, 'email', $3)`,
			userId,
			email,
			verified,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
			networkId,
			networkName,
			userId,
		))
	})
	return networkId, &AuthorizingUser{UserId: userId, NetworkId: networkId, NetworkName: networkName, AuthTime: server.NowUtc(), ClientAddr: testEdgeVisitorAddr}
}

// A synthetic email of the test's own, unique to it.
func testEdgeEmail(name string) string {
	return name + "-" + strings.ToLower(server.NewId().String()) + "@mail.example"
}

// The scope entries an unredeemed code carries.
func testEdgeCodeScopes(t testing.TB, ctx context.Context, code string) []string {
	t.Helper()
	var scope string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT scope FROM oauth_authorization_code WHERE code_hash = $1`, tokenHash(code)).Scan(&scope))
	})
	return ParseScope(scope)
}

// The keys an ID token's payload holds, read without verifying it.
func testEdgeTokenKeys(t testing.TB, idToken string) map[string]any {
	t.Helper()
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		t.Fatalf("no compact jwt")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

// Authorizes and redeems one sign-in, answering the verified claims and the raw token.
func testEdgeSignIn(t testing.TB, ctx context.Context, origin string, request *AuthorizationRequest, user *AuthorizingUser) (*EdgeIdTokenClaims, string) {
	t.Helper()
	code, err := Authorize(ctx, request, user)
	if err != nil {
		t.Fatal(err)
	}
	response, err := testEdgeRedeem(ctx, origin, code)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyEdgeIdToken(response.IdToken, origin, request.Nonce, server.NowUtc())
	if err != nil {
		t.Fatal(err)
	}
	return claims, response.IdToken
}

// Under accounts an outside account signs in: the token names the visitor's own user as sub, its own network and that
// network's name, with no ur_user_id and, for a person's own sign-in, no ur_client_id; the site's owner signs in the
// same way, as an account.
func TestEdgeSignInAccountsAdmitsAnOutsideAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, siteOwner := testEdgeNetwork(t, ctx)
		visitorNetworkId, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))

		claims, idToken := testEdgeSignIn(t, ctx, origin, testEdgeRequest(origin, "nonce-a"), visitor)
		connect.AssertEqual(t, claims.Subject, visitor.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, visitorNetworkId)
		connect.AssertEqual(t, claims.NetworkName, "edge-"+visitorNetworkId.String())
		connect.AssertEqual(t, []string(claims.Audience), []string{origin})
		connect.AssertEqual(t, claims.UrUserId == nil, true)
		connect.AssertEqual(t, claims.UrClientId == nil, true)
		keys := testEdgeTokenKeys(t, idToken)
		for _, key := range []string{"ur_client_id", "ur_user_id"} {
			if _, present := keys[key]; present {
				t.Errorf("an accounts token of a sign-in with no client carries %s", key)
			}
		}

		// the site's own owner is an account too
		claims, _ = testEdgeSignIn(t, ctx, origin, testEdgeRequest(origin, "nonce-o"), siteOwner)
		connect.AssertEqual(t, claims.Subject, siteOwner.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, siteNetworkId)
	})
}

// Under accounts a guest is refused with the reason that tells it what to do: a guest's credential, a lag.dev guest's
// credential, a lag.dev guest network's user and a legacy guest account with no sign-in method alike. No visitor, and
// an account naming a network it does not sign in to, are refused too.
func TestEdgeSignInAccountsRefusesAGuest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, _ := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))

		guest := *visitor
		guest.GuestMode = true
		lagClaim := *visitor
		lagClaim.edgeCredential = &session.ByJwt{NetworkId: visitor.NetworkId, UserId: visitor.UserId, LagGuest: true}
		now := server.NowUtc()
		lagGuest := model.CreateLagGuestNetwork(ctx, now, now.Add(time.Hour))
		lagGuestUser := &AuthorizingUser{UserId: lagGuest.UserId, NetworkId: lagGuest.NetworkId, AuthTime: now}
		legacyNetworkId, legacyUserId := server.NewId(), server.NewId()
		model.Testing_CreateLegacyGuestNetwork(ctx, legacyNetworkId, legacyUserId)
		legacyGuest := &AuthorizingUser{UserId: legacyUserId, NetworkId: legacyNetworkId, AuthTime: now}
		for _, user := range []*AuthorizingUser{&guest, &lagClaim, lagGuestUser, legacyGuest} {
			_, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), user)
			connect.AssertEqual(t, errors.Is(err, errUnauthorizedGuestNetwork), true)
		}

		_, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), nil)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
		elsewhere := *visitor
		elsewhere.NetworkId = siteNetworkId
		_, err = Authorize(ctx, testEdgeRequest(origin, "nonce"), &elsewhere)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
	})
}

// Under invited a visitor one of whose verified emails the front's list names signs in, whatever the case of the
// list's email, and its token names the visitor's own user and network as under accounts.
func TestEdgeSignInInvitedAdmitsAListedEmail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, _ := testEdgeNetwork(t, ctx)
		email := testEdgeEmail("invited")
		visitorNetworkId, visitor := testEdgeAccount(t, ctx, email, true)
		origin := source.add("club.net1.root.example", siteNetworkId, "club", false)
		source.setEndpoint(siteNetworkId, "club", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_INVITED, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))

		request := testEdgeRequest(origin, "nonce-i")
		request.UrInvites = []string{
			sidecar.TlsInviteHash(origin, testEdgeEmail("other")),
			sidecar.TlsInviteHash(origin, strings.ToUpper(email)),
		}
		claims, _ := testEdgeSignIn(t, ctx, origin, request, visitor)
		connect.AssertEqual(t, claims.Subject, visitor.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, visitorNetworkId)
		connect.AssertEqual(t, claims.NetworkName, visitor.NetworkName)
		connect.AssertEqual(t, claims.UrUserId == nil, true)
	})
}

// Under invited the visitor is refused not_invited where the list names none of its verified emails: another email's
// hash, its email hashed for another origin, its own email unverified, and no list at all. A list longer than
// InviteMaxCount, or a value that is no invite's hash, is a malformed request. No refusal's text names the email or a
// hash.
func TestEdgeSignInInvitedRefusesAnother(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, _ := testEdgeNetwork(t, ctx)
		email := testEdgeEmail("listed")
		_, visitor := testEdgeAccount(t, ctx, email, true)
		unverifiedEmail := testEdgeEmail("unverified")
		_, unverified := testEdgeAccount(t, ctx, unverifiedEmail, false)
		origin := source.add("club.net1.root.example", siteNetworkId, "club", false)
		source.setEndpoint(siteNetworkId, "club", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_INVITED, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))

		for _, c := range []struct {
			user    *AuthorizingUser
			invites []string
		}{
			{user: visitor, invites: []string{sidecar.TlsInviteHash(origin, testEdgeEmail("other"))}},
			{user: visitor, invites: []string{sidecar.TlsInviteHash("https://club.net1.root.example:8443", email)}},
			{user: visitor, invites: nil},
			{user: unverified, invites: []string{sidecar.TlsInviteHash(origin, unverifiedEmail)}},
		} {
			request := testEdgeRequest(origin, "nonce")
			request.UrInvites = c.invites
			_, err := Authorize(ctx, request, c.user)
			if !errors.Is(err, ErrEdgeVisitorNotInvited) {
				t.Fatalf("an uninvited visitor: %v", err)
			}
			for _, secret := range append([]string{email, unverifiedEmail}, c.invites...) {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("a refusal names an email or a hash")
				}
			}
		}

		listed := sidecar.TlsInviteHash(origin, email)
		tooMany := []string{}
		for range DefaultEdgeLoginSettings().InviteMaxCount {
			tooMany = append(tooMany, sidecar.TlsInviteHash(origin, testEdgeEmail("filler")))
		}
		tooMany = append(tooMany, listed)
		for _, invites := range [][]string{
			tooMany,
			{listed, "not-a-hash"},
			{listed, base64.RawURLEncoding.EncodeToString(make([]byte, 32))},
		} {
			request := testEdgeRequest(origin, "nonce")
			request.UrInvites = invites
			_, err := Authorize(ctx, request, visitor)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
		}
		// at the limit, the listed email still signs in
		request := testEdgeRequest(origin, "nonce")
		request.UrInvites = tooMany[1:]
		_, err := Authorize(ctx, request, visitor)
		connect.AssertEqual(t, err, nil)
	})
}

// Members' tokens gain ur_user_id and network_name (the plan's reading of §13.7's visitor token, whose sub is a user):
// in a personal network the owner's user, which is also sub, and in a Team the user behind the membership sub names,
// with the Team's name; neither names a client.
func TestEdgeSignInMembersTokenNamesTheUserAndNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		origin := source.add("web.net1.root.example", networkId, "web", true)

		claims, idToken := testEdgeSignIn(t, ctx, origin, testEdgeRequest(origin, "nonce-m"), owner)
		connect.AssertEqual(t, claims.Subject, owner.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, networkId)
		connect.AssertEqual(t, claims.NetworkName, "edge-"+networkId.String())
		connect.AssertEqual(t, *claims.UrUserId, owner.UserId)
		connect.AssertEqual(t, claims.UrClientId == nil, true)
		if _, present := testEdgeTokenKeys(t, idToken)["ur_client_id"]; present {
			t.Fatal("a members token names a client")
		}

		if !server.SidecarMg6Linked() {
			return
		}
		teamId, _ := testEdgeNetwork(t, ctx)
		_, person := testEdgeNetwork(t, ctx)
		var member *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, teamId))
			var err error
			member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
				NetworkId: teamId,
				UserId:    person.UserId,
				Role:      model.NetworkMemberRoleMember,
			})
			server.Raise(err)
		})
		teamOrigin := source.add("wiki.team1.root.example", teamId, "wiki", true)
		claims, _ = testEdgeSignIn(t, ctx, teamOrigin, testEdgeRequest(teamOrigin, "nonce-t"), person)
		connect.AssertEqual(t, claims.Subject, member.MemberId.String())
		connect.AssertEqual(t, claims.NetworkId, teamId)
		connect.AssertEqual(t, claims.NetworkName, "edge-"+teamId.String())
		connect.AssertEqual(t, *claims.UrUserId, person.UserId)
	})
}

// Consent to an accounts origin is asked the first time and remembered once a sign-in redeems: an authorization that
// never redeems remembers nothing, the next consent asks none, prompt=consent asks again, and a grant that starts
// asking accept_charge asks again until a sign-in accepts it. A members origin with nothing to pay never asks, and
// one that asks accept_charge does.
func TestEdgeSignInRemembersConsent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, siteOwner := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		accounts, members := protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclAudience_ACL_AUDIENCE_MEMBERS
		off, ask := protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, off))
		resolved, _, err := resolveEdgeOrigin(ctx, origin)
		if err != nil {
			t.Fatal(err)
		}
		consentRequired := func(user *AuthorizingUser, prompt string) bool {
			t.Helper()
			result, err := describeEdgeConsent(ctx, resolved, testEdgeRequest(origin, "nonce"), user, prompt)
			if err != nil {
				t.Fatal(err)
			}
			return result.ConsentRequired
		}
		signIn := func(user *AuthorizingUser, acceptCharge *bool) {
			t.Helper()
			request := testEdgeRequest(origin, "nonce")
			request.AcceptCharge = acceptCharge
			testEdgeSignIn(t, ctx, origin, request, user)
		}

		connect.AssertEqual(t, consentRequired(visitor, ""), true)
		// an authorization never redeemed remembers nothing
		if _, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), visitor); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, consentRequired(visitor, ""), true)
		signIn(visitor, nil)
		connect.AssertEqual(t, consentRequired(visitor, ""), false)
		connect.AssertEqual(t, consentRequired(visitor, "consent"), true)
		remembered := model.GetTlsSignIn(ctx, visitor.UserId, origin)
		if remembered == nil || remembered.NetworkId != visitor.NetworkId || remembered.AcceptCharge || remembered.ClientId != nil {
			t.Fatalf("the remembered sign-in %+v", remembered)
		}

		// the grant starts asking accept_charge: more than was consented
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, ask))
		connect.AssertEqual(t, consentRequired(visitor, ""), true)
		declined := false
		signIn(visitor, &declined)
		connect.AssertEqual(t, consentRequired(visitor, ""), true)
		accepted := true
		signIn(visitor, &accepted)
		connect.AssertEqual(t, consentRequired(visitor, ""), false)
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, visitor.UserId, origin).AcceptCharge, true)

		// members with nothing to pay are never asked, and nothing is remembered for them; asked to pay, they are
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(members, off))
		connect.AssertEqual(t, consentRequired(siteOwner, ""), false)
		signIn(siteOwner, nil)
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, siteOwner.UserId, origin) == nil, true)
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(members, ask))
		connect.AssertEqual(t, consentRequired(siteOwner, ""), true)
	})
}

// A remembered sign-in covers a later one of the same network that asks no more; another network, or accept_charge
// it never consented to, asks again; none remembered always asks.
func TestEdgeSignInRememberedConsentCoversOnlyWhatItHeld(t *testing.T) {
	networkId := server.NewId()
	visitor := &edgeVisitor{audience: EdgeAudienceAccounts, networkId: networkId}
	off := testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)
	ask := testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
	required := testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED)
	for _, c := range []struct {
		remembered *model.TlsSignIn
		endpoint   *EdgeEndpoint
		satisfies  bool
	}{
		{remembered: nil, endpoint: off},
		{remembered: &model.TlsSignIn{NetworkId: networkId}, endpoint: off, satisfies: true},
		{remembered: &model.TlsSignIn{NetworkId: server.NewId()}, endpoint: off},
		{remembered: &model.TlsSignIn{NetworkId: networkId}, endpoint: ask},
		{remembered: &model.TlsSignIn{NetworkId: networkId}, endpoint: required},
		{remembered: &model.TlsSignIn{NetworkId: networkId, AcceptCharge: true}, endpoint: ask, satisfies: true},
		{remembered: &model.TlsSignIn{NetworkId: networkId, AcceptCharge: true}, endpoint: required, satisfies: true},
		{remembered: &model.TlsSignIn{NetworkId: server.NewId(), AcceptCharge: true}, endpoint: required},
	} {
		if satisfies := edgeRememberedSatisfies(c.remembered, c.endpoint, visitor); satisfies != c.satisfies {
			t.Errorf("remembered %+v under %+v: %t", c.remembered, c.endpoint, satisfies)
		}
	}
}

// accept_charge (§7.8's charge row): refused where the grant asks none; under required, refused unless accepted, by
// the page or by a remembered sign-in when the page states none; declined by the page under ask. The code carries
// exactly what was accepted, and its redemption remembers it.
func TestEdgeSignInAcceptChargeRules(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, _ := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		accounts := protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS
		accepted, declined := true, false
		authorize := func(acceptCharge *bool) (string, error) {
			request := testEdgeRequest(origin, "nonce")
			request.AcceptCharge = acceptCharge
			return Authorize(ctx, request, visitor)
		}
		accepts := func(code string) bool {
			return slices.Contains(testEdgeCodeScopes(t, ctx, code), edgeAcceptChargeScope)
		}

		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		_, err := authorize(&accepted)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
		code, err := authorize(&declined)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, accepts(code), false)
		connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), []string{EdgeScopeOpenid, edgeAudienceScopePrefix + EdgeAudienceAccounts})

		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED))
		for _, acceptCharge := range []*bool{nil, &declined} {
			_, err := authorize(acceptCharge)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeRequired), true)
		}
		code, err = authorize(&accepted)
		if !server.SidecarMg5Linked() {
			// a binary that cannot write a grant's row issues none, so it takes no accept_charge (charge_grant.go)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
		} else {
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, accepts(code), true)
		}

		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK))
		code, err = authorize(&declined)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, accepts(code), false)
		code, err = authorize(nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, accepts(code), false)

		if !server.SidecarMg5Linked() {
			return
		}
		// a redeemed acceptance is remembered, and a later sign-in that states none keeps it, under required too
		code, err = authorize(&accepted)
		connect.AssertEqual(t, err, nil)
		if _, err := testEdgeRedeem(ctx, origin, code); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, visitor.UserId, origin).AcceptCharge, true)
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(accounts, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED))
		code, err = authorize(nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, accepts(code), true)
		// the page's own no declines what was remembered, and under required that refuses
		_, err = authorize(&declined)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeRequired), true)
	})
}

// A code redeems only under the audience it was minted under: an accounts code once the origin is invited or members,
// and a members code once it is accounts, redeem nothing, and each code is spent or refused before any token.
func TestEdgeSignInRefusesACodeOfAnotherAudience(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, siteOwner := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		off := protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF
		accounts := testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, off)

		for _, later := range []*EdgeEndpoint{
			testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_INVITED, off),
			testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_MEMBERS, off),
		} {
			for _, user := range []*AuthorizingUser{visitor, siteOwner} {
				source.setEndpoint(siteNetworkId, "shop", 443, accounts)
				code, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), user)
				if err != nil {
					t.Fatal(err)
				}
				source.setEndpoint(siteNetworkId, "shop", 443, later)
				response, err := testEdgeRedeem(ctx, origin, code)
				if err == nil || response != nil {
					t.Fatalf("an accounts code redeemed under %+v", later)
				}
			}
		}

		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_MEMBERS, off))
		code, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), siteOwner)
		if err != nil {
			t.Fatal(err)
		}
		source.setEndpoint(siteNetworkId, "shop", 443, accounts)
		_, err = testEdgeRedeem(ctx, origin, code)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidCode), true)
	})
}

// A sign-in that names its client carries it on the code to the token's ur_client_id under accounts and to the
// remembered sign-in, while a members token never names one; a person's own sign-in names none (the accounts test).
func TestEdgeSignInRecordsTheSigningInClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, siteOwner := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		clientId := server.NewId()
		withClient := *visitor
		withClient.ClientId = &clientId

		claims, _ := testEdgeSignIn(t, ctx, origin, testEdgeRequest(origin, "nonce-c"), &withClient)
		if claims.UrClientId == nil || *claims.UrClientId != clientId {
			t.Fatalf("the token names client %v", claims.UrClientId)
		}
		remembered := model.GetTlsSignIn(ctx, visitor.UserId, origin)
		if remembered == nil || remembered.ClientId == nil || *remembered.ClientId != clientId {
			t.Fatalf("the remembered sign-in %+v", remembered)
		}

		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_MEMBERS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		ownerWithClient := *siteOwner
		ownerWithClient.ClientId = &clientId
		claims, _ = testEdgeSignIn(t, ctx, origin, testEdgeRequest(origin, "nonce-m"), &ownerWithClient)
		connect.AssertEqual(t, claims.UrClientId == nil, true)
	})
}

// What the consent page reads (DESIGN-UI.md's consent screen; the plan's section 3): the endpoint's name without its
// port and its network's name, the network the site learns, the audience and visitor_pays; a members origin names its
// own network; and a refused visitor gets the refusal, never a consent.
func TestEdgeSignInConsentNamesTheEndpoint(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		siteNetworkId, siteOwner := testEdgeNetwork(t, ctx)
		visitorNetworkId, visitor := testEdgeNetwork(t, ctx)
		bare := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
		ported := bare + ":8443"
		source.setEndpoint(siteNetworkId, "shop", 8443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED))
		source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_MEMBERS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		describe := func(origin string, user *AuthorizingUser) (*ConsentResult, error) {
			resolved, _, err := resolveEdgeOrigin(ctx, origin)
			if err != nil {
				t.Fatal(err)
			}
			return describeEdgeConsent(ctx, resolved, testEdgeRequest(origin, "nonce"), user, "")
		}

		result, err := describe(ported, visitor)
		if !server.SidecarMg5Linked() {
			// a binary that cannot write a grant's row issues none, and a site that requires one signs no one in
			// (charge_grant.go)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
		} else {
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, result.EdgeAudience, EdgeAudienceAccounts)
			connect.AssertEqual(t, result.VisitorPays, "required")
			connect.AssertEqual(t, result.AcceptChargeUnavailable, false)
			connect.AssertEqual(t, result.EndpointName, "shop.net1.root.example")
			connect.AssertEqual(t, result.ClientName, "shop.net1.root.example:8443")
			connect.AssertEqual(t, result.EndpointNetworkName, "edge-"+siteNetworkId.String())
			connect.AssertEqual(t, result.NetworkName, "edge-"+visitorNetworkId.String())
			connect.AssertEqual(t, result.ClientUri, ported)
			connect.AssertEqual(t, result.Scopes, []string{EdgeScopeOpenid})
			connect.AssertEqual(t, result.Issuer, testIssuer)
			connect.AssertEqual(t, result.ConsentRequired, true)
		}

		result, err = describe(bare, siteOwner)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, result.EdgeAudience, EdgeAudienceMembers)
		connect.AssertEqual(t, result.VisitorPays, "")
		connect.AssertEqual(t, result.NetworkName, "edge-"+siteNetworkId.String())
		connect.AssertEqual(t, result.EndpointNetworkName, "edge-"+siteNetworkId.String())
		connect.AssertEqual(t, result.ConsentRequired, false)

		// an outside account on the members origin, and an uninvited one on an invited origin
		_, err = describe(bare, visitor)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
		source.setEndpoint(siteNetworkId, "shop", 8443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_INVITED, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		_, err = describe(ported, visitor)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorNotInvited), true)
	})
}

// The role gate still recognizes an edge sign-in that carries ur_invite and accept_charge, whatever the role, and the
// body stays readable for the handler; a request that is no edge sign-in is not.
func TestIsEdgeSignInRequestTakesInvitesAndAcceptCharge(t *testing.T) {
	origin := "https://club.net1.root.example"
	accepted := true
	body := func(request ConsentRequest) *http.Request {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return httptest.NewRequest(http.MethodPost, "/oauth/authorize", bytes.NewReader(raw))
	}
	edge := ConsentRequest{
		ClientId:            origin,
		RedirectUri:         origin + EdgeCallbackPath,
		ResponseType:        "code",
		Scope:               EdgeScopeOpenid,
		CodeChallenge:       testCodeChallenge(),
		CodeChallengeMethod: PkceMethodS256,
		Nonce:               "nonce",
		UrInvites:           []string{sidecar.TlsInviteHash(origin, "someone@mail.example")},
		AcceptCharge:        &accepted,
	}
	request := body(edge)
	connect.AssertEqual(t, IsEdgeSignInRequest(request), true)
	var reread ConsentRequest
	if err := json.NewDecoder(request.Body).Decode(&reread); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, reread.UrInvites, edge.UrInvites)
	connect.AssertEqual(t, *reread.AcceptCharge, true)

	notEdge := edge
	notEdge.Scope = EdgeScopeOpenid + " mcp:read"
	connect.AssertEqual(t, IsEdgeSignInRequest(body(notEdge)), false)
}
