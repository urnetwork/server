//go:build sidecar_pending

package model

// §7.6's team IdPs (TEAM-M6-05), on Postgres with MG6.

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// An issuer is an https URL whose host is public, with no user, query or
// fragment; an address is public unless loopback, private, link-local, shared,
// unspecified, reserved, or one that carries an ipv4 address to translate to.
func TestValidNetworkIdpIssuer(t *testing.T) {
	connect.AssertEqual(t, ValidNetworkIdpIssuer("https://idp.example"), nil)
	connect.AssertEqual(t, ValidNetworkIdpIssuer("https://idp.example/tenant/v2"), nil)
	for _, refused := range []string{
		"",
		"http://idp.example",
		"https://idp.example?x=1",
		"https://idp.example#frag",
		"https://user@idp.example",
		"https://127.0.0.1",
		"https://10.0.0.8",
		"https://[::1]",
		"https://169.254.169.254",
		"https://100.64.0.1",
		"ftp://idp.example",
	} {
		if ValidNetworkIdpIssuer(refused) == nil {
			t.Errorf("issuer %q passed", refused)
		}
	}
	connect.AssertEqual(t, NetworkIdpPublicAddress(netip.MustParseAddr("203.0.113.9")), true)
	connect.AssertEqual(t, NetworkIdpPublicAddress(netip.MustParseAddr("2001:db8::9")), true)
	for _, address := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.1.1", "::1", "fe80::1", "0.0.0.0", "::ffff:10.0.0.1",
		"0.1.2.3", "192.0.0.8", "198.18.0.1", "240.0.0.1", "255.255.255.255", "::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::a00:1", "2002:a00:1::1", "2001:0:a00:1::1", "fec0::1",
		"64:ff9b::a9fe:a9fe%eth0", "2002:a00:1::1%eth0", "fec0::1%1", "::%lo", "2001:db8::9%eth0"} {
		if NetworkIdpPublicAddress(netip.MustParseAddr(address)) {
			t.Errorf("address %s is public", address)
		}
	}
}

// A domain the team holds verified.
func testWriteTeamDomain(ctx context.Context, networkId server.Id, domain string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, 'synthetic-challenge', $3, $3)`,
			networkId, domain, server.NowUtc(),
		))
	})
}

// The Owner's session of a team, with the tier check passed.
func newTestIdpTeam(t testing.TB, ctx context.Context) (networkId server.Id, ownerSession *session.ClientSession) {
	t.Helper()
	networkId, _ = newTestSignInTeam(t, ctx, false)
	testPutTeamTier(ctx, networkId, server.NowUtc())
	ownerUserId := server.NewId()
	Testing_CreateNetwork(ctx, server.NewId(), "owner-"+ownerUserId.String(), ownerUserId)
	member := addTestSignInMember(t, ctx, networkId, ownerUserId, NetworkMemberRoleOwner, false)
	byJwt := session.NewByJwt(networkId, ownerUserId, "team", false, false)
	byJwt.MemberId = &member.MemberId
	ownerSession = session.NewLocalClientSession(ctx, "192.0.2.10:1", byJwt)
	t.Cleanup(ownerSession.Cancel)
	t.Cleanup(Testing_SetNetworkIdpRequireTeamTier(func(ctx context.Context, networkId server.Id) error { return nil }))
	return
}

// A client secret is sealed under the vault key, bound to its idp_id, and
// opens again; with no vault key an IdP of either kind is refused; a personal
// network has none.
func TestCreateNetworkIdpSealsTheSecret(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestIdpTeam(t, ctx)
		key := bytes.Repeat([]byte{7}, 32)
		restore := Testing_SetNetworkIdpSecretKey(key)
		defer restore()

		secret := "synthetic-idp-secret-4f1e"
		result, err := CreateNetworkIdp(&CreateNetworkIdpArgs{
			Issuer: "https://idp.example", ClientId: "synthetic-client", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: secret,
		}, ownerSession)
		if err != nil || result.Error != nil || result.IdpId == nil {
			t.Fatalf("create: %v %+v", err, result)
		}
		idp := GetNetworkIdp(ctx, *result.IdpId)
		if idp == nil || idp.NetworkId != networkId {
			t.Fatal("no IdP row")
		}
		if bytes.Contains(idp.clientSecretCiphertext, []byte(secret)) {
			t.Fatal("the secret is stored in the clear")
		}
		opened, err := idp.ClientSecret()
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, opened, secret)
		// the sealed secret opens for its own row only
		moved := *idp
		moved.IdpId = server.NewId()
		if _, err := moved.ClientSecret(); err == nil {
			t.Fatal("a sealed secret opened for another IdP")
		}

		Testing_SetNetworkIdpSecretKey(nil)
		for _, args := range []*CreateNetworkIdpArgs{
			{Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: secret},
			{Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthPrivateKeyJwt},
			{Issuer: "http://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthPrivateKeyJwt},
			{Issuer: "https://idp.example", ClientId: "c", ClientAuth: "client_secret_basic"},
		} {
			result, err := CreateNetworkIdp(args, ownerSession)
			if err != nil || result.Error == nil {
				t.Errorf("an IdP that cannot be honored was added: %v %+v", err, result)
			}
		}

		personalUserId, personalNetworkId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, personalNetworkId, "personal", personalUserId)
		personalSession := session.NewLocalClientSession(ctx, "192.0.2.11:1", session.NewByJwt(personalNetworkId, personalUserId, "personal", false, false))
		defer personalSession.Cancel()
		Testing_SetNetworkIdpSecretKey(key)
		result, err = CreateNetworkIdp(&CreateNetworkIdpArgs{
			Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: secret,
		}, personalSession)
		if err != nil || result.Error == nil {
			t.Fatalf("a personal network took an IdP: %v %+v", err, result)
		}
	})
}

// §7.8: a new IdP owes the team's Owners and Admins the network authority
// notice, at their own sign-in addresses; a Member, a pending Admin and the
// team's owner of record, who never signs in, get none, and a refused IdP owes
// nothing.
func TestANewIdpOwesOwnersAndAdminsItsNotice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestIdpTeam(t, ctx)
		defer Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{7}, 32))()
		userAuthOf := func(userId server.Id) (userAuth string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT user_auth FROM network_user WHERE user_id = $1`, userId).Scan(&userAuth))
			})
			return
		}
		addMember := func(role NetworkMemberRole, pending bool) string {
			userId := server.NewId()
			userAuth := Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
			addTestSignInMember(t, ctx, networkId, userId, role, pending)
			return userAuth
		}
		adminUserAuth := addMember(NetworkMemberRoleAdmin, false)
		addMember(NetworkMemberRoleMember, false)
		addMember(NetworkMemberRoleAdmin, true)

		refused, err := CreateNetworkIdp(&CreateNetworkIdpArgs{
			Issuer: "http://idp.example", ClientId: "synthetic-client", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: "synthetic-idp-secret-4f1e",
		}, ownerSession)
		if err != nil || refused.Error == nil {
			t.Fatalf("an http issuer was added: %v %+v", err, refused)
		}
		connect.AssertEqual(t, len(unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName)), 0)

		result, err := CreateNetworkIdp(&CreateNetworkIdpArgs{
			Issuer: "https://idp.example", ClientId: "synthetic-client", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: "synthetic-idp-secret-4f1e",
		}, ownerSession)
		if err != nil || result.Error != nil {
			t.Fatalf("create: %v %+v", err, result)
		}
		got := map[string]bool{}
		for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
			got[notice.userAuth] = true
			changes := notice.changes(t)
			if len(changes) != 1 || changes[0]["action"] != SecurityNetworkAuthorityIdp {
				t.Fatalf("the notice: %s", notice.templateJson)
			}
			if strings.Contains(notice.templateJson, "idp.example") || strings.Contains(notice.templateJson, "synthetic") {
				t.Fatalf("the notice names the IdP: %s", notice.templateJson)
			}
		}
		want := map[string]bool{userAuthOf(ownerSession.ByJwt.UserId): true, adminUserAuth: true}
		if len(got) != len(want) {
			t.Fatalf("notices to %v, want %v", got, want)
		}
		for userAuth := range want {
			if !got[userAuth] {
				t.Fatalf("no notice to %s: %v", userAuth, got)
			}
		}
	})
}

// An identity links once: again to the same user changes nothing, to another
// user is refused.
func TestLinkIdpIdentityOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		idpId, userId, otherUserId := server.NewId(), server.NewId(), server.NewId()
		connect.AssertEqual(t, LinkIdpIdentity(ctx, idpId, "sub-1", userId), nil)
		connect.AssertEqual(t, LinkIdpIdentity(ctx, idpId, "sub-1", userId), nil)
		connect.AssertEqual(t, LinkIdpIdentity(ctx, idpId, "sub-1", otherUserId), ErrIdpIdentityLinkedElsewhere)
		// another IdP's same sub is another identity
		connect.AssertEqual(t, LinkIdpIdentity(ctx, server.NewId(), "sub-1", otherUserId), nil)
	})
}

// §22.7's JIT: an identity with no linked user, whatever email it asserts,
// links to no one and makes no member; once the user's own sign-in began the
// flow it links, and the first sign-in makes a pending member whose
// reauth_deadline is a window on; a sub of another IdP is another identity.
func TestSsoLoginLinksOnlyAfterTheUsersOwnSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		testWriteTeamDomain(ctx, teamId, "team.example")
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(ctx, teamId), NetworkId: teamId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		passwordUserId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "password-account", passwordUserId)
		identity := &NetworkOidcIdentity{Sub: "employee-7", Email: "employee@team.example", EmailVerified: true}
		settings := DefaultNetworkIdpSettings()
		now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
		resolve := func(idp *NetworkIdp, linkingUserId *server.Id) (login *NetworkSsoLogin, err error) {
			server.Tx(ctx, func(tx server.PgTx) {
				login, err = ResolveNetworkSsoLoginInTx(ctx, tx, idp, identity, linkingUserId, now, settings)
			})
			return
		}

		// an address of no domain the team holds verified begins nothing, for a
		// person who signed in to their own account neither
		otherTeamId, _ := newTestSignInTeam(t, ctx, false)
		testWriteTeamDomain(ctx, otherTeamId, "other-team.example")
		teamAddress := identity.Email
		for _, address := range []string{"", "employee", "employee@public.example", "employee@sub.team.example", "employee@other-team.example"} {
			identity.Email = address
			for _, linkingUserId := range []*server.Id{nil, &passwordUserId} {
				if _, err := resolve(idp, linkingUserId); err != ErrNetworkSsoOtherAddress {
					t.Fatalf("an identity of %q began a sign-in: %v", address, err)
				}
			}
		}
		if GetNetworkMemberOfUser(ctx, teamId, passwordUserId) != nil {
			t.Fatal("an identity of another address made a member")
		}
		identity.Email = teamAddress

		if _, err := resolve(idp, nil); err != ErrNetworkSsoLinkRequired {
			t.Fatalf("an unlinked identity signed in: %v", err)
		}
		if GetNetworkMemberOfUser(ctx, teamId, passwordUserId) != nil {
			t.Fatal("an email made a member")
		}

		login, err := resolve(idp, &passwordUserId)
		if err != nil || !login.Linked || !login.Pending || login.UserId != passwordUserId || login.NetworkId != teamId {
			t.Fatalf("the user's own sign-in: %v %+v", err, login)
		}
		member := GetNetworkMemberOfUser(ctx, teamId, passwordUserId)
		if member == nil || !member.Pending || member.ReauthDeadline == nil || !member.ReauthDeadline.Equal(now.Add(settings.ReauthWindow)) {
			t.Fatalf("the JIT member: %+v", member)
		}
		// a pending member signs in to nothing
		if ResolveNetworkSignIn(ctx, passwordUserId, teamId, now) != nil {
			t.Fatal("a pending member signed in")
		}

		// the identity is linked now: no linking user needed
		login, err = resolve(idp, nil)
		if err != nil || login.Linked || login.UserId != passwordUserId {
			t.Fatalf("a linked identity: %v %+v", err, login)
		}

		// by its sub alone, whatever address the IdP gives it by now
		identity.Email = "renamed@public.example"
		if login, err = resolve(idp, nil); err != nil || login.UserId != passwordUserId {
			t.Fatalf("a linked identity with a new address: %v %+v", err, login)
		}
		identity.Email = teamAddress

		// another IdP's same sub links to no one
		otherIdp := &NetworkIdp{IdpId: testSsoRequiredIdp(ctx, teamId), NetworkId: teamId, Issuer: "https://other.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		if _, err := resolve(otherIdp, nil); err != ErrNetworkSsoLinkRequired {
			t.Fatalf("another IdP's sub reached the user: %v", err)
		}
	})
}

// A sign-in whose IdP the team removed while the IdP answered does nothing: the
// identity links to nobody and makes no member, and a member it was linked to
// gets no new deadline.
func TestSsoLoginAtAGoneIdpDoesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(ctx, teamId), NetworkId: teamId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		memberId, newcomerId := server.NewId(), server.NewId()
		for _, userId := range []server.Id{memberId, newcomerId} {
			Testing_CreateNetwork(ctx, server.NewId(), "account-"+userId.String(), userId)
		}
		addTestSignInMember(t, ctx, teamId, memberId, NetworkMemberRoleMember, false)
		testSsoRequiredLink(ctx, idp.IdpId, memberId)
		// as the callback read the IdP, before it was removed
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp WHERE idp_id = $1`, idp.IdpId))
		})
		for sub, linkingUserId := range map[string]*server.Id{
			"synthetic-subject-" + memberId.String(): nil,
			"synthetic-newcomer":                     &newcomerId,
		} {
			var err error
			server.Tx(ctx, func(tx server.PgTx) {
				_, err = ResolveNetworkSsoLoginInTx(ctx, tx, idp, &NetworkOidcIdentity{Sub: sub}, linkingUserId, server.NowUtc(), DefaultNetworkIdpSettings())
			})
			if err != ErrNetworkSsoProviderGone {
				t.Errorf("a sign-in as %s at a removed IdP: %v", sub, err)
			}
		}
		if member := GetNetworkMemberOfUser(ctx, teamId, memberId); member == nil || member.ReauthDeadline != nil {
			t.Errorf("a removed IdP moved the member's deadline: %+v", member)
		}
		if member := GetNetworkMemberOfUser(ctx, teamId, newcomerId); member != nil {
			t.Errorf("a removed IdP made a member: %+v", member)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if _, linked := IdpIdentityUserInTx(ctx, tx, idp.IdpId, "synthetic-newcomer"); linked {
				t.Error("a removed IdP's identity was linked")
			}
		})
	})
}

// reauth_deadline bounds access: a member signs in before it and not at it,
// on a fixed clock.
func TestReauthDeadlineBoundsAccess(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		userId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "member", userId)
		member := addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleMember, false)
		deadline := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, member.MemberId, deadline))
		})
		if ResolveNetworkSignIn(ctx, userId, teamId, deadline.Add(-time.Second)) == nil {
			t.Fatal("a member was refused before its deadline")
		}
		if ResolveNetworkSignIn(ctx, userId, teamId, deadline) != nil {
			t.Fatal("a member signed in at its deadline")
		}
	})
}

// An SSO-required team refuses every sign-in but its IdP's.
func TestSsoRequiredTeamRefusesOtherSignIns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, true)
		userId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "member", userId)
		addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleMember, false)
		if _, _, err := MintNetworkSignIn(ctx, userId, teamId, "network_switch", false); err != ErrNetworkSsoRequired {
			t.Fatalf("a password session switched into an SSO-required team: %v", err)
		}
		testSsoRequiredLink(ctx, testSsoRequiredIdp(ctx, teamId), userId)
		signed, signIn, err := MintNetworkSignIn(ctx, userId, teamId, "sso", true)
		if err != nil || signIn == nil || signed == "" {
			t.Fatalf("the IdP's sign-in: %v", err)
		}
	})
}

// The IdP a session signed in through is gone, and the team requires another: the session, which names no IdP, is not
// that one's. It proves no IdP sign-in, as a site of the team's asks for one, nor does a sign-in whose IdP went as it
// was minted, until the person signs in through the IdP the team has. The access the session holds stays.
func TestASessionOfAGoneIdpIsNotTheNextOnes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, true)
		userId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "member", userId)
		addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleMember, false)
		goneIdpId := testSsoRequiredIdp(ctx, teamId)
		testSsoRequiredLink(ctx, goneIdpId, userId)
		signed, _, err := MintNetworkSignIn(ctx, userId, teamId, session.NetworkSsoSessionKind, true)
		if err != nil {
			t.Fatal(err)
		}
		byJwt, err := session.ParseByJwt(ctx, signed)
		if err != nil {
			t.Fatal(err)
		}
		check := func(when string, want bool) {
			t.Helper()
			through, err := byJwt.AuthenticatedWithTeamIdp(ctx)
			if err != nil || through != want {
				t.Errorf("%s: the session is the team's IdP's: %t %v, want %t", when, through, err, want)
			}
			// nor does it become the person's own, which reaches what they have beside the team
			if given, err := byJwt.GivenByTeamIdp(ctx); err != nil || !given {
				t.Errorf("%s: the session passes for the person's own: %v", when, err)
			}
			if _, _, err := MintNetworkSignIn(ctx, userId, teamId, session.NetworkSsoSessionKind, true); (err == nil) != want || (err != nil && !session.IsTeamSsoRequired(err)) {
				t.Errorf("%s: a further sign-in: %v, want one %t", when, err, want)
			}
			if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil {
				t.Errorf("%s: the session itself: %v", when, err)
			}
		}
		check("its IdP there", true)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp_identity WHERE idp_id = $1`, goneIdpId))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp WHERE idp_id = $1`, goneIdpId))
		})
		nextIdpId := testSsoRequiredIdp(ctx, teamId)
		check("its IdP gone", false)
		testSsoRequiredLink(ctx, nextIdpId, userId)
		check("signed in through the next", true)
	})
}
