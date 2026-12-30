package controller

// st_cap_safe_harbor.go — the cap safe harbor, sn settlement amendment version 5
// (sn mainnet/CAP-SAFE-HARBOR.md), on the operator's side.
//
// A priced deposit for epoch e is sized from epoch e-1's usage statement, which
// exists only once e-1's v2 root is committed in its root window. Until then the
// deposit waits for it, and after a missed window it is blocked (stDepositBlocked):
// validators give the pool no weight while the statement is missing, whatever is
// deposited. While the cap safe harbor's signed entry is in force for e, they judge a
// deposit of exactly the cap in force compliant while e-1's root is not committed,
// inside its window or after it, weigh the pool by its last verified usage, and keep
// the deposit compliant once e-1's statement verifies. So in that state the deposit is
// the cap, sent at once: the pool keeps its weight from e's start, and a missed root
// costs a week's payout delay rather than an epoch. Once the statement is recorded the
// deposit is sized from it as always; a committed root whose statement never comes
// stays blocked, as validators do not harbor it.
//
// The entry comes from the amendments file this server holds, which every settlement
// read refreshes from the published file (stLedgerV2HeldAmendments). Only a signed
// entry counts: st.yml's configured lines never put it in force (the amendment
// package refuses one), and with no verified file held nothing changes.

import (
	"context"
	"fmt"
	"math/big"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// stCapSafeHarborEntry is the signed cap safe harbor entry in force for the operator's
// deposit for epoch, from the amendments file this server holds: nil for none, and
// nil while no verified file is held.
func stCapSafeHarborEntry(ctx context.Context, cfg *StConfig, epoch uint64) (entry *amendment.Entry, err error) {
	defer stDemandStoreRecover("cap safe harbor amendments read", &err)
	file, _, err := stLedgerV2HeldAmendments(ctx, cfg)
	if err != nil || file == nil {
		return nil, err
	}
	return file.CapSafeHarborAt(cfg.NoId, epoch)
}

// stDepositCapSafeHarbor says why the priced deposit for epoch is the cap under the cap
// safe harbor: its signed entry is in force for epoch, the price has a cap, and the
// v2 source epoch's root is not committed in its window, inside the window or after a
// missed one. It is "" otherwise, and whenever that cannot be told now, which leaves
// the deposit to wait or block as before. head is the finalized head the attempt read,
// or 0 to read it.
func stDepositCapSafeHarbor(ctx context.Context, cfg *StConfig, chain StClient, epoch uint64, sourceEpoch uint64, head uint64, policy protocol.DepositPolicy) string {
	if policy.IsZeroPrice() || policy.EpochCapRaoPerOperator == 0 {
		return ""
	}
	// a v1 source epoch has a payout artifact, which the safe harbor does not cover
	if v1, err := stV1EpochAllowed(ctx, cfg, sourceEpoch); err != nil || v1 {
		return ""
	}
	_, v2, err := stLedgerV2Require()
	if err != nil {
		return ""
	}
	root, closed, err := stLedgerV2CommittedRoot(ctx, cfg, v2, chain, sourceEpoch, head)
	if err != nil || root != nil {
		return ""
	}
	entry, err := stCapSafeHarborEntry(ctx, cfg, epoch)
	if err != nil {
		glog.Errorf("[st]epoch %d deposit: the cap safe harbor's amendments: %s\n", epoch, stScrubEndpoints(err.Error()))
		return ""
	}
	if entry == nil {
		return ""
	}
	state := "is not committed in its root window yet"
	if closed {
		state = "missed its root window"
	}
	return fmt.Sprintf("epoch %d's root %s, and the cap safe harbor (settlement amendment v5, from epoch %d) makes a deposit of exactly the cap compliant", sourceEpoch, state, entry.FromEpoch)
}

// stCapSafeHarborSizing is the deposit under the cap safe harbor: exactly the cap in
// force, whatever the operator's tier, which is reported. A conviction that cannot be
// read now is retried, as for any priced deposit.
func stCapSafeHarborSizing(ctx context.Context, cfg *StConfig, client StClient, sizing *StDepositSizing, policy protocol.DepositPolicy, harbor string) (*StDepositSizing, *StPublishOutcome, error) {
	conviction, err := client.ConvictionBeforeEpoch(ctx, sizing.Epoch, cfg.NoId)
	if err != nil {
		return nil, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	tier, err := protocol.DepositTierAt(policy, conviction)
	if err != nil {
		return nil, nil, err
	}
	sizing.ConvictionRao, sizing.Tier = conviction, tier
	sizing.RequiredRao = new(big.Int).SetUint64(policy.EpochCapRaoPerOperator)
	sizing.CapSafeHarbor = harbor
	glog.Infof("[st]epoch %d deposit at the cap, %s rao: %s\n", sizing.Epoch, sizing.RequiredRao, harbor)
	return sizing, nil, nil
}
