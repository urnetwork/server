package controller

// The one retry of a store call that failed transiently (owner, 2026-12-09:
// "Retry once with backoff").
//
// Every store API call of the payment reconciliation counted as a failure on
// its first bad answer, and one failure makes the whole run a failing run for
// warp's PaymentReconcileStoreErrors (three failing runs in a day fire it).
// The stores answer a few calls of a healthy run with a transient error: the
// Android Publisher API a 503 on some of a thousand purchase reads, the App
// Store Server API a 500 with its GeneralInternalRetryableError. Once the
// Play pass ran to completion again, almost every run carried one, so the
// alert would no longer tell a failing leg from a store's passing hiccup.
//
// A call that fails transiently (paymentReconcileRetryable) is sent once more
// after a short wait:
//   - transient: a 5xx answer from any store, or an App Store answer whose
//     errorCode Apple documents as retryable (appleRetryableErrorCodes). A 4xx,
//     rate limits included, a transport error and any other failure is never
//     retried;
//   - the wait is the settings' StoreRetryDelay plus a random part of
//     StoreRetryJitter, so the retries of many calls don't land together;
//   - the retry is a store call of its own: it spends one call of the leg's
//     budget, and is not taken past the run's time budget or with the budget
//     spent;
//   - the run's waits together stay within StoreRetryMaxDelay, so a store that
//     fails every call can't stall the run: past it a transient failure counts
//     at once;
//   - a retry that fails too is the call's one failure, recorded as before.
//
// Each store's retries are counted in its heartbeat details ("retries"), and
// the transient failures past the delay bound or the budget ("retries_skipped").

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	mathrand "math/rand/v2"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The App Store Server API's error codes Apple documents as retryable: the
// same request may succeed when sent again. Facts of Apple's API.
var appleRetryableErrorCodes = map[int64]bool{
	// AccountNotFoundRetryableError
	4040002: true,
	// AppNotFoundRetryableError
	4040004: true,
	// OriginalTransactionIdNotFoundRetryableError
	4040006: true,
	// GeneralInternalRetryableError
	5000001: true,
}

// Whether a store call's error is transient, worth its one retry (see the file
// header): a 5xx answer from any store, or an App Store answer whose errorCode
// Apple documents as retryable. Every other error is not.
func paymentReconcileRetryable(store string, err error) bool {
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if http.StatusInternalServerError <= statusErr.StatusCode && statusErr.StatusCode <= 599 {
		return true
	}
	if store != model.SubscriptionMarketApple {
		return false
	}
	var apiError struct {
		ErrorCode int64 `json:"errorCode"`
	}
	if json.Unmarshal([]byte(statusErr.ResponseBody), &apiError) != nil {
		return false
	}
	return appleRetryableErrorCodes[apiError.ErrorCode]
}

// Makes one store API call of store, whose first attempt the caller already
// spent from the leg's budget, and sends it once more after a short wait when
// it failed transiently (paymentReconcileRun.waitToRetry). The retry's answer,
// success or failure, is the call's.
func paymentReconcileStoreCall[T any](run *paymentReconcileRun, store string, call func() (T, error)) (T, error) {
	result, err := call()
	if err == nil || !paymentReconcileRetryable(store, err) || !run.waitToRetry(store) {
		return result, err
	}
	return call()
}

// Takes and waits out the retry of a store call that failed transiently:
// false when the retry is not taken (the run waited its StoreRetryMaxDelay
// for retries, the leg has no call left for it, the run's time budget passed,
// or the run's context ended during the wait), and the first failure stands.
// The retry spends one call of the leg's budget. A retry not taken for want
// of budget leaves the budget as it was, so the leg's own next call finds it
// spent and reports the leg's exhaustion as it always has.
func (self *paymentReconcileRun) waitToRetry(store string) bool {
	settings := self.runSettings()
	detail := self.storeDetail(store)
	skip := func() bool {
		skipped, _ := detail["retries_skipped"].(int)
		detail["retries_skipped"] = skipped + 1
		return false
	}
	if settings.StoreRetryMaxDelay <= 0 {
		return false
	}
	delay := max(settings.StoreRetryDelay, 0)
	if 0 < settings.StoreRetryJitter {
		delay += time.Duration(mathrand.Int64N(int64(settings.StoreRetryJitter) + 1))
	}
	if settings.StoreRetryMaxDelay < self.retryDelay+delay {
		return skip()
	}
	if self.budget <= 0 || self.pastDeadline() || !self.spend(store) {
		return skip()
	}
	self.retryDelay += delay
	retries, _ := detail["retries"].(int)
	detail["retries"] = retries + 1
	return paymentReconcileRetrySleep(self.clientSession.Ctx, delay)
}

// Waits d before a retry: false when ctx ends first. Replaceable only by
// tests, which record the waits instead of sleeping.
var paymentReconcileRetrySleep = func(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
