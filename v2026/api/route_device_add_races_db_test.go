package api

// Two device adds of different codes sent together, with room for one more add
// in the network's half hour, add one device (idempotency decisions, item 50;
// route_account_action_races_db_test.go says how the requests are parked).
// Each add recorded its attempt and then counted the half hour's adds in a
// snapshot taken before the other recorded, so both read room for one.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Two devices added together by two different codes, with room for one more
// add in the network's half hour: one is added, the other refused, and the
// network holds one more device. Each add used to count the half hour's adds
// before the other recorded its own, and both were added.
func TestDeviceAddsOfTwoCodesSentTogetherKeepTheAddLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		codes := []string{}
		for i := range 2 {
			var adopt model.DeviceCreateAdoptCodeResult
			fixture.call(t, http.MethodPost, "/device/create-adopt-code", "", map[string]any{"device_name": fmt.Sprintf("adopted-%d", i), "device_spec": "adopted"}, http.StatusOK, &adopt)
			if adopt.AdoptCode == "" {
				t.Fatalf("no adopt code: %+v", adopt)
			}
			codes = append(codes, adopt.AdoptCode)
		}
		// the half hour's adds but two: an add counts itself, so one more fits
		server.Tx(ctx, func(tx server.PgTx) {
			for i := range model.NetworkAddLimit - 2 {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO device_add_history (network_id, add_time, device_add_id, code) VALUES ($1, $2, $3, $4)`,
					fixture.networkId,
					server.NowUtc(),
					server.NewId(),
					fmt.Sprintf("spent-%d", i),
				))
			}
		})

		requests := []func() *httptest.ResponseRecorder{}
		for _, code := range codes {
			requests = append(requests, func() *httptest.ResponseRecorder {
				return fixture.serve(http.MethodPost, "/device/add", fixture.root(), map[string]any{"code": code})
			})
		}
		answers := accountActionRaceTestServeTogether(t, ctx, "device_add_history", requests)

		added := 0
		refused := 0
		for _, answer := range answers {
			result := decodeIdempotencyTestAnswer[model.DeviceAddResult](t, "/device/add", answer)
			switch {
			case result.Error == nil && result.CodeType == model.CodeTypeAdopt:
				added += 1
			case result.Error != nil && result.Error.Message == "Invalid code.":
				refused += 1
			default:
				t.Fatalf("an add was answered %s", answer.Body.String())
			}
		}
		adopted := idempotencyTestCount(ctx, `SELECT count(*) FROM device_adopt WHERE owner_network_id = $1`, fixture.networkId)
		if added != 1 || refused != 1 || adopted != 1 {
			t.Fatalf("two adds of two codes sent together with room for one: %d added, %d refused, %d devices adopted, want 1, 1 and 1", added, refused, adopted)
		}
	})
}
