//go:build sidecar_pending

package computet3

// GAMMA's part of MG-C2 on the private stack's PostgreSQL 18 (GAMMA-M12-01; DESIGN-COMPUTE §10, §14.4): its tables and
// indexes made and no deposit table, no column naming a user, network or device, the checks refusing what they exist
// to refuse, the ledger's balance reads with each provider's newest, one review a provider and UTC day and its close,
// a top-up's steps read back, and the treasury's forecast reading the charges at cost by provider and UTC day.

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// The treasury's text bound, as its settings default it.
var computeT3TreasuryTextMax = computeservice.DefaultGammaTreasurySettings().RecordTextMaxByteCount

// Each step makes the table or index its id names, and nothing makes a deposit table; no column of the three names a
// subject; each check refuses its row.
func TestComputeGammaMigrationsApply(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		for _, step := range model.ComputeGammaMigrations() {
			if t3.queryInt(`SELECT count(*) FROM pg_class WHERE relname = $1 AND relkind::text = ANY('{r,i}'::text[])`, step.Id) != 1 {
				t.Errorf("%s is not in the migrated database", step.Id)
			}
		}
		if t3.queryInt(`SELECT count(*) FROM pg_class WHERE relname = 'compute_gamma_deposit'`) != 0 {
			t.Error("a deposit table was made")
		}
		if subjects := t3.queryInt(`
			SELECT count(*) FROM information_schema.columns
			WHERE table_name = ANY('{compute_provider_ledger,compute_gamma_op,compute_payout}'::text[])
				AND column_name ~ '(user|network|sidecar|device|client|agent|member|address)'
		`); subjects != 0 {
			t.Errorf("%d treasury columns name a subject", subjects)
		}

		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		// the ledger's checks: a review names its day and note, a balance neither, a closed review its reference
		for label, statement := range map[string]string{
			"a review with no day":      `INSERT INTO compute_provider_ledger (entry_id, provider, kind, entry_time, amount_nano_usd, note) VALUES ($1, 2, 2, $2, 1, 'gap')`,
			"a balance with a day":      `INSERT INTO compute_provider_ledger (entry_id, provider, kind, entry_time, amount_nano_usd, day) VALUES ($1, 2, 1, $2, 1, '2026-11-19')`,
			"a close with no reference": `INSERT INTO compute_provider_ledger (entry_id, provider, kind, entry_time, amount_nano_usd, day, note, reviewed_time) VALUES ($1, 2, 2, $2, 1, '2026-11-19', 'gap', $2)`,
			"no provider":               `INSERT INTO compute_provider_ledger (entry_id, provider, kind, entry_time, amount_nano_usd) VALUES ($1, 0, 1, $2, 1)`,
			"an unknown kind":           `INSERT INTO compute_provider_ledger (entry_id, provider, kind, entry_time, amount_nano_usd) VALUES ($1, 2, 3, $2, 1)`,
		} {
			if err := t3.exec(statement, sidecar.NewId(), now); !computeT3SqlState(err, "23514") {
				t.Errorf("%s: %v", label, err)
			}
		}
		// the steps' checks: a mint not final, a spend's short hotkey, a negative TAO, a buy with no venue
		for label, statement := range map[string]string{
			"a mint not final": `INSERT INTO compute_gamma_op (op_id, payment_id, provider, kind, op_time, netuid, hotkey, coldkey, tao_rao, gamma_units)
				VALUES ($1, $1, 2, 3, $2, 53, decode(repeat('ab', 32), 'hex'), decode(repeat('cd', 32), 'hex'), 1, 1)`,
			"a short hotkey": `INSERT INTO compute_gamma_op (op_id, payment_id, provider, kind, op_time, netuid, hotkey, service, gamma_units, block_number, extrinsic_hash)
				VALUES ($1, $1, 2, 5, $2, 53, decode('ab', 'hex'), decode(repeat('cd', 32), 'hex'), 1, 1, decode(repeat('ef', 32), 'hex'))`,
			"a negative TAO": `INSERT INTO compute_gamma_op (op_id, payment_id, provider, kind, op_time, venue, venue_ref, tao_rao, coldkey)
				VALUES ($1, $1, 2, 2, $2, 1, 'w-1', -1, decode(repeat('cd', 32), 'hex'))`,
			"a buy with no venue": `INSERT INTO compute_gamma_op (op_id, payment_id, provider, kind, op_time, tao_rao, amount_nano_usd, price_nano_usd)
				VALUES ($1, $1, 2, 1, $2, 1, 1, 1)`,
		} {
			if err := t3.exec(statement, sidecar.NewId(), now); !computeT3SqlState(err, "23514") {
				t.Errorf("%s: %v", label, err)
			}
		}
	})
}

// Balance reads keep each provider's newest; a review of a provider's day is opened once whatever runs it again, read
// in its provider's entries, and closed once; the store's own checks refuse before Postgres is asked.
func TestComputeProviderLedgerOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		balance := func(provider int16, at time.Time, amount int64) {
			t.Helper()
			written, err := model.ComputeProviderLedgerAppend(t3.env, t3.ctx, &model.ComputeProviderLedgerEntry{
				EntryId: sidecar.NewId(), Provider: provider, Kind: model.ComputeProviderLedgerBalance, EntryTime: at, AmountNanoUsd: amount,
			}, computeT3TreasuryTextMax)
			if err != nil || !written {
				t.Fatalf("a balance read: %v, %v", written, err)
			}
		}
		balance(2, now.Add(-2*time.Hour), 900)
		balance(2, now.Add(-time.Hour), 700)
		balance(1, now.Add(-3*time.Hour), 5000)
		latest, err := model.ComputeProviderLedgerLatestBalances(t3.env, t3.ctx)
		if err != nil || len(latest) != 2 || latest[2].AmountNanoUsd != 700 || latest[1].AmountNanoUsd != 5000 ||
			!latest[2].EntryTime.Equal(now.Add(-time.Hour)) {
			t.Fatalf("the newest balances: %v, %v", latest, err)
		}

		day := now.AddDate(0, 0, -1)
		note := "charged 70.00 at cost, billed 72.00 as balance deltas"
		review := func() *model.ComputeProviderLedgerEntry {
			return &model.ComputeProviderLedgerEntry{EntryId: sidecar.NewId(), Provider: 2, Kind: model.ComputeProviderLedgerReview,
				EntryTime: now, AmountNanoUsd: -2_000_000_000, Day: &day, Note: &note}
		}
		if written, err := model.ComputeProviderLedgerAppend(t3.env, t3.ctx, review(), computeT3TreasuryTextMax); err != nil || !written {
			t.Fatalf("a review: %v, %v", written, err)
		}
		if written, err := model.ComputeProviderLedgerAppend(t3.env, t3.ctx, review(), computeT3TreasuryTextMax); err != nil || written {
			t.Fatalf("a second review of the day: %v, %v", written, err)
		}
		entries, err := model.ComputeProviderLedgerOf(t3.env, t3.ctx, 2, now.Add(-24*time.Hour), 10)
		if err != nil || len(entries) != 3 || entries[2].Kind != model.ComputeProviderLedgerReview || !entries[2].Day.Equal(model.ComputeUtcDay(day)) ||
			*entries[2].Note != note || entries[2].ReviewedTime != nil {
			t.Fatalf("engy's entries: %v, %v", entries, err)
		}
		if closed, err := model.ComputeProviderReviewClose(t3.env, t3.ctx, 2, day, "case-7", computeT3TreasuryTextMax, now.Add(time.Hour)); err != nil || !closed {
			t.Fatalf("the close: %v, %v", closed, err)
		}
		if closed, err := model.ComputeProviderReviewClose(t3.env, t3.ctx, 2, day, "case-8", computeT3TreasuryTextMax, now.Add(2*time.Hour)); err != nil || closed {
			t.Fatalf("a second close: %v, %v", closed, err)
		}
		if entries, err := model.ComputeProviderLedgerOf(t3.env, t3.ctx, 2, now.Add(-24*time.Hour), 10); err != nil || *entries[2].ReviewReference != "case-7" ||
			!entries[2].ReviewedTime.Equal(now.Add(time.Hour)) {
			t.Fatalf("the closed review reads %v, %v", entries, err)
		}
		if _, err := model.ComputeProviderReviewClose(t3.env, t3.ctx, 2, day, "", computeT3TreasuryTextMax, now); !errors.Is(err, model.ErrComputeTreasuryArgs) {
			t.Fatalf("a close with no reference: %v", err)
		}
		if _, err := model.ComputeProviderLedgerOf(t3.env, t3.ctx, 2, now, 0); !errors.Is(err, model.ErrComputeTreasuryArgs) {
			t.Fatalf("no limit: %v", err)
		}
	})
}

// A top-up's steps, a buy, its withdrawal, the mint, the cap and the spend, read back by their payment in the order
// they were done, and the newest first since a time.
func TestComputeGammaOpsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		paymentId := sidecar.NewId()
		key := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
		amount := func(value int64) *int64 { return &value }
		netuid := int32(53)
		venue := model.ComputeGammaVenuePrime
		order, withdrawal := "order-1", "withdrawal-1"
		steps := []*model.ComputeGammaOp{
			{Kind: model.ComputeGammaOpBuy, Venue: &venue, VenueRef: &order, TaoRao: amount(5_000_000_000), AmountNanoUsd: amount(1_000_000_000_000),
				PriceNanoUsd: amount(200_000_000_000)},
			{Kind: model.ComputeGammaOpWithdrawal, Venue: &venue, VenueRef: &withdrawal, TaoRao: amount(5_000_000_000), Coldkey: key(1),
				BlockNumber: amount(100), ExtrinsicHash: key(9)},
			{Kind: model.ComputeGammaOpMint, Netuid: &netuid, Hotkey: key(3), Coldkey: key(1), TaoRao: amount(5_000_000_000),
				GammaUnits: amount(995_000_000_000), BlockNumber: amount(110), ExtrinsicHash: key(10)},
			{Kind: model.ComputeGammaOpCap, Netuid: &netuid, Hotkey: key(3), Coldkey: key(1), GammaUnits: amount(995_000_000_000),
				BlockNumber: amount(110), ExtrinsicHash: key(11)},
			{Kind: model.ComputeGammaOpSpend, Netuid: &netuid, Hotkey: key(3), Service: key(2), GammaUnits: amount(995_000_000_000),
				BlockNumber: amount(112), ExtrinsicHash: key(12)},
		}
		for i, step := range steps {
			step.OpId, step.PaymentId, step.Provider, step.OpTime = sidecar.NewId(), paymentId, 2, now.Add(time.Duration(i)*time.Minute)
			if err := model.ComputeGammaOpInsert(t3.env, t3.ctx, step, computeT3TreasuryTextMax); err != nil {
				t.Fatalf("the %s: %v", step.Kind, err)
			}
		}
		// A withdrawal credits the coldkey without consuming its nonce. The mint and cap do, and
		// the spend first appears at 112 as a hotkey transaction.
		for _, check := range []struct {
			key   byte
			head  int64
			count int64
		}{
			{key: 1, head: 100, count: 0}, {key: 1, head: 110, count: 2}, {key: 3, head: 110, count: 0}, {key: 3, head: 112, count: 1},
		} {
			count, err := model.ComputeGammaRecordedCount(t3.ctx, t3.db, [32]byte(key(check.key)), check.head)
			if err != nil || count != check.count {
				t.Fatalf("wallet count %+v got %d err %v", check, count, err)
			}
		}
		ops, err := model.ComputeGammaOpsOfPayment(t3.env, t3.ctx, paymentId)
		if err != nil || len(ops) != len(steps) {
			t.Fatalf("the top-up's steps: %v, %v", ops, err)
		}
		for i, op := range ops {
			if op.Kind != steps[i].Kind || op.OpId != steps[i].OpId || !op.OpTime.Equal(steps[i].OpTime) {
				t.Errorf("step %d reads %+v", i, op)
			}
		}
		if *ops[0].PriceNanoUsd != 200_000_000_000 || *ops[0].Venue != model.ComputeGammaVenuePrime || *ops[0].VenueRef != order ||
			ops[0].Hotkey != nil || ops[0].BlockNumber != nil {
			t.Errorf("the buy reads %+v", ops[0])
		}
		if *ops[4].Netuid != 53 || !bytes.Equal(ops[4].Service, key(2)) || !bytes.Equal(ops[4].ExtrinsicHash, key(12)) || *ops[4].BlockNumber != 112 ||
			ops[4].Coldkey != nil || ops[4].TaoRao != nil {
			t.Errorf("the spend reads %+v", ops[4])
		}
		recent, err := model.ComputeGammaOpsSince(t3.env, t3.ctx, now.Add(3*time.Minute), 10)
		if err != nil || len(recent) != 2 || recent[0].Kind != model.ComputeGammaOpSpend || recent[1].Kind != model.ComputeGammaOpCap {
			t.Fatalf("the steps since the cap: %v, %v", recent, err)
		}
		bad := *steps[4]
		bad.OpId, bad.Service = sidecar.NewId(), nil
		if err := model.ComputeGammaOpInsert(t3.env, t3.ctx, &bad, computeT3TreasuryTextMax); !errors.Is(err, model.ErrComputeTreasuryArgs) {
			t.Fatalf("a spend with no service: %v", err)
		}
	})
}

// ENC's rates as a test sets them.
type computeT3EnclaveRates map[computeservice.ComputeProviderId]int64

func (self computeT3EnclaveRates) ProviderHourlyNanoUsd(env operator.Env, ctx context.Context) (map[computeservice.ComputeProviderId]int64, error) {
	return self, nil
}

// The forecast reads the window's charges at cost by provider and UTC day: engy's 7 days at $70, $10 of each an enclave's,
// and a refund, against its floor of $50; a charge today, one 8 days back, a support credit's and one under a code no
// provider holds left out; Chutes by its floor alone; Lium, unlisted and uncharged, by its running enclave.
func TestComputeTreasuryForecastsReadTheCharges(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
		today := model.ComputeUtcDay(now)
		days := []time.Time{}
		for i := 0; i <= 8; i += 1 {
			days = append(days, today.AddDate(0, 0, -i))
		}
		if err := model.ComputeChargePartitionsEnsure(t3.env, t3.ctx, days); err != nil {
			t.Fatal(err)
		}
		charge := func(provider int16, kind model.ComputeChargeKind, costNanoUsd int64, start time.Time) {
			t.Helper()
			t3.mustExec(`INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units,
					amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
				VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, $7, $7, 0, $8, $8, $8)`,
				sidecar.NewId(), sidecar.NewId(), int16(kind), sidecar.NewId(), sidecar.NewId(), provider, costNanoUsd, start)
		}
		const dollar = int64(1_000_000_000)
		for i := 1; i <= 7; i += 1 {
			charge(2, model.ComputeChargeKindInference, 60*dollar, today.AddDate(0, 0, -i).Add(time.Hour))
			charge(2, model.ComputeChargeKindEnclaveRun, 10*dollar, today.AddDate(0, 0, -i).Add(2*time.Hour))
		}
		// a refund on day 3 returns $7 of cost, so the week holds $483: $69 a day
		charge(2, model.ComputeChargeKindInference, -7*dollar, today.AddDate(0, 0, -3).Add(3*time.Hour))
		// none of these is read
		charge(2, model.ComputeChargeKindInference, 7000*dollar, today.Add(time.Hour))
		charge(2, model.ComputeChargeKindInference, 7000*dollar, today.AddDate(0, 0, -8).Add(time.Hour))
		charge(0, model.ComputeChargeKindAdjustment, 7000*dollar, today.AddDate(0, 0, -2))
		charge(99, model.ComputeChargeKindInference, 7000*dollar, today.AddDate(0, 0, -2))

		costDays, err := model.ComputeProviderCostDays(t3.env, t3.ctx, today.AddDate(0, 0, -7), today)
		if err != nil {
			t.Fatal(err)
		}
		engyDays := 0
		for _, costDay := range costDays {
			if costDay.Provider == 0 {
				t.Errorf("a support credit's charge was read: %+v", costDay)
			}
			if costDay.Provider == 2 {
				engyDays += 1
				if costDay.EnclaveCostNanoUsd != 10*dollar || costDay.Day.Before(today.AddDate(0, 0, -7)) || !costDay.Day.Before(today) {
					t.Errorf("engy's day %+v", costDay)
				}
			}
		}
		if engyDays != 7 {
			t.Fatalf("engy's days: %d of %v", engyDays, costDays)
		}

		config, err := computeservice.ParseGammaTreasuryConfig([]byte(`mint_coldkey: `+computeT3GammaAccount(1).Ss58()+`
providers:
  engy:
    method: gamma
    netuid: 53
    service_hotkey: `+computeT3GammaAccount(2).Ss58()+`
    api_key_hotkey: `+computeT3GammaAccount(3).Ss58()+`
    floor_usd: 50
  chutes:
    method: manual
    floor_usd: 500
`), nil)
		if err != nil {
			t.Fatal(err)
		}
		forecasts, err := computeservice.ComputeTreasuryForecasts(t3.env, t3.ctx, config,
			computeT3EnclaveRates{computeservice.ComputeProviderIdLium: 2 * dollar}, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(forecasts) != 3 {
			t.Fatalf("forecasts for %v", forecasts)
		}
		engy := forecasts[computeservice.ComputeProviderIdEngy]
		if engy.DailyNanoUsd != 69*dollar || engy.Basis != computeservice.ComputeTreasuryForecastTrailing || engy.FloorNanoUsd != 50*dollar ||
			engy.EnclavesDailyNanoUsd != 59*dollar {
			t.Errorf("engy's forecast %+v", engy)
		}
		if chutes := forecasts[computeservice.ComputeProviderIdChutes]; chutes.DailyNanoUsd != 500*dollar || chutes.Basis != computeservice.ComputeTreasuryForecastFloor {
			t.Errorf("chutes' forecast %+v", chutes)
		}
		if lium := forecasts[computeservice.ComputeProviderIdLium]; lium.DailyNanoUsd != 48*dollar || lium.Basis != computeservice.ComputeTreasuryForecastEnclaves {
			t.Errorf("lium's forecast %+v", lium)
		}
	})
}

// A synthetic account: 32 bytes of b.
func computeT3GammaAccount(b byte) computeservice.GammaAccountId {
	var accountId computeservice.GammaAccountId
	copy(accountId[:], bytes.Repeat([]byte{b}, len(accountId)))
	return accountId
}
