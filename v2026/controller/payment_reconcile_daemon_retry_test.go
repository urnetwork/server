package controller

// The payment reconciliation's one retry of a coin's daemon or chain read
// (payment_reconcile_retry.go, cryptoRpcTransientRead): which failures of the
// JSON-RPC client are transient, the client's errors for a failure on the way
// against a relayed daemon, a leg's chain RPC, and the receiver leg's retry
// within its call cap. Hermetic: 127.0.0.1 listeners, fakes and synthetic
// values only. The composed tests through the run are in
// payment_reconcile_retry_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// What counts as transient for a daemon or chain call, whatever the store: a
// read whose transport failed (as the client reports it, or as a leg wraps
// it), or that came back a 5xx. Never a 4xx, a JSON-RPC error, an answer too
// large, or any failure of a call that may change the daemon.
func TestPaymentReconcileRetryableDaemonReads(t *testing.T) {
	transportErr := func(method string, err error) error {
		return &cryptoRpcTransportError{Method: method, err: err}
	}
	statusErr := func(method string, status int) error {
		return &cryptoRpcStatusError{Method: method, StatusCode: status, undecodable: true}
	}
	for _, c := range []struct {
		err       error
		retryable bool
	}{
		{err: transportErr("get_height", io.EOF), retryable: true},
		{err: transportErr("get_transfers", syscall.ECONNRESET), retryable: true},
		{err: transportErr("getblockchaininfo", context.DeadlineExceeded), retryable: true},
		{err: &cryptoRpcConnectionLostError{err: transportErr("get_transfer_by_txid", io.EOF)}, retryable: true},
		{err: fmt.Errorf("getSignaturesForAddress: %w", transportErr("getSignaturesForAddress", io.EOF)), retryable: true},
		{err: statusErr("getTransaction", http.StatusServiceUnavailable), retryable: true},
		{err: &cryptoRpcStatusError{Method: "gettransaction", StatusCode: http.StatusBadGateway}, retryable: true},
		{err: statusErr("z_listtransactions", http.StatusInternalServerError), retryable: true},
		{err: statusErr("getSignaturesForAddress", http.StatusTooManyRequests), retryable: false},
		{err: statusErr("get_height", http.StatusNotFound), retryable: false},
		{err: &cryptoRpcError{Method: "gettransaction", Code: -5, Message: "synthetic unknown transaction"}, retryable: false},
		{err: errors.New("get_height: answer too large"), retryable: false},
		// a call that may change the daemon, however it failed
		{err: transportErr("create_address", io.EOF), retryable: false},
		{err: transportErr("store", syscall.ECONNRESET), retryable: false},
		{err: &cryptoRpcConnectionLostError{err: transportErr("create_address", io.EOF)}, retryable: false},
		{err: statusErr("z_getaddressforaccount", http.StatusServiceUnavailable), retryable: false},
		{err: statusErr("set_subaddress_lookahead", http.StatusInternalServerError), retryable: false},
		{err: transportErr("sendTransaction", io.EOF), retryable: false},
	} {
		for _, store := range []string{model.SubscriptionMarketMonero, model.SubscriptionMarketZcash, model.SubscriptionMarketSolana} {
			if got := paymentReconcileRetryable(store, c.err); got != c.retryable {
				t.Errorf("%s %v: retryable %t, want %t", store, c.err, got, c.retryable)
			}
		}
	}
}

// The client says how a call failed on the way, against a relayed daemon,
// with the error texts the reconcile's events always carried: a request lost
// unanswered is a transport error naming its method ("get_height: transport:
// EOF"), a 5xx text a status error, and a JSON-RPC error answered with a 500
// (zecd's) stays a JSON-RPC error, which is no failure on the way.
func TestCryptoRpcTypesAFailureOnTheWay(t *testing.T) {
	ctx := context.Background()
	newWallet := func(asset string, auth cryptoRpcAuth) (*fakeRelayedDaemon, cryptoWallet) {
		daemon := newFakeRelayedDaemon(t, auth, 0, fakeRelayedAnswers(asset))
		wallet, _, err := cryptoWalletForAsset(cryptoRpcTestConfig(t, daemon, DefaultCryptoRpcSettings()), asset)
		connect.AssertEqual(t, err, nil)
		return daemon, wallet
	}

	daemon, wallet := newWallet(model.CryptoAssetXmr, cryptoRpcAuthDigest)
	daemon.failNext("get_height", fakeRelayedFailure{})
	_, _, _, err := wallet.Heights(ctx)
	var transportErr *cryptoRpcTransportError
	connect.AssertEqual(t, errors.As(err, &transportErr), true)
	connect.AssertEqual(t, transportErr.Method, "get_height")
	connect.AssertEqual(t, strings.HasPrefix(err.Error(), "get_height: transport: "), true)
	connect.AssertEqual(t, cryptoRpcTransientRead(err), true)

	daemon.failNext("get_height", fakeRelayedFailure{status: http.StatusServiceUnavailable})
	_, _, _, err = wallet.Heights(ctx)
	var statusErr *cryptoRpcStatusError
	connect.AssertEqual(t, errors.As(err, &statusErr), true)
	connect.AssertEqual(t, statusErr.StatusCode, http.StatusServiceUnavailable)
	connect.AssertEqual(t, err.Error(), "get_height: undecodable answer (http status 503)")
	connect.AssertEqual(t, cryptoRpcTransientRead(err), true)

	daemon, wallet = newWallet(model.CryptoAssetZec, cryptoRpcAuthBasic)
	daemon.failNext("getblockchaininfo", fakeRelayedFailure{
		status: http.StatusInternalServerError,
		body:   `{"result":null,"error":{"code":-28,"message":"synthetic warmup"},"id":"0"}`,
	})
	_, _, _, err = wallet.Heights(ctx)
	var rpcErr *cryptoRpcError
	connect.AssertEqual(t, errors.As(err, &rpcErr), true)
	connect.AssertEqual(t, rpcErr.Code, -28)
	connect.AssertEqual(t, cryptoRpcTransientRead(err), false)

	daemon.failNext("z_getaddressforaccount", fakeRelayedFailure{})
	_, _, err = wallet.NewAddress(ctx, cryptoPoolAddressLabel)
	connect.AssertEqual(t, errors.As(err, &transportErr), true)
	connect.AssertEqual(t, transportErr.Method, "z_getaddressforaccount")
	connect.AssertEqual(t, cryptoRpcTransientRead(err), false)
}

// A chain RPC whose next calls fail with err, failures of them, and answer
// an empty object after.
type paymentReconcileTestFailingRpc struct {
	err      error
	failures int
	calls    int
}

func (self *paymentReconcileTestFailingRpc) call(ctx context.Context, method string, params any, result any) error {
	self.calls += 1
	if self.calls <= self.failures {
		return self.err
	}
	return json.Unmarshal([]byte(`{}`), result)
}

// A leg's chain RPC sends a read that failed on the way once more, after one
// wait, and nothing else: not a call that may change the chain source however
// it failed, and not a read the source answered with a JSON-RPC error or a
// 4xx. A read that fails on its retry too is sent twice in all.
func TestPaymentReconcileLegRpcRetriesOnlyTransientReads(t *testing.T) {
	for _, c := range []struct {
		method   string
		err      error
		failures int
		calls    int
		ok       bool
	}{
		{method: "getTransaction", err: &cryptoRpcStatusError{Method: "getTransaction", StatusCode: http.StatusServiceUnavailable, undecodable: true}, failures: 1, calls: 2, ok: true},
		{method: "getSignaturesForAddress", err: &cryptoRpcTransportError{Method: "getSignaturesForAddress", err: io.EOF}, failures: 1, calls: 2, ok: true},
		{method: "getTokenAccountsByOwner", err: &cryptoRpcTransportError{Method: "getTokenAccountsByOwner", err: context.DeadlineExceeded}, failures: 2, calls: 2, ok: false},
		{method: "getSignaturesForAddress", err: &cryptoRpcStatusError{Method: "getSignaturesForAddress", StatusCode: http.StatusTooManyRequests, undecodable: true}, failures: 1, calls: 1, ok: false},
		{method: "getTransaction", err: &cryptoRpcError{Method: "getTransaction", Code: -32009, Message: "synthetic"}, failures: 1, calls: 1, ok: false},
		{method: "sendTransaction", err: &cryptoRpcTransportError{Method: "sendTransaction", err: io.EOF}, failures: 1, calls: 1, ok: false},
		{method: "sendTransaction", err: &cryptoRpcStatusError{Method: "sendTransaction", StatusCode: http.StatusServiceUnavailable}, failures: 1, calls: 1, ok: false},
	} {
		store := model.SubscriptionMarketSolana
		waits := []time.Duration{}
		run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
		connect.AssertEqual(t, run.spend(store), true)
		fake := &paymentReconcileTestFailingRpc{err: c.err, failures: c.failures}
		var result map[string]any
		err := newPaymentReconcileLegRpc(run, store, fake, nil).call(run.clientSession.Ctx, c.method, []any{}, &result)
		wantWaits := c.calls - 1
		if (err == nil) != c.ok || fake.calls != c.calls || len(waits) != wantWaits || run.budget != 9-wantWaits {
			t.Errorf("%s %v: err %v, %d calls, %d waits, budget %d; want ok %t, %d calls", c.method, c.err, err, fake.calls, len(waits), run.budget, c.ok, c.calls)
		}
	}
}

// The receiver leg sends a read that failed transiently once more, and counts
// the retry as one of its calls: a getTransaction answered with a 503 once is
// read again and the payment recorded, with no error. With the leg's cap spent
// by the first read, the retry is not taken: the read's failure is the leg's
// error event, and the retry marks no cap spent.
func TestSolanaReceiverLegRetriesAReadWithinItsCap(t *testing.T) {
	store := model.SubscriptionMarketSolana
	waits := []time.Duration{}
	previousSleep := paymentReconcileRetrySleep
	paymentReconcileRetrySleep = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return ctx.Err() == nil
	}
	t.Cleanup(func() {
		paymentReconcileRetrySleep = previousSleep
	})
	unavailable := func() error {
		return &cryptoRpcStatusError{Method: "getTransaction", StatusCode: http.StatusServiceUnavailable, undecodable: true}
	}

	test := newSolanaReceiverLegTest(t)
	test.history(test.payment("lost", 3, 2*time.Hour, 40_000_000, "SweptReference"))
	test.rpc.methodErrsOnce["getTransaction"] = []error{unavailable()}
	run := test.run(false)
	reconcileSolanaReceivers(run)
	connect.AssertEqual(t, len(test.records), 1)
	connect.AssertEqual(t, test.records[0].TxSignature, "lost")
	connect.AssertEqual(t, test.rpc.methodCalls["getTransaction"], 2)
	connect.AssertEqual(t, len(waits), 1)
	connect.AssertEqual(t, run.storeResult(store).Errors, 0)
	// the token accounts, the history page, the transaction and its retry
	connect.AssertEqual(t, run.storeDetails[store]["receiver_calls"], 4)
	connect.AssertEqual(t, test.cursorSignature(), "lost")

	capped := newSolanaReceiverLegTest(t)
	capped.history(capped.payment("lost", 3, 2*time.Hour, 40_000_000, "SweptReference"))
	capped.settings.MaxCallsPerRun = 3
	capped.rpc.methodErrsOnce["getTransaction"] = []error{unavailable()}
	run = capped.run(false)
	reconcileSolanaReceivers(run)
	connect.AssertEqual(t, len(capped.records), 0)
	connect.AssertEqual(t, capped.rpc.methodCalls["getTransaction"], 1)
	connect.AssertEqual(t, len(waits), 1)
	connect.AssertEqual(t, run.storeResult(store).Errors, 1)
	connect.AssertEqual(t, run.storeDetails[store]["receiver_calls"], 3)
	connect.AssertEqual(t, run.storeDetails[store]["receiver_calls_exhausted"], nil)
	connect.AssertEqual(t, run.storeDetails[store]["retries_skipped"], 1)
	connect.AssertEqual(t, capped.cursorSignature(), "")
}
