package controller

// The chain reader of the settlement_pending leg (x402_chain.go), against a
// fake JSON-RPC source (httptest). No chain is reached.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// A fake JSON-RPC chain source: answer gives each call's result as raw
// json, or an rpc error, and every call's method is recorded.
type x402ChainTestRpc struct {
	server *httptest.Server
	mutex  sync.Mutex
	calls  []string
}

func newX402ChainTestRpc(t *testing.T, answer func(method string, params []json.RawMessage) (result string, rpcError string)) *x402ChainTestRpc {
	rpc := &x402ChainTestRpc{}
	rpc.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		func() {
			rpc.mutex.Lock()
			defer rpc.mutex.Unlock()
			rpc.calls = append(rpc.calls, request.Method)
		}()
		result, rpcError := answer(request.Method, request.Params)
		w.Header().Set("Content-Type", "application/json")
		if rpcError != "" {
			w.Write([]byte(`{"jsonrpc":"2.0","id":"0","error":{"code":-32000,"message":` + rpcError + `}}`))
			return
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":"0","result":` + result + `}`))
	}))
	t.Cleanup(rpc.server.Close)
	return rpc
}

func (self *x402ChainTestRpc) called() []string {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return append([]string(nil), self.calls...)
}

// The calls of one method.
func (self *x402ChainTestRpc) count(method string) int {
	n := 0
	for _, call := range self.called() {
		if call == method {
			n += 1
		}
	}
	return n
}

// A reader whose every network's source is the fake.
func newX402ChainTestReader(rpc *x402ChainTestRpc) *x402ChainReader {
	return newX402ChainReader(func(network string) (string, error) {
		return rpc.server.URL + "/v2/synthetic-key", nil
	}, DefaultCryptoRpcSettings())
}

// A synthetic Solana signature (base58, 88 characters).
func x402ChainTestSignature(prefix string) string {
	return prefix + strings.Repeat("3", 88-len(prefix))
}

// A Base transaction is confirmed once its successful receipt's block is at
// or below the finalized block, failed once its failed receipt's is, pending
// in a later block, and not found without a receipt. The source's chain is
// checked and the finalized block read once per reader.
func TestX402ChainReaderReadsBaseReceipts(t *testing.T) {
	receipts := map[string]string{
		x402PendingTestTransaction(21): `{"status":"0x1","blockNumber":"0x10"}`,
		x402PendingTestTransaction(22): `{"status":"0x0","blockNumber":"0x20"}`,
		x402PendingTestTransaction(23): `{"status":"0x1","blockNumber":"0x21"}`,
		x402PendingTestTransaction(24): `null`,
	}
	rpc := newX402ChainTestRpc(t, func(method string, params []json.RawMessage) (string, string) {
		switch method {
		case "eth_chainId":
			return `"0x2105"`, ""
		case "eth_getBlockByNumber":
			if string(params[0]) != `"finalized"` {
				return "", `"synthetic: not the finalized tag"`
			}
			return `{"number":"0x20","timestamp":"0x0"}`, ""
		case "eth_getTransactionReceipt":
			var hash string
			json.Unmarshal(params[0], &hash)
			if receipt, ok := receipts[hash]; ok {
				return receipt, ""
			}
		}
		return "", `"synthetic: unexpected call"`
	})
	reader := newX402ChainTestReader(rpc)
	ctx := context.Background()

	for transaction, want := range map[string]x402ChainState{
		x402PendingTestTransaction(21): x402ChainStateConfirmed,
		x402PendingTestTransaction(22): x402ChainStateFailed,
		x402PendingTestTransaction(23): x402ChainStatePending,
		x402PendingTestTransaction(24): x402ChainStateNotFound,
	} {
		state, err := reader.settlementState(ctx, X402NetworkBase, transaction)
		if err != nil || state != want {
			t.Errorf("base %s = %s, %v, want %s", transaction, state, err, want)
		}
	}
	connect.AssertEqual(t, rpc.count("eth_chainId"), 1)
	connect.AssertEqual(t, rpc.count("eth_getBlockByNumber"), 1)
	connect.AssertEqual(t, rpc.count("eth_getTransactionReceipt"), 4)
}

// A Base source that serves another chain is an error, and no receipt is
// read from it.
func TestX402ChainReaderRefusesAnotherChain(t *testing.T) {
	rpc := newX402ChainTestRpc(t, func(method string, params []json.RawMessage) (string, string) {
		if method == "eth_chainId" {
			return `"0x1"`, ""
		}
		return `null`, ""
	})
	reader := newX402ChainTestReader(rpc)

	_, err := reader.settlementState(context.Background(), X402NetworkBase, x402PendingTestTransaction(25))
	if err == nil || !strings.Contains(err.Error(), "not Base mainnet") {
		t.Fatalf("a source of another chain answered %v", err)
	}
	connect.AssertEqual(t, rpc.count("eth_getTransactionReceipt"), 0)
}

// A Solana transaction is confirmed once finalized without an error, failed
// once finalized with one, pending until finalized, and not found without a
// status. The status is read over the full history.
func TestX402ChainReaderReadsSolanaStatuses(t *testing.T) {
	statuses := map[string]string{
		x402ChainTestSignature("Good"): `{"slot":7,"confirmations":null,"err":null,"confirmationStatus":"finalized"}`,
		x402ChainTestSignature("Bad"):  `{"slot":7,"confirmations":null,"err":{"InstructionError":[0,{"Custom":1}]},"confirmationStatus":"finalized"}`,
		x402ChainTestSignature("Soon"): `{"slot":7,"confirmations":3,"err":null,"confirmationStatus":"confirmed"}`,
		x402ChainTestSignature("No"):   `null`,
	}
	rpc := newX402ChainTestRpc(t, func(method string, params []json.RawMessage) (string, string) {
		if method != "getSignatureStatuses" || len(params) != 2 {
			return "", `"synthetic: unexpected call"`
		}
		var signatures []string
		var config map[string]any
		json.Unmarshal(params[0], &signatures)
		json.Unmarshal(params[1], &config)
		if len(signatures) != 1 || config["searchTransactionHistory"] != true {
			return "", `"synthetic: not one signature over the full history"`
		}
		status, ok := statuses[signatures[0]]
		if !ok {
			return "", `"synthetic: unexpected signature"`
		}
		return `{"context":{"slot":9},"value":[` + status + `]}`, ""
	})
	reader := newX402ChainTestReader(rpc)
	ctx := context.Background()

	for signature, want := range map[string]x402ChainState{
		x402ChainTestSignature("Good"): x402ChainStateConfirmed,
		x402ChainTestSignature("Bad"):  x402ChainStateFailed,
		x402ChainTestSignature("Soon"): x402ChainStatePending,
		x402ChainTestSignature("No"):   x402ChainStateNotFound,
	} {
		state, err := reader.settlementState(ctx, X402NetworkSolana, signature)
		if err != nil || state != want {
			t.Errorf("solana %s = %s, %v, want %s", signature, state, err, want)
		}
	}
	connect.AssertEqual(t, rpc.count("getSignatureStatuses"), 4)
}

// A network with no chain source here, or an id not of its network's form,
// cannot be asked about: unknown, with no source made or called.
func TestX402ChainReaderCannotAskAboutUnknownTransactions(t *testing.T) {
	sources := 0
	reader := newX402ChainReader(func(network string) (string, error) {
		sources += 1
		return "https://chain.example/synthetic", nil
	}, DefaultCryptoRpcSettings())
	ctx := context.Background()

	for _, c := range []struct {
		network     string
		transaction string
	}{
		{"synthetic-network", x402PendingTestTransaction(26)},
		{X402NetworkBase, "0x1234"},
		{X402NetworkBase, x402ChainTestSignature("Good")},
		{X402NetworkSolana, x402PendingTestTransaction(27)},
		{X402NetworkSolana, "0OIl"},
	} {
		state, err := reader.settlementState(ctx, c.network, c.transaction)
		if err != nil || state != x402ChainStateUnknown {
			t.Errorf("%s %s = %s, %v, want unknown", c.network, c.transaction, state, err)
		}
	}
	connect.AssertEqual(t, sources, 0)
}

// A source that cannot be reached is an error that names neither its key
// nor its url, which carry the key.
func TestX402ChainReaderErrorsNameNoKey(t *testing.T) {
	rpc := newX402ChainTestRpc(t, func(method string, params []json.RawMessage) (string, string) {
		return `null`, ""
	})
	closedUrl := rpc.server.URL
	rpc.server.Close()
	key := "synthetic-chain-key"
	reader := newX402ChainReader(func(network string) (string, error) {
		return closedUrl + "/v2/" + key + "?api-key=" + key, nil
	}, DefaultCryptoRpcSettings())
	ctx := context.Background()

	for _, c := range []struct {
		network     string
		transaction string
	}{
		{X402NetworkBase, x402PendingTestTransaction(28)},
		{X402NetworkSolana, x402ChainTestSignature("Good")},
	} {
		_, err := reader.settlementState(ctx, c.network, c.transaction)
		if err == nil {
			t.Fatalf("%s: an unreachable source answered", c.network)
		}
		if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "/v2/") {
			t.Errorf("%s: the error names the source's key or url: %s", c.network, err)
		}
	}
}
