package model

import (
	"github.com/urnetwork/sidecar"
)

// The hosted store's side of entry 23's retention reserve (DESIGN-SECOND-PASS.md §48.11's "The retention reserve",
// D-TIER-31; DESIGN §20.7's storage row as the entry amends it; tier-storage-retention-reserve): each hour sidecar's
// compute_settle recomputes a network's storage reserve, compute_reserve's kind 2, with its storage charge, and where
// the balance can't fund the reserve's growth the reserve keeps what it has, its target above it. GetQuotaOverLimit
// names every such network in the storage map, whatever enforce_sidecar_limits says, since an unfunded reserve is the
// compute balance's answer and no plan limit that ships dark: evs refuses payload-adding uploads and pushes and passes
// reads, downloads, exports, deletes, erasures, maintenance pushes and the migration wizard's reads and frees
// (evsservice/quota_gate.go), and nothing is deleted.
//
// The target counts only the bytes above what the network's plan includes, and the list is by what is stored and by the
// credit at each reread, not by the last recompute alone (getQuotaStorageUnpaid, network_storage_included.go; owner
// decision 1341): a network that stores past its credit is refused before the next hour, and room, a payment or a plan
// ends the refusal before it.
//
// The refusal names the compute balance (QuotaLimitKeyComputeBalance): its limit the reserve's target and its used
// what the reserve holds, in nano-USD, a purchase lifting it, so evs answers 402 QUOTA_PAYMENT and a device reads it
// as the compute balance's insufficient_quota, which opens the upsell sheet (§48.15; question
// tier-storage-retention-reserve-refusal-limit-key).

// The limit_key of a refusal the compute balance answers: an unfunded storage retention reserve's.
const QuotaLimitKeyComputeBalance = "compute_balance"

// The refusal of a network whose storage reserve holds amountNanoUsd of a target of targetNanoUsd.
func networkStorageReserveRefusal(targetNanoUsd int64, amountNanoUsd int64) *sidecar.QuotaRefusal {
	return &sidecar.QuotaRefusal{
		LimitKey: QuotaLimitKeyComputeBalance,
		Limit:    targetNanoUsd,
		Used:     amountNanoUsd,
		Upgrade:  true,
	}
}
