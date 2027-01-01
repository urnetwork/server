package controller

// st_makeup_flag.go — the capture the flag pool beside the automatic make-up
// (st_makeup.go). STSettlement2's topUp funds an operator's own pool, so for an
// epoch without a deposit the run records what the flag pool's share comes to,
// once: in the journal, at Error in the log, and as the outcome
// flag_pool_unfunded, which is alerted.
//
// The share is measured as the pool's own is, by the flag share of every payout,
// with the payouts already counted for the pool's part (st_makeup_shares.go): from
// the flag pool's capture in the reference epoch while both epochs have the same
// shares, and otherwise from the pool's. What it captured in the epoch comes off. While
// that can't be read the record waits, but only through the next epoch: from then
// on it is made without an amount, since an early message is worth more than an
// exact one. Nothing here holds up or changes a top-up.

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/urfoundation/sn/ctf"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
)

// the flag pool's share of an epoch without a deposit, recorded under it once
const StMakeupEventFlagPoolUnfunded = "makeup_flag_pool_unfunded"

// errStMakeupFlagUnknown is a share no later run can measure either.
var errStMakeupFlagUnknown = errors.New("the flag pool's share can't be measured")

// The flag pool's share of an epoch: what it is due less what it captured.
type stMakeupFlagShare struct {
	RefEpoch    uint64
	DueRao      *big.Int
	CapturedRao *big.Int
	RestRao     *big.Int
}

// recordFlagPool records the flag pool's share of every epoch of the window
// without a deposit that has no record yet.
func (self *stMakeupRun) recordFlagPool(ctx context.Context, facts *stMakeupFacts, plan *stMakeupPlan, journal *stMakeupJournal) {
	if facts.FlagPoolEpoch == 0 {
		return
	}
	// the epochs whose own item already counted a failure
	unread := map[uint64]bool{}
	for _, item := range plan.Items {
		unread[item.Epoch] = item.Unread
	}
	for e := max(stMakeupFirst(facts.Current), facts.FlagPoolEpoch); e < facts.Current; e++ {
		f := facts.Epochs[e]
		if journal.flagPool[e] || f == nil || !f.unfunded() || f.Shares != nil && f.Shares.Flag.Sign() == 0 {
			continue
		}
		share, err := facts.flagPoolShare(f)
		if err != nil && !errors.Is(err, errStMakeupFlagUnknown) && facts.Current <= e+1 {
			if !unread[e] {
				stMakeupFailures.WithLabelValues("shares").Inc()
			}
			glog.Errorf("[st]makeup epoch %d: the flag pool's share waits: %s\n", e, stDemandScrubbed(err))
			continue
		}
		if err == nil && share.RestRao.Cmp(big.NewInt(stMakeupDustRao)) <= 0 {
			continue
		}
		data := map[string]any{"missed_epoch": fmt.Sprint(e), "rest_rao": "", "reason": "a top-up funds the operator's own pool"}
		if err != nil {
			data["unmeasured"] = stDemandScrubbed(err).Error()
		} else {
			data["rest_rao"], data["due_rao"], data["captured_rao"], data["ref_epoch"] = share.RestRao.String(), share.DueRao.String(), share.CapturedRao.String(), fmt.Sprint(share.RefEpoch)
		}
		if err := self.record(ctx, e, StMakeupEventFlagPoolUnfunded, data); err != nil {
			// told by the next run, once it is recorded
			stMakeupFailures.WithLabelValues("journal").Inc()
			glog.Errorf("[st]makeup epoch %d: the flag pool's share is not recorded: %s\n", e, stDemandScrubbed(err))
			continue
		}
		journal.flagPool[e] = true
		stMakeupTopUps.WithLabelValues("flag_pool_unfunded").Inc()
		glog.Errorf("[st]makeup epoch %d FLAG POOL UNFUNDED: its share is recorded, %q rao\n", e, data["rest_rao"])
	}
}

// flagPoolShare measures the flag pool's share of an epoch without a deposit.
func (self *stMakeupFacts) flagPoolShare(f *stMakeupEpochFacts) (*stMakeupFlagShare, error) {
	ref := self.reference(f.Epoch)
	if ref == nil {
		return nil, fmt.Errorf("%w: no fully weighted epoch among the %d before", errStMakeupFlagUnknown, stMakeupLookbackEpochs)
	}
	if f.Shares == nil || ref.Shares == nil {
		return nil, fmt.Errorf("the terms in force for epoch %d or its reference epoch %d are unread", f.Epoch, ref.Epoch)
	}
	if f.FlagObservedRao == nil {
		return nil, fmt.Errorf("the flag pool's own capture in epoch %d is not mirrored", f.Epoch)
	}
	refCount, count := self.Payouts[ref.Epoch], self.Payouts[f.Epoch]
	if refCount == nil || count == nil || refCount.Shares != ref.Shares.String() || count.Shares != f.Shares.String() {
		return nil, fmt.Errorf("the payouts of epochs %d and %d are not counted", ref.Epoch, f.Epoch)
	}
	observed, held := ref.ObservedRao, refCount.Held(ref.Shares)
	same := f.Shares.equal(ref.Shares) && self.FlagPoolEpoch <= ref.Epoch
	if same {
		observed, held = ref.FlagObservedRao, refCount.FlagHeld(ref.Shares)
	}
	switch {
	case observed == nil:
		return nil, fmt.Errorf("the flag pool's own capture in epoch %d is not mirrored", ref.Epoch)
	case !same && !refCount.shows() || held.Sign() <= 0:
		return nil, fmt.Errorf("%w: epoch %d's payouts don't show the pool's share", errStMakeupFlagUnknown, ref.Epoch)
	case count.hidden():
		return nil, fmt.Errorf("%w: no payout of epoch %d records the providers' incentive", errStMakeupFlagUnknown, f.Epoch)
	}
	value := new(big.Rat).SetInt(observed)
	value.Mul(value, count.FlagDue(f.Shares)).Quo(value, held)
	due := new(big.Int).Quo(value.Num(), value.Denom())
	return &stMakeupFlagShare{RefEpoch: ref.Epoch, DueRao: due, CapturedRao: f.FlagObservedRao, RestRao: new(big.Int).Sub(due, f.FlagObservedRao)}, nil
}

// unfunded is an epoch that closed at a price, with no deposit.
func (self *stMakeupEpochFacts) unfunded() bool {
	return self.Closed && self.DepositedRao != nil && self.DepositedRao.Sign() == 0 && self.PriceKnown && !self.ZeroPrice
}

// stMakeupFlagObserved is what the flag pool captured in an epoch, nil while its
// close is not mirrored.
func stMakeupFlagObserved(ctx context.Context, cfg *StConfig, epoch uint64) *big.Int {
	funding := model.GetStLedgerV2Funding(ctx, cfg.DeploymentKey(), ctf.PoolID(cfg.NoId), epoch)
	if funding == nil {
		return nil
	}
	return funding.Observed.ToBig()
}
