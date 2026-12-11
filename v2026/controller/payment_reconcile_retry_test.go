package controller

// The one retry of a store call that failed transiently
// (payment_reconcile_retry.go), on a run built without the database and a fake
// store served over HTTP. The waits are recorded, never slept.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A fake store API: each request gets the next scripted answer, and a 200
// with a small object once the script is spent.
type paymentReconcileRetryTestStore struct {
	stateLock sync.Mutex
	answers   []paymentReconcileRetryTestAnswer
	requests  int
	server    *httptest.Server
}

// One scripted answer: an HTTP status and, for the App Store, its error code.
type paymentReconcileRetryTestAnswer struct {
	status    int
	errorCode int64
}

type paymentReconcileRetryTestObject struct {
	Ok bool `json:"ok"`
}

func newPaymentReconcileRetryTestStore(t testing.TB, answers ...paymentReconcileRetryTestAnswer) *paymentReconcileRetryTestStore {
	store := &paymentReconcileRetryTestStore{answers: answers}
	store.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		store.stateLock.Lock()
		store.requests += 1
		var answer *paymentReconcileRetryTestAnswer
		if 0 < len(store.answers) {
			answer = &store.answers[0]
			store.answers = store.answers[1:]
		}
		store.stateLock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if answer != nil {
			w.WriteHeader(answer.status)
			json.NewEncoder(w).Encode(map[string]any{"errorCode": answer.errorCode, "errorMessage": "synthetic failure"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	t.Cleanup(store.server.Close)
	return store
}

// One read of the fake store, as the reconciler's store calls read theirs.
func (self *paymentReconcileRetryTestStore) read(ctx context.Context) (*paymentReconcileRetryTestObject, error) {
	return server.HttpGetRequireStatusOk[*paymentReconcileRetryTestObject](
		ctx,
		self.server.URL,
		server.NoCustomHeaders,
		server.ResponseJsonObject[*paymentReconcileRetryTestObject],
	)
}

func (self *paymentReconcileRetryTestStore) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

// A run with settings, a leg of budget calls, and its waits recorded in
// waits instead of slept.
func paymentReconcileRetryTestRun(t testing.TB, settings *PaymentReconcileSettings, store string, budget int, waits *[]time.Duration) *paymentReconcileRun {
	run := paymentReconcileBudgetTestRun(settings)
	run.clientSession = session.Testing_CreateClientSession(context.Background(), nil)
	t.Cleanup(run.clientSession.Cancel)
	settings.LegApiBudget = budget
	run.beginLeg(store, paymentReconcileLegAll, true)
	previousSleep := paymentReconcileRetrySleep
	paymentReconcileRetrySleep = func(ctx context.Context, d time.Duration) bool {
		*waits = append(*waits, d)
		return ctx.Err() == nil
	}
	t.Cleanup(func() { paymentReconcileRetrySleep = previousSleep })
	return run
}

// The settings of these tests: 1 s plus up to 1 s per retry, 5 s in all.
func paymentReconcileRetryTestSettings() *PaymentReconcileSettings {
	settings := DefaultPaymentReconcileSettings()
	settings.StoreRetryDelay = time.Second
	settings.StoreRetryJitter = time.Second
	settings.StoreRetryMaxDelay = 5 * time.Second
	return settings
}

// The reported shape: Play answers one purchase read with a 503 and the same
// read a moment later with the purchase. The call waits once, between 1 and 2
// s, sends the read again, and returns the purchase: no failure. The retry is
// a store call of its own, spent from the leg's budget.
func TestPaymentReconcileStoreCallRetriesA503Once(t *testing.T) {
	waits := []time.Duration{}
	store := model.SubscriptionMarketGoogle
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
	fake := newPaymentReconcileRetryTestStore(t, paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable})

	connect.AssertEqual(t, run.spend(store), true)
	object, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
		return fake.read(run.clientSession.Ctx)
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, object.Ok, true)
	connect.AssertEqual(t, fake.requestCount(), 2)
	connect.AssertEqual(t, len(waits), 1)
	if waits[0] < time.Second || 2*time.Second < waits[0] {
		t.Fatalf("waited %s before the retry, want 1 to 2 s", waits[0])
	}
	connect.AssertEqual(t, run.budget, 8)
	connect.AssertEqual(t, run.storeDetails[store]["retries"], 1)
}

// A retry that fails too is the call's one failure: two 503s return the
// second, after one wait, and nothing is sent a third time.
func TestPaymentReconcileStoreCallCountsTwo503sAsOneFailure(t *testing.T) {
	waits := []time.Duration{}
	store := model.SubscriptionMarketGoogle
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
	fake := newPaymentReconcileRetryTestStore(t,
		paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable},
		paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable},
	)

	_, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
		return fake.read(run.clientSession.Ctx)
	})
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want the second 503", err)
	}
	connect.AssertEqual(t, fake.requestCount(), 2)
	connect.AssertEqual(t, len(waits), 1)
}

// A 4xx is never retried, rate limits included, and neither is an App Store
// error code Apple does not document as retryable: one request, no wait.
func TestPaymentReconcileStoreCallNeverRetriesAClientError(t *testing.T) {
	for _, c := range []struct {
		store  string
		answer paymentReconcileRetryTestAnswer
	}{
		{store: model.SubscriptionMarketGoogle, answer: paymentReconcileRetryTestAnswer{status: http.StatusBadRequest}},
		{store: model.SubscriptionMarketGoogle, answer: paymentReconcileRetryTestAnswer{status: http.StatusForbidden}},
		{store: model.SubscriptionMarketGoogle, answer: paymentReconcileRetryTestAnswer{status: http.StatusTooManyRequests}},
		{store: model.SubscriptionMarketStripe, answer: paymentReconcileRetryTestAnswer{status: http.StatusNotFound}},
		// TransactionIdNotFoundError and RateLimitExceededError
		{store: model.SubscriptionMarketApple, answer: paymentReconcileRetryTestAnswer{status: http.StatusNotFound, errorCode: 4040010}},
		{store: model.SubscriptionMarketApple, answer: paymentReconcileRetryTestAnswer{status: http.StatusTooManyRequests, errorCode: 4290000}},
		// an App Store retryable code is the App Store's alone
		{store: model.SubscriptionMarketGoogle, answer: paymentReconcileRetryTestAnswer{status: http.StatusNotFound, errorCode: 4040006}},
	} {
		waits := []time.Duration{}
		run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), c.store, 10, &waits)
		fake := newPaymentReconcileRetryTestStore(t, c.answer)
		_, err := paymentReconcileStoreCall(run, c.store, func() (*paymentReconcileRetryTestObject, error) {
			return fake.read(run.clientSession.Ctx)
		})
		if err == nil {
			t.Fatalf("%s %d/%d: no error, want the answer's", c.store, c.answer.status, c.answer.errorCode)
		}
		if fake.requestCount() != 1 || len(waits) != 0 {
			t.Fatalf("%s %d/%d: %d requests and %d waits, want one request and no wait", c.store, c.answer.status, c.answer.errorCode, fake.requestCount(), len(waits))
		}
	}
}

// The App Store's transient answers are retried: any 5xx, and the error codes
// Apple documents as retryable, whatever their status.
func TestPaymentReconcileStoreCallRetriesAppStoreRetryableErrors(t *testing.T) {
	for _, answer := range []paymentReconcileRetryTestAnswer{
		{status: http.StatusInternalServerError, errorCode: 5000001},
		{status: http.StatusInternalServerError, errorCode: 5000000},
		{status: http.StatusNotFound, errorCode: 4040006},
		{status: http.StatusNotFound, errorCode: 4040002},
		{status: http.StatusNotFound, errorCode: 4040004},
	} {
		waits := []time.Duration{}
		store := model.SubscriptionMarketApple
		run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
		fake := newPaymentReconcileRetryTestStore(t, answer)
		object, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
			return fake.read(run.clientSession.Ctx)
		})
		if err != nil || !object.Ok || fake.requestCount() != 2 || len(waits) != 1 {
			t.Fatalf("%d/%d: err %v, %d requests, %d waits; want the retry's answer after one wait", answer.status, answer.errorCode, err, fake.requestCount(), len(waits))
		}
	}
}

// A store that fails every call can't stall the run: its waits together stay
// within StoreRetryMaxDelay (5 s here), each between 1 and 2 s. Past the bound
// a transient failure counts at once, without a retry, and the heartbeat
// details count the retries taken and those skipped.
func TestPaymentReconcileStoreCallRetryWaitsStayBounded(t *testing.T) {
	waits := []time.Duration{}
	store := model.SubscriptionMarketGoogle
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 100, &waits)
	answers := []paymentReconcileRetryTestAnswer{}
	for range 40 {
		answers = append(answers, paymentReconcileRetryTestAnswer{status: http.StatusBadGateway})
	}
	fake := newPaymentReconcileRetryTestStore(t, answers...)

	failures := 0
	for range 10 {
		connect.AssertEqual(t, run.spend(store), true)
		if _, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
			return fake.read(run.clientSession.Ctx)
		}); err != nil {
			failures += 1
		}
	}
	connect.AssertEqual(t, failures, 10)

	total := time.Duration(0)
	for _, wait := range waits {
		if wait < time.Second || 2*time.Second < wait {
			t.Fatalf("waited %s, want 1 to 2 s", wait)
		}
		total += wait
	}
	if 5*time.Second < total {
		t.Fatalf("the run waited %s for retries, want at most 5 s", total)
	}
	// at least two waits fit under 5 s, at most five
	if len(waits) < 2 || 5 < len(waits) {
		t.Fatalf("%d retries, want 2 to 5 within the bound", len(waits))
	}
	connect.AssertEqual(t, fake.requestCount(), 10+len(waits))
	connect.AssertEqual(t, run.storeDetails[store]["retries"], len(waits))
	connect.AssertEqual(t, run.storeDetails[store]["retries_skipped"], 10-len(waits))
	connect.AssertEqual(t, run.retryDelay, total)
}

// The retry is a store call of its own: with the leg's budget spent it is not
// taken, and the leg is not marked exhausted by it (its own next call finds
// the budget spent); past the run's time budget it is not taken either.
func TestPaymentReconcileStoreCallRetryNeedsTheLegsBudget(t *testing.T) {
	waits := []time.Duration{}
	store := model.SubscriptionMarketApple
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 1, &waits)
	fake := newPaymentReconcileRetryTestStore(t, paymentReconcileRetryTestAnswer{status: http.StatusInternalServerError, errorCode: 5000001})

	connect.AssertEqual(t, run.spend(store), true)
	_, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
		return fake.read(run.clientSession.Ctx)
	})
	if err == nil {
		t.Fatalf("no error, want the first failure with no call left for a retry")
	}
	connect.AssertEqual(t, fake.requestCount(), 1)
	connect.AssertEqual(t, len(waits), 0)
	connect.AssertEqual(t, run.leg.exhausted, false)
	connect.AssertEqual(t, run.storeDetails[store]["retries_skipped"], 1)

	// past the run's time budget
	deadlineWaits := []time.Duration{}
	late := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &deadlineWaits)
	late.deadline = late.now
	late.clock = func() time.Time { return late.now }
	lateFake := newPaymentReconcileRetryTestStore(t, paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable})
	_, err = paymentReconcileStoreCall(late, store, func() (*paymentReconcileRetryTestObject, error) {
		return lateFake.read(late.clientSession.Ctx)
	})
	if err == nil || lateFake.requestCount() != 1 || len(deadlineWaits) != 0 {
		t.Fatalf("past the time budget: err %v, %d requests, %d waits; want no retry", err, lateFake.requestCount(), len(deadlineWaits))
	}
}

// A run whose context ends during the wait sends no retry: the first failure
// stands. A zero StoreRetryMaxDelay retries nothing.
func TestPaymentReconcileStoreCallRetryEndsWithTheRun(t *testing.T) {
	waits := []time.Duration{}
	store := model.SubscriptionMarketStripe
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
	fake := newPaymentReconcileRetryTestStore(t, paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable})
	paymentReconcileRetrySleep = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		run.clientSession.Cancel()
		return false
	}
	_, err := paymentReconcileStoreCall(run, store, func() (*paymentReconcileRetryTestObject, error) {
		return fake.read(context.Background())
	})
	if err == nil || fake.requestCount() != 1 || len(waits) != 1 {
		t.Fatalf("canceled during the wait: err %v, %d requests, %d waits; want the first failure and no retry", err, fake.requestCount(), len(waits))
	}

	settings := paymentReconcileRetryTestSettings()
	settings.StoreRetryMaxDelay = 0
	offWaits := []time.Duration{}
	off := paymentReconcileRetryTestRun(t, settings, store, 10, &offWaits)
	offFake := newPaymentReconcileRetryTestStore(t, paymentReconcileRetryTestAnswer{status: http.StatusServiceUnavailable})
	_, err = paymentReconcileStoreCall(off, store, func() (*paymentReconcileRetryTestObject, error) {
		return offFake.read(off.clientSession.Ctx)
	})
	if err == nil || offFake.requestCount() != 1 || len(offWaits) != 0 {
		t.Fatalf("retries off: err %v, %d requests, %d waits; want no retry", err, offFake.requestCount(), len(offWaits))
	}
}

// What counts as transient: every 5xx of any store, the App Store's
// documented retryable codes, and a Play 401 (the token it was sent with was
// refused and dropped); never a 4xx otherwise, or an error that is not a
// store's answer. Transport errors: TestPaymentReconcileRetryableTransportErrors.
func TestPaymentReconcileRetryableErrors(t *testing.T) {
	statusErr := func(status int, body string) error {
		return &server.HttpStatusError{StatusCode: status, Status: http.StatusText(status), ResponseBody: body}
	}
	for _, c := range []struct {
		store     string
		err       error
		retryable bool
	}{
		{store: model.SubscriptionMarketGoogle, err: statusErr(500, ""), retryable: true},
		{store: model.SubscriptionMarketGoogle, err: statusErr(503, `{"error":{"code":503}}`), retryable: true},
		{store: model.SubscriptionMarketStripe, err: statusErr(502, "bad gateway"), retryable: true},
		{store: model.SubscriptionMarketApple, err: statusErr(504, ""), retryable: true},
		{store: model.SubscriptionMarketApple, err: statusErr(500, `{"errorCode":5000001}`), retryable: true},
		{store: model.SubscriptionMarketApple, err: statusErr(404, `{"errorCode":4040006}`), retryable: true},
		{store: model.SubscriptionMarketApple, err: statusErr(404, `{"errorCode":4040010}`), retryable: false},
		{store: model.SubscriptionMarketApple, err: statusErr(429, `{"errorCode":4290000}`), retryable: false},
		{store: model.SubscriptionMarketApple, err: statusErr(401, ""), retryable: false},
		{store: model.SubscriptionMarketGoogle, err: statusErr(404, `{"errorCode":4040006}`), retryable: false},
		{store: model.SubscriptionMarketGoogle, err: statusErr(410, ""), retryable: false},
		{store: model.SubscriptionMarketGoogle, err: statusErr(429, ""), retryable: false},
		{store: model.SubscriptionMarketGoogle, err: statusErr(401, `{"error":{"code":401}}`), retryable: true},
		{store: model.SubscriptionMarketStripe, err: statusErr(401, ""), retryable: false},
		{store: model.SubscriptionMarketStripe, err: errors.New("dial tcp: lookup api.stripe.com: i/o timeout"), retryable: false},
		{store: model.SubscriptionMarketApple, err: errors.New("the App Store answered the notification history with no page"), retryable: false},
	} {
		if got := paymentReconcileRetryable(c.store, c.err); got != c.retryable {
			t.Errorf("%s %v: retryable %t, want %t", c.store, c.err, got, c.retryable)
		}
	}
}
