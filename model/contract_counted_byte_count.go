// What a closed contract counts in a total of transferred bytes: its
// receiver's close, at most the contract's size. The daily transfer rollup, the
// public clock's backfill and its live increments, the hourly provider rollup
// and the provider statistics all use this one rule. A contract its receiver
// never closed counts nothing, with one exception: a deadline close that bills
// the sender's report alone adds that report to the live clock, also at most the
// contract's size (deadlineReportAmounts). Billing and payouts take the mean of
// both reports (contractSettlementReportAmounts), at most the contract's size
// too, and usage the smaller report (contractCompletedUsage).
//
// A day's or an hour's row keeps what it was written with.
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
// and its size. The size is read only for a close with bytes. 0 without a close
// and without a size.
func contractCountedByteCountSql(received string, capacity string) string {
	return fmt.Sprintf(`CASE WHEN 0 < %[1]s THEN GREATEST(0, LEAST(%[1]s, COALESCE(%[2]s, 0))) ELSE 0 END`, received, capacity)
}

// The size of the contract whose id is the SQL expression contractId, one read
// of transfer_contract's primary key.
func contractSizeSql(contractId string) string {
	return fmt.Sprintf(`(SELECT sized_contract.transfer_byte_count FROM transfer_contract AS sized_contract WHERE sized_contract.contract_id = %s)`, contractId)
}
