package handlers_test

// A store purchase's report whose answer is lost is sent again, by the
// transport or by the app. The App Store's transaction credits once
// (apple_subscription_transaction), but a report resent after it credited
// was answered already_credited, and spent another of the verify budget's 30
// an hour. With its idempotency key the resend is answered with the credit.
// Served through the api's real route table (api.Routes()), with the App
// Store fixtures of this package (money_idempotency_apple_bridge_test.go).
// Needs the test database.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/api"
	"github.com/urnetwork/server/v2026/api/handlers"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// The header the URnetwork clients send the key in
// (router.UrIdempotencyKeyHeader), named here so the test builds against a
// server without it.
const moneyAppleTestKeyHeader = "X-UR-Idempotency-Key"

func TestVerifyAppleTransactionResentWithKeyAnswersTheCredit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "applekeyed", userId)
		bearer := "Bearer " + session.NewByJwt(networkId, userId, "applekeyed", false, false).Testing_Sign()
		routes := router.NewRouter(ctx, api.Routes())
		body, err := json.Marshal(map[string]any{"signed_transaction": handlers.MoneyIdempotencyTestAppleTransaction(t)})
		server.Raise(err)
		post := func(key string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, "/subscription/verify-apple-transaction", bytes.NewReader(body)).WithContext(ctx)
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", bearer)
			if key != "" {
				r.Header.Set(moneyAppleTestKeyHeader, key)
			}
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			return w
		}
		credits := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, networkId).Scan(&count))
			})
			return
		}
		status := func(w *httptest.ResponseRecorder) string {
			var answer struct {
				Status string `json:"status"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil {
				t.Fatalf("the report was answered %d %s", w.Code, w.Body.String())
			}
			return answer.Status
		}

		key := server.NewId().String()
		lostW := post(key)
		resentW := post(key)
		if got := status(lostW); got != "credited" {
			t.Fatalf("the report was answered %s: %s", got, lostW.Body.String())
		}
		if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
			t.Errorf("the resend was answered %d %s, not the first answer %s", resentW.Code, resentW.Body.String(), lostW.Body.String())
		}
		want := credits()
		if want == 0 {
			t.Fatal("the credited report recorded no subscription")
		}

		// the transaction is the credit's natural key: a second operation, two
		// operations with different keys sent together, and two copies
		// without a key sent together credit nothing more
		if got := status(post(server.NewId().String())); got != "already_credited" {
			t.Errorf("a second operation was answered %s, not already_credited", got)
		}
		for _, keyed := range []bool{true, false} {
			start := make(chan struct{})
			var wait sync.WaitGroup
			for range 2 {
				key := ""
				if keyed {
					key = server.NewId().String()
				}
				wait.Add(1)
				go func() {
					defer wait.Done()
					<-start
					if w := post(key); w.Code != http.StatusOK {
						t.Errorf("a report sent together (keyed %t) was answered %d %s", keyed, w.Code, w.Body.String())
					}
				}()
			}
			close(start)
			wait.Wait()
		}
		if count := credits(); count != want {
			t.Fatalf("reports of one transaction left %d subscription rows, want %d", count, want)
		}
	})
}
