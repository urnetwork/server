// Adding a nullable column to a table that every opening or close of a contract
// writes.
//
// The change itself is catalog work: nothing is rewritten. But it takes ACCESS
// EXCLUSIVE on the table and on every partition, and whatever the services send
// queues behind the request and fails after their own lock bound (PgLockTimeout).
// A plain migration would ask for one partition after the other and could wait
// for each. So it takes the locks as the drop of a contract table's index does
// (db_contract_parent_index_drop.go):
//   - each try first waits until no autovacuum, prepared transaction or
//     transaction older than MaxTransactionAge holds or awaits a lock on the
//     table or a partition (contractLockAdmission), so the request never queues
//     traffic behind one;
//   - LOCK TABLE as a whole and the change under it are bounded, together below
//     PgLockTimeout, so a statement behind them waits instead of failing;
//   - a busy try is retried, RetryInterval to twice it apart.
//
// A migration that finds its columns returns at once, without a lock, so an
// operator can run a build's migrations again after a busy one.
package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/glog"
)

type ContractColumnAddSettings struct {
	// Admission before each try (MaxTransactionAge must be positive).
	LockSettings ContractPartitionLockSettings
	// Bounds the LOCK TABLE statement as a whole.
	LockWait time.Duration
	// Bounds the change once it holds the locks.
	AddTimeout    time.Duration
	Attempts      int
	RetryInterval time.Duration
}

func DefaultContractColumnAddSettings() *ContractColumnAddSettings {
	return &ContractColumnAddSettings{
		LockSettings:  ContractPartitionLockSettings{MaxTransactionAge: contractSwapMaxTransactionAge},
		LockWait:      500 * time.Millisecond,
		AddTimeout:    time.Second,
		Attempts:      contractSwapAttempts,
		RetryInterval: contractSwapRetryInterval,
	}
}

func (self *ContractColumnAddSettings) Validate() error {
	if self.LockSettings.MaxTransactionAge <= 0 || self.LockWait < time.Millisecond || self.AddTimeout < time.Millisecond ||
		PgLockTimeout <= self.LockWait+self.AddTimeout || self.Attempts < 1 || self.RetryInterval < 0 {
		return fmt.Errorf("adding a column requires a positive transaction age, a lock wait and a bound of at least a millisecond that together stay below %s, at least one attempt and a non-negative retry interval", PgLockTimeout)
	}
	return nil
}

type addedContractColumn struct {
	name string
	kind string
}

// Nullable columns without a default for one table.
type contractColumnAdd struct {
	table   string
	columns []addedContractColumn
}

// The change as one statement, for the migration and its audit form.
func (self *contractColumnAdd) sql() string {
	adds := make([]string, len(self.columns))
	for i, column := range self.columns {
		adds[i] = fmt.Sprintf("ADD COLUMN IF NOT EXISTS %s %s NULL", quoteIdentifier(column.name), column.kind)
	}
	return fmt.Sprintf("ALTER TABLE public.%s %s;", quoteIdentifier(self.table), strings.Join(adds, ", "))
}

func (self *contractColumnAdd) exists(ctx context.Context) (exists bool) {
	names := make([]string, len(self.columns))
	for i, column := range self.columns {
		names[i] = column.name
	}
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `
			SELECT count(*) = cardinality($2::text[]) FROM pg_attribute
			WHERE attrelid = to_regclass($1) AND attname = ANY($2) AND NOT attisdropped
		`, "public."+self.table, names).Scan(&exists))
	})
	return
}

// Adds the columns unless the table has them. A run that ends busy returns the
// last try's error and has changed nothing.
func (self *contractColumnAdd) apply(ctx context.Context, settings *ContractColumnAddSettings, logf func(string, ...any)) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	if self.exists(ctx) {
		return nil
	}
	scope := &contractLockScope{
		relations: []string{"public." + self.table},
		request:   contractLockAccessExclusive,
		settings:  settings.LockSettings,
	}
	lockStatement := fmt.Sprintf("LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(self.table))
	return contractPartitionRetryWhen(ctx, scope, func() error {
		var lockStart time.Time
		err := contractPartitionTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.LockWait)))
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.LockWait)))
			lockStart = time.Now()
			contractExecLockStatement(ctx, tx, lockStatement)
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.AddTimeout)))
			// out of its bound, the change is as busy as a lock that did not come
			contractExecLockStatement(ctx, tx, self.sql())
		})
		if err == nil {
			logf("added columns to %s; the table's traffic queued for at most %s", self.table, time.Since(lockStart))
		}
		return err
	}, settings.Attempts, settings.RetryInterval, logf)
}

// The migration of the change, with more SQL behind it that needs no lock on the
// table: a function whose body names the new columns, say.
func newContractColumnAddMigration(id string, change *contractColumnAdd, afterSql string) *CodeMigration {
	return newSchemaCodeMigration(id, change.sql()+afterSql, func(ctx context.Context) {
		Raise(change.apply(ctx, DefaultContractColumnAddSettings(), func(format string, args ...any) {
			glog.Infof("[migrate]"+format+"\n", args...)
		}))
		if afterSql != "" {
			MaintenanceTx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, afterSql))
			}, TxReadCommitted)
		}
	})
}
