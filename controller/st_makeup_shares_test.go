package controller

// st_makeup_shares_test.go — the make-up's measure by the figures recorded for each
// epoch (st_makeup_shares.go). Every count, amount and recorded figure is invented.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urfoundation/sn/amendment"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/validator"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/stmetagraph"
)

func stMakeupTestEntry() *amendment.Entry {
	return amendment.NewCaptureTheFlagMixed(945, 25, ctfTestNoId, 15, ctfTestCarry, 1)
}

func stMakeupTestShares(entry *amendment.Entry, flagPool bool) *stMakeupShares {
	shares, err := stMakeupSharesOf(entry, flagPool)
	if err != nil {
		panic(err)
	}
	return shares
}

// The providers' incentive recorded in the payouts of two epochs, in millionths of
// a payout. Both are invented.
const (
	stMakeupTestRecordedA = 400_000
	stMakeupTestRecordedB = 250_000
)

// The run of newStMakeupTestRun, where epoch 15 is the first under an entry and
// has no deposit: its reference, epoch 14, captured 1,400 alpha in 100 payouts
// beside fleets, and every payout of epoch 15 weighted fleets only.
func newStMakeupSharesTestRun(t testing.TB, current uint64) *stMakeupTestRun {
	fake := newStMakeupTestRun(t, current)
	fake.facts.FlagPoolEpoch = 15
	for epoch := uint64(15); epoch < current; epoch++ {
		fake.facts.Epochs[epoch] = stMakeupTestWeighted(epoch, 800)
		fake.facts.Epochs[epoch].Shares = stMakeupTestShares(stMakeupTestEntry(), true)
	}
	fake.facts.Epochs[14] = stMakeupTestWeighted(14, 1_400)
	fake.payouts = stMakeupTestPayoutsOf(fake.facts.Epochs)
	fake.withoutDeposit(15)
	return fake
}

// withoutDeposit is an epoch in which no deposit landed, every payout weighted
// fleets only and the pool captured nothing.
func (self *stMakeupTestRun) withoutDeposit(epoch uint64) {
	shares := self.facts.Epochs[epoch].Shares
	self.facts.Epochs[epoch] = stMakeupTestFault(epoch, 0)
	self.facts.Epochs[epoch].Shares = shares
	self.payouts[epoch] = &stMakeupPayouts{FleetsOnly: 100}
	// the flag pool has its whole share, for the tests of the pool's own part
	self.facts.Epochs[epoch].FlagObservedRao = stMakeupTestAlpha(1_000_000)
}

func (self *stMakeupTestRun) mustRun(t testing.TB) {
	t.Helper()
	if err := self.run.run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The data of the newest event of a kind; nil for none.
func (self *stMakeupTestRun) newest(kind string) map[string]any {
	for _, event := range slices.Backward(self.journal) {
		if event.Kind == kind {
			return event.Data
		}
	}
	return nil
}

func stMakeupSharesFailures() float64 {
	return testutil.ToFloat64(stMakeupFailures.WithLabelValues("shares"))
}

// The pool's share is the one the validator's weights give it: with no entry by
// the mainnet policy's theta, under an entry by its shares, with a flag channel
// and without, beside fleets and alone.
func TestStMakeupSharesAreTheValidators(t *testing.T) {
	policy, err := protocol.LoadPolicy("../../sn/deploy/mainnet/policy-v1.yml")
	if err != nil {
		t.Fatal(err)
	}
	theta := policy.Steering.Theta
	if stMakeupTheta.Cmp(new(big.Rat).SetFrac(new(big.Int).SetUint64(theta.Numerator), new(big.Int).SetUint64(theta.Denominator))) != 0 {
		t.Fatalf("theta %s, the mainnet policy's is %d/%d", stMakeupTheta, theta.Numerator, theta.Denominator)
	}
	one := func(uid uint16) []validator.ExactWeightInput {
		return []validator.ExactWeightInput{{UID: uid, Score: big.NewRat(1, 1)}}
	}
	poolOf := func(uids []uint16, scores []*big.Rat, err error) *big.Rat {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return scores[slices.Index(uids, 1)]
	}
	entry := stMakeupTestEntry()
	for _, flagPool := range []bool{false, true} {
		var flag []validator.ExactWeightInput
		if flagPool {
			flag = one(2)
		}
		shares := stMakeupTestShares(entry, flagPool)
		if want := poolOf(validator.BuildWeightVectorCtf(one(1), flag, one(3), entry.Ctf.Shares, nil)); shares.Beside.Cmp(want) != 0 {
			t.Errorf("flag pool %t: %s beside fleets, the validator gives %s", flagPool, shares.Beside, want)
		}
		if want := poolOf(validator.BuildWeightVectorCtf(one(1), flag, nil, entry.Ctf.Shares, nil)); shares.Alone.Cmp(want) != 0 {
			t.Errorf("flag pool %t: %s alone, the validator gives %s", flagPool, shares.Alone, want)
		}
	}
	for name, terms := range map[string]func(*amendment.CtfTerms){
		"no terms the server knows": func(terms *amendment.CtfTerms) { terms.HeadCedesToPool = false },
		"a share of nothing":        func(terms *amendment.CtfTerms) { terms.Shares.Ctf.Num = 0 },
		"a share over one":          func(terms *amendment.CtfTerms) { terms.Shares.Pool.Num = 11 },
		"more than the whole":       func(terms *amendment.CtfTerms) { terms.Shares.Ctf.Num = 2 },
	} {
		refused := stMakeupTestEntry()
		terms(refused.Ctf)
		if shares, err := stMakeupSharesOf(refused, true); !errors.Is(err, errStCtfTerms) {
			t.Errorf("%s: %v %v", name, shares, err)
		}
	}
}

// The entry in force gives an epoch's share, and the flag pool's registration
// only whether its channel takes a part. Terms that are unknown are an error,
// and are not asked for before epoch 13.
func TestStMakeupSharesFollowTheEntry(t *testing.T) {
	resetCtfAmendments(t)
	captureLedgerV2Alerts(t)
	stCtfAmendmentSigner = func(uint64, uint16) (common.Address, bool) { return common.Address{}, false }
	client := &CoreStClient{cfg: ctfTestAmendmentConfig(ctfTestMixedEntryLine(t, 14))}
	noEntry, withFlag, without := stMakeupTestShares(nil, false), stMakeupTestShares(stMakeupTestEntry(), true), stMakeupTestShares(stMakeupTestEntry(), false)
	for _, c := range []struct {
		name          string
		epoch         uint64
		flagPoolEpoch uint64
		want          *stMakeupShares
	}{
		{"the flag pool registered before the entry", 13, 13, noEntry},
		{"from the entry", 14, 13, withFlag},
		{"after it", 15, 13, withFlag},
		{"the flag pool registered after the entry", 14, 15, without},
		{"and once it is", 15, 15, withFlag},
		{"the flag pool not registered", 14, 0, without},
	} {
		if shares, err := client.makeupShares(t.Context(), c.epoch, c.flagPoolEpoch); err != nil || !shares.equal(c.want) {
			t.Errorf("%s: %v %v, want %v", c.name, shares, err, c.want)
		}
	}
	stCtfAmendmentSigner = func(uint64, uint16) (common.Address, bool) { return common.Address{1}, true }
	stCtfAmendmentUrl = "http://127.0.0.1:1/amendments.yml"
	stCtfAmendmentStorer = func(*StConfig) amendment.Store { return &ctfTestAmendmentStore{} }
	stCtfAmendmentHolders.Clear()
	if shares, err := client.makeupShares(t.Context(), 13, 0); !errors.Is(err, amendment.ErrUnknown) {
		t.Errorf("unknown terms: %v %v", shares, err)
	}
	for _, epoch := range []uint64{11, 12} {
		if shares, err := client.makeupShares(t.Context(), epoch, 0); err != nil || !shares.equal(noEntry) {
			t.Errorf("epoch %d with unknown terms: %v %v", epoch, shares, err)
		}
	}
}

// stMakeupTestPayout is one payout: each hotkey's incentive, on UIDs from uid on,
// beside the reserve's two hotkeys with 450 each.
func stMakeupTestPayout(uid int, parts map[[32]byte]uint16) stmetagraph.Payout {
	payout := stmetagraph.Payout{Incentive: make([]uint16, 32), Uids: map[[32]byte]uint16{}}
	for i, hotkey := range stMakeupReserveHotkeys {
		payout.Incentive[30+i], payout.Uids[hotkey] = 450, uint16(30+i)
	}
	hotkeys := [][32]byte{}
	for hotkey := range parts {
		hotkeys = append(hotkeys, hotkey)
	}
	slices.SortFunc(hotkeys, func(a [32]byte, b [32]byte) int { return slices.Compare(a[:], b[:]) })
	for i, hotkey := range hotkeys {
		payout.Incentive[uid+i], payout.Uids[hotkey] = parts[hotkey], uint16(uid+i)
	}
	return payout
}

// Who was weighted in a payout, the providers' incentive in it, and whether the pool
// shows its terms' share.
func TestStMakeupCountPayouts(t *testing.T) {
	pool, flag, fleet, other := [32]byte{1}, [32]byte{2}, [32]byte{3}, [32]byte{4}
	entry := stMakeupTestShares(stMakeupTestEntry(), true)
	noEntry := stMakeupTestShares(nil, false)
	// what the reader names: the pools and the reserve. A fleet's UID has no name
	named := func(payout stmetagraph.Payout) stmetagraph.Payout {
		delete(payout.Uids, fleet)
		delete(payout.Uids, other)
		return payout
	}
	for _, c := range []struct {
		name   string
		shares *stMakeupShares
		parts  map[[32]byte]uint16
		want   stMakeupPayouts
	}{
		{"beside fleets", noEntry, map[[32]byte]uint16{pool: 70, fleet: 20, other: 10}, stMakeupPayouts{PoolFleets: 1}},
		{"alone", noEntry, map[[32]byte]uint16{pool: 100}, stMakeupPayouts{PoolOnly: 1}},
		{"fleets alone", noEntry, map[[32]byte]uint16{fleet: 60, other: 40}, stMakeupPayouts{FleetsOnly: 1}},
		{"the reserve alone", noEntry, nil, stMakeupPayouts{Neither: 1}},
		{"a stray weight is no fleet", noEntry, map[[32]byte]uint16{pool: 100, other: 9}, stMakeupPayouts{PoolOnly: 1, Misfits: 1}},
		{"a small stray weight is no fleet", noEntry, map[[32]byte]uint16{pool: 100, other: 1}, stMakeupPayouts{PoolOnly: 1}},
		{"a stray weight alone is no fleet", noEntry, map[[32]byte]uint16{other: 9}, stMakeupPayouts{Neither: 1}},
		{"a stray weight on the pool is no weight", noEntry, map[[32]byte]uint16{pool: 5, fleet: 95}, stMakeupPayouts{FleetsOnly: 1}},
		{"within two points of the share", noEntry, map[[32]byte]uint16{pool: 71, fleet: 29}, stMakeupPayouts{PoolFleets: 1}},
		{"more than two points from it", noEntry, map[[32]byte]uint16{pool: 73, fleet: 27}, stMakeupPayouts{PoolFleets: 1, Misfits: 1}},
		{"beside fleets and the flag pool", entry, map[[32]byte]uint16{pool: 40, flag: 10, fleet: 50}, stMakeupPayouts{PoolFleets: 1}},
		{"beside the flag pool, which is no fleet", entry, map[[32]byte]uint16{pool: 90, flag: 10}, stMakeupPayouts{PoolOnly: 1}},
	} {
		got := stMakeupCountPayouts(15, c.shares, []stmetagraph.Payout{named(stMakeupTestPayout(3, c.parts))}, pool, flag)
		// all but the reserve's 900; only the reserve's own payout shows none
		providers := int64(0)
		for _, part := range c.parts {
			providers += int64(part)
		}
		ppm := providers * 1_000_000 / (900 + providers)
		c.want.PoolFleetsPpm, c.want.PoolOnlyPpm, c.want.FleetsOnlyPpm = c.want.PoolFleets*ppm, c.want.PoolOnly*ppm, c.want.FleetsOnly*ppm
		c.want.Epoch, c.want.Shares, c.want.FurthestPpm = 15, c.shares.String(), got.FurthestPpm
		if *got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, *got, c.want)
		}
	}
	// a UID with another owner later: the pool's UID of the first payout is a fleet's in the
	// second, and the pool has moved on
	first, second := named(stMakeupTestPayout(3, map[[32]byte]uint16{pool: 100})), named(stMakeupTestPayout(7, map[[32]byte]uint16{pool: 70}))
	second.Incentive[first.Uids[pool]] = 30
	if got := stMakeupCountPayouts(15, noEntry, []stmetagraph.Payout{first, second}, pool); got.PoolOnly != 1 || got.PoolFleets != 1 || got.Misfits != 0 {
		t.Errorf("a UID with another owner later: %+v", *got)
	}
	// a reserve UID that another holds is no reserve's
	taken := stMakeupTestPayout(3, map[[32]byte]uint16{pool: 100})
	delete(taken.Uids, stMakeupReserveHotkeys[0])
	if got := stMakeupCountPayouts(15, noEntry, []stmetagraph.Payout{taken}, pool); got.PoolFleets != 1 || got.Misfits != 1 {
		t.Errorf("a reserve UID with another owner: %+v", *got)
	}
	// a payout that paid nobody owed nobody
	if got := stMakeupCountPayouts(15, noEntry, []stmetagraph.Payout{{Incentive: make([]uint16, 32)}}, pool); got.PoolFleets+got.PoolOnly+got.FleetsOnly+got.Neither != 0 {
		t.Errorf("a payout of nothing: %+v", *got)
	}
	// a count survives the journal, and one that does not parse is refused
	count := &stMakeupPayouts{Epoch: 14, Shares: noEntry.String(), PoolFleets: 5, PoolOnly: 4, FleetsOnly: 3, Neither: 2, PoolFleetsPpm: 9, PoolOnlyPpm: 8, FleetsOnlyPpm: 7, NeitherPpm: 6, Misfits: 1, FurthestPpm: 700_001}
	if read, ok := stMakeupPayoutsFromData(count.data(15)); !ok || *read != *count {
		t.Errorf("read back %+v %t", read, ok)
	}
	for key := range count.data(15) {
		if key == "shares" || key == "missed_epoch" {
			continue
		}
		data := count.data(15)
		data[key] = "x"
		if _, err := stMakeupReadJournal([]*model.StDemandEvent{{Epoch: 15, Kind: StMakeupEventCounted, Data: data}}); err == nil {
			t.Errorf("a count without %s was read", key)
		}
	}
}

// Each payout counts by the providers' incentive recorded in it. One that records
// none counts as the newest payout before it that does, or as the first after it.
func TestStMakeupCountPayoutsByWhatEachRecords(t *testing.T) {
	pool, fleet := [32]byte{1}, [32]byte{3}
	payout := func(parts map[[32]byte]uint16) stmetagraph.Payout {
		payout := stMakeupTestPayout(3, parts)
		delete(payout.Uids, fleet)
		return payout
	}
	// 600 of 1,500 are 400,000 millionths, and 300 of 1,200 are 250,000
	nobody, fleets, beside, alone := payout(nil), payout(map[[32]byte]uint16{fleet: 600}), payout(map[[32]byte]uint16{pool: 210, fleet: 90}), payout(map[[32]byte]uint16{pool: 300})
	got := stMakeupCountPayouts(15, stMakeupTestShares(nil, false), []stmetagraph.Payout{nobody, nobody, fleets, nobody, beside, alone, nobody}, pool)
	want := stMakeupPayouts{Epoch: 15, Shares: got.Shares, PoolFleets: 1, PoolOnly: 1, FleetsOnly: 1, Neither: 4,
		PoolFleetsPpm: stMakeupTestRecordedB, PoolOnlyPpm: stMakeupTestRecordedB, FleetsOnlyPpm: stMakeupTestRecordedA, NeitherPpm: 3*stMakeupTestRecordedA + stMakeupTestRecordedB, FurthestPpm: got.FurthestPpm}
	if *got != want {
		t.Errorf("%+v, want %+v", *got, want)
	}
	if hidden := stMakeupCountPayouts(15, stMakeupTestShares(nil, false), []stmetagraph.Payout{nobody, nobody}, pool); got.hidden() || !hidden.hidden() || hidden.Neither != 2 {
		t.Errorf("hidden: %t of %+v, %t of %+v", got.hidden(), *got, hidden.hidden(), *hidden)
	}
}

// The pool is due its share of what each payout records, and so is the flag pool.
// An epoch none of whose payouts records the providers' incentive is the owner's.
func TestStMakeupPlanMeasuresByTheRecordedFigures(t *testing.T) {
	for _, c := range []struct {
		name  string
		ref   stMakeupPayouts
		later stMakeupPayouts
		// what epoch 15's pool, and the flag pool, are due
		pool int64
		flag int64
	}{
		// the reference's 1,400 alpha for 100 payouts at 7/10 are 20 a payout for all
		// providers, by the figure recorded for it
		{"both A", stMakeupPayouts{}, stMakeupPayouts{}, 800, 200},
		{"A and B", stMakeupPayouts{}, stMakeupPayouts{FleetsOnly: 100, FleetsOnlyPpm: 100 * stMakeupTestRecordedB}, 500, 125},
		{"A, and both in one epoch", stMakeupPayouts{}, stMakeupPayouts{FleetsOnly: 100, FleetsOnlyPpm: 60*stMakeupTestRecordedA + 40*stMakeupTestRecordedB}, 680, 170},
		{"B and A", stMakeupPayouts{PoolFleets: 100, PoolFleetsPpm: 100 * stMakeupTestRecordedB}, stMakeupPayouts{}, 1_280, 320},
		{"A and B, without fleets", stMakeupPayouts{}, stMakeupPayouts{Neither: 100, NeitherPpm: 100 * stMakeupTestRecordedB}, 1_125, 125},
	} {
		fake := newStMakeupSharesTestRun(t, 16)
		fake.flagCaptured(15, 0)
		if c.ref.PoolFleets != 0 {
			fake.payouts[14] = &c.ref
		}
		if c.later.FleetsOnly+c.later.Neither != 0 {
			fake.payouts[15] = &c.later
		}
		fake.mustRun(t)
		if data := fake.newest(StMakeupEventStarted); data == nil || data["part2_rao"] != stMakeupTestAlpha(c.pool).String() {
			t.Errorf("%s: the pool is due %d alpha: %v", c.name, c.pool, data)
		}
		if data := fake.newest(StMakeupEventFlagPoolUnfunded); data == nil || data["due_rao"] != stMakeupTestAlpha(c.flag).String() {
			t.Errorf("%s: the flag pool is due %d alpha: %v", c.name, c.flag, data)
		}
	}
	// two epochs under the same terms, A and B: the pool's 960 alpha measure 600, and
	// the flag pool's own 240 measure 150
	same := newStMakeupSharesTestRun(t, 17)
	same.facts.Epochs[15] = stMakeupTestWeighted(15, 960)
	same.facts.Epochs[15].Shares = stMakeupTestShares(stMakeupTestEntry(), true)
	same.payouts[15] = &stMakeupPayouts{PoolFleets: 100}
	same.flagCaptured(15, 240)
	same.withoutDeposit(16)
	same.flagCaptured(16, 0)
	same.payouts[16] = &stMakeupPayouts{FleetsOnly: 100, FleetsOnlyPpm: 100 * stMakeupTestRecordedB}
	same.mustRun(t)
	if data := same.newest(StMakeupEventStarted); data == nil || data["missed_epoch"] != "16" || data["part2_rao"] != stMakeupTestAlpha(600).String() {
		t.Errorf("under the same terms: %v", data)
	}
	if data := same.newest(StMakeupEventFlagPoolUnfunded); data == nil || data["due_rao"] != stMakeupTestAlpha(150).String() {
		t.Errorf("the flag pool under the same terms: %v", data)
	}
	hidden := stMakeupTestFacts(17, map[uint64]*stMakeupEpochFacts{15: stMakeupTestFault(15, 0)})
	hidden.Payouts[15] = &stMakeupPayouts{Epoch: 15, Shares: hidden.Epochs[15].Shares.String(), Neither: 100}
	if item := stMakeupTestItem(t, stMakeupPlanFrom(hidden), 15); item.Verdict != stMakeupOwner || !strings.Contains(item.Reason, "records the providers' incentive") {
		t.Errorf("no payout records the providers' incentive: %s %s", item.Verdict, item.Reason)
	}
}

// The part made up when only the later epoch is under an entry, with fleets and
// without in either: what the reference captured, by what each epoch's payouts were
// due the pool under its terms.
func TestStMakeupPlanMeasuresUnderEachEpochsTerms(t *testing.T) {
	for _, c := range []struct {
		name  string
		ref   stMakeupPayouts
		later stMakeupPayouts
		// the pool's part 2, and what it captured by early payouts
		part2    int64
		captured int64
	}{
		{"fleets in both", stMakeupPayouts{PoolFleets: 100}, stMakeupPayouts{FleetsOnly: 100}, 800, 0},
		{"fleets in the reference only", stMakeupPayouts{PoolFleets: 100}, stMakeupPayouts{Neither: 100}, 1_800, 0},
		{"fleets in the later epoch only", stMakeupPayouts{PoolOnly: 100}, stMakeupPayouts{FleetsOnly: 100}, 560, 0},
		{"no fleets", stMakeupPayouts{PoolOnly: 100}, stMakeupPayouts{Neither: 100}, 1_260, 0},
		// held 50 × 7/10 + 5 = 40 of the 100; due 80 × 4/10 + 20 × 9/10 = 50
		{"the pool weighted in part of the reference", stMakeupPayouts{PoolFleets: 50, PoolOnly: 5, FleetsOnly: 45}, stMakeupPayouts{FleetsOnly: 80, Neither: 20}, 1_750, 0},
		{"early payouts of the later epoch still weighted the pool", stMakeupPayouts{PoolFleets: 100}, stMakeupPayouts{PoolFleets: 2, FleetsOnly: 98}, 772, 28},
	} {
		fake := newStMakeupSharesTestRun(t, 17)
		fake.payouts[14], fake.payouts[15] = &c.ref, &c.later
		fake.facts.Epochs[15].ObservedRao = stMakeupTestAlpha(c.captured)
		fake.mustRun(t)
		data := fake.newest(StMakeupEventStarted)
		if data == nil {
			t.Errorf("%s: nothing started: %q", c.name, fake.steps)
			continue
		}
		for key, want := range map[string]int64{"part1_rao": 3_000, "part2_rao": c.part2, "owed_rao": 3_000 + c.part2, "comparable_rao": c.part2 + c.captured, "budget_rao": 3_000 + c.part2 + c.captured, "ref_observed_rao": 1_400, "amount_rao": 3_000} {
			if data[key] != stMakeupTestAlpha(want).String() {
				t.Errorf("%s: %s = %v, want %d alpha", c.name, key, data[key], want)
			}
		}
		if data["verdict"] != stMakeupAutomatic || data["ref_payouts"] == nil || data["payouts"] == nil {
			t.Errorf("%s: %v", c.name, data)
		}
	}
	// a pool that captured its share under the epoch's own terms is owed nothing
	kept := newStMakeupSharesTestRun(t, 17)
	kept.facts.Epochs[15].ObservedRao = stMakeupTestAlpha(800)
	kept.mustRun(t)
	if kept.newest(StMakeupEventStarted) != nil || kept.newest(StMakeupEventNeedsOwner) != nil {
		t.Errorf("the pool kept its share: %q", kept.steps)
	}
}

// Without an entry for the epoch the flag pool's registration is no part of the
// measure. Epoch 12 is measured by the reference's capture
// alone, with no payout read and nothing new in its records; epoch 15 payout by
// payout, to the same amounts.
func TestStMakeupPlanWithoutAnEntry(t *testing.T) {
	for _, epoch := range []uint64{12, 15} {
		fake := newStMakeupTestRun(t, epoch+1)
		fake.facts.Epochs[epoch] = stMakeupTestFault(epoch, 750)
		fake.facts.FlagPoolEpoch = epoch
		failures := stMakeupSharesFailures()
		fake.mustRun(t)
		measured := epoch == 15
		if counted := slices.Equal(fake.counted, []uint64{14, 15}); counted != measured || !measured && len(fake.counted) != 0 || stMakeupSharesFailures() != failures {
			t.Errorf("epoch %d: counted %v", epoch, fake.counted)
		}
		want := []string{fmt.Sprintf("makeup_started %d", epoch+1), fmt.Sprintf("makeup_transferred %d", epoch+1), fmt.Sprintf("makeup_topped_up %d", epoch+1)}
		if !slices.Equal(fake.kinds(), want) {
			t.Errorf("epoch %d: %q", epoch, fake.kinds())
		}
		data := fake.newest(StMakeupEventStarted)
		if data["part2_rao"] != stMakeupTestAlpha(718).String() || data["budget_rao"] != stMakeupTestAlpha(4_468).String() {
			t.Errorf("epoch %d: %v", epoch, data)
		}
		for _, key := range []string{"comparable_rao", "ref_payouts", "payouts"} {
			if _, ok := data[key]; ok != measured {
				t.Errorf("epoch %d's record names %s: %t", epoch, key, ok)
			}
		}
	}
	// and before epoch 13 not even unread terms make it wait
	facts := stMakeupTestFacts(13, map[uint64]*stMakeupEpochFacts{12: stMakeupTestFault(12, 750)})
	facts.Epochs[11].Shares = nil
	if item := stMakeupTestItem(t, stMakeupPlanFrom(facts), 12); item.Verdict != stMakeupAutomatic || item.Unread {
		t.Errorf("epoch 12: %s %s", item.Verdict, item.Reason)
	}
}

// Two epochs in a row, both measured against the one before them: one top-up an
// epoch, the oldest first, and each epoch counted once.
func TestStMakeupRunPaysTwoEpochsByOneReference(t *testing.T) {
	journal := []*model.StDemandEvent{}
	paid := []string{}
	counted := []uint64{}
	for current := uint64(17); current <= 21; current++ {
		fake := newStMakeupSharesTestRun(t, current)
		fake.withoutDeposit(16)
		fake.journal = journal
		for range 2 {
			fake.mustRun(t)
		}
		journal = fake.journal
		counted = append(counted, fake.counted...)
		for _, step := range fake.steps {
			if strings.HasPrefix(step, "topup ") {
				paid = append(paid, step)
			}
		}
	}
	// 3,800 alpha for each: a cap and the rest, to the thousandth below
	want := []string{"topup 17 3000000000017", "topup 18 799999000018", "topup 19 3000000000019", "topup 20 799999000020"}
	if !slices.Equal(paid, want) {
		t.Errorf("paid\n  %q\nwant\n  %q", paid, want)
	}
	if !slices.Equal(counted, []uint64{14, 15, 16}) {
		t.Errorf("counted %v", counted)
	}
}

// The entry begins an epoch after the flag pool: the epoch between the two has the
// pool's share without an entry, and the next the share its entry gives.
func TestStMakeupRunWithTheEntryAfterThePool(t *testing.T) {
	fake := newStMakeupSharesTestRun(t, 17)
	fake.facts.Epochs[15] = stMakeupTestFault(15, 0)
	fake.withoutDeposit(16)
	fake.mustRun(t)
	started := fake.newest(StMakeupEventStarted)
	if started["missed_epoch"] != "15" || started["part2_rao"] != stMakeupTestAlpha(1_400).String() {
		t.Fatalf("epoch 15: %v", started)
	}
	plan := stMakeupPlanFrom(&stMakeupFacts{Current: 17, Epochs: fake.facts.Epochs, CapNowRao: fake.facts.CapNowRao, Payouts: stMakeupTestPayoutsOf(fake.facts.Epochs)})
	if item := stMakeupTestItem(t, plan, 16); item.Verdict != stMakeupAutomatic || item.Part2Rao.Cmp(stMakeupTestAlpha(800)) != 0 {
		t.Fatalf("epoch 16: %s %s %v", item.Verdict, item.Reason, item.Part2Rao)
	}
}

// Between two epochs under entries with the same shares the reference's own capture
// is the measure. Under two that differ, here invented, each epoch has its own.
func TestStMakeupPlanComparesTheShares(t *testing.T) {
	fake := newStMakeupSharesTestRun(t, 18)
	fake.facts.Epochs[15] = stMakeupTestWeighted(15, 900)
	fake.facts.Epochs[15].Shares = stMakeupTestShares(stMakeupTestEntry(), true)
	fake.facts.Epochs[16] = stMakeupTestWeighted(16, 900)
	fake.facts.Epochs[16].Shares = stMakeupTestShares(stMakeupTestEntry(), true)
	fake.payouts = stMakeupTestPayoutsOf(fake.facts.Epochs)
	fake.withoutDeposit(17)
	fake.mustRun(t)
	if data := fake.newest(StMakeupEventStarted); !slices.Equal(fake.counted, []uint64{16, 17}) || data["part2_rao"] != stMakeupTestAlpha(900).String() {
		t.Fatalf("the same shares: counted %v, %v", fake.counted, data)
	}
	other := stMakeupTestEntry()
	other.Ctf.Shares.Pool.Num, other.Ctf.Shares.Head.Num = 2, 7
	differ := newStMakeupSharesTestRun(t, 18)
	differ.facts.Epochs[15], differ.facts.Epochs[16] = fake.facts.Epochs[15], fake.facts.Epochs[16]
	differ.withoutDeposit(17)
	differ.facts.Epochs[17].Shares = stMakeupTestShares(other, true)
	differ.payouts = map[uint64]*stMakeupPayouts{16: {PoolFleets: 100}, 17: {FleetsOnly: 100}}
	differ.mustRun(t)
	if data := differ.newest(StMakeupEventStarted); !slices.Equal(differ.counted, []uint64{16, 17}) || data["part2_rao"] != stMakeupTestAlpha(450).String() {
		t.Fatalf("other shares: counted %v, %v", differ.counted, data)
	}
}

// Terms or payouts that can't be read make their own epoch wait, count a failure
// in every run and stop nothing else; once read, the epoch is paid. In the
// window's last epoch the item goes to the owner.
func TestStMakeupRunWaitsForUnreadShares(t *testing.T) {
	for name, unread := range map[string]func(*stMakeupTestRun) (read func()){
		"the epoch's terms": func(fake *stMakeupTestRun) func() {
			shares := fake.facts.Epochs[15].Shares
			fake.facts.Epochs[15].Shares = nil
			return func() { fake.facts.Epochs[15].Shares = shares }
		},
		"the reference's terms": func(fake *stMakeupTestRun) func() {
			shares := fake.facts.Epochs[14].Shares
			fake.facts.Epochs[14].Shares = nil
			return func() { fake.facts.Epochs[14].Shares = shares }
		},
		"the epoch's payouts": func(fake *stMakeupTestRun) func() {
			count := fake.payouts[15]
			delete(fake.payouts, 15)
			return func() { fake.payouts[15] = count }
		},
		"the reference's payouts": func(fake *stMakeupTestRun) func() {
			count := fake.payouts[14]
			delete(fake.payouts, 14)
			return func() { fake.payouts[14] = count }
		},
	} {
		fake := newStMakeupSharesTestRun(t, 17)
		read := unread(fake)
		failures := stMakeupSharesFailures()
		for range 3 {
			fake.mustRun(t)
		}
		if got := stMakeupSharesFailures() - failures; got != 3 {
			t.Errorf("%s: %v failures in 3 runs", name, got)
		}
		if fake.newest(StMakeupEventStarted) != nil || fake.newest(StMakeupEventNeedsOwner) != nil {
			t.Errorf("%s: %q", name, fake.steps)
		}
		read()
		fake.mustRun(t)
		if data := fake.newest(StMakeupEventStarted); data == nil || data["part2_rao"] != stMakeupTestAlpha(800).String() {
			t.Errorf("%s, read later: %v", name, data)
		}

		// another epoch's top-up goes on meanwhile: 17 against 16, both under the entry
		both := newStMakeupSharesTestRun(t, 18)
		unread(both)
		both.withoutDeposit(17)
		both.mustRun(t)
		if !slices.Contains(both.steps, "topup 18 3000000000018") || both.newest(StMakeupEventToppedUp)["missed_epoch"] != "17" {
			t.Errorf("%s: epoch 17's top-up: %q", name, both.steps)
		}

		// epoch 23 is the last that judges 15
		last := newStMakeupSharesTestRun(t, 23)
		unread(last)
		last.mustRun(t)
		if data := last.newest(StMakeupEventNeedsOwner); data == nil || data["missed_epoch"] != "15" || !strings.Contains(fmt.Sprint(data["reason"]), "8-epoch window") {
			t.Errorf("%s in the window's last epoch: %q", name, last.steps)
		}
	}
	// in the last epoch an item is still counted before it goes to the owner
	last := newStMakeupSharesTestRun(t, 23)
	last.mustRun(t)
	if data := last.newest(StMakeupEventNeedsOwner); data == nil || data["owed_rao"] != stMakeupTestAlpha(3_800).String() {
		t.Errorf("the window's last epoch: %v", data)
	}
}

// A count is kept: a run after it reads no payout again, unless it was counted
// under other terms. One that can't be recorded still serves its own run.
func TestStMakeupRunCountsPayoutsOnce(t *testing.T) {
	fake := newStMakeupSharesTestRun(t, 17)
	fake.concluded = false
	for range 3 {
		fake.mustRun(t)
	}
	if !slices.Equal(fake.counted, []uint64{14, 15}) || len(fake.journal) != 2 || len(fake.kinds()) != 0 {
		t.Fatalf("counted %v, %d records, %q", fake.counted, len(fake.journal), fake.kinds())
	}
	fake.facts.Epochs[15].Shares = stMakeupTestShares(stMakeupTestEntry(), false)
	fake.mustRun(t)
	if !slices.Equal(fake.counted, []uint64{14, 15, 15}) {
		t.Fatalf("under other terms: counted %v", fake.counted)
	}
	fake = newStMakeupSharesTestRun(t, 17)
	fake.concluded, fake.recordFail = false, errors.New("the database is away")
	fake.mustRun(t)
	if got := testutil.ToFloat64(stMakeupOwedRao.WithLabelValues(stMakeupAutomatic)); got != 3_800e9 {
		t.Fatalf("owed %v rao with an unrecorded count", got)
	}
}

// A reference measures while at most three of its payouts, and at most a tenth of
// those that weighted the pool, don't show its terms' share. An epoch handed over
// earlier is read no more.
func TestStMakeupRunWantsAFitReference(t *testing.T) {
	for _, c := range []struct {
		name   string
		ref    stMakeupPayouts
		owner  bool
		reason string
	}{
		{"three misfits", stMakeupPayouts{PoolFleets: 100, Misfits: 3}, false, ""},
		{"three misfits of thirty", stMakeupPayouts{PoolFleets: 20, PoolOnly: 10, FleetsOnly: 70, Misfits: 3}, false, ""},
		{"three misfits of twenty-nine", stMakeupPayouts{PoolFleets: 20, PoolOnly: 9, FleetsOnly: 71, Misfits: 3, FurthestPpm: 512_345}, true, "furthest 512345 millionths"},
		{"the only payout is a misfit", stMakeupPayouts{PoolFleets: 1, FleetsOnly: 99, Misfits: 1, FurthestPpm: 512_345}, true, "furthest 512345 millionths"},
		{"four misfits", stMakeupPayouts{PoolFleets: 100, Misfits: 4, FurthestPpm: 512_345}, true, "furthest 512345 millionths"},
		{"never weighted", stMakeupPayouts{FleetsOnly: 100}, true, "no payout of epoch 14, which epoch 15 is measured by, weighted the pool"},
	} {
		fake := newStMakeupSharesTestRun(t, 17)
		fake.payouts[14] = &c.ref
		needsOwner := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner"))
		for range 2 {
			fake.mustRun(t)
		}
		data := fake.newest(StMakeupEventNeedsOwner)
		if (data != nil) != c.owner || (fake.newest(StMakeupEventToppedUp) != nil) == c.owner {
			t.Errorf("%s: %q", c.name, fake.kinds())
			continue
		}
		if c.owner && (!strings.Contains(fmt.Sprint(data["reason"]), c.reason) || data["ref_payouts"] == nil) {
			t.Errorf("%s: %v", c.name, data)
		}
		// without an amount, only the count of hand-overs tells the owner of it
		if got := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner")) - needsOwner; c.owner && (got != 1 || data["owed_rao"] != "") {
			t.Errorf("%s: %v hand-overs counted, owed %q", c.name, got, data["owed_rao"])
		}
	}
	fake := newStMakeupSharesTestRun(t, 17)
	fake.journal = []*model.StDemandEvent{{Epoch: 15, Kind: StMakeupEventNeedsOwner, Data: map[string]any{"missed_epoch": "15"}}, {Epoch: 15, Kind: StMakeupEventFlagPoolUnfunded, Data: map[string]any{"missed_epoch": "15"}}}
	fake.facts.Epochs[14].Shares = nil
	failures := stMakeupSharesFailures()
	fake.mustRun(t)
	if len(fake.steps) != 0 || len(fake.counted) != 0 || stMakeupSharesFailures() != failures {
		t.Errorf("handed over earlier: %q, counted %v", fake.steps, fake.counted)
	}
}

// An epoch the owner has stays owed the amount it was handed over with: in the runs
// after it, when one of them can't read the epoch's facts, terms or payouts, and
// until the epoch leaves the window. It is handed over, and its payouts are read,
// once.
func TestStMakeupRunKeepsTheOwnersAmount(t *testing.T) {
	owed := func() float64 { return testutil.ToFloat64(stMakeupOwedRao.WithLabelValues(stMakeupOwner)) }
	needsOwner := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner"))
	fake := newStMakeupSharesTestRun(t, 17)
	f := fake.facts.Epochs[15]
	f.CapRao, f.RequiredRao = stMakeupTestAlpha(9_500), stMakeupTestAlpha(9_500)
	// 9,500 and 800, over the automatic limit
	const want = 10_300e9
	for i := range 2 {
		fake.mustRun(t)
		if got := owed(); got != want {
			t.Fatalf("run %d: the owner is owed %v rao, want %v", i+1, got, want)
		}
	}
	for name, unread := range map[string]func(*stMakeupTestRun){
		"the epoch's terms":       func(fake *stMakeupTestRun) { fake.facts.Epochs[15].Shares = nil },
		"the reference's terms":   func(fake *stMakeupTestRun) { fake.facts.Epochs[14].Shares = nil },
		"the reference's deposit": func(fake *stMakeupTestRun) { fake.facts.Epochs[14].DepositedRao = nil },
		"the epoch's deposit":     func(fake *stMakeupTestRun) { fake.facts.Epochs[15].DepositedRao = nil },
		"the recorded counts": func(fake *stMakeupTestRun) {
			fake.journal = slices.DeleteFunc(fake.journal, func(event *model.StDemandEvent) bool { return event.Kind == StMakeupEventCounted })
		},
	} {
		later := newStMakeupSharesTestRun(t, 21)
		later.journal = slices.Clone(fake.journal)
		later.payouts = nil
		unread(later)
		later.mustRun(t)
		if got := owed(); got != want || len(later.counted) != 0 {
			t.Errorf("%s unread: the owner is owed %v rao, want %v, counted %v", name, got, want, later.counted)
		}
	}
	if got := testutil.ToFloat64(stMakeupTopUps.WithLabelValues("needs_owner")) - needsOwner; got != 1 || !slices.Equal(fake.counted, []uint64{14, 15}) {
		t.Errorf("%v hand-overs, counted %v", got, fake.counted)
	}
	// epoch 23 is the last that judges 15
	after := newStMakeupSharesTestRun(t, 24)
	after.journal = fake.journal
	after.mustRun(t)
	if got := owed(); got != 0 {
		t.Errorf("past the window the owner is owed %v rao", got)
	}
}
