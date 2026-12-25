package work

// An epoch step's attempt is bounded on its own, inside the task's bound
// (st_ledger_v2_work.go). The defect (settlement v2, 2026-11-27): epoch 7's
// build was cut by the task's own two-hour bound twice, each time rescheduled
// with no Post and logged at Info only, and the commit window closed with no
// root.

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

// The v2 driver's step timeouts of kind, as the process exports them.
func stLedgerV2StepTimeoutCount(t *testing.T, kind string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_st_ledger_v2_step_timeouts_total" {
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
	t.Fatalf("no step timeout count of kind %s is exported", kind)
	return 0
}

// An epoch step whose build runs past EpochAttemptTime returns through the
// Post, retried, and counted as a timeout, which the alert pages on; one that
// finishes inside it, and every other kind, is neither bounded nor counted.
// The bound sits inside the task's, so the attempt ends first.
func TestStLedgerV2EpochStepTimesOutThroughItsPost(t *testing.T) {
	cfg := &controller.StConfig{Enabled: true, ChainId: 945, ContractAddress: common.HexToAddress("0x0000000000000000000000000000000000000041")}
	controller.SetStConfig(cfg)
	t.Cleanup(func() { controller.SetStConfig(nil) })
	owner := session.NewLocalClientSession(t.Context(), "", nil)
	defer owner.Cancel()
	args := func(kind string) *StLedgerV2StepArgs {
		return &StLedgerV2StepArgs{DeploymentKey: string(cfg.DeploymentKey()), Kind: kind, Epoch: 8, Attempt: 2}
	}
	settings := &StLedgerV2StepSettings{MaxTime: time.Hour, EpochAttemptTime: time.Millisecond}

	// a build that runs until its context ends, as one past its bound does
	building := func(ctx context.Context, step *controller.StLedgerV2Step) (*controller.StPublishOutcome, error) {
		<-ctx.Done()
		return &controller.StPublishOutcome{Status: model.StPublishStatusFailed, Reason: ctx.Err().Error(), Retry: true}, nil
	}
	before := stLedgerV2StepTimeoutCount(t, controller.StLedgerV2StepEpoch)
	result, err := runStLedgerV2Step(args(controller.StLedgerV2StepEpoch), owner, settings, building)
	if err != nil || result == nil || !result.Retry {
		t.Fatalf("a timed-out epoch step: %+v, %v", result, err)
	}
	if got := stLedgerV2StepTimeoutCount(t, controller.StLedgerV2StepEpoch) - before; got != 1 {
		t.Fatalf("epoch step timeouts counted %v, want 1", got)
	}

	// a build that finishes inside its bound
	done := func(ctx context.Context, step *controller.StLedgerV2Step) (*controller.StPublishOutcome, error) {
		if _, bounded := ctx.Deadline(); !bounded {
			return nil, errors.New("the epoch step is not bounded")
		}
		return &controller.StPublishOutcome{Status: model.StPublishStatusConfirmed}, nil
	}
	if result, err := runStLedgerV2Step(args(controller.StLedgerV2StepEpoch), owner, &StLedgerV2StepSettings{MaxTime: time.Hour, EpochAttemptTime: time.Hour}, done); err != nil || result.Retry {
		t.Fatalf("a finished epoch step: %+v, %v", result, err)
	}
	// other kinds keep the task's bound alone
	unbounded := func(ctx context.Context, step *controller.StLedgerV2Step) (*controller.StPublishOutcome, error) {
		if _, bounded := ctx.Deadline(); bounded {
			return nil, errors.New("a finalize step is bounded")
		}
		return &controller.StPublishOutcome{Status: model.StPublishStatusConfirmed}, nil
	}
	finalize := stLedgerV2StepTimeoutCount(t, controller.StLedgerV2StepFinalize)
	if result, err := runStLedgerV2Step(args(controller.StLedgerV2StepFinalize), owner, settings, unbounded); err != nil || result.Retry {
		t.Fatalf("a finalize step: %+v, %v", result, err)
	}
	if got := stLedgerV2StepTimeoutCount(t, controller.StLedgerV2StepEpoch) - before; got != 1 || stLedgerV2StepTimeoutCount(t, controller.StLedgerV2StepFinalize) != finalize {
		t.Fatalf("timeouts counted for steps that did not time out")
	}

	// the default bound sits inside the task's, and two attempts fit the
	// four-hour commit window
	defaults := DefaultStLedgerV2StepSettings()
	if defaults.EpochAttemptTime <= 0 || defaults.MaxTime <= defaults.EpochAttemptTime || 4*time.Hour < 2*(defaults.EpochAttemptTime+stLedgerV2StepRetryDelay) {
		t.Fatalf("default step bounds %+v", defaults)
	}
}

// A precompute step has its own task bound, past its reads' own and past the
// bound of recording a recovery source epoch's rows ahead, with time to spare
// for the reads before it, so the task's MaxTime never cuts a record.
func TestStLedgerV2PrecomputeStepBound(t *testing.T) {
	settings := DefaultStLedgerV2UsageStepSettings()
	reads := controller.DefaultStLedgerV2EpochReadSettings()
	if got := settings.maxTimeOf(controller.StLedgerV2UsageStepPrecompute); got != settings.PrecomputeMaxTime || got <= reads.PrecomputeRunTime {
		t.Fatalf("precompute step bound %s, its reads %s", got, reads.PrecomputeRunTime)
	}
	if settings.PrecomputeMaxTime < controller.StLedgerV2RecoveryRecordTime+5*time.Minute {
		t.Fatalf("precompute step bound %s, a recovery record's %s", settings.PrecomputeMaxTime, controller.StLedgerV2RecoveryRecordTime)
	}
}
