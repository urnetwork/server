// What a closed contract counts in a total of transferred bytes: its
// receiver's close, at most the contract's size. Every total uses this one
// rule, the daily transfer rollup, the public clock's backfill and its live
// increments, the hourly provider rollup and the provider statistics, so none
// of them can differ on a contract. A contract its receiver never closed counts
// nothing. Billing and payouts keep their own rule (contractCompletedUsage,
// contractSettlementReportAmounts).
//
// The rule comes in two forms, for counts a caller holds and for the rows a
// statement reads, which TestContractCountedByteCountFormsAgree keeps equal.
package model

import (
	"fmt"
)

// The bytes a contract of size capacity counts, of which its receiver closed
// received.
func contractCountedByteCount(capacity ByteCount, received ByteCount) ByteCount {
	return max(0, min(capacity, received))
}

// The bytes a contract counts, from SQL expressions for its receiver's close
// and its size. The size is read only for a close with bytes. 0 without a close.
func contractCountedByteCountSql(received string, capacity string) string {
	return fmt.Sprintf(`CASE WHEN 0 < %[1]s THEN GREATEST(0, LEAST(%[1]s, %[2]s)) ELSE 0 END`, received, capacity)
}

// The size of the contract whose id is the SQL expression contractId, one read
// of transfer_contract's primary key.
func contractSizeSql(contractId string) string {
	return fmt.Sprintf(`(SELECT sized_contract.transfer_byte_count FROM transfer_contract AS sized_contract WHERE sized_contract.contract_id = %s)`, contractId)
}
