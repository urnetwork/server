package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

func testContractIndexExists(t testing.TB, ctx context.Context, index string) bool {
	return testContractPartitionScalar[bool](t, ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+index)
}

// The index diet's migration drops transfer_escrow_balance_contract from a
// migrated database (IndexDietEscrowBalanceIndexDrop); Main's partitioned
// transfer_escrow had it until the operator's drop. This builds it on the
// partitioned parent and every leaf, as Main had it.
func testCreateEscrowBalanceContractIndex(t testing.TB, ctx context.Context) {
	t.Helper()
	MaintenanceDb(ctx, func(conn PgConn) {
		RaisePgResult(conn.Exec(ctx, `CREATE INDEX IF NOT EXISTS `+TransferEscrowBalanceContractIndex+` ON transfer_escrow (balance_id, contract_id)`))
	}, OptReadWrite(), OptNoRetry())
	if !testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex) {
		t.Fatalf("%s was not built", TransferEscrowBalanceContractIndex)
	}
}

func testContractParentIndexDropSettings() *ContractParentIndexDropSettings {
	settings := DefaultContractParentIndexDropSettings()
	settings.Attempts = 2
	settings.RetryInterval = 0
	settings.LockWait = 200 * time.Millisecond
	return settings
}

// The drop of a partitioned contract index never queues the table's traffic
// behind an autovacuum: no test session can be an autovacuum worker, so the
// admission's read is shown one on a leaf. Every try waits for it, nothing
// changes, and the run ends busy.
func TestContractParentIndexDropWaitsOutAnAutovacuum(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		testCreateEscrowBalanceContractIndex(t, ctx)
		leaf := ContractPartitionName("transfer_escrow", ContractPartitionDayStart(NowUtc()))

		scopes := 0
		contractScopeLocksObserved = func(scope *contractLockScope, locks []contractScopeLock) []contractScopeLock {
			if slices.Contains(scope.relations, "public.transfer_escrow") {
				scopes += 1
				locks = append(locks, contractScopeLock{pid: 4242, backendType: "autovacuum worker", relation: leaf, mode: "ShareUpdateExclusiveLock", granted: true})
			}
			return locks
		}
		defer func() {
			contractScopeLocksObserved = nil
		}()

		report, err := DropTransferEscrowBalanceContractIndex(ctx, false, testContractParentIndexDropSettings(), t.Logf)
		var busy *ContractPartitionBusyError
		if !errors.As(err, &busy) {
			t.Fatalf("the drop did not end busy: %v", err)
		}
		connect.AssertEqual(t, scopes, 2)
		connect.AssertEqual(t, report.Attempts, 0)
		connect.AssertEqual(t, report.Dropped, false)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex), true)
	})
}

// A young transaction that holds a leaf (an application write) passes the
// admission, and the drop's LOCK TABLE gives up after its bound instead of
// holding the table's traffic behind it: the run ends busy, the index stays,
// and the writer's transaction commits. Once the writer is done the next run
// drops the index with every leaf.
func TestContractParentIndexDropGivesUpItsLockWait(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		testCreateEscrowBalanceContractIndex(t, ctx)

		writer, err := AcquireMaintenanceDbConn(ctx)
		Raise(err)
		defer writer.Release()
		RaisePgResult(writer.Exec(ctx, `SET default_transaction_read_only = off`))
		RaisePgResult(writer.Exec(ctx, `BEGIN`))
		RaisePgResult(writer.Exec(ctx, `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count) VALUES ($1, $2, 1024)`, NewId(), NewId()))

		settings := testContractParentIndexDropSettings()
		// the writer is younger than any age the test could wait out
		settings.LockSettings.MaxTransactionAge = time.Hour
		report, err := DropTransferEscrowBalanceContractIndex(ctx, false, settings, t.Logf)
		if !contractPartitionLockBusy(err) {
			t.Fatalf("the drop did not give up its lock wait: %v", err)
		}
		connect.AssertEqual(t, report.Attempts, 2)
		connect.AssertEqual(t, report.Dropped, false)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex), true)
		RaisePgResult(writer.Exec(ctx, `COMMIT`))

		report, err = DropTransferEscrowBalanceContractIndex(ctx, true, settings, t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Existed, true)
		connect.AssertEqual(t, report.Partitioned, true)
		connect.AssertEqual(t, report.Dropped, false)
		connect.AssertEqual(t, 1 < len(report.Leaves), true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex), true)

		report, err = DropTransferEscrowBalanceContractIndex(ctx, false, settings, t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Dropped, true)
		connect.AssertEqual(t, report.Attempts, 1)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex), false)
		for _, leaf := range report.Leaves {
			connect.AssertEqual(t, testContractIndexExists(t, ctx, leaf.Index), false)
		}
		// the table's other indexes stay
		connect.AssertEqual(t, testContractIndexExists(t, ctx, "transfer_escrow_pkey"), true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, "transfer_escrow_unsettled_balance_contract"), true)
	})
}

// Only an index of the named contract table, never one that backs a
// constraint.
func TestContractParentIndexDropRefusesAConstraintIndex(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		testCreateEscrowBalanceContractIndex(t, ctx)
		settings := testContractParentIndexDropSettings()
		_, err := dropContractParentIndex(ctx, "transfer_escrow", "transfer_escrow_pkey", false, settings, t.Logf)
		connect.AssertEqual(t, err != nil, true)
		_, err = dropContractParentIndex(ctx, "transfer_contract", TransferEscrowBalanceContractIndex, false, settings, t.Logf)
		connect.AssertEqual(t, err != nil, true)
		_, err = dropContractParentIndex(ctx, "network_client", "network_client_pkey", false, settings, t.Logf)
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, "transfer_escrow_pkey"), true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowBalanceContractIndex), true)
	})
}

// Once the operator has dropped transfer_escrow_balance_contract from Main's
// partitioned transfer_escrow (bringyourctl db drop-escrow-balance-index), the
// schema audit must not report it missing, or its fix would build it again on
// every leaf under a SHARE lock. Before the index diet's migration recorded
// the drop, the migrations still created it: the audit reported it missing and
// its fix recreated it.
func TestEscrowBalanceContractIndexDropIsNotRecreatedByTheAudit(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if !IsContractPartitioned(ctx) {
			Testing_PartitionContracts(ctx)
		}
		testCreateEscrowBalanceContractIndex(t, ctx)
		settings := testContractParentIndexDropSettings()
		report, err := DropTransferEscrowBalanceContractIndex(ctx, false, settings, t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Dropped, true)

		audit := AuditSchema(ctx)
		if slices.Contains(audit.Diff.missingIdx, TransferEscrowBalanceContractIndex) {
			t.Fatalf("the audit reports the dropped %s missing:\n%s", TransferEscrowBalanceContractIndex, audit.Diff.Report())
		}
		for _, statement := range audit.Diff.FixStatements() {
			if strings.Contains(statement, TransferEscrowBalanceContractIndex) {
				t.Fatalf("the audit's fix would recreate %s: %s", TransferEscrowBalanceContractIndex, statement)
			}
		}
	})
}
