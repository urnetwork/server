// A refreshed guest JWT may omit its old guest flag. Read the actual account
// and keep the plan and both actions in agreement.
package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Neither a token refresh nor a direct post gets a guest a place or a link.
func TestEarlyAccessGuestThroughTheWire(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
		networkName := "g" + networkId.String()
		config, err := model.ParseEarlyAccessConfig([]byte(`programs:
  sidecar: {mode: dry_run, daily_admit: 0, max_members: 80, run_at_utc: "15:00", links: {play: "https://play.example/test"}}`), model.DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetEarlyAccessConfig(config)()
		w := httptest.NewRecorder()
		SubscriptionBalance(w, authedRequestRaw(t, http.MethodGet, "/subscription/balance", networkId, userId, networkName, nil))
		var result struct {
			EarlyAccess struct {
				Sidecar map[string]any `json:"sidecar"`
			} `json:"early_access"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.EarlyAccess.Sidecar["state"] != "guest" ||
			result.EarlyAccess.Sidecar["daily_admit"] != float64(0) || len(result.EarlyAccess.Sidecar) != 3 {
			t.Fatalf("guest plan %d: %+v", w.Code, result)
		}
		for path, handler := range map[string]http.HandlerFunc{"/early-access/request": EarlyAccessRequest, "/early-access/leave": EarlyAccessLeave} {
			w := httptest.NewRecorder()
			handler(w, authedRequestRaw(t, http.MethodPost, path, networkId, userId, networkName, []byte(`{"program":"sidecar"}`)))
			var action model.EarlyAccessResult
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &action) != nil || action.Error == nil || action.Error.Code != "guest" {
				t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
			}
		}
	})
}
