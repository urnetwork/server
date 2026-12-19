package work

// st_ledger_v2_work.go — the settlement v2 driver's tasks (VERSION2-FINAL.md
// §8.1). Each StSyncChain turn asks the controller for the due steps and
// starts a chain for any step that has none; a step retries itself through
// its Post until it concludes. The v1 tasks keep only the epochs below the
// pool's first v2 epoch.
//
// An epoch step's attempt is bounded on its own, inside the task's bound, so
// that an attempt whose build runs long returns through the Post: it is
// logged at Error and counted (controller.StLedgerV2StepTimedOut), and the
// next attempt, a minute later, resumes the build from its usage checkpoints.
// On 2026-11-27 epoch 7's build was cut by the task's own two-hour bound
// twice, each time rescheduled with no Post and logged at Info, and the
// commit window closed with no root.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const (
	stLedgerV2StepMaxAttempts = 100
	stLedgerV2StepRetryDelay  = 1 * time.Minute
)

// Tunables of the v2 driver's step tasks.
type StLedgerV2StepSettings struct {
	// Bound of one step task: a step may build a ledger and wait for several
	// finalized sends.
	MaxTime time.Duration
	// Bound of one epoch step attempt's own work, inside MaxTime so that it
	// ends first and returns through the Post as timed out. Non-positive
	// leaves the attempt to the task's bound, which records nothing.
	EpochAttemptTime time.Duration
}

// The commit window is the epoch's own, read from its coordinator policy: 1,200
// blocks, four hours at 12 s, until the owner Safe widens it (owner 2026-12-14:
// 14,400 blocks, two days, from a later epoch). A root's build reads its
// epochs' usage ahead in the precompute and resumes from its checkpoints, so an
// attempt needs minutes, not hours: an attempt's work stops at 80 minutes,
// inside the task's 90, so a timed-out attempt is retried a minute later, at
// least twice inside a four-hour window, each time resuming.
func DefaultStLedgerV2StepSettings() *StLedgerV2StepSettings {
	return &StLedgerV2StepSettings{
		MaxTime:          90 * time.Minute,
		EpochAttemptTime: 80 * time.Minute,
	}
}

// stV1Epoch reports whether the v1 tasks still own an epoch (SV-4). An
// unknown answer leaves the epoch unscheduled for this turn.
func stV1Epoch(ctx context.Context, epoch uint64) bool {
	allowed, err := controller.StV1EpochAllowed(ctx, epoch)
	if err != nil {
		glog.Infof("[st]v1 cutoff for epoch %d unknown: %s\n", epoch, err)
	}
	return err == nil && allowed
}

// scheduleStLedgerV2Steps starts a task chain for each due v2 step that has
// none; a pending or running chain keeps its own retry schedule.
func scheduleStLedgerV2Steps(clientSession *session.ClientSession, deploymentKey model.StDeploymentKey, state *controller.StEpochState) {
	steps, err := controller.StLedgerV2Sync(clientSession.Ctx, state)
	if err != nil {
		glog.Infof("[st]v2 sync failed: %s\n", err)
		return
	}
	for _, step := range steps {
		args := &StLedgerV2StepArgs{DeploymentKey: string(deploymentKey), Kind: step.Kind, Epoch: step.Epoch, Seq: step.Seq, RootIndex: step.RootIndex, Index: step.Index}
		server.Tx(clientSession.Ctx, func(tx server.PgTx) {
			task.ScheduleTaskInTxIfAbsent(tx, StLedgerV2Step, args, clientSession, stLedgerV2StepRunOnce(args), task.RunAt(step.RunAt), task.MaxTime(DefaultStLedgerV2StepSettings().MaxTime))
		})
	}
}

func stLedgerV2StepRunOnce(args *StLedgerV2StepArgs) *task.RunOnceOption {
	return task.RunOnce("st_ledger_v2_step", args.DeploymentKey, args.Kind, args.Epoch, args.Seq, args.RootIndex, args.Index)
}

// StLedgerV2Step(kind, epoch, seq, rootIndex, index)

type StLedgerV2StepArgs struct {
	DeploymentKey string `json:"deployment_key"`
	Kind          string `json:"kind"`
	Epoch         uint64 `json:"epoch"`
	Seq           uint64 `json:"seq"`
	RootIndex     uint64 `json:"root_index"`
	Index         uint64 `json:"index"`
	Attempt       int    `json:"attempt"`
}

type StLedgerV2StepResult struct {
	Retry   bool       `json:"retry"`
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

func StLedgerV2Step(
	stLedgerV2Step *StLedgerV2StepArgs,
	clientSession *session.ClientSession,
) (*StLedgerV2StepResult, error) {
	return runStLedgerV2Step(stLedgerV2Step, clientSession, DefaultStLedgerV2StepSettings(), controller.StLedgerV2RunStep)
}

// Runs one driver step with run, under settings. An epoch step's work is
// bounded by EpochAttemptTime; one cut there is reported as timed out and
// retried.
func runStLedgerV2Step(
	stLedgerV2Step *StLedgerV2StepArgs,
	clientSession *session.ClientSession,
	settings *StLedgerV2StepSettings,
	run func(context.Context, *controller.StLedgerV2Step) (*controller.StPublishOutcome, error),
) (*StLedgerV2StepResult, error) {
	if _, current := stTaskDeploymentCurrent(stLedgerV2Step.DeploymentKey); !current {
		return &StLedgerV2StepResult{}, nil
	}
	ctx := clientSession.Ctx
	bounded := stLedgerV2Step.Kind == controller.StLedgerV2StepEpoch && 0 < settings.EpochAttemptTime
	if bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, settings.EpochAttemptTime)
		defer cancel()
	}
	outcome, err := run(ctx, &controller.StLedgerV2Step{
		Kind: stLedgerV2Step.Kind, Epoch: stLedgerV2Step.Epoch, Seq: stLedgerV2Step.Seq, RootIndex: stLedgerV2Step.RootIndex, Index: stLedgerV2Step.Index,
	})
	if bounded && (err != nil || outcome.Retry) && errors.Is(ctx.Err(), context.DeadlineExceeded) && clientSession.Ctx.Err() == nil {
		controller.StLedgerV2StepTimedOut(stLedgerV2Step.Kind, stLedgerV2Step.Epoch, stLedgerV2Step.Attempt, settings.EpochAttemptTime)
		return &StLedgerV2StepResult{Retry: true}, nil
	}
	// A failure is logged at Error and counted: on 2026-12-11 epoch 9's commit failed
	// 53 times at Info until its window closed.
	if err != nil {
		controller.StLedgerV2StepFailed(stLedgerV2Step.Kind)
		glog.Errorf("[st]v2 %s step epoch %d seq %d root %d index %d failed (attempt %d): %s\n", stLedgerV2Step.Kind, stLedgerV2Step.Epoch, stLedgerV2Step.Seq, stLedgerV2Step.RootIndex, stLedgerV2Step.Index, stLedgerV2Step.Attempt, err)
		return &StLedgerV2StepResult{Retry: true}, nil
	}
	if outcome.Status == model.StPublishStatusFailed {
		controller.StLedgerV2StepFailed(stLedgerV2Step.Kind)
		glog.Errorf("[st]v2 %s step epoch %d seq %d root %d index %d (attempt %d): %s\n", stLedgerV2Step.Kind, stLedgerV2Step.Epoch, stLedgerV2Step.Seq, stLedgerV2Step.RootIndex, stLedgerV2Step.Index, stLedgerV2Step.Attempt, outcome)
	} else {
		glog.Infof("[st]v2 %s step epoch %d seq %d root %d index %d: %s\n", stLedgerV2Step.Kind, stLedgerV2Step.Epoch, stLedgerV2Step.Seq, stLedgerV2Step.RootIndex, stLedgerV2Step.Index, outcome)
	}
	result := &StLedgerV2StepResult{Retry: outcome.Retry}
	if outcome.Retry && !outcome.RetryAt.IsZero() {
		retryAt := outcome.RetryAt
		result.RetryAt = &retryAt
	}
	return result, nil
}

func StLedgerV2StepPost(
	stLedgerV2Step *StLedgerV2StepArgs,
	stLedgerV2StepResult *StLedgerV2StepResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if _, current := stTaskDeploymentCurrent(stLedgerV2Step.DeploymentKey); !current {
		return nil
	}
	if stLedgerV2StepResult.Retry && stLedgerV2Step.Attempt+1 < stLedgerV2StepMaxAttempts {
		runAt := server.NowUtc().Add(stLedgerV2StepRetryDelay)
		if stLedgerV2StepResult.RetryAt != nil && runAt.Before(*stLedgerV2StepResult.RetryAt) {
			runAt = *stLedgerV2StepResult.RetryAt
		}
		next := *stLedgerV2Step
		next.Attempt += 1
		task.ScheduleTaskInTx(tx, StLedgerV2Step, &next, clientSession, stLedgerV2StepRunOnce(&next), task.RunAt(runAt), task.MaxTime(DefaultStLedgerV2StepSettings().MaxTime))
	}
	return nil
}
