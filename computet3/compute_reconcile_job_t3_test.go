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
	job      computeservice.ComputeProviderReconcileJob
	metrics  *sidecartest.FakeMetrics
	provider int16
	day      time.Time
}

func newComputeT3ReconcileFixture(t3 *computeT3) *computeT3ReconcileFixture {
	t3.t.Helper()
	// a Saturday, so the next day closes the ISO week
	day := time.Date(2026, time.November, 28, 0, 0, 0, 0, time.UTC)
	clock := sidecartest.NewFakeClock(day.Add(52 * time.Hour))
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
	return &computeT3ReconcileFixture{
		computeT3: t3, metrics: metrics, provider: int16(computeservice.ComputeProviderCodeLium), day: day,
		job: computeservice.ComputeProviderReconcileJob{Env: env, Config: config, Clock: clock},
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

// A provider without a bill export is compared by the balance the hourly check read at the day's two midnights. The gap
// past 1% opens one review however often the day runs, the week's margin is reported once Sunday closes, and a day that
// balances clears the gap.
func TestComputeReconcileJobReviewsAndPagesAGap(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		f := newComputeT3ReconcileFixture(t3)
		usd := model.ComputeCreditNanoUsd
		sunday := f.day.AddDate(0, 0, 1)
		f.charge(f.day.Add(time.Hour), 6*usd)
		f.charge(f.day.Add(20*time.Hour), 4*usd)
		f.charge(sunday.Add(time.Hour), 10*usd)
		f.balance(f.day.Add(-time.Minute), 50*usd)
		f.credit(f.pay("fixture-topup", f.day.Add(2*time.Hour), 18*usd), f.day.Add(3*time.Hour))
		// $10.20 fell, not the $10 charged, then a day that agrees
		f.balance(sunday, 50*usd+18*usd-10*usd-usd/5)
		f.balance(sunday.AddDate(0, 0, 1), 50*usd+18*usd-20*usd-usd/5)

		lium := string(computeservice.ComputeProviderIdLium)
		for range 2 {
			if err := f.job.Run(f.ctx, f.day); err != nil {
				f.t.Fatal(err)
			}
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
		if err := f.job.Run(f.ctx, sunday); err != nil {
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

// The fall of a balance is a bill only when both midnights were read and every credit between them is known.
func TestComputeProviderBalanceDayNeedsSettledCredits(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		f := newComputeT3ReconcileFixture(t3)
		usd := model.ComputeCreditNanoUsd
		end := f.day.AddDate(0, 0, 1)
		maxAge := computeservice.DefaultGammaReconcileSettings().BalanceReadMaxAge
		read := func() *model.ComputeProviderBalanceDay {
			f.t.Helper()
			balances, err := model.ComputeProviderBalanceDayOf(f.env, f.ctx, f.provider, f.day, maxAge)
			if err != nil {
				f.t.Fatal(err)
			}
			return balances
		}
		requireNone := func(why string) {
			f.t.Helper()
			if balances := read(); balances != nil {
				f.t.Fatalf("%s gave %+v", why, balances)
			}
		}
		f.balance(f.day.Add(-maxAge), 30*usd)
		f.balance(f.day.Add(time.Second), 29*usd)
		f.balance(end.Add(-time.Minute), 20*usd)
		requireNone("a day whose opening read is too old")
		f.balance(f.day.Add(-maxAge).Add(time.Second), 28*usd)
		if balances := read(); balances == nil || *balances != (model.ComputeProviderBalanceDay{OpeningNanoUsd: 28 * usd, ClosingNanoUsd: 20 * usd}) {
			f.t.Fatalf("the day's balances are %+v", balances)
		}
		payment := f.pay("fixture-late-credit", f.day.Add(time.Hour), 5*usd)
		requireNone("a payment the provider has not credited")
		f.credit(payment, end)
		requireNone("a credit recorded after the closing read")
		settled := f.pay("fixture-credit", f.day.Add(2*time.Hour), 3*usd)
		f.credit(settled, f.day.Add(3*time.Hour))
		f.balance(end, 21*usd)
		if balances := read(); balances == nil || *balances != (model.ComputeProviderBalanceDay{
			OpeningNanoUsd: 28 * usd, ClosingNanoUsd: 21 * usd, CreditedNanoUsd: 8 * usd,
		}) {
			f.t.Fatalf("the credited day's balances are %+v", balances)
		}
	})
}
