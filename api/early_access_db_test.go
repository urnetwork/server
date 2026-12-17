// The real router, account credential, action attempts and plan response.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// Use the same beta config in all route tests, with synthetic links.
func earlyAccessRoutes(t testing.TB) *routeAccessDbFixture {
	t.Helper()
	config, err := model.ParseEarlyAccessConfig([]byte(`programs:
  sidecar:
    mode: dry_run
    run_at_utc: "15:00"
    daily_admit: 17
    max_members: 90
    links:
      testflight: https://test.example/join
      play: https://play.example/test`), model.DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(model.Testing_SetEarlyAccessConfig(config))
	return newRouteAccessDbFixture(t, t.Context())
}

// An action changes only the caller's state. Links never appear in a request
// or waitlist response, including when new admissions are paused.
func TestEarlyAccessRoutesAndPlan(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := earlyAccessRoutes(t)
		ctx := t.Context()
		body := map[string]any{"program": "sidecar"}
		plan := func(want string, position, waiting int, paused bool) {
			t.Helper()
			var result struct {
				EarlyAccess struct {
					Sidecar map[string]any `json:"sidecar"`
				} `json:"early_access"`
			}
			fixture.call(t, http.MethodGet, "/subscription/balance", fixture.root(), nil, http.StatusOK, &result)
			p := result.EarlyAccess.Sidecar
			if p["daily_admit"] != float64(17) {
				t.Fatalf("configured daily draw missing from %s: %v", want, p)
			}
			if p["state"] != want || p["paused"] != paused || (p["pause_reason"] == "review") != paused {
				t.Fatalf("state %s, paused %t, got %v", want, paused, p)
			}
			if position == 0 {
				if p["position"] != nil || p["waiting"] != nil {
					t.Fatalf("exposed count: %v", p)
				}
			} else if p["position"] != float64(position) || p["waiting"] != float64(waiting) || p["request_time"] == nil {
				t.Fatalf("want %d of %d, got %v", position, waiting, p)
			}
			_, links := p["links"]
			if links != (want == "admitted") {
				t.Fatalf("wrong link visibility: %v", p)
			}
		}
		action := func(name string) {
			t.Helper()
			var result model.EarlyAccessResult
			fixture.call(t, http.MethodPost, "/early-access/"+name, fixture.root(), body, http.StatusOK, &result)
			if result.Error != nil {
				t.Fatalf("action %s: %+v", name, result.Error)
			}
		}
		plan("out", 0, 0, false)
		other := earlyAccessRoutes(t)
		other.call(t, http.MethodPost, "/early-access/request", other.root(), body, http.StatusOK, nil)
		action("request")
		action("request")
		plan("waitlisted", 2, 2, false)
		now := server.NowUtc()
		if err := model.PauseEarlyAccess(ctx, "sidecar", "review", now); err != nil {
			t.Fatal(err)
		}
		plan("waitlisted", 2, 2, true)
		other.call(t, http.MethodPost, "/early-access/leave", other.root(), body, http.StatusOK, nil)
		plan("waitlisted", 1, 1, true)
		other.call(t, http.MethodPost, "/early-access/request", other.root(), body, http.StatusOK, nil)
		plan("waitlisted", 1, 2, true)
		if err := model.ResumeEarlyAccess(ctx, "sidecar", now); err != nil {
			t.Fatal(err)
		}
		action("leave")
		plan("out", 0, 0, false)
		action("request")
		plan("waitlisted", 2, 2, false)
		server.Tx(ctx, func(tx server.PgTx) {
			_, _, err := model.AdmitNetworkEarlyAccessInTx(ctx, tx, fixture.networkId, "sidecar", model.EarlyAccessAdmitPathManual, now, now)
			server.Raise(err)
		})
		plan("admitted", 0, 0, false)
		action("leave")
		plan("out", 0, 0, false)
		defer model.Testing_SetEarlyAccessConfig(&model.EarlyAccessConfig{})()
		var result map[string]any
		fixture.call(t, http.MethodGet, "/subscription/balance", fixture.root(), nil, http.StatusOK, &result)
		if _, ok := result["early_access"]; ok {
			t.Fatal("absent config exposed early access")
		}
		var closed model.EarlyAccessResult
		fixture.call(t, http.MethodPost, "/early-access/request", fixture.root(), body, http.StatusOK, &closed)
		if closed.Error == nil || closed.Error.Code != "closed" {
			t.Fatalf("missing config: %+v", closed)
		}
	})
}

// A keyed repeat shares one action attempt and a changed body is refused.
// Distinct and unkeyed concurrent copies cannot duplicate a waitlist row.
func TestEarlyAccessKeyedRetriesAndConcurrentRequests(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := earlyAccessRoutes(t)
		ctx := router.Testing_WithIdempotencyPepper(t.Context(), []byte("synthetic-early-access-retry-test"))
		body := map[string]any{"program": "sidecar"}
		for _, name := range []string{"request", "leave"} {
			path := "/early-access/" + name
			key := server.NewId().String()
			first := fixture.serveKeyed(ctx, path, fixture.root(), key, body)
			copy := fixture.serveKeyed(ctx, path, fixture.root(), key, body)
			changed := fixture.serveKeyed(ctx, path, fixture.root(), key, map[string]any{"program": "other"})
			if first.Code != http.StatusOK || copy.Code != http.StatusOK || first.Body.String() != copy.Body.String() || copy.Header().Get("Idempotent-Replayed") != "true" || changed.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s: %v %v %v", name, first.Code, copy.Code, changed.Code)
			}
			if n := idempotencyTestCount(ctx, "SELECT count(*) FROM network_user_action_attempt WHERE user_id=$1 AND action=$2", fixture.networkId, "early_access_"+name); n != 1 {
				t.Fatalf("%s spent %d attempts", name, n)
			}
		}
		for _, keyed := range []bool{true, false} {
			run := func() {
				key := ""
				if keyed {
					key = server.NewId().String()
				}
				w := fixture.serveKeyed(ctx, "/early-access/request", fixture.root(), key, body)
				var result model.EarlyAccessResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Error != nil {
					t.Errorf("request: %d %s", w.Code, w.Body.String())
				}
			}
			groupDTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('early_access_request:sidecar',0))`))
			}, []func(){run, run})
			if n := idempotencyTestCount(ctx, "SELECT count(*) FROM network_early_access WHERE network_id=$1", fixture.networkId); n != 1 {
				t.Fatalf("%d requests stored", n)
			}
			model.LeaveNetworkEarlyAccess(ctx, fixture.networkId, "sidecar")
		}
	})
}

// Park the first copy inside the route's idempotency policy. The second
// releases it only once it observes the pending record.
func TestEarlyAccessInflightCopy(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := earlyAccessRoutes(t)
		ctx := router.Testing_WithIdempotencyPepper(t.Context(), []byte("synthetic-early-access-retry-test"))
		const path = "/early-access/request"
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		route := router.NewRoute(http.MethodPost, path, func(w http.ResponseWriter, r *http.Request) {
			// The retry starts only after the first copy enters. Even if
			// replay breaks, release the first handler before failing.
			select {
			case <-entered:
				unblock()
				t.Error("retry ran the handler a second time")
				return
			default:
				close(entered)
			}
			<-release
			handlers.EarlyAccessRequest(w, r)
		})
		fixture.router = router.NewRouter(ctx, applyRouteIdempotency([]*router.Route{route}))
		key := server.NewId().String()
		body := map[string]any{"program": "sidecar"}
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- fixture.serveKeyed(ctx, path, fixture.root(), key, body) }()
		select {
		case <-entered:
		case w := <-first:
			t.Fatalf("first returned %d", w.Code)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		retry := fixture.serveKeyed(idempotencyTestHold(ctx, unblock), path, fixture.root(), key, body)
		original := <-first
		if retry.Code != http.StatusOK || retry.Body.String() != original.Body.String() || retry.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("repeat %d: %s", retry.Code, retry.Body.String())
		}
	})
}
