// The lock timeout of router_lock_timeout_test.go from a real transaction: a
// route's server.Tx waits on an advisory lock another session holds until
// the test releases it, PostgreSQL ends the wait at the transaction's bound
// with 55P03, and server.Tx raises it as it raises any statement's.
package router

import (
	"context"
	"math/rand/v2"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Every way the raise reaches the router's answer, raised through a raw
// handler, a json wrapper and PrivateErrors, or returned by the handler, is
// answered 503 busy with Retry-After: 1.
func TestRouterAnswersALockTimeoutOfARouteTransactionAsRetryable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := rand.Int64()

		// the holder keeps the lock until release closes, past every wait below
		held := make(chan struct{})
		release := make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			server.HandleError(func() {
				server.MaintenanceTx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key))
					close(held)
					<-release
				}, server.OptReadWrite())
			})
		}()
		defer func() {
			close(release)
			<-holderDone
		}()
		select {
		case <-held:
		case <-holderDone:
			t.Fatal("the holder ended without taking the lock")
		}

		// a bound shorter than the default only to keep the test short
		waitForLock := func(ctx context.Context) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key))
			}, server.TxLockTimeout(100*time.Millisecond))
		}
		impl := func(clientSession *session.ClientSession) (string, error) {
			defer clientSession.Cancel()
			waitForLock(clientSession.Ctx)
			return "synthetic result", nil
		}
		for _, handler := range []lockTimeoutTestHandler{
			{name: "raw", handler: func(w http.ResponseWriter, r *http.Request) {
				waitForLock(r.Context())
				w.WriteHeader(http.StatusOK)
			}},
			{name: "wrap", handler: func(w http.ResponseWriter, r *http.Request) { WrapNoAuth(impl, w, r) }},
			{name: "private", handler: func(w http.ResponseWriter, r *http.Request) { WrapNoAuth(PrivateErrors(impl), w, r) }},
			{name: "wrap_returned", handler: func(w http.ResponseWriter, r *http.Request) {
				WrapNoAuth(func(clientSession *session.ClientSession) (result string, err error) {
					server.HandleError(func() {
						result, err = impl(clientSession)
					}, func(cause error) { err = cause })
					return
				}, w, r)
			}},
		} {
			if response := lockTimeoutTestServe(handler.handler); response != lockTimeoutTestBusy {
				t.Errorf("%s: a lock wait past the transaction's bound answered %+v, want %+v", handler.name, response, lockTimeoutTestBusy)
			}
		}
	})
}
