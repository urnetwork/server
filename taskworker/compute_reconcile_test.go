package taskworker

import (
	"context"
	"strings"
	"sync"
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

// A worker whose binary links the ledger's and the providers' tables has the daily report, and one without either none.
func TestComputeReconcileIsInstalledWithTheProvidersLedger(t *testing.T) {
	coretest.SetGlobalEnv(t, nil)
	for _, unlinked := range []string{work.ComputeJobGroupLedger, work.ComputeJobGroupProviders, ""} {
		ctx, cancel := context.WithCancel(t.Context())
		var lifetime sync.WaitGroup
		deps := &work.ComputeJobDeps{Settings: work.DefaultComputeJobSettings()}
		installComputeReconcileRun(ctx, &lifetime, deps, func(group string) bool { return group != unlinked })
		cancel()
		lifetime.Wait()
		if (deps.ReconcileRun != nil) != (unlinked == "") {
			t.Fatalf("without %q the report is installed: %t", unlinked, deps.ReconcileRun != nil)
		}
	}
}

// compute_rollup_day deletes the providers' own-unit requests past their retention (compute-1's ttl), in one job. They
// stayed for good where the worker had the prune and no job of its ran it.
func TestTheProvidersRequestsGoPastTheirRetention(t *testing.T) {
	env := &testReconcileEnv{}
	coretest.SetGlobalEnv(t, env)
	settings := model.DefaultComputeLedgerSettings()
	earliest := time.Now().Add(-settings.ChargeRetention)
	if err := work.ComputeUsdcRequestPruneTask(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	latest := time.Now().Add(-settings.ChargeRetention)
	if len(env.statements) != 1 || !strings.Contains(env.statements[0], "DELETE FROM compute_usdc_request") {
		t.Fatalf("the statements are %q, not the requests' one delete", env.statements)
	}
	if before, ok := env.args[0][0].(time.Time); !ok || before.Before(earliest) || latest.Before(before) {
		t.Fatalf("the requests settled before %v go, not those of %v and earlier", env.args[0][0], earliest)
	}
}
