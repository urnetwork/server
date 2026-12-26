//go:build sidecar_pending

package api_test

// `ur admin idp add` and `ur admin idp secret` with a client secret through api's route set (§7.8), on Postgres with
// MG1 and MG6: the one-command token's body, which its person consented to, commits to the secret, and the secret comes
// in its header.

import (
	"bytes"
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
	"github.com/urnetwork/sidecar/sidecartest"
)

// An Owner's command adds the IdP over HTTP with the secret it committed to. No secret, another one, a body the token
// was not made for and a consent that ended add nothing; the same token again answers the first; no answer holds the
// secret. A new secret for that IdP comes the same way, and the Team's settings answer one command's read.
func TestTeamIdpRouteTakesTheAgreedSecretInItsHeader(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team-idp-secret.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		defer oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin))()
		defer model.Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{7}, 32))()
		now := server.NowUtc()

		teamId, ownerUserId, ownerMemberId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), ownerUserId)
		// the team's log, which has not begun
		host := sidecartest.NewFakeHost(ctx, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), nil, nil, nil)
		cluster, err := host.Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		model.SetConfigLogSequencer(model.NewConfigLogSequencer(cluster, nil, nil))
		defer model.SetConfigLogSequencer(nil)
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
		})
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", teamId))()

		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer dpopKey.Erase()
		const path, secretPath, settingsPath = "/network/idp", "/network/idp-secret", "/network/team-settings"
		const text = "synthetic-idp-secret-4f1e"
		handler := router.NewRouter(ctx, api.Routes())
		newSecret := func(text string) *sidecar.AdminCommandSecret {
			secret, err := sidecar.NewAdminCommandSecret(rand.Reader, []byte(text))
			if err != nil {
				t.Fatal(err)
			}
			return secret
		}
		body := func(secret *sidecar.AdminCommandSecret) string {
			return fmt.Sprintf(`{"issuer":"https://idp.example","client_id":"synthetic-client","client_auth":"client_secret","client_secret_commitment":%q}`, secret.Commitment())
		}
		adminTokenFor := func(method string, path string, body string, duration time.Duration) string {
			digest, err := sidecar.AdminCommandDigest(method, path, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
				NetworkId: teamId,
				MemberId:  ownerMemberId,
				Scopes:    []string{oauth.UrcliScopeAll},
				Jkt:       dpopKey.Thumbprint,
				Cmd:       digest,
				Duration:  duration,
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		adminToken := func(body string, duration time.Duration) string {
			return adminTokenFor(http.MethodPost, path, body, duration)
		}
		serveTo := func(method string, path string, token string, body string, header string) (int, []byte) {
			proof, err := dpopKey.Sign(method, "https://api."+domain+path, token)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
			request.RemoteAddr = "198.51.100.47:4000"
			request.Header.Set("Authorization", "DPoP "+token)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(session.DpopHeader, proof)
			if header != "" {
				request.Header.Set(sidecar.AdminCommandSecretHeader, header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if strings.Contains(response.Body.String(), text) || header != "" && strings.Contains(response.Body.String(), header) {
				t.Fatal("the answer holds the secret")
			}
			return response.Code, response.Body.Bytes()
		}
		serve := func(token string, body string, header string) (int, *model.CreateNetworkIdpResult) {
			code, answer := serveTo(http.MethodPost, path, token, body, header)
			result := &model.CreateNetworkIdpResult{}
			if code == http.StatusOK {
				if err := json.Unmarshal(answer, result); err != nil {
					t.Fatal(err)
				}
			}
			return code, result
		}
		idpCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_idp WHERE network_id = $1`, teamId).Scan(&count))
			})
			return
		}

		agreed, another := newSecret(text), newSecret("synthetic-idp-secret-0000")
		consented := body(agreed)
		token := adminToken(consented, time.Minute)
		for name, header := range map[string]string{"no secret": "", "another secret": another.Header(), "another salt": newSecret(text).Header()} {
			if code, result := serve(token, consented, header); code != http.StatusOK || result.Error == nil || result.IdpId != nil || idpCount() != 0 {
				t.Fatalf("%s: %d %+v", name, code, result)
			}
		}
		// another secret with a commitment of its own is another command than the one that was agreed to
		if code, _ := serve(token, body(another), another.Header()); code == http.StatusOK || idpCount() != 0 {
			t.Fatalf("a body the token was not made for: %d", code)
		}
		// a consent that ended takes the agreed secret no more
		ended := adminToken(consented, time.Second)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(2 * time.Second):
		}
		if code, _ := serve(ended, consented, agreed.Header()); code != http.StatusUnauthorized || idpCount() != 0 {
			t.Fatalf("a consent that ended: %d", code)
		}

		code, first := serve(token, consented, agreed.Header())
		if code != http.StatusOK || first.Error != nil || first.IdpId == nil || idpCount() != 1 {
			t.Fatalf("the command: %d %+v", code, first.Error)
		}
		code, second := serve(token, consented, agreed.Header())
		if code != http.StatusOK || second.IdpId == nil || *second.IdpId != *first.IdpId || idpCount() != 1 {
			t.Fatalf("the same token again: %d %+v", code, second)
		}
		if code, other := serve(token, consented, another.Header()); code != http.StatusOK || other.Error == nil || other.IdpId != nil || idpCount() != 1 {
			t.Fatalf("the same token again with another secret: %d %+v", code, other)
		}

		renewed := fmt.Sprintf(`{"client_secret_commitment":%q,"idp_id":%q}`, another.Commitment(), first.IdpId)
		renewToken := adminTokenFor(http.MethodPost, secretPath, renewed, time.Minute)
		sealed := func() string {
			secret, err := model.GetNetworkIdp(ctx, *first.IdpId).ClientSecret()
			if err != nil {
				t.Fatal(err)
			}
			return secret
		}
		renew := func(token string, header string) (int, *model.NetworkIdpChangeResult) {
			code, answer := serveTo(http.MethodPost, secretPath, token, renewed, header)
			result := &model.NetworkIdpChangeResult{}
			if code == http.StatusOK {
				if err := json.Unmarshal(answer, result); err != nil {
					t.Fatal(err)
				}
			}
			return code, result
		}
		if code, result := renew(renewToken, agreed.Header()); code != http.StatusOK || result.Error == nil || sealed() != text {
			t.Fatalf("a new secret that was not agreed to: %d %+v", code, result)
		}
		if code, _ := renew(token, another.Header()); code == http.StatusOK || sealed() != text {
			t.Fatalf("a new secret by the token of another command: %d", code)
		}
		if code, result := renew(renewToken, another.Header()); code != http.StatusOK || result.Error != nil || result.Idp == nil || sealed() != "synthetic-idp-secret-0000" {
			t.Fatalf("the new secret: %d %+v", code, result.Error)
		}
		settings := &model.GetNetworkTeamSettingsResult{}
		code, answer := serveTo(http.MethodGet, settingsPath, adminTokenFor(http.MethodGet, settingsPath, "", time.Minute), "", "")
		if code != http.StatusOK || json.Unmarshal(answer, settings) != nil || settings.Idp == nil || len(settings.Idp.Providers) != 1 || settings.Idp.Providers[0].IdpId != *first.IdpId {
			t.Fatalf("the Team's settings by a command: %d", code)
		}
	})
}
