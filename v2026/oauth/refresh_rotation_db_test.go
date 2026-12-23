package oauth

// A refresh rotates its token and writes the token's successor in one
// transaction, which also signs the rotation's tokens (Refresh,
// rotateRefreshToken). Before, the rotation committed first, and the successor
// and the tokens were written and signed after it on the request's context: a
// client that hung up in between, or a signing that failed, left the token
// retired with no answer kept, so the client's resend waited for an answer
// that never came and revoked the grant. These tests post to the token
// endpoint, so they also run against a server without the fix, where each
// fails.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A refresh whose client hangs up while the refresh reads the network's name
// for the id token, which the refresh did after the rotation committed, then
// resends it: the resend is answered with a successor that refreshes, and the
// grant is not revoked. The refresh is parked on the read by a lock on the
// network table that the test holds, and the client hangs up while it is
// parked. Before, the hung up refresh had retired the token, and the resend
// revoked the grant.
func TestRefreshResentAfterItsClientHungUpKeepsTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		// openid, so the refresh reads the network's name
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

		lockedC := make(chan struct{})
		unlockC := make(chan struct{})
		unlock := sync.OnceFunc(func() { close(unlockC) })
		defer unlock()
		lockDoneC := make(chan struct{})
		go func() {
			defer close(lockDoneC)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE network IN ACCESS EXCLUSIVE MODE`))
				close(lockedC)
				// a bound, not a timing: unlocked once the client hangs up
				select {
				case <-unlockC:
				case <-time.After(time.Minute):
				}
			})
		}()
		<-lockedC

		requestCtx, hangUp := context.WithCancel(ctx)
		defer hangUp()
		refreshDoneC := make(chan struct{})
		go func() {
			defer close(refreshDoneC)
			// the handler panics on its ended request, which the router recovers
			defer func() {
				recover()
			}()
			testPostRefresh(requestCtx, client.ClientId, first.RefreshToken, "", "203.0.113.10:40001")
		}()

		// the client hangs up once the refresh is parked on the network's
		// name. A refresh that a lock timeout bounds may end on its own
		// first, leaving nothing to hang up.
		func() {
			end := time.Now().Add(time.Minute)
			for time.Now().Before(end) {
				parked := false
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(
						ctx,
						`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'relation' AND relation = 'network'::regclass AND NOT granted)`,
					).Scan(&parked))
				})
				if parked {
					return
				}
				select {
				case <-refreshDoneC:
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}()
		hangUp()
		unlock()
		<-lockDoneC
		select {
		case <-refreshDoneC:
		case <-time.After(time.Minute):
			t.Fatal("the hung up refresh never ended")
		}

		resent := testPostRefresh(ctx, client.ClientId, first.RefreshToken, "", "203.0.113.10:40002")
		if resent.Code != http.StatusOK {
			t.Fatalf("the resend of a refresh whose client hung up was answered %d: %s", resent.Code, resent.Body.String())
		}
		successor := testRefreshAnswer(t, resent)
		connect.AssertEqual(t, successor.RefreshToken != first.RefreshToken, true)
		connect.AssertEqual(t, testClientLiveRefreshTokenCount(t, ctx, client.ClientId), 1)
		// the grant lives: the successor rotates
		testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, successor.RefreshToken, "", "203.0.113.10:40003"))
	})
}

// A refresh whose tokens fail to sign is answered with a server error and
// leaves the refresh token usable: the client's retry rotates it, and the
// grant lives. Before, the failed refresh had retired the token, and the
// retry revoked the grant.
func TestRefreshThatFailsToIssueLeavesItsTokenUsable(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)

		installTestUnusableOauthSigner(t)
		failed := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000")
		connect.AssertEqual(t, failed.Code, http.StatusInternalServerError)
		if !testRefreshTokenLive(t, ctx, refreshToken) {
			t.Fatal("a refresh that failed to sign its tokens retired the refresh token")
		}

		installTestOauthSigner(t)
		retried := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40001")
		if retried.Code != http.StatusOK {
			t.Fatalf("the retry of a refresh that failed to sign was answered %d: %s", retried.Code, retried.Body.String())
		}
		successor := testRefreshAnswer(t, retried)
		testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, successor.RefreshToken, "", "203.0.113.10:40002"))
	})
}
