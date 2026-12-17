package api

// POST /device/create-adopt-code through the router the API serves, against
// the database and Redis: the adopt code budget of the caller's client network
// (model device_adopt_code_limit.go, idempotency item 18). Before, nothing
// limited the route, and every request stored a code.

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One client network's requests past its budget of adopt codes are answered
// 429 with a Retry-After, and store no code.
func TestCreateAdoptCodePastItsBudgetIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		settings := model.DefaultDeviceAdoptCodeLimitSettings()
		deviceName := "adopted-" + server.NewId().String()
		body := map[string]any{"device_name": deviceName, "device_spec": "adopted"}

		for range settings.AddressLimit {
			fixture.call(t, http.MethodPost, "/device/create-adopt-code", "", body, http.StatusOK, nil)
		}
		refused := fixture.serve(http.MethodPost, "/device/create-adopt-code", "", body)
		if refused.Code != http.StatusTooManyRequests {
			t.Fatalf("the request past the budget was answered %d: %s", refused.Code, refused.Body.String())
		}
		if retryAfter, want := refused.Header().Get("Retry-After"), strconv.Itoa(int(max(settings.AddressWindow, settings.GlobalWindow)/time.Second)); retryAfter != want {
			t.Fatalf("the refusal's Retry-After is %q, want %q", retryAfter, want)
		}
		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM device_adopt WHERE device_name = $1`, deviceName); count != settings.AddressLimit {
			t.Fatalf("%d codes stored, want the %d of the budget", count, settings.AddressLimit)
		}
	})
}
