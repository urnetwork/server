package taskworker

// Web search's jobs in taskworker (DESIGN-COMPUTE §14.5, §21.5, §21.8): compute_search_tickets, compute_search_purge
// and compute_search_outcomes, whose logic is computeservice's, an engine sidecar/work may not import (§4.4), so this
// process builds them over its Env and installs their runs (work.InstallComputeSearchJobs) before their chains start.
// Beside them goes web search's source of compute_op_recover, which releases an open search row whose report never
// came. Without the install each run fails and waits: a search's hold is never released and its rows outlive their 72
// hours.
//
// The jobs read the ledger's Postgres and, for the outcome counts, the main Redis {cmpo} lives on, never {cmpa} or the
// signer.

import (
	"context"
	"sync"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"
)

// What the search jobs run on, each nil or empty taking the process's own.
type computeSearchJobArgs struct {
	env operator.Env
	// Registers web search's recovery source, once a process.
	registerRecover func(source computeledger.ComputeRecoverSource)
}

// The ledger takes one source a kind, and a second start in one process, as a test makes, keeps the first.
var registerComputeSearchRecoverOnce sync.Once

func registerComputeSearchRecover(source computeledger.ComputeRecoverSource) {
	registerComputeSearchRecoverOnce.Do(func() {
		computeledger.RegisterComputeRecoverSource(model.ComputeChargeKindWebSearch, source)
	})
}

// Installs the search jobs' runs and their recovery source where this binary links the ledger's group. Answers what
// removes the runs, never nil. An error leaves nothing installed, so the runs fail and wait.
func installComputeSearchRuns(args *computeSearchJobArgs, linked func(group string) bool) (func(), error) {
	if !linked(work.ComputeJobGroupLedger) {
		return func() {}, nil
	}
	jobArgs := computeservice.ComputeSearchJobArgs{Env: args.env, Log: evsBudgetLogger{}}
	tickets, err := computeservice.NewComputeSearchTicketsJob(&jobArgs)
	if err != nil {
		return func() {}, err
	}
	purge, err := computeservice.NewComputeSearchPurgeJob(&jobArgs)
	if err != nil {
		return func() {}, err
	}
	recoverSource, err := computeservice.NewComputeSearchRecoverSource(&jobArgs)
	if err != nil {
		return func() {}, err
	}
	// a process with no Redis still releases holds and deletes rows
	outcomes, outcomesErr := computeservice.NewComputeSearchOutcomesJob(&computeservice.ComputeSearchOutcomesJobArgs{ComputeSearchJobArgs: jobArgs})
	registerRecover := args.registerRecover
	if registerRecover == nil {
		registerRecover = registerComputeSearchRecover
	}
	registerRecover(recoverSource)
	return work.InstallComputeSearchJobs(&work.ComputeSearchJobRuns{
		Tickets: func(ctx context.Context) error {
			_, err := tickets.Run(ctx)
			return err
		},
		Purge: func(ctx context.Context) error {
			_, err := purge.Run(ctx)
			return err
		},
		Outcomes: func(ctx context.Context) error {
			if outcomesErr != nil {
				return outcomesErr
			}
			_, err := outcomes.Run(ctx)
			return err
		},
	}), nil
}
