package work

// A v2 driver step that fails is counted and logged at Error (st_ledger_v2_work.go).
// The defect (settlement v2, 2026-12-11): epoch 9's commit step failed 53 times in its
// commit window ("bindingAt batch: ... divergent active records"), each logged at Info
// and counted nowhere, until the window closed with no root.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The v2 driver's step failures of kind, as the process exports them.
func stLedgerV2StepFailureCount(t *testing.T, kind string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_st_ledger_v2_step_failures_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "kind" && label.GetValue() == kind {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatalf("no step failure count of kind %s is exported", kind)
	return 0
}

// A step that returns an error, or a failed outcome such as a build that did not
// complete, retries and is counted once per attempt; a wait, a success and a timed-out
// epoch step (counted as a timeout) are not.
func TestStLedgerV2StepFailuresAreCounted(t *testing.T) {
	cfg := &controller.StConfig{Enabled: true, ChainId: 945, ContractAddress: common.HexToAddress("0x0000000000000000000000000000000000000042")}
	controller.SetStConfig(cfg)
	t.Cleanup(func() { controller.SetStConfig(nil) })
	owner := session.NewLocalClientSession(t.Context(), "", nil)
	defer owner.Cancel()
	args := &StLedgerV2StepArgs{DeploymentKey: string(cfg.DeploymentKey()), Kind: controller.StLedgerV2StepEpoch, Epoch: 9, Attempt: 3}
	settings := &StLedgerV2StepSettings{MaxTime: time.Hour, EpochAttemptTime: time.Hour}
	outcome := func(o *controller.StPublishOutcome, err error) func(context.Context, *controller.StLedgerV2Step) (*controller.StPublishOutcome, error) {
		return func(context.Context, *controller.StLedgerV2Step) (*controller.StPublishOutcome, error) { return o, err }
	}
	before := stLedgerV2StepFailureCount(t, controller.StLedgerV2StepEpoch)

	// the epoch 9 commit's failure: a failed outcome that retries
	failed := &controller.StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "failed bindingAt batch: st: binding boundary row 34 has divergent active records", Retry: true}
	if result, err := runStLedgerV2Step(args, owner, settings, outcome(failed, nil)); err != nil || !result.Retry {
		t.Fatalf("a failed outcome: %+v, %v", result, err)
	}
	if got := stLedgerV2StepFailureCount(t, controller.StLedgerV2StepEpoch) - before; got != 1 {
		t.Fatalf("after a failed outcome: %v failures counted, want 1", got)
	}
	// an error
	if result, err := runStLedgerV2Step(args, owner, settings, outcome(nil, errors.New("st ledger v2: not configured"))); err != nil || !result.Retry {
		t.Fatalf("an error: %+v, %v", result, err)
	}
	if got := stLedgerV2StepFailureCount(t, controller.StLedgerV2StepEpoch) - before; got != 2 {
		t.Fatalf("after an error: %v failures counted, want 2", got)
	}
	// a wait and a success are not failures
	wait := &controller.StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: "epoch 9 ends at block 9700828", Retry: true, RetryAt: time.Now().Add(time.Minute)}
	if result, err := runStLedgerV2Step(args, owner, settings, outcome(wait, nil)); err != nil || !result.Retry {
		t.Fatalf("a wait: %+v, %v", result, err)
	}
	if result, err := runStLedgerV2Step(args, owner, settings, outcome(&controller.StPublishOutcome{Status: model.StPublishStatusConfirmed, TxHash: "0x01"}, nil)); err != nil || result.Retry {
		t.Fatalf("a success: %+v, %v", result, err)
	}
	if got := stLedgerV2StepFailureCount(t, controller.StLedgerV2StepEpoch) - before; got != 2 {
		t.Fatalf("after a wait and a success: %v failures counted, want 2", got)
	}
}
