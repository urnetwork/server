//go:build sidecar_pending

package computet3

// The recorded payment on the private stack's PostgreSQL 18 (GAMMA-M12-01; QD-1637; CONTRACTS C-49): compute_payout
// made, a payment recorded and read back, the same payment recorded again kept once, a credit marked once, the
// uncredited listed first, and its checks refusing what they exist to refuse.

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
)

// A card payment to Chutes, a TAO payment to Cathedral and gamma's top-up of engy, each recorded and read back; Chutes'
// receipt recorded again writes nothing, while another method under the same reference is another payment; a credit is
// marked once, its first kept; the status lists the uncredited first, then the newest; the table's checks refuse.
func TestComputePaymentMigrationApplies(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		for _, name := range []string{"compute_payout", "compute_payout_reference", "compute_payout_provider_time"} {
			if t3.queryInt(`SELECT count(*) FROM pg_class WHERE relname = $1`, name) != 1 {
				t.Errorf("%s is not in the migrated database", name)
			}
		}
		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		record := func(provider int16, method model.ComputePaymentMethod, reference string, dollars int64, paid time.Time) (*model.ComputePayment, bool) {
			t.Helper()
			payment := &model.ComputePayment{
				PaymentId: sidecar.NewId(), Provider: provider, Method: method, AmountNanoUsd: dollars * model.ComputeCreditNanoUsd,
				Reference: reference, RecordedBy: "operator-a", Reason: "the balance check paged", PaidTime: paid, RecordTime: now,
			}
			written, err := model.ComputePaymentInsert(t3.env, t3.ctx, payment, computeT3TreasuryTextMax)
			if err != nil {
				t.Fatal(err)
			}
			return payment, written
		}
		card, written := record(1, model.ComputePaymentMethodCard, "receipt-0001", 500, now.Add(-3*time.Hour))
		if !written {
			t.Fatal("the card payment was not written")
		}
		tao, _ := record(6, model.ComputePaymentMethodTao, "withdrawal-7", 200, now.Add(-2*time.Hour))
		gamma, _ := record(2, model.ComputePaymentMethodGamma, "0x"+"ab", 995, now.Add(-time.Hour))
		if _, again := record(1, model.ComputePaymentMethodCard, "receipt-0001", 500, now.Add(-3*time.Hour)); again {
			t.Fatal("the same receipt was recorded twice")
		}
		if _, other := record(1, model.ComputePaymentMethodUsdc, "receipt-0001", 50, now.Add(-4*time.Hour)); !other {
			t.Fatal("another method's payment under the same reference was not written")
		}

		read, err := model.ComputePaymentGet(t3.env, t3.ctx, card.PaymentId)
		if err != nil || read == nil || read.Provider != 1 || read.Method != model.ComputePaymentMethodCard || read.AmountNanoUsd != 500*model.ComputeCreditNanoUsd ||
			read.Reference != "receipt-0001" || read.RecordedBy != "operator-a" || read.Reason != "the balance check paged" ||
			!read.PaidTime.Equal(card.PaidTime) || !read.RecordTime.Equal(now) || read.Credited() {
			t.Fatalf("the card payment reads %+v, %v", read, err)
		}
		if missing, err := model.ComputePaymentGet(t3.env, t3.ctx, sidecar.NewId()); err != nil || missing != nil {
			t.Fatalf("no payment reads %+v, %v", missing, err)
		}

		// TAO credited at the provider's own price of TAO, a little under what it cost
		if credited, err := model.ComputePaymentCredit(t3.env, t3.ctx, tao.PaymentId, 198*model.ComputeCreditNanoUsd, now); err != nil || !credited {
			t.Fatalf("the credit: %v, %v", credited, err)
		}
		if credited, err := model.ComputePaymentCredit(t3.env, t3.ctx, tao.PaymentId, 1, now.Add(time.Hour)); err != nil || credited {
			t.Fatalf("a second credit: %v, %v", credited, err)
		}
		if _, err := model.ComputePaymentCredit(t3.env, t3.ctx, sidecar.NewId(), 1, now); !errors.Is(err, model.ErrComputePaymentArgs) {
			t.Fatalf("no payment credited: %v", err)
		}
		if read, err := model.ComputePaymentGet(t3.env, t3.ctx, tao.PaymentId); err != nil || !read.Credited() || *read.CreditedNanoUsd != 198*model.ComputeCreditNanoUsd ||
			!read.CreditedTime.Equal(now) {
			t.Fatalf("the credited payment reads %+v, %v", read, err)
		}

		listed, err := model.ComputePaymentsSince(t3.env, t3.ctx, now.Add(-24*time.Hour), 10)
		if err != nil || len(listed) != 4 {
			t.Fatalf("the payments since: %v, %v", listed, err)
		}
		// uncredited first, newest first: gamma's top-up, the card, the USDC; then the credited TAO
		if listed[0].PaymentId != gamma.PaymentId || listed[1].PaymentId != card.PaymentId || listed[2].Method != model.ComputePaymentMethodUsdc ||
			listed[3].PaymentId != tao.PaymentId {
			t.Fatalf("the status's order: %v", listed)
		}
		if limited, err := model.ComputePaymentsSince(t3.env, t3.ctx, now.Add(-24*time.Hour), 1); err != nil || len(limited) != 1 {
			t.Fatalf("a limit of one: %v, %v", limited, err)
		}

		for label, statement := range map[string]string{
			"an unknown method": `INSERT INTO compute_payout (payment_id, provider, method, amount_nano_usd, reference, recorded_by, reason, paid_time, record_time)
				VALUES ($1, 1, 9, 1, 'r', 'o', 'why', $2, $2)`,
			"nothing paid": `INSERT INTO compute_payout (payment_id, provider, method, amount_nano_usd, reference, recorded_by, reason, paid_time, record_time)
				VALUES ($1, 1, 1, 0, 'r', 'o', 'why', $2, $2)`,
			"no reason": `INSERT INTO compute_payout (payment_id, provider, method, amount_nano_usd, reference, recorded_by, reason, paid_time, record_time)
				VALUES ($1, 1, 1, 1, 'r', 'o', '', $2, $2)`,
			"a credit with no dollars": `INSERT INTO compute_payout (payment_id, provider, method, amount_nano_usd, reference, recorded_by, reason, paid_time, record_time,
					credited_time) VALUES ($1, 1, 1, 1, 'r', 'o', 'why', $2, $2, $2)`,
			"no provider": `INSERT INTO compute_payout (payment_id, provider, method, amount_nano_usd, reference, recorded_by, reason, paid_time, record_time)
				VALUES ($1, 0, 1, 1, 'r', 'o', 'why', $2, $2)`,
		} {
			if err := t3.exec(statement, sidecar.NewId(), now); !computeT3SqlState(err, "23514") {
				t.Errorf("%s: %v", label, err)
			}
		}
		if _, err := model.ComputePaymentInsert(t3.env, t3.ctx, &model.ComputePayment{PaymentId: sidecar.NewId(), Provider: 1}, computeT3TreasuryTextMax); !errors.Is(err, model.ErrComputePaymentArgs) {
			t.Fatalf("a payment with nothing in it: %v", err)
		}
	})
}
