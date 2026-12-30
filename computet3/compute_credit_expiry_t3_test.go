//go:build sidecar_pending

package computet3

// Credit expiry on the private stack's PostgreSQL and Redis (DESIGN-SECOND-PASS.md §48.7, §48.11, §48.13, D-TIER-39,
// R-TIER-20, CO-140; TIER-30's ledger legs; tier-credit-expiry): a card, crypto, x402 and store purchase, a plan's grant
// and a pay-as-you-go block each move compute_account.credit_expire_time to a year on, while a promotion, an
// adjustment, a replay and a reversal move nothing; compute_credit_expiry owes the 30- and 7-day notices once each and,
// at the date, lapses every lot's remainder beyond what the reserves hold into lapsed_nano_usd, settled falling by as
// much and no charge written, the enclave's reserved month and the storage retention reserve kept; nothing lapses
// while the terms' time is unset, and credits sold before the rule start their year when the terms take effect; the
// balance route carries the date once the rule is in force.
//
// Not here: the stores' and the crypto rail's own deliveries (FakeStores and tier-credits-card-crypto's fake rail),
// whose lots reach this same credit path; storage going read-only at a lapse (tier-storage-charge's path, not yet on
// sidecar); TIER-30's T7 and `ur compute status` lines (tier-sdk-cli-upsell, tier-apps-sheets).

import (
	"net/http"
	"slices"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// networkId's account, failing the test where it has none.
func (self *computeT3Clocked) creditAccount(networkId server.Id) *model.ComputeAccount {
	self.t3.t.Helper()
	account, err := model.ComputeAccountGet(self.env, self.t3.ctx, networkId)
	if err != nil || account == nil {
		self.t3.t.Fatalf("the account: %v, %v", account, err)
	}
	return account
}

// One run of compute_credit_expiry, failing the test on an error.
func (self *computeT3Clocked) expireCredits() *controller.ComputeCreditExpiryResult {
	self.t3.t.Helper()
	result, err := controller.ComputeExpireCredits(self.env, self.t3.ctx, self.settings)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return result
}

// The credit expiry notices owed networkId, in order.
func computeT3CreditNotices(networkId server.Id) []*controller.ComputeNotice {
	computeT3Notifier.stateLock.Lock()
	defer computeT3Notifier.stateLock.Unlock()
	notices := []*controller.ComputeNotice{}
	for _, notice := range computeT3Notifier.notices[networkId] {
		if notice.Kind == controller.ComputeNoticeCreditExpiring {
			notices = append(notices, notice)
		}
	}
	return notices
}

// Sets the terms' effective time on the clocked settings, putting the rule in force.
func (self *computeT3Clocked) termsAt(terms time.Time) {
	terms = terms.UTC()
	self.settings.CreditExpiryTermsTime = &terms
}

// Every credit added from any market moves the date to a year on, never back; a promotion, an adjustment, a replay and
// a reversal move nothing.
func TestCreditExpiryMovesOnEveryCreditAdded(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := computeT3Midday(time.Now().UTC())
		clocked := newComputeT3Clocked(t3, start)
		networkId := server.NewId()
		year := func() time.Time {
			return clocked.settings.CreditExpireTimeAfter(clocked.clock.Now())
		}
		dateIs := func(label string, want time.Time) {
			t.Helper()
			account := clocked.creditAccount(networkId)
			if account.CreditExpireTime == nil || !account.CreditExpireTime.Equal(want) {
				t.Errorf("%s: the date is %v, want %v", label, account.CreditExpireTime, want)
			}
		}
		first := clocked.purchase(networkId, computeT3Usd(20), nil)
		if first.Account == nil || first.Account.CreditExpireTime == nil || !first.Account.CreditExpireTime.Equal(year()) {
			t.Fatalf("the credit's answer carries no date: %+v", first.Account)
		}
		dateIs("a card purchase", year())
		for _, c := range []struct {
			label   string
			request *controller.ComputeCreditRequest
		}{
			{"a crypto purchase", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketCrypto, MarketRef: "inv_t3_" + server.NewId().String()}},
			{"an x402 purchase", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketX402, MarketRef: "x402_t3_" + server.NewId().String()}},
			{"a Stripe plan's grant", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindSubscription, Market: model.ComputeMarketStripe, MarketRef: "in_t3_" + server.NewId().String()}},
			{"an App Store grant", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindSubscription, Market: model.ComputeMarketAppStore, MarketRef: "2000000" + server.NewId().String(), Store: true}},
			{"a Play purchase", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketGooglePlay, MarketRef: "GPA.t3-" + server.NewId().String(), Store: true}},
			{"a pay-as-you-go block", &controller.ComputeCreditRequest{Kind: model.ComputeLotKindPaygoBlock, Market: model.ComputeMarketStripe, MarketRef: "paygo_t3_" + server.NewId().String()}},
		} {
			clocked.clock.Advance(3 * 24 * time.Hour)
			c.request.NetworkId = networkId
			c.request.AmountNanoUsd = computeT3Usd(5)
			if answer := clocked.credit(c.request); !answer.Credited {
				t.Fatalf("%s was not credited: %+v", c.label, answer)
			}
			dateIs(c.label, year())
		}
		moved := year()
		clocked.clock.Advance(3 * 24 * time.Hour)
		clocked.promotion(networkId, computeT3Usd(5))
		dateIs("a promotion", moved)
		clocked.credit(&controller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindAdjustment, Market: model.ComputeMarketManual,
			MarketRef: "case_t3_" + server.NewId().String(), AmountNanoUsd: computeT3Usd(1),
		})
		dateIs("an adjustment", moved)
		if replay := clocked.credit(&controller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketStripe,
			MarketRef: first.Lot.MarketRef, AmountNanoUsd: computeT3Usd(20),
		}); replay.Credited {
			t.Fatal("a replay credited again")
		}
		dateIs("a replay", moved)
		clocked.reverse(model.ComputeMarketStripe, first.Lot.MarketRef, false)
		dateIs("a reversal", moved)
		// a credit on a host whose clock reads behind the stored date never moves it back
		behind := newComputeT3Clocked(t3, start)
		behind.purchase(networkId, computeT3Usd(5), nil)
		dateIs("a credit read behind the date", moved)
	})
}

// The open reserves of the test's network: an enclave's month of $4.32 with $1 drawn, and storage retention holding
// 4.93 credits. An ended month still owes $0.50 to its last interval. Together they protect $8.75.
func computeT3CreditReserves(t3 *computeT3, networkId server.Id, now time.Time) int64 {
	t3.mustExec(`
		INSERT INTO compute_reserve (reserve_id, kind, enclave_id, period_start, network_id, period_end, amount_nano_usd,
			target_nano_usd, held_bytes, drawn_nano_usd, returned_nano_usd, end_time, source, renew)
		VALUES
			($1, 1, $2, $3, $4, $5, 4320000000, NULL, NULL, 1000000000, NULL, NULL, 1, true),
			($6, 2, NULL, $3, $4, NULL, 4930000000, 4930000000, 100000000000, 0, NULL, NULL, 4, false),
			($7, 1, $8, $9, $4, $3, 4320000000, NULL, NULL, 2000000000, 1820000000, $3, 1, true)
	`, server.NewId(), server.NewId(), now.UTC(), networkId, now.UTC().Add(30*24*time.Hour), server.NewId(), server.NewId(),
		server.NewId(), now.UTC().Add(-30*24*time.Hour))
	return computeT3Usd(8.75)
}

// With the rule in force: the 30-day notice at 30 days, the 7-day one at 7, each owed once however often the run
// goes; at the date every lot's remainder beyond the reserves lapses, a promotion whole, settled falls by as much and
// no charge is written; a second run lapses nothing; a credit added after restarts the year.
func TestCreditExpiryNoticesThenLapsesTheUnreserved(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		computeT3RenewRegister()
		day := 24 * time.Hour
		start := computeT3Midday(time.Now().UTC())
		clocked := newComputeT3Clocked(t3, start)
		clocked.termsAt(start.AddDate(-2, 0, 0))
		networkId := server.NewId()
		purchase := clocked.purchase(networkId, computeT3Usd(20), nil)
		expire := clocked.settings.CreditExpireTimeAfter(start)
		reserved := computeT3CreditReserves(t3, networkId, start)
		charges := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, networkId)

		clocked.clock.AdvanceTo(expire.Add(-31 * day))
		if result := clocked.expireCredits(); result.Off || result.NoticeCount != 0 || result.NetworkCount != 0 {
			t.Fatalf("31 days ahead: %+v", result)
		}
		clocked.clock.AdvanceTo(expire.Add(-30 * day))
		for range 2 {
			if result := clocked.expireCredits(); result.NoticeCount != 1 || result.NetworkCount != 0 {
				t.Fatalf("30 days ahead: %+v", result)
			}
		}
		notices := computeT3CreditNotices(networkId)
		if len(notices) != 1 || notices[0].ExpireTime == nil || !notices[0].ExpireTime.Equal(expire) ||
			notices[0].BalanceNanoUsd != computeT3Usd(20)-reserved {
			t.Fatalf("the 30-day notice: %+v", notices)
		}
		// a promotion redeemed within the year neither moves the date nor outlives it
		clocked.clock.AdvanceTo(expire.Add(-20 * day))
		promotion := clocked.promotion(networkId, computeT3Usd(5))
		clocked.clock.AdvanceTo(expire.Add(-7 * day))
		clocked.expireCredits()
		clocked.clock.Advance(day)
		clocked.expireCredits()
		notices = computeT3CreditNotices(networkId)
		if len(notices) != 2 || notices[0].Key == notices[1].Key || notices[1].BalanceNanoUsd != computeT3Usd(25)-reserved {
			t.Fatalf("the 7-day notice: %+v", notices)
		}
		clocked.clock.AdvanceTo(expire.Add(-time.Minute))
		if result := clocked.expireCredits(); result.NetworkCount != 0 {
			t.Fatalf("a minute before the date: %+v", result)
		}
		clocked.clock.AdvanceTo(expire)
		result := clocked.expireCredits()
		if result.NetworkCount != 1 || result.LapsedNanoUsd != computeT3Usd(25)-reserved {
			t.Fatalf("at the date: %+v", result)
		}
		// the purchase keeps the reserves' credit, and the promotion lapses whole before its own 30 days
		if clocked.remaining(purchase.Lot.LotId) != reserved || clocked.remaining(promotion.Lot.LotId) != 0 ||
			t3.queryInt(`SELECT coalesce(lapsed_nano_usd, 0) FROM compute_lot WHERE lot_id = $1`, purchase.Lot.LotId) != computeT3Usd(20)-reserved ||
			t3.queryInt(`SELECT coalesce(lapsed_nano_usd, 0) FROM compute_lot WHERE lot_id = $1`, promotion.Lot.LotId) != computeT3Usd(5) {
			t.Error("the lots' lapse")
		}
		if account := clocked.creditAccount(networkId); account.SettledNanoUsd != reserved {
			t.Errorf("settled after the lapse is %d, want the reserves' %d", account.SettledNanoUsd, reserved)
		}
		if t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, networkId) != charges {
			t.Error("the lapse wrote a charge")
		}
		if t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE network_id = $1 AND end_time IS NULL`, networkId) != 2 {
			t.Error("the lapse touched the reserves")
		}
		clocked.clock.Advance(day)
		if again := clocked.expireCredits(); again.NetworkCount != 0 || again.NoticeCount != 0 {
			t.Errorf("a second run: %+v", again)
		}
		// a credit added after restarts the year, and lapses nothing until it ends
		clocked.purchase(networkId, computeT3Usd(5), nil)
		if account := clocked.creditAccount(networkId); account.CreditExpireTime == nil ||
			!account.CreditExpireTime.Equal(clocked.settings.CreditExpireTimeAfter(clocked.clock.Now())) {
			t.Errorf("the new credit's date: %v", account.CreditExpireTime)
		}
		if after := clocked.expireCredits(); after.NetworkCount != 0 || after.NoticeCount != 0 {
			t.Errorf("after a new credit: %+v", after)
		}
	})
}

// An overrun standing at the date is paid first by the credit about to lapse, as the next lot credited would pay it
// (§9.4), so settled ends at what the reserves hold, none here, not that less the debt. The overrun is left standing by
// a reversal under a zero draw bound (OverrunDrawMaxChargeCount, "Not positive draws none"), the bound restored after.
// With the charges' retention set past the year the credit is drawn for the charge itself. At the default 90 days no
// charge is found for a year-old debt (computeDrawOverrunInTx): the credit was that much short all along, so it pays the
// debt all the same, which would otherwise be left to the next purchase a second time.
func TestCreditExpiryPaysAnOverrunBeforeItLapses(t *testing.T) {
	testCreditExpiryPaysAnOverrun(t, 2*365*24*time.Hour, computeT3Usd(4))
}

// At the charges' own 90 days no draw finds a year-old one, and the credit about to lapse pays the debt all the same: it
// was taken off the balance all year, and the person's next purchase does not pay it again.
func TestCreditExpiryPaysAnOverrunPastItsChargesRetention(t *testing.T) {
	testCreditExpiryPaysAnOverrun(t, model.DefaultComputeLedgerSettings().ChargeRetention, 0)
}

// The overrun's case with the charges kept for chargeRetention, of which the lapse says that wantDrawn was paid.
func testCreditExpiryPaysAnOverrun(t *testing.T, chargeRetention time.Duration, wantDrawn int64) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := computeT3Midday(time.Now().UTC())
		clocked := newComputeT3Clocked(t3, start)
		clocked.termsAt(start.AddDate(-2, 0, 0))
		clocked.settings.ChargeRetention = chargeRetention
		networkId := server.NewId()
		// a minute apart, so the charge draws the older lot first
		paid := clocked.purchase(networkId, computeT3Usd(5), nil)
		clocked.clock.Advance(time.Minute)
		kept := clocked.purchase(networkId, computeT3Usd(10), nil)
		spending := &computeT3Spending{computeT3Clocked: clocked, networkId: networkId, sidecarId: server.NewId()}
		spending.settle(&computeT3Charge{kind: model.ComputeChargeKindInference, amount: computeT3Usd(4), start: start, provider: 1})
		if clocked.remaining(paid.Lot.LotId) != computeT3Usd(1) {
			t.Fatalf("the charge drew %d of the older lot", computeT3Usd(5)-clocked.remaining(paid.Lot.LotId))
		}
		// the lot that paid is reversed: what it paid for is owed, and with no draw the debt stands
		clocked.clock.Advance(time.Hour)
		bound := clocked.settings.OverrunDrawMaxChargeCount
		clocked.settings.OverrunDrawMaxChargeCount = 0
		reversed := clocked.reverse(model.ComputeMarketStripe, paid.Lot.MarketRef, false)
		clocked.settings.OverrunDrawMaxChargeCount = bound
		if reversed.OwedNanoUsd != computeT3Usd(4) || reversed.OverrunDrawnNanoUsd != 0 {
			t.Fatalf("the reversal: %+v", reversed)
		}
		if account := clocked.creditAccount(networkId); account.SettledNanoUsd != computeT3Usd(6) || clocked.remaining(kept.Lot.LotId) != computeT3Usd(10) {
			t.Fatalf("the overrun before the date: settled %d", account.SettledNanoUsd)
		}
		clocked.clock.AdvanceTo(clocked.settings.CreditExpireTimeAfter(start.Add(time.Minute)))
		result := clocked.expireCredits()
		if result.NetworkCount != 1 || result.OverrunDrawnNanoUsd != wantDrawn || result.LapsedNanoUsd != computeT3Usd(6) {
			t.Fatalf("at the date: %+v", result)
		}
		if clocked.remaining(kept.Lot.LotId) != 0 {
			t.Error("the lot kept credit with no reserve")
		}
		if account := clocked.creditAccount(networkId); account.SettledNanoUsd != 0 {
			t.Errorf("settled after the lapse: %d", account.SettledNanoUsd)
		}
	})
}

// A charge made before the date and booked after it, and a call still running at the date, are paid by the credit they
// used: the lapse keeps what they may take, their bookings leave no debt for the next purchase to pay, and what they
// leave over lapses with the next day's run.
func TestCreditExpiryKeepsWhatChargesInFlightOwe(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		computeT3RenewRegister()
		start := computeT3Midday(time.Now().UTC())
		clocked := newComputeT3Clocked(t3, start)
		clocked.termsAt(start.AddDate(-2, 0, 0))
		networkId := server.NewId()
		purchase := clocked.purchase(networkId, computeT3Usd(20), nil)
		at := clocked.settings.CreditExpireTimeAfter(start)
		for _, day := range []time.Time{at, at.Add(24 * time.Hour)} {
			t3.mustExec(model.ComputeChargePartitionStatement(day))
		}
		clocked.clock.AdvanceTo(at)
		spending := &computeT3Spending{computeT3Clocked: clocked, networkId: networkId, sidecarId: server.NewId()}
		catalogId := "chutes-qwen3.8-27b-tee-high"
		operation := func(hold int64) *model.ComputeOp {
			return &model.ComputeOp{
				OpKey: server.NewId(), NetworkId: networkId, State: model.ComputeOpStateOpen, Kind: model.ComputeChargeKindInference,
				SubjectRef: server.NewId(), SidecarId: spending.sidecarId, CatalogId: &catalogId, Provider: 1, StartTime: at,
				HoldNanoUsd: hold, ReserveNanoUsd: hold,
			}
		}
		outcome := func(amount int64) *model.ComputeOpOutcome {
			return &model.ComputeOpOutcome{Units: model.ComputeUnits{InputTokens: 1000, OutputTokens: 100}, AmountNanoUsd: amount,
				CostNanoUsd: amount * 5 / 6, EndTime: at.Add(time.Second), SettleTime: at.Add(time.Second)}
		}
		settled := operation(computeT3Usd(3))
		settled.State, settled.Outcome = model.ComputeOpStateSettled, outcome(computeT3Usd(3))
		if inserted, _, err := model.ComputeOpInsertSettled(clocked.env, t3.ctx, clocked.settings, settled); err != nil || !inserted {
			t.Fatalf("the unbooked charge: %t %v", inserted, err)
		}
		running := operation(computeT3Usd(2))
		if inserted, _, err := model.ComputeOpInsertOpen(clocked.env, t3.ctx, clocked.settings, running); err != nil || !inserted {
			t.Fatalf("the running call: %t %v", inserted, err)
		}
		if result := clocked.expireCredits(); result.NetworkCount != 1 || result.LapsedNanoUsd != computeT3Usd(15) || clocked.remaining(purchase.Lot.LotId) != computeT3Usd(5) {
			t.Fatalf("at the date: %+v, %d left", result, clocked.remaining(purchase.Lot.LotId))
		}
		spending.book()
		if _, err := model.ComputeOpSettle(clocked.env, t3.ctx, clocked.settings, networkId, running.OpKey, false, outcome(computeT3Usd(0.5))); err != nil {
			t.Fatal(err)
		}
		spending.book()
		if account := clocked.creditAccount(networkId); account.SettledNanoUsd != computeT3Usd(1.5) || clocked.remaining(purchase.Lot.LotId) != computeT3Usd(1.5) {
			t.Fatalf("after both bookings: settled %d, %d left", account.SettledNanoUsd, clocked.remaining(purchase.Lot.LotId))
		}
		clocked.clock.Advance(24 * time.Hour)
		if result := clocked.expireCredits(); result.LapsedNanoUsd != computeT3Usd(1.5) || clocked.creditAccount(networkId).SettledNanoUsd != 0 {
			t.Fatalf("the next day's run: %+v, settled %d", result, clocked.creditAccount(networkId).SettledNanoUsd)
		}
	})
}

// Until the terms' time is set nothing lapses and no notice is owed, a year past the date or not; credits sold before
// the rule start their year when the terms take effect, an account with no stored date among them.
func TestCreditExpiryWaitsForTheTerms(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		computeT3RenewRegister()
		start := computeT3Midday(time.Now().UTC())
		clocked := newComputeT3Clocked(t3, start)
		dated, undated := server.NewId(), server.NewId()
		clocked.purchase(dated, computeT3Usd(10), nil)
		clocked.purchase(undated, computeT3Usd(10), nil)
		// a balance credited before the column held a date
		t3.mustExec(`UPDATE compute_account SET credit_expire_time = NULL WHERE network_id = $1`, undated)
		clocked.clock.AdvanceTo(start.AddDate(2, 0, 0))
		if result := clocked.expireCredits(); !result.Off || result.NetworkCount != 0 || result.NoticeCount != 0 {
			t.Fatalf("with no terms: %+v", result)
		}
		if len(computeT3CreditNotices(dated)) != 0 || clocked.creditAccount(dated).SettledNanoUsd != computeT3Usd(10) {
			t.Fatal("a balance lapsed or was noticed with no terms")
		}
		// the terms take effect now: both balances last a year from today
		clocked.termsAt(clocked.clock.Now())
		floor := clocked.settings.CreditExpireTimeAfter(clocked.clock.Now())
		clocked.clock.AdvanceTo(floor.Add(-time.Minute))
		clocked.expireCredits()
		for _, networkId := range []server.Id{dated, undated} {
			notices := computeT3CreditNotices(networkId)
			if len(notices) != 1 || !notices[0].ExpireTime.Equal(floor) || clocked.creditAccount(networkId).SettledNanoUsd != computeT3Usd(10) {
				t.Errorf("a minute before the floor: %+v", notices)
			}
		}
		clocked.clock.AdvanceTo(floor)
		if result := clocked.expireCredits(); result.NetworkCount != 2 || result.LapsedNanoUsd != computeT3Usd(20) {
			t.Fatalf("at the floor: %+v", result)
		}
	})
}

// The balance route answers the date once the rule is in force, and none before; the device reads it from either
// (compute_read_routes_test.go).
func TestCreditExpiryOnTheBalanceRoute(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := computeT3Midday(time.Now().UTC())
		spending := newComputeT3Spending(t3, start)
		owner := spending.device(spending.memberA, bridge.MemberRole_MEMBER_ROLE_OWNER)
		// the registered route takes the default settings, which hold no terms' time: no date
		balance := &handler.ComputeBalanceAnswer{}
		if status := spending.serve(http.MethodGet, "/compute/balance", owner, nil, balance); status != http.StatusOK || balance.CreditExpireTimeMs != nil {
			t.Fatalf("the route before the terms: %d %+v", status, balance.CreditExpireTimeMs)
		}
		settings := model.DefaultComputeLedgerSettings()
		terms := start.AddDate(-2, 0, 0)
		settings.CreditExpiryTermsTime = &terms
		answer, err := handler.NewComputeBalanceHandler(settings)(spending.env, t3.ctx, owner, &handler.ComputeApiRequest{})
		if err != nil {
			t.Fatal(err)
		}
		withTerms, ok := answer.(*handler.ComputeBalanceAnswer)
		want := settings.CreditExpireTimeAfter(start).UnixMilli()
		if !ok || withTerms.CreditExpireTimeMs == nil || *withTerms.CreditExpireTimeMs != want {
			t.Fatalf("the route in force: %+v", answer)
		}
		// a network with no account names no date
		stranger := spending.device(spending.memberA, bridge.MemberRole_MEMBER_ROLE_OWNER)
		strangerNetwork := operator.Id(server.NewId())
		stranger.NetworkId = strangerNetwork
		answer, err = handler.NewComputeBalanceHandler(settings)(spending.env, t3.ctx, stranger, &handler.ComputeApiRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if none, ok := answer.(*handler.ComputeBalanceAnswer); !ok || none.CreditExpireTimeMs != nil {
			t.Errorf("a network with no account: %+v", answer)
		}
		if !slices.Contains(controller.ComputeNoticeKinds(), controller.ComputeNoticeCreditExpiring) {
			t.Error("the notice kind is not listed")
		}
	})
}
