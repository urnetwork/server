// What a contract charged, for the tests that follow a charge. While a debit
// waits, the contract's escrow row holds its reservation and, before the debit
// owner wrote it, nothing of the charge. The applied debit takes the row away
// (transferDebitRemoveEscrowsSql). So a charge is asked for in both states: from
// the row while it is there, and once it is gone from a closed contract without a
// waiting debit and from what its two reports come to. That amount does not come
// from the payer's balance, so a test that also reads the balance finds a charge
// that was missed or made twice. It is not what the provider was credited either:
// within one network nobody is.
package model

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// Whether contract $1 is charged, and its bytes, NULL before. A quarantined
// contract, which credits nobody, is not.
const (
	contractTestChargedSql = `COALESCE(
		(SELECT bool_and(settled) FROM transfer_escrow WHERE contract_id=$1),
		EXISTS(SELECT 1 FROM transfer_contract WHERE contract_id=$1 AND outcome IS NOT NULL)
			AND NOT EXISTS(SELECT 1 FROM transfer_debit_journal WHERE contract_id=$1)
			AND EXISTS(SELECT 1 FROM transfer_escrow_sweep WHERE contract_id=$1))`
	contractTestChargeByteCountSql = `CASE WHEN EXISTS(SELECT 1 FROM transfer_escrow WHERE contract_id=$1)
		THEN (SELECT sum(payout_byte_count)::bigint FROM transfer_escrow WHERE contract_id=$1)
		ELSE (SELECT ` + contractTestReportedByteCountSql + ` FROM transfer_contract AS contract WHERE contract.contract_id=$1) END`

	// what the reports of the row aliased contract come to by its outcome: the
	// mean of both, one side alone, or the side a dispute was resolved to
	contractTestReportedByteCountSql = `(SELECT CASE contract.outcome
			WHEN 'settled' THEN div(sum(used_transfer_byte_count), count(*))
			WHEN 'dispute_resolved_to_source' THEN sum(used_transfer_byte_count) FILTER (WHERE party='source')
			WHEN 'dispute_resolved_to_destination' THEN sum(used_transfer_byte_count) FILTER (WHERE party='destination')
		END::bigint FROM contract_close WHERE contract_id=contract.contract_id)`
)

// Contracts closed from here on keep the rows that name their user, as before the
// side records left them out and as an operator does that keeps the signed
// originals of its providers' work: for the tests of those rows themselves.
func keepTestContractUserRecords(t testing.TB, ctx context.Context) {
	t.Helper()
	setContractUserCutTest(t, ctx, &ContractUserCutChange{SideRecords: ContractUserCutOff})
	// a process reads the switch every 30 seconds, not at every close
	server.Db(ctx, func(conn server.PgConn) { contractUserCuts.get(ctx, conn) })
}

// A contract's settled reservation row is gone once its debit was applied.
func requireTestContractRowGone(t testing.TB, ctx context.Context, contractId server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		var left int
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_escrow WHERE contract_id=$1`, contractId).Scan(&left))
		if left != 0 {
			t.Fatalf("a charged contract still has %d reservation rows", left)
		}
	})
}
