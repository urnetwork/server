package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// Two people ask, each sees their own place in every answer, and the one behind
// moves up when the other leaves.
func TestEarlyAccessThroughTheRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		first := newRouteAccessDbFixture(t, t.Context())
		second := newRouteAccessDbFixture(t, t.Context())
		call := func(fixture *routeAccessDbFixture, method string, path string) map[string]any {
			t.Helper()
			var body any
			if method == http.MethodPost {
				body = map[string]any{"program": "sidecar"}
			}
			var answer map[string]any
			fixture.call(t, method, path, fixture.root(), body, http.StatusOK, &answer)
			return answer
		}
		stands := func(name string, answer map[string]any, state string, position float64, waiting float64) {
			t.Helper()
			if state != "waitlisted" {
				if len(answer) != 1 || answer["state"] != state {
					t.Fatalf("%s: answered %v, want %s alone", name, answer, state)
				}
			} else if len(answer) != 4 || answer["state"] != state || answer["request_time"] == nil || answer["position"] != position || answer["waiting"] != waiting {
				t.Fatalf("%s: answered %v, want place %v of %v", name, answer, position, waiting)
			}
		}
		const read = "/early-access?program=sidecar"

		restore := model.Testing_OpenEarlyAccess()
		if refusal, _ := call(first, http.MethodGet, read)["error"].(map[string]any); refusal["code"] != "closed" {
			t.Fatalf("a beta that takes no requests answered %v", refusal)
		}
		restore()
		t.Cleanup(model.Testing_OpenEarlyAccess(model.EarlyAccessProgramSidecar))

		stands("read before asking", call(first, http.MethodGet, read), "out", 0, 0)
		stands("asked", call(first, http.MethodPost, "/early-access/request"), "waitlisted", 1, 1)
		stands("asked second", call(second, http.MethodPost, "/early-access/request"), "waitlisted", 2, 2)
		stands("asked again", call(second, http.MethodPost, "/early-access/request"), "waitlisted", 2, 2)
		stands("the first reads", call(first, http.MethodGet, read), "waitlisted", 1, 2)
		stands("the first leaves", call(first, http.MethodPost, "/early-access/leave"), "out", 0, 0)
		stands("the second moved up", call(second, http.MethodGet, read), "waitlisted", 1, 1)
		stands("the first comes back", call(first, http.MethodPost, "/early-access/request"), "waitlisted", 2, 2)
	})
}

// A resend of one tap, after its answer or while the first still runs, gets the
// first one's answer and spends no second attempt of the hour.
func TestEarlyAccessResendSpendsOneAttempt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		t.Cleanup(model.Testing_OpenEarlyAccess(model.EarlyAccessProgramSidecar))
		fixture := newRouteAccessDbFixture(t, t.Context())
		ctx := router.Testing_WithIdempotencyPepper(t.Context(), []byte("synthetic-early-access-resend"))
		body := map[string]any{"program": "sidecar"}
		requireOne := func(name string, first *httptest.ResponseRecorder, resend *httptest.ResponseRecorder, attempts int) {
			t.Helper()
			if first.Code != http.StatusOK || resend.Code != http.StatusOK || first.Body.String() != resend.Body.String() || resend.Header().Get("Idempotent-Replayed") != "true" {
				t.Fatalf("%s: %d %s, then %d %s", name, first.Code, first.Body, resend.Code, resend.Body)
			}
			if count := idempotencyTestCount(ctx, "SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2", fixture.networkId, "early_access_"+name); count != attempts {
				t.Fatalf("%s spent %d attempts, want %d", name, count, attempts)
			}
		}
		for _, name := range []string{"request", "leave"} {
			key := server.NewId().String()
			first := fixture.serveKeyed(ctx, "/early-access/"+name, fixture.root(), key, body)
			requireOne(name, first, fixture.serveKeyed(ctx, "/early-access/"+name, fixture.root(), key, body), 1)
		}

		key := server.NewId().String()
		var first, resend *httptest.ResponseRecorder
		groupDTestRunCopyInFlight(t, ctx, func(tx pgx.Tx) {
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('early_access_request:sidecar', 0))`))
		}, func() {
			first = fixture.serveKeyed(ctx, "/early-access/request", fixture.root(), key, body)
		}, func(onPending func()) {
			resend = fixture.serveKeyed(idempotencyTestHold(ctx, onPending), "/early-access/request", fixture.root(), key, body)
		})
		requireOne("request", first, resend, 2)
	})
}
