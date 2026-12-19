package work

// The scheduled shadow close's usage steps (controller
// st_ledger_v2_shadow_schedule.go) are bounded on their own, inside their
// task's bound, so a run that reaches its bound still records its row: cut by
// the task framework instead, its row would stay pending with no outcome.

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/controller"
)

func TestStLedgerV2ShadowCloseStepIsBoundedInsideItsTask(t *testing.T) {
	settings := DefaultStLedgerV2UsageStepSettings()
	for _, kind := range []string{controller.StLedgerV2UsageStepShadowCloseB72h, controller.StLedgerV2UsageStepShadowCloseB24h, controller.StLedgerV2UsageStepShadowCloseB4h} {
		maxTime, attemptTime := settings.maxTimeOf(kind), settings.attemptTimeOf(kind)
		if maxTime != 2*time.Hour || attemptTime != 110*time.Minute {
			t.Fatalf("%s: task bound %s, attempt bound %s", kind, maxTime, attemptTime)
		}
	}
	// the other kinds keep their bounds
	if got := settings.attemptTimeOf(controller.StLedgerV2UsageStepExtenderShadow); got != settings.ShadowAttemptTime {
		t.Fatalf("extender shadow attempt bound %s", got)
	}
	for _, kind := range []string{controller.StLedgerV2UsageStepUsers, controller.StLedgerV2UsageStepStatement, controller.StLedgerV2UsageStepPrecompute} {
		if got := settings.attemptTimeOf(kind); got != 0 {
			t.Fatalf("%s attempt bound %s", kind, got)
		}
	}
	if got := settings.maxTimeOf(controller.StLedgerV2UsageStepStatement); got != settings.MaxTime {
		t.Fatalf("statement bound %s", got)
	}
}
