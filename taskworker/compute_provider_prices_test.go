package taskworker

// compute_provider_prices reaches its logic from taskworker, which no process installed: each hourly run failed with
// ErrComputeJobDepsNotInstalled, so no provider's price and no private model was ever listed (CACHE-20, TIER-20).

import (
	"errors"
	"testing"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
)

// An Env whose database is never read.
type testPricesEnv struct {
	operator.Env
}

func (self *testPricesEnv) Db() (operator.Db, error) {
	return &testPricesDb{}, nil
}

func (self *testPricesEnv) Metrics() (operator.Metrics, error) {
	return nil, operator.ErrNotGranted
}

// Embedded under this name, since a field named Db would hide the interface's own method Db.
type testPricesNoDb = operator.Db

type testPricesDb struct {
	testPricesNoDb
}

func TestComputeProviderPricesIsInstalledInTaskworker(t *testing.T) {
	args := &controller.ComputeProviderPricesArgs{Env: &testPricesEnv{}}
	remove, err := installComputeProviderPricesRun(args, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	remove()
	if err := runTestComputeJob(t.Context(), work.ComputeJobProviderPrices); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
		t.Fatalf("it ran in a binary without the providers' tables: %v", err)
	}
	remove, err = installComputeProviderPricesRun(args, func(group string) bool { return group == work.ComputeJobGroupProviders })
	if err != nil {
		t.Fatal(err)
	}
	if err := runTestComputeJob(t.Context(), work.ComputeJobProviderPrices); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("an installed run with no policy: %v", err)
	}
	remove()
	if err := runTestComputeJob(t.Context(), work.ComputeJobProviderPrices); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
		t.Fatalf("it ran after its removal: %v", err)
	}
}
