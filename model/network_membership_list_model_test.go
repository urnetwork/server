//go:build sidecar_pending

package model

// The account membership read over the private MG6 network and seat stores.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Applies the signature and standing checks of an authenticated request.
func testAccountMembershipSession(t testing.TB, ctx context.Context, signed string) *session.ClientSession {
	t.Helper()
	byJwt, err := session.ParseByJwt(ctx, signed)
	if err != nil {
		t.Fatalf("parse the test sign-in: %v", err)
	}
	if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil {
		t.Fatalf("verify the test sign-in: %v", err)
	}
	clientSession := session.Testing_CreateClientSession(ctx, byJwt)
	t.Cleanup(clientSession.Cancel)
	return clientSession
}

// Compares the whole list and rejects duplicates or rows from another account.
func requireAccountMemberships(t testing.TB, clientSession *session.ClientSession, want []AccountNetworkMembership) *GetAccountNetworksResult {
	t.Helper()
	result, err := GetAccountNetworks(clientSession)
	if err != nil || result == nil {
		t.Fatalf("the membership read returned %v, %v", result, err)
	}
	if len(result.Networks) != len(want) {
		t.Fatalf("the membership read returned %d networks, want %d", len(result.Networks), len(want))
	}
	wantById := make(map[server.Id]AccountNetworkMembership, len(want))
	for _, membership := range want {
		wantById[membership.NetworkId] = membership
	}
	for _, membership := range result.Networks {
		expected, ok := wantById[membership.NetworkId]
		if !ok || !reflect.DeepEqual(membership, expected) {
			t.Fatalf("unexpected membership %+v", membership)
		}
		delete(wantById, membership.NetworkId)
	}
	return result
}

// An ordinary member sees their own live memberships across all roles.
func TestGetAccountNetworksListsOnlyThePersonsLiveMemberships(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		now := server.NowUtc()
		personalId, userId, _, personal := testTeamPersonalNetwork(t, ctx, "account-networks")
		t.Cleanup(personal.Cancel)
		testingAddTierBalance(t, ctx, personalId, true, now.Add(-time.Hour), now.Add(time.Hour))
		want := []AccountNetworkMembership{{NetworkId: personalId, NetworkName: personal.ByJwt.NetworkName, Role: NetworkMemberRoleOwner, Rights: []string{}, Tier: NetworkTierPro}}

		var memberNetworkId server.Id
		var freeNetworkId server.Id
		for _, role := range []NetworkMemberRole{
			NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin,
			NetworkMemberRoleItAdmin, NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
		} {
			networkId, _ := newTestSignInTeam(t, ctx, role == NetworkMemberRoleNetworkAdmin)
			addTestSignInMember(t, ctx, networkId, userId, role, false)
			tier := NetworkTierFree
			switch role {
			case NetworkMemberRoleOwner:
				start, end := testingTeamPeriod()
				testingAddTeamGrant(t, ctx, networkId, start, end)
				tier = NetworkTierTeam
			case NetworkMemberRoleAuditor:
				freeNetworkId = networkId
			case NetworkMemberRoleMember:
				memberNetworkId = networkId
			}
			want = append(want, AccountNetworkMembership{NetworkId: networkId, NetworkName: "team-" + networkId.String(), Role: role, Rights: []string{}, Tier: tier})
		}
		otherId, otherUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, otherId, "other-"+otherId.String(), otherUserId)
		otherTeamId, _ := newTestSignInTeam(t, ctx, false)
		addTestSignInMember(t, ctx, otherTeamId, otherUserId, NetworkMemberRoleAdmin, false)
		addTestSignInMember(t, ctx, otherTeamId, userId, NetworkMemberRoleMember, true)
		expiredTeamId, _ := newTestSignInTeam(t, ctx, false)
		expired := addTestSignInMember(t, ctx, expiredTeamId, userId, NetworkMemberRoleAdmin, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, expired.MemberId, now.Add(-time.Minute)))
		})

		signed, _, err := MintNetworkSignIn(ctx, userId, memberNetworkId, "network_switch", false)
		if err != nil || signed == "" {
			t.Fatalf("mint the ordinary member's sign-in: %v", err)
		}
		result := requireAccountMemberships(t, testAccountMembershipSession(t, ctx, signed), want)
		if _, localOk, _, sharedOk := Testing_NetworkTierCacheEntries(ctx, freeNetworkId); localOk || sharedOk {
			t.Fatal("the membership read populated tier caches")
		}

		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string][]map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &wire); err != nil || len(wire) != 2 || len(wire["networks"]) != len(want) || len(wire["closed"]) != 2 {
			t.Fatalf("unexpected membership wire envelope: %v", err)
		}
		for _, membership := range wire["networks"] {
			if len(membership) != 5 || membership["network_id"] == nil || membership["network_name"] == nil || membership["role"] == nil ||
				membership["rights"] == nil || membership["tier"] == nil {
				t.Fatal("the membership response did not carry exactly the five account fields")
			}
		}
		// the two teams that are closed to the person now are told apart from
		// those, with the reason, and open nothing
		wantClosed := map[server.Id]ClosedNetworkMembership{
			otherTeamId:   {NetworkId: otherTeamId, NetworkName: "team-" + otherTeamId.String(), Role: NetworkMemberRoleMember, Reason: ClosedNetworkAwaitsAdmin},
			expiredTeamId: {NetworkId: expiredTeamId, NetworkName: "team-" + expiredTeamId.String(), Role: NetworkMemberRoleAdmin, Reason: ClosedNetworkSignInDue},
		}
		for _, closed := range result.Closed {
			if closed != wantClosed[closed.NetworkId] {
				t.Fatalf("unexpected closed team %+v", closed)
			}
			delete(wantClosed, closed.NetworkId)
			if signed, signIn, err := MintNetworkSignIn(ctx, userId, closed.NetworkId, "network_switch", false); signed != "" || signIn != nil && err == nil {
				t.Fatalf("a closed team signs the person in: %v", err)
			}
		}
		for _, closed := range wire["closed"] {
			if len(closed) != 4 || closed["network_id"] == nil || closed["network_name"] == nil || closed["role"] == nil || closed["reason"] == nil {
				t.Fatal("a closed team did not carry exactly its four fields")
			}
		}
	})
}

// Conversion keeps one network under the person's old and renewed sign-ins.
func TestGetAccountNetworksKeepsConvertedNetworkWithItsFirstOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId, _, personal := testTeamPersonalNetwork(t, ctx, "account-converted")
		t.Cleanup(personal.Cancel)
		signed, _, err := MintNetworkSignIn(ctx, userId, networkId, "password", false)
		if err != nil || signed == "" {
			t.Fatalf("mint the sign-in before conversion: %v", err)
		}
		original := testAccountMembershipSession(t, ctx, signed)
		want := []AccountNetworkMembership{{NetworkId: networkId, NetworkName: personal.ByJwt.NetworkName, Role: NetworkMemberRoleOwner, Rights: []string{}, Tier: NetworkTierFree}}
		requireAccountMemberships(t, original, want)

		converted, err := CreateNetworkTeam(&CreateNetworkTeamArgs{}, original)
		if err != nil || converted == nil || converted.Error != nil || converted.NetworkId == nil || *converted.NetworkId != networkId || converted.ByJwt == "" {
			t.Fatalf("convert the test network in place: %v", err)
		}
		adopted := testAccountMembershipSession(t, ctx, signed)
		if adopted.ByJwt.MemberId == nil || *adopted.ByJwt.MemberId != userId {
			t.Fatal("the old sign-in was not adopted as the first owner's membership")
		}
		requireAccountMemberships(t, adopted, want)
		requireAccountMemberships(t, testAccountMembershipSession(t, ctx, converted.ByJwt), want)
	})
}

// A credential that is not a person's own network sign-in, and the status
// requirePersonNetworkSignIn refuses it with.
type testPersonSignInRefusal struct {
	name   string
	status int
	set    func(*session.ClientSession)
}

// Every credential class requirePersonNetworkSignIn refuses, each set on a
// session that names a person and a network.
func testPersonSignInRefusals() []testPersonSignInRefusal {
	id := server.NewId()
	return []testPersonSignInRefusal{
		{name: "missing jwt", status: http.StatusUnauthorized, set: func(s *session.ClientSession) { s.ByJwt = nil }},
		{name: "missing context", status: http.StatusUnauthorized, set: func(s *session.ClientSession) { s.Ctx = nil }},
		{name: "missing account", status: http.StatusUnauthorized, set: func(s *session.ClientSession) { s.ByJwt.UserId = server.Id{} }},
		{name: "missing network", status: http.StatusUnauthorized, set: func(s *session.ClientSession) { s.ByJwt.NetworkId = server.Id{} }},
		{name: "client", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.ClientId = &id }},
		{name: "device", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.DeviceId = &id }},
		{name: "sidecar", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.StrictExp = true }},
		{name: "guest", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.GuestMode = true }},
		{name: "lag guest", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.LagGuest = true }},
		{name: "API key", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ApiKeyAuthenticated = true }},
		{name: "API key auth code", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.ByJwt.ApiKeyId = &id }},
		{name: "unsigned", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.UnsignedIdentity = true }},
		{name: "admin command", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.AdminCommand = &session.AdminCommandUse{} }},
		{name: "OAuth client", status: http.StatusForbidden, set: func(s *session.ClientSession) { s.OauthClient = &session.OauthClientUse{} }},
	}
}

// A session for one refusal: a person and a network, with the refusal's
// credential class set on it.
func testPersonSignInRefusalSession(t testing.TB, refusal testPersonSignInRefusal) *session.ClientSession {
	t.Helper()
	clientSession := &session.ClientSession{Ctx: t.Context(), ByJwt: &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}}
	refusal.set(clientSession)
	return clientSession
}

// Credential classes cannot invoke the account read on behalf of a person.
func TestGetAccountNetworksRequiresAPersonsSignIn(t *testing.T) {
	if result, err := GetAccountNetworks(nil); result != nil || err == nil || !strings.HasPrefix(err.Error(), "401 ") {
		t.Fatalf("the absent session returned %v, %v", result, err)
	}
	for _, refusal := range testPersonSignInRefusals() {
		result, err := GetAccountNetworks(testPersonSignInRefusalSession(t, refusal))
		if result != nil || err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", refusal.status)) {
			t.Errorf("%s returned %v, %v, want status %d", refusal.name, result, err, refusal.status)
		}
	}
}

// The list stops at its setting and says more follow; a non-positive limit
// lists one, and the default lists every network a person signs in to.
func TestGetAccountNetworksStopsAtItsLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		personalId, userId, _, personal := testTeamPersonalNetwork(t, ctx, "account-limit")
		t.Cleanup(personal.Cancel)
		teamId, _ := newTestSignInTeam(t, ctx, false)
		addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleMember, false)
		signed, _, err := MintNetworkSignIn(ctx, userId, personalId, "password", false)
		if err != nil || signed == "" {
			t.Fatalf("mint the sign-in: %v", err)
		}
		clientSession := testAccountMembershipSession(t, ctx, signed)

		for _, limit := range []int{1, 0, -1} {
			result, err := getAccountNetworks(clientSession, &AccountNetworksSettings{NetworkReadLimit: limit})
			if err != nil || result == nil || len(result.Networks) != 1 || !result.More {
				t.Fatalf("a limit of %d answered %+v, %v", limit, result, err)
			}
			if networkId := result.Networks[0].NetworkId; networkId != personalId && networkId != teamId {
				t.Fatalf("a limit of %d answered another person's network", limit)
			}
		}
		result, err := GetAccountNetworks(clientSession)
		if err != nil || result == nil || len(result.Networks) != 2 || result.More {
			t.Fatalf("the default limit answered %+v, %v", result, err)
		}
		encoded, err := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), `"more"`) {
			t.Fatalf("a whole list carries more: %s, %v", encoded, err)
		}
	})
}

// A sign-in as the bounded and the unbounded reads answer it, comparable.
type testAccountSignIn struct {
	networkId   server.Id
	networkName string
	userId      server.Id
	memberId    server.Id
	role        NetworkMemberRole
	ssoRequired bool
}

func testAccountSignIns(signIns []*NetworkSignIn) []testAccountSignIn {
	out := make([]testAccountSignIn, len(signIns))
	for i, signIn := range signIns {
		out[i] = testAccountSignIn{
			networkId:   signIn.NetworkId,
			networkName: signIn.NetworkName,
			userId:      signIn.UserId,
			role:        signIn.Role,
			ssoRequired: signIn.SsoRequired,
		}
		if signIn.MemberId != nil {
			out[i].memberId = *signIn.MemberId
		}
	}
	return out
}

// The bounded read keeps ResolveNetworkSignIn's rules: the person's personal
// networks, then each team it holds a live membership of, each in network id
// order, and nothing else: no pending membership, none past or at its reauth
// deadline, no team whose owner of record the person is, no membership of a
// network that is no team or of one that is gone, and no one else's network.
// The unbounded read lists the same sign-ins. Each limit answers the first
// sign-ins and says whether more follow.
func TestGetNetworkSignInsOfUserWithQueryKeepsTheSignInRules(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// the reauth deadline column keeps microseconds, so the boundary is exact
		now := server.NowUtc().Truncate(time.Microsecond)
		insertNetwork := func(networkId server.Id, ownerId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
					networkId, "signins-"+networkId.String(), ownerId,
				))
			})
		}
		setReauthDeadline := func(member *NetworkMember, deadline time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, member.MemberId, deadline))
			})
		}
		insertBareMember := func(networkId server.Id, userId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $3, $4)`,
					server.NewId(), networkId, userId, string(NetworkMemberRoleAdmin),
				))
			})
		}

		userId := server.NewId()
		personalId := server.NewId()
		Testing_CreateNetwork(ctx, personalId, "signins-"+personalId.String(), userId)
		// a second network of the person's own, as an account from before teams may hold
		secondPersonalId := server.NewId()
		insertNetwork(secondPersonalId, userId)
		personal := []testAccountSignIn{
			{networkId: personalId, networkName: "signins-" + personalId.String(), userId: userId, role: NetworkMemberRoleOwner},
			{networkId: secondPersonalId, networkName: "signins-" + secondPersonalId.String(), userId: userId, role: NetworkMemberRoleOwner},
		}

		ssoTeamId, _ := newTestSignInTeam(t, ctx, true)
		ssoMember := addTestSignInMember(t, ctx, ssoTeamId, userId, NetworkMemberRoleAdmin, false)
		deadlineTeamId, _ := newTestSignInTeam(t, ctx, false)
		deadlineMember := addTestSignInMember(t, ctx, deadlineTeamId, userId, NetworkMemberRoleMember, false)
		setReauthDeadline(deadlineMember, now.Add(time.Hour))
		teams := []testAccountSignIn{
			{networkId: ssoTeamId, networkName: "team-" + ssoTeamId.String(), userId: userId, memberId: ssoMember.MemberId, role: NetworkMemberRoleAdmin, ssoRequired: true},
			{networkId: deadlineTeamId, networkName: "team-" + deadlineTeamId.String(), userId: userId, memberId: deadlineMember.MemberId, role: NetworkMemberRoleMember},
		}

		// none of these signs the person in
		pendingTeamId, _ := newTestSignInTeam(t, ctx, false)
		addTestSignInMember(t, ctx, pendingTeamId, userId, NetworkMemberRoleMember, true)
		expiredTeamId, _ := newTestSignInTeam(t, ctx, false)
		setReauthDeadline(addTestSignInMember(t, ctx, expiredTeamId, userId, NetworkMemberRoleOwner, false), now.Add(-time.Minute))
		boundaryTeamId, _ := newTestSignInTeam(t, ctx, false)
		setReauthDeadline(addTestSignInMember(t, ctx, boundaryTeamId, userId, NetworkMemberRoleOwner, false), now)
		ownerOfRecordTeamId := server.NewId()
		insertNetwork(ownerOfRecordTeamId, userId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, ownerOfRecordTeamId))
		})
		otherUserId, otherNetworkId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, otherNetworkId, "signins-"+otherNetworkId.String(), otherUserId)
		insertBareMember(otherNetworkId, userId)
		insertBareMember(server.NewId(), userId)
		otherTeamId, _ := newTestSignInTeam(t, ctx, false)
		addTestSignInMember(t, ctx, otherTeamId, otherUserId, NetworkMemberRoleOwner, false)
		addTestSignInMember(t, ctx, ssoTeamId, otherUserId, NetworkMemberRoleMember, false)

		byNetworkId := func(a testAccountSignIn, b testAccountSignIn) int {
			return a.networkId.Cmp(b.networkId)
		}
		slices.SortFunc(personal, byNetworkId)
		slices.SortFunc(teams, byNetworkId)
		want := slices.Concat(personal, teams)

		read := func(limit int) (signIns []testAccountSignIn, more bool) {
			server.Db(ctx, func(conn server.PgConn) {
				var bounded []*NetworkSignIn
				bounded, more = getNetworkSignInsOfUserWithQuery(ctx, conn, userId, now, limit)
				signIns = testAccountSignIns(bounded)
			})
			return
		}
		signIns, more := read(DefaultAccountNetworksSettings().NetworkReadLimit)
		if !slices.Equal(signIns, want) || more {
			t.Fatalf("the bounded read listed %+v, more %t; want %+v", signIns, more, want)
		}
		unbounded := testAccountSignIns(GetNetworkSignInsOfUser(ctx, userId, now))
		slices.SortFunc(unbounded, byNetworkId)
		sorted := slices.SortedFunc(slices.Values(want), byNetworkId)
		if !slices.Equal(unbounded, sorted) {
			t.Fatalf("the unbounded read listed %+v, the bounded %+v", unbounded, sorted)
		}
		for limit := -1; limit <= len(want)+1; limit += 1 {
			signIns, more := read(limit)
			wantSignIns := want[:min(max(limit, 0), len(want))]
			if !slices.Equal(signIns, wantSignIns) || more != (limit < len(want)) {
				t.Fatalf("a limit of %d listed %+v, more %t", limit, signIns, more)
			}
		}
	})
}

// The account read holds one connection, however many networks the person
// signs in to: the sign-ins are one statement and the tiers ride the same
// connection, so no network is resolved on a connection of its own, and a
// limit below the count answers its first networks and more on that one
// connection too.
func TestGetAccountNetworksReadsOnOneConnection(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		personalId, userId, _, personal := testTeamPersonalNetwork(t, ctx, "account-one-read")
		t.Cleanup(personal.Cancel)
		teamIds := []server.Id{}
		for range 5 {
			teamId, _ := newTestSignInTeam(t, ctx, false)
			addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleMember, false)
			teamIds = append(teamIds, teamId)
		}
		slices.SortFunc(teamIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		signed, _, err := MintNetworkSignIn(ctx, userId, personalId, "password", false)
		if err != nil || signed == "" {
			t.Fatalf("mint the sign-in: %v", err)
		}
		byJwt := testAccountMembershipSession(t, ctx, signed).ByJwt

		// Nothing fails the test while the tripwire is armed: each read's
		// outcome is checked after it is taken down.
		type accountRead struct {
			result    *GetAccountNetworksResult
			err       error
			recovered any
		}
		attempts, stop := server.DenyPostgresForTest(t)
		read := func(settings *AccountNetworksSettings) (out accountRead) {
			permitted, revoke := server.PermitPostgresAcquisitionForTest(t, ctx)
			defer revoke()
			clientSession := session.Testing_CreateClientSession(permitted, byJwt)
			defer clientSession.Cancel()
			out.recovered = server.HandleError(func() {
				out.result, out.err = getAccountNetworks(clientSession, settings)
			})
			return
		}
		whole := read(DefaultAccountNetworksSettings())
		limited := read(&AccountNetworksSettings{NetworkReadLimit: 2})
		stop()

		for _, r := range []accountRead{whole, limited} {
			if r.recovered != nil || r.err != nil || r.result == nil {
				t.Fatalf("the account read took more than one connection: %v, %v", r.recovered, r.err)
			}
		}
		if n := attempts(); n != 2 {
			t.Fatalf("two account reads acquired %d connections, want 2", n)
		}
		wantIds := append([]server.Id{personalId}, teamIds...)
		readIds := func(result *GetAccountNetworksResult) []server.Id {
			networkIds := []server.Id{}
			for _, membership := range result.Networks {
				networkIds = append(networkIds, membership.NetworkId)
			}
			return networkIds
		}
		if networkIds := readIds(whole.result); !slices.Equal(networkIds, wantIds) || whole.result.More {
			t.Fatalf("the whole read listed %v, more %t; want %v", networkIds, whole.result.More, wantIds)
		}
		if networkIds := readIds(limited.result); !slices.Equal(networkIds, wantIds[:2]) || !limited.result.More {
			t.Fatalf("a limit of 2 listed %v, more %t; want %v", networkIds, limited.result.More, wantIds[:2])
		}
	})
}
