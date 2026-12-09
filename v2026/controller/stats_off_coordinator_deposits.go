package controller

// The demand deposits a network operator made outside the coordinator, for the
// public stats (stats_collector.go).
//
// The stats count an epoch's demand deposits from the coordinator's Deposited
// events in the st_event mirror, over the epoch's chain blocks. The coordinator
// credits a deposit to the epoch it lands in (STCoordinator._reserve deposits
// to currentEpoch()), so for its deposits the block and the epoch agree. A
// deposit made by another route, such as an operator paying an epoch's
// deposit into the settlement v2 vault after the epoch, emits no Deposited
// event, and it can land in a later epoch's blocks than the epoch it was for.
//
// This ledger lists each such deposit: the transaction that took it into the
// settlement vault, that transaction's block, the epoch it was for and its
// amount. The collector adds a deposit to the figure of the epoch it was for,
// never by its block, so the deposits of two epochs paid in one transaction
// don't both count in the epoch the transaction landed in. A listed
// transaction that the mirror holds as a coordinator Deposited event is left
// to the mirror, which counts it in the epoch of its block: a deposit counts
// once, whichever record holds it.
//
// Only the public stats read this ledger. The coordinator's records stay the
// coordinator's: the deposit task's idempotency check and the bringyourctl
// display (model.SumStDepositedRao) read the Deposited events alone. A deposit
// is listed once its transactions are final and read on chain, and an entry
// never changes after that.

import (
	"context"
	"math/big"
	"strings"

	"github.com/urnetwork/server/v2026/model"
)

// One demand deposit made outside the coordinator.
type statsOffCoordinatorDeposit struct {
	// the transaction that took the deposit into the settlement vault, 0x hex
	// in lower case as the mirror stores transactions
	TxHash string
	// the block of TxHash
	Block uint64
	// the settlement epoch the deposit was for
	Epoch     uint64
	AmountRao uint64
}

// The deposits made outside the coordinator, by coordinator deployment
// (StConfig.DeploymentKey). A deployment that isn't listed has none.
var statsOffCoordinatorDeposits = map[model.StDeploymentKey][]statsOffCoordinatorDeposit{
	// SN25 mainnet: chain 964, coordinator proxy
	// 0xC18925925E2B7bb9059b7d696b8c92762AE86406.
	//
	// Epochs 7 and 8: the coordinator took no deposit for either. Epoch 7's
	// did not land, and epoch 8 was at zero price (the notice of 2026-12-01,
	// urfoundation/sn mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md).
	// On 2026-11-30 the operator paid both from its own funds, 3,000 α each,
	// the cap:
	//   - epoch 7's alpha staked in
	//     0x1a006a16b16c027a80e63b4ffda70ead4fcfaa407ad511fe62619f59c0c4e1ca
	//     (block 9,621,670), and epoch 8's in
	//     0xf8127748008e9b3d2f0c648c91760c413a1921c0aad3f37f6b0cb14bc1dbb500
	//     (block 9,622,349);
	//   - both, 6,000 α, moved into the settlement v2 vault in
	//     0xf8279936071a3f48acb24de42df24ad2790672415d0ccec292eaab5b34019e22
	//     (block 9,622,438);
	//   - and into its escrow in the transaction listed (block 9,622,458),
	//     which the mirror holds as V2StakeAbsorbed of 6,000,000,000,000 rao
	//     and as no Deposited event.
	// The assignment of 2026-12-03 put both in epoch 8's pool
	// (0xc11a55285a3c05dca683a06d34353f1bbc573dfb216d043e9a36234433f0c88c,
	// block 9,644,288). The record is the notice of 2026-12-05
	// (urfoundation/sn mainnet/notices/2026-12-05-epochs-7-to-9-deposits-and-funding.md).
	"964:0xc18925925e2b7bb9059b7d696b8c92762ae86406": {
		{
			TxHash:    "0x99b0733970476fa96afc8963a0f427774c5842e6d6740fb2c6f28f82a13029ca",
			Block:     9_622_458,
			Epoch:     7,
			AmountRao: 3_000_000_000_000,
		},
		{
			TxHash:    "0x99b0733970476fa96afc8963a0f427774c5842e6d6740fb2c6f28f82a13029ca",
			Block:     9_622_458,
			Epoch:     8,
			AmountRao: 3_000_000_000_000,
		},
	},
}

// Sums the listed deposits for epoch, less those whose transaction the mirror
// holds as a coordinator deposit. depositTxHashes is called only when a listed
// deposit is for epoch, so an epoch without one reads nothing.
func statsOffCoordinatorDepositsRao(offCoordinatorDeposits []statsOffCoordinatorDeposit, epoch uint64, depositTxHashes func() map[string]bool) *big.Int {
	totalRao := big.NewInt(0)
	for _, offCoordinatorDeposit := range offCoordinatorDeposits {
		if offCoordinatorDeposit.Epoch != epoch {
			continue
		}
		if depositTxHashes()[offCoordinatorDeposit.TxHash] {
			// the coordinator's own record, counted by its block
			continue
		}
		totalRao.Add(totalRao, new(big.Int).SetUint64(offCoordinatorDeposit.AmountRao))
	}
	return totalRao
}

// The transactions of every mirrored coordinator Deposited event, at any
// block, in lower case. The coordinator takes at most a few deposits an
// epoch, so the rows are few.
func statsModelDepositTxHashes(ctx context.Context, deploymentKey model.StDeploymentKey) map[string]bool {
	depositTxHashes := map[string]bool{}
	for _, event := range model.GetStEventsOfKind(ctx, deploymentKey, "Deposited", 0) {
		depositTxHashes[strings.ToLower(event.TxHash)] = true
	}
	return depositTxHashes
}
