package controller

// st_makeup.go — the automatic make-up of a pool's lost share (owner decision
// D5, option B, 2026-12-15; sn EPOCH-CLOSE-AUTONOMY.md A8). After the operator
// top-up upgrade of STSettlement2, a make-up is a buy, a transfer and a topUp,
// all from the deposit key, in minutes. Within the make-up policy's budget the
// server now does all three itself, with no go, and records and counts each
// one; everything else goes to the owner.
//
// What is owed, and only for faults the server sees in its own rows (the
// make-up policy's §1-§4):
//   - epoch e is a fault epoch when it has closed (its funding snapshot is
//     mirrored), the coordinator holds no deposit of the pool for it, and its
//     price in force was not zero: a deposit was owed and none landed, so the
//     validators gave the pool no weight;
//   - the loss is measured against C_ref, the observed capture of the newest
//     fully weighted epoch (a deposit landed) among the 8 before e:
//     part 2 = C_ref - C_e; no loss, no make-up. Both epochs are measured payout
//     by payout, each by the figures recorded for it (st_makeup_shares.go);
//   - part 1, the missed deposit, is the usage-priced deposit capped at the
//     epoch cap, or the cap when it cannot be sized (no source statement);
//   - the budget is one cap plus one C_ref per missed epoch, which the two parts
//     never exceed, and no make-up over 10,000 alpha is automatic.
//
// What it pays: at most one top-up in an epoch, for the oldest item not yet
// paid in full, of at most one epoch cap; a remainder pays in the next epochs
// the same way. Each top-up funds the epoch running when it lands (the pool's
// next unfunded epoch), so that epoch's providers receive it through its root.
//
// How it pays, in the running epoch t, once t's own deposit has concluded (the
// deposit always comes first and its USDC budget is shared):
//  1. the funder makes the alpha wallet hold the amount, converting USDC within
//     the epoch's budget and under the price guard, as st demand-fund does,
//     starting no later than 24 hours before t ends;
//  2. the alpha wallet transfers that stake to vault2's own coldkey on the
//     deposit hotkey (transferStake);
//  3. topUp(noId, t, amount) absorbs it into vault2's escrow and assigns it to
//     t; nothing is sent in t's last hour, and a top-up that misses its window
//     leaves the stake on vault2's coldkey for the next epoch's top-up.
//
// Every step is a durable transaction of the deposit key, so a run that stops
// resumes where it was, and each epoch's top-up is one exact transaction that
// is never sent twice. The transfer's amount ends in the target epoch's number
// (its last six digits), which makes each epoch's transfer its own operation.
//
// The owner keeps (an alert and the make-up kit): a fault the server cannot see
// (a lapsed approval, a validator release), no fully weighted epoch to measure
// against or one whose payouts don't show its share, an item over the hard cap,
// a tail that would leave the 8-epoch window, and epochs before
// stMakeupFirstEpoch.
// An item handed to the owner stays the owner's, owed what its record says until
// its epoch leaves the window.
//
// A top-up funds the operator's own pool. The capture the flag pool's share of the
// same epoch is recorded beside it (st_makeup_flag.go).
//
// The audit trail is st_demand_event, one kind per step with every input and
// transaction hash in its data, and the urnetwork_st_makeup_* series, on which
// warp's SnMakeup* rules alert for every top-up, every item the owner keeps and
// every record of the capture the flag pool's share.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/urfoundation/sn/demand"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	// The first epoch the automatic make-up covers. The top-up upgrade becomes
	// executable inside epoch 11 (2026-12-19), so epoch 12 is the first epoch to
	// start with it; make-ups of earlier epochs stay on the owner's Safe route.
	stMakeupFirstEpoch = 12
	// Items, and the epoch they are measured against, within this many epochs.
	stMakeupLookbackEpochs = 8
	// No make-up above this is automatic (the make-up policy's kit hard cap).
	stMakeupHardCapRao = 10_000 * 1_000_000_000
	// The last six digits of a top-up's transfer are its target epoch.
	stMakeupEpochModulus = 1_000_000
	// What is left of an item at or below this (0.01 alpha) counts as paid: the
	// transfers round to the thousandth of an alpha, and the chain refuses a
	// stake move this small anyway.
	stMakeupDustRao = 10_000_000
	// A top-up's funding starts no later than this before its epoch ends ...
	stMakeupFundLead = 24 * time.Hour
	// ... and nothing is sent in its epoch's last hour.
	stMakeupSendLead = time.Hour
	// One run's funding works for at most this long; the next run resumes it.
	stMakeupFundDeadline = 45 * time.Minute

	stMakeupTransferOperationPrefix = "makeup:transfer-stake:"
	stMakeupTopUpOperationPrefix    = "makeup:topup:"
)

// The verdict on one epoch.
const (
	// nothing is owed: a deposit landed, the price was zero, or the pool kept its share
	stMakeupNone = "none"
	// not closed yet, or its facts are unread
	stMakeupWait = "wait"
	// owed, and the owner's to pay
	stMakeupOwner = "owner"
	// owed within the budget, and paid automatically
	stMakeupAutomatic = "automatic"
	// owed within the budget, and paid in full
	stMakeupPaid = "paid"
)

// The audit events, in st_demand_event.
const (
	StMakeupEventStarted     = "makeup_started"
	StMakeupEventTransferred = "makeup_transferred"
	StMakeupEventToppedUp    = "makeup_topped_up"
	StMakeupEventNeedsOwner  = "makeup_needs_owner"
	StMakeupEventMissed      = "makeup_missed_window"
	// an epoch's payouts, counted for an item (st_makeup_shares.go)
	StMakeupEventCounted = "makeup_payouts_counted"
)

// topUp(uint256,uint256,uint256) of STSettlement2's top-up implementation.
var stMakeupTopUpSelector = crypto.Keccak256([]byte("topUp(uint256,uint256,uint256)"))[:4]

var stMakeupEventKinds = []string{StMakeupEventStarted, StMakeupEventTransferred, StMakeupEventToppedUp, StMakeupEventNeedsOwner, StMakeupEventMissed, StMakeupEventCounted, StMakeupEventFlagPoolUnfunded}

var (
	stMakeupTopUps = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_st_makeup_topups_total",
		Help: "Automatic make-up top-ups by outcome: topped_up, a top-up that landed (STSettlement2 topUp from the deposit key, after its transfer to vault2's coldkey); needs_owner, an owed item handed to the owner (over budget or outside the make-up policy's rules the server can check); missed_window, a top-up that could not land before its epoch's last hour and pays in the next; flag_pool_unfunded, an epoch whose capture the flag share is recorded, since a top-up funds the operator's own pool. Every topped_up, needs_owner and flag_pool_unfunded is alerted (warp SnMakeupToppedUp, SnMakeupNeedsOwner, SnMakeupFlagPoolUnfunded).",
	}, []string{"outcome"})
	stMakeupFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_st_makeup_failures_total",
		Help: "Automatic make-up runs that stopped on an error, by step (facts, fund, transfer, topup, journal), and items that wait for a read of their epochs' shares while the run goes on for the others (shares); each is logged at Error and the next run resumes from the durable transactions.",
	}, []string{"step"})
	stMakeupOwedRao = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_st_makeup_owed_rao",
		Help: "Alpha, in rao, this process's newest make-up plan says is still owed to the pool for past epochs, by verdict: automatic (the server pays it, one cap an epoch) and owner (the owner's, with the make-up kit). Readers take the process whose plan is newest (urnetwork_st_makeup_sample_timestamp_seconds).",
	}, []string{"verdict"})
	stMakeupSample = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_st_makeup_sample_timestamp_seconds",
		Help: "When this process last planned the automatic make-up. Each process serves its last plan's owed amounts, so readers take the newest.",
	})
)

func init() {
	prometheus.MustRegister(stMakeupTopUps, stMakeupFailures, stMakeupOwedRao, stMakeupSample)
	// every outcome and step from zero, so the first of each in a process is an
	// increase the alerts see
	for _, outcome := range []string{"topped_up", "needs_owner", "missed_window", "flag_pool_unfunded"} {
		stMakeupTopUps.WithLabelValues(outcome)
	}
	for _, step := range []string{"facts", "shares", "fund", "transfer", "topup", "journal"} {
		stMakeupFailures.WithLabelValues(step)
	}
}

// What the plan reads of one epoch.
type stMakeupEpochFacts struct {
	Epoch uint64
	// its funding snapshot is mirrored, so it has closed
	Closed bool
	// C_e: vault2's EmissionCaptured.observed for it
	ObservedRao *big.Int
	// the coordinator's deposit of the pool for it
	DepositedRao *big.Int
	// the price in force for it is known, and whether it was zero
	PriceKnown bool
	ZeroPrice  bool
	// the usage-priced deposit, at most the cap; nil when it cannot be sized
	// because its source epoch has no statement
	RequiredRao *big.Int
	// the coordinator's epoch deposit cap for it
	CapRao *big.Int
	// the pool's share under its terms; nil while they can't be read
	Shares *stMakeupShares
	// the flag pool's own observed capture; nil while its close is not mirrored
	FlagObservedRao *big.Int
}

// What the plan reads.
type stMakeupFacts struct {
	// the running epoch, which a top-up now funds
	Current uint64
	Epochs  map[uint64]*stMakeupEpochFacts
	// alpha topped up so far for each missed epoch
	PaidRao map[uint64]*big.Int
	// missed epochs already handed to the owner, and what the record of each says
	// is owed; none for an epoch handed over without an amount
	OwnerEpochs  map[uint64]bool
	OwnerOwedRao map[uint64]*big.Int
	// the counted payouts of the epochs whose items needed them
	Payouts map[uint64]*stMakeupPayouts
	// the capture-the-flag pool's first epoch; 0 while it is not registered
	FlagPoolEpoch uint64
	// the epoch cap in force for the running epoch: one top-up's limit
	CapNowRao *big.Int
}

// The plan's verdict on one missed epoch, with every input it used.
type stMakeupItem struct {
	Epoch          uint64
	Verdict        string
	Reason         string
	Part1Rao       *big.Int
	Part2Rao       *big.Int
	OwedRao        *big.Int
	PaidRao        *big.Int
	BudgetRao      *big.Int
	RefEpoch       uint64
	RefObservedRao *big.Int
	ObservedRao    *big.Int
	CapRao         *big.Int

	// From stMakeupSharesFirstEpoch on: RefObservedRao at Epoch's share, and the
	// payouts it was measured by
	ComparableRao *big.Int
	RefPayouts    *stMakeupPayouts
	Payouts       *stMakeupPayouts
	// the epochs whose payouts have to be counted first
	Uncounted []uint64
	// the item waits, or went to the owner, because terms or payouts are unread
	Unread bool
}

// RemainingRao is what is still owed of an automatic item.
func (self *stMakeupItem) RemainingRao() *big.Int {
	if self.OwedRao == nil {
		return big.NewInt(0)
	}
	remaining := new(big.Int).Sub(self.OwedRao, stMakeupZero(self.PaidRao))
	if remaining.Sign() < 0 {
		remaining.SetInt64(0)
	}
	return remaining
}

// The plan: a verdict on each epoch in the window, and the one top-up to send in
// the running epoch.
type stMakeupPlan struct {
	Items []*stMakeupItem
	// the item this epoch's top-up pays toward, and how much; nil for none
	Pay       *stMakeupItem
	AmountRao *big.Int
}

// withJournal adds what the journal knows by the running epoch current.
func (self *stMakeupFacts) withJournal(current uint64, journal *stMakeupJournal) {
	self.Current, self.PaidRao, self.OwnerEpochs, self.OwnerOwedRao, self.Payouts = current, journal.paid, journal.owner, journal.ownerOwed, journal.payouts
}

func stMakeupZero(value *big.Int) *big.Int {
	if value == nil {
		return big.NewInt(0)
	}
	return value
}

// The first epoch the plan judges.
func stMakeupFirst(current uint64) uint64 {
	first := uint64(stMakeupFirstEpoch)
	if current > stMakeupLookbackEpochs && current-stMakeupLookbackEpochs > first {
		first = current - stMakeupLookbackEpochs
	}
	return first
}

// stMakeupPlanFrom judges every epoch from stMakeupFirst(current) to the one
// before current, and picks this epoch's top-up: the oldest automatic item not
// paid in full, at most one epoch cap of it.
func stMakeupPlanFrom(facts *stMakeupFacts) *stMakeupPlan {
	plan := &stMakeupPlan{}
	for e := stMakeupFirst(facts.Current); e < facts.Current; e++ {
		item := stMakeupJudge(facts, e)
		plan.Items = append(plan.Items, item)
		if plan.Pay == nil && item.Verdict == stMakeupAutomatic && facts.CapNowRao != nil && facts.CapNowRao.Sign() > 0 {
			amount := item.RemainingRao()
			if amount.Cmp(facts.CapNowRao) > 0 {
				amount = new(big.Int).Set(facts.CapNowRao)
			}
			plan.Pay, plan.AmountRao = item, amount
		}
	}
	return plan
}

// reference is the newest fully weighted epoch before e, nil for none among the
// stMakeupLookbackEpochs before it.
func (self *stMakeupFacts) reference(e uint64) *stMakeupEpochFacts {
	for back := uint64(1); back <= stMakeupLookbackEpochs && back <= e; back++ {
		g := self.Epochs[e-back]
		if g != nil && g.Closed && g.DepositedRao != nil && g.DepositedRao.Sign() > 0 && g.ObservedRao != nil && g.ObservedRao.Sign() > 0 {
			return g
		}
	}
	return nil
}

// stMakeupJudge gives epoch e's verdict.
func stMakeupJudge(facts *stMakeupFacts, e uint64) *stMakeupItem {
	item := &stMakeupItem{Epoch: e, PaidRao: new(big.Int).Set(stMakeupZero(facts.PaidRao[e]))}
	// the last epoch still in the window: anything left of it is the owner's
	lastChance := facts.Current >= stMakeupLookbackEpochs && e <= facts.Current-stMakeupLookbackEpochs
	verdict := func(verdict string, format string, args ...any) *stMakeupItem {
		item.Verdict, item.Reason = verdict, fmt.Sprintf(format, args...)
		return item
	}
	if facts.OwnerEpochs[e] {
		// judged once, whatever this run can or can't read
		item.OwedRao = facts.OwnerOwedRao[e]
		return verdict(stMakeupOwner, "epoch %d was handed to the owner earlier", e)
	}
	f := facts.Epochs[e]
	if f == nil || !f.Closed || f.ObservedRao == nil || f.DepositedRao == nil || f.CapRao == nil {
		if lastChance {
			return verdict(stMakeupOwner, "epoch %d's facts were still unread when it left the %d-epoch window", e, stMakeupLookbackEpochs)
		}
		return verdict(stMakeupWait, "epoch %d has not closed, or its funding, deposit or cap is unread", e)
	}
	item.ObservedRao, item.CapRao = f.ObservedRao, f.CapRao
	if f.DepositedRao.Sign() > 0 {
		return verdict(stMakeupNone, "a deposit of %s rao landed for epoch %d", f.DepositedRao, e)
	}
	if !f.PriceKnown {
		if lastChance {
			return verdict(stMakeupOwner, "epoch %d's price was still unknown when it left the %d-epoch window", e, stMakeupLookbackEpochs)
		}
		return verdict(stMakeupWait, "epoch %d's price in force is not known yet", e)
	}
	if f.ZeroPrice {
		return verdict(stMakeupNone, "epoch %d was zero-priced: no deposit was owed", e)
	}
	ref := facts.reference(e)
	if ref == nil {
		return verdict(stMakeupOwner, "no fully weighted epoch among the %d before epoch %d to measure its loss against", stMakeupLookbackEpochs, e)
	}
	item.RefEpoch, item.RefObservedRao = ref.Epoch, ref.ObservedRao
	full, sharesVerdict, reason := facts.judgeShares(item, f, ref, lastChance)
	if sharesVerdict != "" {
		return verdict(sharesVerdict, "%s", reason)
	}
	item.Part2Rao = new(big.Int).Sub(full, f.ObservedRao)
	if item.Part2Rao.Sign() <= 0 {
		item.Part2Rao.SetInt64(0)
		return verdict(stMakeupNone, "epoch %d captured %s rao, no less than epoch %d's %s: the pool kept its share", e, f.ObservedRao, ref.Epoch, full)
	}
	item.Part1Rao = new(big.Int).Set(f.CapRao)
	if f.RequiredRao != nil && f.RequiredRao.Sign() >= 0 && f.RequiredRao.Cmp(f.CapRao) < 0 {
		item.Part1Rao.Set(f.RequiredRao)
	}
	item.OwedRao = new(big.Int).Add(item.Part1Rao, item.Part2Rao)
	item.BudgetRao = new(big.Int).Add(f.CapRao, full)
	switch {
	case item.OwedRao.Cmp(item.BudgetRao) > 0:
		return verdict(stMakeupOwner, "%s rao owed is over the budget of one cap and one C_ref, %s rao", item.OwedRao, item.BudgetRao)
	case item.OwedRao.Cmp(big.NewInt(stMakeupHardCapRao)) > 0:
		return verdict(stMakeupOwner, "%s rao owed is over the %d alpha automatic limit", item.OwedRao, stMakeupHardCapRao/1_000_000_000)
	case item.RemainingRao().Cmp(big.NewInt(stMakeupDustRao)) <= 0:
		return verdict(stMakeupPaid, "epoch %d's %s rao is paid", e, item.OwedRao)
	case lastChance:
		return verdict(stMakeupOwner, "%s rao of epoch %d's make-up is unpaid as it leaves the %d-epoch window", item.RemainingRao(), e, stMakeupLookbackEpochs)
	}
	return verdict(stMakeupAutomatic, "epoch %d: no deposit landed and the pool captured %s rao less than epoch %d", e, item.Part2Rao, ref.Epoch)
}

// stMakeupTransferAmount is the transfer of amount for a top-up in epoch t: the
// amount to the thousandth of an alpha below, with t in its last six digits.
func stMakeupTransferAmount(amount *big.Int, t uint64) *big.Int {
	if amount == nil || amount.Sign() <= 0 {
		return big.NewInt(0)
	}
	modulus := big.NewInt(stMakeupEpochModulus)
	rounded := new(big.Int).Sub(amount, new(big.Int).Mod(amount, modulus))
	return rounded.Add(rounded, big.NewInt(int64(t%stMakeupEpochModulus)))
}

func stMakeupTransferOperation(calldata []byte) string {
	return stMakeupTransferOperationPrefix + hex.EncodeToString(crypto.Keccak256(calldata))
}

func stMakeupTopUpOperation(calldata []byte) string {
	return stMakeupTopUpOperationPrefix + hex.EncodeToString(crypto.Keccak256(calldata))
}

// The largest transfer or top-up minimum the deposit key signs for a make-up.
func stMakeupAmountAdmitted(amount *big.Int) bool {
	return amount != nil && amount.Sign() > 0 && amount.Cmp(big.NewInt(stMakeupHardCapRao+stMakeupEpochModulus)) <= 0
}

// stMakeupIntentIdentity is what every make-up intent shares with the deposit
// key's other transactions: its signer, deployment and chain, and its own
// operation's logical key.
func (self *CoreStClient) stMakeupIntentIdentity(intent *model.StTransactionIntent, operation string) bool {
	logicalKey, err := stTransactionLogicalKey(self.cfg, operation)
	return err == nil && intent.LogicalKey == logicalKey &&
		strings.EqualFold(intent.FromAddress, crypto.PubkeyToAddress(self.cfg.DepositKey.PublicKey).Hex()) &&
		strings.EqualFold(intent.CalldataHash, crypto.Keccak256Hash(intent.Calldata).Hex()) &&
		intent.DeploymentKey == self.cfg.DeploymentKey() && intent.ChainId == self.cfg.ChainId &&
		strings.EqualFold(intent.GenesisHash, hexutil.Encode(self.cfg.GenesisHash[:])) &&
		intent.Profile == self.cfg.Profile && intent.DeploymentId == self.cfg.DeploymentId
}

// makeupTransferIntent reports whether intent is a make-up's transfer: the alpha
// wallet's stake on the deposit hotkey, on this subnet, to vault2's own coldkey
// and to no other, of a positive amount within the automatic limit, under the
// operation its bytes name. As for the funder's calls, demand.yml gates only a
// new intent; a retained one already holds a nonce of the deposit key, so its
// form admits it.
func (self *CoreStClient) makeupTransferIntent(intent *model.StTransactionIntent) bool {
	if intent == nil || self.cfg == nil || self.cfg.DepositKey == nil || self.cfg.Netuid == 0 || self.cfg.Netuid > 65535 {
		return false
	}
	destination, ok := stDemandTransferColdkey(self.cfg)
	if !ok || !strings.EqualFold(intent.ToAddress, stStakingPrecompileAddress.Hex()) || len(intent.Calldata) != 164 {
		return false
	}
	if intent.IntentId == (server.Id{}) {
		wallets, err := stDemandConfig()
		if err != nil || wallets == nil || stDemandBinding(self.cfg, wallets) != nil {
			return false
		}
	}
	amount := new(big.Int).SetBytes(intent.Calldata[132:164])
	if !stMakeupAmountAdmitted(amount) {
		return false
	}
	canonical, err := stPackTransferStake(destination, self.cfg.DepositHotkey, self.cfg.Netuid, amount)
	return err == nil && bytes.Equal(canonical, intent.Calldata) && self.stMakeupIntentIdentity(intent, stMakeupTransferOperation(intent.Calldata))
}

// makeupTopUpIntent reports whether intent is a make-up's topUp: STSettlement2's
// topUp of this pool, for an epoch, with a positive minimum within the automatic
// limit, under the operation its bytes name. topUp moves only stake vault2's own
// coldkey already holds, into the pool's next unfunded epoch.
func (self *CoreStClient) makeupTopUpIntent(intent *model.StTransactionIntent) bool {
	if intent == nil || self.cfg == nil || self.cfg.DepositKey == nil || self.cfg.SettlementV2 == (common.Address{}) || self.cfg.NoId == 0 {
		return false
	}
	if !strings.EqualFold(intent.ToAddress, self.cfg.SettlementV2.Hex()) || len(intent.Calldata) != 4+3*32 {
		return false
	}
	epoch := new(big.Int).SetBytes(intent.Calldata[36:68])
	minimum := new(big.Int).SetBytes(intent.Calldata[68:100])
	if !epoch.IsUint64() || !stMakeupAmountAdmitted(minimum) {
		return false
	}
	canonical := stLedgerV2TopUpAbi.PackTopUp(new(big.Int).SetUint64(self.cfg.NoId), epoch, minimum)
	return bytes.Equal(canonical, intent.Calldata) && self.stMakeupIntentIdentity(intent, stMakeupTopUpOperation(intent.Calldata))
}

// One run of the automatic make-up, apart from the client it reads and sends
// with.
type stMakeupRun struct {
	cfg *StConfig
	now func() time.Time
	// the plan's facts for the running epoch
	facts func(ctx context.Context, current uint64) (*stMakeupFacts, error)
	// an epoch's payouts, counted at the archive against its shares
	payouts func(ctx context.Context, epoch uint64, shares *stMakeupShares) (*stMakeupPayouts, error)
	// the make-up's journal
	events func(ctx context.Context, fromEpoch uint64) ([]*model.StDemandEvent, error)
	record func(ctx context.Context, epoch uint64, kind string, data map[string]any) error
	// the running epoch by chain time and when it ends
	running func(ctx context.Context) (epoch uint64, end time.Time, err error)
	// the epoch a top-up funds now; live false before the top-up upgrade, or for
	// another hotkey or signer than this deployment's
	target func(ctx context.Context) (epoch uint64, live bool, err error)
	// the epoch's own deposit has concluded
	depositConcluded func(ctx context.Context, epoch uint64) (bool, error)
	// vault2's coldkey's stake on the deposit hotkey
	vault2Stake func(ctx context.Context) (*big.Int, error)
	// the transaction of an operation, if it has finalized
	finalized func(ctx context.Context, operation string) (hash string, done bool, err error)
	// makes the alpha wallet hold at least need on the deposit hotkey
	fund func(ctx context.Context, need *big.Int, deadline time.Time) error
	// the durable transfer and topUp
	transfer func(ctx context.Context, amount *big.Int) (string, error)
	topUp    func(ctx context.Context, epoch uint64, minimum *big.Int) (string, error)
	// the calldata of each, for their operations
	transferCalldata func(amount *big.Int) ([]byte, error)
	topUpCalldata    func(epoch uint64, minimum *big.Int) []byte
}

// A started top-up: what an epoch's top-up was planned to pay, fixed once it
// starts.
type stMakeupStarted struct {
	MissedEpoch uint64
	Target      uint64
	AmountRao   *big.Int
	TransferRao *big.Int
	MinimumRao  *big.Int
}

func stMakeupEventUint(data map[string]any, key string) (uint64, bool) {
	value, ok := new(big.Int).SetString(fmt.Sprint(data[key]), 10)
	if !ok || value.Sign() < 0 || !value.IsUint64() {
		return 0, false
	}
	return value.Uint64(), true
}

func stMakeupEventRao(data map[string]any, key string) (*big.Int, bool) {
	value, ok := new(big.Int).SetString(fmt.Sprint(data[key]), 10)
	if !ok || value.Sign() < 0 {
		return nil, false
	}
	return value, true
}

// The journal's state: what is paid for each missed epoch, which epochs the
// owner keeps, and each target epoch's started, transferred, topped-up and
// missed records.
type stMakeupJournal struct {
	paid        map[uint64]*big.Int
	owner       map[uint64]bool
	ownerOwed   map[uint64]*big.Int
	started     map[uint64]*stMakeupStarted
	transferred map[uint64]bool
	toppedUp    map[uint64]bool
	missed      map[uint64]bool
	payouts     map[uint64]*stMakeupPayouts
	// the epochs whose flag pool share is recorded
	flagPool map[uint64]bool
}

func stMakeupReadJournal(events []*model.StDemandEvent) (*stMakeupJournal, error) {
	journal := &stMakeupJournal{paid: map[uint64]*big.Int{}, owner: map[uint64]bool{}, ownerOwed: map[uint64]*big.Int{}, started: map[uint64]*stMakeupStarted{}, transferred: map[uint64]bool{}, toppedUp: map[uint64]bool{}, missed: map[uint64]bool{}, payouts: map[uint64]*stMakeupPayouts{}, flagPool: map[uint64]bool{}}
	for _, event := range events {
		missed, missedOk := stMakeupEventUint(event.Data, "missed_epoch")
		switch event.Kind {
		case StMakeupEventNeedsOwner:
			if missedOk {
				journal.owner[missed] = true
				// none in the record of an epoch that could not be measured
				if owed, ok := stMakeupEventRao(event.Data, "owed_rao"); ok {
					journal.ownerOwed[missed] = owed
				}
			}
		case StMakeupEventStarted:
			amount, amountOk := stMakeupEventRao(event.Data, "amount_rao")
			transfer, transferOk := stMakeupEventRao(event.Data, "transfer_rao")
			minimum, minimumOk := stMakeupEventRao(event.Data, "minimum_rao")
			if !missedOk || !amountOk || !transferOk || !minimumOk {
				return nil, fmt.Errorf("st makeup: the started record of epoch %d does not parse", event.Epoch)
			}
			if journal.started[event.Epoch] == nil {
				journal.started[event.Epoch] = &stMakeupStarted{MissedEpoch: missed, Target: event.Epoch, AmountRao: amount, TransferRao: transfer, MinimumRao: minimum}
			}
		case StMakeupEventTransferred:
			journal.transferred[event.Epoch] = true
		case StMakeupEventToppedUp:
			amount, amountOk := stMakeupEventRao(event.Data, "minimum_rao")
			if !missedOk || !amountOk {
				return nil, fmt.Errorf("st makeup: the topped-up record of epoch %d does not parse", event.Epoch)
			}
			if !journal.toppedUp[event.Epoch] {
				journal.toppedUp[event.Epoch] = true
				paid := stMakeupZero(journal.paid[missed])
				journal.paid[missed] = new(big.Int).Add(paid, amount)
			}
		case StMakeupEventMissed:
			journal.missed[event.Epoch] = true
		case StMakeupEventCounted:
			count, ok := stMakeupPayoutsFromData(event.Data)
			if !ok {
				return nil, fmt.Errorf("st makeup: a payout count of epoch %d's item does not parse", event.Epoch)
			}
			journal.payouts[count.Epoch] = count
		case StMakeupEventFlagPoolUnfunded:
			journal.flagPool[event.Epoch] = true
		}
	}
	return journal, nil
}

func stMakeupRao(value *big.Int) string {
	if value == nil {
		return ""
	}
	return value.String()
}

func stMakeupItemData(item *stMakeupItem) map[string]any {
	data := map[string]any{
		"missed_epoch": fmt.Sprint(item.Epoch), "verdict": item.Verdict, "reason": item.Reason,
		"part1_rao": stMakeupRao(item.Part1Rao), "part2_rao": stMakeupRao(item.Part2Rao), "owed_rao": stMakeupRao(item.OwedRao),
		"paid_rao": stMakeupRao(item.PaidRao), "budget_rao": stMakeupRao(item.BudgetRao), "ref_epoch": fmt.Sprint(item.RefEpoch),
		"ref_observed_rao": stMakeupRao(item.RefObservedRao), "observed_rao": stMakeupRao(item.ObservedRao), "cap_rao": stMakeupRao(item.CapRao),
	}
	if item.RefPayouts != nil && item.Payouts != nil {
		// measured payout by payout
		data["comparable_rao"], data["ref_payouts"], data["payouts"] = stMakeupRao(item.ComparableRao), item.RefPayouts.data(item.Epoch), item.Payouts.data(item.Epoch)
	}
	return data
}

// run reads the facts, plans, hands new owner items to the owner, and takes
// this epoch's top-up as far as it can go now. It returns an error only for a
// step that should be retried soon; what waits for a later epoch is no error.
func (self *stMakeupRun) run(ctx context.Context) error {
	current, end, err := self.running(ctx)
	if err != nil {
		stMakeupFailures.WithLabelValues("facts").Inc()
		return fmt.Errorf("st makeup: the running epoch: %w", err)
	}
	events, err := self.events(ctx, stMakeupFirstEpoch)
	if err != nil {
		stMakeupFailures.WithLabelValues("journal").Inc()
		return fmt.Errorf("st makeup: the journal: %w", err)
	}
	journal, err := stMakeupReadJournal(events)
	if err != nil {
		stMakeupFailures.WithLabelValues("journal").Inc()
		return err
	}
	facts, err := self.facts(ctx, current)
	if err != nil {
		stMakeupFailures.WithLabelValues("facts").Inc()
		return fmt.Errorf("st makeup: facts: %w", err)
	}
	facts.withJournal(current, journal)
	plan := stMakeupPlanFrom(facts)
	if self.countPayouts(ctx, facts, plan) {
		plan = stMakeupPlanFrom(facts)
	}
	for _, item := range plan.Items {
		if item.Unread {
			stMakeupFailures.WithLabelValues("shares").Inc()
			glog.Errorf("[st]makeup epoch %d: %s\n", item.Epoch, item.Reason)
		}
	}

	owed := map[string]*big.Int{stMakeupAutomatic: big.NewInt(0), stMakeupOwner: big.NewInt(0)}
	for _, item := range plan.Items {
		switch item.Verdict {
		case stMakeupAutomatic:
			owed[stMakeupAutomatic].Add(owed[stMakeupAutomatic], item.RemainingRao())
		case stMakeupOwner:
			if item.OwedRao != nil {
				owed[stMakeupOwner].Add(owed[stMakeupOwner], item.RemainingRao())
			}
			if journal.owner[item.Epoch] {
				continue
			}
			// handed to the owner once, and kept there
			data := stMakeupItemData(item)
			data["kit"] = "the operator's make-up kit (make-up policy §6-§8): facts, plan, review, preflight and commands for this epoch"
			if err := self.record(ctx, item.Epoch, StMakeupEventNeedsOwner, data); err != nil {
				stMakeupFailures.WithLabelValues("journal").Inc()
				return fmt.Errorf("st makeup: record epoch %d for the owner: %w", item.Epoch, err)
			}
			journal.owner[item.Epoch] = true
			stMakeupTopUps.WithLabelValues("needs_owner").Inc()
			glog.Errorf("[st]makeup epoch %d NEEDS THE OWNER: %s (owed %s rao)\n", item.Epoch, item.Reason, stMakeupRao(item.OwedRao))
		}
	}
	for verdict, rao := range owed {
		value, _ := new(big.Float).SetInt(rao).Float64()
		stMakeupOwedRao.WithLabelValues(verdict).Set(value)
	}
	stMakeupSample.Set(float64(self.now().UnixMilli()) / 1000)
	self.recordFlagPool(ctx, facts, plan, journal)

	target, live, err := self.target(ctx)
	if err != nil {
		stMakeupFailures.WithLabelValues("facts").Inc()
		return fmt.Errorf("st makeup: the top-up target: %w", err)
	}
	// Before the top-up upgrade, or while the running epoch is closing, no
	// top-up is possible: nothing to do now.
	if !live || target != current || journal.toppedUp[current] {
		return nil
	}
	started := journal.started[current]
	if started == nil {
		if plan.Pay == nil {
			return nil
		}
		if self.now().After(end.Add(-stMakeupFundLead)) {
			return nil
		}
		concluded, err := self.depositConcluded(ctx, current)
		if err != nil || !concluded {
			return err
		}
		stranded, err := self.vault2Stake(ctx)
		if err != nil {
			stMakeupFailures.WithLabelValues("facts").Inc()
			return fmt.Errorf("st makeup: vault2's stake on the deposit hotkey: %w", err)
		}
		// stake an earlier top-up left on vault2's coldkey counts toward this one
		rest := new(big.Int).Sub(plan.AmountRao, stranded)
		if rest.Cmp(big.NewInt(stMakeupDustRao)) <= 0 {
			rest.SetInt64(0)
		}
		started = &stMakeupStarted{MissedEpoch: plan.Pay.Epoch, Target: current, AmountRao: new(big.Int).Set(plan.AmountRao), TransferRao: stMakeupTransferAmount(rest, current)}
		started.MinimumRao = new(big.Int).Add(stranded, started.TransferRao)
		if !stMakeupAmountAdmitted(started.MinimumRao) {
			return fmt.Errorf("st makeup: epoch %d's top-up of %s rao is outside the automatic limit", current, started.MinimumRao)
		}
		data := stMakeupItemData(plan.Pay)
		data["target_epoch"], data["amount_rao"], data["stranded_rao"], data["transfer_rao"], data["minimum_rao"] = fmt.Sprint(current), started.AmountRao.String(), stranded.String(), started.TransferRao.String(), started.MinimumRao.String()
		if err := self.record(ctx, current, StMakeupEventStarted, data); err != nil {
			stMakeupFailures.WithLabelValues("journal").Inc()
			return fmt.Errorf("st makeup: record epoch %d's top-up: %w", current, err)
		}
		glog.Infof("[st]makeup epoch %d top-up started for missed epoch %d: %s rao (transfer %s, minimum %s)\n", current, started.MissedEpoch, started.AmountRao, started.TransferRao, started.MinimumRao)
	}
	if self.now().After(end.Add(-stMakeupSendLead)) {
		if !journal.missed[current] {
			if err := self.record(ctx, current, StMakeupEventMissed, map[string]any{"missed_epoch": fmt.Sprint(started.MissedEpoch), "target_epoch": fmt.Sprint(current), "minimum_rao": started.MinimumRao.String()}); err != nil {
				stMakeupFailures.WithLabelValues("journal").Inc()
				return err
			}
			stMakeupTopUps.WithLabelValues("missed_window").Inc()
			glog.Errorf("[st]makeup epoch %d top-up for missed epoch %d did not land before the epoch's last hour; what reached vault2's coldkey pays with the next top-up\n", current, started.MissedEpoch)
		}
		return nil
	}
	return self.send(ctx, started, end, journal)
}

// send takes a started top-up through its fund, transfer and topUp. Each step
// that has finalized is not taken again.
func (self *stMakeupRun) send(ctx context.Context, started *stMakeupStarted, end time.Time, journal *stMakeupJournal) error {
	topUpCalldata := self.topUpCalldata(started.Target, started.MinimumRao)
	if hash, done, err := self.finalized(ctx, stMakeupTopUpOperation(topUpCalldata)); err != nil {
		stMakeupFailures.WithLabelValues("topup").Inc()
		return err
	} else if done {
		return self.toppedUp(ctx, started, hash)
	}
	if started.TransferRao.Sign() > 0 {
		calldata, err := self.transferCalldata(started.TransferRao)
		if err != nil {
			stMakeupFailures.WithLabelValues("transfer").Inc()
			return err
		}
		hash, done, err := self.finalized(ctx, stMakeupTransferOperation(calldata))
		if err != nil {
			stMakeupFailures.WithLabelValues("transfer").Inc()
			return err
		}
		if !done {
			deadline := self.now().Add(stMakeupFundDeadline)
			if last := end.Add(-stMakeupSendLead); last.Before(deadline) {
				deadline = last
			}
			if err := self.fund(ctx, started.TransferRao, deadline); err != nil {
				stMakeupFailures.WithLabelValues("fund").Inc()
				return fmt.Errorf("st makeup: fund epoch %d's top-up: %w", started.Target, err)
			}
			if hash, err = self.transfer(ctx, started.TransferRao); err != nil || hash == "" {
				stMakeupFailures.WithLabelValues("transfer").Inc()
				return fmt.Errorf("st makeup: transfer epoch %d's top-up: %w", started.Target, errors.Join(err, errors.New("no transaction")))
			}
		}
		if !journal.transferred[started.Target] {
			if err := self.record(ctx, started.Target, StMakeupEventTransferred, map[string]any{"missed_epoch": fmt.Sprint(started.MissedEpoch), "target_epoch": fmt.Sprint(started.Target), "transfer_rao": started.TransferRao.String(), "tx": hash}); err != nil {
				stMakeupFailures.WithLabelValues("journal").Inc()
				return err
			}
			journal.transferred[started.Target] = true
		}
	}
	hash, err := self.topUp(ctx, started.Target, started.MinimumRao)
	if err != nil || hash == "" {
		stMakeupFailures.WithLabelValues("topup").Inc()
		return fmt.Errorf("st makeup: top up epoch %d: %w", started.Target, errors.Join(err, errors.New("no transaction")))
	}
	return self.toppedUp(ctx, started, hash)
}

func (self *stMakeupRun) toppedUp(ctx context.Context, started *stMakeupStarted, hash string) error {
	if err := self.record(ctx, started.Target, StMakeupEventToppedUp, map[string]any{"missed_epoch": fmt.Sprint(started.MissedEpoch), "target_epoch": fmt.Sprint(started.Target), "minimum_rao": started.MinimumRao.String(), "tx": hash}); err != nil {
		stMakeupFailures.WithLabelValues("journal").Inc()
		return err
	}
	stMakeupTopUps.WithLabelValues("topped_up").Inc()
	glog.Errorf("[st]makeup epoch %d TOPPED UP %s rao for missed epoch %d in tx %s\n", started.Target, started.MinimumRao, started.MissedEpoch, hash)
	return nil
}

// ---------------------------------------------------------------------------
// The run on this process's settlement
// ---------------------------------------------------------------------------

// StMakeup runs the automatic make-up once on the configured settlement. It
// needs the chain client and demand.yml; without them it does nothing.
func StMakeup(ctx context.Context, state *StEpochState) error {
	cfg, client, err := stRequire()
	if err != nil || cfg == nil || !cfg.Enabled {
		return nil
	}
	core, ok := client.(*CoreStClient)
	if !ok || core == nil || core.coordinator == nil || cfg.SettlementV2 == (common.Address{}) || cfg.VaultV2 == (common.Address{}) || cfg.DepositKey == nil || cfg.NoId == 0 {
		return nil
	}
	wallets, err := stDemandConfig()
	if err != nil {
		return stDemandScrubbed(err)
	}
	if wallets == nil {
		return nil
	}
	run, err := core.makeupRun(state)
	if err != nil {
		return stDemandScrubbed(err)
	}
	return stDemandScrubbed(run.run(ctx))
}

// makeupRun is the run on this client.
func (self *CoreStClient) makeupRun(state *StEpochState) (*stMakeupRun, error) {
	cfg := self.cfg
	transfer, err := self.demandTransfer(io.Discard)
	if err != nil {
		return nil, err
	}
	funder, err := self.demandFunder()
	if err != nil {
		return nil, err
	}
	if funder == nil {
		return nil, fmt.Errorf("st: the vault has no %s", demand.ResourceName)
	}
	deploymentKey := cfg.DeploymentKey()
	return &stMakeupRun{
		cfg: cfg,
		now: server.NowUtc,
		facts: func(ctx context.Context, current uint64) (*stMakeupFacts, error) {
			return self.makeupFacts(ctx, state, current)
		},
		payouts: self.makeupPayouts,
		events: func(ctx context.Context, fromEpoch uint64) (events []*model.StDemandEvent, err error) {
			defer stMakeupRecover("journal read", &err)
			return model.GetStDemandEventsOfKinds(ctx, deploymentKey, stMakeupEventKinds, fromEpoch), nil
		},
		record: func(ctx context.Context, epoch uint64, kind string, data map[string]any) (err error) {
			defer stMakeupRecover("journal write", &err)
			model.AddStDemandEvent(ctx, deploymentKey, server.NowUtc(), epoch, kind, data)
			return nil
		},
		running: func(ctx context.Context) (uint64, time.Time, error) {
			current := max(state.Epoch, state.PendingEpoch)
			endBlock := state.EpochStartBlock + (current-state.Epoch+1)*state.TEpochBlocks
			return current, StEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, endBlock), nil
		},
		target: self.makeupTarget,
		depositConcluded: func(ctx context.Context, epoch uint64) (concluded bool, err error) {
			defer stMakeupRecover("deposit rows", &err)
			for _, publish := range model.GetStPublishes(ctx, deploymentKey, epoch) {
				if publish.Kind == model.StPublishKindDeposit && (publish.Status == model.StPublishStatusConfirmed || publish.Status == model.StPublishStatusSkipped || publish.Status == model.StPublishStatusRefused) {
					return true, nil
				}
			}
			return false, nil
		},
		vault2Stake: func(ctx context.Context) (*big.Int, error) {
			coldkey, err := transfer.vault2Coldkey(ctx)
			if err != nil {
				return nil, err
			}
			if expected, ok := stDemandTransferColdkey(cfg); !ok || coldkey != expected {
				return nil, errors.New("vault2's selfColdkey() is not its own mirror")
			}
			return transfer.stakeOf(ctx, coldkey)
		},
		finalized: func(ctx context.Context, operation string) (string, bool, error) {
			logicalKey, err := stTransactionLogicalKey(cfg, operation)
			if err != nil {
				return "", false, err
			}
			prior, err := stDemandPriorIntent(ctx, logicalKey)
			if err != nil || prior == nil || prior.Status != model.StTxFinalized {
				return "", false, err
			}
			return stDemandTxText(prior), true, nil
		},
		fund: func(ctx context.Context, need *big.Int, deadline time.Time) error {
			fundRun := self.demandFundRun(funder, io.Discard)
			return fundRun.fund(ctx, need, max(time.Duration(0), deadline.Sub(server.NowUtc())))
		},
		transfer: func(ctx context.Context, amount *big.Int) (string, error) {
			return transfer.sendMakeup(ctx, amount)
		},
		topUp: func(ctx context.Context, epoch uint64, minimum *big.Int) (string, error) {
			return transfer.sendMakeupTopUp(ctx, epoch, minimum)
		},
		transferCalldata: func(amount *big.Int) ([]byte, error) {
			destination, ok := stDemandTransferColdkey(cfg)
			if !ok {
				return nil, errors.New("st: settlement vault2 is not configured")
			}
			return stPackTransferStake(destination, cfg.DepositHotkey, cfg.Netuid, amount)
		},
		topUpCalldata: func(epoch uint64, minimum *big.Int) []byte {
			return stLedgerV2TopUpAbi.PackTopUp(new(big.Int).SetUint64(cfg.NoId), new(big.Int).SetUint64(epoch), minimum)
		},
	}, nil
}

// makeupTarget is the epoch a top-up funds now, from STSettlement2's
// topUpTarget(noId); live false before the top-up upgrade (the phase C
// implementation has no topUpTarget, so its read reverts), or for another
// hotkey or signer than this deployment's. A read that fails otherwise (no
// node answers, or the answer does not decode) is an error, which the run
// counts, rather than a make-up that is silently never live.
func (self *CoreStClient) makeupTarget(ctx context.Context) (uint64, bool, error) {
	cfg := self.cfg
	out, err := stViewAt(self, ctx, cfg.SettlementV2, stLedgerV2TopUpAbi.PackTopUpTarget(new(big.Int).SetUint64(cfg.NoId)), stLedgerV2TopUpAbi.UnpackTopUpTarget)
	if err != nil {
		if stMakeupReverted(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("STSettlement2 topUpTarget(%d): %w", cfg.NoId, err)
	}
	if out.Epoch == nil || !out.Epoch.IsUint64() || cfg.DepositKey == nil || out.Hotkey != cfg.DepositHotkey || out.Signer != crypto.PubkeyToAddress(cfg.DepositKey.PublicKey) {
		return 0, false, nil
	}
	return out.Epoch.Uint64(), true, nil
}

// stMakeupReverted reports a call the node executed and that reverted: its
// JSON-RPC error carries revert data, hex (Subtensor's nodes answer a revert
// with code -32603 and data "0x"), or names a revert. A node's refusal of the
// request, whatever data it carries, is no revert.
func stMakeupReverted(err error) bool {
	if err == nil {
		return false
	}
	var dataErr rpc.DataError
	if errors.As(err, &dataErr) {
		if data, ok := dataErr.ErrorData().(string); ok {
			if _, decodeErr := hexutil.Decode(data); decodeErr == nil {
				return true
			}
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "revert")
}

// sendMakeup transfers exactly amount of the alpha wallet's stake to vault2's
// coldkey under the make-up's own operation, checked as demand-transfer-stake
// checks its transfer, before and again inside the durable send.
func (self *stDemandTransfer) sendMakeup(ctx context.Context, amount *big.Int) (string, error) {
	plan, err := self.check(ctx, amount)
	if err != nil {
		return "", err
	}
	operation := stMakeupTransferOperation(plan.calldata)
	return self.sender.SendPrepared(ctx, func(ctx context.Context) (string, common.Address, []byte, error) {
		again, err := self.check(ctx, amount)
		if err != nil {
			return "", common.Address{}, nil, err
		}
		if !bytes.Equal(again.calldata, plan.calldata) {
			return "", common.Address{}, nil, errors.New("st: the make-up transfer changed since it was planned; nothing is sent")
		}
		return operation, stStakingPrecompileAddress, again.calldata, nil
	})
}

// sendMakeupTopUp sends STSettlement2's topUp of this pool for epoch with the
// minimum, through the durable sender, after its eth_call from the deposit key
// at the head succeeds: the epoch is the pool's next unfunded one, the operator
// active and vault2's coldkey holds at least the minimum on the deposit hotkey.
func (self *stDemandTransfer) sendMakeupTopUp(ctx context.Context, epoch uint64, minimum *big.Int) (string, error) {
	cfg := self.cfg
	if cfg == nil || cfg.SettlementV2 == (common.Address{}) || cfg.NoId == 0 || !stMakeupAmountAdmitted(minimum) {
		return "", errors.New("st: a make-up topUp needs STSettlement2, the pool and a minimum within the automatic limit; nothing is sent")
	}
	calldata := stLedgerV2TopUpAbi.PackTopUp(new(big.Int).SetUint64(cfg.NoId), new(big.Int).SetUint64(epoch), minimum)
	return self.sender.SendPrepared(ctx, func(ctx context.Context) (string, common.Address, []byte, error) {
		if _, err := self.evm.Call(ctx, cfg.SettlementV2, calldata); err != nil {
			return "", common.Address{}, nil, fmt.Errorf("st: topUp's eth_call from the deposit key fails: %w; nothing is sent", err)
		}
		return stMakeupTopUpOperation(calldata), cfg.SettlementV2, calldata, nil
	})
}

// makeupFacts reads the plan's facts: each epoch's funding snapshot, deposit,
// price, sizing, cap and share from 8 epochs before the first judged one, the
// capture-the-flag pool's first epoch and the running epoch's cap.
func (self *CoreStClient) makeupFacts(ctx context.Context, state *StEpochState, current uint64) (facts *stMakeupFacts, err error) {
	defer stMakeupRecover("facts", &err)
	cfg := self.cfg
	facts = &stMakeupFacts{Current: current, Epochs: map[uint64]*stMakeupEpochFacts{}}
	first := stMakeupFirst(current)
	if current <= first {
		// no epoch to judge yet (before epoch 13 runs): nothing to read
		return facts, nil
	}
	from := uint64(1)
	if first > stMakeupLookbackEpochs {
		from = first - stMakeupLookbackEpochs
	}
	capAt := func(epoch uint64) (*big.Int, error) {
		policy, err := stViewAt(self, ctx, cfg.ContractAddress, self.coordinator.PackPolicyAt(new(big.Int).SetUint64(epoch)), self.coordinator.UnpackPolicyAt)
		if err != nil {
			return nil, err
		}
		return policy.EpochDepositCapRao, nil
	}
	if facts.CapNowRao, err = capAt(current); err != nil {
		return nil, fmt.Errorf("policyAt(%d): %w", current, err)
	}
	if firstEpoch, registered, err := stCtfPool(ctx, cfg, self); err != nil {
		return nil, fmt.Errorf("the capture-the-flag pool: %w", err)
	} else if registered {
		facts.FlagPoolEpoch = firstEpoch
	}
	for epoch := from; epoch < current; epoch++ {
		f := &stMakeupEpochFacts{Epoch: epoch}
		facts.Epochs[epoch] = f
		funding := model.GetStLedgerV2Funding(ctx, cfg.DeploymentKey(), cfg.NoId, epoch)
		if funding == nil {
			continue
		}
		f.Closed, f.ObservedRao = true, funding.Observed.ToBig()
		if f.Shares, err = self.makeupShares(ctx, epoch, facts.FlagPoolEpoch); err != nil {
			// only an item that needs them waits (judgeShares)
			glog.Infof("[st]makeup the pool's share in epoch %d is unread: %s\n", epoch, stDemandScrubbed(err))
			f.Shares = nil
		}
		if facts.FlagPoolEpoch != 0 && facts.FlagPoolEpoch <= epoch {
			f.FlagObservedRao = stMakeupFlagObserved(ctx, cfg, epoch)
		}
		if f.DepositedRao, err = self.EpochDeposit(ctx, epoch, cfg.NoId); err != nil {
			f.DepositedRao = nil
			continue
		}
		if f.CapRao, err = capAt(epoch); err != nil {
			f.CapRao = nil
			continue
		}
		if epoch < first || f.DepositedRao.Sign() > 0 {
			// a reference epoch, or one with a deposit: no price is needed
			f.PriceKnown = true
			continue
		}
		sizing, failed, err := stEpochDepositSizing(ctx, cfg, self, state, epoch)
		switch {
		case err != nil:
		case failed != nil && StDepositBlocked(failed):
			// no source statement: priced, and sized at the cap
			f.PriceKnown = true
		case failed != nil:
		case sizing != nil:
			f.PriceKnown, f.ZeroPrice, f.RequiredRao = true, sizing.ZeroPrice, sizing.RequiredRao
		}
	}
	return facts, nil
}

func stMakeupRecover(what string, err *error) {
	if recovered := recover(); recovered != nil {
		*err = fmt.Errorf("st makeup: %s: %v", what, recovered)
	}
}
