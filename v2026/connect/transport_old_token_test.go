package connect

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
	"github.com/urnetwork/server/v2026/session"
)

func connectOldTokenCount(t testing.TB, kind session.AuthCredentialKind, place session.OldTokenPlace, outcome session.OldTokenOutcome) float64 {
	t.Helper()
	return connectObservedCounter(t, "urnetwork_auth_old_tokens_total", map[string]string{
		"condition": string(session.OldTokenExpired),
		"kind":      string(kind),
		"place":     string(place),
		"outcome":   string(outcome),
	})
}

func connectExpiredClaims(claims *session.ByJwt) *session.ByJwt {
	claims.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-time.Hour))
	return claims
}

// The outcome of a sign-in follows the status its authentication ended with,
// and a token the parse refused has none.
func TestCountConnectOldTokenByStatus(t *testing.T) {
	claims := connectExpiredClaims(session.NewByJwt(server.NewId(), server.NewId(), "old-token", false, false).Client(server.NewId(), server.NewId()))
	outcomes := []session.OldTokenOutcome{session.OldTokenAccepted, session.OldTokenRefused, session.OldTokenUnchecked}
	for _, test := range []struct {
		byJwt  *session.ByJwt
		status int
		want   session.OldTokenOutcome
	}{
		{claims, 0, session.OldTokenAccepted},
		{claims, http.StatusUnauthorized, session.OldTokenRefused},
		{claims, http.StatusForbidden, session.OldTokenRefused},
		{claims, http.StatusBadRequest, session.OldTokenRefused},
		{claims, http.StatusServiceUnavailable, session.OldTokenUnchecked},
		{nil, http.StatusUnauthorized, ""},
	} {
		before := map[session.OldTokenOutcome]float64{}
		for _, outcome := range outcomes {
			before[outcome] = connectOldTokenCount(t, session.AuthCredentialClient, session.OldTokenPlaceConnection, outcome)
		}
		countConnectOldToken(test.byJwt, test.status)
		for _, outcome := range outcomes {
			want := 0.0
			if outcome == test.want {
				want = 1
			}
			if got := connectOldTokenCount(t, session.AuthCredentialClient, session.OldTokenPlaceConnection, outcome) - before[outcome]; got != want {
				t.Errorf("status %d: %s = %v, want %v", test.status, outcome, got, want)
			}
		}
	}
}

// The front counts each old token it reads as unchecked, whichever upstream
// the request is for, and none it cannot verify.
func TestFrontRequestIdentifierCountsOldTokens(t *testing.T) {
	client := connectExpiredClaims(session.NewByJwt(server.NewId(), server.NewId(), "old-token", false, false).Client(server.NewId(), server.NewId()))
	parse := &testFrontParse{byJwts: map[string]*session.ByJwt{
		"old.client.token":     client,
		"current.client.token": session.NewByJwt(server.NewId(), server.NewId(), "old-token", false, false).Client(server.NewId(), server.NewId()),
	}}
	identifier := &frontRequestIdentifier{parseByJwt: parse.parse}
	count := func() float64 {
		return connectOldTokenCount(t, session.AuthCredentialClient, session.OldTokenPlaceFront, session.OldTokenUnchecked)
	}
	for _, test := range []struct {
		token string
		want  float64
	}{
		{"old.client.token", 1},
		{"current.client.token", 0},
		{"unknown.client.token", 0},
	} {
		for _, upstream := range []nginx.NameClass{nginx.NameClassApi, nginx.NameClassConnect} {
			before := count()
			identifier.identify(newTestFrontIdentityRequest("Bearer "+test.token), upstream)
			if got := count() - before; got != test.want {
				t.Errorf("%s for %s: counted %v, want %v", test.token, upstream, got, test.want)
			}
		}
	}
	if calls := parse.calls(); len(calls) != 6 {
		t.Errorf("verified %d tokens, want 6", len(calls))
	}
}

// Every carrier counts a sign-in with an old token once, by whether the
// connection was admitted.
func TestConnectCountsOldTokenSignIns(t *testing.T) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		defer session.Testing_SetRejectExpired(false)()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		claims := connectExpiredClaims(newConnectAuthenticationWorkClaims(ctx))
		client := claims.Testing_Sign()
		network := connectExpiredClaims(session.NewByJwt(claims.NetworkId, claims.UserId, claims.NetworkName, false, false)).Testing_Sign()
		carriers := []string{"h1", "h1_frame", "h1plus", "h3"}
		outcomes := []session.OldTokenOutcome{session.OldTokenAccepted, session.OldTokenRefused, session.OldTokenUnchecked}
		signIn := func(carrier string, token string, kind session.AuthCredentialKind, want session.OldTokenOutcome) {
			before := map[session.OldTokenOutcome]float64{}
			for _, outcome := range outcomes {
				before[outcome] = connectOldTokenCount(t, kind, session.OldTokenPlaceConnection, outcome)
			}
			// a refused h1+ dial ends with its status instead of a connection
			connection, err := dialAuthenticationDeadlineClient(ctx, env, carrier, token)
			if err != nil && (carrier != "h1plus" || want != session.OldTokenRefused) {
				t.Fatalf("%s %s: %v", carrier, kind, err)
			}
			if err := TestingWaitForConnectCondition(ctx, 20*time.Second, 5*time.Millisecond, func(context.Context) (bool, string) {
				got := connectOldTokenCount(t, kind, session.OldTokenPlaceConnection, want) - before[want]
				return got == 1, fmt.Sprintf("%s = %v", want, got)
			}); err != nil {
				t.Fatalf("%s %s: %v", carrier, kind, err)
			}
			if connection != nil {
				connection.close()
			}
			for _, outcome := range outcomes {
				if got := connectOldTokenCount(t, kind, session.OldTokenPlaceConnection, outcome) - before[outcome]; outcome != want && got != 0 {
					t.Errorf("%s %s: %s = %v, want 0", carrier, kind, outcome, got)
				}
			}
		}
		for _, carrier := range carriers {
			signIn(carrier, client, session.AuthCredentialClient, session.OldTokenAccepted)
		}
		for _, carrier := range carriers {
			signIn(carrier, network, session.AuthCredentialNetwork, session.OldTokenRefused)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active=false WHERE client_id=$1`, *claims.ClientId))
		})
		for _, carrier := range carriers {
			signIn(carrier, client, session.AuthCredentialClient, session.OldTokenRefused)
		}
	})
}

// The database gives up on an h3 sign-in with a panic. It is counted like h1's
// unavailable dependency.
func TestConnectH3CountsAnOldTokenItsStoreGaveUpOn(t *testing.T) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		defer session.Testing_SetRejectExpired(false)()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		env := testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, nil, func(settings *ConnectHandlerSettings) {
			settings.testingBeforeAuthorizationLease = func(context.Context, *session.ByJwt) {
				panic(server.DbContextDoneError)
			}
		})
		defer env.Close()
		token := connectExpiredClaims(newConnectAuthenticationWorkClaims(ctx)).Testing_Sign()
		count := func(outcome session.OldTokenOutcome) float64 {
			return connectOldTokenCount(t, session.AuthCredentialClient, session.OldTokenPlaceConnection, outcome)
		}
		accepted, refused, unchecked := count(session.OldTokenAccepted), count(session.OldTokenRefused), count(session.OldTokenUnchecked)
		connection, err := dialAuthenticationDeadlineClient(ctx, env, "h3", token)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.close()
		if err := TestingWaitForConnectCondition(ctx, 20*time.Second, 5*time.Millisecond, func(context.Context) (bool, string) {
			got := count(session.OldTokenUnchecked) - unchecked
			return got == 1, fmt.Sprintf("unchecked = %v", got)
		}); err != nil {
			t.Fatal(err)
		}
		if a, r := count(session.OldTokenAccepted)-accepted, count(session.OldTokenRefused)-refused; a != 0 || r != 0 {
			t.Errorf("accepted = %v, refused = %v, want 0 and 0", a, r)
		}
	})
}
