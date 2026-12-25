//go:build sidecar_pending

// A suspended network's hosted storage on the private stack's PostgreSQL and Redis with a fake clock
// (DESIGN-SECOND-PASS.md §48.11's "When the balance runs out", D-TIER-25, Q-TIER-22; tier-storage-suspend-warnings):
// from server's hourly sample of the hosted store, compute_storage's warnings go out at 14, 7 and 1 days before the
// day 30 days after the suspension, each once, owed to the billing contacts and hinted to the devices, the account
// keeping the shortest lead sent; the balance route answers the day while suspended; a top-up forgets the warnings and
// deletes nothing; a later suspension warns afresh, a lead its job passed over never sent late; and a chargeback's
// suspension dates the day from itself.
package computet3

import (
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// The network's hosted bytes as network_quota_state holds them, on an active compute tier, so server's sample names
// it.
func (self *computeT3Renewing) hostedOnCredits(storedByteCount int64) {
	self.t3.t.Helper()
	self.t3.noStorageIncluded()
	self.t3.mustExec(`
		INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over)
		VALUES ($1, $2, false)
		ON CONFLICT (network_id) DO UPDATE SET stored_byte_count = EXCLUDED.stored_byte_count
	`, self.networkId, storedByteCount)
	now := self.clock.Now().UTC()
	self.t3.mustExec(`
		INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
	`, self.networkId, int16(model.ComputeTierLevelMini), int16(model.ComputeMarketStripe), "sub_synthetic_"+self.networkId.String(),
		now, now.AddDate(0, 3, 0), int16(model.ComputeTierStateActive))
}

// The account's state set at the fake clock's now, as compute_suspend sets it.
func (self *computeT3Renewing) setState(state model.ComputeAccountState) {
	self.t3.t.Helper()
	err := self.t3.db.Tx(self.t3.ctx, func(tx operator.DbTx) error {
		_, err := model.ComputeAccountStateSetInTx(self.env, self.t3.ctx, tx, self.networkId, state, 0, self.clock.Now())
		return err
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
}

// The account's state time in Unix ms, and its shortest lead sent, -1 for none.
func (self *computeT3Renewing) storageWarned() (stateTimeMs int64, warnedLeadDays int64) {
	self.t3.t.Helper()
	stateTimeMs = self.t3.queryInt(`SELECT coalesce((extract(epoch FROM state_time) * 1000)::bigint, -1) FROM compute_account WHERE network_id = $1`, self.networkId)
	warnedLeadDays = self.t3.queryInt(`SELECT coalesce(storage_warned_lead_days, -1)::bigint FROM compute_account WHERE network_id = $1`, self.networkId)
	return
}

// One hour's warnings over server's whole sample, as compute_storage runs them after its charges.
func (self *computeT3Renewing) warnRun() *controller.ComputeStorageSuspendWarnResult {
	self.t3.t.Helper()
	samples := []*controller.ComputeStorageSample{}
	var after *operator.Id
	for {
		page, err := computeT3StorageSampler{}.StorageSample(self.t3.ctx, after, self.settings.StorageSamplePageSize)
		if err != nil {
			self.t3.t.Fatal(err)
		}
		samples = append(samples, page...)
		if len(page) < self.settings.StorageSamplePageSize {
			break
		}
		last := page[len(page)-1].NetworkId
		after = &last
	}
	result, err := controller.ComputeStorageSuspendWarnRun(self.env, self.t3.ctx, self.settings, samples)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return result
}

// The storage warnings owed the network so far, in order.
func (self *computeT3Renewing) storageNotices() []*controller.ComputeNotice {
	computeT3Notifier.stateLock.Lock()
	defer computeT3Notifier.stateLock.Unlock()
	notices := []*controller.ComputeNotice{}
	for _, notice := range computeT3Notifier.notices[self.networkId] {
		if notice.Kind == controller.ComputeNoticeStorageDelete {
			notices = append(notices, notice)
		}
	}
	return notices
}

// The balance route's deletion day, nil where it answers none.
func (self *computeT3Renewing) balanceDeleteTime() *time.Time {
	self.t3.t.Helper()
	balance, err := controller.ComputeBalanceOf(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return balance.StorageDeleteTime
}

// The warnings go out at 14, 7 and 1 days before the day, each once with its day and bytes, the devices hinted; the
// balance route answers the day; a top-up forgets them, deleting nothing; a later suspension warns afresh under keys of
// its own, its passed-over 14-day lead never sent.
func TestComputeStorageSuspendWarnsAtEachLead(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3States(t3)
		// a person can bring a hosted store home since before this suspension, so the days count from itself
		dana.settings.StorageMoveHomeTime = dana.clock.Now().Add(-time.Hour)
		const stored = int64(120_000_000_000)
		dana.hostedOnCredits(stored)
		suspendedAt := dana.clock.Now()
		dana.setState(model.ComputeAccountStateSuspended)
		day := suspendedAt.Add(30 * 24 * time.Hour)
		if stateTimeMs, warned := dana.storageWarned(); stateTimeMs != suspendedAt.UnixMilli() || warned != -1 {
			t.Fatalf("at suspension: state time %d, warned %d", stateTimeMs, warned)
		}
		if deleteTime := dana.balanceDeleteTime(); deleteTime == nil || !deleteTime.Equal(day) {
			t.Fatalf("the balance route's day: %v, want %v", deleteTime, day)
		}

		dana.clock.Advance(time.Hour)
		if result := dana.warnRun(); result.SuspendedCount != 1 || result.WarnedCount != 0 || len(dana.storageNotices()) != 0 {
			t.Fatalf("an hour in: %+v", result)
		}
		hints := computeT3Notifier.hintCount(dana.networkId)
		for i, lead := range []struct {
			at   time.Time
			days int
		}{
			{at: day.Add(-14 * 24 * time.Hour), days: 14},
			{at: day.Add(-7*24*time.Hour + time.Hour), days: 7},
			{at: day.Add(-24 * time.Hour), days: 1},
		} {
			dana.clock.AdvanceTo(lead.at)
			if result := dana.warnRun(); result.WarnedCount != 1 {
				t.Fatalf("the %d-day lead: %+v", lead.days, result)
			}
			notices := dana.storageNotices()
			if len(notices) != i+1 {
				t.Fatalf("%d warnings after the %d-day lead", len(notices), lead.days)
			}
			notice := notices[i]
			if notice.LeadDays != lead.days || notice.DeleteTime == nil || !notice.DeleteTime.Equal(day) || notice.StoredByteCount != stored {
				t.Errorf("the %d-day warning: %+v", lead.days, notice)
			}
			if _, warned := dana.storageWarned(); warned != int64(lead.days) {
				t.Errorf("the account keeps lead %d after the %d-day warning", warned, lead.days)
			}
			if got := computeT3Notifier.hintCount(dana.networkId); got != hints+i+1 {
				t.Errorf("%d hints after the %d-day warning", got, lead.days)
			}
			// a second run in the hour owes nothing more
			if again := dana.warnRun(); again.WarnedCount != 0 || len(dana.storageNotices()) != i+1 {
				t.Errorf("a rerun after the %d-day lead: %+v", lead.days, again)
			}
		}
		dana.clock.AdvanceTo(day.Add(time.Hour))
		if result := dana.warnRun(); result.WarnedCount != 0 {
			t.Errorf("past the day: %+v", result)
		}
		if deleteTime := dana.balanceDeleteTime(); deleteTime == nil || !deleteTime.Equal(day) {
			t.Errorf("past the day the balance route answers %v", deleteTime)
		}
		// The warning pass itself cannot delete or change the hosted count.
		if count := t3.queryInt(`SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1`, dana.networkId); count != stored {
			t.Errorf("the hosted count is %d", count)
		}

		// A later top-up forgets the completion receipt as well as the
		// warnings. A second suspension must have its own independent run.
		t3.mustExec(`UPDATE compute_account SET storage_deleted_time = $2 WHERE network_id = $1`, dana.networkId, dana.clock.Now())
		dana.setState(model.ComputeAccountStateActive)
		if t3.queryInt(`SELECT count(*) FROM compute_account WHERE network_id = $1 AND storage_deleted_time IS NOT NULL`, dana.networkId) != 0 {
			t.Fatal("top-up kept the old suspension's completion receipt")
		}
		if _, warned := dana.storageWarned(); warned != -1 {
			t.Errorf("after a top-up the account keeps lead %d", warned)
		}
		if deleteTime := dana.balanceDeleteTime(); deleteTime != nil {
			t.Errorf("an active account answers a day: %v", deleteTime)
		}
		if result := dana.warnRun(); result.SuspendedCount != 0 || result.WarnedCount != 0 {
			t.Errorf("an active account's run: %+v", result)
		}

		// a later suspension counts from itself; a run that first reaches it 5 days before its day sends the 7-day
		// lead, naming 5 days, and never the 14-day one
		resuspendedAt := dana.clock.Now()
		dana.setState(model.ComputeAccountStateSuspended)
		resuspendedDay := resuspendedAt.Add(30 * 24 * time.Hour)
		dana.clock.AdvanceTo(resuspendedDay.Add(-5 * 24 * time.Hour))
		if result := dana.warnRun(); result.WarnedCount != 1 {
			t.Fatalf("the late run: %+v", result)
		}
		notices := dana.storageNotices()
		if len(notices) != 4 {
			t.Fatalf("%d warnings after the later suspension's first", len(notices))
		}
		late := notices[3]
		if late.LeadDays != 5 || late.DeleteTime == nil || !late.DeleteTime.Equal(resuspendedDay) || late.Key == notices[1].Key {
			t.Errorf("the late warning: %+v", late)
		}
		if _, warned := dana.storageWarned(); warned != 7 {
			t.Errorf("the late warning keeps lead %d", warned)
		}
	})
}

// By default nobody can bring a hosted store home, so a suspended network's stays: no run of its 60 days owes a warning
// or hints a device of one, and the balance route answers no day (owner decision 1203).
func TestComputeStorageSuspendStaysWithoutTheMoveHome(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3States(t3)
		const stored = int64(120_000_000_000)
		dana.hostedOnCredits(stored)
		dana.setState(model.ComputeAccountStateSuspended)
		hints := computeT3Notifier.hintCount(dana.networkId)
		for day := range 60 {
			if result := dana.warnRun(); result.SuspendedCount != 1 || result.WarnedCount != 0 {
				t.Fatalf("day %d: %+v", day, result)
			}
			if deleteTime := dana.balanceDeleteTime(); deleteTime != nil {
				t.Fatalf("day %d: the balance route answers %v", day, deleteTime)
			}
			dana.clock.Advance(24 * time.Hour)
		}
		if _, warned := dana.storageWarned(); warned != -1 || len(dana.storageNotices()) != 0 {
			t.Errorf("the account keeps lead %d, with %d warnings owed", warned, len(dana.storageNotices()))
		}
		if got := computeT3Notifier.hintCount(dana.networkId); got != hints {
			t.Errorf("%d hints without a warning", got-hints)
		}
		if count := t3.queryInt(`SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1`, dana.networkId); count != stored {
			t.Errorf("the hosted count is %d", count)
		}
	})
}

// A suspension that outlasts the 30 days its reserve pays is charged for no hour that ends later (owner decisions 1203
// and 1236): the sample still names the network, so its reserve is not released, which could end the suspension by
// itself, and the hour after the suspension is charged again.
func TestComputeStorageSuspendIsNotChargedPastItsReserve(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3States(t3)
		const stored = int64(120_000_000_000)
		dana.hostedOnCredits(stored)
		charge := func() *controller.ComputeStorageChargeResult {
			t.Helper()
			result, err := controller.ComputeStorageCharge(dana.env, t3.ctx, dana.settings, computeT3StorageSampler{})
			if err != nil || result.SampledCount != 1 || result.ReleasedCount != 0 {
				t.Fatalf("the run at %v: %+v, %v", dana.clock.Now(), result, err)
			}
			return result
		}
		reserved := func() *model.ComputeReserve {
			t.Helper()
			var reserve *model.ComputeReserve
			err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
				var err error
				reserve, err = model.ComputeStorageReserveInTx(dana.env, t3.ctx, tx, dana.networkId)
				return err
			})
			if err != nil || reserve == nil {
				t.Fatalf("the reserve: %+v, %v", reserve, err)
			}
			return reserve
		}
		book := func() int {
			t.Helper()
			result, err := controller.ComputeBook(dana.env, t3.ctx, dana.settings, model.ComputeOpShard(dana.settings, dana.networkId))
			if err != nil {
				t.Fatalf("the booking at %v: %v", dana.clock.Now(), err)
			}
			return result.BookedCount
		}
		if result := charge(); result.WrittenCount != 1 {
			t.Fatalf("before the suspension: %+v", result)
		}
		if booked := book(); booked != 1 {
			t.Fatalf("%d booked before the suspension", booked)
		}
		held := reserved()
		if want := dana.settings.StorageRetentionTargetNanoUsd(stored); held.AmountNanoUsd != want {
			t.Fatalf("the reserve holds %d, want %d", held.AmountNanoUsd, want)
		}

		dana.setState(model.ComputeAccountStateSuspended)
		dana.clock.Advance(30 * 24 * time.Hour)
		last := charge()
		if last.WrittenCount != 1 || last.CarriedCount != 0 || last.AmountNanoUsd <= 0 {
			t.Errorf("the last hour the reserve pays: %+v", last)
		}
		for _, later := range []time.Duration{time.Hour, 24 * time.Hour, 365 * 24 * time.Hour} {
			dana.clock.Advance(later)
			if result := charge(); result.WrittenCount != 0 || result.CarriedCount != 1 || result.AmountNanoUsd != 0 {
				t.Errorf("%v later: %+v", later, result)
			}
		}
		// what is booked of all these runs is the last hour alone, and the reserve pays that hour and no other
		if booked := book(); booked != 1 {
			t.Errorf("%d booked of the suspension's hours", booked)
		}
		got := reserved()
		if drawn := got.DrawnNanoUsd - held.DrawnNanoUsd; drawn != last.AmountNanoUsd {
			t.Errorf("the suspension's hours drew %d of the reserve, want the last hour's %d", drawn, last.AmountNanoUsd)
		}
		if got.AmountNanoUsd < held.AmountNanoUsd-last.AmountNanoUsd {
			t.Errorf("the reserve holds %d after the suspension's hours, %d before", got.AmountNanoUsd, held.AmountNanoUsd)
		}

		dana.setState(model.ComputeAccountStateActive)
		dana.clock.Advance(time.Hour)
		if result := charge(); result.WrittenCount != 1 || result.CarriedCount != 0 || book() != 1 {
			t.Errorf("after the suspension: %+v", result)
		}
	})
}

// A chargeback's suspension, which moves the account with its reversal, dates the day from itself and forgets earlier
// warnings; a move that sets no state keeps both.
func TestComputeStorageChargebackSuspensionDatesItsDay(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3States(t3)
		dana.setState(model.ComputeAccountStateSuspended)
		err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			return model.ComputeStorageWarnedSetInTx(dana.env, t3.ctx, tx, dana.networkId, dana.clock.Now(), 14, dana.clock.Now())
		})
		if err != nil {
			t.Fatal(err)
		}
		dana.clock.Advance(time.Hour)
		dana.setState(model.ComputeAccountStateActive)
		dana.clock.Advance(time.Hour)
		move := func(state *model.ComputeAccountState) {
			t.Helper()
			err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
				_, err := model.ComputeAccountMoveInTx(dana.env, t3.ctx, tx, dana.networkId, 0, state, dana.clock.Now())
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		suspended := model.ComputeAccountStateSuspended
		chargebackAt := dana.clock.Now()
		move(&suspended)
		if stateTimeMs, warned := dana.storageWarned(); stateTimeMs != chargebackAt.UnixMilli() || warned != -1 {
			t.Fatalf("after the chargeback: state time %d, warned %d", stateTimeMs, warned)
		}
		err = t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			return model.ComputeStorageWarnedSetInTx(dana.env, t3.ctx, tx, dana.networkId, chargebackAt, 7, dana.clock.Now())
		})
		if err != nil {
			t.Fatal(err)
		}
		dana.clock.Advance(time.Hour)
		move(nil)
		if stateTimeMs, warned := dana.storageWarned(); stateTimeMs != chargebackAt.UnixMilli() || warned != 7 {
			t.Errorf("a move with no state: state time %d, warned %d", stateTimeMs, warned)
		}
		// a warning for a suspension that no longer stands is refused
		err = t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			return model.ComputeStorageWarnedSetInTx(dana.env, t3.ctx, tx, dana.networkId, chargebackAt.Add(-time.Hour), 1, dana.clock.Now())
		})
		if err == nil {
			t.Error("a warning for another suspension was written")
		}
	})
}
