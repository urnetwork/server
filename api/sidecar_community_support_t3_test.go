//go:build sidecar_pending

package api

// Support for a network that keeps its own storage, over the real routes, stores and service (number 1552 of the
// release's record; DESIGN-COMPUTE §28.10): on Community, and on Pro without a compute plan, a device's own token and
// its key's proof buy support's credential at POST /oauth/token, the support service takes it, files what the person
// wrote in that person's conversation and gives it back; and no part of our storage comes with it. A guest's network and
// a restricted one write as any other.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

func TestOwnStorageDeviceWritesToSupport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		const issuer = "https://auth.support.example"
		t.Cleanup(oauth.Testing_SetIssuer(issuer))
		t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService), oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetMcp)))
		verifier, err := oauth.NewServiceTokenVerifier(&oauth.PublicJwksDocument{Issuer: issuer, Keys: oauth.PublicJwks(oauth.SignerKeySetService).Keys})
		server.Raise(err)
		triage := sha256.Sum256([]byte("a triage credential of this test"))
		support, err := feedback.NewFeedbackService(ctx, nil, &feedback.FeedbackServiceDeps{
			Authenticator: sidecarhost.NewAuthenticatorWithVerifier(verifier),
			TriageDigest:  triage[:],
			Redis:         sidecartest.NewFakeRedis(ctx, sidecartest.NewFakeClock(server.NowUtc()), nil, nil, nil),
		})
		server.Raise(err)
		t.Cleanup(support.Close)

		for _, c := range []struct {
			name       string
			tier       model.NetworkTier
			guest      bool
			restricted bool
		}{
			{name: "Community", tier: model.NetworkTierFree},
			{name: "Pro without a compute plan", tier: model.NetworkTierPro},
			// a guest account that is left from before, and a network that abuse handling restricted: support is open to
			// both, as on a network whose log is here
			{name: "a guest's Community", tier: model.NetworkTierFree, guest: true},
			{name: "a restricted Community", tier: model.NetworkTierFree, restricted: true},
		} {
			name := c.name
			self, _ := newCommunityT3Fixture(t, ctx)
			if c.guest {
				self.rootToken = session.NewByJwt(self.networkId, self.userId, self.networkName, true, false).Testing_Sign()
			}
			if c.tier == model.NetworkTierPro {
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(model.AddProTransferBalanceInTx(tx, ctx, self.networkId, model.ByteCount(1024*1024), server.NowUtc().Add(-time.Hour), server.NowUtc().Add(24*time.Hour)))
				})
			}
			if c.restricted {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`
							INSERT INTO network_abuse_state (network_id, state, case_id, until_time, update_time)
							VALUES ($1, 'restricted', $2, $3, $4)
						`,
						self.networkId,
						server.NewId(),
						server.NowUtc().Add(24*time.Hour),
						server.NowUtc(),
					))
				})
			}
			connect.AssertEqual(t, model.NetworkTierOfFresh(ctx, self.networkId), c.tier)
			local, _, err := model.NetworkLogLocal(ctx, self.networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, local, true)
			bearer := mintStrictExpBearer(t, self)

			exchange := func(audience string, scopes ...string) *httptest.ResponseRecorder {
				form := url.Values{
					"grant_type":         {oauth.ExchangeGrantType},
					"subject_token":      {bearer.token},
					"subject_token_type": {oauth.ExchangeSubjectTokenType},
					"resource":           {"https://" + audience + "." + server.RequireDomain()},
				}
				if 0 < len(scopes) {
					form.Set("scope", strings.Join(scopes, " "))
				}
				r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
				r.RemoteAddr = "198.51.100.45:4000"
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				bearer.jti += 1
				r.Header.Set(session.DpopHeader, session.Testing_SignDpopProof(bearer.privateKey, http.MethodPost, oauth.TokenEndpoint(), bearer.token, fmt.Sprintf("support-jti-%d", bearer.jti), server.NowUtc()))
				w := httptest.NewRecorder()
				self.router.ServeHTTP(w, r)
				return w
			}

			all := []string{sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember}
			w := exchange(feedback.FeedbackAudience, all...)
			credential := &oauth.ExchangeResult{}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), credential) != nil || credential.Scope != strings.Join(all, " ") {
				t.Fatalf("%s: support's credential: %d %s", name, w.Code, w.Body.String())
			}

			call := func(method string, path string, body *sidecar.SupportBody) *httptest.ResponseRecorder {
				data := []byte{}
				if body != nil {
					data, err = json.Marshal(body)
					server.Raise(err)
				}
				r := httptest.NewRequest(method, path, strings.NewReader(string(data)))
				r.RemoteAddr = "198.51.100.46:4000"
				r.Header.Set("Authorization", "Bearer "+credential.AccessToken)
				if body != nil {
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Idempotency-Key", body.ClientRef)
					r.Header.Set("Support-Tier", string(body.Tier))
					r.Header.Set("Support-Approved", sidecar.SupportApprovedNone)
				}
				w := httptest.NewRecorder()
				support.Handler().ServeHTTP(w, r)
				return w
			}
			clientRef := strings.ReplaceAll(server.NewId().String(), "-", "")
			w = call(http.MethodPost, "/v1/entries", &sidecar.SupportBody{
				V: 1, Product: sidecar.SupportProductUrnetwork, ClientRef: clientRef, Tier: sidecar.SupportTierHuman, Kind: "bug",
				Text: "Nothing is shared with me.", Sender: &sidecar.SupportBodySender{Person: true}, Disclosure: 1,
			})
			posted := struct {
				Id string `json:"id"`
			}{}
			if w.Code/100 != 2 || json.Unmarshal(w.Body.Bytes(), &posted) != nil || posted.Id == "" {
				t.Fatalf("%s: the message: %d %s", name, w.Code, w.Body.String())
			}
			// it is read back, and lies in the conversation of the person whose device it is
			if w := call(http.MethodGet, "/v1/entries/"+posted.Id+"/status", nil); w.Code != http.StatusOK {
				t.Fatalf("%s: the message's status: %d %s", name, w.Code, w.Body.String())
			}
			if w := call(http.MethodGet, "/v1/entries?client_ref="+clientRef, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), posted.Id) {
				t.Fatalf("%s: the message read back: %d %s", name, w.Code, w.Body.String())
			}
			claims, err := verifier.Verify(credential.AccessToken, feedback.FeedbackAudience)
			connect.AssertEqual(t, err, nil)
			if claims.MemberId == nil || *claims.MemberId != self.userId || claims.NetworkId != self.networkId || claims.ClientId != bearer.clientId {
				t.Fatalf("%s: the credential names %+v", name, claims)
			}

			// nothing of our storage comes with it
			for _, refused := range []struct {
				audience, scope, code string
			}{
				{audience: "evs", code: "invalid_target"},
				{audience: "evs", scope: "repo:" + server.NewId().String() + ":r", code: "invalid_target"},
				{audience: "evs", scope: sidecar.AclFeedbackScopeSend, code: "invalid_target"},
				{audience: "gkm", scope: "recovery:" + self.userId.String(), code: "invalid_target"},
				{audience: "sockets", scope: sidecar.AclFeedbackScopeSend, code: "invalid_scope"},
				{audience: feedback.FeedbackAudience, scope: "repo:" + server.NewId().String() + ":r", code: "invalid_scope"},
			} {
				w := exchange(refused.audience, strings.Fields(refused.scope)...)
				answer := map[string]any{}
				if w.Code == http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer["error"] != refused.code {
					t.Fatalf("%s: %s %q: %d %s", name, refused.audience, refused.scope, w.Code, w.Body.String())
				}
			}
			requireCommunityT3NoProjection(t, ctx, self.networkId)

			// a client's row is read in its own network alone
			owner, err := model.GetClientOwner(ctx, self.networkId, bearer.clientId)
			connect.AssertEqual(t, err, nil)
			if owner == nil || owner.Tagged || owner.Ephemeral || owner.MemberId == nil || *owner.MemberId != self.userId || owner.SponsorUserId != nil {
				t.Fatalf("%s: the device's owner: %+v", name, owner)
			}
			owner, err = model.GetClientOwner(ctx, server.NewId(), bearer.clientId)
			connect.AssertEqual(t, err, nil)
			if owner != nil {
				t.Fatalf("%s: another network reads the client's owner: %+v", name, owner)
			}
		}
	})
}
