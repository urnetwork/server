// Availability uses the same member set as preview and the service gates.
package model

import (
	"testing"

	"github.com/urnetwork/server"
)

// Each file change simulates expiry of the reader's cached snapshot.
func TestEarlyAccessAvailabilityAfterAdmissionLeaveAndDeletion(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetSidecarStage2Live(false)()
		earlyAccessTestOpenProgram(t, EarlyAccessProgramSidecar, EarlyAccessModeDryRun)
		defer server.Testing_PushSidecarConfig("sidecar:\n  availability: {enabled: true}\n  evs: {enabled: true}\n")()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "participant", server.NewId())
		now := server.NowUtc()
		check := func(want bool) {
			t.Helper()
			server.Testing_ForgetSidecarConfig()
			result := sidecarAvailabilityForNetwork(networkId, true)
			if result.Available != want || (!want && result.Reason != NetworkEnrollCodeNotPreview) || SidecarPreviewAllowed(networkId) != want {
				t.Fatalf("availability %+v, want preview %t", result, want)
			}
		}
		check(false)
		earlyAccessTestAdmit(t, networkId, EarlyAccessProgramSidecar, EarlyAccessAdmitPathManual, now, now)
		check(true)
		LeaveNetworkEarlyAccess(ctx, networkId, EarlyAccessProgramSidecar)
		check(false)
		earlyAccessTestAdmit(t, networkId, EarlyAccessProgramSidecar, EarlyAccessAdmitPathManual, now, now)
		check(true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "DELETE FROM network WHERE network_id=$1", networkId))
		})
		check(false)
	})
}
