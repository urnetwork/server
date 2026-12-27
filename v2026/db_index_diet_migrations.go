// The index diet (owner decision 2026-11-01): drops of contract and sweep
// indexes on Main that no current reader needs. The operator drops each one
// first, by hand, with the same DROP INDEX CONCURRENTLY IF EXISTS on a direct
// session; its migration then records the drop, so the schema audit never
// recreates the index, and runs as a no-op. Each is a named value the
// migration list holds, so its version is its position in the list wherever
// a merge places it: the monitor's catalog contracts and the tests read a
// version through IndexDietMigrationVersion and never name one by number.
// The list in db_migrations.go keeps each drop's reasons.
package server

import (
	"fmt"
)

// One index diet migration, by the index it drops.
type IndexDietMigration int

const (
	IndexDietReapPendingIndexDrop IndexDietMigration = iota
	IndexDietStreamIndexDrop
	IndexDietSweepPaymentIndexDrop
	IndexDietCreateTimeIndexDrop
	IndexDietOpenPayerIndexDrop
	IndexDietEscrowBalanceIndexDrop
	IndexDietSweepPaymentContractIndexDrop
)

// The drop of transfer_contract_reap_pending_create_time.
var reapPendingIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_reap_pending_create_time`,
	`DROP INDEX IF EXISTS transfer_contract_reap_pending_create_time`,
)

// The drop of transfer_contract_stream_id.
var streamIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_stream_id`,
	`DROP INDEX IF EXISTS transfer_contract_stream_id`,
)

// The drop of transfer_escrow_sweep_payment_id.
var sweepPaymentIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_escrow_sweep_payment_id`,
	`DROP INDEX IF EXISTS transfer_escrow_sweep_payment_id`,
)

// The drop of transfer_contract_create_time.
var createTimeIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_create_time`,
	`DROP INDEX IF EXISTS transfer_contract_create_time`,
)

// The drop of transfer_contract_open_payer_network_id_transfer_byte_count.
var openPayerIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_open_payer_network_id_transfer_byte_count`,
	`DROP INDEX IF EXISTS transfer_contract_open_payer_network_id_transfer_byte_count`,
)

// The drop of transfer_escrow_balance_contract. On Main transfer_escrow is
// partitioned, and PostgreSQL refuses DROP INDEX CONCURRENTLY on a partitioned
// index, so the operator drops it with bringyourctl db
// drop-escrow-balance-index (db_contract_parent_index_drop.go) before this
// migration merges; here IF EXISTS finds nothing and the migration is a no-op.
// A database whose transfer_escrow is still a plain table drops it
// concurrently.
var escrowBalanceIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_escrow_balance_contract`,
	`DROP INDEX IF EXISTS transfer_escrow_balance_contract`,
)

// The drop of transfer_escrow_sweep_payment_contract, the full sweep payment
// index the partial index of the paid sweeps replaced
// (db_sweep_payment_paid_index.go). On Main transfer_escrow_sweep is
// partitioned, so the operator drops it with bringyourctl db
// drop-sweep-payment-index before this migration merges; here IF EXISTS finds
// nothing and the migration is a no-op. A database whose transfer_escrow_sweep
// is still a plain table drops it concurrently.
var sweepPaymentContractIndexDropMigration = newOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS transfer_escrow_sweep_payment_contract`,
	`DROP INDEX IF EXISTS transfer_escrow_sweep_payment_contract`,
)

var indexDietMigrations = map[IndexDietMigration]*OnlineSqlMigration{
	IndexDietReapPendingIndexDrop:          reapPendingIndexDropMigration,
	IndexDietStreamIndexDrop:               streamIndexDropMigration,
	IndexDietSweepPaymentIndexDrop:         sweepPaymentIndexDropMigration,
	IndexDietCreateTimeIndexDrop:           createTimeIndexDropMigration,
	IndexDietOpenPayerIndexDrop:            openPayerIndexDropMigration,
	IndexDietEscrowBalanceIndexDrop:        escrowBalanceIndexDropMigration,
	IndexDietSweepPaymentContractIndexDrop: sweepPaymentContractIndexDropMigration,
}

// The index each index diet migration drops.
var indexDietDroppedIndexes = map[IndexDietMigration]string{
	IndexDietReapPendingIndexDrop:          "transfer_contract_reap_pending_create_time",
	IndexDietStreamIndexDrop:               "transfer_contract_stream_id",
	IndexDietSweepPaymentIndexDrop:         "transfer_escrow_sweep_payment_id",
	IndexDietCreateTimeIndexDrop:           "transfer_contract_create_time",
	IndexDietOpenPayerIndexDrop:            "transfer_contract_open_payer_network_id_transfer_byte_count",
	IndexDietEscrowBalanceIndexDrop:        TransferEscrowBalanceContractIndex,
	IndexDietSweepPaymentContractIndexDrop: TransferEscrowSweepPaymentContractIndex,
}

// The version a database reaches once the migration has applied: its position
// in the migration list plus one.
func IndexDietMigrationVersion(migration IndexDietMigration) int {
	target, ok := indexDietMigrations[migration]
	if !ok {
		panic(fmt.Errorf("unknown index diet migration %d", migration))
	}
	for index, listed := range migrations {
		if listed == target {
			return index + 1
		}
	}
	panic(fmt.Errorf("index diet migration %d is not in the migration list", migration))
}
