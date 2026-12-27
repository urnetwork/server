package controller_test

// A money POST whose answer is lost is sent again: by the connect transport,
// with the same bytes and headers on another route, or by the caller, as a
// retry of the same operation. These routes ran every copy. A resent Gamma
// code request made a second intent that the deposit also paid; a resent
// Gamma plan claim bought a second plan period; a resent Stripe or Circle
// start made its provider objects again. With an idempotency key, every copy
// after the first is answered with the first copy's answer and runs nothing,
// and the provider objects a handler makes carry a provider idempotency key
// derived from the request's, so a handler that runs again under the same key
// (its record lost) gets the same objects back. A Gamma purchase's answer
// commits with the purchase, so a copy that ends between its commit and its
// answer leaves the answer for its repeats.
//
// The tests serve the routes through the api's real route table
// (api.Routes()), with this package's fakes in place of the chain and the
// providers (money_idempotency_bridge_test.go). They use only the routes and
// those seams, so they also run against a server without the key, where they
// fail.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The header the URnetwork clients send the key in
// (router.UrIdempotencyKeyHeader), named here so the tests build against a
// server without it.
const moneyIdempotencyTestKeyHeader = "X-UR-Idempotency-Key"

// A network and its admin's token, and the api's real router.
type moneyRouteFixture struct {
	t           testing.TB
	ctx         context.Context
	router      *router.Router
	networkId   server.Id
	userId      server.Id
	networkName string
	token       string
	// sent with every request, such as an x402 payment
	header map[string]string
}

func newMoneyRouteFixture(t testing.TB, ctx context.Context) *moneyRouteFixture {
	t.Helper()
	// a keyed request's record needs the server pepper (router/idempotency.go), and is answered 503 in a vault without it
	t.Cleanup(server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-money-route-test-only\n")))
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("money%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	return &moneyRouteFixture{
		t:           t,
		ctx:         ctx,
		router:      router.NewRouter(ctx, api.Routes()),
		networkId:   networkId,
		userId:      userId,
		networkName: networkName,
		token:       session.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign(),
	}
}

func (self *moneyRouteFixture) bearer() string {
	return "Bearer " + self.token
}

// Serves a POST through the real router, with the idempotency key when key
// is not "" and the credential when authorization is not "".
func (self *moneyRouteFixture) post(ctx context.Context, path string, authorization string, key string, body any) *httptest.ResponseRecorder {
	bodyBytes, err := json.Marshal(body)
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bodyBytes)).WithContext(ctx)
	r.RemoteAddr = "198.51.100.42:4000"
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if key != "" {
		r.Header.Set(moneyIdempotencyTestKeyHeader, key)
	}
	for name, value := range self.header {
		r.Header.Set(name, value)
	}
	controller.MoneyIdempotencyTestResetLimiters()
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

func moneyTestCount(t testing.TB, ctx context.Context, sql string, args ...any) int {
	t.Helper()
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return count
}

// The answer's body, decoded, after a 200.
func moneyTestAnswer[T any](t testing.TB, what string, w *httptest.ResponseRecorder) *T {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", what, w.Code, w.Body.String())
	}
	answer := new(T)
	if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
		t.Fatalf("%s answered %s: %v", what, w.Body.String(), err)
	}
	return answer
}

type moneyTestError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type moneyTestGammaIntent struct {
	IntentId      string          `json:"intent_id"`
	StatusToken   string          `json:"status_token"`
	DepositHotkey string          `json:"deposit_hotkey"`
	AmountGamma   string          `json:"amount_gamma"`
	Error         *moneyTestError `json:"error"`
}

// The root cause for Gamma codes: a code is a new intent per request, and the
// biller charges every open intent its deposit can pay. A code request resent
// after its answer was lost made a second intent, and the deposit paid for two
// codes, one of them in the answer the buyer never got. With its key the
// resend is answered with the first intent, and the deposit pays once.
func TestGammaCodeIntentResentWithKeyIsChargedOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		// sent and run; the answer is lost on the way back
		lostW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		// the transport's resend: the same bytes and key
		resentW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		lost := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", lostW)
		resent := moneyTestAnswer[moneyTestGammaIntent](t, "the resent code intent", resentW)
		if lost.Error != nil || resent.Error != nil {
			t.Fatalf("a code intent was refused: %+v / %+v", lost.Error, resent.Error)
		}
		if resentW.Body.String() != lostW.Body.String() {
			t.Errorf("the resend was answered with intent %s, not the first answer's %s", resent.IntentId, lost.IntentId)
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Errorf("a resent code request made %d intents, want one", count)
		}

		// the deposit covers three codes; the biller charges what it can pay
		price := gamma.PackUnits(controller.StripeItemData1Tib)
		gamma.FundDeposit(lost.DepositHotkey, 3*price)
		for range 4 {
			gamma.Run()
			gamma.Mine()
		}
		gamma.Run()
		if spent := gamma.Spent(lost.DepositHotkey); spent != price {
			t.Fatalf("the deposit paid %d units for one code of %d", spent, price)
		}
	})
}

type moneyTestGammaChallenge struct {
	Message string          `json:"message"`
	Error   *moneyTestError `json:"error"`
}

type moneyTestGammaClaim struct {
	IntentId       string          `json:"intent_id"`
	StatusToken    string          `json:"status_token"`
	Plan           string          `json:"plan"`
	AmountGamma    string          `json:"amount_gamma"`
	RemainingGamma string          `json:"remaining_gamma"`
	Error          *moneyTestError `json:"error"`
}

// A payer's direct payment of 12 gamma, claimable by the fixture's network
// with a signed challenge: more than two monthly plans. The claim's body, for
// the monthly plan.
func moneyTestGammaPlanClaim(t testing.TB, ctx context.Context, f *moneyRouteFixture, gamma *controller.MoneyIdempotencyTestGamma) map[string]any {
	t.Helper()
	gamma.Run()
	payer, sign := gamma.Payer()
	gamma.DirectPayment(payer, 12_000_000_000)
	gamma.Mine()
	gamma.Run()
	challenge := moneyTestAnswer[moneyTestGammaChallenge](t, "the claim challenge", f.post(ctx, "/pay/gamma/claim/challenge", f.bearer(), "", map[string]any{"hotkey": payer}))
	if challenge.Error != nil || challenge.Message == "" {
		t.Fatalf("the claim challenge was refused: %+v", challenge.Error)
	}
	return map[string]any{
		"hotkey":    payer,
		"message":   challenge.Message,
		"signature": sign(challenge.Message),
		"plan":      model.SolanaPlanMonthly,
	}
}

// The claims of the network, and the gamma they took in all and the first
// claim took.
func moneyTestGammaClaims(t testing.TB, ctx context.Context, networkId server.Id, firstIntentId string) (count int, units int64, firstUnits int64) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					COUNT(*),
					COALESCE(SUM(price_usd_nano_cents), 0),
					COALESCE(SUM(price_usd_nano_cents) FILTER (WHERE intent_id::text = $2), 0)
				FROM gamma_payment_intent
				WHERE network_id = $1 AND purpose = 'claim'
			`,
			networkId,
			firstIntentId,
		).Scan(&count, &units, &firstUnits))
	})
	return
}

// The root cause for a Gamma plan claim: the challenge carries nothing that
// is used up, so a plan claim resent within the challenge's 15 minutes, after
// its answer was lost and the biller credited it (it runs every few seconds),
// bought a second plan period with the payer's gamma. With its key the resend
// is answered with the first claim.
func TestGammaPlanClaimResentWithKeyBuysOnePeriod(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		body := moneyTestGammaPlanClaim(t, ctx, f, gamma)
		key := server.NewId().String()

		lostW := f.post(ctx, "/pay/gamma/claim", f.bearer(), key, body)
		// the biller credits the claim before the resend arrives
		gamma.Run()
		resentW := f.post(ctx, "/pay/gamma/claim", f.bearer(), key, body)
		lost := moneyTestAnswer[moneyTestGammaClaim](t, "the plan claim", lostW)
		moneyTestAnswer[moneyTestGammaClaim](t, "the resent plan claim", resentW)
		if lost.Error != nil {
			t.Fatalf("the plan claim was refused: %+v", lost.Error)
		}
		if resentW.Body.String() != lostW.Body.String() {
			t.Errorf("the resend was answered %s, not the first answer %s", resentW.Body.String(), lostW.Body.String())
		}
		gamma.Run()
		if count, units, firstUnits := moneyTestGammaClaims(t, ctx, f.networkId, lost.IntentId); count != 1 || units != firstUnits {
			t.Fatalf("a resent plan claim made %d claims taking %d units in all, want one taking %d", count, units, firstUnits)
		}
		// one signed challenge claims once for each plan: a second operation,
		// and two copies together under the hotkey's claim lock, are answered
		// with the claim it made
		moneyTestSecondOperations(t, ctx, f, "/pay/gamma/claim", f.bearer(), body, func() int {
			count, _, _ := moneyTestGammaClaims(t, ctx, f.networkId, lost.IntentId)
			return count
		}, moneyTestSecondEffect{perOperation: 0})
	})
}

// The same claim sent again without a key (an older client, or a retry by
// hand) is answered with the claim it made: one signed challenge claims once
// for each plan.
func TestGammaPlanClaimSentAgainBuysOnePeriod(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		body := moneyTestGammaPlanClaim(t, ctx, f, gamma)

		first := moneyTestAnswer[moneyTestGammaClaim](t, "the plan claim", f.post(ctx, "/pay/gamma/claim", f.bearer(), "", body))
		// the biller credits the claim before it is sent again
		gamma.Run()
		again := moneyTestAnswer[moneyTestGammaClaim](t, "the plan claim sent again", f.post(ctx, "/pay/gamma/claim", f.bearer(), "", body))
		if first.Error != nil {
			t.Fatalf("the plan claim was refused: %+v", first.Error)
		}
		if again.Error != nil || again.IntentId != first.IntentId || again.AmountGamma != first.AmountGamma || again.RemainingGamma != first.RemainingGamma {
			t.Errorf("the claim sent again was answered %+v (error %+v), not with the claim %+v", again, again.Error, first)
		}
		gamma.Run()
		if count, units, firstUnits := moneyTestGammaClaims(t, ctx, f.networkId, first.IntentId); count != 1 || units != firstUnits {
			t.Fatalf("a plan claim sent twice made %d claims taking %d units in all, want one taking %d", count, units, firstUnits)
		}
	})
}

// A record lost after its handler made its provider objects: the handler
// answered a server error or panicked after them (its claim was given back),
// or its record expired. The next copy of the request runs the handler again
// under the same key. A server without the record has no table, and nothing
// to lose.
func moneyTestLoseRecords(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		var exists bool
		server.Raise(conn.QueryRow(ctx, `SELECT to_regclass('http_idempotency_record') IS NOT NULL`).Scan(&exists))
		if exists {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM http_idempotency_record`))
		}
	})
}

// The answer of a Stripe start, as far as the tests read it: refused or not.
type moneyTestStripeStart struct {
	Error *moneyTestError `json:"error"`
}

// The Stripe objects a run of a start makes, by kind.
type moneyTestStripeMade map[string]int

func (self *moneyTestStripe) requireMade(t testing.TB, what string, want moneyTestStripeMade) {
	t.Helper()
	for kind, count := range want {
		if made := self.madeCount(kind); made != count {
			t.Errorf("%s: Stripe made %d %s, want %d", what, made, kind, count)
		}
	}
}

// A provider key derived from the request's (a UUID) and the object it names.
var moneyTestStripeKeyPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}-[a-z-]+$`)

// A Stripe start sent with its key, then resent after its answer was lost,
// then sent again after its record was lost: Stripe makes the objects of one
// run (want), every answer is the first answer, and every object was made
// with a provider key of its own, derived from the request's, so the run
// again got the first run's objects from Stripe. The customer is the one
// object that is the network's and not the request's: its key is the
// network's, so two requests get one customer too. Then its second operations
// make what second declares, counted in objects of secondKind.
func moneyTestStripeStartsOnce(t testing.TB, ctx context.Context, f *moneyRouteFixture, stripe *moneyTestStripe, path string, authorization string, body any, want moneyTestStripeMade, secondKind string, second moneyTestSecondEffect) {
	t.Helper()
	key := server.NewId().String()
	lostW := f.post(ctx, path, authorization, key, body)
	lost := moneyTestAnswer[moneyTestStripeStart](t, path, lostW)
	if lost.Error != nil {
		t.Fatalf("%s was refused: %+v", path, lost.Error)
	}
	stripe.requireMade(t, path, want)

	resentW := f.post(ctx, path, authorization, key, body)
	if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
		t.Errorf("%s: the resend was answered %d %s, not the first answer %s", path, resentW.Code, resentW.Body.String(), lostW.Body.String())
	}
	stripe.requireMade(t, path+" resent", want)

	moneyTestLoseRecords(t, ctx)
	againW := f.post(ctx, path, authorization, key, body)
	if againW.Code != http.StatusOK || againW.Body.String() != lostW.Body.String() {
		t.Errorf("%s: the run again under the key was answered %d %s, not the first answer %s", path, againW.Code, againW.Body.String(), lostW.Body.String())
	}
	stripe.requireMade(t, path+" run again", want)
	for _, write := range stripe.received() {
		if write.route == "POST /v1/customers" {
			if want := "network-customer/" + f.networkId.String(); write.key != want {
				t.Errorf("%s: %s was made with idempotency key %q, not the network's %q", path, write.route, write.key, want)
			}
			continue
		}
		if !moneyTestStripeKeyPattern.MatchString(write.key) {
			t.Errorf("%s: %s was made with idempotency key %q, not one derived from the request's", path, write.route, write.key)
		}
	}
	if canceled := stripe.canceledSubscriptions(); len(canceled) != 0 {
		t.Errorf("%s: subscriptions %v were canceled", path, canceled)
	}
	moneyTestSecondOperations(t, ctx, f, path, authorization, body, func() int {
		return stripe.madeCount(secondKind)
	}, second)
}

// The root cause for the Stripe payment intents: every request made two more
// Stripe subscriptions, each with its first invoice's payment intent, and an
// ephemeral key, with no idempotency key at Stripe. A resend made a second
// set, beside the set in the answer the app never got.
func TestStripePaymentIntentResentWithKeyStartsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripe := newMoneyTestStripe(t)
		f := newMoneyRouteFixture(t, ctx)
		// a second operation makes a second pair of incomplete subscriptions; the
		// app confirms the one it shows, the rest expire unpaid at Stripe. A start
		// sent together with another of the network may be refused as busy
		moneyTestStripeStartsOnce(t, ctx, f, stripe, "/stripe/payment-intent", f.bearer(), map[string]any{}, moneyTestStripeMade{
			"customer":      1,
			"ephemeral_key": 1,
			"subscription":  2,
		}, "subscription", moneyTestSecondEffect{perOperation: 2, refusedTogether: true})
	})
}

// A Checkout Session request resent made a second payable session.
func TestStripeCheckoutSessionResentWithKeyStartsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripe := newMoneyTestStripe(t)
		f := newMoneyRouteFixture(t, ctx)
		// a second operation makes a second open session, which expires unpaid at
		// Stripe unless it is paid; a start sent together with another of the
		// network may be refused as busy
		moneyTestStripeStartsOnce(t, ctx, f, stripe, "/stripe/create-checkout-session", f.bearer(), map[string]any{
			"item_id":                controller.StripeItemProMonthly,
			"ui_mode":                controller.StripeUiModeEmbedded,
			"redirect_on_completion": "never",
		}, moneyTestStripeMade{"checkout_session": 1}, "checkout_session", moneyTestSecondEffect{perOperation: 1, refusedTogether: true})
	})
}

// The root cause for the payment sheet: a sheet request resent made a second
// subscription and canceled the first as an abandoned sheet, so the secret in
// the first answer stopped working.
func TestStripePaymentSheetResentWithKeyStartsOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripe := newMoneyTestStripe(t)
		f := newMoneyRouteFixture(t, ctx)
		// a second operation makes a second subscription and cancels the first,
		// still pending: one sheet the customer can pay. A start sent together
		// with another of the network may be refused as busy
		moneyTestStripeStartsOnce(t, ctx, f, stripe, "/subscription/stripe/payment-sheet", f.bearer(), map[string]any{
			"plan": model.PlanMonthly,
		}, moneyTestStripeMade{
			"customer":      1,
			"ephemeral_key": 1,
			"subscription":  1,
		}, "subscription", moneyTestSecondEffect{perOperation: 1, refusedTogether: true})
	})
}

// The change of a monthly card plan to yearly is charged to the plan's card. A
// copy sent while the first request charges it waits for the first answer and
// is given it, and so is a request sent again later: Stripe is asked for the
// change once, and the card is charged once. A run again under the key, its
// record lost, and a second operation for the same confirmed amount find the
// change done and charge nothing more. The charge is held until the copy finds
// the key held, or, where the route has no record, until the copy asks Stripe
// too, so the order is fixed either way.
func TestStripePlanChangeCopiesWithKeyChargeOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const path = "/subscription/stripe/plan-change"
		f := newMoneyRouteFixture(t, ctx)
		planChange := controller.NewMoneyIdempotencyTestPlanChange(t, ctx, f.networkId, f.userId)
		charges := planChange.Charges()
		key := server.NewId().String()

		entered, release := planChange.HoldCharge()
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, path, f.bearer(), key, planChange.Args)
		}()
		select {
		case <-entered:
		case w := <-first:
			t.Fatalf("the change was answered %d %s before the card was charged", w.Code, w.Body.String())
		case <-time.After(time.Minute):
			t.Fatal("the card was never charged")
		}
		copiedW := f.post(moneyIdempotencyTestHold(ctx, release), path, f.bearer(), key, planChange.Args)
		firstW := <-first

		answer := moneyTestAnswer[controller.StripePlanChangeResult](t, "the change", firstW)
		if answer.Error != nil || answer.Status != controller.StripePlanChangeStatusChanged {
			t.Fatalf("the change was answered %s", firstW.Body.String())
		}
		resentW := f.post(ctx, path, f.bearer(), key, planChange.Args)
		for what, w := range map[string]*httptest.ResponseRecorder{"the copy in flight": copiedW, "the resend": resentW} {
			if w.Code != http.StatusOK || w.Body.String() != firstW.Body.String() {
				t.Errorf("%s was answered %d %s, not the first answer %s", what, w.Code, w.Body.String(), firstW.Body.String())
			}
			if w.Header().Get(router.IdempotentReplayedHeader) != "true" {
				t.Errorf("%s was run again, not answered from the first request's record", what)
			}
		}
		if requests := planChange.Requests(); requests != 1 {
			t.Errorf("three copies of one change asked Stripe for it %d times, want once", requests)
		}

		moneyTestLoseRecords(t, ctx)
		for what, againKey := range map[string]string{"the run again under the key": key, "a second operation": server.NewId().String()} {
			again := moneyTestAnswer[controller.StripePlanChangeResult](t, what, f.post(ctx, path, f.bearer(), againKey, planChange.Args))
			if again.Error != nil || again.Status != controller.StripePlanChangeStatusChanged {
				t.Errorf("%s was answered %+v, want the change done", what, again)
			}
		}
		if charged := planChange.Charges() - charges; charged != 1 {
			t.Fatalf("one confirmed change charged the card %d times, want once", charged)
		}
	})
}

// A data pack's checkout without signing in, resent, made a second payable
// session.
func TestPayDataCheckoutResentWithKeyStartsOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripe := newMoneyTestStripe(t)
		f := newMoneyRouteFixture(t, ctx)
		// a second operation makes a second open session: a paid one is a code
		// each. A start sent together with another from the address may be
		// refused as busy
		moneyTestStripeStartsOnce(t, ctx, f, stripe, "/pay/data/checkout", "", map[string]any{
			"item_id":  controller.StripeItemData1Tib,
			"provider": controller.PayDataProviderStripe,
			"email":    "buyer@synthetic.example",
		}, moneyTestStripeMade{"checkout_session": 1}, "checkout_session", moneyTestSecondEffect{perOperation: 1, refusedTogether: true})
	})
}

type moneyTestCircleInit struct {
	UserToken *struct {
		UserToken     string `json:"user_token"`
		EncryptionKey string `json:"encryption_key"`
	} `json:"user_token"`
	ChallengeId string `json:"challenge_id"`
}

// The root cause for Circle: every wallet initialization sent Circle a new
// idempotencyKey, which deduplicated nothing, so a resend made a second user
// token and initialize challenge. With its key the resend is answered with
// the first token and challenge; and a run again under the key (its record
// lost) sends Circle the same idempotencyKey, which Circle answers with the
// first challenge.
func TestWalletCircleInitResentWithKeyInitializesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		circle := newMoneyTestCircle()
		ctx := controller.MoneyIdempotencyTestCircleContext(t.Context(), "synthetic-api-token", circle.do)
		f := newMoneyRouteFixture(t, ctx)
		key := server.NewId().String()

		lostW := f.post(ctx, "/wallet/circle-init", f.bearer(), key, map[string]any{})
		lost := moneyTestAnswer[moneyTestCircleInit](t, "the wallet initialization", lostW)
		if lost.UserToken == nil || lost.ChallengeId == "" {
			t.Fatalf("the wallet initialization answered %s", lostW.Body.String())
		}
		resentW := f.post(ctx, "/wallet/circle-init", f.bearer(), key, map[string]any{})
		if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
			t.Errorf("the resend was answered %d %s, not the first answer %s", resentW.Code, resentW.Body.String(), lostW.Body.String())
		}
		if tokens, challenges := circle.made(); tokens != 1 || challenges != 1 {
			t.Errorf("a resent wallet initialization made %d user tokens and %d challenges, want one each", tokens, challenges)
		}

		moneyTestLoseRecords(t, ctx)
		again := moneyTestAnswer[moneyTestCircleInit](t, "the wallet initialization run again", f.post(ctx, "/wallet/circle-init", f.bearer(), key, map[string]any{}))
		if again.ChallengeId != lost.ChallengeId {
			t.Errorf("the run again under the key was answered challenge %q, not the first %q", again.ChallengeId, lost.ChallengeId)
		}
		if _, challenges := circle.made(); challenges != 1 {
			t.Fatalf("a wallet initialization run again under its key made %d challenges, want one", challenges)
		}
		// a second operation makes a second user token and initialize
		// challenge for the same Circle user, whose wallet the challenge the
		// app completes sets up
		moneyTestSecondOperations(t, ctx, f, "/wallet/circle-init", f.bearer(), map[string]any{}, func() int {
			_, challenges := circle.made()
			return challenges
		}, moneyTestSecondEffect{perOperation: 1})
	})
}

// What each operation of a request makes, its declared second effect, as
// made counts it. A user who tries again, after the first operation's outcome
// was unknown, starts a second operation with a new key, and the first may
// have run too; two operations can also be sent together, with different keys,
// and two copies without a key. The route's model must keep every invariant
// either way. perOperation is what each operation makes; with
// refusedTogether, an operation sent together with another may be refused as
// a concurrent start of the same network or address, or past the network's
// hourly cap, and make nothing.
type moneyTestSecondEffect struct {
	perOperation    int
	refusedTogether bool
}

// Sends the request as a second operation (a new key), then two operations
// together with different keys, then two copies together without a key, and
// checks what made counts after each against second.
func moneyTestSecondOperations(t testing.TB, ctx context.Context, f *moneyRouteFixture, path string, authorization string, body any, made func() int, second moneyTestSecondEffect) {
	t.Helper()
	before := made()
	if w := f.post(ctx, path, authorization, server.NewId().String(), body); w.Code != http.StatusOK {
		t.Errorf("%s: a second operation was answered %d %s", path, w.Code, w.Body.String())
	}
	if count := made(); count != before+second.perOperation {
		t.Errorf("%s: a second operation made %d, want %d", path, count-before, second.perOperation)
	}
	for _, keyed := range []bool{true, false} {
		what := "two copies without a key"
		if keyed {
			what = "two operations with different keys"
		}
		before := made()
		start := make(chan struct{})
		var wait sync.WaitGroup
		for range 2 {
			key := ""
			if keyed {
				key = server.NewId().String()
			}
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				if w := f.post(ctx, path, authorization, key, body); w.Code != http.StatusOK {
					t.Errorf("%s: of %s sent together, one was answered %d %s", path, what, w.Code, w.Body.String())
				}
			}()
		}
		close(start)
		wait.Wait()
		low, high := 2*second.perOperation, 2*second.perOperation
		if second.refusedTogether {
			low = second.perOperation
		}
		if count := made() - before; count < low || high < count {
			t.Errorf("%s: %s sent together made %d, want %d to %d", path, what, count, low, high)
		}
	}
}

// A money request sent with its key, then resent after its answer was lost:
// both are answered 200 with the first answer, which refuses nothing, and
// what the request made is made once (made, after both, is want). Then its
// second operations make what second declares.
func moneyTestResentOnce(t testing.TB, ctx context.Context, f *moneyRouteFixture, path string, authorization string, body any, made func() int, want int, second moneyTestSecondEffect) {
	t.Helper()
	key := server.NewId().String()
	lostW := f.post(ctx, path, authorization, key, body)
	lost := moneyTestAnswer[map[string]any](t, path, lostW)
	if refusal, ok := (*lost)["error"]; ok && refusal != nil {
		t.Fatalf("%s was refused: %s", path, lostW.Body.String())
	}
	resentW := f.post(ctx, path, authorization, key, body)
	if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
		t.Errorf("%s: the resend was answered %d %s, not the first answer %s", path, resentW.Code, resentW.Body.String(), lostW.Body.String())
	}
	if count := made(); count != want {
		t.Fatalf("%s: a resent request made %d, want %d", path, count, want)
	}
	moneyTestSecondOperations(t, ctx, f, path, authorization, body, made, second)
}

// A payment id request resent made a second payment id, and spent another
// of the network's five an hour.
func TestSubscriptionCreatePaymentIdResentWithKeyMakesOneId(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		// a second operation is a second payment id, within the network's five an
		// hour
		moneyTestResentOnce(t, ctx, f, "/subscription/create-payment-id", f.bearer(), map[string]any{}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM subscription_payment WHERE network_id = $1`, f.networkId)
		}, 1, moneyTestSecondEffect{perOperation: 1, refusedTogether: true})
	})
}

// A Solana Pay intent resent with its reference was refused start_failed, so
// the app lost the unique amount its first answer quoted. With its key the
// resend is answered with that quote.
func TestSolanaPaymentIntentResentWithKeyAnswersItsQuote(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		// a Solana Pay reference: 32 random bytes, base58
		reference := base58.Encode(append(server.NewId().Bytes(), server.NewId().Bytes()...))
		// the reference is the intent's natural key: a second operation of the
		// same reference is refused, and makes nothing
		moneyTestResentOnce(t, ctx, f, "/solana/payment-intent", f.bearer(), map[string]any{
			"reference": reference,
			"plan":      model.SolanaPlanMonthly,
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM solana_payment_intent WHERE payment_reference = $1`, reference)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// The same for a data pack bought with Solana Pay without signing in.
func TestPayDataSolanaIntentResentWithKeyAnswersItsQuote(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		// a Solana Pay reference: 32 random bytes, base58
		reference := base58.Encode(append(server.NewId().Bytes(), server.NewId().Bytes()...))
		// as for /solana/payment-intent: one intent per reference
		moneyTestResentOnce(t, ctx, f, "/pay/data/solana-intent", "", map[string]any{
			"item_id":      controller.StripeItemData1Tib,
			"reference":    reference,
			"network_name": f.networkName,
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM solana_payment_intent WHERE payment_reference = $1`, reference)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A crypto invoice for the account, resent, was handed out again with a new
// status token; with its key the resend is answered with the first answer.
func TestCryptoIntentResentWithKeyAnswersItsInvoice(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.MoneyIdempotencyTestUseCrypto(t)
		f := newMoneyRouteFixture(t, ctx)
		// a second operation is handed the open invoice again, and two copies
		// together find it under the purchase's lock: one invoice
		moneyTestResentOnce(t, ctx, f, "/pay/crypto/intent", f.bearer(), map[string]any{
			"asset":   model.CryptoAssetUsdcSolana,
			"item_id": controller.StripeItemData1Tib,
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM crypto_payment_intent WHERE network_id = $1`, f.networkId)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A data pack bought as a code with crypto is a new invoice per request: a
// resend made a second invoice, a second amount to pay for one code.
func TestDataCryptoIntentResentWithKeyMakesOneInvoice(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.MoneyIdempotencyTestUseCrypto(t)
		f := newMoneyRouteFixture(t, ctx)
		// a code is a new invoice per operation: each paid invoice is one code,
		// and an unpaid one expires
		moneyTestResentOnce(t, ctx, f, "/pay/data/crypto-intent", "", map[string]any{
			"asset":   model.CryptoAssetUsdcSolana,
			"item_id": controller.StripeItemData1Tib,
			"email":   "buyer@synthetic.example",
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM crypto_payment_intent WHERE delivery = $1`, model.CryptoDeliveryCode)
		}, 1, moneyTestSecondEffect{perOperation: 1})
	})
}

// A card payment's report resent after it credited was answered
// already_credited, and spent another of the verify budget's 30 an hour.
// With its key the resend is answered with the credit.
func TestVerifyStripeCheckoutResentWithKeyAnswersTheCredit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		controller.MoneyIdempotencyTestPaidStripeCheckout(t, f.networkId, "cs_test_idempotency")
		// the invoice is the credit's natural key: a second operation is
		// answered already_credited, and credits nothing
		moneyTestResentOnce(t, ctx, f, "/subscription/verify-stripe-checkout", f.bearer(), map[string]any{
			"session_id": "cs_test_idempotency",
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, f.networkId)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A gift order paid with Gamma, resent, made a second order and intent and
// voided the first intent, leaving the first order pending.
func TestGiftGammaIntentResentWithKeyMakesOneOrder(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		// a second operation is a second order, which voids the first order's
		// unpaid intent: the account has one gift intent its deposit can pay
		moneyTestResentOnce(t, ctx, f, "/pay/gift/gamma-intent", f.bearer(), map[string]any{
			"quantity":  2,
			"delivery":  model.GiftDeliveryMe,
			"email":     "buyer@synthetic.example",
			"message":   "Synthetic gift.",
			"signature": "Sam",
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order`) +
				moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND voided_at IS NULL`, f.networkId)
		}, 2, moneyTestSecondEffect{perOperation: 1})
	})
}

type moneyTestGiftCheckout struct {
	OrderId    string          `json:"order_id"`
	OrderToken string          `json:"order_token"`
	Url        string          `json:"url"`
	Error      *moneyTestError `json:"error"`
}

// A gift checkout resent made a second gift order and a second payable
// session. The route reads a bearer when one is sent, to credit the referring
// network, so its keys are the caller's with a bearer and the route's without
// one (router.IdempotencyScopeCallerOrRoute): a buyer's resend is answered
// with its first answer either way, and the same key sent signed in and
// signed out names two operations. A run again under the key, its record
// lost, makes a new order, and Stripe refuses its session under the key for
// the other order: no second payable session is ever made for one request.
func TestGiftCheckoutResentWithKeyStartsOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		stripe := newMoneyTestStripe(t)
		f := newMoneyRouteFixture(t, ctx)
		key := server.NewId().String()
		body := map[string]any{
			"quantity":  2,
			"delivery":  model.GiftDeliveryMe,
			"email":     "buyer@synthetic.example",
			"message":   "Synthetic gift.",
			"signature": "Sam",
			"ui_mode":   controller.StripeUiModeHosted,
		}
		orders := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order`)
		}

		var answers []string
		for i, authorization := range []string{"", f.bearer()} {
			lostW := f.post(ctx, "/pay/gift/checkout", authorization, key, body)
			lost := moneyTestAnswer[moneyTestGiftCheckout](t, "the gift checkout", lostW)
			if lost.Error != nil || lost.Url == "" {
				t.Fatalf("the gift checkout was refused: %s", lostW.Body.String())
			}
			resentW := f.post(ctx, "/pay/gift/checkout", authorization, key, body)
			if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
				t.Errorf("the resend was answered %d %s, not the first answer %s", resentW.Code, resentW.Body.String(), lostW.Body.String())
			}
			if count := orders(); count != i+1 {
				t.Errorf("a resent gift checkout left %d orders, want %d", count, i+1)
			}
			stripe.requireMade(t, "a resent gift checkout", moneyTestStripeMade{"checkout_session": i + 1})
			answers = append(answers, lostW.Body.String())
		}
		if answers[0] == answers[1] {
			t.Errorf("the key sent signed out and signed in was answered once for both: %s", answers[0])
		}

		moneyTestLoseRecords(t, ctx)
		again := moneyTestAnswer[moneyTestGiftCheckout](t, "the gift checkout run again", f.post(ctx, "/pay/gift/checkout", "", key, body))
		if again.Error == nil || again.Url != "" {
			t.Errorf("the run again under the key was answered %+v, not refused", again)
		}
		stripe.requireMade(t, "a gift checkout run again under its key", moneyTestStripeMade{"checkout_session": 2})

		// a second operation is a second order and session; each paid session
		// is one order
		moneyTestSecondOperations(t, ctx, f, "/pay/gift/checkout", "", body, func() int {
			return stripe.madeCount("checkout_session")
		}, moneyTestSecondEffect{perOperation: 1})
	})
}

// A gift order paid with a coin, resent, made a second order and invoice. Its
// keys are scoped as the gift checkout's.
func TestGiftCryptoIntentResentWithKeyMakesOneOrder(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.MoneyIdempotencyTestUseCrypto(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		body := map[string]any{
			"quantity":  2,
			"delivery":  model.GiftDeliveryMe,
			"email":     "buyer@synthetic.example",
			"message":   "Synthetic gift.",
			"signature": "Sam",
			"asset":     model.CryptoAssetUsdcSolana,
		}
		made := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order`) +
				moneyTestCount(t, ctx, `SELECT COUNT(*) FROM crypto_payment_intent`)
		}
		// a second operation is a second order and invoice; each paid invoice
		// is one order
		moneyTestResentOnce(t, ctx, f, "/pay/gift/crypto-intent", "", body, made, 2, moneyTestSecondEffect{perOperation: 2})
		// signed in, the caller's own operations
		signedOut := made()
		moneyTestResentOnce(t, ctx, f, "/pay/gift/crypto-intent", f.bearer(), body, made, signedOut+2, moneyTestSecondEffect{perOperation: 2})
	})
}

type moneyTestX402Purchase struct {
	SkuId string `json:"sku_id"`
}

// An x402 purchase resent after its payment settled and was granted: the
// resend settled the payment at the facilitator again, which refuses an
// authorization it settled (the synthetic facilitator settles it again, and
// the grant, keyed by the settle transaction, grants nothing twice). With its
// key the resend is answered with the first answer, receipt headers
// included, and the facilitator is asked once. The payment headers are part of
// the request (router.X402FingerprintHeaders).
func TestX402PurchaseResentWithKeySettlesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := router.Testing_WithIdempotencyPepper(tb.Context(), []byte("x402-local-replay-fixture"))
		payment, settles, granted := controller.MoneyIdempotencyTestX402(t)
		f := newMoneyRouteFixture(tb, ctx)
		f.header = map[string]string{"PAYMENT-SIGNATURE": payment}
		key := server.NewId().String()
		body := map[string]any{"sku_id": controller.X402SkuData1Tib}

		lostW := f.post(ctx, "/x402/purchase", f.bearer(), key, body)
		if lostW.Code != http.StatusOK {
			tb.Fatalf("the x402 purchase answered %d %s", lostW.Code, lostW.Body.String())
		}
		resentW := f.post(ctx, "/x402/purchase", f.bearer(), key, body)
		if resentW.Code != http.StatusOK || resentW.Body.String() != lostW.Body.String() {
			tb.Errorf("the resend was answered %d %s, not the first answer %s", resentW.Code, resentW.Body.String(), lostW.Body.String())
		}
		if receipt := resentW.Header().Get(controller.X402V2PaymentResponseHeader); receipt == "" || receipt != lostW.Header().Get(controller.X402V2PaymentResponseHeader) {
			tb.Errorf("the resend's receipt was %q, not the first answer's", receipt)
		}
		if count := settles(); count != 1 {
			tb.Errorf("a resent x402 purchase was settled %d times, want once", count)
		}
		if count := granted(); count != 1 {
			tb.Fatalf("a resent x402 purchase granted %d settled payments, want one", count)
		}
		// a second operation of the same payment grants nothing more
		moneyTestSecondOperations(tb, ctx, f, "/x402/purchase", f.bearer(), body, granted, moneyTestSecondEffect{perOperation: 0})
	})
}

// A fleet top-up resent after it queued its transfer was answered "This
// network has had its top-up.": the transfer was queued once, but the app was
// told it was refused. With its key the resend is answered with the top-up.
func TestSnFleetTopUpResentWithKeyAnswersTheTopUp(t *testing.T) {
	controller.MoneyIdempotencyTestFleetTopUp(t, func(t testing.TB, ctx context.Context, owner string, relays func() int) {
		f := &moneyRouteFixture{t: t, ctx: ctx, router: router.NewRouter(ctx, api.Routes())}
		// the top-up is once per network (its primary key): a second operation
		// is refused, and queues nothing
		moneyTestResentOnce(t, ctx, f, "/sn/fleet/top-up", owner, map[string]any{}, relays, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A tap of Claim now resent was answered as already requested: the claim was
// queued once, but the app was told it was not. With its key the resend is
// answered with the request.
func TestSnClaimRelayClaimNowResentWithKeyAnswersTheRequest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, bearer, coldkey, requests := controller.MoneyIdempotencyTestClaimRelay(t)
		f := &moneyRouteFixture{t: t, ctx: ctx, router: router.NewRouter(ctx, api.Routes())}
		// a coldkey is queued once: a second operation is answered requested,
		// and queues nothing
		moneyTestResentOnce(t, ctx, f, "/sn/claim-relay/claim-now", bearer, map[string]any{"coldkey_ss58": coldkey}, requests, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A re-quote resent moved the invoice's expiry again; with its key the resend
// is answered with the first re-quote, and the invoice is not replaced.
func TestCryptoRequoteResentWithKeyAnswersTheRequote(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.MoneyIdempotencyTestUseCrypto(t)
		f := newMoneyRouteFixture(t, ctx)
		invoice := moneyTestAnswer[struct {
			IntentId    string `json:"intent_id"`
			StatusToken string `json:"status_token"`
		}](t, "the invoice", f.post(ctx, "/pay/crypto/intent", f.bearer(), "", map[string]any{
			"asset":   model.CryptoAssetUsdcSolana,
			"item_id": controller.StripeItemData1Tib,
		}))
		// a second operation moves the same invoice's expiry again, and makes no
		// invoice
		moneyTestResentOnce(t, ctx, f, "/pay/crypto/requote", "", map[string]any{
			"intent_id":    invoice.IntentId,
			"status_token": invoice.StatusToken,
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM crypto_payment_intent WHERE network_id = $1`, f.networkId)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A Play purchase's report resent after it credited was answered
// already_credited, and spent another of the verify budget's 30 an hour.
// With its key the resend is answered with the credit.
func TestVerifyPlayPurchaseResentWithKeyAnswersTheCredit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		purchaseToken := "play-idempotency-" + server.NewId().String()
		productId := controller.MoneyIdempotencyTestPlayPurchase(t, purchaseToken)
		// the purchase token is the credit's natural key: a second operation is
		// answered already_credited, and credits nothing
		moneyTestResentOnce(t, ctx, f, "/subscription/verify-play-purchase", f.bearer(), map[string]any{
			"product_id":     productId,
			"purchase_token": purchaseToken,
		}, func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, f.networkId)
		}, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A copy of a code request that arrives while the first copy still runs (the
// transport's resend after the socket went silent) waits for it and gets its
// answer: one intent, charged once. The first copy is held at its first read
// of the clock and released once the copy found the key held (with the key's
// record), or once the copy itself read the clock (without it), so the order
// is fixed either way.
func TestGammaCodeIntentCopyInFlightIsChargedOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		entered, release := gamma.HoldFirstClockRead()
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never read the clock")
		}
		copiedW := f.post(moneyIdempotencyTestHold(ctx, release), "/pay/gamma/intent", f.bearer(), key, body)
		firstW := <-first

		firstAnswer := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", firstW)
		moneyTestAnswer[moneyTestGammaIntent](t, "the copy in flight", copiedW)
		if copiedW.Body.String() != firstW.Body.String() {
			t.Errorf("the copy was answered %s, not the first answer %s", copiedW.Body.String(), firstW.Body.String())
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Fatalf("two copies of one code request made %d intents, want one (first %s)", count, firstAnswer.IntentId)
		}
	})
}

// A key sent again with a different request (another pack) is refused, and
// makes no intent: it is never run under the first request's key, nor
// answered with its intent.
func TestGammaCodeIntentKeyReusedForOtherRequestMakesNothing(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()

		moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", f.post(ctx, "/pay/gamma/intent", f.bearer(), key, map[string]any{
			"item_id":  controller.StripeItemData1Tib,
			"delivery": model.CryptoDeliveryCode,
		}))
		other := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, map[string]any{
			"item_id":  controller.StripeItemData10Tib,
			"delivery": model.CryptoDeliveryCode,
		})
		var refusal struct {
			Code string `json:"code"`
		}
		if other.Code != http.StatusUnprocessableEntity || json.Unmarshal(other.Body.Bytes(), &refusal) != nil || refusal.Code != "idempotency_key_reused" {
			t.Errorf("a key reused for another request was answered %d %s", other.Code, other.Body.String())
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Fatalf("a key reused for another request made %d intents in all, want one", count)
		}
	})
}

// The record of a code request is lost after its intent committed: the
// handler answered a server error after the commit, which gives the claim
// back, or the record's day ended. The request sent again runs again under
// its key, and finds the intent its first run recorded (its reference names
// the key), so the deposit pays once. Before, the run again recorded a second
// intent, which the biller also charged.
func TestGammaCodeIntentRunAgainUnderItsKeyIsChargedOnce(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		first := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body))
		moneyTestLoseRecords(t, ctx)
		again := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent run again", f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body))
		if first.Error != nil || again.Error != nil {
			t.Fatalf("a code intent was refused: %+v / %+v", first.Error, again.Error)
		}
		if again.IntentId != first.IntentId {
			t.Errorf("the run again under the key was answered with intent %s, not the first run's %s", again.IntentId, first.IntentId)
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Errorf("a code request run again under its key made %d intents, want one", count)
		}
		// the key sent again with another request, its record lost, names the
		// first purchase: refused, and never answered with that purchase
		moneyTestLoseRecords(t, ctx)
		other := moneyTestAnswer[moneyTestGammaIntent](t, "another request under the key", f.post(ctx, "/pay/gamma/intent", f.bearer(), key, map[string]any{
			"item_id":  controller.StripeItemData10Tib,
			"delivery": model.CryptoDeliveryCode,
		}))
		if other.Error == nil || other.IntentId != "" {
			t.Errorf("another request under the key was answered %+v, not refused", other)
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Errorf("another request under the key made %d intents in all, want one", count)
		}

		price := gamma.PackUnits(controller.StripeItemData1Tib)
		gamma.FundDeposit(first.DepositHotkey, 3*price)
		for range 4 {
			gamma.Run()
			gamma.Mine()
		}
		gamma.Run()
		if spent := gamma.Spent(first.DepositHotkey); spent != price {
			t.Fatalf("the deposit paid %d units for one code of %d", spent, price)
		}
	})
}

// A data pack for the account is one open purchase per item: its resend with
// the key is answered with the first answer, a second operation is handed the
// open intent again, and two copies without a key sent together find it under
// the purchase's lock. One intent, which the deposit pays once.
func TestGammaAccountIntentResentWithKeyIsOneIntent(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		intents := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId)
		}
		moneyTestResentOnce(t, ctx, f, "/pay/gamma/intent", f.bearer(), map[string]any{
			"item_id": controller.StripeItemData1Tib,
		}, intents, 1, moneyTestSecondEffect{perOperation: 0})
	})
}

// A code is a new purchase per operation: the model cannot tell a user who
// tries again after an unknown outcome from one who buys a second code, so a
// second operation, two operations with different keys sent together, and
// two copies without a key sent together, are each a purchase of their own:
// six in all. Every invariant holds: the biller charges only what the deposit
// can pay, each charge once, and each paid purchase is credited once; the
// rest stay unpaid until they expire.
func TestGammaCodeIntentsAgainAndTogetherNeverOverspendTheDeposit(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}
		intents := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId)
		}
		first := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", f.post(ctx, "/pay/gamma/intent", f.bearer(), server.NewId().String(), body))
		if first.Error != nil {
			t.Fatalf("the code intent was refused: %+v", first.Error)
		}
		moneyTestSecondOperations(t, ctx, f, "/pay/gamma/intent", f.bearer(), body, intents, moneyTestSecondEffect{perOperation: 1})

		// the deposit pays two of the six codes
		price := gamma.PackUnits(controller.StripeItemData1Tib)
		gamma.FundDeposit(first.DepositHotkey, 2*price)
		for range 8 {
			gamma.Run()
			gamma.Mine()
		}
		gamma.Run()
		if count := intents(); count != 6 {
			t.Errorf("six code operations made %d purchases", count)
		}
		if spent := gamma.Spent(first.DepositHotkey); spent != 2*price {
			t.Errorf("a deposit of two codes paid %d units, want %d", spent, 2*price)
		}
		if credited := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND credited_at IS NOT NULL`, f.networkId); credited != 2 {
			t.Errorf("%d codes were credited for two paid, want two", credited)
		}
		if charged := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM (SELECT intent_id FROM gamma_charge WHERE intent_id IN (SELECT intent_id FROM gamma_payment_intent WHERE network_id = $1) AND state = 'spent' GROUP BY intent_id HAVING 1 < COUNT(*)) twice`, f.networkId); charged != 0 {
			t.Fatalf("%d purchases were charged twice", charged)
		}
	})
}

// The root cause for the purchase's answer in its transaction: a code
// request whose copy committed its intent and then ended before the gate
// recorded its answer (its process crashed after the commit) left a claim
// that no answer replaced. The repeats of its key were answered outcome
// unknown for the record's day, so the client reported the operation failed,
// and the user's next try, a new operation with a new key, bought a second
// code that the deposit also paid. The answer now commits with the intent,
// and the repeat, sent once the claim's time ended, is answered with it.
func TestGammaCodeIntentCommittedBeforeItsCopyEndedAnswersItsRepeat(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}
		intents := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId)
		}

		// the first copy commits its intent and stops there, its answer not
		// recorded by the gate, as a process that ends there leaves it
		entered, release := controller.MoneyIdempotencyTestHoldGammaAfterCommit(t)
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never committed")
		}
		// the client's repeat, once the claim's time ended
		repeatW := f.post(moneyIdempotencyTestClaimsEnded(ctx), "/pay/gamma/intent", f.bearer(), key, body)
		release()
		firstW := <-first

		firstAnswer := moneyTestAnswer[moneyTestGammaIntent](t, "the code intent", firstW)
		if firstAnswer.Error != nil {
			t.Fatalf("the code intent was refused: %+v", firstAnswer.Error)
		}
		if repeatW.Code != http.StatusOK || repeatW.Body.String() != firstW.Body.String() {
			t.Errorf("the repeat was answered %d %s, not the first answer %s", repeatW.Code, repeatW.Body.String(), firstW.Body.String())
		}
		if count := intents(); count != 1 {
			t.Fatalf("a code request whose copy ended after its commit made %d intents, want one (first %s)", count, firstAnswer.IntentId)
		}
	})
}

// A code request whose copy ended before its commit (its process crashed
// before it) committed nothing: once its claim's time ends, a repeat takes
// the claim over and runs, and the copy, were it to go on, commits nothing,
// since the key's record is no longer its claim. It is answered a server
// error, and the answer of the repeat that holds the key stands for every
// later repeat. One intent.
func TestGammaCodeIntentCopyThatEndedBeforeItsCommitIsTakenOver(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}
		intents := func() int {
			return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId)
		}

		// the first copy stops in its recording transaction, before its
		// insert, as a process that ends there leaves it
		entered, release := controller.MoneyIdempotencyTestHoldGammaBeforeInsert(t)
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never reached its insert")
		}
		// the client's repeat, once the claim's time ended
		repeatW := f.post(moneyIdempotencyTestClaimsEnded(ctx), "/pay/gamma/intent", f.bearer(), key, body)
		release()
		firstW := <-first

		repeat := moneyTestAnswer[moneyTestGammaIntent](t, "the repeat that took the claim over", repeatW)
		if repeat.Error != nil {
			t.Fatalf("the repeat was refused: %+v", repeat.Error)
		}
		if firstW.Code < http.StatusInternalServerError {
			t.Errorf("the copy whose claim was taken over was answered %d %s, not a server error", firstW.Code, firstW.Body.String())
		}
		againW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		if againW.Code != http.StatusOK || againW.Body.String() != repeatW.Body.String() {
			t.Errorf("a later repeat was answered %d %s, not the answer of the repeat that holds the key %s", againW.Code, againW.Body.String(), repeatW.Body.String())
		}
		if count := intents(); count != 1 {
			t.Fatalf("a code request whose copy ended before its commit made %d intents, want one (repeat %s)", count, repeat.IntentId)
		}
	})
}
