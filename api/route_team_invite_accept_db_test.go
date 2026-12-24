//go:build sidecar_pending

package api_test

// `ur login --invite` through api's route set (§7.5 and §7.8), on Postgres with MG1 and MG6: the one-command token's
// body is what its person consented to, the bearer comes in its header, and no other route takes either.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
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
	"github.com/urnetwork/sidecar/sidecartest"
)

// An invited person's command joins the team over HTTP and is answered an auth key once. Without the header, with
// another bearer in it, or with a body the token wasn't made for, it joins nothing.
func TestTeamInviteAcceptRouteTakesTheBearerInItsHeader(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team-invite-accept.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		defer oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin))()
		now := server.NowUtc()

		teamId, personalNetworkId, userId := server.NewId(), server.NewId(), server.NewId()
		ownerUserId, ownerMemberId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), ownerUserId)
		// the team's log, which has not begun: accept reads it for the invite's maker
		host := sidecartest.NewFakeHost(ctx, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), nil, nil, nil)
		cluster, err := host.Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		model.SetConfigLogSequencer(model.NewConfigLogSequencer(cluster, nil, nil))
		defer model.SetConfigLogSequencer(nil)
		email := model.Testing_CreateNetwork(ctx, personalNetworkId, "invitee-"+userId.String(), userId)
		inviteId, secret := server.NewId(), make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			t.Fatal(err)
		}
		secretSha256 := sha256.Sum256(secret)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
				MemberId: &ownerMemberId, NetworkId: teamId, UserId: ownerUserId, Role: model.NetworkMemberRoleOwner,
			})
			server.Raise(err)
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
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_invite (invite_id, network_id, token_sha256, email, role, expire_time, inviter_member_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				inviteId, teamId, secretSha256[:], strings.ToLower(email), string(model.NetworkMemberRoleMember), now.Add(24*time.Hour), ownerMemberId,
			))
		})
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", teamId))()

		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer dpopKey.Erase()
		const path = "/network/member-invite-accept"
		handler := router.NewRouter(ctx, api.Routes())
		encoding := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
		inviteBearer := func(secret []byte) string {
			return "ur-invite-" + encoding.EncodeToString(inviteId.Bytes()) + "-" + encoding.EncodeToString(secret)
		}
		bearer := inviteBearer(secret)
		body := func(bearer string) string {
			hash := sha256.Sum256([]byte(bearer))
			return fmt.Sprintf(`{"invite_id":%q,"bearer_sha256":%q}`, inviteId, hex.EncodeToString(hash[:]))
		}
		adminToken := func(body string) string {
			digest, err := sidecar.AdminCommandDigest(http.MethodPost, path, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
				NetworkId: personalNetworkId,
				MemberId:  userId,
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
		serve := func(token string, body string, header string) (int, *model.AcceptNetworkMemberInviteResult) {
			proof, err := dpopKey.Sign(http.MethodPost, "https://api."+domain+path, token)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
			request.RemoteAddr = "198.51.100.46:4000"
			request.Header.Set("Authorization", "DPoP "+token)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(session.DpopHeader, proof)
			if header != "" {
				request.Header.Set(model.NetworkInviteBearerHeader, header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			result := &model.AcceptNetworkMemberInviteResult{}
			if response.Code == http.StatusOK {
				if err := json.Unmarshal(response.Body.Bytes(), result); err != nil {
					t.Fatal(err)
				}
			}
			return response.Code, result
		}
		joined := func() bool {
			return model.GetNetworkMemberOfUser(ctx, teamId, userId) != nil
		}

		consented := body(bearer)
		for name, header := range map[string]string{"no header": "", "another bearer": inviteBearer(make([]byte, len(secret)))} {
			if code, result := serve(adminToken(consented), consented, header); code != http.StatusOK || result.Error == nil || result.AuthKey != "" || joined() {
				t.Fatalf("%s: %d %+v", name, code, result.Error)
			}
		}
		if code, _ := serve(adminToken(body("ur-invite-another")), consented, bearer); code == http.StatusOK || joined() {
			t.Fatalf("a token for another body: %d", code)
		}
		token := adminToken(consented)
		code, first := serve(token, consented, bearer)
		if code != http.StatusOK || first.Error != nil || first.AuthKey == "" || !joined() {
			t.Fatalf("the command: %d %+v", code, first.Error)
		}
		code, again := serve(token, consented, bearer)
		if code != http.StatusOK || again.Error != nil || again.AuthKey != "" || *again.MemberId != *first.MemberId {
			t.Fatalf("the same token again: %d %+v", code, again.Error)
		}
	})
}
