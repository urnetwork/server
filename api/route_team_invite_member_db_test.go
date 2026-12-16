//go:build sidecar_pending

package api_test

// POST /network/member-invite through api's route set (§7.5 and §7.8; TEAM-M6-04, TEAM-M6-08), on Postgres with MG1
// and MG6: the invite acts as the credential's exact membership, as that membership stands in the invite's own
// transaction (network_invite_model.go), whether the person is signed in or runs ur-cli's one-command admin token.

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// A team's Admin invites through api's routes, signed in and with an admin token, each answered the bearer. An admin
// token is authenticated by its signature and DPoP proof, and the role gate reads only the membership's role, so the
// invite alone holds the token to the membership as it stands: past the Admin's reauth_deadline the token is refused
// 403, making no invite and spending no use, and the same token invites once the deadline has moved on. A Member's
// role and a removed membership are refused 403 too, making nothing.
func TestTeamInviteRouteActsAsTheCurrentMembership(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team-invite-member.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		// the admin set's signer is a PS256 and ML-DSA-65 pair under its thumbprint's kid (§7.8, D-TEAM-43)
		defer oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin))()
		now := server.NowUtc()

		// a team on the team tier, as QUOTA-M6-01's period writes its grant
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
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", teamId))()

		adminUserId := server.NewId()
		model.Testing_CreateNetwork(ctx, server.NewId(), "admin-"+adminUserId.String(), adminUserId)
		var admin *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			admin, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
				NetworkId: teamId,
				UserId:    adminUserId,
				Role:      model.NetworkMemberRoleAdmin,
			})
			server.Raise(err)
		})
		signIn := model.ResolveNetworkSignIn(ctx, adminUserId, teamId, now)
		if signIn == nil || signIn.MemberId == nil || *signIn.MemberId != admin.MemberId {
			t.Fatal("no sign-in for the Admin")
		}
		signedIn := "Bearer " + model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()

		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer dpopKey.Erase()
		const path = "/network/member-invite"
		handler := router.NewRouter(ctx, api.Routes())
		serve := func(authorization string, proof string, body string) *httptest.ResponseRecorder {
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
			request.RemoteAddr = "198.51.100.45:4000"
			request.Header.Set("Authorization", authorization)
			request.Header.Set("Content-Type", "application/json")
			if proof != "" {
				request.Header.Set(session.DpopHeader, proof)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		inviteBody := func(email string) string {
			return fmt.Sprintf(`{"email":%q,"role":"member","expire_days":7}`, email)
		}
		// ur-cli's token for the one command body, as the Admin's membership under the all scope
		adminToken := func(body string) string {
			digest, err := sidecar.AdminCommandDigest(http.MethodPost, path, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
				NetworkId: teamId,
				MemberId:  admin.MemberId,
				Scopes:    []string{oauth.UrcliScopeAll},
				Jkt:       dpopKey.Thumbprint,
				Cmd:       digest,
				Duration:  time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		serveAdminToken := func(token string, body string) *httptest.ResponseRecorder {
			proof, err := dpopKey.Sign(http.MethodPost, "https://api."+domain+path, token)
			if err != nil {
				t.Fatal(err)
			}
			return serve("DPoP "+token, proof, body)
		}
		inviteCount := func(email string) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT COUNT(*) FROM network_invite WHERE network_id = $1 AND email = $2`,
					teamId,
					email,
				).Scan(&count))
			})
			return
		}
		useCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM admin_token_use WHERE member_id = $1`, admin.MemberId).Scan(&count))
			})
			return
		}
		requireInvited := func(name string, email string, response *httptest.ResponseRecorder) {
			t.Helper()
			result := &model.CreateNetworkMemberInviteResult{}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), result) != nil ||
				result.Error != nil || result.InviteId == nil || !strings.HasPrefix(result.InviteBearer, "ur-invite-") {
				t.Fatalf("%s: answered %d", name, response.Code)
			}
			if count := inviteCount(email); count != 1 {
				t.Fatalf("%s: %d invites", name, count)
			}
		}
		requireRefused := func(name string, email string, response *httptest.ResponseRecorder) {
			t.Helper()
			if response.Code != http.StatusForbidden || strings.Contains(response.Body.String(), "ur-invite-") {
				t.Fatalf("%s: answered %d", name, response.Code)
			}
			if count := inviteCount(email); count != 0 {
				t.Fatalf("%s: %d invites", name, count)
			}
		}
		setMembership := func(role model.NetworkMemberRole, reauthDeadline *time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_member SET role = $2, reauth_deadline = $3 WHERE member_id = $1`,
					admin.MemberId,
					string(role),
					reauthDeadline,
				))
			})
		}

		requireInvited("the signed-in Admin", "invitee-signed-in@example.com", serve(signedIn, "", inviteBody("invitee-signed-in@example.com")))
		body := inviteBody("invitee-token@example.com")
		requireInvited("the Admin's admin token", "invitee-token@example.com", serveAdminToken(adminToken(body), body))
		if count := useCount(); count != 1 {
			t.Fatalf("the Admin's admin token spent %d uses", count)
		}

		// the signed-in credential is refused at authentication past the deadline; the admin token reaches the invite
		reauthDeadline := now.Add(-time.Minute)
		setMembership(model.NetworkMemberRoleAdmin, &reauthDeadline)
		dueBody := inviteBody("invitee-reauth@example.com")
		dueToken := adminToken(dueBody)
		requireRefused("past the Admin's reauth_deadline", "invitee-reauth@example.com", serveAdminToken(dueToken, dueBody))
		if count := useCount(); count != 1 {
			t.Fatalf("the refused admin token spent a use: %d", count)
		}
		reauthDeadline = server.NowUtc().Add(time.Hour)
		setMembership(model.NetworkMemberRoleAdmin, &reauthDeadline)
		requireInvited("the same admin token once the deadline moved on", "invitee-reauth@example.com", serveAdminToken(dueToken, dueBody))
		if count := useCount(); count != 2 {
			t.Fatalf("the admin token's invite spent %d uses in all", count)
		}

		setMembership(model.NetworkMemberRoleMember, nil)
		roleBody := inviteBody("invitee-member-role@example.com")
		requireRefused("the Member's role", "invitee-member-role@example.com", serveAdminToken(adminToken(roleBody), roleBody))

		setMembership(model.NetworkMemberRoleAdmin, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, admin.MemberId))
		})
		removedBody := inviteBody("invitee-removed@example.com")
		requireRefused("the removed membership", "invitee-removed@example.com", serveAdminToken(adminToken(removedBody), removedBody))
		if count := useCount(); count != 2 {
			t.Fatalf("the refused admin tokens spent uses: %d in all", count)
		}
	})
}
