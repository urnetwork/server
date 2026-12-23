package oauth

// What keeps the replay of a refresh's answer (refresh_replay.go) from
// weakening reuse detection: a presentation of a rotated token that is not an
// exact resend of the rotating request, from its network, within the window,
// while its successor is unused, revokes the grant as before. And the kept
// answer reads as nothing without the presented token.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The grant is revoked: its live successor is refused.
func requireTestGrantRevoked(t testing.TB, ctx context.Context, clientId string, successor string) {
	t.Helper()
	if w := testPostRefresh(ctx, clientId, successor, "", "203.0.113.10:40100"); w.Code == http.StatusOK {
		t.Fatalf("the grant's successor still refreshes: %s", w.Body.String())
	}
}

// A resend from another network is a presentation by someone else: refused,
// and the grant revoked, as before the replay.
func TestRefreshReplayNeedsTheRotatingNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		rotated := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000"))

		// another /29 of ipv4, and ipv6
		for _, remoteAddr := range []string{"203.0.113.20:40000", "[2001:db8::10]:40000"} {
			if w := testPostRefresh(ctx, client.ClientId, refreshToken, "", remoteAddr); w.Code == http.StatusOK {
				t.Fatalf("a rotated token from %s was answered: %s", remoteAddr, w.Body.String())
			}
		}
		requireTestGrantRevoked(t, ctx, client.ClientId, rotated.RefreshToken)
	})
}

// A resend that asks for another scope, or is presented by another
// registered client, is not the rotating request: refused, and the grant
// revoked. (A client the server does not know is refused at its
// authentication, before the token is read.)
func TestRefreshReplayNeedsTheSameRequest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		otherClient := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		for _, c := range []struct {
			scope    string
			clientId func(clientId string) string
		}{
			{scope: ScopeMcpRead, clientId: func(clientId string) string { return clientId }},
			{scope: "", clientId: func(clientId string) string { return otherClient.ClientId }},
		} {
			client, refreshToken := testRefreshGrant(t, ctx)
			rotated := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000"))
			if w := testPostRefresh(ctx, c.clientId(client.ClientId), refreshToken, c.scope, "203.0.113.10:40001"); w.Code == http.StatusOK {
				t.Fatalf("a rotated token with scope %q was answered: %s", c.scope, w.Body.String())
			}
			requireTestGrantRevoked(t, ctx, client.ClientId, rotated.RefreshToken)
		}
	})
}

// The replay ends with its window: a resend after it is reuse.
func TestRefreshReplayEndsWithItsWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		rotated := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000"))

		// the rotation is now a window old
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE oauth_refresh_token SET rotate_time = rotate_time - $2 * interval '1 second' WHERE token_hash = $1`,
				tokenHash(refreshToken),
				DefaultRefreshReplaySettings().ReplayWindow.Seconds(),
			))
		})

		if w := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40001"); w.Code == http.StatusOK {
			t.Fatalf("a rotated token past the window was answered: %s", w.Body.String())
		}
		requireTestGrantRevoked(t, ctx, client.ClientId, rotated.RefreshToken)
	})
}

// Once the successor is used, the rotated token is never answered again: its
// presentation is reuse, and revokes the grant with the successor's own
// successor.
func TestRefreshReplayEndsOnceTheSuccessorIsUsed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		rotated := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000"))
		next := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, rotated.RefreshToken, "", "203.0.113.10:40001"))

		if w := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40002"); w.Code == http.StatusOK {
			t.Fatalf("a token whose successor was used was answered: %s", w.Body.String())
		}
		requireTestGrantRevoked(t, ctx, client.ClientId, next.RefreshToken)
	})
}

// A revoked grant answers no resend: a disconnect between the rotation and
// the resend ends both.
func TestRefreshReplayEndsWithTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		rotated := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000"))
		RevokeRefreshToken(ctx, rotated.RefreshToken)

		if w := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40001"); w.Code == http.StatusOK {
			t.Fatalf("a rotated token of a revoked grant was answered: %s", w.Body.String())
		}
	})
}

// Two copies of one refresh at once, the second arriving after the first
// rotated the token and before it kept its answer: the second waits for the
// answer and gets it, and the grant lives. Before, the second revoked the
// grant. The first is held after its rotation until the second finds the
// answer not kept yet, so the order is fixed.
func TestRefreshCopyInFlightIsAnsweredWithItsRotation(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		args := &RefreshArgs{RefreshToken: refreshToken, ClientId: client.ClientId, ClientAddress: "203.0.113.10:40000"}
		settings := DefaultRefreshReplaySettings()
		// a bound, not a timing: the first is released when the second waits
		settings.PendingWaitTimeout = time.Minute

		rotated := make(chan struct{})
		releaseC := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseC) })
		defer release()
		type refreshOutcome struct {
			response *TokenResponse
			err      error
		}
		first := make(chan refreshOutcome, 1)
		go func() {
			holdCtx := Testing_WithRefreshReplay(ctx, settings, nil, func() {
				close(rotated)
				<-releaseC
			})
			response, err := Refresh(holdCtx, args)
			first <- refreshOutcome{response: response, err: err}
		}()
		select {
		case <-rotated:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never rotated")
		}
		copied, err := Refresh(Testing_WithRefreshReplay(ctx, settings, release, nil), args)
		firstOutcome := <-first

		connect.AssertEqual(t, firstOutcome.err, nil)
		if err != nil {
			t.Fatalf("the copy in flight was answered %s", err)
		}
		connect.AssertEqual(t, copied.RefreshToken, firstOutcome.response.RefreshToken)
		connect.AssertEqual(t, copied.AccessToken, firstOutcome.response.AccessToken)
		testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, copied.RefreshToken, "", "203.0.113.10:40001"))
	})
}

// The kept answer holds no token in the clear, and opens only with the
// presented token: another token's replay finds nothing under it.
func TestRefreshReplayKeepsNoTokenInTheClear(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		args := &RefreshArgs{RefreshToken: refreshToken, ClientId: client.ClientId, ClientAddress: "203.0.113.10:40000"}
		rotated, err := Refresh(ctx, args)
		connect.AssertEqual(t, err, nil)

		replay := newRefreshReplay(ctx, args)
		var kept []byte
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			kept, err = r.Get(ctx, replay.redisKey()).Bytes()
			server.Raise(err)
		})
		for _, secret := range []string{refreshToken, rotated.RefreshToken, rotated.AccessToken} {
			if strings.Contains(string(kept), secret) {
				t.Fatal("the kept answer holds a token in the clear")
			}
		}
		connect.AssertEqual(t, replay.read(ctx) != nil, true)

		other := newRefreshReplay(ctx, &RefreshArgs{RefreshToken: rotated.RefreshToken, ClientId: client.ClientId, ClientAddress: args.ClientAddress})
		server.Redis(ctx, func(r server.RedisClient) {
			// the other token's place holds the kept answer: it does not open
			server.Raise(r.Set(ctx, other.redisKey(), kept, time.Minute).Err())
		})
		connect.AssertEqual(t, other.read(ctx) == nil, true)
	})
}

// A refresh whose address is unknown is never an exact resend: its rotated
// token presented again is reuse, and revokes the grant, as before the replay.
func TestRefreshWithoutAnAddressIsNeverReplayed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		args := &RefreshArgs{RefreshToken: refreshToken, ClientId: client.ClientId}
		rotated, err := Refresh(ctx, args)
		connect.AssertEqual(t, err, nil)

		_, err = Refresh(ctx, args)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidGrant), true)
		requireTestGrantRevoked(t, ctx, client.ClientId, rotated.RefreshToken)
	})
}

// With the replay off, every presentation of a rotated token is reuse.
func TestRefreshReplayOffRevokes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)
		settings := DefaultRefreshReplaySettings()
		settings.ReplayWindow = 0
		offCtx := Testing_WithRefreshReplay(ctx, settings, nil, nil)
		args := &RefreshArgs{RefreshToken: refreshToken, ClientId: client.ClientId, ClientAddress: "203.0.113.10:40000"}
		rotated, err := Refresh(offCtx, args)
		connect.AssertEqual(t, err, nil)

		_, err = Refresh(offCtx, args)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidGrant), true)
		requireTestGrantRevoked(t, ctx, client.ClientId, rotated.RefreshToken)
		var missing error
		server.Redis(ctx, func(r server.RedisClient) {
			missing = r.Get(ctx, newRefreshReplay(ctx, args).redisKey()).Err()
		})
		connect.AssertEqual(t, errors.Is(missing, redis.Nil), true)
	})
}
