//go:build sidecar_pending

package model

// The account membership read over the private MG6 network and seat stores.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
		if !ok || membership != expected {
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
		want := []AccountNetworkMembership{{NetworkId: personalId, NetworkName: personal.ByJwt.NetworkName, Role: NetworkMemberRoleOwner, Tier: NetworkTierPro}}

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
			want = append(want, AccountNetworkMembership{NetworkId: networkId, NetworkName: "team-" + networkId.String(), Role: role, Tier: tier})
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
		if err := json.Unmarshal(encoded, &wire); err != nil || len(wire) != 1 || len(wire["networks"]) != len(want) {
			t.Fatalf("unexpected membership wire envelope: %v", err)
		}
		for _, membership := range wire["networks"] {
			if len(membership) != 4 || membership["network_id"] == nil || membership["network_name"] == nil || membership["role"] == nil || membership["tier"] == nil {
				t.Fatal("the membership response did not carry exactly the four account fields")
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
		want := []AccountNetworkMembership{{NetworkId: networkId, NetworkName: personal.ByJwt.NetworkName, Role: NetworkMemberRoleOwner, Tier: NetworkTierFree}}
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
