//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// §7.5's team networks, which need MG6 (TEAM-M6-01).

// The team routes with the dependencies a test sets.
func testNetworkTeams(now func() time.Time) *networkTeams {
	teams := newNetworkTeams()
	teams.now = now
	return teams
}

// A personal network the test owns, as a signup makes one, and its owner's
// session: a network credential, never a client's.
func testTeamPersonalNetwork(t testing.TB, ctx context.Context, label string) (networkId server.Id, userId server.Id, userAuth string, clientSession *session.ClientSession) {
	t.Helper()
	networkId = server.NewId()
	userId = server.NewId()
	// the id's last characters: its first ones are the time, alike for ids made within a minute
	idHex := strings.ReplaceAll(networkId.String(), "-", "")
	name := fmt.Sprintf("%s-%s", label, strings.ToLower(idHex[len(idHex)-8:]))
	userAuth = Testing_CreateNetwork(ctx, networkId, name, userId)
	clientSession = session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId:   networkId,
		UserId:      userId,
		NetworkName: name,
	})
	return
}

// A team name no other test uses: the label and 8 random hex characters.
func testTeamName(label string) string {
	return fmt.Sprintf("%s-%s", label, strings.ReplaceAll(server.NewId().String(), "-", "")[24:32])
}

// Creates a team named name beside the session's personal network, as
// Testing_CreateNetworkTeamBeside does, failing the test on a refusal: the
// fixture of a team whose creator keeps a personal network. team-create itself
// converts the session's network (network_team_convert_model_test.go).
func createTestTeam(t testing.TB, teams *networkTeams, clientSession *session.ClientSession, name string) *CreateNetworkTeamResult {
	t.Helper()
	result, err := teams.createBeside(&CreateNetworkTeamArgs{NetworkName: name}, clientSession)
	if err != nil || result.Error != nil || result.NetworkId == nil || result.MemberId == nil {
		t.Fatalf("team-create %q: %v %+v", name, err, result)
	}
	return result
}

func requireTeamCreateRefused(t testing.TB, result *CreateNetworkTeamResult, err error, code string) {
	t.Helper()
	if err != nil || result == nil || result.Error == nil || result.Error.Code != code || result.NetworkId != nil {
		t.Fatalf("team-create answered %v %+v, want a %s refusal", err, result, code)
	}
}

// The network's admin_user_id, nil for no network.
func testNetworkAdminUserId(ctx context.Context, networkId server.Id) (adminUserId *server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&adminUserId))
			}
		})
	})
	return
}

// The count of a query's one-number answer.
func testTeamCount(ctx context.Context, sql string, args ...any) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// The fixture's team beside a personal network (Testing_CreateNetworkTeamBeside),
// as team-create made one before it converted in place (owner decision 854): a
// new network with one member, the caller, as its Owner, its admin_user_id a
// synthetic user apart from every person, a network_team row and its two admin
// events, and the caller's own network as it was.
func TestTeamCreateBesideMakesOneOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId, userAuth, clientSession := testTeamPersonalNetwork(t, ctx, "team-one-owner")
		teams := testNetworkTeams(server.NowUtc)

		name := testTeamName("team-one")
		created := createTestTeam(t, teams, clientSession, name)
		teamNetworkId := *created.NetworkId
		if created.NetworkName != name || created.Role != NetworkMemberRoleOwner || teamNetworkId == personalNetworkId {
			t.Fatalf("team-create answered %+v", created)
		}

		// one member, the caller, the Owner, not pending, with its verified email
		members := []*NetworkMember{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT `+networkMemberColumns+` FROM network_member WHERE network_id = $1`, teamNetworkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					members = append(members, scanNetworkMember(result))
				}
			})
		})
		if len(members) != 1 {
			t.Fatalf("the team has %d members, want 1", len(members))
		}
		owner := members[0]
		if owner.MemberId != *created.MemberId || owner.UserId != userId || owner.Role != NetworkMemberRoleOwner ||
			owner.Pending || owner.ReauthDeadline != nil || owner.Email == nil || *owner.Email != userAuth {
			t.Fatalf("the first member is %+v", owner)
		}
		// member_id is new, not the user's id as in a personal network
		if owner.MemberId == userId {
			t.Fatal("the member id is the user id")
		}

		// admin_user_id is a synthetic owner of record, never the caller
		adminUserId := testNetworkAdminUserId(ctx, teamNetworkId)
		if adminUserId == nil || *adminUserId == userId {
			t.Fatalf("the team's admin_user_id is %v", adminUserId)
		}
		if team := GetNetworkTeam(ctx, teamNetworkId); team == nil || team.NetworkId != teamNetworkId || team.SsoRequired {
			t.Fatalf("the team's row is %+v", team)
		}
		if GetNetworkTeam(ctx, personalNetworkId) != nil {
			t.Fatal("the caller's personal network became a team")
		}

		// the caller's own network is unchanged
		if personalAdmin := testNetworkAdminUserId(ctx, personalNetworkId); personalAdmin == nil || *personalAdmin != userId {
			t.Fatalf("the personal network's admin is now %v", personalAdmin)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE network_id = $1`, personalNetworkId); count != 0 {
			t.Fatalf("the personal network has %d member rows", count)
		}

		// the two admin events, in the team's own chain, which verifies
		events := GetNetworkAdminEvents(ctx, teamNetworkId, 0, 0)
		if len(events) != 2 || events[0].Action != AdminEventActionTeamCreate || events[0].TargetId == nil || *events[0].TargetId != teamNetworkId ||
			events[1].Action != AdminEventActionMemberAdd || events[1].TargetKind != AdminEventTargetMember || events[1].TargetId == nil || *events[1].TargetId != owner.MemberId {
			t.Fatalf("the team's admin events are %+v", events)
		}
		for _, event := range events {
			if event.ActorKind != AdminEventActorUser || event.ActorId == nil || *event.ActorId != userId {
				t.Fatalf("an admin event's actor is %s %v", event.ActorKind, event.ActorId)
			}
		}
		if err := VerifyNetworkAdminEventChain(ctx, teamNetworkId); err != nil {
			t.Fatal(err)
		}
		if events := GetNetworkAdminEvents(ctx, personalNetworkId, 0, 0); len(events) != 0 {
			t.Fatalf("the personal network has admin events %+v", events)
		}
	})
}

// The synthetic owner of record has no sign-in method and can never
// authenticate: no sign-in row names it, and the state check every credential
// passes refuses a session minted for it, whatever minted it, while the caller's
// own session passes the same check (D-TEAM-2).
func TestTeamOwnerOfRecordCannotSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId, _, clientSession := testTeamPersonalNetwork(t, ctx, "team-no-sign-in")
		name := testTeamName("team-no-sign-in")
		created := createTestTeam(t, testNetworkTeams(server.NowUtc), clientSession, name)
		teamNetworkId := *created.NetworkId
		ownerOfRecordUserId := *testNetworkAdminUserId(ctx, teamNetworkId)

		// no sign-in method at all
		server.Db(ctx, func(conn server.PgConn) {
			var authType string
			var userAuth, walletAddress *string
			var passwordHash []byte
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT auth_type, user_auth, password_hash, wallet_address FROM network_user WHERE user_id = $1`,
				ownerOfRecordUserId,
			).Scan(&authType, &userAuth, &passwordHash, &walletAddress))
			if authType != AuthTypeTeamOwnerOfRecord || userAuth != nil || passwordHash != nil || walletAddress != nil {
				t.Fatalf("the owner of record holds a sign-in: %s %v %v %v", authType, userAuth, passwordHash != nil, walletAddress)
			}
		})
		for _, table := range []string{
			"network_user_auth_password",
			"network_user_auth_sso",
			"network_user_auth_wallet",
			"network_user_auth_seedphrase",
			"network_idp_identity",
			"network_member",
		} {
			if count := testTeamCount(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = $1`, ownerOfRecordUserId); count != 0 {
				t.Fatalf("%s holds %d rows of the owner of record", table, count)
			}
		}

		// a session for the owner of record is refused at its mint and at the
		// state check, however it was minted
		ownerOfRecordJwt := session.NewByJwt(teamNetworkId, ownerOfRecordUserId, name, false, false)
		if _, err := session.MintNetworkSession(ctx, ownerOfRecordJwt, "password"); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a session for the owner of record minted: %v", err)
		}
		if err := session.ValidateByJwtState(ctx, session.NewByJwt(teamNetworkId, ownerOfRecordUserId, name, false, false), false); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a token for the owner of record passed the state check: %v", err)
		}
		// nor does it get an auth code, which AuthCodeCreate refuses by raising
		// in its transaction, as the router answers it
		var codeResult *AuthCodeCreateResult
		var codeErr error
		server.HandleError(func() {
			codeResult, codeErr = AuthCodeCreate(&AuthCodeCreateArgs{}, session.Testing_CreateClientSession(ctx, ownerOfRecordJwt))
		}, func(cause error) {
			codeErr = cause
		})
		if !errors.Is(codeErr, session.ErrByJwtInactive) {
			t.Fatalf("the owner of record's auth code answered %v %+v", codeErr, codeResult)
		}

		// the control: the caller's own session passes the same checks
		callerJwt := session.NewByJwt(personalNetworkId, userId, clientSession.ByJwt.NetworkName, false, false)
		if _, err := session.MintNetworkSession(ctx, callerJwt, "password"); err != nil {
			t.Fatalf("the caller's own session did not mint: %v", err)
		}
		if err := session.ValidateByJwtState(ctx, callerJwt, false); err != nil {
			t.Fatalf("the caller's own session was refused: %v", err)
		}
		// and the caller holds no session of the team through its own user: the
		// team's admin is not the caller, so its state check refuses, until
		// TEAM-M6-02's member tokens
		if err := session.ValidateByJwtState(ctx, session.NewByJwt(teamNetworkId, userId, name, false, false), false); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a token naming the Owner's user in the team passed the state check: %v", err)
		}
	})
}

// The fixture's team's name meets a rename's rules, and a refused create
// writes nothing and spends nothing.
func TestTeamCreateBesideNameRules(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, userId, _, clientSession := testTeamPersonalNetwork(t, ctx, "team-name-rules")
		teams := testNetworkTeams(server.NowUtc)
		// the user's budget: one create for the taken name, one after the refusals
		teams.settings.CreateLimit = 2

		for _, name := range []string{"abc", "has space!", "-edge-hyphen", "xn--confusable"} {
			result, err := teams.createBeside(&CreateNetworkTeamArgs{NetworkName: name}, clientSession)
			requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalInvalid)
		}

		// a network holds the name, or one a single edit from it
		taken := createTestTeam(t, testNetworkTeams(server.NowUtc), clientSession, testTeamName("team-taken"))
		result, err := teams.createBeside(&CreateNetworkTeamArgs{NetworkName: taken.NetworkName}, clientSession)
		requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalNotAvailable)
		near := taken.NetworkName[:len(taken.NetworkName)-1] + "x"
		if near == taken.NetworkName {
			near = taken.NetworkName[:len(taken.NetworkName)-1] + "y"
		}
		result, err = teams.createBeside(&CreateNetworkTeamArgs{NetworkName: near}, clientSession)
		requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalNotAvailable)

		// a released name's hold
		held := testTeamName("team-held")
		server.Tx(ctx, func(tx server.PgTx) {
			releaseNetworkNameInTx(ctx, tx, held, server.NowUtc().Add(time.Hour))
		})
		result, err = teams.createBeside(&CreateNetworkTeamArgs{NetworkName: held}, clientSession)
		requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalNotAvailable)

		// the taken name made one team and spent one attempt; no refusal wrote
		// a team or spent the budget, so its second attempt is left
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE user_id = $1`, userId); count != 1 {
			t.Fatalf("the user holds %d memberships, want 1", count)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, userId, AccountActionTeamCreate); count != 1 {
			t.Fatalf("the user spent %d attempts, want 1", count)
		}
		createTestTeam(t, teams, clientSession, testTeamName("team-after-refusals"))
	})
}

// A user creates at most CreateLimit teams in CreateWindow, on a fake clock, as
// the fixture's teams beside show: the refusal writes nothing, and the budget
// refills as the window passes. A conversion spends the same budget
// (TestTeamConvertSpendsTheBudget).
func TestTeamCreateBesideBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, userId, _, clientSession := testTeamPersonalNetwork(t, ctx, "team-budget")
		t0 := server.NowUtc()
		now := t0
		teams := testNetworkTeams(func() time.Time { return now })
		teams.settings.CreateLimit = 2
		teams.settings.CreateWindow = 24 * time.Hour

		createTestTeam(t, teams, clientSession, testTeamName("team-budget-a"))
		now = t0.Add(time.Hour)
		createTestTeam(t, teams, clientSession, testTeamName("team-budget-b"))
		now = t0.Add(2 * time.Hour)
		result, err := teams.createBeside(&CreateNetworkTeamArgs{NetworkName: testTeamName("team-budget-c")}, clientSession)
		requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalRateLimited)
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE user_id = $1`, userId); count != 2 {
			t.Fatalf("the user holds %d memberships, want 2", count)
		}

		// the first attempt leaves the window at t0 + 24 h, and one fits again
		now = t0.Add(24*time.Hour - time.Second)
		result, err = teams.createBeside(&CreateNetworkTeamArgs{NetworkName: testTeamName("team-budget-d")}, clientSession)
		requireTeamCreateRefused(t, result, err, CreateNetworkTeamRefusalRateLimited)
		now = t0.Add(24*time.Hour + time.Second)
		createTestTeam(t, teams, clientSession, testTeamName("team-budget-e"))
	})
}

// A client token never creates a team, by a conversion or beside, and a binary
// route answers 503 before MG6; the router refuses client tokens on the route
// too (route_authz.go).
func TestTeamCreateRefusesAClientToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		networkId, userId, _, _ := testTeamPersonalNetwork(t, ctx, "team-client-token")
		clientId := server.NewId()
		deviceId := server.NewId()
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    userId,
			ClientId:  &clientId,
			DeviceId:  &deviceId,
		})
		result, err := testNetworkTeams(server.NowUtc).convert(&CreateNetworkTeamArgs{}, clientSession)
		if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", http.StatusForbidden)) || result != nil {
			t.Fatalf("a client token's team-create answered %v %+v", err, result)
		}
		result, err = testNetworkTeams(server.NowUtc).createBeside(&CreateNetworkTeamArgs{NetworkName: testTeamName("team-client")}, clientSession)
		if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", http.StatusForbidden)) || result != nil {
			t.Fatalf("a client token's team beside answered %v %+v", err, result)
		}
		if GetNetworkTeam(ctx, networkId) != nil || testNetworkAdminUserId(ctx, networkId) == nil || *testNetworkAdminUserId(ctx, networkId) != userId {
			t.Fatal("a client token's team-create converted the network")
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE user_id = $1`, userId); count != 0 {
			t.Fatalf("the user holds %d memberships", count)
		}
	})
}

// Every Team route refuses a network outside the team tier with a QuotaRefusal
// whose upgrade is set (402): a personal network, and a team before its checkout,
// whose tier is still free, where the route gives access. A team reads what it
// holds on every tier. team-create is no Team route, so it needs no tier.
func TestTeamRoutesRefusedOutsideTheTier(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, _, _, clientSession := testTeamPersonalNetwork(t, ctx, "team-tier")
		created := createTestTeam(t, testNetworkTeams(server.NowUtc), clientSession, testTeamName("team-tier"))
		teamNetworkId := *created.NetworkId

		requireTierRefusal := func(err error) {
			t.Helper()
			refusal := &QuotaRefusalError{}
			if !errors.As(err, &refusal) {
				t.Fatalf("answered %v, want a QuotaRefusal", err)
			}
			if refusal.HttpStatus() != http.StatusPaymentRequired || !refusal.Refusal.Upgrade || refusal.Refusal.LimitKey != TeamTierLimitKey ||
				!strings.HasPrefix(refusal.Error(), "402 ") {
				t.Fatalf("the refusal is %d %+v", refusal.HttpStatus(), refusal.Refusal)
			}
		}
		for _, networkId := range []server.Id{personalNetworkId, teamNetworkId} {
			if NetworkTierOf(ctx, networkId) == NetworkTierTeam {
				t.Fatalf("%s is on the team tier before any checkout", networkId)
			}
			requireTierRefusal(RequireTeamTier(ctx, networkId))
			server.Tx(ctx, func(tx server.PgTx) {
				requireTierRefusal(RequireTeamTierInTx(ctx, tx, networkId))
			})
		}
		for _, tier := range []NetworkTier{NetworkTierFree, NetworkTierPro, NetworkTier("")} {
			requireTierRefusal(requireTeamTierOf(tier))
		}
		if err := requireTeamTierOf(NetworkTierTeam); err != nil {
			t.Fatalf("the team tier is refused: %v", err)
		}

		// an invitation, through the real tier, is refused the team's own Owner,
		// who still reads whom the team holds
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: teamNetworkId,
			UserId:    clientSession.ByJwt.UserId,
			MemberId:  created.MemberId,
		})
		invited, err := CreateNetworkMemberInvite(&CreateNetworkMemberInviteArgs{Email: "newcomer@example.com", Role: NetworkMemberRoleMember, ExpireDays: 7}, ownerSession)
		if invited != nil {
			t.Fatalf("the invitation answered %+v", invited)
		}
		requireTierRefusal(err)
		result, err := GetNetworkMembers(&GetNetworkMembersArgs{}, ownerSession)
		if err != nil || len(result.Members) != 1 || result.Members[0].MemberId != *created.MemberId {
			t.Fatalf("the member list answered its Owner %+v %v", result, err)
		}
		// the member list is refused a personal network, whose own owner calls it
		result, err = GetNetworkMembers(&GetNetworkMembersArgs{}, clientSession)
		if result != nil {
			t.Fatalf("the member list answered %+v", result)
		}
		requireTierRefusal(err)
	})
}

// On the team tier the member list is the Owner's: in member_id order, a page at
// a time, refused to a non-member, a Member, a pending Owner and a client token.
func TestTeamMembersOwnerReads(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, ownerUserId, ownerEmail, ownerPersonalSession := testTeamPersonalNetwork(t, ctx, "team-members-owner")
		created := createTestTeam(t, testNetworkTeams(server.NowUtc), ownerPersonalSession, testTeamName("team-members"))
		teamNetworkId := *created.NetworkId

		_, memberUserId, _, _ := testTeamPersonalNetwork(t, ctx, "team-members-member")
		_, outsiderUserId, _, _ := testTeamPersonalNetwork(t, ctx, "team-members-outsider")
		var member *NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			member, err = AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
				NetworkId: teamNetworkId,
				UserId:    memberUserId,
				Role:      NetworkMemberRoleMember,
			})
			server.Raise(err)
		})

		teams := testNetworkTeams(server.NowUtc)
		teams.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier {
			if networkId == teamNetworkId {
				return NetworkTierTeam
			}
			return NetworkTierFree
		}
		sessionOf := func(userId server.Id) *session.ClientSession {
			return session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: teamNetworkId,
				UserId:    userId,
			})
		}

		listed, err := teams.getMembers(&GetNetworkMembersArgs{}, sessionOf(ownerUserId))
		if err != nil || listed.More || len(listed.Members) != 2 {
			t.Fatalf("the Owner's list: %v %+v", err, listed)
		}
		byMemberId := map[server.Id]*NetworkMemberResult{}
		for i, result := range listed.Members {
			byMemberId[result.MemberId] = result
			if 0 < i && strings.Compare(listed.Members[i-1].MemberId.String(), result.MemberId.String()) >= 0 {
				t.Fatal("the list is not in member_id order")
			}
		}
		if owner := byMemberId[*created.MemberId]; owner == nil || owner.UserId != ownerUserId || owner.Role != NetworkMemberRoleOwner ||
			owner.Email == nil || *owner.Email != ownerEmail || owner.Pending {
			t.Fatalf("the Owner reads as %+v", owner)
		}
		if listedMember := byMemberId[member.MemberId]; listedMember == nil || listedMember.UserId != memberUserId ||
			listedMember.Role != NetworkMemberRoleMember || listedMember.Email != nil {
			t.Fatalf("the Member reads as %+v", listedMember)
		}

		// a page at a time
		teams.settings.MemberReadLimit = 1
		first, err := teams.getMembers(&GetNetworkMembersArgs{}, sessionOf(ownerUserId))
		if err != nil || !first.More || len(first.Members) != 1 || first.Members[0].MemberId != listed.Members[0].MemberId {
			t.Fatalf("the first page: %v %+v", err, first)
		}
		second, err := teams.getMembers(&GetNetworkMembersArgs{After: &first.Members[0].MemberId}, sessionOf(ownerUserId))
		if err != nil || second.More || len(second.Members) != 1 || second.Members[0].MemberId != listed.Members[1].MemberId {
			t.Fatalf("the second page: %v %+v", err, second)
		}

		// refused to anyone but the Owner until TEAM-M6-03's roles
		requireForbidden := func(clientSession *session.ClientSession) {
			t.Helper()
			result, err := teams.getMembers(&GetNetworkMembersArgs{}, clientSession)
			if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", http.StatusForbidden)) || result != nil {
				t.Fatalf("answered %v %+v, want 403", err, result)
			}
		}
		requireForbidden(sessionOf(memberUserId))
		requireForbidden(sessionOf(outsiderUserId))
		clientId := server.NewId()
		deviceId := server.NewId()
		requireForbidden(session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: teamNetworkId,
			UserId:    ownerUserId,
			ClientId:  &clientId,
			DeviceId:  &deviceId,
		}))
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE network_member SET pending = true WHERE member_id = $1`, *created.MemberId))
		})
		requireForbidden(sessionOf(ownerUserId))
	})
}

// A team's rows go with its network, and a deleted account's memberships and
// IdP identities with it, while the team it belonged to stays, still under its
// owner of record.
func TestTeamRowsGoWithTheirNetworkAndUser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, ownerUserId, _, ownerSession := testTeamPersonalNetwork(t, ctx, "team-rows-owner")
		memberNetworkId, memberUserId, _, _ := testTeamPersonalNetwork(t, ctx, "team-rows-member")

		removedTeam := createTestTeam(t, testNetworkTeams(server.NowUtc), ownerSession, testTeamName("team-rows-removed"))
		keptTeam := createTestTeam(t, testNetworkTeams(server.NowUtc), ownerSession, testTeamName("team-rows-kept"))
		removedTeamNetworkId := *removedTeam.NetworkId
		keptTeamNetworkId := *keptTeam.NetworkId
		removedOwnerOfRecord := *testNetworkAdminUserId(ctx, removedTeamNetworkId)
		keptOwnerOfRecord := *testNetworkAdminUserId(ctx, keptTeamNetworkId)

		idpId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, teamNetworkId := range []server.Id{removedTeamNetworkId, keptTeamNetworkId} {
				_, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
					NetworkId: teamNetworkId,
					UserId:    memberUserId,
					Role:      NetworkMemberRoleAuditor,
				})
				server.Raise(err)
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
				idpId, removedTeamNetworkId, "https://idp.example", "team-rows-client", "private_key_jwt",
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_idp_identity (idp_id, sub, user_id) VALUES ($1, $2, $3)`,
				idpId, "team-rows-sub", ownerUserId,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_idp_key (key_id, network_id, private_key_ciphertext, public_key, create_time, use_time) VALUES ($1, $2, $3, $3, $4, $4)`,
				server.NewId(), removedTeamNetworkId, []byte("team-rows-key"), server.NowUtc(),
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_invite (invite_id, network_id, token_sha256, email, role, expire_time) VALUES ($1, $2, $3, $4, $5, $6)`,
				server.NewId(), removedTeamNetworkId, []byte("team-rows-token-sha256-000000000"), "invitee@example.com", "member", server.NowUtc().Add(time.Hour),
			))
		})

		if removed, _ := RemoveNetwork(ctx, removedTeamNetworkId, nil); !removed {
			t.Fatal("the team network was not removed")
		}
		for _, table := range []string{"network_team", "network_member", "network_invite", "network_idp", "network_idp_key"} {
			if count := testTeamCount(ctx, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, removedTeamNetworkId); count != 0 {
				t.Fatalf("%s holds %d rows of the removed team", table, count)
			}
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_idp_identity WHERE idp_id = $1`, idpId); count != 0 {
			t.Fatalf("the removed team's IdP keeps %d identities", count)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_user WHERE user_id = $1`, removedOwnerOfRecord); count != 0 {
			t.Fatal("the removed team's owner of record remains")
		}

		// the member deletes its own account: its memberships go, the team stays
		if removed, _ := RemoveNetwork(ctx, memberNetworkId, nil); !removed {
			t.Fatal("the member's network was not removed")
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE user_id = $1`, memberUserId); count != 0 {
			t.Fatalf("the deleted user keeps %d memberships", count)
		}
		if GetNetworkTeam(ctx, keptTeamNetworkId) == nil {
			t.Fatal("the kept team went with its member")
		}
		if adminUserId := testNetworkAdminUserId(ctx, keptTeamNetworkId); adminUserId == nil || *adminUserId != keptOwnerOfRecord {
			t.Fatalf("the kept team's admin_user_id is %v", adminUserId)
		}
		if owner := GetNetworkMemberOfUser(ctx, keptTeamNetworkId, ownerUserId); owner == nil || owner.Role != NetworkMemberRoleOwner {
			t.Fatalf("the kept team's Owner is %+v", owner)
		}
	})
}

// The team routes at the team tier, for the SCIM bearer's tests.
func testScimTokenTeams() *networkTeams {
	teams := testNetworkTeams(server.NowUtc)
	teams.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam }
	return teams
}

// network_team.scim_token_sha256 as the table holds it, nil for NULL.
func testScimTokenColumn(ctx context.Context, networkId server.Id) (scimTokenSha256 []byte) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT scim_token_sha256 FROM network_team WHERE network_id = $1`, networkId).Scan(&scimTokenSha256))
	})
	return
}

// The network's SCIM bearer admin event actions, oldest first.
func testScimTokenEventActions(ctx context.Context, networkId server.Id) []string {
	actions := []string{}
	for _, action := range testAdminEventActions(ctx, networkId) {
		if strings.HasPrefix(action, AdminEventTargetScimToken+".") {
			actions = append(actions, action)
		}
	}
	return actions
}

// QD-828's issue and removal: the answer alone holds ur-scim-<secret>, 32 random bytes as an invite's are written, and
// the column only the whole bearer's SHA-256, which GetNetworkTeamScimTokenSha256 reads; a second issue replaces the
// first at once; remove turns SCIM off, once; each issue and removal is an admin event, and each issue owes the
// authority notice, which names no bearer.
func TestScimTokenIssueKeepsOnlyItsHash(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		teams := testScimTokenTeams()
		if _, ok := GetNetworkTeamScimTokenSha256(ctx, networkId); ok || testScimTokenColumn(ctx, networkId) != nil {
			t.Fatal("a new team holds a SCIM bearer")
		}

		first, err := teams.setScimToken(&NetworkScimTokenArgs{}, ownerSession)
		if err != nil || first.Error != nil || !first.ScimOn || first.Removed {
			t.Fatalf("the first issue: %v %+v", err, first)
		}
		secretText, found := strings.CutPrefix(first.ScimBearer, networkScimBearerPrefix)
		if !found {
			t.Fatal("the bearer lacks its prefix")
		}
		secret, err := networkInviteEncoding.DecodeString(secretText)
		if err != nil || len(secret) != DefaultNetworkTeamSettings().ScimBearerSecretByteCount || networkInviteEncoding.EncodeToString(secret) != secretText {
			t.Fatalf("the bearer's secret is not %d bytes as an invite's are written: %v", DefaultNetworkTeamSettings().ScimBearerSecretByteCount, err)
		}
		connect.AssertEqual(t, strings.HasSuffix(first.ScimUrl, "/scim/v2/"+networkId.String()), true)
		connect.AssertEqual(t, strings.Contains(first.String()+first.GoString()+fmt.Sprintf("%v %+v %#v", first, first, first), secretText), false)
		firstSha256 := sha256.Sum256([]byte(first.ScimBearer))
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId), firstSha256[:])
		stored, ok := GetNetworkTeamScimTokenSha256(ctx, networkId)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, stored, firstSha256[:])

		second, err := teams.setScimToken(&NetworkScimTokenArgs{}, ownerSession)
		if err != nil || second.Error != nil || !second.ScimOn || second.ScimBearer == "" || second.ScimBearer == first.ScimBearer {
			t.Fatalf("the second issue: %v %+v", err, second)
		}
		secondSha256 := sha256.Sum256([]byte(second.ScimBearer))
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId), secondSha256[:])

		removed, err := teams.setScimToken(&NetworkScimTokenArgs{Remove: true}, ownerSession)
		if err != nil || removed.Error != nil || !removed.Removed || removed.ScimOn || removed.ScimBearer != "" {
			t.Fatalf("the removal: %v %+v", err, removed)
		}
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId) == nil, true)
		if _, ok := GetNetworkTeamScimTokenSha256(ctx, networkId); ok {
			t.Fatal("a removed bearer still reads")
		}
		again, err := teams.setScimToken(&NetworkScimTokenArgs{Remove: true}, ownerSession)
		if err != nil || again.Error != nil || again.Removed || again.ScimOn {
			t.Fatalf("a removal with SCIM off: %v %+v", err, again)
		}

		connect.AssertEqual(t, testScimTokenEventActions(ctx, networkId), []string{
			AdminEventActionScimTokenIssue,
			AdminEventActionScimTokenIssue,
			AdminEventActionScimTokenRemove,
		})
		issues := 0
		for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
			if strings.Contains(notice.templateJson, secretText) || strings.Contains(notice.templateJson, second.ScimBearer) {
				t.Fatal("the notice names a bearer")
			}
			for _, change := range notice.changes(t) {
				if change["action"] == SecurityNetworkAuthorityScimToken {
					issues += 1
				}
			}
		}
		connect.AssertEqual(t, issues, 2)
	})
}

// Who may not issue or remove the bearer, each refused before anything changes: an Admin, a Member and a pending
// Owner of the team; a client token, an API key and an unsigned request identity of the Owner; a personal network's
// owner; and a network outside the team tier, refused with the team tier's QuotaRefusal. No refusal names a bearer.
func TestScimTokenRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		teams := testScimTokenTeams()
		issued, err := teams.setScimToken(&NetworkScimTokenArgs{}, ownerSession)
		if err != nil || issued.ScimBearer == "" {
			t.Fatalf("the issue: %v %+v", err, issued)
		}
		issuedSha256 := sha256.Sum256([]byte(issued.ScimBearer))

		ownerByJwt := ownerSession.ByJwt
		clientId := server.NewId()
		clientToken := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: ownerByJwt.UserId, MemberId: ownerByJwt.MemberId, ClientId: &clientId})
		apiKey := session.Testing_CreateClientSession(ctx, ownerByJwt)
		apiKey.ApiKeyAuthenticated = true
		unsigned := session.Testing_CreateClientSession(ctx, ownerByJwt)
		unsigned.UnsignedIdentity = true
		_, _, _, personal := testTeamPersonalNetwork(t, ctx, "scim-token-personal")
		refusedSessions := map[string]*session.ClientSession{
			"an Admin":                 newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false),
			"a Member":                 newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false),
			"a pending Owner":          newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, true),
			"a client token":           clientToken,
			"an API key":               apiKey,
			"an unsigned identity":     unsigned,
			"a personal network owner": personal,
		}
		for name, refusedSession := range refusedSessions {
			for _, args := range []*NetworkScimTokenArgs{{}, {Remove: true}} {
				result, err := teams.setScimToken(args, refusedSession)
				if err == nil {
					t.Errorf("%s set the bearer (remove %t): %+v", name, args.Remove, result)
					continue
				}
				if strings.Contains(err.Error(), networkScimBearerPrefix) {
					t.Errorf("%s's refusal names a bearer: %s", name, err)
				}
			}
		}

		outside := testNetworkTeams(server.NowUtc)
		outside.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierPro }
		_, err = outside.setScimToken(&NetworkScimTokenArgs{}, ownerSession)
		refusal := &QuotaRefusalError{}
		if !errors.As(err, &refusal) || refusal.Refusal.LimitKey != TeamTierLimitKey || !refusal.Refusal.Upgrade {
			t.Fatalf("a network outside the team tier: %v", err)
		}

		// nothing changed: the issued bearer's hash stands, and the issue is the only event
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId), issuedSha256[:])
		connect.AssertEqual(t, testScimTokenEventActions(ctx, networkId), []string{AdminEventActionScimTokenIssue})

		// a team whose plan lapsed still takes the bearer back, or it would deny members again once the plan is paid
		removed, err := outside.setScimToken(&NetworkScimTokenArgs{Remove: true}, ownerSession)
		if err != nil || !removed.Removed || removed.ScimOn || testScimTokenColumn(ctx, networkId) != nil {
			t.Fatalf("a lapsed team's bearer stays: %v %+v", err, removed)
		}
	})
}

// `ur admin scim-token` by one-command admin tokens: an Owner's token issues once and a replay answers the first
// without its bearer, which the use's stored answer never holds, and runs nothing; a removal's replay answers it
// again; a token without the all scope, and an Admin's token, are refused and spend no use.
func TestScimTokenByAdminTokenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		teams := testScimTokenTeams()

		jti := server.NewId().String()
		first, err := teams.setScimToken(&NetworkScimTokenArgs{}, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, jti))
		if err != nil || first.Error != nil || !first.ScimOn || first.ScimBearer == "" {
			t.Fatalf("the first use: %v %+v", err, first)
		}
		replay, err := teams.setScimToken(&NetworkScimTokenArgs{}, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, jti))
		if err != nil || replay.Error != nil || !replay.ScimOn || replay.ScimBearer != "" || replay.ScimUrl != first.ScimUrl {
			t.Fatalf("the replay: %v %+v", err, replay)
		}
		firstSha256 := sha256.Sum256([]byte(first.ScimBearer))
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId), firstSha256[:])
		connect.AssertEqual(t, testScimTokenEventActions(ctx, networkId), []string{AdminEventActionScimTokenIssue})
		stored, found := testAdminTokenUseResult(ctx, jti)
		if !found || bytes.Contains(stored, []byte(first.ScimBearer)) || bytes.Contains(stored, []byte(networkScimBearerPrefix)) {
			t.Fatalf("the use's stored answer: found %t, %q", found, stored)
		}

		removeJti := server.NewId().String()
		removed, err := teams.setScimToken(&NetworkScimTokenArgs{Remove: true}, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, removeJti))
		if err != nil || !removed.Removed || removed.ScimOn {
			t.Fatalf("the removal: %v %+v", err, removed)
		}
		removedAgain, err := teams.setScimToken(&NetworkScimTokenArgs{Remove: true}, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, removeJti))
		if err != nil || !removedAgain.Removed || removedAgain.ScimOn {
			t.Fatalf("the removal's replay: %v %+v", err, removedAgain)
		}
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId) == nil, true)

		narrowJti := server.NewId().String()
		if _, err := teams.setScimToken(&NetworkScimTokenArgs{}, testAdminCommandSession(t, ctx, ownerSession, []string{"auth_keys"}, narrowJti)); err == nil {
			t.Fatal("a token without all issued a bearer")
		}
		adminSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false)
		adminJti := server.NewId().String()
		if _, err := teams.setScimToken(&NetworkScimTokenArgs{}, testAdminCommandSession(t, ctx, adminSession, []string{"all"}, adminJti)); err == nil {
			t.Fatal("an Admin's token issued a bearer")
		}
		for _, refusedJti := range []string{narrowJti, adminJti} {
			if _, found := testAdminTokenUseResult(ctx, refusedJti); found {
				t.Fatal("a refused token spent its use")
			}
		}
		connect.AssertEqual(t, testScimTokenColumn(ctx, networkId) == nil, true)
		connect.AssertEqual(t, testScimTokenEventActions(ctx, networkId), []string{AdminEventActionScimTokenIssue, AdminEventActionScimTokenRemove})
	})
}
