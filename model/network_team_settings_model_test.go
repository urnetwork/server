//go:build sidecar_pending

package model

// GET /network/team-settings (AN-12) on the private stack, with MG6: the
// team's Owners and Admins read it and no other role, a team with and without
// an IdP, SCIM and domains, a domain waiting to verify, its seats with and
// without a live subscription, a converted network's first Owner, and never a
// secret or a person in the answer.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A team on the team tier, as team-create and a checkout leave one.
func testTeamSettingsTeam(t testing.TB, ctx context.Context) server.Id {
	t.Helper()
	networkId, _ := newTestSignInTeam(t, ctx, false)
	start, end := testingTeamPeriod()
	testingAddTeamGrant(t, ctx, networkId, start, end)
	return networkId
}

// A person with a personal network of its own, a member of the team in role,
// and its sign-in to the team as the network switch mints it.
func testTeamSettingsMember(t testing.TB, ctx context.Context, networkId server.Id, role NetworkMemberRole) (*NetworkMember, *session.ClientSession) {
	t.Helper()
	userId := server.NewId()
	Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
	member := addTestSignInMember(t, ctx, networkId, userId, role, false)
	signed, _, err := MintNetworkSignIn(ctx, userId, networkId, "network_switch", false)
	if err != nil || signed == "" {
		t.Fatalf("mint the %s's sign-in: %v", role, err)
	}
	return member, testAccountMembershipSession(t, ctx, signed)
}

// A session in the user's name on the network, with no sign-in behind it: what
// a credential of someone the read must not answer would carry.
func testTeamSettingsSessionOf(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id) *session.ClientSession {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
	t.Cleanup(clientSession.Cancel)
	return clientSession
}

// The read refused 403 with its fixed text.
func requireTeamSettingsRefused(t testing.TB, result *GetNetworkTeamSettingsResult, err error, what string) {
	t.Helper()
	if result != nil || err == nil || err.Error() != fmt.Sprintf("%d %s", http.StatusForbidden, networkTeamSettingsRefusedMessage) {
		t.Fatalf("%s: answered %+v, %v, want the 403 refusal", what, result, err)
	}
}

// The read refused 402 with the team tier's QuotaRefusal, upgrade set.
func requireTeamSettingsTierRefused(t testing.TB, result *GetNetworkTeamSettingsResult, err error, what string) {
	t.Helper()
	refusal := &QuotaRefusalError{}
	if result != nil || !errors.As(err, &refusal) {
		t.Fatalf("%s: answered %+v, %v, want a QuotaRefusal", what, result, err)
	}
	if refusal.HttpStatus() != http.StatusPaymentRequired || !refusal.Refusal.Upgrade || refusal.Refusal.LimitKey != TeamTierLimitKey {
		t.Fatalf("%s: the refusal is %d %+v", what, refusal.HttpStatus(), refusal.Refusal)
	}
}

func requireTeamSettingsRead(t testing.TB, result *GetNetworkTeamSettingsResult, err error, what string) *GetNetworkTeamSettingsResult {
	t.Helper()
	if err != nil || result == nil || result.Idp == nil || result.Scim == nil || result.Seats == nil || result.Domains == nil || result.Idp.Providers == nil {
		t.Fatalf("%s: answered %+v, %v", what, result, err)
	}
	return result
}

// The keys of a JSON object.
func testTeamSettingsKeys(t testing.TB, raw json.RawMessage) []string {
	t.Helper()
	object := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("not an object: %v", err)
	}
	keys := []string{}
	for key := range object {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// The answer on the wire carries exactly its fields, and none of the strings
// the read must never answer.
func requireTeamSettingsWire(t testing.TB, result *GetNetworkTeamSettingsResult, never ...string) {
	t.Helper()
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &top); err != nil {
		t.Fatal(err)
	}
	wantTop := []string{"domains", "idp", "scim", "seats"}
	if result.MoreDomains {
		wantTop = []string{"domains", "idp", "more_domains", "scim", "seats"}
	}
	if keys := testTeamSettingsKeys(t, encoded); !slices.Equal(keys, wantTop) {
		t.Fatalf("the answer's keys are %v, want %v", keys, wantTop)
	}
	wantIdp := []string{"access_days", "connected", "providers", "sso_required"}
	if result.Idp.More {
		wantIdp = []string{"access_days", "connected", "more", "providers", "sso_required"}
	}
	if result.Idp.KeyUrl != "" {
		// where vault can seal a key; this team has made none
		wantIdp = slices.Insert(wantIdp, 2, "key_url")
	}
	if keys := testTeamSettingsKeys(t, top["idp"]); !slices.Equal(keys, wantIdp) {
		t.Fatalf("idp's keys are %v, want %v", keys, wantIdp)
	}
	idp := struct {
		Providers []json.RawMessage `json:"providers"`
	}{}
	if err := json.Unmarshal(top["idp"], &idp); err != nil || idp.Providers == nil {
		t.Fatalf("idp's providers are not a list: %v", err)
	}
	used := 0
	for _, provider := range idp.Providers {
		keys := testTeamSettingsKeys(t, provider)
		// the one that the team's sign-ins go to says so (decision 1442)
		if i := slices.Index(keys, "used"); 0 <= i {
			used += 1
			keys = slices.Delete(keys, i, i+1)
		}
		if !slices.Equal(keys, []string{"client_auth", "client_id", "idp_id", "issuer"}) {
			t.Fatalf("a provider's keys are %v", keys)
		}
	}
	if 1 < used || used == 0 && 0 < len(idp.Providers) && !result.Idp.More {
		t.Fatalf("%d of the providers are in use", used)
	}
	if keys := testTeamSettingsKeys(t, top["scim"]); !slices.Equal(keys, []string{"enabled"}) {
		t.Fatalf("scim's keys are %v", keys)
	}
	if keys := testTeamSettingsKeys(t, top["seats"]); !slices.Equal(keys, []string{"paid", "used"}) {
		t.Fatalf("seats' keys are %v", keys)
	}
	if string(top["domains"]) == "null" {
		t.Fatal("domains is null, want a list")
	}
	text := string(encoded)
	for _, word := range append([]string{"secret_ciphertext", "scim_token", "acme_token", "email", "user_id", "member_id"}, never...) {
		if word != "" && strings.Contains(text, word) {
			t.Fatalf("the answer carries %q", word)
		}
	}
}

// The team's Owners and Admins read it; every other role, a member still
// waiting for an admin, the team's owner of record and a person outside the
// team are refused 403, each answered nothing.
func TestGetNetworkTeamSettingsAnswersOwnersAndAdminsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		networkId, ownerOfRecordId := newTestSignInTeam(t, ctx, false)
		start, end := testingTeamPeriod()
		testingAddTeamGrant(t, ctx, networkId, start, end)

		for _, role := range []NetworkMemberRole{
			NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin,
			NetworkMemberRoleItAdmin, NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
		} {
			_, memberSession := testTeamSettingsMember(t, ctx, networkId, role)
			result, err := GetNetworkTeamSettings(memberSession)
			switch role {
			case NetworkMemberRoleOwner, NetworkMemberRoleAdmin:
				requireTeamSettingsRead(t, result, err, string(role))
			default:
				requireTeamSettingsRefused(t, result, err, string(role))
			}
		}

		// a member still waiting for an admin after its first IdP sign-in,
		// though its role is Admin
		pendingUserId := server.NewId()
		addTestSignInMember(t, ctx, networkId, pendingUserId, NetworkMemberRoleAdmin, true)
		result, err := GetNetworkTeamSettings(testTeamSettingsSessionOf(t, ctx, networkId, pendingUserId))
		requireTeamSettingsRefused(t, result, err, "a pending Admin")

		// the synthetic admin_user_id holds no membership and reads nothing
		result, err = GetNetworkTeamSettings(testTeamSettingsSessionOf(t, ctx, networkId, ownerOfRecordId))
		requireTeamSettingsRefused(t, result, err, "the owner of record")

		// an Owner of another team, named on this one
		otherTeamId := testTeamSettingsTeam(t, ctx)
		otherOwner, _ := testTeamSettingsMember(t, ctx, otherTeamId, NetworkMemberRoleOwner)
		result, err = GetNetworkTeamSettings(testTeamSettingsSessionOf(t, ctx, networkId, otherOwner.UserId))
		requireTeamSettingsRefused(t, result, err, "another team's Owner")

		// a removed Admin
		removedUserId := server.NewId()
		removed := addTestSignInMember(t, ctx, networkId, removedUserId, NetworkMemberRoleAdmin, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, removed.MemberId))
		})
		result, err = GetNetworkTeamSettings(testTeamSettingsSessionOf(t, ctx, networkId, removedUserId))
		requireTeamSettingsRefused(t, result, err, "a removed Admin")
	})
}

// A team as team-create leaves it answers no IdP, SCIM off, no domain and no
// seats: it holds none that it bought, so the members who used it lately count,
// and none has. With an IdP that keeps a sealed client secret, sign-in required, a
// SCIM bearer, a verified domain and one waiting to verify, a live
// subscription and members' devices, it answers each, never the secret, the
// bearer's hash or anyone's id. An ended subscription pays no seats, and the
// lists stop at their settings.
func TestGetNetworkTeamSettingsReadsATeamWithAndWithoutItsProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		networkId := testTeamSettingsTeam(t, ctx)
		owner, ownerSession := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleOwner)
		admin, adminSession := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleAdmin)
		auditor, _ := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleAuditor)
		member, _ := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleMember)
		people := []string{}
		for _, person := range []*NetworkMember{owner, admin, auditor, member} {
			people = append(people, person.MemberId.String(), person.UserId.String())
		}

		// without a provider, SCIM, a domain, a subscription or a device
		result, err := GetNetworkTeamSettings(ownerSession)
		requireTeamSettingsRead(t, result, err, "a new team")
		if result.Idp.Connected || result.Idp.SsoRequired || len(result.Idp.Providers) != 0 || result.Idp.More ||
			result.Scim.Enabled || len(result.Domains) != 0 || result.MoreDomains || *result.Seats != (NetworkTeamSeats{}) {
			t.Fatalf("a new team answered %+v %+v %+v %+v", result.Idp, result.Scim, result.Domains, result.Seats)
		}
		requireTeamSettingsWire(t, result, people...)

		label := strings.ToLower(strings.ReplaceAll(server.NewId().String(), "-", "")[:12])
		issuer := "https://idp.example.com/" + label
		verifiedDomain := "verified-" + label + ".example.com"
		waitingDomain := "waiting-" + label + ".example.com"
		now := server.NowUtc()
		verifyTime := now.Add(-time.Hour).Truncate(time.Second)
		idpId := server.NewId()
		clientSecretCiphertext := []byte("sealed-client-secret-" + label)
		scimHash := sha256.Sum256([]byte("scim-bearer-" + label))
		start, _ := testingTeamPeriod()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth, client_secret_ciphertext)
					VALUES ($1, $2, $3, $4, $5, $6)
				`,
				idpId,
				networkId,
				issuer,
				"client-"+label,
				NetworkIdpClientAuthClientSecret,
				clientSecretCiphertext,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_team SET sso_required = true, scim_token_sha256 = $2 WHERE network_id = $1`,
				networkId,
				scimHash[:],
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time)
					VALUES ($1, $2, $3, NULL, NULL), ($1, $4, $5, $6, $6)
				`,
				networkId,
				waitingDomain,
				"challenge-waiting-"+label,
				verifiedDomain,
				"challenge-verified-"+label,
				verifyTime,
			))
			if !AddTeamSubscriptionInTx(ctx, tx, &TeamSubscription{
				NetworkId:      networkId,
				SubscriptionId: "sub_" + label,
				CustomerId:     "cus_" + label,
				AnchorTime:     start,
				StartTime:      start,
			}) {
				t.Fatal("the subscription was not written")
			}
		})
		// the Owner and the Admin each signed in a device an hour ago, and an
		// Auditor, who takes no seat; a Member last signed in 40 days ago
		testingAddTeamClient(t, ctx, networkId, &owner.MemberId, now.Add(-time.Hour))
		testingAddTeamClient(t, ctx, networkId, &admin.MemberId, now.Add(-time.Hour))
		testingAddTeamClient(t, ctx, networkId, &auditor.MemberId, now.Add(-time.Hour))
		testingAddTeamClient(t, ctx, networkId, &member.MemberId, now.AddDate(0, 0, -40))

		never := append(
			slices.Clone(people),
			string(clientSecretCiphertext),
			base64.StdEncoding.EncodeToString(clientSecretCiphertext),
			hex.EncodeToString(scimHash[:]),
			base64.StdEncoding.EncodeToString(scimHash[:]),
		)
		result, err = GetNetworkTeamSettings(adminSession)
		requireTeamSettingsRead(t, result, err, "an Admin")
		if !result.Idp.Connected || !result.Idp.SsoRequired || result.Idp.More || len(result.Idp.Providers) != 1 {
			t.Fatalf("the IdP state is %+v", result.Idp)
		}
		// the team's only one, which its people are sent to
		wantProvider := NetworkTeamIdpProvider{IdpId: idpId, Issuer: issuer, ClientId: "client-" + label, ClientAuth: NetworkIdpClientAuthClientSecret, Used: true}
		if *result.Idp.Providers[0] != wantProvider {
			t.Fatalf("the provider is %+v, want %+v", result.Idp.Providers[0], wantProvider)
		}
		if !result.Scim.Enabled {
			t.Fatal("SCIM is not enabled while the team holds a bearer")
		}
		if len(result.Domains) != 2 || result.MoreDomains {
			t.Fatalf("the domains are %+v", result.Domains)
		}
		verified, waiting := result.Domains[0], result.Domains[1]
		if verified.Domain != verifiedDomain || !verified.Verified || verified.VerifyTime == nil || !verified.VerifyTime.Equal(verifyTime) ||
			verified.TxtName != NetworkDomainChallengeName(verifiedDomain) || verified.TxtValue != "challenge-verified-"+label {
			t.Fatalf("the verified domain is %+v", verified)
		}
		if waiting.Domain != waitingDomain || waiting.Verified || waiting.VerifyTime != nil ||
			waiting.TxtName != NetworkDomainChallengeName(waitingDomain) || waiting.TxtValue != "challenge-waiting-"+label {
			t.Fatalf("the domain waiting to verify is %+v", waiting)
		}
		// sold before seats were bought up front: the 5 of its price
		if *result.Seats != (NetworkTeamSeats{Paid: 5, Used: 2}) {
			t.Fatalf("the seats are %+v, want 5 paid and 2 used", result.Seats)
		}
		requireTeamSettingsWire(t, result, never...)

		// the Owner reads the same
		ownerResult, err := GetNetworkTeamSettings(ownerSession)
		requireTeamSettingsRead(t, ownerResult, err, "the Owner")
		ownerEncoded, _ := json.Marshal(ownerResult)
		adminEncoded, _ := json.Marshal(result)
		if string(ownerEncoded) != string(adminEncoded) {
			t.Fatalf("the Owner read %s, the Admin %s", ownerEncoded, adminEncoded)
		}

		// seats bought up front, one of them removed with the next period, and somebody who waits
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET seat_wait_time = $3 WHERE network_id = $1 AND member_id = $2`, networkId, member.MemberId, now))
			var subscriptionId string
			server.Raise(tx.QueryRow(ctx, `SELECT subscription_id FROM team_subscription WHERE network_id = $1`, networkId).Scan(&subscriptionId))
			server.Raise(PutTeamSeatInTx(ctx, tx, &TeamSeat{
				Market: SubscriptionMarketStripe, SubscriptionRef: subscriptionId, NetworkId: networkId,
				BaseSeatCount: 3, SeatCount: 4, NextSeatCount: 3, Renews: true,
				StartTime: now.Add(-24 * time.Hour), PeriodStartTime: now.Add(-24 * time.Hour), PeriodEndTime: now.Add(24 * time.Hour),
			}))
		})
		seated, err := GetNetworkTeamSettings(ownerSession)
		requireTeamSettingsRead(t, seated, err, "with bought seats")
		if *seated.Seats != (NetworkTeamSeats{Paid: 4, Used: 2, Waiting: 1}) {
			// the Owner's and the Admin's; an Auditor takes none
			t.Fatalf("the bought seats are %+v, want 4 paid, 2 used and 1 waiting", seated.Seats)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET seat_wait_time = NULL WHERE network_id = $1`, networkId))
			removeNetworkTeamSeatsInTx(ctx, tx, networkId)
		})

		// an ended subscription pays no seats, and the seats in use stay: the Owner's and the Admin's, who used the
		// team lately
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE team_subscription SET end_time = $2 WHERE network_id = $1`, networkId, now))
		})
		result, err = GetNetworkTeamSettings(ownerSession)
		requireTeamSettingsRead(t, result, err, "after the subscription ended")
		if *result.Seats != (NetworkTeamSeats{Paid: 0, Used: 2}) {
			t.Fatalf("the seats after the subscription ended are %+v", result.Seats)
		}

		// a second IdP, which signs its assertions and keeps no secret, past
		// lists of one; a non-positive limit lists one too
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
				server.NewId(),
				networkId,
				issuer+"/second",
				"second-client-"+label,
				NetworkIdpClientAuthPrivateKeyJwt,
			))
		})
		var firstIdpId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT idp_id FROM network_idp WHERE network_id = $1 ORDER BY idp_id LIMIT 1`, networkId).Scan(&firstIdpId))
		})
		for _, settings := range []*NetworkTeamSettingsReadSettings{
			{IdpReadLimit: 1, DomainReadLimit: 1},
			{IdpReadLimit: 0, DomainReadLimit: -1},
		} {
			result, err = Testing_GetNetworkTeamSettings(ownerSession, settings, nil, nil, nil)
			requireTeamSettingsRead(t, result, err, "lists of one")
			if len(result.Idp.Providers) != 1 || !result.Idp.More || result.Idp.Providers[0].IdpId != firstIdpId || !result.Idp.Connected {
				t.Fatalf("%+v: the IdP state is %+v", settings, result.Idp)
			}
			if len(result.Domains) != 1 || !result.MoreDomains || result.Domains[0].Domain != verifiedDomain {
				t.Fatalf("%+v: the domains are %+v, more %t", settings, result.Domains, result.MoreDomains)
			}
			requireTeamSettingsWire(t, result, never...)
		}
		result, err = GetNetworkTeamSettings(ownerSession)
		requireTeamSettingsRead(t, result, err, "two IdPs")
		if len(result.Idp.Providers) != 2 || result.Idp.More || len(result.Domains) != 2 || result.MoreDomains {
			t.Fatalf("the default limits cut the lists: %+v %+v", result.Idp, result.Domains)
		}
	})
}

// A personal network is outside the team tier and refused 402, and its owner,
// who holds no membership, is refused 403 even on the tier. Converted in
// place, the network is a team, which its first Owner reads before its checkout
// as after it, under the sign-in from before the conversion as under the one
// conversion mints.
func TestGetNetworkTeamSettingsOfAConvertedNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		networkId, userId, _, personal := testTeamPersonalNetwork(t, ctx, "settings-converted")
		t.Cleanup(personal.Cancel)
		signed, _, err := MintNetworkSignIn(ctx, userId, networkId, "password", false)
		if err != nil || signed == "" {
			t.Fatalf("mint the sign-in before conversion: %v", err)
		}
		original := testAccountMembershipSession(t, ctx, signed)
		result, err := GetNetworkTeamSettings(original)
		requireTeamSettingsTierRefused(t, result, err, "a personal network")
		teamTier := func(ctx context.Context, networkId server.Id) NetworkTier {
			return NetworkTierTeam
		}
		result, err = Testing_GetNetworkTeamSettings(original, nil, nil, teamTier, nil)
		requireTeamSettingsRefused(t, result, err, "a personal network on the team tier")

		converted, err := CreateNetworkTeam(&CreateNetworkTeamArgs{}, original)
		if err != nil || converted == nil || converted.Error != nil || converted.NetworkId == nil || *converted.NetworkId != networkId || converted.ByJwt == "" {
			t.Fatalf("convert the test network in place: %v %+v", err, converted)
		}
		result, err = GetNetworkTeamSettings(testAccountMembershipSession(t, ctx, converted.ByJwt))
		requireTeamSettingsRead(t, result, err, "a converted network before its checkout")

		start, end := testingTeamPeriod()
		testingAddTeamGrant(t, ctx, networkId, start, end)
		for _, credential := range []string{signed, converted.ByJwt} {
			result, err = GetNetworkTeamSettings(testAccountMembershipSession(t, ctx, credential))
			requireTeamSettingsRead(t, result, err, "the converted network's first Owner")
			if result.Idp.Connected || result.Scim.Enabled || len(result.Domains) != 0 || result.Seats.Paid != 0 {
				t.Fatalf("the converted network answered %+v %+v %+v %+v", result.Idp, result.Scim, result.Domains, result.Seats)
			}
			requireTeamSettingsWire(t, result, userId.String())
		}
	})
}

// Only a person's own network sign-in reads it: every other credential class
// is refused before the tier or a row is read.
func TestGetNetworkTeamSettingsRequiresAPersonsSignIn(t *testing.T) {
	if result, err := GetNetworkTeamSettings(nil); result != nil || err == nil || !strings.HasPrefix(err.Error(), "401 ") {
		t.Fatalf("the absent session returned %v, %v", result, err)
	}
	tierRead := false
	tierOf := func(ctx context.Context, networkId server.Id) NetworkTier {
		tierRead = true
		return NetworkTierTeam
	}
	for _, refusal := range testPersonSignInRefusals() {
		result, err := Testing_GetNetworkTeamSettings(testPersonSignInRefusalSession(t, refusal), nil, nil, tierOf, nil)
		if result != nil || err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", refusal.status)) {
			t.Errorf("%s returned %v, %v, want status %d", refusal.name, result, err, refusal.status)
		}
	}
	if tierRead {
		t.Fatal("a refused credential read the tier")
	}
}
