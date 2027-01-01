package controller

// st_makeup_flag_test.go — the capture the flag pool beside the make-up
// (st_makeup_flag.go). Every count and amount is invented.

import (
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/model"
)

func stMakeupFlagRecords() float64 {
	return testutil.ToFloat64(stMakeupTopUps.WithLabelValues("flag_pool_unfunded"))
}

// The flag pool captured flag alpha in an epoch.
func (self *stMakeupTestRun) flagCaptured(epoch uint64, flag int64) {
	self.facts.Epochs[epoch].FlagObservedRao = stMakeupTestAlpha(flag)
}

// The journal's records of the flag pool's share, with their epochs.
func (self *stMakeupTestRun) flagRecords() []string {
	records := []string{}
	for _, kind := range self.kinds() {
		if strings.HasPrefix(kind, StMakeupEventFlagPoolUnfunded) {
			records = append(records, kind)
		}
	}
	return records
}

// The first epoch under an entry has no deposit: the flag pool is due its tenth of
// all 100 payouts. The reference captured 1,400 alpha for 100 payouts at 7/10, so a
// whole payout is 20 alpha, and the flag pool's part 200. What it did capture comes
// off. The record is made and alerted once, and the top-up is what it is without it.
func TestStMakeupFlagPoolShareUnderItsFirstEntry(t *testing.T) {
	for _, c := range []struct {
		captured int64
		payouts  stMakeupPayouts
		rest     *big.Int
	}{
		{0, stMakeupPayouts{FleetsOnly: 100}, stMakeupTestAlpha(200)},
		{50, stMakeupPayouts{FleetsOnly: 100}, stMakeupTestAlpha(150)},
		{0, stMakeupPayouts{FleetsOnly: 60, Neither: 40}, stMakeupTestAlpha(200)},
		{200, stMakeupPayouts{FleetsOnly: 100}, nil},
	} {
		without, fake := newStMakeupSharesTestRun(t, 16), newStMakeupSharesTestRun(t, 16)
		without.payouts[15], fake.payouts[15] = &c.payouts, &c.payouts
		fake.flagCaptured(15, c.captured)
		alerted := stMakeupFlagRecords()
		for range 3 {
			without.mustRun(t)
			fake.mustRun(t)
		}
		data := fake.newest(StMakeupEventFlagPoolUnfunded)
		if c.rest == nil {
			if data != nil || stMakeupFlagRecords() != alerted {
				t.Errorf("captured %d: %v", c.captured, data)
			}
		} else if data == nil || data["rest_rao"] != c.rest.String() || data["due_rao"] != stMakeupTestAlpha(200).String() || data["ref_epoch"] != "14" || stMakeupFlagRecords()-alerted != 1 || !slices.Equal(fake.flagRecords(), []string{"makeup_flag_pool_unfunded 15"}) {
			t.Errorf("captured %d: %v, %q", c.captured, data, fake.flagRecords())
		}
		steps := slices.DeleteFunc(slices.Clone(fake.steps), func(step string) bool { return strings.Contains(step, StMakeupEventFlagPoolUnfunded) })
		if !slices.Equal(steps, without.steps) || !slices.Contains(steps, "topup 16 3000000000016") {
			t.Errorf("captured %d: the make-up went\n  %q, without the record\n  %q", c.captured, steps, without.steps)
		}
	}
}

// Between two epochs under the same shares the flag pool is measured by its own
// capture in the reference.
func TestStMakeupFlagPoolShareUnderTheSameShares(t *testing.T) {
	fake := newStMakeupSharesTestRun(t, 17)
	fake.facts.Epochs[15] = stMakeupTestWeighted(15, 900)
	fake.facts.Epochs[15].Shares = stMakeupTestShares(stMakeupTestEntry(), true)
	fake.payouts[15] = &stMakeupPayouts{PoolFleets: 100}
	fake.flagCaptured(15, 220)
	fake.withoutDeposit(16)
	fake.flagCaptured(16, 20)
	fake.mustRun(t)
	if data := fake.newest(StMakeupEventFlagPoolUnfunded); data == nil || data["missed_epoch"] != "16" || data["rest_rao"] != stMakeupTestAlpha(200).String() || data["ref_epoch"] != "15" {
		t.Fatalf("%v, counted %v", data, fake.counted)
	}
}

// An amount that can't be read is waited for only through the next epoch, with a
// failure counted; then the record is made without it. What no later run can
// measure is recorded at once.
func TestStMakeupFlagPoolRecordDoesNotWaitLong(t *testing.T) {
	for name, unread := range map[string]func(*stMakeupTestRun){
		"terms":             func(fake *stMakeupTestRun) { fake.facts.Epochs[15].Shares = nil },
		"payouts":           func(fake *stMakeupTestRun) { delete(fake.payouts, 15) },
		"the flag's record": func(fake *stMakeupTestRun) { fake.facts.Epochs[15].FlagObservedRao = nil },
	} {
		fake := newStMakeupSharesTestRun(t, 16)
		fake.flagCaptured(15, 0)
		unread(fake)
		failures, alerted := stMakeupSharesFailures(), stMakeupFlagRecords()
		fake.mustRun(t)
		if fake.newest(StMakeupEventFlagPoolUnfunded) != nil || stMakeupSharesFailures()-failures != 1 || stMakeupFlagRecords() != alerted {
			t.Errorf("%s, the epoch after: %q, %v failures", name, fake.flagRecords(), stMakeupSharesFailures()-failures)
		}
		later := newStMakeupSharesTestRun(t, 17)
		later.journal = fake.journal
		later.flagCaptured(15, 0)
		unread(later)
		for range 2 {
			later.mustRun(t)
		}
		data := later.newest(StMakeupEventFlagPoolUnfunded)
		if data == nil || data["rest_rao"] != "" || data["unmeasured"] == nil || !slices.Equal(later.flagRecords(), []string{"makeup_flag_pool_unfunded 15"}) || stMakeupFlagRecords()-alerted != 1 {
			t.Errorf("%s, an epoch later: %v, %q", name, data, later.flagRecords())
		}
	}
	unfit := newStMakeupSharesTestRun(t, 16)
	unfit.flagCaptured(15, 0)
	unfit.payouts[14] = &stMakeupPayouts{PoolFleets: 100, Misfits: 4}
	unfit.mustRun(t)
	if data := unfit.newest(StMakeupEventFlagPoolUnfunded); data == nil || data["rest_rao"] != "" {
		t.Errorf("an unfit reference: %v", data)
	}
}

// No record where nothing is to be told: a landed deposit, a zero price, an epoch
// before the flag pool, or terms that give it no share. And a record that can't be
// written is no alert yet, and holds up no top-up.
func TestStMakeupFlagPoolRecordOnlyWhereItHasAShare(t *testing.T) {
	for name, set := range map[string]func(*stMakeupTestRun){
		"a deposit landed":     func(fake *stMakeupTestRun) { fake.facts.Epochs[15].DepositedRao = stMakeupTestAlpha(3_000) },
		"a zero price":         func(fake *stMakeupTestRun) { fake.facts.Epochs[15].ZeroPrice = true },
		"before the flag pool": func(fake *stMakeupTestRun) { fake.facts.FlagPoolEpoch = 16 },
		"no flag pool":         func(fake *stMakeupTestRun) { fake.facts.FlagPoolEpoch = 0 },
		"no entry yet":         func(fake *stMakeupTestRun) { fake.facts.Epochs[15].Shares = stMakeupTestShares(nil, false) },
	} {
		fake := newStMakeupSharesTestRun(t, 17)
		fake.flagCaptured(15, 0)
		set(fake)
		alerted := stMakeupFlagRecords()
		fake.mustRun(t)
		if len(fake.flagRecords()) != 0 || stMakeupFlagRecords() != alerted {
			t.Errorf("%s: %q", name, fake.flagRecords())
		}
	}
	fake := newStMakeupSharesTestRun(t, 16)
	fake.flagCaptured(15, 0)
	fake.recordFail = errors.New("the database is away")
	alerted := stMakeupFlagRecords()
	journal, err := stMakeupReadJournal([]*model.StDemandEvent{})
	if err != nil {
		t.Fatal(err)
	}
	facts := *fake.facts
	facts.Payouts = stMakeupTestPayoutsOf(facts.Epochs)
	fake.run.recordFlagPool(t.Context(), &facts, stMakeupPlanFrom(&facts), journal)
	if journal.flagPool[15] || stMakeupFlagRecords() != alerted {
		t.Error("an unwritten record was alerted")
	}
	fake.recordFail = nil
	fake.run.recordFlagPool(t.Context(), &facts, stMakeupPlanFrom(&facts), journal)
	if !journal.flagPool[15] || stMakeupFlagRecords()-alerted != 1 {
		t.Error("the record was not made once it could be")
	}
}
