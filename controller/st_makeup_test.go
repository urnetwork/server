package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfoundation/sn/ss58"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func stMakeupTestAlpha(alpha int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(alpha), big.NewInt(1_000_000_000))
}

// A weighted epoch: its deposit landed and it captured observed alpha.
func stMakeupTestWeighted(epoch uint64, observed int64) *stMakeupEpochFacts {
	return &stMakeupEpochFacts{Epoch: epoch, Closed: true, ObservedRao: stMakeupTestAlpha(observed), DepositedRao: stMakeupTestAlpha(3_000), PriceKnown: true, CapRao: stMakeupTestAlpha(3_000), Shares: stMakeupTestShares(nil, false)}
}

// A fault epoch: priced, no deposit landed, and it captured observed alpha.
func stMakeupTestFault(epoch uint64, observed int64) *stMakeupEpochFacts {
	return &stMakeupEpochFacts{Epoch: epoch, Closed: true, ObservedRao: stMakeupTestAlpha(observed), DepositedRao: big.NewInt(0), PriceKnown: true, RequiredRao: stMakeupTestAlpha(3_000), CapRao: stMakeupTestAlpha(3_000), Shares: stMakeupTestShares(nil, false)}
}

// A zero-priced epoch: no deposit was owed, so none landed, and it is no
// reference for another epoch's loss.
func stMakeupTestZeroPriced(epoch uint64) *stMakeupEpochFacts {
	f := stMakeupTestFault(epoch, 0)
	f.ZeroPrice = true
	return f
}

// Epochs 4 to current-1 weighted at 1,468 alpha (the observed capture of epoch
// 8's reference on mainnet, rounded), with the cap at 3,000 alpha.
func stMakeupTestFacts(current uint64, faults map[uint64]*stMakeupEpochFacts) *stMakeupFacts {
	facts := &stMakeupFacts{Current: current, Epochs: map[uint64]*stMakeupEpochFacts{}, PaidRao: map[uint64]*big.Int{}, OwnerEpochs: map[uint64]bool{}, CapNowRao: stMakeupTestAlpha(3_000)}
	for epoch := uint64(4); epoch < current; epoch++ {
		facts.Epochs[epoch] = stMakeupTestWeighted(epoch, 1_468)
	}
	for epoch, f := range faults {
		facts.Epochs[epoch] = f
	}
	facts.Payouts = stMakeupTestPayoutsOf(facts.Epochs)
	return facts
}

// stMakeupTestPayoutsOf is a count of 100 payouts for every epoch: beside fleets
// where a deposit landed, and fleets only where none did.
func stMakeupTestPayoutsOf(epochs map[uint64]*stMakeupEpochFacts) map[uint64]*stMakeupPayouts {
	counts := map[uint64]*stMakeupPayouts{}
	for epoch, f := range epochs {
		count := stMakeupPayouts{PoolFleets: 100}
		if f.DepositedRao == nil || f.DepositedRao.Sign() == 0 {
			count = stMakeupPayouts{FleetsOnly: 100}
		}
		if f.Shares != nil {
			counts[epoch] = stMakeupTestCount(epoch, f.Shares, count)
		}
	}
	return counts
}

// stMakeupTestCount is a count under an epoch's shares. Where it names no recorded
// figure, stMakeupTestRecordedA is every payout's.
func stMakeupTestCount(epoch uint64, shares *stMakeupShares, count stMakeupPayouts) *stMakeupPayouts {
	count.Epoch, count.Shares = epoch, shares.String()
	if count.PoolFleetsPpm+count.PoolOnlyPpm+count.FleetsOnlyPpm+count.NeitherPpm == 0 {
		count.PoolFleetsPpm, count.PoolOnlyPpm, count.FleetsOnlyPpm, count.NeitherPpm = count.PoolFleets*stMakeupTestRecordedA, count.PoolOnly*stMakeupTestRecordedA, count.FleetsOnly*stMakeupTestRecordedA, count.Neither*stMakeupTestRecordedA
	}
	return &count
}

func stMakeupTestItem(t testing.TB, plan *stMakeupPlan, epoch uint64) *stMakeupItem {
	t.Helper()
	for _, item := range plan.Items {
		if item.Epoch == epoch {
			return item
		}
	}
	t.Fatalf("no item for epoch %d in %+v", epoch, plan.Items)
	return nil
}

// The make-up policy's rules on one fault epoch: no deposit landed for epoch 15
// although it was priced, and the pool captured 750 alpha against epoch 14's
// 1,468. Part 1 is the missed deposit, the cap; part 2 the lost share, 718
// alpha; within the budget of one cap and one C_ref. It pays one cap in the
// first epoch it can and the rest in the next, then nothing more.
func TestStMakeupPlanPaysAFaultEpochWithinTheBudget(t *testing.T) {
	facts := stMakeupTestFacts(17, map[uint64]*stMakeupEpochFacts{15: stMakeupTestFault(15, 750)})
	plan := stMakeupPlanFrom(facts)
	item := stMakeupTestItem(t, plan, 15)
	if item.Verdict != stMakeupAutomatic || item.RefEpoch != 14 || item.Part1Rao.Cmp(stMakeupTestAlpha(3_000)) != 0 || item.Part2Rao.Cmp(stMakeupTestAlpha(718)) != 0 ||
		item.OwedRao.Cmp(stMakeupTestAlpha(3_718)) != 0 || item.BudgetRao.Cmp(stMakeupTestAlpha(4_468)) != 0 {
		t.Fatalf("%+v", item)
	}
	if plan.Pay != item || plan.AmountRao.Cmp(stMakeupTestAlpha(3_000)) != 0 {
		t.Fatalf("pays %+v %v", plan.Pay, plan.AmountRao)
	}
	for _, other := range plan.Items {
		if other.Epoch != 15 && other.Verdict != stMakeupNone {
			t.Errorf("epoch %d: %s %s", other.Epoch, other.Verdict, other.Reason)
		}
	}
	// the first epoch judged is stMakeupFirstEpoch
	if plan.Items[0].Epoch != stMakeupFirstEpoch {
		t.Errorf("first judged epoch %d", plan.Items[0].Epoch)
	}
	facts.PaidRao[15] = stMakeupTestAlpha(3_000)
	plan = stMakeupPlanFrom(facts)
	if plan.Pay == nil || plan.Pay.Epoch != 15 || plan.AmountRao.Cmp(stMakeupTestAlpha(718)) != 0 {
		t.Fatalf("the remainder: %+v %v", plan.Pay, plan.AmountRao)
	}
	facts.PaidRao[15] = stMakeupTestAlpha(3_718)
	plan = stMakeupPlanFrom(facts)
	if plan.Pay != nil || stMakeupTestItem(t, plan, 15).Verdict != stMakeupPaid {
		t.Fatalf("after paying in full: %+v", plan.Pay)
	}
}

// What is owed and what is not.
func TestStMakeupPlanJudgesEachEpoch(t *testing.T) {
	priced := func(required int64) *stMakeupEpochFacts {
		f := stMakeupTestFault(15, 750)
		f.RequiredRao = stMakeupTestAlpha(required)
		return f
	}
	for _, c := range []struct {
		name    string
		fault   *stMakeupEpochFacts
		mutate  func(*stMakeupFacts)
		verdict string
		part1   int64
		reason  string
	}{
		{name: "a deposit landed", fault: stMakeupTestWeighted(15, 750), verdict: stMakeupNone, reason: "landed"},
		{name: "zero-priced", fault: func() *stMakeupEpochFacts { f := stMakeupTestFault(15, 750); f.ZeroPrice = true; return f }(), verdict: stMakeupNone, reason: "zero-priced"},
		{name: "the pool kept its share", fault: stMakeupTestFault(15, 1_500), verdict: stMakeupNone, reason: "kept its share"},
		{name: "not closed yet", fault: &stMakeupEpochFacts{Epoch: 15}, verdict: stMakeupWait},
		{name: "deposit unread", fault: func() *stMakeupEpochFacts { f := stMakeupTestFault(15, 750); f.DepositedRao = nil; return f }(), verdict: stMakeupWait},
		{name: "price not known yet", fault: func() *stMakeupEpochFacts { f := stMakeupTestFault(15, 750); f.PriceKnown = false; return f }(), verdict: stMakeupWait},
		{name: "usage priced below the cap", fault: priced(1_000), verdict: stMakeupAutomatic, part1: 1_000},
		{name: "usage priced above the cap", fault: priced(5_000), verdict: stMakeupAutomatic, part1: 3_000},
		{name: "no source statement: the cap", fault: func() *stMakeupEpochFacts { f := stMakeupTestFault(15, 750); f.RequiredRao = nil; return f }(), verdict: stMakeupAutomatic, part1: 3_000},
		{name: "no weighted epoch to measure against", fault: stMakeupTestFault(15, 750), mutate: func(facts *stMakeupFacts) {
			for epoch := uint64(4); epoch < 15; epoch++ {
				facts.Epochs[epoch] = stMakeupTestZeroPriced(epoch)
			}
		}, verdict: stMakeupOwner, reason: "no fully weighted epoch"},
		{name: "the reference is older than 8 epochs", fault: stMakeupTestFault(15, 750), mutate: func(facts *stMakeupFacts) {
			for epoch := uint64(7); epoch < 15; epoch++ {
				facts.Epochs[epoch] = stMakeupTestZeroPriced(epoch)
			}
		}, verdict: stMakeupOwner, reason: "no fully weighted epoch"},
		{name: "the flag pool is registered in between, without an entry", fault: stMakeupTestFault(15, 750), mutate: func(facts *stMakeupFacts) { facts.FlagPoolEpoch = 15 }, verdict: stMakeupAutomatic, part1: 3_000},
		{name: "over the 10,000 alpha limit", fault: func() *stMakeupEpochFacts {
			f := stMakeupTestFault(15, 0)
			f.CapRao, f.RequiredRao = stMakeupTestAlpha(9_000), stMakeupTestAlpha(9_000)
			return f
		}(), verdict: stMakeupOwner, reason: "automatic limit"},
		{name: "handed to the owner earlier", fault: stMakeupTestFault(15, 750), mutate: func(facts *stMakeupFacts) { facts.OwnerEpochs[15] = true }, verdict: stMakeupOwner, reason: "handed to the owner"},
	} {
		facts := stMakeupTestFacts(17, map[uint64]*stMakeupEpochFacts{15: c.fault})
		if c.mutate != nil {
			c.mutate(facts)
		}
		plan := stMakeupPlanFrom(facts)
		item := stMakeupTestItem(t, plan, 15)
		if item.Verdict != c.verdict || !strings.Contains(item.Reason, c.reason) {
			t.Errorf("%s: %s %q", c.name, item.Verdict, item.Reason)
			continue
		}
		if c.part1 != 0 && item.Part1Rao.Cmp(stMakeupTestAlpha(c.part1)) != 0 {
			t.Errorf("%s: part 1 %v", c.name, item.Part1Rao)
		}
		if (plan.Pay != nil) != (c.verdict == stMakeupAutomatic) {
			t.Errorf("%s: pays %+v", c.name, plan.Pay)
		}
	}
}

// One top-up an epoch, for the oldest item; the window's last epoch hands a
// remainder or an unread epoch to the owner; epochs before
// stMakeupFirstEpoch are not judged.
func TestStMakeupPlanOrderAndWindow(t *testing.T) {
	facts := stMakeupTestFacts(18, map[uint64]*stMakeupEpochFacts{13: stMakeupTestFault(13, 750), 15: stMakeupTestFault(15, 750)})
	plan := stMakeupPlanFrom(facts)
	if plan.Pay == nil || plan.Pay.Epoch != 13 || stMakeupTestItem(t, plan, 15).Verdict != stMakeupAutomatic {
		t.Fatalf("pays %+v", plan.Pay)
	}
	// epoch 21 judges 13..20: epoch 13 is the window's last, so its remainder
	// is the owner's
	facts = stMakeupTestFacts(21, map[uint64]*stMakeupEpochFacts{13: stMakeupTestFault(13, 750)})
	facts.PaidRao[13] = stMakeupTestAlpha(3_000)
	plan = stMakeupPlanFrom(facts)
	if item := stMakeupTestItem(t, plan, 13); item.Verdict != stMakeupOwner || !strings.Contains(item.Reason, "leaves the 8-epoch window") || plan.Pay != nil {
		t.Fatalf("%+v %+v", item, plan.Pay)
	}
	facts = stMakeupTestFacts(21, map[uint64]*stMakeupEpochFacts{13: {Epoch: 13}})
	if item := stMakeupTestItem(t, stMakeupPlanFrom(facts), 13); item.Verdict != stMakeupOwner {
		t.Fatalf("%+v", item)
	}
	// before epoch 12, nothing is judged: epoch 11's fault is the owner's Safe route
	facts = stMakeupTestFacts(13, map[uint64]*stMakeupEpochFacts{11: stMakeupTestFault(11, 750)})
	plan = stMakeupPlanFrom(facts)
	if len(plan.Items) != 1 || plan.Items[0].Epoch != 12 || plan.Pay != nil {
		t.Fatalf("%+v", plan.Items)
	}
	// no cap in force for the running epoch: nothing pays
	facts = stMakeupTestFacts(17, map[uint64]*stMakeupEpochFacts{15: stMakeupTestFault(15, 750)})
	facts.CapNowRao = nil
	if plan := stMakeupPlanFrom(facts); plan.Pay != nil {
		t.Fatal("paid with no cap in force")
	}
}

// A top-up's transfer keeps its target epoch in its last six digits.
func TestStMakeupTransferAmount(t *testing.T) {
	if got := stMakeupTransferAmount(big.NewInt(3_000_123_456_789), 17); got.Cmp(big.NewInt(3_000_123_000_017)) != 0 {
		t.Fatal(got)
	}
	if got := stMakeupTransferAmount(big.NewInt(0), 17); got.Sign() != 0 {
		t.Fatal(got)
	}
	if got := stMakeupTransferAmount(big.NewInt(-5), 17); got.Sign() != 0 {
		t.Fatal(got)
	}
}

// --- the run -------------------------------------------------------------------

// stMakeupTestRun is a run over fakes: the journal in memory, a chain whose
// top-up target, vault2 stake and finalized operations the test sets, and the
// sends recorded.
type stMakeupTestRun struct {
	run       *stMakeupRun
	facts     *stMakeupFacts
	journal   []*model.StDemandEvent
	live      bool
	target    uint64
	concluded bool
	stranded  *big.Int
	finalized map[string]string
	fundErr   error
	// the counts of the epochs' payouts, and the epochs counted
	payouts    map[uint64]*stMakeupPayouts
	counted    []uint64
	steps      []string
	now        time.Time
	end        time.Time
	recordFail error
}

func newStMakeupTestRun(t testing.TB, current uint64) *stMakeupTestRun {
	cfg := &StConfig{NoId: 1, Netuid: 25, DepositHotkey: [32]byte{6}, VaultV2: common.HexToAddress("0x00000000000000000000000000000000000000f2"), SettlementV2: common.HexToAddress("0x00000000000000000000000000000000000000f1")}
	fake := &stMakeupTestRun{
		facts:     stMakeupTestFacts(current, map[uint64]*stMakeupEpochFacts{15: stMakeupTestFault(15, 750)}),
		live:      true,
		target:    current,
		concluded: true,
		stranded:  big.NewInt(0),
		finalized: map[string]string{},
		now:       time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC),
	}
	fake.payouts = fake.facts.Payouts
	fake.end = fake.now.Add(5 * 24 * time.Hour)
	fake.run = &stMakeupRun{
		cfg: cfg,
		now: func() time.Time { return fake.now },
		facts: func(ctx context.Context, current uint64) (*stMakeupFacts, error) {
			copied := *fake.facts
			return &copied, nil
		},
		payouts: func(ctx context.Context, epoch uint64, shares *stMakeupShares) (*stMakeupPayouts, error) {
			fake.counted = append(fake.counted, epoch)
			count := fake.payouts[epoch]
			if count == nil {
				return nil, errors.New("the archive does not answer")
			}
			return stMakeupTestCount(epoch, shares, *count), nil
		},
		events: func(ctx context.Context, fromEpoch uint64) ([]*model.StDemandEvent, error) {
			return slices.Clone(fake.journal), nil
		},
		record: func(ctx context.Context, epoch uint64, kind string, data map[string]any) error {
			if fake.recordFail != nil {
				return fake.recordFail
			}
			fake.journal = append(fake.journal, &model.StDemandEvent{EventTime: fake.now, Epoch: epoch, Kind: kind, Data: data})
			if kind != StMakeupEventCounted {
				fake.steps = append(fake.steps, fmt.Sprintf("record %s %d", kind, epoch))
			}
			return nil
		},
		running: func(ctx context.Context) (uint64, time.Time, error) { return current, fake.end, nil },
		target:  func(ctx context.Context) (uint64, bool, error) { return fake.target, fake.live, nil },
		depositConcluded: func(ctx context.Context, epoch uint64) (bool, error) {
			return fake.concluded, nil
		},
		vault2Stake: func(ctx context.Context) (*big.Int, error) { return fake.stranded, nil },
		finalized: func(ctx context.Context, operation string) (string, bool, error) {
			hash, ok := fake.finalized[operation]
			return hash, ok, nil
		},
		fund: func(ctx context.Context, need *big.Int, deadline time.Time) error {
			fake.steps = append(fake.steps, fmt.Sprintf("fund %s", need))
			return fake.fundErr
		},
		transfer: func(ctx context.Context, amount *big.Int) (string, error) {
			fake.steps = append(fake.steps, fmt.Sprintf("transfer %s", amount))
			return "0xtransfer", nil
		},
		topUp: func(ctx context.Context, epoch uint64, minimum *big.Int) (string, error) {
			fake.steps = append(fake.steps, fmt.Sprintf("topup %d %s", epoch, minimum))
			return "0xtopup", nil
		},
		transferCalldata: func(amount *big.Int) ([]byte, error) {
			return stPackTransferStake(ss58.EvmMirrorPubkey(cfg.VaultV2), cfg.DepositHotkey, cfg.Netuid, amount)
		},
		topUpCalldata: func(epoch uint64, minimum *big.Int) []byte {
			return stLedgerV2TopUpAbi.PackTopUp(big.NewInt(1), new(big.Int).SetUint64(epoch), minimum)
		},
	}
	return fake
}

// The journal's records but the counts of payouts, which counted holds.
func (self *stMakeupTestRun) kinds() []string {
	kinds := []string{}
	for _, event := range self.journal {
		if event.Kind != StMakeupEventCounted {
			kinds = append(kinds, fmt.Sprintf("%s %d", event.Kind, event.Epoch))
		}
	}
	return kinds
}

// The whole top-up in one run: started (with every input), funded, transferred
// to vault2's coldkey with the epoch in the transfer's last digits, topped up
// into the running epoch, recorded and counted. A second run in the same epoch
// sends nothing.
func TestStMakeupRunTopsUpOnceAnEpoch(t *testing.T) {
	fake := newStMakeupTestRun(t, 17)
	toppedUp := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("topped_up"))
	if err := fake.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"record makeup_started 17",
		"fund 3000000000017",
		"transfer 3000000000017",
		"record makeup_transferred 17",
		"topup 17 3000000000017",
		"record makeup_topped_up 17",
	}
	if !slices.Equal(fake.steps, want) {
		t.Fatalf("steps\n  %q\nwant\n  %q", fake.steps, want)
	}
	started := fake.newest(StMakeupEventStarted)
	for key, value := range map[string]string{"missed_epoch": "15", "target_epoch": "17", "amount_rao": "3000000000000", "transfer_rao": "3000000000017", "minimum_rao": "3000000000017",
		"part1_rao": "3000000000000", "part2_rao": "718000000000", "owed_rao": "3718000000000", "budget_rao": "4468000000000", "ref_epoch": "14", "stranded_rao": "0"} {
		if fmt.Sprint(started[key]) != value {
			t.Errorf("started %s = %v, want %s", key, started[key], value)
		}
	}
	if got := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("topped_up")) - toppedUp; got != 1 {
		t.Errorf("counted %v top-ups", got)
	}
	fake.steps = nil
	if err := fake.run.run(context.Background()); err != nil || len(fake.steps) != 0 {
		t.Fatalf("a second run: %v %q", err, fake.steps)
	}
	// the next epoch pays the remainder, 718 alpha
	next := newStMakeupTestRun(t, 18)
	next.journal = fake.journal
	if err := next.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 3,718 alpha less the 3,000.000000017 paid, to the thousandth below, with 18
	if !slices.Contains(next.steps, "topup 18 717999000018") {
		t.Fatalf("the remainder: %q", next.steps)
	}
	// and then nothing is owed
	last := newStMakeupTestRun(t, 19)
	last.journal = next.journal
	if err := last.run.run(context.Background()); err != nil || len(last.steps) != 0 {
		t.Fatalf("after paying in full: %v %q", err, last.steps)
	}
}

// A run that stopped resumes from the durable transactions: a transfer that
// finalized is neither funded nor sent again, and a topUp that finalized is only
// recorded.
func TestStMakeupRunResumesFromTheDurableSteps(t *testing.T) {
	fake := newStMakeupTestRun(t, 17)
	fake.fundErr = errors.New("the price guard refused")
	if err := fake.run.run(context.Background()); err == nil || !strings.Contains(err.Error(), "price guard") {
		t.Fatal(err)
	}
	if !slices.Equal(fake.steps, []string{"record makeup_started 17", "fund 3000000000017"}) {
		t.Fatalf("%q", fake.steps)
	}
	// the transfer finalized before a crash
	calldata, _ := fake.run.transferCalldata(big.NewInt(3_000_000_000_017))
	fake.finalized[stMakeupTransferOperation(calldata)] = "0xlanded"
	fake.fundErr, fake.steps = nil, nil
	if err := fake.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fake.steps, []string{"record makeup_transferred 17", "topup 17 3000000000017", "record makeup_topped_up 17"}) {
		t.Fatalf("%q", fake.steps)
	}
	// a topUp that finalized before its record: the journal ends with its start
	again := newStMakeupTestRun(t, 17)
	started := slices.IndexFunc(fake.journal, func(event *model.StDemandEvent) bool { return event.Kind == StMakeupEventStarted })
	again.journal = fake.journal[:started+1]
	again.finalized[stMakeupTopUpOperation(again.run.topUpCalldata(17, big.NewInt(3_000_000_000_017)))] = "0xtopped"
	if err := again.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(again.steps, []string{"record makeup_topped_up 17"}) {
		t.Fatalf("%q", again.steps)
	}
}

// Stake an earlier top-up left on vault2's coldkey counts toward the next: only
// the rest is transferred, and with enough there nothing is.
func TestStMakeupRunCountsStrandedStake(t *testing.T) {
	fake := newStMakeupTestRun(t, 17)
	fake.stranded = stMakeupTestAlpha(1_000)
	if err := fake.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fake.steps, "transfer 2000000000017") || !slices.Contains(fake.steps, "topup 17 3000000000017") {
		t.Fatalf("%q", fake.steps)
	}
	fake = newStMakeupTestRun(t, 17)
	fake.stranded = stMakeupTestAlpha(3_500)
	if err := fake.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fake.steps, []string{"record makeup_started 17", "topup 17 3500000000000", "record makeup_topped_up 17"}) {
		t.Fatalf("%q", fake.steps)
	}
}

// When nothing is sent: before the top-up upgrade (no target), while the running
// epoch is closing, before its deposit concludes, after a top-up's latest start,
// and in its last hour, where a started top-up records the missed window once.
func TestStMakeupRunGates(t *testing.T) {
	for name, c := range map[string]func(*stMakeupTestRun){
		"not live":                  func(fake *stMakeupTestRun) { fake.live = false },
		"the running epoch closing": func(fake *stMakeupTestRun) { fake.target = 16 },
		"its deposit not concluded": func(fake *stMakeupTestRun) { fake.concluded = false },
		"past the latest start":     func(fake *stMakeupTestRun) { fake.now = fake.end.Add(-stMakeupFundLead + time.Minute) },
		"nothing owed":              func(fake *stMakeupTestRun) { fake.facts.Epochs[15] = stMakeupTestWeighted(15, 1_468) },
		"the journal holds a top-up": func(fake *stMakeupTestRun) {
			fake.journal = append(fake.journal, &model.StDemandEvent{Epoch: 17, Kind: StMakeupEventToppedUp, Data: map[string]any{"missed_epoch": "15", "minimum_rao": "5"}})
		},
	} {
		fake := newStMakeupTestRun(t, 17)
		c(fake)
		if err := fake.run.run(context.Background()); err != nil || len(fake.steps) != 0 {
			t.Errorf("%s: %v %q", name, err, fake.steps)
		}
	}
	fake := newStMakeupTestRun(t, 17)
	fake.fundErr = errors.New("budget")
	_ = fake.run.run(context.Background())
	fake.now, fake.steps = fake.end.Add(-30*time.Minute), nil
	missed := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("missed_window"))
	for range 2 {
		if err := fake.run.run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(fake.steps, []string{"record makeup_missed_window 17"}) || testutil.ToFloat64(stMakeupTopUps.WithLabelValues("missed_window"))-missed != 1 {
		t.Fatalf("%q", fake.steps)
	}
}

// An item the owner keeps is recorded once, with every input, counted and
// gauged, and never paid.
func TestStMakeupRunHandsOwnerItemsOver(t *testing.T) {
	fake := newStMakeupTestRun(t, 17)
	f := stMakeupTestFault(15, 0)
	f.CapRao, f.RequiredRao = stMakeupTestAlpha(9_000), stMakeupTestAlpha(9_000)
	fake.facts.Epochs[15] = f
	needsOwner := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner"))
	for range 2 {
		if err := fake.run.run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(fake.steps, []string{"record makeup_needs_owner 15"}) {
		t.Fatalf("%q", fake.steps)
	}
	// the counts of the payouts it is measured by come before it
	data := fake.journal[slices.IndexFunc(fake.journal, func(event *model.StDemandEvent) bool { return event.Kind == StMakeupEventNeedsOwner })].Data
	if data["verdict"] != stMakeupOwner || !strings.Contains(fmt.Sprint(data["reason"]), "automatic limit") || data["missed_epoch"] != "15" || data["ref_epoch"] != "14" {
		t.Fatalf("%v", data)
	}
	if got := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner")) - needsOwner; got != 1 {
		t.Fatalf("counted %v", got)
	}
	// once the owner has it, it stays the owner's even when the facts allow paying
	fake.facts.Epochs[15] = stMakeupTestFault(15, 750)
	fake.steps = nil
	if err := fake.run.run(context.Background()); err != nil || len(fake.steps) != 0 {
		t.Fatalf("%v %q", err, fake.steps)
	}
	// an over-limit item is gauged as the owner's
	over := newStMakeupTestRun(t, 17)
	over.facts.Epochs[15] = f
	if err := over.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(stMakeupOwedRao.WithLabelValues(stMakeupOwner)); got != 10_468e9 {
		t.Fatalf("owner gauge %v", got)
	}
}

// --- the deposit key's admission --------------------------------------------

// The deposit key signs a make-up's transfer only to vault2's own coldkey, on
// its hotkey and subnet, within the automatic limit, and a make-up's topUp only
// of its own pool on STSettlement2, each under the operation its bytes name.
// A retained intent is admitted by its form alone.
func TestStMakeupSignerGate(t *testing.T) {
	client, rpcClient, _ := newStDepositCustodyFixture(t, 1)
	cfg := client.cfg
	cfg.VaultV2 = common.HexToAddress("0x00000000000000000000000000000000000000f2")
	cfg.SettlementV2 = common.HexToAddress("0x00000000000000000000000000000000000000f1")
	destination := ss58.EvmMirrorPubkey(cfg.VaultV2)
	transferOf := func(amount uint64) []byte {
		return stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, amount)
	}
	topUpOf := func(noId uint64, epoch uint64, minimum *big.Int) []byte {
		return stLedgerV2TopUpAbi.PackTopUp(new(big.Int).SetUint64(noId), new(big.Int).SetUint64(epoch), minimum)
	}
	intent := func(operation string, to common.Address, data []byte, retained bool) *model.StTransactionIntent {
		made, err := stDemandIntent(client, operation, to, data)
		if err != nil {
			t.Fatal(err)
		}
		if retained {
			made.IntentId = server.NewId()
		}
		return made
	}
	transfer := func(data []byte, retained bool) *model.StTransactionIntent {
		return intent(stMakeupTransferOperation(data), stStakingPrecompileAddress, data, retained)
	}
	topUp := func(data []byte, retained bool) *model.StTransactionIntent {
		return intent(stMakeupTopUpOperation(data), cfg.SettlementV2, data, retained)
	}
	admitted := func(intent *model.StTransactionIntent) error {
		return client.validateDepositAttempt(context.Background(), rpcClient, intent, model.StTxAttemptExecution, intent.IntentId != (server.Id{}))
	}
	useStDemandWallets(t, cfg)
	exactTransfer := transferOf(3_000_000_000_017)
	exactTopUp := topUpOf(1, 17, big.NewInt(3_000_000_000_017))
	for _, retained := range []bool{false, true} {
		if err := admitted(transfer(exactTransfer, retained)); err != nil {
			t.Fatalf("transfer, retained %t: %v", retained, err)
		}
		if err := admitted(topUp(exactTopUp, retained)); err != nil {
			t.Fatalf("topUp, retained %t: %v", retained, err)
		}
	}
	limit := uint64(stMakeupHardCapRao + stMakeupEpochModulus)
	deposit := crypto.PubkeyToAddress(cfg.DepositKey.PublicKey)
	for name, refused := range map[string]*model.StTransactionIntent{
		"a transfer to the wallet's own coldkey": transfer(stDemandPackTransfer(ss58.EvmMirrorPubkey(deposit), cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), false),
		"a transfer to another coldkey":          transfer(stDemandPackTransfer([32]byte{0x77}, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), true),
		"a transfer from another hotkey":         transfer(stDemandPackTransfer(destination, [32]byte{1}, cfg.Netuid, cfg.Netuid, 1_000), true),
		"a transfer across subnets":              transfer(stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid+1, 1_000), true),
		"a transfer over the limit":              transfer(transferOf(limit+1), true),
		"a transfer of nothing":                  transfer(transferOf(0), false),
		"a transfer under another operation":     intent("makeup:transfer-stake:other", stStakingPrecompileAddress, exactTransfer, true),
		"a transfer under the topUp's operation": intent(stMakeupTopUpOperation(exactTransfer), stStakingPrecompileAddress, exactTransfer, true),
		"a topUp of another pool":                topUp(topUpOf(2, 17, big.NewInt(1_000)), true),
		"a topUp over the limit":                 topUp(topUpOf(1, 17, new(big.Int).SetUint64(limit+1)), true),
		"a topUp with no minimum":                topUp(topUpOf(1, 17, big.NewInt(0)), true),
		"a topUp to another contract":            intent(stMakeupTopUpOperation(exactTopUp), cfg.ContractAddress, exactTopUp, true),
		"a topUp under another operation":        intent("makeup:topup:other", cfg.SettlementV2, exactTopUp, true),
		"a topUp with trailing bytes":            topUp(append(slices.Clone(exactTopUp), 0), true),
		"a topUp of another deployment": func() *model.StTransactionIntent {
			made := topUp(exactTopUp, true)
			made.DeploymentId = "another"
			return made
		}(),
	} {
		if err := admitted(refused); err == nil {
			t.Errorf("the deposit key signed %s", name)
		}
	}
	// demand.yml gates only a new transfer
	withoutStDemandWallets(t)
	if err := admitted(transfer(exactTransfer, false)); err == nil {
		t.Fatal("a new transfer signed without demand.yml")
	}
	if err := admitted(transfer(exactTransfer, true)); err != nil {
		t.Fatalf("a retained transfer: %v", err)
	}
	// the topUp absorbs vault2's coldkey's stake: the stake-move gas floor
	if floor := client.stakeMoveGasFloor(cfg.SettlementV2, exactTopUp, model.StTxAttemptExecution); floor != stLedgerV2StakeMoveGasFloor {
		t.Fatal(floor)
	}
	// without STSettlement2 configured there is no topUp
	cfg.SettlementV2 = common.Address{}
	if err := admitted(topUp(exactTopUp, true)); err == nil {
		t.Fatal("a topUp signed without STSettlement2")
	}
}

// The journal: what is paid per missed epoch adds up its topped-up records, a
// record that does not parse stops the run, and an epoch's first started record
// is the one that counts.
func TestStMakeupJournal(t *testing.T) {
	events := []*model.StDemandEvent{
		{Epoch: 17, Kind: StMakeupEventStarted, Data: map[string]any{"missed_epoch": "15", "amount_rao": "10", "transfer_rao": "17", "minimum_rao": "17"}},
		{Epoch: 17, Kind: StMakeupEventStarted, Data: map[string]any{"missed_epoch": "15", "amount_rao": "99", "transfer_rao": "99", "minimum_rao": "99"}},
		{Epoch: 17, Kind: StMakeupEventToppedUp, Data: map[string]any{"missed_epoch": "15", "minimum_rao": "17"}},
		{Epoch: 17, Kind: StMakeupEventToppedUp, Data: map[string]any{"missed_epoch": "15", "minimum_rao": "17"}},
		{Epoch: 18, Kind: StMakeupEventToppedUp, Data: map[string]any{"missed_epoch": "15", "minimum_rao": "5"}},
		{Epoch: 16, Kind: StMakeupEventNeedsOwner, Data: map[string]any{"missed_epoch": "16"}},
	}
	journal, err := stMakeupReadJournal(events)
	if err != nil {
		t.Fatal(err)
	}
	if journal.paid[15].Cmp(big.NewInt(22)) != 0 || !journal.owner[16] || journal.started[17].AmountRao.Cmp(big.NewInt(10)) != 0 || !journal.toppedUp[18] {
		t.Fatalf("%+v", journal)
	}
	if _, err := stMakeupReadJournal([]*model.StDemandEvent{{Epoch: 17, Kind: StMakeupEventToppedUp, Data: map[string]any{"missed_epoch": "x"}}}); err == nil {
		t.Fatal("a record that does not parse was read")
	}
}

// stMakeupTestEvm is the transfer's chain, which also answers the topUp's
// eth_call to STSettlement2.
type stMakeupTestEvm struct {
	*stDemandTransferChain
	settlement common.Address
	topUps     [][]byte
}

func (self *stMakeupTestEvm) Call(ctx context.Context, to common.Address, data []byte) ([]byte, error) {
	if to == self.settlement && len(data) == 100 && string(data[:4]) == string(stMakeupTopUpSelector) {
		self.topUps = append(self.topUps, slices.Clone(data))
		return make([]byte, 32), nil
	}
	return self.stDemandTransferChain.Call(ctx, to, data)
}

// A make-up's transfer and topUp through the server's own durable sender and the
// deposit key's signer gate: two transactions with exactly the planned bytes at
// the account's next nonces, the transfer with the staging gas floor and the
// topUp with the stake-move floor, each finalized under its own operation. The
// same again sends nothing more.
func TestStMakeupSendsThroughTheDurableSender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		client, _, fixture := newStDepositCustodyFixture(t, 1)
		client.cfg.VaultV2 = stDemandMainnetVault2
		client.cfg.SettlementV2 = common.HexToAddress("0x00000000000000000000000000000000000000f1")
		wallets := useStDemandWallets(t, client.cfg)
		destination := ss58.EvmMirrorPubkey(stDemandMainnetVault2)
		amount := big.NewInt(3_000_000_000_017)
		chain := &stDemandTransferChain{t: t, cfg: client.cfg, selfColdkey: destination, stakes: map[[32]byte]*big.Int{ss58.EvmMirrorPubkey(wallets.AlphaAddress): stMakeupTestAlpha(5_000)}}
		evm := &stMakeupTestEvm{stDemandTransferChain: chain, settlement: client.cfg.SettlementV2}
		transfer := &stDemandTransfer{cfg: client.cfg, wallets: wallets, evm: evm, vault2Coldkey: chain.SelfColdkey,
			sender: &stDemandSender{core: client, key: wallets.AlphaKey()}, prior: stDemandPriorIntent, out: io.Discard}
		ctx := context.Background()
		for range 2 {
			if hash, err := transfer.sendMakeup(ctx, amount); err != nil || hash == "" {
				t.Fatalf("transfer: %q %v", hash, err)
			}
			if hash, err := transfer.sendMakeupTopUp(ctx, 17, amount); err != nil || hash == "" {
				t.Fatalf("topUp: %q %v", hash, err)
			}
		}
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if len(fixture.sent) != 2 {
			t.Fatalf("%d transactions sent", len(fixture.sent))
		}
		transferData := stDemandPackTransfer(destination, client.cfg.DepositHotkey, client.cfg.Netuid, client.cfg.Netuid, amount.Uint64())
		topUpData := stLedgerV2TopUpAbi.PackTopUp(big.NewInt(1), big.NewInt(17), amount)
		for index, want := range []struct {
			to        common.Address
			data      []byte
			gas       uint64
			operation string
		}{
			{stStakingPrecompileAddress, transferData, stV1DepositStagingGasFloor, stMakeupTransferOperation(transferData)},
			{client.cfg.SettlementV2, topUpData, stLedgerV2StakeMoveGasFloor, stMakeupTopUpOperation(topUpData)},
		} {
			tx := fixture.sent[index]
			if *tx.To() != want.to || string(tx.Data()) != string(want.data) || tx.Nonce() != uint64(7+index) || tx.Gas() != want.gas || tx.Value().Sign() != 0 {
				t.Fatalf("transaction %d: to %s, data %x, nonce %d, gas %d", index, tx.To(), tx.Data(), tx.Nonce(), tx.Gas())
			}
			logicalKey, err := stTransactionLogicalKey(client.cfg, want.operation)
			if err != nil {
				t.Fatal(err)
			}
			if intent := model.GetStTransactionIntent(ctx, logicalKey); intent == nil || intent.Status != model.StTxFinalized || intent.CurrentTxHash == nil || *intent.CurrentTxHash != strings.ToLower(tx.Hash().Hex()) {
				t.Fatalf("transaction %d: intent %+v", index, intent)
			}
		}
		// the topUp was checked by eth_call before it was sent
		if len(evm.topUps) == 0 || string(evm.topUps[0]) != string(topUpData) {
			t.Fatalf("topUp eth_calls %x", evm.topUps)
		}
		// a minimum over the automatic limit is not sent
		if _, err := transfer.sendMakeupTopUp(ctx, 17, big.NewInt(stMakeupHardCapRao+stMakeupEpochModulus+1)); err == nil {
			t.Fatal("a topUp over the limit was sent")
		}
	})
}
