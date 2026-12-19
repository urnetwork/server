// The account's real request and a confirmed operator action must agree
// about which one acquired the program's queue lock first.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Park both writers before either can observe the other's decision. A
// manual admission can never be the result of upgrading the request.
func TestEarlyAccessManualAdmissionRacingRequest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := earlyAccessRoutes(t)
		ctx := t.Context()
		now := server.NowUtc()
		op := model.EarlyAccessOperation{Action: "admit", Program: "sidecar", NetworkId: &fixture.networkId, Reason: "review"}
		preview, err := model.DecideEarlyAccess(ctx, op, now, true, "")
		if err != nil || preview.Digest == "" {
			t.Fatalf("manual preview: %+v %v", preview, err)
		}
		var decision *model.EarlyAccessDecision
		var admissionErr error
		var response *httptest.ResponseRecorder
		groupDTestRunTogether(t, ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('early_access_request:sidecar',0))"))
		}, []func(){
			func() {
				decision, admissionErr = model.DecideEarlyAccess(ctx, op, now, false, preview.Digest)
			},
			func() {
				response = fixture.serve(http.MethodPost, "/early-access/request", fixture.root(), map[string]any{"program": "sidecar"})
			},
		})
		var request model.EarlyAccessResult
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &request) != nil || request.Error != nil {
			t.Fatalf("request refused: %d %s", response.Code, response.Body.String())
		}
		row := model.GetNetworkEarlyAccess(ctx, fixture.networkId, op.Program)
		day, err := model.ReviewEarlyAccessDay(ctx, op.Program, now, "")
		if err != nil || day.Finished || row == nil {
			t.Fatalf("missing result after both operations: %+v %+v %v", row, day, err)
		}
		if admissionErr == nil {
			if decision == nil || !decision.Committed || !row.Admitted() || row.AdmitPath != model.EarlyAccessAdmitPathManual || row.RequestTime != nil || day.Manual != 1 || day.Fifo+day.Random != 0 {
				t.Fatalf("manual admission converted a request: %+v %+v %+v", row, decision, day)
			}
		} else if row.State != model.EarlyAccessStateWaitlisted || row.RequestTime == nil || row.AdmitTime != nil || day.Manual != 0 || day.Fifo+day.Random != 1 {
			t.Fatalf("request lost its place: %+v %+v %v", row, day, admissionErr)
		}
	})
}
