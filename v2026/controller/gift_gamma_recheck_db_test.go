package controller_test

// A gift order paid with Gamma whose answer the app never got (ur.io audit
// URIO-3, SDK-W8). POST /pay/gift/gamma-intent recorded its key's answer after
// its handler, outside the purchase's transaction, so a copy that ended after
// the purchase committed (its COMMIT reply lost while the database was out of
// reach, or its process gone) left its key's outcome unknown for the record's
// day: every repeat was answered 409 idempotency_outcome_unknown, and nothing
// told the app whether the order existed. Pressing Give again made a second
// order, which the deposit also paid once the first was paid. The order's
// answer now commits with its purchase, as POST /pay/gamma/intent's does, so a
// repeat of its key gets the order; and GET /pay/gift/gamma-orders answers the
// account's orders that can still be charged, are being charged or were paid,
// for an app that has no key to repeat.
//
// The tests serve the routes through the api's real route table, with the
// simulated chain, and the lost COMMIT reply of the lost commit tests
// (money_idempotency_lost_commit_db_test.go). They use only the routes and
// the seams a server without the fix has, so they run against one too, where
// they fail.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A gift of two Pro years for the buyer.
func giftGammaRecheckTestBody() map[string]any {
	return map[string]any{
		"quantity":  2,
		"delivery":  model.GiftDeliveryMe,
		"email":     "buyer@synthetic.example",
		"message":   "Synthetic gift.",
		"signature": "Sam",
	}
}

// A gift order of the network paid with Gamma, and its purchase.
type giftGammaRecheckTestMade struct {
	orderId  string
	intentId string
}

// The network's gift orders paid with Gamma, by purchase.
func giftGammaRecheckTestOrdersMade(t testing.TB, ctx context.Context, networkId server.Id) []giftGammaRecheckTestMade {
	t.Helper()
	made := []giftGammaRecheckTestMade{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT gift_order.gift_order_id, gamma_payment_intent.intent_id
				FROM gift_order
				INNER JOIN gamma_payment_intent ON gamma_payment_intent.intent_id = gift_order.gamma_intent_id
				WHERE gamma_payment_intent.network_id = $1
				ORDER BY gamma_payment_intent.intent_id
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var orderId, intentId server.Id
				server.Raise(result.Scan(&orderId, &intentId))
				made = append(made, giftGammaRecheckTestMade{orderId: orderId.String(), intentId: intentId.String()})
			}
		})
	})
	return made
}

type giftGammaRecheckTestIntent struct {
	IntentId      string          `json:"intent_id"`
	DepositHotkey string          `json:"deposit_hotkey"`
	OrderId       string          `json:"order_id"`
	OrderToken    string          `json:"order_token"`
	Error         *moneyTestError `json:"error"`
}

// The repeat answered the order made, with its token: it opens the order.
func giftGammaRecheckTestAnswersTheOrder(t testing.TB, ctx context.Context, f *moneyRouteFixture, what string, w *httptest.ResponseRecorder, made giftGammaRecheckTestMade) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Errorf("%s was answered %d %s, not the order %s", what, w.Code, w.Body.String(), made.orderId)
		return
	}
	answer := &giftGammaRecheckTestIntent{}
	if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil || answer.Error != nil || answer.OrderId != made.orderId || answer.IntentId != made.intentId || answer.OrderToken == "" {
		t.Errorf("%s was answered %s, not the order %s and its purchase %s", what, w.Body.String(), made.orderId, made.intentId)
		return
	}
	statusW := f.post(ctx, "/pay/gift/order", "", "", map[string]any{"order_id": answer.OrderId, "token": answer.OrderToken})
	if statusW.Code != http.StatusOK {
		t.Errorf("%s: its order token read %d %s", what, statusW.Code, statusW.Body.String())
	}
}

// The root cause: a gift order whose COMMIT reply was lost after the database
// committed it, with the database then out of reach, could not tell whether it
// committed. Its request was answered a server error (the order's removal
// failed in the dark) and left its key's claim; a repeat of the key, once the
// claim's time ended, was answered 409 idempotency_outcome_unknown, for the
// record's day, and the user's next Give made a second order. The request is
// answered outcome unknown, and the repeat gets the order, which committed
// with its answer. With a key and without; nothing is made twice.
func TestGiftGammaIntentWhoseCommitOutcomeCannotBeReadAnswersItsRepeatWithTheOrder(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		gamma.Run()
		body := giftGammaRecheckTestBody()

		for _, key := range moneyTestLostCommitKeys() {
			f := newMoneyRouteFixture(t, ctx)
			ordersBefore := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order`)
			fault := &moneyTestLostCommit{mark: "INSERT INTO gamma_payment_intent", committed: true, unreachable: true}
			lostW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gift/gamma-intent", f.bearer(), key, body)
			if !fault.wasLost() {
				t.Fatalf("key %q: no commit reply was lost", key)
			}
			var refusal struct {
				Code string `json:"code"`
			}
			if lostW.Code != http.StatusConflict || json.Unmarshal(lostW.Body.Bytes(), &refusal) != nil || refusal.Code != "idempotency_outcome_unknown" {
				t.Errorf("key %q: a gift order whose outcome could not be read was answered %d %s, not outcome unknown", key, lostW.Code, lostW.Body.String())
			}
			made := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId)
			if len(made) != 1 {
				t.Fatalf("key %q: the gift order that committed made %v", key, made)
			}
			if key != "" {
				// the client's repeat under its key, once the claim's time
				// ended
				repeatW := f.post(moneyIdempotencyTestClaimsEnded(ctx), "/pay/gift/gamma-intent", f.bearer(), key, body)
				giftGammaRecheckTestAnswersTheOrder(t, ctx, f, "key "+key+": its repeat", repeatW, made[0])
			}
			if again := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId); len(again) != 1 || again[0] != made[0] {
				t.Errorf("key %q: the order and its repeat made %v, want %v", key, again, made)
			}
			if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order`) - ordersBefore; count != 1 {
				t.Errorf("key %q: the order and its repeat stored %d orders, want one", key, count)
			}
		}
	})
}

// The root cause for a copy that ended after its commit: a gift order whose
// copy committed its purchase and then ended before the gate recorded its
// answer (its process crashed after the commit) left a claim that no answer
// replaced, and the repeats of its key were answered outcome unknown for the
// record's day. The answer commits with the purchase, and the repeat, sent
// once the claim's time ended, is answered with it. One order.
func TestGiftGammaIntentCommittedBeforeItsCopyEndedAnswersItsRepeat(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := giftGammaRecheckTestBody()

		// the first copy commits its purchase and stops there, its answer not
		// recorded by the gate, as a process that ends there leaves it
		entered, release := controller.MoneyIdempotencyTestHoldGammaAfterCommit(t)
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), key, body)
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never committed")
		}
		// the client's repeat, once the claim's time ended
		repeatW := f.post(moneyIdempotencyTestClaimsEnded(ctx), "/pay/gift/gamma-intent", f.bearer(), key, body)
		release()
		firstW := <-first

		made := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId)
		if len(made) != 1 {
			t.Fatalf("a gift order whose copy ended after its commit made %v, want one", made)
		}
		giftGammaRecheckTestAnswersTheOrder(t, ctx, f, "the first copy", firstW, made[0])
		giftGammaRecheckTestAnswersTheOrder(t, ctx, f, "the repeat", repeatW, made[0])
		if repeatW.Code == http.StatusOK && repeatW.Body.String() != firstW.Body.String() {
			t.Errorf("the repeat was answered %s, not the first answer %s", repeatW.Body.String(), firstW.Body.String())
		}
		if again := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId); len(again) != 1 {
			t.Errorf("the order and its repeat made %v, want one", again)
		}
	})
}

// GET /pay/gift/gamma-orders as the app reads it.
type giftGammaRecheckTestOrders struct {
	Orders []*struct {
		OrderId  string `json:"order_id"`
		Status   string `json:"status"`
		Quantity int    `json:"quantity"`
		Purchase *struct {
			IntentId      string `json:"intent_id"`
			StatusToken   string `json:"status_token"`
			AmountGamma   string `json:"amount_gamma"`
			DepositHotkey string `json:"deposit_hotkey"`
			MintCommand   string `json:"mint_command"`
			Status        *struct {
				Status string `json:"status"`
			} `json:"status"`
		} `json:"purchase"`
	} `json:"orders"`
}

// Reads the account's gift orders paid with Gamma, with the credential when
// authorization is not "".
func giftGammaRecheckTestRead(ctx context.Context, f *moneyRouteFixture, authorization string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/pay/gift/gamma-orders", nil).WithContext(ctx)
	r.RemoteAddr = "198.51.100.42:4000"
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	controller.MoneyIdempotencyTestResetLimiters()
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

// The root cause for an app with no key to repeat: a gift order was made and
// its answer never reached the app (a lost answer, an operation that ended at
// its deadline, a reload), and nothing read whether an order existed, so the
// app could neither show it nor stop a second Give, which the deposit also
// paid once the first was paid. GET /pay/gift/gamma-orders answers the order,
// open with its purchase to pay, and paid once the deposit paid it; another
// account reads none of it.
func TestGiftGammaOrdersAnswerAnOrderWhoseAnswerWasLost(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		other := newMoneyRouteFixture(t, ctx)
		gamma.Run()

		// the order is made, and its answer never reaches the app
		f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), server.NewId().String(), giftGammaRecheckTestBody())
		made := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId)
		if len(made) != 1 {
			t.Fatalf("the gift order made %v, want one", made)
		}

		readW := giftGammaRecheckTestRead(ctx, f, f.bearer())
		read := moneyTestAnswer[giftGammaRecheckTestOrders](t, "the re-check", readW)
		if len(read.Orders) != 1 || read.Orders[0].OrderId != made[0].orderId || read.Orders[0].Status != model.GiftOrderStatusPending || read.Orders[0].Quantity != 2 {
			t.Fatalf("the re-check was answered %s, not the open order %s", readW.Body.String(), made[0].orderId)
		}
		purchase := read.Orders[0].Purchase
		if purchase == nil || purchase.IntentId != made[0].intentId || purchase.StatusToken != "" || purchase.DepositHotkey == "" ||
			!strings.Contains(purchase.MintCommand, purchase.DepositHotkey) || purchase.Status == nil || purchase.Status.Status != "pending" {
			t.Fatalf("the re-check answered the purchase %s, not the open purchase %s to pay", readW.Body.String(), made[0].intentId)
		}
		if cacheControl := readW.Header().Get("Cache-Control"); cacheControl != "no-store" {
			t.Errorf("the re-check's cache control is %q", cacheControl)
		}
		otherW := giftGammaRecheckTestRead(ctx, other, other.bearer())
		if otherRead := moneyTestAnswer[giftGammaRecheckTestOrders](t, "another account's re-check", otherW); len(otherRead.Orders) != 0 {
			t.Errorf("another account's re-check was answered %s", otherW.Body.String())
		}
		if signedOutW := giftGammaRecheckTestRead(ctx, f, ""); signedOutW.Code != http.StatusUnauthorized {
			t.Errorf("a signed-out re-check was answered %d %s", signedOutW.Code, signedOutW.Body.String())
		}

		// the deposit pays it on the biller's next run: the re-check answers
		// it paid, so the app does not give again
		gamma.FundDeposit(purchase.DepositHotkey, 100_000_000_000)
		for range 2 {
			gamma.Run()
			gamma.Mine()
		}
		gamma.Run()
		readW = giftGammaRecheckTestRead(ctx, f, f.bearer())
		read = moneyTestAnswer[giftGammaRecheckTestOrders](t, "the re-check after payment", readW)
		if len(read.Orders) != 1 || read.Orders[0].OrderId != made[0].orderId || read.Orders[0].Status != model.GiftOrderStatusPaid ||
			read.Orders[0].Purchase == nil || read.Orders[0].Purchase.Status == nil || read.Orders[0].Purchase.Status.Status != "paid" {
			t.Fatalf("the re-check after payment was answered %s, not the paid order %s", readW.Body.String(), made[0].orderId)
		}
	})
}

// POST /pay/gift/gamma-cancel as the app answers it.
type giftGammaRecheckTestCancelled struct {
	Cancelled bool            `json:"cancelled"`
	Status    string          `json:"status"`
	Error     *moneyTestError `json:"error"`
}

// Cancels a gift order by its id alone, with the credential when
// authorization is not "": the sign-in path, for an app that has no token.
func giftGammaRecheckTestCancelBySignIn(ctx context.Context, f *moneyRouteFixture, authorization string, orderId string) *httptest.ResponseRecorder {
	return f.post(ctx, "/pay/gift/gamma-cancel", authorization, "", map[string]any{"order_id": orderId})
}

// The open gift order the re-check lists, the only one, and its purchase's
// deposit hotkey: all the app knows of an order whose answer it never got.
func giftGammaRecheckTestReadOpenOrder(t testing.TB, ctx context.Context, f *moneyRouteFixture) (orderId string, depositHotkey string) {
	t.Helper()
	readW := giftGammaRecheckTestRead(ctx, f, f.bearer())
	read := moneyTestAnswer[giftGammaRecheckTestOrders](t, "the re-check", readW)
	if len(read.Orders) != 1 || read.Orders[0].Status != model.GiftOrderStatusPending || read.Orders[0].Purchase == nil {
		t.Fatalf("the re-check was answered %s, not one open order", readW.Body.String())
	}
	return read.Orders[0].OrderId, read.Orders[0].Purchase.DepositHotkey
}

// The network's gift purchases that are voided.
func giftGammaRecheckTestVoided(t testing.TB, ctx context.Context, f *moneyRouteFixture) int {
	t.Helper()
	return moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND item = 'gift_pro_year' AND voided_at IS NOT NULL`, f.networkId)
}

// The root cause for cancelling an order whose answer was lost: POST
// /pay/gift/gamma-cancel took only the order's token, which the app never got
// and which is stored only as a digest, so the app could not cancel the order
// it found with GET /pay/gift/gamma-orders, and a deposit the buyer filled
// later for something else paid the abandoned gift first. With the order's id
// from the re-check and the paying account's sign-in, the cancel voids its
// purchase: the re-check no longer lists it, and the deposit never pays it.
func TestGiftGammaCancelBySignInCancelsAnOrderWhoseAnswerWasLost(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()

		// the order is made, and its answer never reaches the app
		f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), server.NewId().String(), giftGammaRecheckTestBody())
		made := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId)
		if len(made) != 1 {
			t.Fatalf("the gift order made %v, want one", made)
		}
		orderId, depositHotkey := giftGammaRecheckTestReadOpenOrder(t, ctx, f)

		cancelW := giftGammaRecheckTestCancelBySignIn(ctx, f, f.bearer(), orderId)
		cancelled := moneyTestAnswer[giftGammaRecheckTestCancelled](t, "the cancel by sign-in", cancelW)
		if !cancelled.Cancelled || cancelled.Status != model.GiftOrderStatusPending || cancelled.Error != nil {
			t.Fatalf("the cancel by sign-in was answered %s, not cancelled", cancelW.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 1 {
			t.Fatalf("the cancel by sign-in voided %d purchases, want one", voided)
		}
		readW := giftGammaRecheckTestRead(ctx, f, f.bearer())
		if read := moneyTestAnswer[giftGammaRecheckTestOrders](t, "the re-check after the cancel", readW); len(read.Orders) != 0 {
			t.Errorf("the re-check after the cancel was answered %s, not no order", readW.Body.String())
		}
		// a repeat answers the same
		againW := giftGammaRecheckTestCancelBySignIn(ctx, f, f.bearer(), orderId)
		if againW.Code != http.StatusOK || againW.Body.String() != cancelW.Body.String() {
			t.Errorf("the repeated cancel was answered %d %s, not %s", againW.Code, againW.Body.String(), cancelW.Body.String())
		}

		// the buyer fills the deposit later: the cancelled gift is never paid
		gamma.FundDeposit(depositHotkey, 100_000_000_000)
		for range 2 {
			gamma.Run()
			gamma.Mine()
		}
		gamma.Run()
		if spent := gamma.Spent(depositHotkey); spent != 0 {
			t.Errorf("the deposit paid %d units for a cancelled gift", spent)
		}
		if credited := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND credited_at IS NOT NULL`, f.networkId); credited != 0 {
			t.Errorf("%d cancelled gift purchases were credited", credited)
		}
	})
}

// The cancel by sign-in cancels only the signed-in account's own unpaid
// orders: another account's sign-in is answered exactly as an order that does
// not exist, and voids nothing; a signed-out request without a token is 401;
// an order whose spend is in flight is payment_in_progress, and a paid order
// cancelled false with its paid status, as the cancel by token answers them.
func TestGiftGammaCancelBySignInRefusesWhatItMayNotCancel(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		other := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), server.NewId().String(), giftGammaRecheckTestBody())
		orderId, depositHotkey := giftGammaRecheckTestReadOpenOrder(t, ctx, f)

		// another account: the answer of an order that does not exist
		otherW := giftGammaRecheckTestCancelBySignIn(ctx, other, other.bearer(), orderId)
		unknownW := giftGammaRecheckTestCancelBySignIn(ctx, other, other.bearer(), server.NewId().String())
		otherAnswer := moneyTestAnswer[giftGammaRecheckTestCancelled](t, "another account's cancel", otherW)
		if otherAnswer.Cancelled || otherAnswer.Status != "" || otherAnswer.Error == nil || otherAnswer.Error.Code != controller.PurchaseErrorCodeInvalidRequest {
			t.Errorf("another account's cancel was answered %s", otherW.Body.String())
		}
		if unknownW.Code != otherW.Code || unknownW.Body.String() != otherW.Body.String() {
			t.Errorf("another account's cancel was answered %d %s, an unknown order's %d %s", otherW.Code, otherW.Body.String(), unknownW.Code, unknownW.Body.String())
		}
		// signed out, without a token
		if signedOutW := giftGammaRecheckTestCancelBySignIn(ctx, f, "", orderId); signedOutW.Code != http.StatusUnauthorized {
			t.Errorf("a signed-out cancel without a token was answered %d %s, not 401", signedOutW.Code, signedOutW.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 0 {
			t.Fatalf("refused cancels voided %d purchases", voided)
		}

		// its spend in flight: payment_in_progress, and nothing is voided
		gamma.FundDeposit(depositHotkey, 100_000_000_000)
		gamma.Run()
		inFlightW := giftGammaRecheckTestCancelBySignIn(ctx, f, f.bearer(), orderId)
		inFlight := moneyTestAnswer[giftGammaRecheckTestCancelled](t, "the cancel in flight", inFlightW)
		if inFlight.Cancelled || inFlight.Status != model.GiftOrderStatusPending || inFlight.Error == nil || inFlight.Error.Code != controller.GiftErrorCodePaymentInProgress {
			t.Errorf("the cancel of an order whose spend is in flight was answered %s, not payment_in_progress", inFlightW.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 0 {
			t.Fatalf("the cancel in flight voided %d purchases", voided)
		}

		// paid: cancelled false, with the paid status
		for range 2 {
			gamma.Mine()
			gamma.Run()
		}
		readW := giftGammaRecheckTestRead(ctx, f, f.bearer())
		read := moneyTestAnswer[giftGammaRecheckTestOrders](t, "the re-check after payment", readW)
		if len(read.Orders) != 1 || read.Orders[0].Status != model.GiftOrderStatusPaid {
			t.Fatalf("the re-check after payment was answered %s, not the paid order", readW.Body.String())
		}
		paidW := giftGammaRecheckTestCancelBySignIn(ctx, f, f.bearer(), orderId)
		paid := moneyTestAnswer[giftGammaRecheckTestCancelled](t, "the cancel of a paid order", paidW)
		if paid.Cancelled || paid.Status != model.GiftOrderStatusPaid || paid.Error != nil {
			t.Errorf("the cancel of a paid order was answered %s, not cancelled false and paid", paidW.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 0 {
			t.Errorf("the cancel of a paid order voided %d purchases", voided)
		}
	})
}

// The re-check and the cancel by sign-in reach the gift orders paid from the
// network's Gamma deposit, which only the network may spend, so they are App
// admin as POST /pay/gift/gamma-intent is (owner 2026-12-15, after main's
// e67d2f853; AUTHZ1.md section 12). A client token of an ordinary network,
// which the URnetwork apps send, reads the order. Once the network is Embed,
// whose operator hands its client tokens to every user of its app, the same
// token is answered 403 with the client token gate's message by both: the
// re-check names no order and the cancel voids nothing. The network's root
// token still reads the order and cancels it. Before, the cancel served the
// Embed network's client token and voided the order's purchase, and the
// re-check named the order to it.
func TestGiftGammaOrdersAndCancelBySignInRefuseAnEmbedClientToken(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()

		// the network's root token makes the order
		f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), server.NewId().String(), giftGammaRecheckTestBody())
		if made := giftGammaRecheckTestOrdersMade(t, ctx, f.networkId); len(made) != 1 {
			t.Fatalf("the gift order made %v, want one", made)
		}
		orderId, _ := giftGammaRecheckTestReadOpenOrder(t, ctx, f)

		// an installation's client token, while the network is not Embed
		deviceId, clientId := server.NewId(), server.NewId()
		model.Testing_CreateDevice(ctx, f.networkId, deviceId, clientId, "synthetic app user", "test")
		clientBearer := "Bearer " + session.NewByJwt(f.networkId, f.userId, f.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
		readW := giftGammaRecheckTestRead(ctx, f, clientBearer)
		if read := moneyTestAnswer[giftGammaRecheckTestOrders](t, "an ordinary network's client token's re-check", readW); len(read.Orders) != 1 || read.Orders[0].OrderId != orderId {
			t.Fatalf("an ordinary network's client token's re-check was answered %s, not the order %s", readW.Body.String(), orderId)
		}

		clientLimit := 1000
		if err := model.EnableNetworkEmbed(ctx, f.networkId, &clientLimit); err != nil {
			t.Fatal(err)
		}
		if !model.NetworkRefusesClientAdmin(ctx, f.networkId) {
			t.Fatal("the Embed network is not known as one")
		}
		refused := []struct {
			what string
			w    *httptest.ResponseRecorder
		}{
			{"the re-check", giftGammaRecheckTestRead(ctx, f, clientBearer)},
			{"the cancel by sign-in", giftGammaRecheckTestCancelBySignIn(ctx, f, clientBearer, orderId)},
		}
		for _, c := range refused {
			if c.w.Code != http.StatusForbidden || strings.TrimSpace(c.w.Body.String()) != router.ClientCredentialRefusedMessage {
				t.Errorf("%s with the Embed network's client token was answered %d %s, not 403 refused", c.what, c.w.Code, c.w.Body.String())
			}
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 0 {
			t.Fatalf("the Embed network's client token voided %d gift purchases", voided)
		}

		// the network's root token reads the order, still open, and cancels it
		if readOrderId, _ := giftGammaRecheckTestReadOpenOrder(t, ctx, f); readOrderId != orderId {
			t.Fatalf("the root token's re-check names the order %s, not %s", readOrderId, orderId)
		}
		cancelW := giftGammaRecheckTestCancelBySignIn(ctx, f, f.bearer(), orderId)
		cancelled := moneyTestAnswer[giftGammaRecheckTestCancelled](t, "the root token's cancel by sign-in", cancelW)
		if !cancelled.Cancelled || cancelled.Status != model.GiftOrderStatusPending || cancelled.Error != nil {
			t.Fatalf("the root token's cancel by sign-in was answered %s, not cancelled", cancelW.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 1 {
			t.Fatalf("the root token's cancel voided %d gift purchases, want one", voided)
		}
	})
}
