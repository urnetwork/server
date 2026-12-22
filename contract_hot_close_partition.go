// The daily leaves of contract_close_set by close time (docs/HOT-CONTRACT-CLOSE.md,
// phase 2), a family of the partition registry (db_partition_registry.go), and
// the storage settings of a contract day's leaf once a close can be HOT.
//
// A close stamps the present, so its row lands in today's leaf. The DEFAULT
// partition takes the rest: a close time further ahead than the runway, and
// the close of a contract that closed before the triggers and is captured by a
// later change (an origin unlink rewrites the endpoints of closed contracts),
// whose day never had a leaf. Nothing moves those rows; the reaper's delete of
// their contracts takes them.
//
// Create. The attach takes SHARE UPDATE EXCLUSIVE on the parent, which no
// capture waits for, and ACCESS EXCLUSIVE on DEFAULT, which it scans. A capture
// locks only the leaf its row goes to, so a create never stalls a close.
//
// Drop. A leaf's rows go with their contracts: the horizon reaper deletes a
// contract and the capture deletes its row, so a day of closes empties when the
// contract day does, and expires with it (contractDayRangeExpired). A day
// drops once it holds no row at all. The detach takes ACCESS EXCLUSIVE on the
// parent, since a DEFAULT partition rules out DETACH CONCURRENTLY, and every
// close's capture waits behind that request. So the drop first refuses while a
// transaction older than the contract steps' bound holds a lock there, waits
// for its locks no longer than those steps do (contractStepLockTimeout), and a
// busy pass retries on the retention task's next run.
package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

const contractCloseSetTable = "contract_close_set"

// Days after the current one that always have a leaf, as the other daily
// families keep.
const ContractCloseSetAheadDays = 3

// Tunables of the close set's leaves.
type ContractCloseSetPartitionSettings struct {
	// A drop first waits out, by refusing, transactions older than this that
	// hold a lock on the close set.
	MaxTransactionAge time.Duration
	// Each lock wait of a drop. Every close queues behind the request.
	DropLockTimeout time.Duration
	// Each lock wait of a create, on DEFAULT.
	CreateLockTimeout time.Duration
	// Bounds each statement of a drop: catalog work and one probe of an empty
	// leaf's key.
	DropStatementTimeout time.Duration
	// A leaf with more rows than this, live and dead, by its statistics is not
	// probed: vacuum has not caught up with the reaper there, and the probe
	// would walk the dead entries.
	ProbeMaxRows int64
}

func DefaultContractCloseSetPartitionSettings() *ContractCloseSetPartitionSettings {
	return &ContractCloseSetPartitionSettings{
		MaxTransactionAge:    contractStepMaxTransactionAge,
		DropLockTimeout:      contractStepLockTimeout,
		CreateLockTimeout:    contractStepLockTimeout,
		DropStatementTimeout: 2 * time.Second,
		ProbeMaxRows:         100000,
	}
}

// The close set's family. Registered from init, since its hooks refer back to
// it.
var contractCloseSetPartitionFamily *PartitionFamily

func init() {
	contractCloseSetPartitionFamily = RegisterPartitionFamily(newContractCloseSetPartitionFamily(DefaultContractCloseSetPartitionSettings()))
}

// The family's declaration, unregistered.
func newContractCloseSetPartitionFamily(settings *ContractCloseSetPartitionSettings) *PartitionFamily {
	return &PartitionFamily{
		Name:        contractCloseSetTable,
		Description: "contract_close_set, the closes of transfer_contract by close time, daily; a day drops with its contract day once the reaper has emptied it",
		Tables:      []string{contractCloseSetTable},
		KeyColumn:   "close_time",
		KeyKind:     PartitionKeyTimestamp,
		Granularity: PartitionGranularityDaily,
		AheadRanges: ContractCloseSetAheadDays,
		// the contract days' own bound and grace, since a day of closes stays
		// as long as the reaper keeps one of its contracts
		Retention:             ContractRetention,
		MonitorRetentionGrace: 14 * contractPartitionDay,
		DefaultPartition:      true,
		ReindexExempt:         true,
		Settings: &PartitionFamilySettings{
			CreateLockTimeout:    settings.CreateLockTimeout,
			DropLockTimeout:      settings.DropLockTimeout,
			DropStatementTimeout: settings.DropStatementTimeout,
		},
		RangeExpired: contractDayRangeExpired,
		DropFence: func(ctx context.Context, tx PgTx, r PartitionRange) {
			fenceContractCloseSetDrop(ctx, tx, r, settings)
		},
		DropPrecondition: func(ctx context.Context, conn PgQuerier, r PartitionRange) string {
			return contractCloseSetDayBlocker(ctx, conn, r, settings)
		},
	}
}

// Runs first in a day's drop transaction: refuses, by raising, while a
// transaction older than MaxTransactionAge holds a lock on the close set; then
// takes the locks the detach needs in the order every statement takes them,
// the parent, DEFAULT, then the leaf.
func fenceContractCloseSetDrop(ctx context.Context, tx PgTx, r PartitionRange, settings *ContractCloseSetPartitionSettings) {
	leaves := []string{
		PartitionDefaultLeafName(contractCloseSetTable),
		contractCloseSetPartitionFamily.LeafName(contractCloseSetTable, r),
	}
	relations := []string{"public." + contractCloseSetTable}
	for _, leaf := range leaves {
		relations = append(relations, "public."+leaf)
	}
	if busy := partitionRelationsBusy(ctx, tx, relations, settings.MaxTransactionAge); 0 < busy {
		panic(fmt.Errorf("%d transaction(s) older than %s hold close set locks; retried later", busy, settings.MaxTransactionAge))
	}
	RaisePgResult(tx.Exec(ctx, fmt.Sprintf("LOCK TABLE ONLY public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(contractCloseSetTable))))
	for _, leaf := range leaves {
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf("LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(leaf))))
	}
}

// Why the day r must stay, or "" when its leaf holds no row (the family's
// DropPrecondition). A leaf with no page holds none. Any other is probed along
// its key, never through its heap: vacuum takes a deleted row's key entry but
// cuts the heap only up to its last remaining row, so an emptied leaf can keep
// gigabytes of empty pages. It runs before the drop, and again on the detached
// leaf in the drop's transaction, where no statement can reach it.
func contractCloseSetDayBlocker(ctx context.Context, conn PgQuerier, r PartitionRange, settings *ContractCloseSetPartitionSettings) string {
	if r.Default || r.Legacy {
		return "the close set drops only its days"
	}
	leaf := contractCloseSetPartitionFamily.LeafName(contractCloseSetTable, r)
	var leafBytes int64
	var rows int64
	Raise(conn.QueryRow(
		ctx,
		`
		SELECT
			coalesce(pg_relation_size(relation.oid), 0),
			coalesce(activity.n_live_tup, 0) + coalesce(activity.n_dead_tup, 0)
		FROM (SELECT to_regclass($1) AS oid) AS relation
		LEFT JOIN pg_stat_user_tables AS activity ON activity.relid = relation.oid
		`,
		"public."+quoteIdentifier(leaf),
	).Scan(&leafBytes, &rows))
	if leafBytes == 0 {
		return ""
	}
	if settings.ProbeMaxRows < rows {
		return fmt.Sprintf("%s holds about %d rows, live and dead", leaf, rows)
	}
	var held int
	Raise(conn.QueryRow(ctx, fmt.Sprintf(
		"SELECT count(*) FROM (SELECT 1 FROM ONLY public.%s ORDER BY close_time, contract_id LIMIT 1) AS held",
		quoteIdentifier(leaf),
	)).Scan(&held))
	if 0 < held {
		return fmt.Sprintf("%s holds closes of contracts the reaper has not deleted", leaf)
	}
	return ""
}

// Whether contract_open_set holds every open contract, as conn's own snapshot
// reads the state row (contract_hot_close_state.open_set_complete_time). For
// maintenance that runs a few times an hour; the request paths keep the state
// between reads (model/contract_hot_close.go).
func contractOpenSetCompleteIn(ctx context.Context, conn PgQuerier) (complete bool) {
	var present bool
	Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.contract_hot_close_state') IS NOT NULL`).Scan(&present))
	if !present {
		return false
	}
	Raise(conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM contract_hot_close_state
			WHERE singleton AND open_set_complete_time <= clock_timestamp() AT TIME ZONE 'UTC'
		)
	`).Scan(&complete))
	return
}

// The columns the statements that close a contract write, and open, which the
// database derives from two of them. An UPDATE is HOT only where no index reads
// a column it changed.
var contractCloseColumns = []string{"close_time", "dispute", "expiration_time", "open", "outcome", "provider_usage", "usage_unverified"}

// Whether a contract's close can be a HOT update: no index of transfer_contract
// reads a column a close writes, as a key, in an expression or in its
// predicate. The catalog records each such column as a dependency of the
// index. An index of the parent is one of every leaf made after it, so the
// parent's indexes decide for a new leaf.
func contractCloseCanBeHotIn(ctx context.Context, conn PgQuerier) (canBeHot bool) {
	Raise(conn.QueryRow(ctx, `
		SELECT NOT EXISTS (
			SELECT 1
			FROM pg_index
			JOIN pg_depend ON
				pg_depend.classid = 'pg_class'::regclass AND
				pg_depend.objid = pg_index.indexrelid AND
				pg_depend.refclassid = 'pg_class'::regclass AND
				pg_depend.refobjid = pg_index.indrelid
			JOIN pg_attribute ON
				pg_attribute.attrelid = pg_index.indrelid AND
				pg_attribute.attnum = pg_depend.refobjsubid
			WHERE
				pg_index.indrelid = to_regclass('public.transfer_contract') AND
				pg_attribute.attname = ANY($1)
		)
	`, contractCloseColumns).Scan(&canBeHot))
	return
}

// The fillfactor of a new transfer_contract leaf once a close can be HOT. A
// close is one where its new version fits on the row's own page, so an insert
// leaves the room the closes of its page's rows need; the versions they replace
// are pruned as the page fills. An open row takes about 188 bytes with its line
// pointer and a closed one about 432, so a page holds the closes of 18 rows,
// the last one's old version beside its new one, and 18 open rows fill 42% of
// it. A closed leaf is no larger for it: 18 or 19 closed rows are a full page.
const contractHotCloseLeafFillfactor = 42

// The storage settings of table's new day leaf: template's, the newest
// leaf's, and for transfer_contract a fillfactor once a close can be HOT
// (contractCloseCanBeHotIn), unless the template names one already, which
// carries forward as every other setting does. Until the last index that reads
// a close column is dropped a new leaf keeps exactly the newest one's settings:
// the free room would buy nothing. The leaves that exist at the drop, the
// current day's and those ahead, are set with it.
func contractDayLeafReloptions(table string, template []string, canBeHot bool) []string {
	if !canBeHot || table != ContractPartitionTables[0] || slices.ContainsFunc(template, func(option string) bool {
		return strings.HasPrefix(option, "fillfactor=")
	}) {
		return template
	}
	return append(slices.Clone(template), fmt.Sprintf("fillfactor=%d", contractHotCloseLeafFillfactor))
}
