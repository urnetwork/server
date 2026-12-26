package controller

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/urfoundation/sn/v2026/miner/onchain"
	sdkprotocol "github.com/urnetwork/sdk/v2026/sn/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A synthetic chain and coordinator: no production identity.
const snFleetRelayTestChainId = 31337

var snFleetRelayTestCoordinator = common.HexToAddress("0x00000000000000000000000000000000000000c1")

// Fixed synthetic keys, so every run signs the same bytes.
func snFleetRelayTestKeys(t *testing.T) map[string]*ecdsa.PrivateKey {
	t.Helper()
	return snFleetRelayTestKeysOf(t)
}

func snFleetRelayTestKeysOf(t testing.TB) map[string]*ecdsa.PrivateKey {
	t.Helper()
	keys := map[string]*ecdsa.PrivateKey{}
	for name, scalar := range map[string]string{
		model.SnFleetAutoRelayKeyBinding: strings.Repeat("11", 32),
		model.SnFleetAutoRelayKeyTopUp:   strings.Repeat("22", 32),
	} {
		key, err := crypto.HexToECDSA(scalar)
		if err != nil {
			t.Fatal(err)
		}
		keys[name] = key
	}
	return keys
}

func snFleetRelayTestConfig(t *testing.T, rpcUrls []string) {
	t.Helper()
	previous := stConfigInstance
	SetStConfig(&StConfig{ChainId: snFleetRelayTestChainId, ContractAddress: snFleetRelayTestCoordinator, RpcUrls: rpcUrls})
	t.Cleanup(func() {
		SetStConfig(previous)
	})
}

// The largest top-up the queue makes, in wei.
func snFleetRelayTestTopUpCeilingWei() *big.Int {
	amount, owed := snFleetTopUpAmount(uint64(sdkprotocol.FleetClaimMaxBurnRao), snFleetRegisterMaxFeeRao, 0)
	if !owed {
		panic("the largest top-up is owed")
	}
	return new(big.Int).Mul(new(big.Int).SetUint64(amount), big.NewInt(snFleetTopUpWeiPerRao))
}

// The limit is the largest top-up the queue can make, so the two can't drift apart, and
// only the top-up key may send value.
func TestSnFleetRelayDefaultValueLimitIsTheLargestTopUp(t *testing.T) {
	settings := defaultSnFleetRelaySettings()
	ceiling := snFleetRelayTestTopUpCeilingWei()
	if got := settings.KeyMaxValueWeis[model.SnFleetAutoRelayKeyTopUp]; got == nil || got.Cmp(ceiling) != 0 {
		t.Fatalf("top-up key limit %v wei, want the largest top-up %v wei", got, ceiling)
	}
	if got := settings.KeyMaxValueWeis[model.SnFleetAutoRelayKeyBinding]; got != nil {
		t.Fatalf("the binding key may send %v wei, want none", got)
	}
	// 0.0150005 TAO
	if ceiling.Cmp(big.NewInt(15_000_500_000_000_000)) != 0 {
		t.Fatalf("largest top-up %v wei", ceiling)
	}
}

// Root cause (factury security/PQ-H7-CHAIN-2026-12.md, item 17): the relay signed and
// sent whatever value a queued row named, from a hot key, to wherever the row pointed.
// The queue bounds a top-up, but nothing bounded it where the key signs, so a row the
// queue never made (a bug, or a write to its database row) could empty the key in
// one transaction. A row over its key's limit now fails before anything is signed.
func TestSnFleetRelaySendRefusesValueOverTheKeysLimit(t *testing.T) {
	snFleetRelayTestConfig(t, []string{"http://192.0.2.1:9"})
	ceiling := snFleetRelayTestTopUpCeilingWei()
	oneTao := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	precompile := snFleetTopUpPrecompile.Hex()
	coordinator := snFleetRelayTestCoordinator.Hex()
	cases := []struct {
		name    string
		fromKey string
		to      string
		value   *big.Int
		signed  bool
	}{
		{name: "a top-up one wei over the largest top-up", fromKey: model.SnFleetAutoRelayKeyTopUp, to: precompile, value: new(big.Int).Add(ceiling, big.NewInt(1))},
		{name: "a top-up of 1 TAO", fromKey: model.SnFleetAutoRelayKeyTopUp, to: precompile, value: oneTao},
		{name: "a top-up's value paid to an address, not the precompile", fromKey: model.SnFleetAutoRelayKeyTopUp, to: coordinator, value: big.NewInt(1_566_369_000_000_000)},
		{name: "any value from the binding key", fromKey: model.SnFleetAutoRelayKeyBinding, to: coordinator, value: big.NewInt(1)},
		{name: "the largest top-up", fromKey: model.SnFleetAutoRelayKeyTopUp, to: precompile, value: ceiling, signed: true},
		{name: "a binding, which carries no value", fromKey: model.SnFleetAutoRelayKeyBinding, to: coordinator, value: big.NewInt(0), signed: true},
	}
	for _, c := range cases {
		relayer := newSnFleetCoreRelayer(snFleetRelayTestKeys(t), defaultSnFleetRelaySettings())
		// funded, without a chain read
		relayer.available = map[string]bool{model.SnFleetAutoRelayKeyBinding: true, model.SnFleetAutoRelayKeyTopUp: true}
		relayer.expiry = server.NowUtc().Add(time.Hour)
		submitted := []onchain.SubmitParams{}
		relayer.submit = func(ctx context.Context, params onchain.SubmitParams, hooks onchain.SubmitHooks) (*types.Receipt, error) {
			submitted = append(submitted, params)
			return &types.Receipt{Status: types.ReceiptStatusSuccessful}, nil
		}
		relayer.nonceFloor = func(ctx context.Context, deploymentKey model.StDeploymentKey, fromAddress string) uint64 {
			return 0
		}
		relay := &model.SnFleetAutoRelay{
			RelayId:   server.NewId(),
			Kind:      model.SnFleetAutoRelayTopUp,
			FromKey:   c.fromKey,
			ToAddress: c.to,
			Calldata:  []byte{0xcd, 0x6f, 0x4e, 0xb1},
			ValueWei:  c.value.String(),
		}
		status, relayError, err := relayer.Send(context.Background(), relay)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.signed {
			if status != model.SnFleetAutoRelayDone || len(submitted) != 1 || submitted[0].Value.Cmp(c.value) != 0 {
				t.Errorf("%s: status %q (%q), %d submitted, want it signed and sent", c.name, status, relayError, len(submitted))
			}
			continue
		}
		if len(submitted) != 0 {
			t.Errorf("%s: signed and sent %v wei from the %s key", c.name, submitted[0].Value, c.fromKey)
		}
		if status != model.SnFleetAutoRelayFailed || relayError == "" {
			t.Errorf("%s: status %q (%q), want it failed with a reason", c.name, status, relayError)
		}
	}
}

// Root cause: a preflight call that timed out, lost its connection or was cut off by a
// stopping worker was read as the coordinator's refusal, and the row failed for good: a
// device stayed unbound for the epoch, or the network's one top-up was spent on nothing.
// Only an answer from the chain is a refusal.
func TestSnFleetRelayUnansweredPreflightStaysQueued(t *testing.T) {
	snFleetRelayTestConfig(t, []string{"http://192.0.2.1:9"})
	for _, c := range []struct {
		name   string
		cause  error
		queued bool
	}{
		{name: "timed out", cause: context.DeadlineExceeded, queued: true},
		{name: "the worker is stopping", cause: context.Canceled, queued: true},
		{name: "the connection closed", cause: &url.Error{Op: "Post", URL: "http://192.0.2.1:9", Err: io.EOF}, queued: true},
		{name: "refused to connect", cause: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, queued: true},
		{name: "too many requests", cause: rpc.HTTPError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests"}, queued: true},
		{name: "the coordinator refused", cause: errors.New("execution reverted: stale commitment")},
	} {
		relayer := newSnFleetCoreRelayer(snFleetRelayTestKeys(t), defaultSnFleetRelaySettings())
		relayer.available = map[string]bool{model.SnFleetAutoRelayKeyBinding: true}
		relayer.expiry = server.NowUtc().Add(time.Hour)
		relayer.submit = func(ctx context.Context, params onchain.SubmitParams, hooks onchain.SubmitHooks) (*types.Receipt, error) {
			return nil, fmt.Errorf("preflight eth_call failed: %w", c.cause)
		}
		relayer.nonceFloor = func(ctx context.Context, deploymentKey model.StDeploymentKey, fromAddress string) uint64 {
			return 0
		}
		status, relayError, err := relayer.Send(context.Background(), &model.SnFleetAutoRelay{
			RelayId:   server.NewId(),
			Kind:      model.SnFleetAutoRelayBind,
			FromKey:   model.SnFleetAutoRelayKeyBinding,
			ToAddress: snFleetRelayTestCoordinator.Hex(),
			Calldata:  []byte{0xcd, 0x6f, 0x4e, 0xb1},
			ValueWei:  "0",
		})
		if c.queued && (err == nil || status == model.SnFleetAutoRelayFailed) {
			t.Errorf("%s: status %q (%q, %v), want it queued with the error", c.name, status, relayError, err)
		}
		if !c.queued && (err != nil || status != model.SnFleetAutoRelayFailed) {
			t.Errorf("%s: status %q (%q, %v), want it failed", c.name, status, relayError, err)
		}
	}
}

// A node that has never seen a saved transaction, at nonce 0, and records what it is sent.
type snFleetRelayTestNode struct {
	stateLock sync.Mutex
	sentRaws  []string
}

func (self *snFleetRelayTestNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Id     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var result any
	switch request.Method {
	case "eth_getTransactionReceipt":
		result = nil
	case "eth_getTransactionCount":
		result = "0x0"
	case "eth_sendRawTransaction":
		var raw string
		json.Unmarshal(request.Params[0], &raw)
		self.stateLock.Lock()
		self.sentRaws = append(self.sentRaws, raw)
		self.stateLock.Unlock()
		result = "0x" + strings.Repeat("ab", 32)
	default:
		http.Error(w, "unexpected method "+request.Method, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.Id, "result": result})
}

func (self *snFleetRelayTestNode) sent() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.sentRaws)
}

// Adjacent to the root cause: a sent row's saved bytes are sent again until they land.
// Saved bytes over the key's limit are never sent again; bytes within it still are.
func TestSnFleetRelaySettleNeverResendsSavedBytesOverTheLimit(t *testing.T) {
	keys := snFleetRelayTestKeys(t)
	ceiling := snFleetRelayTestTopUpCeilingWei()
	oneTao := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	for _, c := range []struct {
		name   string
		value  *big.Int
		resent bool
	}{
		{name: "saved bytes paying 1 TAO", value: oneTao},
		{name: "saved bytes paying the largest top-up", value: ceiling, resent: true},
	} {
		node := &snFleetRelayTestNode{}
		httpServer := httptest.NewServer(node)
		snFleetRelayTestConfig(t, []string{httpServer.URL})
		key := keys[model.SnFleetAutoRelayKeyTopUp]
		signed, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(snFleetRelayTestChainId)), &types.DynamicFeeTx{
			ChainID:   big.NewInt(snFleetRelayTestChainId),
			Nonce:     0,
			GasTipCap: big.NewInt(1_000_000_000),
			GasFeeCap: big.NewInt(10_000_000_000),
			Gas:       60_000,
			To:        &snFleetTopUpPrecompile,
			Value:     c.value,
			Data:      []byte{0xcd, 0x6f, 0x4e, 0xb1},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := signed.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		nonce := uint64(0)
		relay := &model.SnFleetAutoRelay{
			RelayId:        server.NewId(),
			Kind:           model.SnFleetAutoRelayTopUp,
			FromKey:        model.SnFleetAutoRelayKeyTopUp,
			ToAddress:      snFleetTopUpPrecompile.Hex(),
			ValueWei:       c.value.String(),
			Status:         model.SnFleetAutoRelaySent,
			FromAddress:    strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
			Nonce:          &nonce,
			TxHash:         signed.Hash().Hex(),
			RawTransaction: raw,
		}
		relayer := newSnFleetCoreRelayer(keys, defaultSnFleetRelaySettings())
		status, relayError, err := relayer.Settle(context.Background(), relay)
		httpServer.Close()
		if c.resent {
			if err != nil || status != model.SnFleetAutoRelaySent || node.sent() != 1 {
				t.Errorf("%s: status %q (%q, %v), sent %d times, want sent again", c.name, status, relayError, err, node.sent())
			}
			continue
		}
		if node.sent() != 0 {
			t.Errorf("%s: sent again %d times", c.name, node.sent())
		}
		if err != nil || status != model.SnFleetAutoRelayFailed || relayError == "" {
			t.Errorf("%s: status %q (%q, %v), want it failed with a reason", c.name, status, relayError, err)
		}
	}
}
