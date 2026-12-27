//go:build sidecar_pending

package computet3

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/core"
)

// The provider report's rows for one provider and two closed days.
type computeT3ReconcileFixture struct {
	*computeT3
	job      *computeservice.ComputeReconcileRun
	clock    *sidecartest.FakeClock
	metrics  *sidecartest.FakeMetrics
	provider int16
	day      time.Time
}

func newComputeT3ReconcileFixture(t3 *computeT3) *computeT3ReconcileFixture {
	t3.t.Helper()
	// a Saturday, so the next day closes the ISO week
	day := time.Date(2026, time.November, 28, 0, 0, 0, 0, time.UTC)
	// the first day it is compared from, on Sunday
	clock := sidecartest.NewFakeClock(day.AddDate(0, 0, 1).Add(computeservice.DefaultGammaReconcileSettings().TimeOfDay))
	metrics := sidecartest.NewFakeMetrics(nil)
	env, err := core.NewEnv(&sidecar.ServiceHost{Redis: t3.redis, Clock: clock, Metrics: metrics}, &core.Grants{Db: true})
	if err != nil {
		t3.t.Fatal(err)
	}
	if err := model.ComputeChargePartitionsEnsure(env, t3.ctx, []time.Time{day, day.AddDate(0, 0, 1)}); err != nil {
		t3.t.Fatal(err)
	}
	config, err := computeservice.ParseGammaTreasuryConfig([]byte("providers:\n  lium:\n    method: manual\n    floor_usd: 1\n"), nil)
	if err != nil {
		t3.t.Fatal(err)
	}
	job, err := computeservice.NewComputeReconcileRun(&computeservice.ComputeReconcileRunArgs{Env: env, Config: config, Clock: clock})
	if err != nil {
		t3.t.Fatal(err)
	}
	return &computeT3ReconcileFixture{
		computeT3: t3, metrics: metrics, provider: int16(computeservice.ComputeProviderCodeLium), day: day, job: job, clock: clock,
	}
}

func (self *computeT3ReconcileFixture) charge(at time.Time, cost int64) {
	self.t.Helper()
	self.mustExec(`INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units,
		amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
		VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, $7, $7, 0, $8, $8, $8)`,
		sidecar.NewId(), sidecar.NewId(), int16(model.ComputeChargeKindInference), sidecar.NewId(), sidecar.NewId(), self.provider, cost, at)
}

func (self *computeT3ReconcileFixture) balance(at time.Time, amount int64) {
	self.t.Helper()
	wrote, err := model.ComputeProviderLedgerAppend(self.env, self.ctx, &model.ComputeProviderLedgerEntry{
		EntryId: sidecar.NewId(), Provider: self.provider, Kind: model.ComputeProviderLedgerBalance, EntryTime: at, AmountNanoUsd: amount,
	}, computeT3TreasuryTextMax)
	if err != nil || !wrote {
		self.t.Fatalf("record the balance read at %s: %t, %v", at, wrote, err)
	}
}

func (self *computeT3ReconcileFixture) pay(reference string, at time.Time, amount int64) *model.ComputePayment {
	self.t.Helper()
	payment := &model.ComputePayment{
		PaymentId: sidecar.NewId(), Provider: self.provider, Method: model.ComputePaymentMethodUsdc, AmountNanoUsd: amount,
		Reference: reference, RecordedBy: "fixture-operator", Reason: "fixture funding", PaidTime: at, RecordTime: at,
	}
	if wrote, err := model.ComputePaymentInsert(self.env, self.ctx, payment, computeT3TreasuryTextMax); err != nil || !wrote {
		self.t.Fatalf("record payment %s: %t, %v", reference, wrote, err)
	}
	return payment
}

func (self *computeT3ReconcileFixture) credit(payment *model.ComputePayment, at time.Time) {
	self.t.Helper()
	if wrote, err := model.ComputePaymentCredit(self.env, self.ctx, payment.PaymentId, payment.AmountNanoUsd, at); err != nil || !wrote {
		self.t.Fatalf("credit payment %s: %t, %v", payment.Reference, wrote, err)
	}
}

// The reads on either side of a midnight at which the balance stood at amount.
func (self *computeT3ReconcileFixture) midnight(at time.Time, amount int64) {
	self.t.Helper()
	self.balance(at, amount)
	self.balance(at.Add(time.Minute), amount)
}

// A provider without a bill export is compared by the balance the hourly check read around the day's two midnights. The
// gap past 1% opens one review however often the day runs, the week's margin is reported once Sunday closes, and a day
// that balances clears the gap. The gauges are set by Publish, from the newest day due.
func TestComputeReconcileJobReviewsAndPagesAGap(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		f := newComputeT3ReconcileFixture(t3)
		usd := model.ComputeCreditNanoUsd
		sunday := f.day.AddDate(0, 0, 1)
		f.charge(f.day.Add(time.Hour), 6*usd)
		f.charge(f.day.Add(20*time.Hour), 4*usd)
		f.charge(sunday.Add(time.Hour), 10*usd)
		f.midnight(f.day, 50*usd)
		f.credit(f.pay("fixture-topup", f.day.Add(2*time.Hour), 18*usd), f.day.Add(3*time.Hour))
		// $10.20 fell, not the $10 charged, then a day that agrees
		f.midnight(sunday, 50*usd+18*usd-10*usd-usd/5)
		f.midnight(sunday.AddDate(0, 0, 1), 50*usd+18*usd-20*usd-usd/5)

		lium := string(computeservice.ComputeProviderIdLium)
		for range 2 {
			if err := f.job.Run(f.ctx, f.day); err != nil {
				f.t.Fatal(err)
			}
		}
		if err := f.job.Publish(f.ctx); err != nil {
			f.t.Fatal(err)
		}
		if gap := f.metrics.Value(computeservice.ComputeReconcileGapMetric, lium); gap < 0.0199 || 0.0201 < gap {
			f.t.Fatalf("the day's gap gauge is %v, want 2%%", gap)
		}
		reviews := f.queryInt(`SELECT count(*) FROM compute_provider_ledger WHERE provider = $1 AND kind = $2 AND day = $3::date
			AND amount_nano_usd = $4 AND reviewed_time IS NULL`,
			f.provider, int16(model.ComputeProviderLedgerReview), f.day.Format(time.DateOnly), usd/5)
		if reviews != 1 {
			f.t.Fatalf("%d open reviews of the gap, want one", reviews)
		}
		f.clock.Advance(24 * time.Hour)
		if err := f.job.Run(f.ctx, sunday); err != nil {
			f.t.Fatal(err)
		}
		if err := f.job.Publish(f.ctx); err != nil {
			f.t.Fatal(err)
		}
		if gap := f.metrics.Value(computeservice.ComputeReconcileGapMetric, lium); gap != 0 {
			f.t.Fatalf("a day that balances left the gap gauge at %v", gap)
		}
		// $20 charged and $18 paid over the week
		if margin := f.metrics.Value(computeservice.ComputeReconcileMarginMetric, lium); margin < 0.0999 || 0.1001 < margin {
			f.t.Fatalf("the week's margin gauge is %v, want 10%%", margin)
		}
		if count := f.queryInt(`SELECT count(*) FROM compute_provider_ledger WHERE kind = $1`, int16(model.ComputeProviderLedgerReview)); count != 1 {
			f.t.Fatalf("%d reviews after a day that balances, want one", count)
		}
	})
}

// The fall of a balance is a bill only when each midnight was read on both sides and every payment made by then is
// credited: the balance at a midnight is taken between its two reads, and a credit counts for the day it reached the
// provider's balance on.
func TestComputeProviderBalanceDayNeedsSettledCredits(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		f := newComputeT3ReconcileFixture(t3)
		usd := model.ComputeCreditNanoUsd
		end := f.day.AddDate(0, 0, 1)
		maxGap := computeservice.DefaultGammaReconcileSettings().BalanceReadMaxGap
		read := func(day time.Time) *model.ComputeProviderBalanceDay {
			f.t.Helper()
			balances, err := model.ComputeProviderBalanceDayRead(f.env, f.ctx, f.provider, day, maxGap)
			if err != nil {
				f.t.Fatal(err)
			}
			return balances
		}
		requireNone := func(why string, day time.Time) {
			f.t.Helper()
			if balances := read(day); balances != nil {
				f.t.Fatalf("%s gave %+v", why, balances)
			}
		}
		requireDay := func(why string, want model.ComputeProviderBalanceDay) {
			f.t.Helper()
			if balances := read(f.day); balances == nil || *balances != want {
				f.t.Fatalf("%s: the day's balances are %+v, want %+v", why, balances, want)
			}
		}
		f.balance(f.day.Add(-maxGap).Add(-time.Second), 30*usd)
		f.balance(f.day.Add(time.Minute), 29*usd)
		f.balance(end.Add(-time.Minute), 21*usd)
		requireNone("a day with no read after it", f.day)
		f.balance(end.Add(time.Minute), 19*usd)
		requireNone("a day whose opening read is too old", f.day)
		requireNone("the next day, whose end nobody read", end)
		f.balance(f.day.Add(-time.Minute), 29*usd)
		// halfway between the two reads of its end
		requireDay("both midnights read", model.ComputeProviderBalanceDay{OpeningNanoUsd: 29 * usd, ClosingNanoUsd: 20 * usd})
		payment := f.pay("fixture-late-credit", f.day.Add(time.Hour), 5*usd)
		requireNone("a payment the provider has not credited", f.day)
		f.credit(payment, end.Add(time.Hour))
		requireDay("a credit after the closing read", model.ComputeProviderBalanceDay{OpeningNanoUsd: 29 * usd, ClosingNanoUsd: 20 * usd})
		settled := f.pay("fixture-credit", f.day.Add(2*time.Hour), 3*usd)
		f.credit(settled, f.day.Add(3*time.Hour))
		requireDay("a credit on the day", model.ComputeProviderBalanceDay{OpeningNanoUsd: 29 * usd, ClosingNanoUsd: 20 * usd, CreditedNanoUsd: 3 * usd})
		// the nearer read, above the one before it with no credit to say why
		f.balance(f.day.Add(time.Second), 40*usd)
		requireNone("a balance that rose by itself across a midnight", f.day)
	})
}
