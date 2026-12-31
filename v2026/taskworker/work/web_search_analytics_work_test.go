package work

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// Bing with an endpoint that is not Bing's: the provider refuses it before any
// request, so its run needs no network.
const testWebSearchAnalyticsRefusedEndpointConfig = `enabled: true
sites:
  - name: ur.io
    origin: https://ur.io
    properties:
      bing_webmaster: https://ur.io/
search:
  enabled: true
providers:
  bing_webmaster:
    enabled: true
    mode: api
    protocol: rest
    endpoint: https://synthetic.invalid
    interval: 1h
`

// A first attempt that was interrupted or failed leaves a state row without
// last_success or cursor_time. Every later run read that row before its due
// check, so the task failed and was rescheduled without end. The next due run
// must attempt the provider like a new stream, record the outcome and schedule
// a successor.
func TestWebSearchAnalyticsTaskRunsAfterFirstAttemptWithoutSuccess(t *testing.T) {
	for _, firstAttempt := range []string{"interrupted", "failed"} {
		t.Run(firstAttempt, func(t *testing.T) {
			env := server.DefaultTestEnv()
			env.RerunCount = 0
			env.Run(t, func(t testing.TB) {
				ctx := t.Context()
				t.Cleanup(server.Config.PushSimpleResource("analytics.yml", []byte(testWebSearchAnalyticsRefusedEndpointConfig)))
				t.Cleanup(server.Vault.PushSimpleResource("analytics.yml", []byte("bing_webmaster:\n  api_key: synthetic\n")))

				attemptTime := server.NowUtc().Add(-2 * time.Hour)
				model.MarkWebSearchAnalyticsIngestAttempt(ctx, "bing", "ur.io", "web", attemptTime)
				if firstAttempt == "failed" {
					model.MarkWebSearchAnalyticsIngestError(ctx, "bing", "ur.io", "web", attemptTime, "request_failed")
				}

				owner := session.NewLocalClientSession(ctx, "", nil)
				defer owner.Cancel()
				id := runProjectionAuditTask(t, owner, newAsyncMaintenanceCase(WebSearchAnalytics, WebSearchAnalyticsPost, &WebSearchAnalyticsArgs{}), true)
				var result WebSearchAnalyticsResult
				err := json.Unmarshal([]byte(task.GetFinishedTasks(ctx, id)[id].ResultJson), &result)
				server.Raise(err)
				if result.ProvidersAttempted != 1 || result.RowsAccepted != 0 || result.RowsRejected != 0 {
					t.Fatalf("run after a %s first attempt = %+v, want one provider attempted", firstAttempt, result)
				}
				state := model.GetWebSearchAnalyticsIngestState(ctx, "bing", "ur.io", "web")
				if !state.LastAttempt.After(attemptTime) || !state.LastSuccess.IsZero() || !state.CursorTime.IsZero() {
					t.Fatalf("state after a %s first attempt = %+v, want an attempt after %s", firstAttempt, state, attemptTime)
				}
			})
		})
	}
}
