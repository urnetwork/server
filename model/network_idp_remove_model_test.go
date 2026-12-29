//go:build sidecar_pending

package model

// §7.6's removal of an IdP: where the team's domains lead after it, what goes with the IdP, whom it leaves in and out,
// and that it is no way round the rule that a team signs in only through its IdP.

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Gives the team two IdPs, the older first.
func testIdpRemoveTwo(ctx context.Context, networkId server.Id) (firstId server.Id, nextId server.Id) {
	firstId, nextId = testSsoRequiredIdp(ctx, networkId), testSsoRequiredIdp(ctx, networkId)
	if nextId.Less(firstId) {
		firstId, nextId = nextId, firstId
	}
	return
}

func testIdpRemove(t testing.TB, clientSession *session.ClientSession, idpId server.Id) *NetworkIdpChangeResult {
	t.Helper()
	result, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: idpId}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// The IdP's removal planned, which must change nothing.
func testIdpRemovePlan(t testing.TB, clientSession *session.ClientSession, idpId server.Id) *NetworkIdpChangeResult {
	t.Helper()
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	before := len(testAdminEventActions(ctx, networkId))
	noticeCount := testIdpRemoveNoticeCount(t, ctx, networkId)
	result, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: idpId, Plan: true}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if GetNetworkIdp(ctx, idpId) == nil || result.Error == nil && !slices.Contains(testIdpRemoveProviderIds(result), idpId) ||
		len(testAdminEventActions(ctx, networkId)) != before || testIdpRemoveNoticeCount(t, ctx, networkId) != noticeCount {
		t.Fatalf("a planned removal changed something: %+v", result)
	}
	return result
}

// The member as an answer names it before the removal.
func testIdpRemoveNamed(ctx context.Context, memberSession *session.ClientSession, access string) *NetworkIdpRemoveMember {
	member := GetNetworkMemberOfUser(ctx, memberSession.ByJwt.NetworkId, memberSession.ByJwt.UserId)
	return &NetworkIdpRemoveMember{MemberId: member.MemberId, Email: member.Email, Role: member.Role, Access: access, ReauthDeadline: *member.ReauthDeadline}
}

// Checks that the answer names exactly these members in this order, each with its access, email, role and deadline.
func testIdpRemoveNames(t testing.TB, result *NetworkIdpChangeResult, want []*NetworkIdpRemoveMember) {
	t.Helper()
	if len(result.Members) != len(want) {
		t.Fatalf("the answer names %d members, want %d", len(result.Members), len(want))
	}
	for i, member := range result.Members {
		if member.MemberId != want[i].MemberId || member.Access != want[i].Access || member.Role != want[i].Role || !member.ReauthDeadline.Equal(want[i].ReauthDeadline) ||
			(member.Email == nil) != (want[i].Email == nil) || member.Email != nil && *member.Email != *want[i].Email {
			t.Errorf("member %d of the answer is %+v, want %+v", i, member, want[i])
		}
	}
}

// The targets of the team's member.reauth_clear events, in the log's order.
func testIdpRemoveClearedMemberIds(ctx context.Context, networkId server.Id) (memberIds []server.Id) {
	for _, event := range GetNetworkAdminEvents(ctx, networkId, 0, 0) {
		if event.Action == AdminEventActionMemberReauthClear && event.TargetKind == AdminEventTargetMember {
			memberIds = append(memberIds, *event.TargetId)
		}
	}
	return
}

// Removes the IdP and fails the test on a refusal.
func testIdpRemoved(t testing.TB, clientSession *session.ClientSession, idpId server.Id) *NetworkIdpChangeResult {
	t.Helper()
	result := testIdpRemove(t, clientSession, idpId)
	if result.Error != nil {
		t.Fatalf("the IdP was not removed: %+v %+v", result, result.Error)
	}
	if GetNetworkIdp(clientSession.Ctx, idpId) != nil || slices.Contains(testIdpRemoveProviderIds(result), idpId) {
		t.Fatal("the removed IdP is there still")
	}
	return result
}

func testIdpRemoveProviderIds(result *NetworkIdpChangeResult) []server.Id {
	idpIds := []server.Id{}
	for _, provider := range result.Idp.Providers {
		idpIds = append(idpIds, provider.IdpId)
	}
	return idpIds
}

// A person of the team, linked at the IdP, with the deadline its sign-in there set.
func testIdpRemoveMember(t testing.TB, ctx context.Context, networkId server.Id, role NetworkMemberRole, pending bool, idpId server.Id, deadline time.Time) *session.ClientSession {
	t.Helper()
	memberSession := newTestTeamMemberSession(t, ctx, networkId, role, pending)
	testSsoRequiredLink(ctx, idpId, memberSession.ByJwt.UserId)
	testIdpGoneDeadline(ctx, networkId, memberSession.ByJwt.UserId, &deadline)
	return memberSession
}

// Whether the user is linked at the IdP.
func testIdpRemoveLinked(ctx context.Context, idpId server.Id, userId server.Id) (linked bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_idp_identity WHERE idp_id = $1 AND user_id = $2)`, idpId, userId).Scan(&linked))
	})
	return
}

// Checks the user's deadline in the team: at want, or none.
func testIdpRemoveDeadlineIs(t testing.TB, ctx context.Context, networkId server.Id, memberSession *session.ClientSession, want *time.Time) {
	t.Helper()
	member := GetNetworkMemberOfUser(ctx, networkId, memberSession.ByJwt.UserId)
	if member == nil || (member.ReauthDeadline == nil) != (want == nil) || (want != nil && !member.ReauthDeadline.Equal(*want)) {
		t.Errorf("the member's deadline is %+v, want %v", member, want)
	}
}

// How many notices say that an IdP was removed.
func testIdpRemoveNoticeCount(t testing.TB, ctx context.Context, networkId server.Id) (count int) {
	t.Helper()
	for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
		for _, change := range notice.changes(t) {
			if change["action"] == SecurityNetworkAuthorityIdpRemoved {
				count += 1
			}
		}
	}
	return
}

// A team that changed its provider: once the old one is removed its domain leads to the next. The old one's identities
// and the SCIM bearer go with it; every deadline stands, one that has passed too, and a sign-in through the next IdP
// moves it. The answer counts who has to sign in there, and the removal is one admin event with the bearer's, and one
// notice.
func TestRemoveNetworkIdpLeadsTheDomainToTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		firstId, nextId := testIdpRemoveTwo(ctx, networkId)
		testSsoRequiredDomain(ctx, networkId, "team.example", now)
		ahead, past := now.Add(2*day), now.Add(-time.Hour)
		member := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, false, firstId, ahead)
		lapsed := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleOwner, false, firstId, past)
		linked := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleAdmin, false, nextId, ahead)
		waiting := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, true, firstId, ahead)
		if _, err := testScimTokenTeams().setScimToken(&NetworkScimTokenArgs{}, ownerSession); err != nil {
			t.Fatal(err)
		}
		before := len(testAdminEventActions(ctx, networkId))

		// without an IdP the call changes nothing
		if unnamed := testIdpRemove(t, ownerSession, server.Id{}); unnamed.Error == nil || unnamed.Error.Code != NetworkIdpErrorProviderGone {
			t.Fatalf("a removal of no IdP: %+v", unnamed)
		}
		if routed := NetworkSsoIdpOfEmail(ctx, "someone@team.example"); routed == nil || *routed != firstId || len(testAdminEventActions(ctx, networkId)) != before {
			t.Fatal("a removal of no IdP changed something")
		}

		names := []*NetworkIdpRemoveMember{
			testIdpRemoveNamed(ctx, member, NetworkIdpRemoveAccessBounded),
			testIdpRemoveNamed(ctx, lapsed, NetworkIdpRemoveAccessOver),
		}
		plan := testIdpRemovePlan(t, ownerSession, firstId)
		if !plan.ScimRemoved || testScimTokenColumn(ctx, networkId) == nil || !testIdpRemoveLinked(ctx, firstId, member.ByJwt.UserId) {
			t.Fatalf("the planned removal: %+v", plan)
		}
		testIdpRemoveNames(t, plan, names)
		result := testIdpRemoved(t, ownerSession, firstId)
		testIdpRemoveNames(t, result, names)
		if !slices.Equal(testIdpRemoveProviderIds(result), []server.Id{nextId}) || result.Idp.SsoRequired || !result.ScimRemoved ||
			result.FreedMemberCount != 0 || result.UnlinkedMemberCount != 1 || result.LapsedMemberCount != 1 {
			t.Fatalf("the removal answered %+v", result)
		}
		if routed := NetworkSsoIdpOfEmail(ctx, "someone@team.example"); routed == nil || *routed != nextId {
			t.Fatalf("the domain leads to %v, want the next IdP", routed)
		}
		if testIdpRemoveLinked(ctx, firstId, member.ByJwt.UserId) || !testIdpRemoveLinked(ctx, nextId, linked.ByJwt.UserId) {
			t.Fatal("the identities at the removed IdP stayed, or another's went")
		}
		if testScimTokenColumn(ctx, networkId) != nil {
			t.Fatal("the removed IdP's directory keeps the SCIM bearer")
		}
		for _, bound := range []*session.ClientSession{member, linked, waiting} {
			testIdpRemoveDeadlineIs(t, ctx, networkId, bound, &ahead)
		}
		testIdpRemoveDeadlineIs(t, ctx, networkId, lapsed, &past)
		connect.AssertEqual(t, testAdminEventActions(ctx, networkId)[before:], []string{AdminEventActionIdpRemove, AdminEventActionScimTokenRemove})
		// one notice each for the two Owners and the Admin
		connect.AssertEqual(t, testIdpRemoveNoticeCount(t, ctx, networkId), 3)

		// the way on for a member: its own account's sign-in through the next IdP
		server.Tx(ctx, func(tx server.PgTx) {
			login, err := ResolveNetworkSsoLoginInTx(ctx, tx, GetNetworkIdp(ctx, nextId), &NetworkOidcIdentity{Sub: "synthetic-next-subject", Email: "member@team.example"}, &member.ByJwt.UserId, now, DefaultNetworkIdpSettings())
			server.Raise(err)
			if !login.Linked || login.Pending {
				t.Errorf("the member's sign-in through the next IdP: %+v", login)
			}
		})
		moved := now.Add(DefaultNetworkIdpSettings().ReauthWindow)
		testIdpRemoveDeadlineIs(t, ctx, networkId, member, &moved)

		// it is gone, and asking again changes nothing
		again := testIdpRemove(t, ownerSession, firstId)
		if again.Error == nil || again.Error.Message != networkIdpGoneMessage || len(testAdminEventActions(ctx, networkId)) != before+2 {
			t.Fatalf("the second removal answered %+v", again)
		}
	})
}

// While the team signs in only through its IdP and has another behind it, it stays until that one has let in both the
// Owner who asks and the person whose account became the team: the rule then goes on for it. A refusal changes nothing.
// The last IdP takes the rule with it, which a plan leaves as it is, and the first Owner signs in with its password.
func TestRemoveNetworkIdpUnderTheRule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-idp-remove")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		networkId := network.networkId
		ownerSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false)
		ownerId := ownerSession.ByJwt.UserId
		firstId := testSsoRequiredIdp(ctx, networkId)
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		testSsoRequiredSignIn(ctx, networkId, firstId, ownerId)
		testSsoRequiredLink(ctx, firstId, network.userId)
		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		if _, err := testScimTokenTeams().setScimToken(&NetworkScimTokenArgs{}, ownerSession); err != nil {
			t.Fatal(err)
		}
		before := len(testAdminEventActions(ctx, networkId))
		refuse := func(idpId server.Id, want string) {
			t.Helper()
			// a plan says before what the removal answers
			if plan := testIdpRemovePlan(t, ownerSession, idpId); plan.Error == nil || plan.Error.Message != want {
				t.Fatalf("the planned removal answered %+v, want %q", plan, want)
			}
			result := testIdpRemove(t, ownerSession, idpId)
			if result.Error == nil || result.Error.Message != want {
				t.Fatalf("the removal answered %+v, want %q", result, want)
			}
			routed := NetworkSsoIdpOfEmail(ctx, "someone@team.example")
			if routed == nil || *routed != idpId || !testSsoRequiredColumn(ctx, networkId) || !testIdpRemoveLinked(ctx, idpId, ownerId) ||
				testScimTokenColumn(ctx, networkId) == nil || len(testAdminEventActions(ctx, networkId)) != before || testIdpRemoveNoticeCount(t, ctx, networkId) != 0 {
				t.Fatal("a refused removal changed something")
			}
		}

		nextId := testSsoRequiredIdp(ctx, networkId)
		for !firstId.Less(nextId) {
			nextId = testSsoRequiredIdp(ctx, networkId)
		}
		refuse(firstId, networkIdpRemoveNextMessage)
		testSsoRequiredLink(ctx, nextId, ownerId)
		refuse(firstId, networkIdpRemoveNextMessage)
		testSsoRequiredLink(ctx, nextId, network.userId)

		result := testIdpRemoved(t, ownerSession, firstId)
		if routed := NetworkSsoIdpOfEmail(ctx, "someone@team.example"); !result.Idp.SsoRequired || !testSsoRequiredColumn(ctx, networkId) || routed == nil || *routed != nextId {
			t.Fatalf("the rule does not go on for the next IdP: %+v", result)
		}
		if plan := testIdpRemovePlan(t, ownerSession, nextId); plan.Error != nil || !testSsoRequiredColumn(ctx, networkId) {
			t.Fatalf("the planned removal of the only IdP left: %+v", plan)
		}
		result = testIdpRemoved(t, ownerSession, nextId)
		if NetworkSsoIdpOfEmail(ctx, "someone@team.example") != nil || len(result.Idp.Providers) != 0 || result.Idp.SsoRequired || testSsoRequiredColumn(ctx, networkId) {
			t.Fatalf("a team with no IdP: %+v", result)
		}
		signedIn, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
			t.Fatalf("the first Owner's own sign-in: %+v %v", signedIn, err)
		}
	})
}

// An IdP no domain leads to goes while the rule stands, whoever it let in: the rule, the bearer and the deadlines are
// those of the one in front, and none of them moves.
func TestRemoveNetworkIdpNoDomainLeadsTo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		firstId, nextId := testIdpRemoveTwo(ctx, networkId)
		now := server.NowUtc().Truncate(time.Microsecond)
		testSsoRequiredDomain(ctx, networkId, "team.example", now)
		testSsoRequiredSignIn(ctx, networkId, firstId, ownerSession.ByJwt.UserId)
		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		if _, err := testScimTokenTeams().setScimToken(&NetworkScimTokenArgs{}, ownerSession); err != nil {
			t.Fatal(err)
		}
		ahead := now.Add(time.Hour)
		member := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, false, firstId, ahead)
		result := testIdpRemoved(t, ownerSession, nextId)
		if !result.Idp.SsoRequired || result.ScimRemoved || result.FreedMemberCount != 0 || result.UnlinkedMemberCount != 0 || result.LapsedMemberCount != 0 ||
			!testSsoRequiredColumn(ctx, networkId) || testScimTokenColumn(ctx, networkId) == nil || !testIdpRemoveLinked(ctx, firstId, member.ByJwt.UserId) {
			t.Fatalf("the removal of a later IdP: %+v", result)
		}
		testIdpRemoveDeadlineIs(t, ctx, networkId, member, &ahead)
	})
}

// With the last IdP no sign-in is left that could move a deadline, so whoever stands stays in for good. A deadline that
// has passed stays, an Owner's too, since the IdP may have ended that person. The IdP may as well have ended one whose
// deadline is still ahead, so the plan and the answer name each one, and the log keeps them for an Owner whose answer was
// lost. A person waiting for admission waits still, and no old deadline shuts them out once an admin's device has
// admitted them.
func TestRemoveTheLastNetworkIdpFreesWhoStands(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		idpId := testSsoRequiredIdp(ctx, networkId)
		ahead, past := now.Add(24*time.Hour), now.Add(-time.Hour)
		testIdpGoneDeadline(ctx, networkId, ownerSession.ByJwt.UserId, &ahead)
		member := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, false, idpId, ahead)
		lapsedMember := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, false, idpId, past)
		lapsedOwner := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleOwner, false, idpId, past)
		waiting := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleMember, true, idpId, past)
		// the IdP ended this one a day before anybody else's newest sign-in there
		endedDeadline, endedEmail := now.Add(time.Hour), "ended@team.example"
		ended := testIdpRemoveMember(t, ctx, networkId, NetworkMemberRoleAdmin, false, idpId, endedDeadline)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE network_member SET email = $2 WHERE member_id = $1`, ended.ByJwt.MemberId, endedEmail))
		})
		// whose newest sign-in is the longest ago is named first
		open := []*NetworkIdpRemoveMember{
			testIdpRemoveNamed(ctx, ownerSession, NetworkIdpRemoveAccessOpen),
			testIdpRemoveNamed(ctx, member, NetworkIdpRemoveAccessOpen),
		}
		over := []*NetworkIdpRemoveMember{
			testIdpRemoveNamed(ctx, lapsedMember, NetworkIdpRemoveAccessOver),
			testIdpRemoveNamed(ctx, lapsedOwner, NetworkIdpRemoveAccessOver),
		}
		for _, members := range [][]*NetworkIdpRemoveMember{open, over} {
			slices.SortFunc(members, func(a *NetworkIdpRemoveMember, b *NetworkIdpRemoveMember) int { return a.MemberId.Cmp(b.MemberId) })
		}
		open = slices.Insert(open, 0, testIdpRemoveNamed(ctx, ended, NetworkIdpRemoveAccessOpen))
		if open[0].Email == nil || *open[0].Email != endedEmail {
			t.Fatalf("the ended member has no email: %+v", open[0])
		}
		names := slices.Concat(open, over)
		plan := testIdpRemovePlan(t, ownerSession, idpId)
		testIdpRemoveNames(t, plan, names)
		testIdpRemoveDeadlineIs(t, ctx, networkId, member, &ahead)
		// an answer has room for so many names, and says that there are more
		first := &NetworkIdpChangeResult{}
		server.Tx(ctx, func(tx server.PgTx) {
			short := newNetworkIdpChange(ownerSession)
			short.memberReadLimit = 2
			if refusal := short.removeInTx(tx, &NetworkIdpRemoveArgs{IdpId: idpId, Plan: true}, false, &first.NetworkIdpRemoveAnswer); refusal != "" {
				t.Errorf("a short plan: %q", refusal)
			}
		})
		if !first.MoreMembers || first.FreedMemberCount != 3 || first.LapsedMemberCount != 2 {
			t.Fatalf("a short plan: %+v", first)
		}
		testIdpRemoveNames(t, first, names[:2])
		result := testIdpRemoved(t, ownerSession, idpId)
		testIdpRemoveNames(t, result, names)
		openMemberIds := []server.Id{}
		for _, named := range open {
			openMemberIds = append(openMemberIds, named.MemberId)
		}
		connect.AssertEqual(t, testIdpRemoveClearedMemberIds(ctx, networkId), openMemberIds)
		if result.MoreMembers || result.FreedMemberCount != 3 || result.LapsedMemberCount != 2 || result.UnlinkedMemberCount != 0 || result.ScimRemoved || len(result.Idp.Providers) != 0 {
			t.Fatalf("the removal answered %+v", result)
		}
		for _, freed := range []*session.ClientSession{ownerSession, member, ended, waiting} {
			testIdpRemoveDeadlineIs(t, ctx, networkId, freed, nil)
		}
		for _, lapsed := range []*session.ClientSession{lapsedMember, lapsedOwner} {
			testIdpRemoveDeadlineIs(t, ctx, networkId, lapsed, &past)
		}
		later := now.Add(30 * 24 * time.Hour)
		for memberSession, want := range map[*session.ClientSession]bool{ownerSession: true, member: true, lapsedMember: false, lapsedOwner: false, waiting: false} {
			if signIn := ResolveNetworkSignIn(ctx, memberSession.ByJwt.UserId, networkId, later); (signIn != nil) != want {
				t.Errorf("a sign-in a month later answered %+v, want one: %t", signIn, want)
			}
		}
		connect.AssertEqual(t, testAdminEventActions(ctx, networkId), []string{
			AdminEventActionIdpRemove, AdminEventActionMemberReauthClear, AdminEventActionMemberReauthClear, AdminEventActionMemberReauthClear,
		})
	})
}

// The person whose account became the team has no other to link from at the next IdP, so a deadline of the removed one
// would end their access for good: it goes, while everybody else's stands, the calling Owner's too. Linked at the next
// one already, theirs stands as well.
func TestRemoveNetworkIdpFreesThePersonTheTeamWasMadeFrom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		for _, linked := range []bool{false, true} {
			network := newTestConvertNetwork(t, ctx, fmt.Sprintf("convert-idp-founder-%t", linked))
			network.convert(t, ctx, testNetworkTeams(server.NowUtc))
			ahead := server.NowUtc().Truncate(time.Microsecond).Add(24 * time.Hour)
			firstId, nextId := testIdpRemoveTwo(ctx, network.networkId)
			testSsoRequiredLink(ctx, firstId, network.userId)
			testIdpGoneDeadline(ctx, network.networkId, network.userId, &ahead)
			if linked {
				testSsoRequiredLink(ctx, nextId, network.userId)
			}
			ownerSession := testIdpRemoveMember(t, ctx, network.networkId, NetworkMemberRoleOwner, false, firstId, ahead)
			result := testIdpRemoved(t, ownerSession, firstId)
			founder := GetNetworkMemberOfUser(ctx, network.networkId, network.userId)
			if founder == nil || (founder.ReauthDeadline != nil) != linked || (result.FreedMemberCount == 0) != linked || result.UnlinkedMemberCount != 1 {
				t.Fatalf("linked at the next IdP %t: %+v, the first Owner %+v", linked, result, founder)
			}
			testIdpRemoveDeadlineIs(t, ctx, network.networkId, ownerSession, &ahead)
		}
	})
}

// Only an Owner's own sign-in, or one use of its admin token, removes an IdP, and only one of its own team; every other
// caller reads none of the team's IdPs either, and a refused token keeps its use.
func TestRemoveNetworkIdpIsTheOwnersAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		otherNetworkId, _ := newTestDomainTeam(t, ctx)
		idpId, otherIdpId := testSsoRequiredIdp(ctx, networkId), testSsoRequiredIdp(ctx, otherNetworkId)
		ownerByJwt := ownerSession.ByJwt
		clientId := server.NewId()
		clientToken := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: ownerByJwt.UserId, MemberId: ownerByJwt.MemberId, ClientId: &clientId})
		apiKey := session.Testing_CreateClientSession(ctx, ownerByJwt)
		apiKey.ApiKeyAuthenticated = true
		unsigned := session.Testing_CreateClientSession(ctx, ownerByJwt)
		unsigned.UnsignedIdentity = true
		adminSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false)
		narrowJti, adminJti := server.NewId().String(), server.NewId().String()
		for name, refusedSession := range map[string]*session.ClientSession{
			"an Admin":                      adminSession,
			"a Member":                      newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false),
			"a pending Owner":               newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, true),
			"a client token":                clientToken,
			"an API key":                    apiKey,
			"an unsigned identity":          unsigned,
			"a token without the all scope": testAdminCommandSession(t, ctx, ownerSession, []string{"auth_keys"}, narrowJti),
			"an Admin's token":              testAdminCommandSession(t, ctx, adminSession, []string{"all"}, adminJti),
		} {
			for _, args := range []*NetworkIdpRemoveArgs{{}, {IdpId: idpId, Plan: true}, {IdpId: idpId}} {
				if result, err := RemoveNetworkIdp(args, refusedSession); err == nil {
					t.Errorf("%s was answered %+v", name, result)
				}
			}
		}
		for _, refusedJti := range []string{narrowJti, adminJti} {
			if _, found := testAdminTokenUseResult(ctx, refusedJti); found {
				t.Error("a refused token spent its use")
			}
		}
		if result := testIdpRemove(t, ownerSession, otherIdpId); result.Error == nil || result.Error.Message != networkIdpGoneMessage {
			t.Errorf("another team's IdP: %+v", result)
		}
		if GetNetworkIdp(ctx, idpId) == nil || GetNetworkIdp(ctx, otherIdpId) == nil || len(testAdminEventActions(ctx, networkId)) != 0 {
			t.Fatal("a refused call removed an IdP")
		}

		jti := server.NewId().String()
		for range 2 {
			testIdpRemoved(t, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, jti), idpId)
		}
		connect.AssertEqual(t, testAdminEventActions(ctx, networkId), []string{AdminEventActionIdpRemove})
	})
}

// A member's first sign-in through the last IdP is under way as the removal comes: the removal waits for it, then takes
// the identity it linked and the deadline it set too. Neither is left behind, naming an IdP nobody has and ending an
// access nothing could renew.
func TestRemoveNetworkIdpWaitsForASignInUnderWay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		idp := GetNetworkIdp(ctx, testSsoRequiredIdp(ctx, networkId))
		// a first sign-in needs an address in a domain of the team's
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		memberSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
		userId := memberSession.ByJwt.UserId
		var remove sync.Once
		var result *NetworkIdpChangeResult
		var removeErr error
		done := make(chan struct{})
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := ResolveNetworkSsoLoginInTx(ctx, tx, idp, &NetworkOidcIdentity{Sub: "synthetic-first-subject", Email: "member@team.example"}, &userId, server.NowUtc(), DefaultNetworkIdpSettings())
			server.Raise(err)
			var pid int32
			server.Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			remove.Do(func() {
				go func() {
					defer close(done)
					server.HandleError(func() {
						result, removeErr = RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: idp.IdpId}, ownerSession)
					}, func(err error) { removeErr = err })
				}()
				_, err := waitForLastOwnerLockWaiter(ctx, pid)
				server.Raise(err)
			})
		})
		<-done
		if removeErr != nil || result.Error != nil || result.FreedMemberCount != 1 || GetNetworkIdp(ctx, idp.IdpId) != nil {
			t.Fatalf("the removal: %+v %v", result, removeErr)
		}
		if testIdpRemoveLinked(ctx, idp.IdpId, userId) {
			t.Fatal("an identity of the removed IdP is left")
		}
		testIdpRemoveDeadlineIs(t, ctx, networkId, memberSession, nil)
	})
}

// Two Owners at once, in a team that signs in only through its IdP: while one's removal of the first IdP is under way the
// other takes the next one away, which no domain leads to yet and which would go freely. It waits, finds itself at the
// only IdP the team has left, and takes the rule with it, so the rule never stands with no IdP to sign in through.
func TestTwoOwnersRemovalsLeaveTheRuleAnIdp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		otherSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false)
		firstId, nextId := testIdpRemoveTwo(ctx, networkId)
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		for _, idpId := range []server.Id{firstId, nextId} {
			for _, linkedSession := range []*session.ClientSession{ownerSession, otherSession} {
				testSsoRequiredSignIn(ctx, networkId, idpId, linkedSession.ByJwt.UserId)
			}
		}
		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		var remove sync.Once
		var refusal string
		var otherResult *NetworkIdpChangeResult
		var otherErr error
		done := make(chan struct{})
		server.Tx(ctx, func(tx server.PgTx) {
			// as RemoveNetworkIdp does it
			change := newNetworkIdpChange(ownerSession)
			_, ssoRequired := change.lockTeamInTx(tx)
			refusal = change.removeInTx(tx, &NetworkIdpRemoveArgs{IdpId: firstId}, ssoRequired, &NetworkIdpRemoveAnswer{})
			var pid int32
			server.Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			remove.Do(func() {
				go func() {
					defer close(done)
					server.HandleError(func() {
						otherResult, otherErr = RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: nextId}, otherSession)
					}, func(err error) { otherErr = err })
				}()
				_, err := waitForLastOwnerLockWaiter(ctx, pid)
				server.Raise(err)
			})
		})
		<-done
		if refusal != "" {
			t.Fatalf("the first Owner's removal: %q", refusal)
		}
		if otherErr != nil || otherResult.Error != nil || otherResult.Idp.SsoRequired || len(otherResult.Idp.Providers) != 0 {
			t.Fatalf("the other Owner's removal: %+v %v", otherResult, otherErr)
		}
		if GetNetworkIdp(ctx, firstId) != nil || GetNetworkIdp(ctx, nextId) != nil || testSsoRequiredColumn(ctx, networkId) {
			t.Fatal("the team requires an IdP and has none")
		}
	})
}

// Two Owners at once: one takes the first IdP away, let in by the next as the other Owner is not, while a removal of
// that Owner has begun and still sees both linked at the first. It counts again, by the next IdP, and finds the one
// Owner the rule leaves a way in.
func TestAnOwnersRemovalCountsByTheNextIdp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		otherSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, false)
		firstId, nextId := testIdpRemoveTwo(ctx, networkId)
		testSsoRequiredDomain(ctx, networkId, "team.example", server.NowUtc())
		for _, idpId := range []server.Id{firstId, nextId} {
			testSsoRequiredSignIn(ctx, networkId, idpId, ownerSession.ByJwt.UserId)
		}
		testSsoRequiredLink(ctx, firstId, otherSession.ByJwt.UserId)
		if refusal := testSsoRequiredSet(t, ownerSession, true); refusal != "" {
			t.Fatalf("requiring the IdP: %q", refusal)
		}
		var remove sync.Once
		runCount, last, lastThroughIdp := 0, false, false
		server.Tx(ctx, func(tx server.PgTx) {
			runCount += 1
			server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network_team WHERE network_id = $1`, networkId))
			remove.Do(func() { testIdpRemoved(t, ownerSession, firstId) })
			last, lastThroughIdp = LastNetworkOwnerInTx(ctx, tx, networkId, *ownerSession.ByJwt.MemberId)
		})
		if runCount != 2 || last || !lastThroughIdp {
			t.Fatalf("the Owner's removal ran %d times and found it the last %t, the last through the IdP %t", runCount, last, lastThroughIdp)
		}
	})
}
