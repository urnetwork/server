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
//     rate limits included, and any other failure is never retried, with
//     three exceptions (2026-12-11, the Play leg's failures of its own
//     making, play_api.go):
//   - a store call's transport failure before its request was sent (the
//     name did not resolve, the connection was not made, the TLS handshake
//     timed out) is transient whatever the call, since nothing reached the
//     store; a GET's connection reset or closed before its answer is
//     transient too, since a read sent twice changes nothing
//     (paymentReconcileTransportTransient). Only the HTTP client's errors
//     count: a database's never do;
//   - a Play call not sent for want of an access token (a *playApiAuthError) is
//     transient when the token endpoint failed on the way or answered a 5xx;
//   - a Play 401 is transient: the API refused the cached token the call was
//     sent with, play_api.go dropped it, and the retry fetches a fresh one;
//   - a coin's daemon or chain source is read the same way (owner: "Retry
//     once", read-only calls only): a read (cryptoRpcReadMethods) whose
//     transport failed (refused, closed, reset, timed out) or that came back a
//     5xx is transient (cryptoRpcTransientRead). That covers the crypto legs'
//     daemon reads (the wallet check, the re-verification, the ledger) and the
//     Solana legs' chain reads (paymentReconcileLegRpc). A JSON-RPC error and
//     a 4xx are not, and a call that may change a daemon never is, so nothing
//     that can move money or change a wallet is sent twice. The hosted
//     chain readers wait a 429 out themselves (crypto_rpc_pace.go), and only
//     one that outlasts those waits comes here;
//   - the wait is the settings' StoreRetryDelay plus a random part of
//     StoreRetryJitter, so the retries of many calls don't land together, and
//     long enough (4 to 8 s) to outlast the store's bursts: Play's 5xx come a
//     few at a time within about 3 s, so a retry 1 to 2 s later often met the
//     same burst;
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
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	mathrand "math/rand/v2"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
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
// header): a 5xx answer from any store, an App Store answer whose errorCode
// Apple documents as retryable, a daemon or chain read that failed on the way
// (cryptoRpcTransientRead), a store call's transport failure before its
// request was sent or a GET's before its answer
// (paymentReconcileTransportTransient), a Play call not sent because its
// token fetch failed transiently, or a Play 401. Every other error is not.
func paymentReconcileRetryable(store string, err error) bool {
	if cryptoRpcTransientRead(err) {
		return true
	}
	var authErr *playApiAuthError
	if errors.As(err, &authErr) {
		return authErr.transient
	}
	if paymentReconcileTransportTransient(err) {
		return true
	}
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if http.StatusInternalServerError <= statusErr.StatusCode && statusErr.StatusCode <= 599 {
		return true
	}
	if store == model.SubscriptionMarketGoogle {
		// the API refused the token the call was sent with: playApiGet
		// dropped it, and the retry fetches a fresh one
		return statusErr.StatusCode == http.StatusUnauthorized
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

// Whether err is an HTTP store call's transport failure worth its one retry:
// one before the request was sent (the name did not resolve, the connection
// was not made, the TLS handshake timed out), which is safe to send again
// whatever the call, since nothing reached the store; or a GET's or a HEAD's
// connection reset or closed before its answer, which reads again harmlessly.
// A POST's reset is not: the store may have acted on it. Only the HTTP
// client's errors count (a *url.Error), never a database's.
func paymentReconcileTransportTransient(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || urlErr.Err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(urlErr.Err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(urlErr.Err, &opErr) && opErr.Op == "dial" {
		return true
	}
	// net/http's handshake timeout has no exported type
	var timeoutErr interface{ Timeout() bool }
	if errors.As(urlErr.Err, &timeoutErr) && timeoutErr.Timeout() && strings.Contains(urlErr.Err.Error(), "TLS handshake timeout") {
		return true
	}
	// url.Error names the method "Get", "Head", "Post"
	if urlErr.Op != "Get" && urlErr.Op != "Head" {
		return false
	}
	return errors.Is(urlErr.Err, syscall.ECONNRESET) ||
		errors.Is(urlErr.Err, io.EOF) ||
		errors.Is(urlErr.Err, io.ErrUnexpectedEOF)
}

// Makes one store API call of store, whose first attempt the caller already
// spent from the leg's budget, and sends it once more after a short wait when
// it failed transiently (paymentReconcileRun.waitToRetry). The retry's answer,
// success or failure, is the call's.
func paymentReconcileStoreCall[T any](run *paymentReconcileRun, store string, call func() (T, error)) (T, error) {
	return paymentReconcileStoreCallSpending(run, store, nil, call)
}

// paymentReconcileStoreCall whose retry's call is taken by retrySpend, nil
// taking it from the leg's budget: a leg with a call cap of its own within the
// budget (the Solana receiver leg) counts its retries against both.
func paymentReconcileStoreCallSpending[T any](run *paymentReconcileRun, store string, retrySpend func() bool, call func() (T, error)) (T, error) {
	result, err := call()
	if err == nil || !paymentReconcileRetryable(store, err) || !run.waitToRetry(store, retrySpend) {
		return result, err
	}
	return call()
}

// A leg's chain RPC (the Solana legs' reads), each call of it a store call
// (paymentReconcileStoreCallSpending): a read that failed on the way
// (cryptoRpcTransientRead) is sent once more under the run's rules. The leg
// spends each call's first attempt, as before, and the retry spends a call of
// its own. A call that may change the chain source is never sent twice: its
// failure is never transient. Not safe for concurrent use, as its run.
type paymentReconcileLegRpc struct {
	run   *paymentReconcileRun
	store string
	rpc   solanaChainRpc
	// takes a retry's call; nil takes it from the leg's budget
	retrySpend func() bool
}

// The chain RPC of a leg of store, read through rpc. retrySpend takes a
// retry's call; nil takes it from the leg's budget.
func newPaymentReconcileLegRpc(run *paymentReconcileRun, store string, rpc solanaChainRpc, retrySpend func() bool) *paymentReconcileLegRpc {
	return &paymentReconcileLegRpc{
		run:        run,
		store:      store,
		rpc:        rpc,
		retrySpend: retrySpend,
	}
}

// The chain RPC of a Solana leg of store as the legs read it: the source at
// rpcUrl, at the pace all the run's Solana legs share (crypto_rpc_pace.go).
func (self *paymentReconcileRun) solanaLegRpc(store string, rpcUrl string, retrySpend func() bool) *paymentReconcileLegRpc {
	return newPaymentReconcileLegRpc(self, store, newPacedCryptoRpc(solanaChainRpcFor(rpcUrl), self.solanaRpcPace()), retrySpend)
}

// The pace of the run's Solana legs, made at its first use.
func (self *paymentReconcileRun) solanaRpcPace() *cryptoRpcPace {
	if self.solanaPace == nil {
		self.solanaPace = newCryptoRpcPace(cryptoReconcileRpcPaceSettingsFunc())
	}
	return self.solanaPace
}

// One JSON-RPC call, sent once more when it is a read that failed on the way.
func (self *paymentReconcileLegRpc) call(ctx context.Context, method string, params any, result any) error {
	_, err := paymentReconcileStoreCallSpending(self.run, self.store, self.retrySpend, func() (struct{}, error) {
		return struct{}{}, self.rpc.call(ctx, method, params, result)
	})
	return err
}

var _ solanaChainRpc = (*paymentReconcileLegRpc)(nil)

// Takes and waits out the retry of a store call that failed transiently:
// false when the retry is not taken (the run waited its StoreRetryMaxDelay
// for retries, the leg has no call left for it, the run's time budget passed,
// or the run's context ended during the wait), and the first failure stands.
// The retry spends one call of the leg's budget, through retrySpend when not
// nil (a leg's own cap within the budget). A retry not taken for want of
// budget leaves the budget as it was, so the leg's own next call finds it
// spent and reports the leg's exhaustion as it always has.
func (self *paymentReconcileRun) waitToRetry(store string, retrySpend func() bool) bool {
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
	if self.budget <= 0 || self.pastDeadline() {
		return skip()
	}
	if retrySpend == nil {
		retrySpend = func() bool {
			return self.spend(store)
		}
	}
	if !retrySpend() {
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
