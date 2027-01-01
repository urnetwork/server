package model

import "time"

// How long a contract may go without a report from either party, and at least
// how old it must be, before the expiry sweep ends it. Two default receive-owner
// lifetimes (connect ReceiveBufferSettings.IdleTimeout) and room for a report
// under way. A sender that goes on using a contract that carries little can
// report it before (contractCloseIsUseReport).
const ContractUnreportedExpiryTimeout = 12 * time.Minute

// Whether a party's retained close is the sender's use report and nothing else
// (connect transfer_contract_use_report.go): a checkpoint of no bytes. It says
// that the sender went on using the contract then, and holds off the expiry
// sweep. It is no count. The sender counts its bytes in its final, so one that
// went away before that has reported none, and the contract ends on the
// receiver's count, as if the sender had never reported.
func contractCloseIsUseReport(party ContractParty, byteCount ByteCount, checkpoint bool) bool {
	return party == ContractPartySource && checkpoint && byteCount == 0
}
