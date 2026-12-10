package controller

// The payment reconciliation's one retry of a coin's daemon or chain read
// (payment_reconcile_retry.go, cryptoRpcTransientRead): which failures of the
// JSON-RPC client are transient, and the client's errors for a failure on the
// way against a relayed daemon. Hermetic: 127.0.0.1 listeners and synthetic
// values only. The composed tests through the run are in
// payment_reconcile_retry_db_test.go.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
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
