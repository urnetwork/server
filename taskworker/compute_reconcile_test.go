// The daily reconciliation's installed steps (compute_reconcile.go).
package taskworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"
)

// A process whose database keeps the statements it is sent and holds no row.
type testReconcileEnv struct {
	operator.Env
	clock      sidecar.Clock
	statements []string
	args       [][]any
}

func (self *testReconcileEnv) Db() (operator.Db, error) {
	return testReconcileDb{env: self}, nil
}

func (self *testReconcileEnv) Clock() (operator.Clock, error) {
	return self.clock, nil
}

// The env's database, whose every call is one transaction.
type testReconcileDb struct {
	env *testReconcileEnv
}

func (self testReconcileDb) Db(ctx context.Context, callback func(conn operator.DbConn) error, options ...operator.DbOption) error {
	return errors.New("a connection outside a transaction")
}

func (self testReconcileDb) Tx(ctx context.Context, callback func(tx operator.DbTx) error, options ...operator.DbOption) error {
	return callback(testReconcileTx{env: self.env})
}

// One transaction on it.
type testReconcileTx struct {
	operator.DbTx
	env *testReconcileEnv
}

func (self testReconcileTx) Exec(ctx context.Context, sql string, args ...any) (operator.DbResult, error) {
	self.env.statements, self.env.args = append(self.env.statements, sql), append(self.env.args, args)
	return operator.DbResult{}, nil
}

// The day's run on a worker of the providers' ledger deletes the own-unit requests past the ledger's retention, by the
// time it runs at, beside the report: nothing else ever deletes them. A worker of another group installs neither.
func TestComputeReconcileRunsTheRequestsRetention(t *testing.T) {
	job := work.RegisteredJob(work.ComputeJobReconcile)
	if job == nil {
		t.Fatal("compute_reconcile is not bound")
	}
	env := &testReconcileEnv{clock: sidecartest.NewFakeClock(sidecartest.DefaultClockStart())}
	coretest.SetGlobalEnv(t, env)

	other := &work.ComputeJobDeps{}
	installComputeReconcileRun(other, func(group string) bool { return group == work.ComputeJobGroupLedger })
	if other.ReconcileRun != nil || len(other.ReconcileSteps) != 0 {
		t.Fatalf("a worker without the providers' ledger got %d steps", len(other.ReconcileSteps))
	}

	deps := &work.ComputeJobDeps{}
	installComputeReconcileRun(deps, func(group string) bool { return group == work.ComputeJobGroupProviders })
	if deps.ReconcileRun == nil {
		t.Fatal("a worker of the providers' ledger got no report")
	}
	reports := 0
	// the report reads the providers' config, which is not asked about here
	deps.ReconcileRun = func(ctx context.Context, day time.Time) error {
		reports += 1
		return nil
	}
	t.Cleanup(work.InstallComputeJobDeps(deps))
	retention := model.DefaultComputeLedgerSettings().ChargeRetention
	start := time.Now()
	if _, err := job.Run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	if reports != 1 || len(env.statements) != 1 || !strings.Contains(env.statements[0], "DELETE FROM compute_usdc_request") {
		t.Fatalf("a day's run made %d reports and sent %q", reports, env.statements)
	}
	if before, ok := env.args[0][0].(time.Time); !ok || before.Before(start.Add(-retention)) || end.Add(-retention).Before(before) {
		t.Errorf("the run deletes what is older than %v, want %s before its own time", env.args[0][0], retention)
	}
}
