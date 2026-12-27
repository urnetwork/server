package controller_test

// A second Gamma purchase started while the first is being charged (the owner,
// 2026-12-22: never refuse a payment). It was refused, since the first spend may
// still land. Now it is taken, waits, and is charged right after the first; it is
// charged alone when the first fails, and ends unpaid when the first takes longer
// than 5 minutes. The same purchase asked for again stays one purchase. The requests
// go through the api's real routes, with real idempotency keys, the test database
// and the simulated chain. Needs pro.yml.

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

type gammaSecondTestPurchase struct {
	IntentId      string          `json:"intent_id"`
	StatusToken   string          `json:"status_token"`
	DepositHotkey string          `json:"deposit_hotkey"`
	AmountGamma   string          `json:"amount_gamma"`
	ExpiresAt     time.Time       `json:"expires_at"`
	OrderId       string          `json:"order_id"`
	OrderToken    string          `json:"order_token"`
	Error         *moneyTestError `json:"error"`
}

type gammaSecondTestStatus struct {
	Status         string          `json:"status"`
	ReviewReason   string          `json:"review_reason"`
	RemainingGamma string          `json:"remaining_gamma"`
	ExpiresAt      time.Time       `json:"expires_at"`
	Error          *moneyTestError `json:"error"`
}

// One kind of purchase that is refused or doubled without the wait: a plan, or a
// gift order.
type gammaSecondTestKind struct {
	name string
	path string
	body map[string]any
	// whether the purchase being charged is handed back to a request without a key;
	// a gift is refused, since its order's token was given out once
	handsBack bool
}

var gammaSecondTestKinds = []gammaSecondTestKind{
	{
		name:      "plan",
		path:      "/pay/gamma/intent",
		body:      map[string]any{"plan": model.SolanaPlanYearly},
		handsBack: true,
	},
	{
		name: "gift",
		path: "/pay/gift/gamma-intent",
		body: map[string]any{
			"quantity":  1,
			"delivery":  model.GiftDeliveryMe,
			"email":     "buyer@synthetic.example",
			"message":   "Synthetic gift.",
			"signature": "Sam",
		},
	},
}

type gammaSecondTestFixture struct {
	t     testing.TB
	ctx   context.Context
	kind  gammaSecondTestKind
	gamma *controller.MoneyIdempotencyTestGamma
	*moneyRouteFixture
}

// Runs test for a plan and for a gift, each with a network and a chain of its own.
func runGammaSecondTest(t *testing.T, test func(t testing.TB, f *gammaSecondTestFixture)) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	for _, kind := range gammaSecondTestKinds {
		t.Run(kind.name, func(t *testing.T) {
			env := server.DefaultTestEnv()
			env.RerunCount = 0
			env.Run(t, func(t testing.TB) {
				ctx := t.Context()
				gamma := controller.NewMoneyIdempotencyTestGamma(t)
				t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
				gamma.Run()
				test(t, &gammaSecondTestFixture{
					t:                 t,
					ctx:               ctx,
					kind:              kind,
					gamma:             gamma,
					moneyRouteFixture: newMoneyRouteFixture(t, ctx),
				})
			})
		})
	}
}

// Presses the button: a purchase with key, "" for none.
func (self *gammaSecondTestFixture) ask(key string) *gammaSecondTestPurchase {
	self.t.Helper()
	return moneyTestAnswer[gammaSecondTestPurchase](self.t, "the purchase", self.post(self.ctx, self.kind.path, self.bearer(), key, self.kind.body))
}

// A purchase with key that must not be refused.
func (self *gammaSecondTestFixture) buy(what string, key string) *gammaSecondTestPurchase {
	self.t.Helper()
	purchase := self.ask(key)
	if purchase.Error != nil {
		self.t.Fatalf("%s was refused: %+v", what, purchase.Error)
	}
	return purchase
}

func (self *gammaSecondTestFixture) status(purchase *gammaSecondTestPurchase) *gammaSecondTestStatus {
	self.t.Helper()
	return moneyTestAnswer[gammaSecondTestStatus](self.t, "the status", self.post(self.ctx, "/pay/gamma/status", "", "", map[string]any{
		"intent_id":    purchase.IntentId,
		"status_token": purchase.StatusToken,
	}))
}

func (self *gammaSecondTestFixture) requireStatus(what string, purchase *gammaSecondTestPurchase, want string) *gammaSecondTestStatus {
	self.t.Helper()
	status := self.status(purchase)
	if status.Status != want {
		self.t.Fatalf("%s is %s (%+v), want %s", what, status.Status, status.Error, want)
	}
	return status
}

func (self *gammaSecondTestFixture) units(purchase *gammaSecondTestPurchase) uint64 {
	self.t.Helper()
	amount, err := strconv.ParseFloat(purchase.AmountGamma, 64)
	if err != nil || amount <= 0 {
		self.t.Fatalf("the purchase costs %q gamma: %v", purchase.AmountGamma, err)
	}
	return uint64(math.Round(amount * 1_000_000_000))
}

func (self *gammaSecondTestFixture) requireSpent(what string, purchase *gammaSecondTestPurchase, times uint64) {
	self.t.Helper()
	if spent, price := self.gamma.Spent(purchase.DepositHotkey), self.units(purchase); spent != times*price {
		self.t.Fatalf("%s: the deposit paid %d units, want %d times %d", what, spent, times, price)
	}
}

func (self *gammaSecondTestFixture) requirePurchases(what string, want int) {
	self.t.Helper()
	if count := moneyTestCount(self.t, self.ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, self.networkId); count != want {
		self.t.Fatalf("%s: %d purchases, want %d", what, count, want)
	}
}

// The first purchase, its deposit funded for `times` of them, and its spend sent.
func (self *gammaSecondTestFixture) startFirst(key string, times uint64) *gammaSecondTestPurchase {
	self.t.Helper()
	first := self.buy("the first purchase", key)
	self.gamma.FundDeposit(first.DepositHotkey, times*self.units(first))
	self.gamma.Run()
	if submitted := self.gamma.Submitted(); submitted != 1 {
		self.t.Fatalf("the first purchase sent %d spends, want one", submitted)
	}
	self.gamma.Advance(time.Minute)
	return first
}

// Runs the biller for as long as anything could still be charged.
func (self *gammaSecondTestFixture) settle() {
	for range 4 {
		self.gamma.Run()
		self.gamma.Mine()
	}
	self.gamma.Run()
}

// While the first purchase is being charged, the same one sent again (its key, or no
// key) is still one purchase; one started anew, with a key of its own, is a second
// one. It is charged in the run that sees the first paid, and once. Two plans add up:
// the second starts when the first one's paid time ends.
func TestSecondGammaPurchaseIsChargedRightAfterTheFirst(t *testing.T) {
	runGammaSecondTest(t, func(t testing.TB, f *gammaSecondTestFixture) {
		firstKey, secondKey := server.NewId().String(), server.NewId().String()
		first := f.startFirst(firstKey, 1)

		if again := f.buy("the first purchase sent again", firstKey); again.IntentId != first.IntentId {
			t.Fatalf("the same key made another purchase, %s beside %s", again.IntentId, first.IntentId)
		}
		unkeyed := f.ask("")
		switch {
		case f.kind.handsBack:
			if unkeyed.Error != nil || unkeyed.IntentId != first.IntentId {
				t.Fatalf("asked for again without a key: %+v (%+v), want the purchase being charged", unkeyed, unkeyed.Error)
			}
		case unkeyed.Error == nil || unkeyed.Error.Code != controller.GiftErrorCodePaymentInProgress:
			t.Fatalf("asked for again without a key: %+v, want payment_in_progress", unkeyed)
		}
		f.requirePurchases("the first purchase asked for again", 1)

		second := f.buy("a second purchase", secondKey)
		if second.IntentId == first.IntentId {
			t.Fatal("a purchase started anew was answered with the one being charged")
		}
		if again := f.buy("the second purchase sent again", secondKey); again.IntentId != second.IntentId {
			t.Fatalf("the second purchase's key made another one, %s beside %s", again.IntentId, second.IntentId)
		}
		f.requirePurchases("a second purchase", 2)

		// the deposit holds what the first one takes: nothing is left for the second
		if status := f.requireStatus("the second purchase without gamma of its own", second, "pending"); status.Error != nil || status.RemainingGamma != second.AmountGamma {
			t.Fatalf("the second purchase still needs %s gamma (%+v), want its price %s", status.RemainingGamma, status.Error, second.AmountGamma)
		}
		f.gamma.FundDeposit(first.DepositHotkey, 3*f.units(first))
		f.gamma.Run()
		if status := f.requireStatus("the second purchase while it waits", second, "confirming"); status.Error != nil || !status.ExpiresAt.Equal(second.ExpiresAt) {
			t.Fatalf("while it waits: %+v, want no error and the lifetime it was sold with, to %s", status, second.ExpiresAt)
		}
		if submitted := f.gamma.Submitted(); submitted != 1 {
			t.Fatalf("%d spends are out while the first is being charged, want one", submitted)
		}
		f.requireSpent("before the first landed", first, 0)

		f.gamma.Mine()
		f.gamma.Run()
		f.requireStatus("the first purchase", first, "paid")
		if submitted := f.gamma.Submitted(); submitted != 1 {
			t.Fatalf("%d spends went out in the run that saw the first paid, want the second's", submitted)
		}
		f.gamma.Mine()
		f.gamma.Run()
		f.requireStatus("the second purchase", second, "paid")
		f.settle()
		f.requireSpent("two purchases", first, 2)

		if f.kind.name == "plan" {
			terms := f.gamma.PlanTerms(f.networkId)
			if len(terms) != 2 || !terms[1][0].Equal(terms[0][1]) {
				t.Fatalf("the two plans run %v, want the second from the first one's end", terms)
			}
		}
	})
}

// The first charge fails: its spend is lost, and the deposit is empty when it is to be
// sent again. The second purchase goes through on its own once the deposit holds its
// price; the first, which would be tried again on a changed deposit, doesn't take it.
func TestSecondGammaPurchaseIsChargedAloneWhenTheFirstFails(t *testing.T) {
	runGammaSecondTest(t, func(t testing.TB, f *gammaSecondTestFixture) {
		first := f.startFirst(server.NewId().String(), 1)
		second := f.buy("a second purchase", server.NewId().String())

		f.gamma.LoseSpends()
		f.gamma.FundDeposit(first.DepositHotkey, 0)
		f.gamma.Run()
		if submitted := f.gamma.Submitted(); submitted != 0 {
			t.Fatalf("%d spends of an empty deposit", submitted)
		}
		f.gamma.FundDeposit(first.DepositHotkey, f.units(second))
		f.gamma.Run()
		f.gamma.Mine()
		f.gamma.Run()
		f.requireStatus("the second purchase after the first failed", second, "paid")
		f.requireSpent("the first failed", first, 1)

		// gamma minted later doesn't pay the first one after all
		f.gamma.FundDeposit(first.DepositHotkey, 3*f.units(first))
		f.settle()
		f.requireSpent("after the second was paid", first, 1)
		if status := f.status(first); status.Status == "paid" {
			t.Fatal("the failed purchase was paid as well")
		}
	})
}

// The first charge hangs. Five minutes after it was started, the second purchase
// has ended: its status says so, and that nothing was taken, and nothing ever is,
// whatever the deposit holds and whether or not the first one lands in the end.
func TestSecondGammaPurchaseEndsWhenTheFirstHangs(t *testing.T) {
	runGammaSecondTest(t, func(t testing.TB, f *gammaSecondTestFixture) {
		first := f.startFirst(server.NewId().String(), 5)
		second := f.buy("a second purchase", server.NewId().String())
		f.gamma.Advance(4 * time.Minute)
		f.gamma.Run()
		f.requireStatus("the second purchase after 4 minutes", second, "confirming")
		f.gamma.Advance(time.Minute)
		f.gamma.Run()
		requireEnded := func(what string, purchase *gammaSecondTestPurchase) {
			t.Helper()
			status := f.requireStatus(what, purchase, "expired")
			if status.Error == nil || status.Error.Code != controller.GiftErrorCodePaymentInProgress || status.Error.Message == "" {
				t.Fatalf("%s says %+v, want payment_in_progress", what, status.Error)
			}
			if !status.ExpiresAt.Before(purchase.ExpiresAt) {
				t.Fatalf("%s says it can be paid until %s", what, status.ExpiresAt)
			}
		}
		requireEnded("the second purchase after 5 minutes", second)

		f.gamma.Mine()
		f.settle()
		f.requireStatus("the first purchase", first, "paid")
		requireEnded("the second purchase once the first was paid", second)
		f.requireSpent("the second purchase ended", first, 1)

		// the first one lands in the last seconds of the wait: a status read
		// meanwhile may have said already that nothing was taken
		f.gamma.Advance(time.Minute)
		third := f.buy("a purchase after both", server.NewId().String())
		f.gamma.Run()
		f.gamma.Advance(time.Second)
		fourth := f.buy("a purchase beside it", server.NewId().String())
		f.gamma.Advance(5*time.Minute - 5*time.Second)
		f.gamma.Mine()
		f.settle()
		f.requireStatus("the purchase that landed late", third, "paid")
		f.requireSpent("a wait about to end", first, 2)
		f.gamma.Advance(5 * time.Second)
		requireEnded("the purchase beside it", fourth)
		f.settle()
		f.requireSpent("a wait that ended", first, 2)
	})
}
