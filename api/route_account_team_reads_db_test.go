//go:build sidecar_pending

package api

// AN-12's two reads through the routes the API serves, on Postgres with MG6:
// GET /account/networks answers the signed-in person's own networks and no one
// else's, from a personal network's sign-in and a team member's alike; GET
// /network/team-settings answers a team's Owners and Admins, the role gate
// refusing every other role before the handler; both refuse a client token and
// an API key, and no answer names a secret or another person.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A team on the team tier, as team-create and its first period's grant leave
// one.
func testAccountTeamReadsTeam(t testing.TB, ctx context.Context) server.Id {
	t.Helper()
	now := server.NowUtc()
	teamId, ownerOfRecordId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), ownerOfRecordId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO transfer_balance (
					balance_id,
					network_id,
					start_time,
					end_time,
					start_balance_byte_count,
					net_revenue_nano_cents,
					subsidy_net_revenue_nano_cents,
					balance_byte_count,
					pro,
					grant_kind,
					tier
				)
				VALUES ($1, $2, $3, $4, 0, 0, 0, 0, true, $5, $6)
			`,
			server.NewId(),
			teamId,
			now.Add(-time.Hour),
			now.Add(24*time.Hour),
			model.GrantKindTeam,
			string(model.NetworkTierTeam),
		))
	})
	return teamId
}

// Adds the user to the team in role, and answers its sign-in to the team as
// the network switch mints it.
func testAccountTeamReadsMember(t testing.TB, ctx context.Context, teamId server.Id, userId server.Id, role model.NetworkMemberRole) *session.ByJwt {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: role})
		server.Raise(err)
	})
	signIn := model.ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		t.Fatalf("no sign-in for the %s", role)
	}
	return model.NewNetworkSignInByJwt(signIn, false)
}

// A person with a personal network of its own, and its sign-in to the team as
// a member in role.
func testAccountTeamReadsPerson(t testing.TB, ctx context.Context, teamId server.Id, role model.NetworkMemberRole) (userId server.Id, byJwt *session.ByJwt) {
	t.Helper()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
	byJwt = testAccountTeamReadsMember(t, ctx, teamId, userId, role)
	return
}

func requireAccountTeamReadsBodyOmits(t testing.TB, w *httptest.ResponseRecorder, what string, never ...string) {
	t.Helper()
	body := w.Body.String()
	for _, word := range never {
		if word != "" && strings.Contains(body, word) {
			t.Fatalf("%s: the answer carries %q", what, word)
		}
	}
}

// The person's networks, from its personal network's sign-in and from its
// sign-in to a team alike: the personal network first, as its owner, then the
// team as a Member, never another person's personal network or a team the
// person is not in. Its API key is refused by the handler, a client token of
// its network by the route's class, and no credential at all.
func TestAccountNetworksThroughTheApiRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		person := newRouteAccessDbFixture(t, ctx)
		other := newRouteAccessDbFixture(t, ctx)
		teamId := testAccountTeamReadsTeam(t, ctx)
		otherTeamId := testAccountTeamReadsTeam(t, ctx)
		memberByJwt := testAccountTeamReadsMember(t, ctx, teamId, person.userId, model.NetworkMemberRoleMember)
		testAccountTeamReadsMember(t, ctx, teamId, other.userId, model.NetworkMemberRoleAdmin)
		testAccountTeamReadsMember(t, ctx, otherTeamId, other.userId, model.NetworkMemberRoleOwner)
		never := []string{other.networkId.String(), other.networkName, other.userId.String(), otherTeamId.String(), person.userId.String()}

		for _, credential := range []struct {
			what          string
			authorization string
		}{
			{what: "the personal network's sign-in", authorization: person.root()},
			{what: "the team member's sign-in", authorization: "Bearer " + memberByJwt.Testing_Sign()},
		} {
			w := person.serve(http.MethodGet, "/account/networks", credential.authorization, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", credential.what, w.Code, w.Body.String())
			}
			var result model.GetAccountNetworksResult
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatalf("%s: %v", credential.what, err)
			}
			want := map[server.Id]model.AccountNetworkMembership{
				person.networkId: {NetworkId: person.networkId, NetworkName: person.networkName, Role: model.NetworkMemberRoleOwner, Rights: []string{}, Tier: model.NetworkTierFree},
				teamId:           {NetworkId: teamId, NetworkName: "team-" + teamId.String(), Role: model.NetworkMemberRoleMember, Rights: []string{}, Tier: model.NetworkTierTeam},
			}
			if len(result.Networks) != len(want) || result.More {
				t.Fatalf("%s: %d networks, more %t", credential.what, len(result.Networks), result.More)
			}
			for _, network := range result.Networks {
				if !reflect.DeepEqual(network, want[network.NetworkId]) {
					t.Fatalf("%s: unexpected network %+v", credential.what, network)
				}
			}
			if result.Networks[0].NetworkId != person.networkId {
				t.Fatalf("%s: the personal network is not listed first", credential.what)
			}
			requireAccountTeamReadsBodyOmits(t, w, credential.what, never...)
		}

		w := person.serve(http.MethodGet, "/account/networks", person.key(), nil)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "A person's network sign-in is required.") {
			t.Fatalf("the person's API key: %d %s", w.Code, w.Body.String())
		}
		_, clientToken := person.mintClient(t, person.root(), nil)
		w = person.serve(http.MethodGet, "/account/networks", "Bearer "+clientToken, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("a client token of the person's network: %d %s", w.Code, w.Body.String())
		}
		requireAccountTeamReadsBodyOmits(t, w, "a client token", person.networkId.String(), teamId.String())
		w = person.serve(http.MethodGet, "/account/networks", "", nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("no credential: %d %s", w.Code, w.Body.String())
		}
	})
}

// A person in more teams than one answer lists: the route answers the default
// limit's networks, the personal network first and then the teams in network
// id order, and says more follow.
func TestAccountNetworksThroughTheApiRoutesStopAtTheDefaultLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		person := newRouteAccessDbFixture(t, ctx)
		limit := model.DefaultAccountNetworksSettings().NetworkReadLimit
		// limit teams, each with its own owner of record and the person a
		// Member, so the person signs in to limit+1 networks
		teamIds := []server.Id{}
		server.Tx(ctx, func(tx server.PgTx) {
			result, err := tx.Query(
				ctx,
				`
					WITH team AS (
						INSERT INTO network (network_id, network_name, admin_user_id)
						SELECT team_id, 'limit-' || team_id::text, gen_random_uuid()
						FROM (SELECT gen_random_uuid() AS team_id FROM generate_series(1, $3)) team_ids
						RETURNING network_id
					), team_row AS (
						INSERT INTO network_team (network_id)
						SELECT network_id FROM team
						RETURNING network_id
					)
					INSERT INTO network_member (member_id, network_id, user_id, role)
					SELECT gen_random_uuid(), network_id, $1, $2
					FROM team_row
					RETURNING network_id
				`,
				person.userId,
				string(model.NetworkMemberRoleMember),
				limit,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var teamId server.Id
					server.Raise(result.Scan(&teamId))
					teamIds = append(teamIds, teamId)
				}
			})
		})
		if len(teamIds) != limit {
			t.Fatalf("made %d teams, want %d", len(teamIds), limit)
		}
		slices.SortFunc(teamIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		wantIds := append([]server.Id{person.networkId}, teamIds[:limit-1]...)

		w := person.serve(http.MethodGet, "/account/networks", person.root(), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		var result model.GetAccountNetworksResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Networks) != limit || !result.More {
			t.Fatalf("%d networks, more %t; want %d and more", len(result.Networks), result.More, limit)
		}
		for i, network := range result.Networks {
			if network.NetworkId != wantIds[i] {
				t.Fatalf("network %d is %s, want %s", i, network.NetworkId, wantIds[i])
			}
		}
		if result.Networks[0].Role != model.NetworkMemberRoleOwner || result.Networks[1].Role != model.NetworkMemberRoleMember {
			t.Fatalf("the roles are %s and %s", result.Networks[0].Role, result.Networks[1].Role)
		}
		requireAccountTeamReadsBodyOmits(t, w, "the default limit", teamIds[limit-1].String(), person.userId.String())
	})
}

// A team with an IdP that keeps a sealed client secret, a SCIM bearer and a
// domain waiting to verify: its Owner and Admin read each, never the secret,
// the bearer's hash or anyone's id; the role gate refuses every other role
// before the handler; the Owner's client token is refused by the route's
// class; an API key is refused by the handler, and a personal network's owner
// 402 outside the team tier.
func TestTeamSettingsThroughTheApiRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		personal := newRouteAccessDbFixture(t, ctx)
		teamId := testAccountTeamReadsTeam(t, ctx)
		label := strings.ToLower(strings.ReplaceAll(server.NewId().String(), "-", "")[:12])
		issuer := "https://idp.example.com/" + label
		waitingDomain := "waiting-" + label + ".example.com"
		clientSecretCiphertext := []byte("sealed-client-secret-" + label)
		scimHash := sha256.Sum256([]byte("scim-bearer-" + label))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth, client_secret_ciphertext)
					VALUES ($1, $2, $3, $4, $5, $6)
				`,
				server.NewId(),
				teamId,
				issuer,
				"client-"+label,
				model.NetworkIdpClientAuthClientSecret,
				clientSecretCiphertext,
			))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET scim_token_sha256 = $2 WHERE network_id = $1`, teamId, scimHash[:]))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_domain (network_id, domain, challenge) VALUES ($1, $2, $3)`,
				teamId,
				waitingDomain,
				"challenge-"+label,
			))
		})

		never := []string{
			string(clientSecretCiphertext),
			base64.StdEncoding.EncodeToString(clientSecretCiphertext),
			hex.EncodeToString(scimHash[:]),
			base64.StdEncoding.EncodeToString(scimHash[:]),
		}
		roles := []model.NetworkMemberRole{
			model.NetworkMemberRoleOwner, model.NetworkMemberRoleAdmin, model.NetworkMemberRoleNetworkAdmin,
			model.NetworkMemberRoleItAdmin, model.NetworkMemberRoleBillingAdmin, model.NetworkMemberRoleAuditor, model.NetworkMemberRoleMember,
		}
		byJwts := map[model.NetworkMemberRole]*session.ByJwt{}
		for _, role := range roles {
			userId, byJwt := testAccountTeamReadsPerson(t, ctx, teamId, role)
			byJwts[role] = byJwt
			never = append(never, userId.String(), byJwt.MemberId.String())
		}
		// each of them signed in on a device just now, as a team made before seats were sold counts them
		for _, role := range roles {
			deviceId, clientId := server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, teamId, deviceId, clientId, "phone", "settings")
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, clientId, server.NowUtc()))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client_owner (client_id, owner_user_id, member_id) VALUES ($1, $2, $3)
					ON CONFLICT (client_id) DO UPDATE SET owner_user_id = EXCLUDED.owner_user_id, member_id = EXCLUDED.member_id
				`, clientId, byJwts[role].UserId, *byJwts[role].MemberId))
			})
		}

		for _, role := range roles {
			w := personal.serve(http.MethodGet, "/network/team-settings", "Bearer "+byJwts[role].Testing_Sign(), nil)
			requireAccountTeamReadsBodyOmits(t, w, string(role), never...)
			switch role {
			case model.NetworkMemberRoleOwner, model.NetworkMemberRoleAdmin:
				if w.Code != http.StatusOK {
					t.Fatalf("the %s: %d %s", role, w.Code, w.Body.String())
				}
				var result model.GetNetworkTeamSettingsResult
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatalf("the %s: %v", role, err)
				}
				if result.Idp == nil || !result.Idp.Connected || result.Idp.SsoRequired || len(result.Idp.Providers) != 1 ||
					result.Idp.Providers[0].Issuer != issuer || result.Idp.Providers[0].ClientAuth != model.NetworkIdpClientAuthClientSecret {
					t.Fatalf("the %s read the IdP state %+v", role, result.Idp)
				}
				if result.Scim == nil || !result.Scim.Enabled {
					t.Fatalf("the %s read SCIM %+v", role, result.Scim)
				}
				if len(result.Domains) != 1 || result.Domains[0].Domain != waitingDomain || result.Domains[0].Verified {
					t.Fatalf("the %s read the domains %+v", role, result.Domains)
				}
				// seven people who all used the team lately (owner decision 929), of whom the Billing admin and the
				// Auditor hold no seat; a grant by hand pays for none
				if result.Seats == nil || *result.Seats != (model.NetworkTeamSeats{Used: 5}) {
					t.Fatalf("the %s read the seats %+v", role, result.Seats)
				}
			default:
				if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage) {
					t.Fatalf("the %s: %d %s", role, w.Code, w.Body.String())
				}
			}
		}

		ownerClientToken := byJwts[model.NetworkMemberRoleOwner].Client(server.NewId(), server.NewId()).Testing_Sign()
		w := personal.serve(http.MethodGet, "/network/team-settings", "Bearer "+ownerClientToken, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("the Owner's client token: %d %s", w.Code, w.Body.String())
		}
		requireAccountTeamReadsBodyOmits(t, w, "the Owner's client token", append(never, issuer, waitingDomain)...)

		w = personal.serve(http.MethodGet, "/network/team-settings", personal.key(), nil)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "A person's network sign-in is required.") {
			t.Fatalf("an API key: %d %s", w.Code, w.Body.String())
		}
		w = personal.serve(http.MethodGet, "/network/team-settings", personal.root(), nil)
		if w.Code != http.StatusPaymentRequired {
			t.Fatalf("a personal network's owner: %d %s", w.Code, w.Body.String())
		}

		// the network's own domains: whoever may add one reads them, the owner's sign-in and their API key, as
		// POST /network/domain-add takes both, and no client token
		for label, credential := range map[string]string{"sign-in": personal.root(), "API key": personal.key()} {
			w = personal.serve(http.MethodGet, "/network/domains", credential, nil)
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"domains":[]}` {
				t.Errorf("the domains for the owner's %s: %d %s", label, w.Code, w.Body.String())
			}
		}
		w = personal.serve(http.MethodGet, "/network/domains", "Bearer "+ownerClientToken, nil)
		if w.Code != http.StatusForbidden {
			t.Errorf("the domains for a client token: %d %s", w.Code, w.Body.String())
		}
		requireAccountTeamReadsBodyOmits(t, w, "a client token's domains", append(never, issuer, waitingDomain)...)
	})
}
