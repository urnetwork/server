package taskworker

// Web search's jobs reach the ledger from taskworker. The registry's three jobs answer ErrComputeJobDepsNotInstalled
// until this process installs their runs, which no process did: a search's hold stayed held and its rows outlived
// their 72 hours.

import (
	"context"
	"errors"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"

	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/work"
)

// Runs one registered compute job with no arguments, as its chain does.
func runTestComputeJob(ctx context.Context, name string) error {
	_, err := work.RegisteredJob(name).Run(ctx, nil)
	return err
}

func TestComputeSearchJobsAreInstalledInTaskworker(t *testing.T) {
	names := []string{work.ComputeJobSearchTickets, work.ComputeJobSearchPurge, work.ComputeJobSearchOutcomes}
	// an Env that grants nothing, so an installed run fails at its stores and not for want of an install
	coretest.SetGlobalEnv(t, nil)
	env := operator.GlobalEnv()
	var sources []computeledger.ComputeRecoverSource
	args := &computeSearchJobArgs{env: env, registerRecover: func(source computeledger.ComputeRecoverSource) {
		sources = append(sources, source)
	}}

	// a binary without the ledger's tables installs nothing
	remove, err := installComputeSearchRuns(args, func(string) bool { return false })
	if err != nil || len(sources) != 0 {
		t.Fatalf("an unlinked install: %d sources, %v", len(sources), err)
	}
	remove()
	for _, name := range names {
		if err := runTestComputeJob(t.Context(), name); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
			t.Fatalf("%s ran with no install: %v", name, err)
		}
	}

	remove, err = installComputeSearchRuns(args, func(group string) bool { return group == work.ComputeJobGroupLedger })
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("%d recovery sources registered, want 1", len(sources))
	}
	if _, ok := sources[0].(*computeservice.ComputeSearchRecoverSource); !ok {
		t.Fatalf("web search's recovery source is %T", sources[0])
	}
	for _, name := range names {
		if err := runTestComputeJob(t.Context(), name); !errors.Is(err, operator.ErrNotGranted) {
			t.Fatalf("%s did not reach the Env's stores: %v", name, err)
		}
	}
	remove()
	for _, name := range names {
		if err := runTestComputeJob(t.Context(), name); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
			t.Fatalf("%s outlived its install: %v", name, err)
		}
	}
}
