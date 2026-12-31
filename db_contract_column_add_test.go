// Adding a column to a busy contract table (db_contract_column_add.go): what
// queues behind it, and that a run beside a job that holds the table ends busy
// and changes nothing.
package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

var testContractColumnAdd = &contractColumnAdd{
	table:   "transfer_contract",
	columns: []addedContractColumn{{name: "synthetic_first", kind: "bigint"}, {name: "synthetic_second", kind: "uuid"}},
}

func testContractColumnAddSettings() *ContractColumnAddSettings {
	settings := DefaultContractColumnAddSettings()
	settings.Attempts = 2
	settings.RetryInterval = 0
	return settings
}

// A statement queued behind the locks at their longest waits less than the
// services' own lock bound; settings that let it wait longer are refused.
func TestContractColumnAddStaysBelowTheServicesLockBound(t *testing.T) {
	if err := DefaultContractColumnAddSettings().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(settings *ContractColumnAddSettings){
		"as long as the bound": func(settings *ContractColumnAddSettings) { settings.AddTimeout = PgLockTimeout - settings.LockWait },
		"any age":              func(settings *ContractColumnAddSettings) { settings.LockSettings.MaxTransactionAge = 0 },
		"no wait":              func(settings *ContractColumnAddSettings) { settings.LockWait = 0 },
		"no bound":             func(settings *ContractColumnAddSettings) { settings.AddTimeout = 0 },
		"no try":               func(settings *ContractColumnAddSettings) { settings.Attempts = 0 },
		"back in time":         func(settings *ContractColumnAddSettings) { settings.RetryInterval = -1 },
	} {
		settings := DefaultContractColumnAddSettings()
		change(settings)
		if err := settings.Validate(); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
	want := `ALTER TABLE public."transfer_contract" ADD COLUMN IF NOT EXISTS "synthetic_first" bigint NULL, ADD COLUMN IF NOT EXISTS "synthetic_second" uuid NULL;`
	if got := testContractColumnAdd.sql(); got != want {
		t.Fatalf("the change is %s", got)
	}
}

// Beside a long read of one day, and beside a VACUUM of one day, whose lock on
// the leaf this takes, a run asks twice, each time for no longer than its bound,
// and ends busy without a column. An opening that arrives while it asks goes
// through within the services' bound. Once the leaf is free the next run adds
// the columns, and one after it needs no lock at all.
func TestContractColumnAddBesideAJobThatHoldsADay(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_PartitionContracts(ctx)
		leaf := ContractPartitionName("transfer_contract", ContractPartitionDayStart(NowUtc()))
		settings := testContractColumnAddSettings()
		// the holder is younger than any age the test could wait out, so each try
		// does ask for the locks
		settings.LockSettings.MaxTransactionAge = time.Hour
		hold := func(mode string) (release func()) {
			holder, err := AcquireMaintenanceDbConn(ctx)
			Raise(err)
			RaisePgResult(holder.Exec(ctx, `SET default_transaction_read_only = off`))
			RaisePgResult(holder.Exec(ctx, `BEGIN`))
			RaisePgResult(holder.Exec(ctx, `LOCK TABLE ONLY `+quoteIdentifier(leaf)+` IN `+mode+` MODE`))
			return func() {
				RaisePgResult(holder.Exec(ctx, `ROLLBACK`))
				holder.Release()
			}
		}
		for _, mode := range []string{"ACCESS SHARE", "SHARE UPDATE EXCLUSIVE"} {
			release := hold(mode)
			// openings one after the other while the run asks, and the longest
			stop, longest := make(chan struct{}), make(chan time.Duration)
			go func() {
				slowest := time.Duration(0)
				for {
					select {
					case <-stop:
						longest <- slowest
						return
					default:
					}
					start := time.Now()
					if err := testOpenContract(ctx); err != nil {
						t.Errorf("an opening beside %s failed: %v", mode, err)
					}
					slowest = max(slowest, time.Since(start))
				}
			}()
			start := time.Now()
			err := testContractColumnAdd.apply(ctx, settings, t.Logf)
			took := time.Since(start)
			close(stop)
			if slowest := <-longest; PgLockTimeout <= slowest || slowest < settings.LockWait/2 {
				t.Errorf("beside %s an opening waited %s: it should queue behind the run, and for less than %s", mode, slowest, PgLockTimeout)
			}
			if !contractPartitionLockBusy(err) {
				t.Fatalf("beside %s the run did not end busy: %v", mode, err)
			}
			if limit := time.Duration(settings.Attempts)*settings.LockWait + 5*time.Second; limit < took {
				t.Errorf("beside %s the run took %s", mode, took)
			}
			connect.AssertEqual(t, testContractColumnAdd.exists(ctx), false)
			release()
		}

		Raise(testContractColumnAdd.apply(ctx, settings, t.Logf))
		connect.AssertEqual(t, testContractColumnAdd.exists(ctx), true)
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `
			SELECT count(*) FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname LIKE 'synthetic_%' AND NOT attnotnull AND NOT atthasdef
		`, leaf), int64(2))
		Raise(testOpenContract(ctx))

		release := hold("ACCESS SHARE")
		defer release()
		asked := 0
		contractScopeLocksObserved = func(_ *contractLockScope, locks []contractScopeLock) []contractScopeLock {
			asked += 1
			return locks
		}
		defer func() {
			contractScopeLocksObserved = nil
		}()
		Raise(testContractColumnAdd.apply(ctx, settings, t.Logf))
		connect.AssertEqual(t, asked, 0)
	})
}

// An autovacuum on a leaf is waited out, not queued behind. No test session can
// be one, so the admission's read is shown one.
func TestContractColumnAddWaitsOutAnAutovacuum(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_PartitionContracts(ctx)
		leaf := ContractPartitionName("transfer_contract", ContractPartitionDayStart(NowUtc()))
		asked := 0
		contractScopeLocksObserved = func(scope *contractLockScope, locks []contractScopeLock) []contractScopeLock {
			if slices.Contains(scope.relations, "public.transfer_contract") {
				asked += 1
				locks = append(locks, contractScopeLock{pid: 4242, backendType: "autovacuum worker", relation: leaf, mode: "ShareUpdateExclusiveLock", granted: true})
			}
			return locks
		}
		defer func() {
			contractScopeLocksObserved = nil
		}()
		err := testContractColumnAdd.apply(ctx, testContractColumnAddSettings(), t.Logf)
		var busy *ContractPartitionBusyError
		if !errors.As(err, &busy) {
			t.Fatalf("the run did not end busy: %v", err)
		}
		connect.AssertEqual(t, asked, 2)
		connect.AssertEqual(t, testContractColumnAdd.exists(ctx), false)
	})
}

// One contract opened now, under the services' own lock bound.
func testOpenContract(ctx context.Context) error {
	return contractPartitionTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(PgLockTimeout)))
		RaisePgResult(tx.Exec(ctx, `
			INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, usage_origin_is_source)
			VALUES ($1, $2, $3, $4, $5, 1024, true)
		`, testContractIdAt(NowUtc()), NewId(), NewId(), NewId(), NewId()))
	})
}
