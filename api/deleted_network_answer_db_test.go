package api

// Who is told that an account was deleted, and who only hears the plain 401 (session/deleted_network_answer.go; owner
// decisions 1170, 1172, 1181): through the router the API serves, against the database.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

func TestOnlyADeletedAccountsOwnTokensHearOfTheDeletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		gone, stands := newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx)

		refresh := func(token string) *httptest.ResponseRecorder {
			return gone.serve(http.MethodGet, "/auth/refresh", "Bearer "+token, nil)
		}
		// a sign-in token of the fixture's network, its exp that long ago
		expired := func(fixture *routeAccessDbFixture, ago time.Duration) *session.ByJwt {
			byJwt := session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false)
			byJwt.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-ago))
			byJwt.IssuedAt = gojwt.NewNumericDate(byJwt.ExpiresAt.Time.Add(-7 * 24 * time.Hour))
			byJwt.NotBefore = byJwt.IssuedAt
			return byJwt
		}
		const day = 24 * time.Hour
		limit := session.DefaultDeletedNetworkAnswerSettings().ExpiredFor

		plain := refresh("no token")
		if plain.Code != http.StatusUnauthorized {
			t.Fatalf("no token = %d: %s", plain.Code, plain.Body.String())
		}
		hearsNothing := func(name string, w *httptest.ResponseRecorder) {
			t.Helper()
			if w.Code != plain.Code || w.Body.String() != plain.Body.String() {
				t.Errorf("%s = %d: %s, want what a request with no token hears, %d: %s", name, w.Code, w.Body.String(), plain.Code, plain.Body.String())
			}
		}
		hears := func(name string, w *httptest.ResponseRecorder) {
			t.Helper()
			var refusal struct {
				Code string `json:"code"`
			}
			if w.Code != http.StatusUnauthorized || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Code != "network_deleted" {
				t.Errorf("%s = %d: %s, want 401 network_deleted", name, w.Code, w.Body.String())
			}
		}

		clientId, _, client := gone.agedClientToken(t)
		removedClientId, _, removed := gone.agedClientToken(t)
		gone.call(t, http.MethodPost, "/network/remove-client", gone.root(), map[string]any{"client_id": removedClientId}, http.StatusOK, nil)
		// a sidecar's own token, which ends at its exp
		sidecar := client.Client(*client.DeviceId, clientId)
		sidecar.StrictExp, sidecar.RootClientId = true, &clientId
		sidecar.RegisteredClaims = expired(gone, 10*day).RegisteredClaims
		// the same sidecar's token before its exp, on the routes that want a proof of the client's key
		current := client.Client(*client.DeviceId, clientId)
		current.StrictExp, current.RootClientId = true, &clientId
		// a Team's member, whose membership goes with the Team
		member := session.NewByJwt(gone.networkId, server.NewId(), gone.networkName, false, false)
		memberId := server.NewId()
		member.MemberId = &memberId
		forgedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		forged, err := gojwt.NewWithClaims(gojwt.SigningMethodES256, session.NewByJwt(gone.networkId, gone.userId, gone.networkName, false, false)).SignedString(forgedKey)
		if err != nil {
			t.Fatal(err)
		}
		otherAudience := session.NewByJwt(gone.networkId, gone.userId, gone.networkName, false, false)
		otherAudience.Audience = gojwt.ClaimStrings{session.ByJwtAudienceConnect}

		// while the account stands nobody hears of a deletion, the token of a client that was removed least of all
		hearsNothing("a removed client of an account that stands", refresh(removed.Testing_Sign()))
		hearsNothing("a sidecar's expired token of an account that stands", refresh(sidecar.Testing_Sign()))

		if w := refresh(current.Testing_Sign()); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.StrictExpProofRefusedMessage) {
			t.Errorf("a sidecar's token with no proof, of an account that stands = %d: %s, want 403 for the proof", w.Code, w.Body.String())
		}

		if success, _ := model.RemoveNetwork(ctx, gone.networkId, &gone.userId); !success {
			t.Fatal("the account was not deleted")
		}

		hears("a client's token", refresh(client.Testing_Sign()))
		hears("the sign-in's token", gone.serve(http.MethodPost, "/auth/network-refresh", gone.root(), nil))
		hears("the same token again", gone.serve(http.MethodPost, "/auth/network-refresh", gone.root(), nil))
		hears("a sidecar's token", refresh(current.Testing_Sign()))
		hears("a sidecar's token that expired meanwhile", refresh(sidecar.Testing_Sign()))
		hears("a token within the limit", refresh(expired(gone, limit-day).Testing_Sign()))
		hears("a member's token of a deleted Team", refresh(member.Testing_Sign()))

		hearsNothing("a token past the limit", refresh(expired(gone, limit+day).Testing_Sign()))
		hearsNothing("a forged token", refresh(forged))
		hearsNothing("a token for another audience", refresh(otherAudience.Testing_Sign()))
		hearsNothing("the account's API key", gone.serve(http.MethodPost, "/auth/network-refresh", gone.key(), nil))

		// another network, which stands: its client was removed, or it is suspended
		otherId, _, other := stands.agedClientToken(t)
		stands.call(t, http.MethodPost, "/network/remove-client", stands.root(), map[string]any{"client_id": otherId}, http.StatusOK, nil)
		hearsNothing("a removed client of another network", refresh(other.Testing_Sign()))
		_, _, suspended := stands.agedClientToken(t)
		if !model.BanNetwork(ctx, stands.networkId, "synthetic") {
			t.Fatal("the other network was not suspended")
		}
		hearsNothing("a removed client of a suspended network", refresh(other.Testing_Sign()))
		if w := refresh(suspended.Testing_Sign()); w.Code == http.StatusOK || w.Code == http.StatusUnauthorized {
			t.Errorf("a suspended account = %d: %s, want the suspension's own answer", w.Code, w.Body.String())
		}

		// an id that never was a network, and a guest that expired unpaid
		hearsNothing("a network there never was", refresh(session.NewByJwt(server.NewId(), server.NewId(), "synthetic", false, false).Testing_Sign()))
		guestId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			model.RecordNetworkDeletionInTx(tx, ctx, guestId, model.NetworkDeletionSourceLagGuest, server.NowUtc())
		})
		hearsNothing("a guest that expired", refresh(session.NewByJwt(guestId, server.NewId(), "synthetic", false, false).Testing_Sign()))
	})
}
