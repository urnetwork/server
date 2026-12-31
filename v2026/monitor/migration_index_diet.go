// The index diet's drops (server/db_index_diet_migrations.go). Each version
// requires its index absent, as the earlier unread-index drops do (816-819),
// so a copy rebuilt under the published name is schema drift. Each version
// follows its migration's position in the server's list.
package monitor

import (
	"github.com/urnetwork/server/v2026"
)

var indexDietMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietReapPendingIndexDrop), "unread reap-pending contract index removed",
			migrationIndexRemoved("transfer_contract", "transfer_contract_reap_pending_create_time")),
		// retires the v629 index artifact
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietStreamIndexDrop), "unread stream index removed",
			migrationIndexRemoved("transfer_contract", "transfer_contract_stream_id")),
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietSweepPaymentIndexDrop), "sweep payment index removed for the payment-contract index",
			migrationIndexRemoved("transfer_escrow_sweep", "transfer_escrow_sweep_payment_id")),
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietCreateTimeIndexDrop), "contract create-time index removed for contract id ranges",
			migrationIndexRemoved("transfer_contract", "transfer_contract_create_time")),
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietOpenPayerIndexDrop), "open payer contract index removed for the unresolved and dispute partial indexes",
			migrationIndexRemoved("transfer_contract", "transfer_contract_open_payer_network_id_transfer_byte_count")),
		// retires the v594 index artifact; Main's partitioned transfer_escrow
		// lost it to the operator's drop (bringyourctl db drop-escrow-balance-index)
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietEscrowBalanceIndexDrop), "unread full escrow balance index removed for the unsettled partial index",
			migrationIndexRemoved("transfer_escrow", "transfer_escrow_balance_contract")),
		// retires the v597 index artifact; Main's partitioned
		// transfer_escrow_sweep lost it to the operator's drop (bringyourctl db
		// drop-sweep-payment-index) once the partial index of the paid sweeps
		// was valid on every partition
		migrationCurrentSuffix(server.IndexDietMigrationVersion(server.IndexDietSweepPaymentContractIndexDrop), "full sweep payment index removed for the partial index of the paid sweeps",
			migrationIndexRemoved("transfer_escrow_sweep", "transfer_escrow_sweep_payment_contract")),
	}
})
