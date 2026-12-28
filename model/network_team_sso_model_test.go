//go:build sidecar_pending

package model

// §7.6's rule that a team signs in only through its IdP: who may set it, what it asks first, and what it writes.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// network_team.sso_required as the table holds it.
func testSsoRequiredColumn(ctx context.Context, networkId server.Id) (required bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT sso_required FROM network_team WHERE network_id = $1`, networkId).Scan(&required))
	})
	return
}

// The network's sign-in rule admin event actions, oldest first.
func testSsoRequiredEventActions(ctx context.Context, networkId server.Id) []string {
	actions := []string{}
	for _, action := range testAdminEventActions(ctx, networkId) {
		if action == AdminEventActionSsoRequiredOn || action == AdminEventActionSsoRequiredOff {
			actions = append(actions, action)
		}
	}
	return actions
}

// Gives the team one IdP.
func testSsoRequiredIdp(ctx context.Context, networkId server.Id) (idpId server.Id) {
	idpId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
			idpId,
			networkId,
			"https://idp.example",
			"synthetic-client",
			NetworkIdpClientAuthPrivateKeyJwt,
		))
	})
	return
}

// Gives the network the domain, verified since verifyTime and found by no check since.
func testSsoRequiredDomain(ctx context.Context, networkId server.Id, domain string, verifyTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, $3, $4, $4)`,
			networkId,
			domain,
			"synthetic-challenge",
			verifyTime,
		))
	})
}

// Links the user to the IdP as its own sign-in through it does.
func testSsoRequiredLink(ctx context.Context, idpId server.Id, userId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(LinkIdpIdentityInTx(ctx, tx, idpId, "synthetic-subject-"+userId.String(), userId))
	})
}

// Signs the person in to the team through its IdP now: linked there, with the deadline such a sign-in sets.
func testSsoRequiredSignIn(ctx context.Context, networkId server.Id, idpId server.Id, userId server.Id) {
	testSsoRequiredLink(ctx, idpId, userId)
	deadline := server.NowUtc().Add(DefaultNetworkIdpSettings().ReauthWindow)
	testIdpGoneDeadline(ctx, networkId, userId, &deadline)
}

// The caller's call of the rule's route on the Team tier.
func testSsoRequiredCall(clientSession *session.ClientSession, required bool) (*NetworkIdpChangeResult, error) {
	defer Testing_SetNetworkIdpRequireTeamTier(func(ctx context.Context, networkId server.Id) error { return nil })()
	return SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: required}, clientSession)
}

// Sets the rule by the caller, or answers why it was not: "" where it stands as asked.
func testSsoRequiredSet(t testing.TB, clientSession *session.ClientSession, required bool) (refusal string) {
	t.Helper()
	result, err := testSsoRequiredCall(clientSession, required)
	switch {
	case err != nil:
		t.Fatalf("set the rule to %t: %v", required, err)
	case result.Error != nil:
		return result.Error.Message
	case result.Idp.SsoRequired != required || testSsoRequiredColumn(clientSession.Ctx, clientSession.ByJwt.NetworkId) != required:
		t.Fatalf("the rule does not stand at %t: %+v", required, result.Idp)
	}
	return ""
}

// The words of the sign-in rule the network's authority notices carry, oldest first.
func testSsoRequiredNotices(t testing.TB, ctx context.Context, networkId server.Id) []string {
	t.Helper()
	noticed := []string{}
	for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
		for _, change := range notice.changes(t) {
			switch action, _ := change["action"].(string); action {
			case SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoNotRequired, SecurityNetworkAuthoritySsoDomainFailing:
				noticed = append(noticed, action)
			}
		}
	}
	return noticed
}

// The rule waits for an IdP, for a verified domain, which alone leads to it, and for the Owner's own sign-in through
// it; an identity at another team's IdP is not one, nor is one at a later IdP, where no domain leads. Setting it changes the column every sign-in reads, once: a call that changes nothing writes no event and owes
// no notice. Ending it takes no condition.
func TestSsoRequiredWaitsForTheOwnersOwnIdpSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		otherNetworkId, _ := newTestDomainTeam(t, ctx)
		link := func(idpId server.Id) { testSsoRequiredSignIn(ctx, networkId, idpId, ownerSession.ByJwt.UserId) }
		refuse := func(want string) {
			t.Helper()
			if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != want {
				t.Fatalf("requiring the IdP: %q, want %q", refusal, want)
			}
			if testSsoRequiredColumn(ctx, networkId) {
				t.Fatal("a refused call set the rule")
			}
		}

		refuse(networkIdpNoneMessage)
		idpId := testSsoRequiredIdp(ctx, networkId)
		refuse(networkSsoRequiredNoDomainMessage)
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		refuse(networkIdpOwnSignInMessage)
		link(testSsoRequiredIdp(ctx, otherNetworkId))
		refuse(networkIdpOwnSignInMessage)
		laterIdpId := testSsoRequiredIdp(ctx, networkId)
		for !idpId.Less(laterIdpId) {
			laterIdpId = testSsoRequiredIdp(ctx, networkId)
		}
		link(laterIdpId)
		refuse(networkIdpOwnSignInMessage)

		link(idpId)
		for _, step := range []struct {
			required bool
			changed  bool
		}{
			{required: true, changed: true},
			{required: true, changed: false},
			{required: false, changed: true},
			{required: false, changed: false},
		} {
			before := len(testSsoRequiredEventActions(ctx, networkId))
			if refusal := testSsoRequiredSet(t, ownerSession, step.required); refusal != "" {
				t.Fatalf("set the rule to %t: %q", step.required, refusal)
			}
			if changed := before != len(testSsoRequiredEventActions(ctx, networkId)); changed != step.changed {
				t.Fatalf("set the rule to %t: changed %t, want %t", step.required, changed, step.changed)
			}
		}
		connect.AssertEqual(t, testSsoRequiredEventActions(ctx, networkId), []string{
			AdminEventActionSsoRequiredOn,
			AdminEventActionSsoRequiredOff,
		})
		connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, networkId), []string{SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoNotRequired})
	})
}

// Only an Owner's own sign-in sets the rule: an Admin, a Member, a pending Owner, and the Owner's client token, API key
// and unsigned identity are refused, and a refused admin token keeps its use. An Owner's token runs it once.
func TestSsoRequiredIsTheOwnersAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		testSsoRequiredSignIn(ctx, networkId, testSsoRequiredIdp(ctx, networkId), ownerSession.ByJwt.UserId)

		ownerByJwt := ownerSession.ByJwt
		clientId := server.NewId()
		clientToken := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: ownerByJwt.UserId, MemberId: ownerByJwt.MemberId, ClientId: &clientId})
		apiKey := session.Testing_CreateClientSession(ctx, ownerByJwt)
		apiKey.ApiKeyAuthenticated = true
		unsigned := session.Testing_CreateClientSession(ctx, ownerByJwt)
		unsigned.UnsignedIdentity = true
		adminSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false)
		for name, refusedSession := range map[string]*session.ClientSession{
			"an Admin":             adminSession,
			"a Member":             newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false),
			"a pending Owner":      newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, true),
			"a client token":       clientToken,
			"an API key":           apiKey,
			"an unsigned identity": unsigned,
		} {
			if result, err := testSsoRequiredCall(refusedSession, true); err == nil {
				t.Errorf("%s set the rule: %+v", name, result)
			}
		}
		narrowJti, adminJti := server.NewId().String(), server.NewId().String()
		if _, err := testSsoRequiredCall(testAdminCommandSession(t, ctx, ownerSession, []string{"auth_keys"}, narrowJti), true); err == nil {
			t.Error("a token without the all scope set the rule")
		}
		if _, err := testSsoRequiredCall(testAdminCommandSession(t, ctx, adminSession, []string{"all"}, adminJti), true); err == nil {
			t.Error("an Admin's token set the rule")
		}
		for _, refusedJti := range []string{narrowJti, adminJti} {
			if _, found := testAdminTokenUseResult(ctx, refusedJti); found {
				t.Error("a refused token spent its use")
			}
		}
		if testSsoRequiredColumn(ctx, networkId) || len(testSsoRequiredEventActions(ctx, networkId)) != 0 {
			t.Fatal("a refused caller changed the rule")
		}

		jti := server.NewId().String()
		for range 2 {
			if refusal := testSsoRequiredSet(t, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, jti), true); refusal != "" {
				t.Fatalf("the Owner's token: %q", refusal)
			}
		}
		connect.AssertEqual(t, testSsoRequiredEventActions(ctx, networkId), []string{AdminEventActionSsoRequiredOn})
	})
}

// The person whose network became the team has no other account to link from: another Owner, linked at the IdP, cannot
// require it while that person has never signed in through it, and can once they have.
func TestSsoRequiredWaitsForThePersonTheTeamWasMadeFrom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-sso-founder")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerSession := newTestTeamMemberSession(t, ctx, network.networkId, NetworkMemberRoleOwner, false)
		// another Owner with an account of its own holds nothing up
		newTestTeamMemberSession(t, ctx, network.networkId, NetworkMemberRoleOwner, false)
		idpId := testSsoRequiredIdp(ctx, network.networkId)
		testSsoRequiredDomain(ctx, network.networkId, "team.example", server.NowUtc())
		testSsoRequiredSignIn(ctx, network.networkId, idpId, ownerSession.ByJwt.UserId)

		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != networkSsoRequiredFounderMessage || testSsoRequiredColumn(ctx, network.networkId) {
			t.Fatalf("requiring the IdP before the first Owner reached it: %q", refusal)
		}
		testSsoRequiredLink(ctx, idpId, network.userId)
		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
	})
}

// While the rule stands the team's last verified domain is not removed, since nobody could reach the IdP without it;
// one of two is, and an unverified one does not count. Once the rule is stopped the last one goes too.
func TestSsoRequiredKeepsTheLastVerifiedDomain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := newTestDomains()
		networkId, ownerSession, idpId := newTestVerifiedDomain(t, ctx, domains, "team.example")
		testSsoRequiredSignIn(ctx, networkId, idpId, ownerSession.ByJwt.UserId)
		set := func(required bool) {
			t.Helper()
			if refusal := testSsoRequiredSet(t, ownerSession, required); refusal != "" {
				t.Fatalf("set the rule to %t: %q", required, refusal)
			}
		}
		remove := func(domain string, want string) {
			t.Helper()
			result, err := domains.remove(&NetworkDomainArgs{Domain: domain}, ownerSession)
			if err != nil {
				t.Fatal(err)
			}
			message := ""
			if result.Error != nil {
				message = result.Error.Message
			}
			if message != want || result.Removed != (want == "") || (GetNetworkDomain(ctx, networkId, domain) == nil) != (want == "") {
				t.Fatalf("removing %s: %q removed %t, want %q", domain, message, result.Removed, want)
			}
		}

		set(true)
		if added, err := domains.add(&NetworkDomainArgs{Domain: "unverified.example"}, ownerSession); err != nil || added.Error != nil {
			t.Fatalf("add: %v %+v", err, added)
		}
		remove("team.example", networkDomainSsoRequiredMessage)
		remove("unverified.example", "")
		testSsoRequiredDomain(ctx, networkId, "second.example", domains.nowTime())
		remove("team.example", "")
		remove("second.example", networkDomainSsoRequiredMessage)
		if !testSsoRequiredColumn(ctx, networkId) {
			t.Fatal("a domain's removal ended the rule")
		}
		set(false)
		remove("second.example", "")
	})
}

// Owners and Admins hear that the rule is about to end as soon as it rests on failing domains alone, not only at a
// first failed check: when the last domain still found is removed, and when the rule is set on failing ones. A failing
// domain removed from others that fail tells nobody again.
func TestSsoRequiredTellsWhenOnlyFailingDomainsAreLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := newTestDomains()
		networkId, ownerSession, idpId := newTestVerifiedDomain(t, ctx, domains, "team.example")
		testSsoRequiredSignIn(ctx, networkId, idpId, ownerSession.ByJwt.UserId)
		for _, domain := range []string{"second.example", "third.example"} {
			testSsoRequiredDomain(ctx, networkId, domain, domains.nowTime().Add(-9*24*time.Hour))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_domain SET fail_time = $3 WHERE network_id = $1 AND domain = $2`,
					networkId,
					domain,
					domains.nowTime().Add(-5*24*time.Hour),
				))
			})
		}
		want := []string{}
		set := func(required bool, noticed ...string) {
			t.Helper()
			if refusal := testSsoRequiredSet(t, ownerSession, required); refusal != "" {
				t.Fatalf("set the rule to %t: %q", required, refusal)
			}
			want = append(want, noticed...)
			connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, networkId), want)
		}
		remove := func(domain string, noticed ...string) {
			t.Helper()
			if removed, err := domains.remove(&NetworkDomainArgs{Domain: domain}, ownerSession); err != nil || !removed.Removed {
				t.Fatalf("remove %s: %v %+v", domain, err, removed)
			}
			want = append(want, noticed...)
			connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, networkId), want)
		}

		set(true, SecurityNetworkAuthoritySsoRequired)
		remove("team.example", SecurityNetworkAuthoritySsoDomainFailing)
		remove("second.example")
		set(false, SecurityNetworkAuthoritySsoNotRequired)
		set(true, SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoDomainFailing)
	})
}

// A domain's first failed check that crosses the removal of the one still found, or the setting of the rule, waits for
// it: read apart, each would find the other's domain or no rule yet, and nobody would hear that the rule is about to end.
func TestSsoRequiredTellsWhenAFirstFailedCheckCrossesAChange(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, removal := range []bool{true, false} {
			ctx := t.Context()
			domains := newTestDomains()
			networkId, ownerSession, idpId := newTestVerifiedDomain(t, ctx, domains, "team.example")
			testSsoRequiredSignIn(ctx, networkId, idpId, ownerSession.ByJwt.UserId)
			failing, want := "team.example", []string{SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoDomainFailing}
			if removal {
				failing = "second.example"
				testSsoRequiredDomain(ctx, networkId, failing, domains.nowTime())
				if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
					t.Fatalf("require the IdP: %q", refusal)
				}
			}
			var examined *NetworkDomain
			server.Db(ctx, func(conn server.PgConn) {
				examined = getNetworkDomainWithQuery(ctx, conn, networkId, failing, false)
			})
			settled := make(chan any, 1)
			server.Tx(ctx, func(tx server.PgTx) {
				var holderPid int
				server.Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPid))
				if removal {
					// as remove does it
					lockNetworkSsoRuleInTx(ctx, tx, networkId)
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_domain WHERE network_id = $1 AND domain = 'team.example'`, networkId))
					oweSsoRouteFailingInTx(ctx, tx, networkId, domains.nowTime())
				} else {
					// as SetNetworkSsoRequired does it
					change := newNetworkIdpChange(ownerSession)
					change.now = domains.nowTime()
					_, held := change.lockTeamInTx(tx)
					if refusal := change.changeSsoRequiredInTx(tx, true, held); refusal != "" || held {
						t.Errorf("require the IdP: %q, held before %t", refusal, held)
					}
				}
				go func() {
					settled <- server.HandleError(func() { domains.settle(ctx, examined, domains.nowTime(), false) })
				}()
				server.Db(ctx, func(conn server.PgConn) {
					for waits := false; !waits && len(settled) == 0; {
						server.Raise(conn.QueryRow(
							ctx,
							`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`,
							holderPid,
						).Scan(&waits))
					}
				})
			}, server.TxReadCommitted, server.OptNoRetry())
			if err := <-settled; err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, networkId), want)
		}
	})
}

// The record of a team's one domain is deleted while the team requires its IdP. Owners hear of it at the first failed
// check, once; at the drop the rule ends with it, by the system, and the converted Owner, whose last IdP sign-in is 8
// days old, signs in with its password again: no domain is left whose IdP could sign anybody in.
func TestSsoRequiredEndsWithItsLastDomain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-sso-domain")
		created := network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerByJwt, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		idpId := testSsoRequiredIdp(ctx, network.networkId)
		testSsoRequiredDomain(ctx, network.networkId, "team.example", now.Add(-9*day))
		server.Tx(ctx, func(tx server.PgTx) {
			login, err := ResolveNetworkSsoLoginInTx(
				ctx,
				tx,
				&NetworkIdp{IdpId: idpId, NetworkId: network.networkId},
				&NetworkOidcIdentity{Sub: "synthetic-owner-subject", Email: "owner@team.example", EmailVerified: true},
				&network.userId,
				now.Add(-8*day),
				DefaultNetworkIdpSettings(),
			)
			server.Raise(err)
			if !login.Linked || login.Pending {
				t.Errorf("the Owner's sign-in through the IdP: %+v", login)
			}
		})
		// the rule was set while that sign-in's window was open
		bounded, ahead := GetNetworkMemberOfUser(ctx, network.networkId, network.userId).ReauthDeadline, now.Add(day)
		testIdpGoneDeadline(ctx, network.networkId, network.userId, &ahead)
		if refusal := testSsoRequiredSet(t, session.Testing_CreateClientSession(ctx, ownerByJwt), true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		testIdpGoneDeadline(ctx, network.networkId, network.userId, bounded)
		signsIn := func() bool {
			result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
			return err == nil && result.Network != nil && result.Network.ByJwt != nil
		}

		// the resolver answers no record
		domains := newTestDomains()
		for failedDay := 7; 0 < failedDay; failedDay -= 1 {
			recheck := domains.recheck(ctx, now.Add(-time.Duration(failedDay)*day), nil)
			if recheck.FailedCount != 1 || recheck.DroppedCount != 0 || !testSsoRequiredColumn(ctx, network.networkId) {
				t.Fatalf("%d days before the drop: %+v", failedDay, recheck)
			}
			connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, network.networkId), []string{
				SecurityNetworkAuthoritySsoRequired,
				SecurityNetworkAuthoritySsoDomainFailing,
			})
		}
		if signsIn() {
			t.Fatal("the password signed in to a team that requires its IdP")
		}

		if recheck := domains.recheck(ctx, now, nil); recheck.DroppedCount != 1 {
			t.Fatalf("the drop: %+v", recheck)
		}
		if testSsoRequiredColumn(ctx, network.networkId) {
			t.Fatal("the team requires an IdP that no domain leads to")
		}
		if !signsIn() {
			t.Fatal("the Owner has no way in to its own account")
		}
		events := GetNetworkAdminEvents(ctx, network.networkId, 0, 0)
		if ended := events[len(events)-1]; ended.Action != AdminEventActionSsoRequiredOff || ended.ActorKind != AdminEventActorSystem || ended.ActorId != nil {
			t.Fatalf("the rule's end: %+v", ended)
		}
		connect.AssertEqual(t, testSsoRequiredNotices(t, ctx, network.networkId), []string{
			SecurityNetworkAuthoritySsoRequired,
			SecurityNetworkAuthoritySsoDomainFailing,
			SecurityNetworkAuthoritySsoNotRequired,
		})
	})
}

// A team off the Team tier stops the rule and cannot set it. Stopping moves nobody's deadline, the calling Owner's
// included. Once the last verified domain is gone the Owners who stand are freed of theirs; one already past it, whom the IdP
// may have ended, stays out while another stands, and an Admin's deadline is as it was.
func TestReauthDeadlinesOnceTheIdpIsNotReached(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := newTestDomains()
		// the rule's route reads the server's own clock: an Owner whose window is
		// past there changes nothing
		domains.advance(server.NowUtc().Sub(domains.nowTime()))
		networkId, ownerSession, idpId := newTestVerifiedDomain(t, ctx, domains, "team.example")
		testSsoRequiredLink(ctx, idpId, ownerSession.ByJwt.UserId)
		standing := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false).ByJwt.UserId
		lapsed := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false).ByJwt.UserId
		admin := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false).ByJwt.UserId
		now := domains.nowTime()
		for userId, deadline := range map[server.Id]time.Time{
			ownerSession.ByJwt.UserId: now.Add(time.Hour),
			standing:                  now.Add(time.Hour),
			lapsed:                    now.Add(-time.Hour),
			admin:                     now.Add(time.Hour),
		} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $3 WHERE network_id = $1 AND user_id = $2`, networkId, userId, deadline))
			})
		}
		requireBounded := func(when string, want map[server.Id]bool) {
			t.Helper()
			for userId, bounded := range want {
				if member := GetNetworkMemberOfUser(ctx, networkId, userId); member == nil || (member.ReauthDeadline != nil) != bounded {
					t.Fatalf("%s: %+v, want bounded %t", when, member, bounded)
				}
			}
		}

		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		defer Testing_SetNetworkIdpRequireTeamTier(func(ctx context.Context, networkId server.Id) error { return requireTeamTierOf(NetworkTierFree) })()
		if result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: true}, ownerSession); err == nil {
			t.Fatalf("a lapsed team required its IdP: %+v", result)
		}
		if result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: false}, ownerSession); err != nil || result.Error != nil || result.Idp.SsoRequired {
			t.Fatalf("a lapsed team stopping its rule: %v %+v", err, result)
		}
		requireBounded("the rule stopped", map[server.Id]bool{ownerSession.ByJwt.UserId: true, standing: true, lapsed: true, admin: true})

		if removed, err := domains.remove(&NetworkDomainArgs{Domain: "team.example"}, ownerSession); err != nil || !removed.Removed {
			t.Fatalf("remove: %v %+v", err, removed)
		}
		requireBounded("the last domain gone", map[server.Id]bool{ownerSession.ByJwt.UserId: false, standing: false, lapsed: true, admin: true})
	})
}
