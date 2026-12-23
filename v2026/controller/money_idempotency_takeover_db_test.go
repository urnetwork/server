package controller_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// A copy of a code request that stalls past its claim's time, while the
// client's repeat takes the key over and buys, must not answer a refusal: its
// client would take the refusal as the operation's answer, though the
// purchase was made (owner decision, 2026-12-11). The stalled copy, held at
// its first read of the clock, before its checks, finds the network's
// purchases of the minute spent by the time it resumes, a refusal its repeat
// did not meet. It answers a server error, so the client asks again with its
// key and gets the purchase. Before, it answered the rate-limit refusal.
func TestGammaCodeIntentCopyTakenOverAnswersNoRefusal(t *testing.T) {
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

		// the first copy stalls before its checks
		entered, release := controller.MoneyIdempotencyTestHoldGammaFirstClockRead(t)
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never read the clock")
		}
		// the client's repeat, once the claim's time ended, takes the key over
		// and buys
		repeatW := f.post(moneyIdempotencyTestClaimsEnded(ctx), "/pay/gamma/intent", f.bearer(), key, body)
		repeat := moneyTestAnswer[moneyTestGammaIntent](t, "the repeat that took the key over", repeatW)
		if repeat.Error != nil {
			release()
			t.Fatalf("the repeat was refused: %+v", repeat.Error)
		}
		// the stalled copy resumes to a refusal: the minute's purchases are
		// spent
		controller.MoneyIdempotencyTestSpendNetworkIntents(f.networkId)
		release()
		firstW := <-first

		if firstW.Code < http.StatusInternalServerError {
			t.Errorf("the copy whose key was taken over answered %d %s, not a server error", firstW.Code, firstW.Body.String())
		}
		againW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		if againW.Code != http.StatusOK || againW.Body.String() != repeatW.Body.String() {
			t.Errorf("a later repeat was answered %d %s, not the purchase %s", againW.Code, againW.Body.String(), repeatW.Body.String())
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, f.networkId); count != 1 {
			t.Fatalf("a code request whose stalled copy was taken over made %d intents, want one", count)
		}
	})
}
