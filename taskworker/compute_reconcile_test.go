package taskworker

import (
	"context"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"
)

// An Env whose database only writes down the statements it is given.
type testReconcileEnv struct {
	operator.Env
	statements []string
	args       [][]any
}

func (self *testReconcileEnv) Clock() (operator.Clock, error) { return sidecar.RealClock{}, nil }

func (self *testReconcileEnv) Db() (operator.Db, error) { return testReconcileDb{env: self}, nil }

// The embedded interface's own name: operator.Db has a method Db.
type testReconcileDbCalls interface{ operator.Db }

type testReconcileDb struct {
	testReconcileDbCalls
	env *testReconcileEnv
}

func (self testReconcileDb) Tx(ctx context.Context, callback func(tx operator.DbTx) error, options ...operator.DbOption) error {
	return callback(testReconcileTx{env: self.env})
}

type testReconcileTx struct {
	operator.DbTx
	env *testReconcileEnv
}

func (self testReconcileTx) Exec(ctx context.Context, sql string, args ...any) (operator.DbResult, error) {
	self.env.statements, self.env.args = append(self.env.statements, sql), append(self.env.args, args)
	return operator.DbResult{}, nil
}

// The daily run deletes the providers' own-unit requests past their retention beside its report (compute-1's ttl). They
// stayed for good where the worker had the prune and no job of its ran it.
func TestComputeReconcileRunsTheUsdcRequestsRetention(t *testing.T) {
	env := &testReconcileEnv{}
	coretest.SetGlobalEnv(t, env)
	deps := &work.ComputeJobDeps{}
	installComputeReconcileRun(deps, func(string) bool { return false })
	if deps.ReconcileRun != nil || len(deps.ReconcileSteps) != 0 {
		t.Fatal("a worker without the providers' ledger reports on it")
	}
	installComputeReconcileRun(deps, func(group string) bool { return group == work.ComputeJobGroupProviders })
	if deps.ReconcileRun == nil {
		t.Fatal("a worker with the providers' ledger has no report")
	}
	// the report itself reads the providers' configuration, which this process has none of
	reports := 0
	deps.ReconcileRun = func(context.Context, time.Time) error {
		reports++
		return nil
	}
	defer work.InstallComputeJobDeps(deps)()

	retention := model.DefaultComputeLedgerSettings().ChargeRetention
	earliest := time.Now().Add(-retention)
	if err := runTestComputeJob(t.Context(), work.ComputeJobReconcile); err != nil || reports != 1 {
		t.Fatalf("the daily run: %d reports, %v", reports, err)
	}
	latest := time.Now().Add(-retention)
	if len(env.statements) != 1 || !strings.Contains(env.statements[0], "DELETE FROM compute_usdc_request") {
		t.Fatalf("the daily run's statements are %q, not the requests' one delete", env.statements)
	}
	if before, ok := env.args[0][0].(time.Time); !ok || before.Before(earliest) || latest.Before(before) {
		t.Fatalf("the requests settled before %v go, not those of %v and earlier", env.args[0][0], earliest)
	}
}
