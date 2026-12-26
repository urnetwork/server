//go:build sidecar_pending

package api_test

// `ur admin idp add` with a client secret through api's route set (§7.8, decision 1451), on Postgres with MG1 and MG6:
// the one-command token's body, which its person consented to, commits to the secret, and the secret comes in its
// header.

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
// secret.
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
		const path = "/network/idp"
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
		adminToken := func(body string, duration time.Duration) string {
			digest, err := sidecar.AdminCommandDigest(http.MethodPost, path, []byte(body))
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
		serve := func(token string, body string, header string) (int, *model.CreateNetworkIdpResult) {
			proof, err := dpopKey.Sign(http.MethodPost, "https://api."+domain+path, token)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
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
			result := &model.CreateNetworkIdpResult{}
			if response.Code == http.StatusOK {
				if err := json.Unmarshal(response.Body.Bytes(), result); err != nil {
					t.Fatal(err)
				}
			}
			return response.Code, result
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
	})
}
