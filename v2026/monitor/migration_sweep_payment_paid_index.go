// The partial index of the paid sweeps (server db_sweep_payment_paid_index.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The paid sweeps, as the index catalog renders the predicate.
const sweepPaymentPaidIndexPredicate = "(payment_id IS NOT NULL)"

// Versioned by its position wherever a merge places it. On Main the operator
// prepares the index before the migration (bringyourctl db
// prepare-sweep-payment-index): ON ONLY the partitioned parent, with a leaf
// on every partition. The contract reads it as the index catalog does, which
// drops the ONLY of a contract table's parent: present only once valid and
// ready (on a partitioned parent, attached on every partition), with its
// complete definition and predicate. The full index it replaces,
// transfer_escrow_sweep_payment_contract (v597), is required up to the index
// diet's record of the operator's drop of it, which retires the v597 artifact
// (migration_index_diet.go).
var sweepPaymentPaidIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.SweepPaymentPaidIndexMigrationVersion(),
		"the partial index of the paid sweeps",
		migrationFp2Index("transfer_escrow_sweep", server.TransferEscrowSweepPaymentPaidIndex,
			"payment_id, contract_id", sweepPaymentPaidIndexPredicate, false))
})
