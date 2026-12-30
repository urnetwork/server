package controller

// st_makeup_chain_test.go — what the automatic make-up reads of the chain
// (makeupFacts and makeupTarget, st_makeup.go), read from the settlement's
// own chain at one pinned block:
//
//   - TestStMakeupFactsReadTheLiveChain reads the live chain, read only,
//     through an archive node's EVM RPC, with the finalized head pinned to a
//     block of epoch 10, before STSettlement2's top-up upgrade. It runs only in
//     the live category, URNETWORK_LIVE_THIRD_PARTY_TESTS=1, with
//     URNETWORK_ST_LIVE_RPC_URL naming the archive node (a lite node holds no
//     state or logs that old). The contract addresses come from the config
//     repository's main/sn.yml (URNETWORK_CONFIG_ROOT, or the checkout next to
//     the server's) and the pool from the coordinator. With
//     URNETWORK_ST_MAKEUP_CHAIN_CAPTURE=<file> it also writes what it read,
//     its identities synthetic, as the fixture of the next test.
//   - TestStMakeupFactsReadTheCapturedChain answers the same reads from that
//     capture, testdata/st_makeup_chain_capture.json, offline.
//
// Both mirror each funded epoch's EmissionCaptured into the database as the
// sync turn does (SyncEvents, then stApplyLedgerV2Events), read the facts with
// makeupFacts for epoch 13, the first running epoch that judges one, and check
// them against the chain's values at the pinned block: vault2's
// lastFundedEpoch and fundedThrough, the coordinator's deposits of epochs 4 to
// 10 and its caps, and that STSettlement2 has no topUpTarget before the upgrade.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/urfoundation/sn/stabi"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/sidecartest/realhosts"
)

const (
	// A finalized block of epoch 10, before the top-up upgrade. Every read is
	// at this block, so what the chain holds there never changes.
	stMakeupChainPinnedBlock = 9_723_176
	// The running epoch the facts are read for: the first that judges an epoch.
	stMakeupChainCurrent = stMakeupFirstEpoch + 1
	// The logs read from each epoch's end block for its capture: the close grace
	// (the public archive refuses a log range much over 500 blocks).
	stMakeupChainScanBlocks = 120
	stMakeupChainFixture    = "testdata/st_makeup_chain_capture.json"
)

// One captured epoch: vault2's EmissionCaptured, and fundedThrough after it.
type stMakeupChainEpoch struct {
	observed      uint64
	fundedThrough uint64
	block         uint64
}

// What the chain holds at the pinned block for the pool, the coordinator's
// only operator: epochs 4 to 9 captured and funded (epoch 8's fundedThrough
// also carries the surplus assigned to it), epoch 9's deposit the only one
// among epochs 4 to 10, epoch 10 running, the capture-the-flag pool not
// registered, and STSettlement2 before the top-up upgrade.
var stMakeupChainKnown = struct {
	noId            uint64
	firstEpoch      uint64
	lastFundedEpoch uint64
	captured        map[uint64]stMakeupChainEpoch
	// coordinator epochDeposits(e, noId)
	deposits map[uint64]uint64
	// coordinator policyAt(e).epochDepositCapRao
	caps map[uint64]uint64
}{
	noId:            1,
	firstEpoch:      4,
	lastFundedEpoch: 9,
	captured: map[uint64]stMakeupChainEpoch{
		4: {observed: 1_195_838_935_717, fundedThrough: 1_195_838_935_717, block: 9_448_831},
		5: {observed: 1_627_003_062_563, fundedThrough: 2_822_841_998_280, block: 9_499_231},
		6: {observed: 1_467_945_343_780, fundedThrough: 4_290_787_342_060, block: 9_549_631},
		7: {observed: 175_654_600_781, fundedThrough: 4_466_441_942_841, block: 9_600_031},
		8: {observed: 750_654_709_516, fundedThrough: 20_623_666_810_038, block: 9_650_431},
		9: {observed: 1_511_727_638_541, fundedThrough: 22_135_394_448_579, block: 9_700_831},
	},
	deposits: map[uint64]uint64{4: 0, 5: 0, 6: 0, 7: 0, 8: 0, 9: 3_000_000_000_000, 10: 0},
	caps: map[uint64]uint64{
		4: 10_000_000_000, 5: 3_000_000_000_000, 6: 3_000_000_000_000, 7: 3_000_000_000_000, 8: 3_000_000_000_000,
		9: 3_000_000_000_000, 10: 3_000_000_000_000, 11: 3_000_000_000_000, 12: 3_000_000_000_000, 13: 3_000_000_000_000,
	},
}

// The contracts and chain a capture reads.
type stMakeupChainIdentity struct {
	ChainId         uint64         `json:"chain_id"`
	Coordinator     common.Address `json:"coordinator"`
	SettlementVault common.Address `json:"settlement_vault"`
	SettlementV2    common.Address `json:"settlement_v2"`
	VaultV2         common.Address `json:"vault_v2"`
}

// The identities a capture is written with.
var stMakeupChainSynthetic = stMakeupChainIdentity{
	ChainId:         31_337,
	Coordinator:     common.HexToAddress("0x00000000000000000000000000000000000c0001"),
	SettlementVault: common.HexToAddress("0x00000000000000000000000000000000000c0002"),
	SettlementV2:    common.HexToAddress("0x00000000000000000000000000000000000c0003"),
	VaultV2:         common.HexToAddress("0x00000000000000000000000000000000000c0004"),
}

func stMakeupChainSyntheticHash(format string, args ...any) common.Hash {
	return crypto.Keccak256Hash([]byte("st makeup chain capture: " + fmt.Sprintf(format, args...)))
}

// One JSON-RPC exchange: the request's method and parameters as the client
// sent them (canonical JSON, lower case), and the node's result or error.
type stMakeupChainExchange struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type stMakeupChainCapture struct {
	Note        string                   `json:"note"`
	Identity    stMakeupChainIdentity    `json:"identity"`
	PinnedBlock uint64                   `json:"pinned_block"`
	Exchanges   []*stMakeupChainExchange `json:"exchanges"`
}

type stMakeupChainRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type stMakeupChainResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// The canonical JSON of a value (object keys sorted, numbers as written), in
// lower case: hex is case-insensitive.
func stMakeupChainCanonical(value json.RawMessage) (string, error) {
	if len(value) == 0 {
		return "null", nil
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return "", err
	}
	return strings.ToLower(string(encoded)), nil
}

func stMakeupChainKey(method string, params json.RawMessage) (string, error) {
	canonical, err := stMakeupChainCanonical(params)
	return method + " " + canonical, err
}

func stMakeupChainWrite(writer http.ResponseWriter, response *stMakeupChainResponse) {
	response.JSONRPC = "2.0"
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(response)
}

// stMakeupChainRecorder forwards the client's JSON-RPC requests to an upstream
// node with the finalized head pinned to one block, refuses a read past it,
// and records each exchange by the request the client sent.
type stMakeupChainRecorder struct {
	t        testing.TB
	upstream string
	pinned   uint64

	stateLock sync.Mutex
	requests  int
	exchanges map[string]*stMakeupChainExchange
	order     []string
}

func newStMakeupChainRecorder(t testing.TB, upstream string, pinned uint64) (*stMakeupChainRecorder, *httptest.Server) {
	recorder := &stMakeupChainRecorder{t: t, upstream: upstream, pinned: pinned, exchanges: map[string]*stMakeupChainExchange{}}
	endpoint := httptest.NewServer(recorder)
	t.Cleanup(endpoint.Close)
	return recorder, endpoint
}

func (self *stMakeupChainRecorder) Requests() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

// A block parameter at or before the pinned block; a tag reads the pinned block.
func (self *stMakeupChainRecorder) pinBlock(value json.RawMessage) (json.RawMessage, error) {
	var block string
	if err := json.Unmarshal(value, &block); err != nil {
		return nil, fmt.Errorf("block parameter %s", value)
	}
	switch block {
	case "finalized", "latest", "safe":
		return json.Marshal(hexutil.EncodeUint64(self.pinned))
	}
	number, err := hexutil.DecodeUint64(block)
	if err != nil || self.pinned < number {
		return nil, fmt.Errorf("block %s is not at or before the pinned block %d", block, self.pinned)
	}
	return value, nil
}

func (self *stMakeupChainRecorder) pin(method string, raw json.RawMessage) (json.RawMessage, error) {
	if method == "eth_chainId" {
		// sent with no parameters
		return json.RawMessage("[]"), nil
	}
	var params []json.RawMessage
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("%s parameters %s: %w", method, raw, err)
	}
	var err error
	switch {
	case method == "eth_getBlockByNumber" && len(params) == 2:
		params[0], err = self.pinBlock(params[0])
	case method == "eth_call" && len(params) == 2:
		params[1], err = self.pinBlock(params[1])
	case method == "eth_getLogs" && len(params) == 1:
		var filter map[string]json.RawMessage
		if err = json.Unmarshal(params[0], &filter); err == nil {
			if _, ok := filter["blockHash"]; ok || filter["fromBlock"] == nil || filter["toBlock"] == nil {
				return nil, fmt.Errorf("eth_getLogs without a block range: %s", params[0])
			}
			if filter["toBlock"], err = self.pinBlock(filter["toBlock"]); err == nil {
				params[0], err = json.Marshal(filter)
			}
		}
	default:
		return nil, fmt.Errorf("unexpected request %s %s", method, raw)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(params)
}

func (self *stMakeupChainRecorder) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	var rpcRequest stMakeupChainRequest
	if err == nil {
		err = json.Unmarshal(body, &rpcRequest)
	}
	var key string
	var pinned json.RawMessage
	if err == nil {
		key, err = stMakeupChainKey(rpcRequest.Method, rpcRequest.Params)
	}
	if err == nil {
		pinned, err = self.pin(rpcRequest.Method, rpcRequest.Params)
	}
	self.stateLock.Lock()
	self.requests++
	self.stateLock.Unlock()
	if err != nil {
		self.t.Errorf("a request the pinned chain does not answer: %v: %s", err, body)
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	forward, err := json.Marshal(stMakeupChainRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: rpcRequest.Method, Params: pinned})
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), time.Minute)
	defer cancel()
	upstreamRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, self.upstream, bytes.NewReader(forward))
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	upstreamRequest.Header.Set("Content-Type", "application/json")
	answer, err := http.DefaultClient.Do(upstreamRequest)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadGateway)
		return
	}
	defer answer.Body.Close()
	answerBody, err := io.ReadAll(answer.Body)
	var response stMakeupChainResponse
	if err == nil && answer.StatusCode == http.StatusOK {
		err = json.Unmarshal(answerBody, &response)
	}
	if err != nil || answer.StatusCode != http.StatusOK || (response.Result == nil && response.Error == nil) {
		http.Error(writer, fmt.Sprintf("upstream answered %d", answer.StatusCode), http.StatusBadGateway)
		return
	}
	self.record(key, rpcRequest.Method, &response)
	response.ID = rpcRequest.ID
	stMakeupChainWrite(writer, &response)
}

func (self *stMakeupChainRecorder) record(key string, method string, response *stMakeupChainResponse) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if prior, ok := self.exchanges[key]; ok {
		priorResult, _ := stMakeupChainCanonical(prior.Result)
		priorError, _ := stMakeupChainCanonical(prior.Error)
		result, _ := stMakeupChainCanonical(response.Result)
		rpcError, _ := stMakeupChainCanonical(response.Error)
		if priorResult != result || priorError != rpcError {
			self.t.Errorf("the pinned chain answered %s twice, differently", key)
		}
		return
	}
	params := strings.TrimPrefix(key, method+" ")
	self.exchanges[key] = &stMakeupChainExchange{Method: method, Params: json.RawMessage(params), Result: response.Result, Error: response.Error}
	self.order = append(self.order, key)
}

// capture is what the recorder saw, its identities synthetic: the chain id, the
// contract addresses, every block and transaction hash, the pool's hotkey and
// the policy hash; of the logs, only vault2's EmissionCaptured and
// EmissionDeferred, the only ones the facts read.
func (self *stMakeupChainRecorder) capture(t testing.TB, real stMakeupChainIdentity) *stMakeupChainCapture {
	t.Helper()
	synthetic := stMakeupChainSynthetic
	swaps := [][2]string{
		{real.Coordinator.Hex(), synthetic.Coordinator.Hex()},
		{real.SettlementVault.Hex(), synthetic.SettlementVault.Hex()},
		{real.SettlementV2.Hex(), synthetic.SettlementV2.Hex()},
		{real.VaultV2.Hex(), synthetic.VaultV2.Hex()},
	}
	swap := func(text string) string {
		for _, pair := range swaps {
			text = strings.ReplaceAll(text, strings.ToLower(pair[0][2:]), strings.ToLower(pair[1][2:]))
		}
		return text
	}
	vault2Events, err := stabi.STSettlementVault2MetaData.ParseABI()
	if err != nil {
		t.Fatal(err)
	}
	fundingTopics := map[string]bool{
		strings.ToLower(vault2Events.Events["EmissionCaptured"].ID.Hex()): true,
		strings.ToLower(vault2Events.Events["EmissionDeferred"].ID.Hex()): true,
	}
	poolsSelector := hexutil.Encode(stLedgerV2VaultAbi.PackPools(big.NewInt(0))[:4])
	policyAtSelector := hexutil.Encode(stabi.NewSTCoordinator().PackPolicyAt(big.NewInt(0))[:4])
	// identity words that must not reach the capture
	secretWords := []string{}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	out := &stMakeupChainCapture{
		Note:        "Read by TestStMakeupFactsReadTheLiveChain with URNETWORK_ST_MAKEUP_CHAIN_CAPTURE; chain id, contract addresses, block and transaction hashes, the pool's hotkey and the policy hash are synthetic, and only vault2's funding logs are kept.",
		Identity:    synthetic,
		PinnedBlock: self.pinned,
	}
	for _, key := range self.order {
		exchange := self.exchanges[key]
		captured := &stMakeupChainExchange{Method: exchange.Method, Params: json.RawMessage(swap(string(exchange.Params))), Error: exchange.Error}
		if exchange.Result != nil {
			switch exchange.Method {
			case "eth_chainId":
				captured.Result, err = json.Marshal(hexutil.EncodeUint64(synthetic.ChainId))
			case "eth_getBlockByNumber":
				var block struct {
					Number    string `json:"number"`
					Timestamp string `json:"timestamp"`
				}
				if err = json.Unmarshal(exchange.Result, &block); err == nil {
					captured.Result, err = json.Marshal(map[string]string{"number": block.Number, "timestamp": block.Timestamp, "hash": stMakeupChainSyntheticHash("block %s", block.Number).Hex()})
				}
			case "eth_call":
				var params []json.RawMessage
				var call struct {
					To    string `json:"to"`
					Input string `json:"input"`
				}
				var result string
				if err = json.Unmarshal(exchange.Params, &params); err == nil && len(params) == 2 {
					err = json.Unmarshal(params[0], &call)
				}
				if err == nil {
					err = json.Unmarshal(exchange.Result, &result)
				}
				var data []byte
				if err == nil {
					data, err = hexutil.Decode(result)
				}
				if err == nil && 32 <= len(data) && len(call.Input) >= 10 && !bytes.Equal(data[:32], make([]byte, 32)) {
					selector := strings.ToLower(call.Input[:10])
					to := common.HexToAddress(call.To)
					switch {
					case to == real.VaultV2 && selector == poolsSelector:
						secretWords = append(secretWords, hexutil.Encode(data[:32])[2:])
						copy(data[:32], stMakeupChainSyntheticHash("the pool's hotkey").Bytes())
					case to == real.Coordinator && selector == policyAtSelector:
						secretWords = append(secretWords, hexutil.Encode(data[:32])[2:])
						copy(data[:32], stMakeupChainSyntheticHash("the policy hash").Bytes())
					}
				}
				if err == nil {
					captured.Result, err = json.Marshal(hexutil.Encode(data))
				}
			case "eth_getLogs":
				var logs []map[string]any
				decoder := json.NewDecoder(bytes.NewReader(exchange.Result))
				decoder.UseNumber()
				if err = decoder.Decode(&logs); err == nil {
					kept := []map[string]any{}
					for _, log := range logs {
						topics, _ := log["topics"].([]any)
						address, _ := log["address"].(string)
						if len(topics) == 0 || common.HexToAddress(address) != real.VaultV2 || !fundingTopics[strings.ToLower(fmt.Sprint(topics[0]))] {
							continue
						}
						kept = append(kept, map[string]any{
							"address":          strings.ToLower(synthetic.VaultV2.Hex()),
							"topics":           topics,
							"data":             log["data"],
							"blockNumber":      log["blockNumber"],
							"blockHash":        stMakeupChainSyntheticHash("block %s", log["blockNumber"]).Hex(),
							"transactionHash":  stMakeupChainSyntheticHash("transaction %s %s", log["blockNumber"], log["logIndex"]).Hex(),
							"transactionIndex": log["transactionIndex"],
							"logIndex":         log["logIndex"],
							"removed":          false,
						})
					}
					captured.Result, err = json.Marshal(kept)
				}
			default:
				err = fmt.Errorf("no capture rule for %s", exchange.Method)
			}
			if err != nil {
				t.Fatalf("capture %s: %v", key, err)
			}
		}
		out.Exchanges = append(out.Exchanges, captured)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ToLower(string(encoded))
	leaks := append(secretWords, strings.ToLower(real.Coordinator.Hex()[2:]), strings.ToLower(real.SettlementVault.Hex()[2:]), strings.ToLower(real.SettlementV2.Hex()[2:]), strings.ToLower(real.VaultV2.Hex()[2:]), `"`+hexutil.EncodeUint64(real.ChainId)+`"`, strings.ToLower(self.upstream))
	for _, leak := range leaks {
		if strings.Contains(text, leak) {
			t.Fatalf("the capture still holds a real identity (%s)", leak)
		}
	}
	return out
}

// stMakeupChainReplay answers each request from a capture, and fails the test
// on a request it does not hold.
type stMakeupChainReplay struct {
	t       testing.TB
	answers map[string]*stMakeupChainExchange

	stateLock sync.Mutex
	requests  int
	used      map[string]bool
}

func newStMakeupChainReplay(t testing.TB, capture *stMakeupChainCapture) (*stMakeupChainReplay, *httptest.Server) {
	replay := &stMakeupChainReplay{t: t, answers: map[string]*stMakeupChainExchange{}, used: map[string]bool{}}
	for _, exchange := range capture.Exchanges {
		key, err := stMakeupChainKey(exchange.Method, exchange.Params)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := replay.answers[key]; ok {
			t.Fatalf("the capture holds %s twice", key)
		}
		replay.answers[key] = exchange
	}
	endpoint := httptest.NewServer(replay)
	t.Cleanup(endpoint.Close)
	return replay, endpoint
}

func (self *stMakeupChainReplay) Requests() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

// The captured exchanges no request asked for.
func (self *stMakeupChainReplay) Unused() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	unused := []string{}
	for key := range self.answers {
		if !self.used[key] {
			unused = append(unused, key)
		}
	}
	slices.Sort(unused)
	return unused
}

func (self *stMakeupChainReplay) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	var rpcRequest stMakeupChainRequest
	if err == nil {
		err = json.Unmarshal(body, &rpcRequest)
	}
	var key string
	if err == nil {
		key, err = stMakeupChainKey(rpcRequest.Method, rpcRequest.Params)
	}
	self.stateLock.Lock()
	self.requests++
	exchange := self.answers[key]
	if exchange != nil {
		self.used[key] = true
	}
	self.stateLock.Unlock()
	if err != nil || exchange == nil {
		self.t.Errorf("a request the capture does not hold: %v: %s", err, body)
		stMakeupChainWrite(writer, &stMakeupChainResponse{ID: rpcRequest.ID, Error: json.RawMessage(`{"code":-32601,"message":"not in the capture"}`)})
		return
	}
	stMakeupChainWrite(writer, &stMakeupChainResponse{ID: rpcRequest.ID, Result: exchange.Result, Error: exchange.Error})
}

func newStMakeupChainClient(t testing.TB, identity stMakeupChainIdentity, url string) *CoreStClient {
	cfg := &StConfig{
		Profile: "mainnet", Enabled: true, ChainId: identity.ChainId, Netuid: 25, BlockSeconds: 12,
		RpcUrls:         []string{url},
		ContractAddress: identity.Coordinator, SettlementVault: identity.SettlementVault,
		SettlementV2: identity.SettlementV2, VaultV2: identity.VaultV2,
	}
	client := &CoreStClient{
		cfg: cfg, st: stabi.NewSTSubnet(), coordinator: stabi.NewSTCoordinator(), vault: stabi.NewSTSettlementVault(),
		reserve: stabi.NewSTReserveSink(), clients: map[string]*ethclient.Client{},
	}
	t.Cleanup(func() {
		client.stateLock.Lock()
		defer client.stateLock.Unlock()
		for _, rpcClient := range client.clients {
			rpcClient.Close()
		}
	})
	// the capture-the-flag pool's registration is cached per process
	stCtfPools.Clear()
	t.Cleanup(func() { stCtfPools.Clear() })
	return client
}

func stMakeupChainUint(t testing.TB, what string, value *big.Int) uint64 {
	t.Helper()
	if value == nil || value.Sign() < 0 || !value.IsUint64() {
		t.Fatalf("%s = %v", what, value)
	}
	return value.Uint64()
}

// stMakeupChainCheck finds the pool, mirrors each funded epoch's capture into
// the database as the sync turn does, reads the make-up's facts and target as
// the taskworker does, and checks each against the chain's known values.
// requests counts the RPC requests the client has sent.
func stMakeupChainCheck(t testing.TB, ctx context.Context, client *CoreStClient, requests func() int) {
	t.Helper()
	cfg := client.cfg
	known := stMakeupChainKnown

	// the pool: the coordinator's only operator, registered on vault2
	count, err := stViewAt(client, ctx, cfg.ContractAddress, client.coordinator.PackOperatorCount(), client.coordinator.UnpackOperatorCount)
	if err != nil {
		t.Fatalf("operatorCount(): %v", err)
	}
	if n := stMakeupChainUint(t, "operatorCount()", count); n != 1 {
		t.Fatalf("operatorCount() = %d, want 1", n)
	}
	id, err := stViewAt(client, ctx, cfg.ContractAddress, client.coordinator.PackOperatorIdAt(big.NewInt(0)), client.coordinator.UnpackOperatorIdAt)
	if err != nil {
		t.Fatalf("operatorIdAt(0): %v", err)
	}
	if cfg.NoId = stMakeupChainUint(t, "operatorIdAt(0)", id); cfg.NoId != known.noId {
		t.Fatalf("the pool is %d, want %d", cfg.NoId, known.noId)
	}
	registered, firstEpoch, err := client.LedgerV2Pool(ctx, cfg.NoId)
	if err != nil || !registered || firstEpoch != known.firstEpoch {
		t.Fatalf("vault2 pools(%d) = registered %t, first epoch %d, %v; want registered from epoch %d", cfg.NoId, registered, firstEpoch, err, known.firstEpoch)
	}
	lastFunded, err := stViewAt(client, ctx, cfg.VaultV2, stLedgerV2VaultAbi.PackLastFundedEpoch(stBig(cfg.NoId)), stLedgerV2VaultAbi.UnpackLastFundedEpoch)
	if err != nil {
		t.Fatalf("vault2 lastFundedEpoch(%d): %v", cfg.NoId, err)
	}
	if epoch := stMakeupChainUint(t, "lastFundedEpoch", lastFunded); epoch != known.lastFundedEpoch {
		t.Fatalf("vault2 lastFundedEpoch(%d) = %d, want %d", cfg.NoId, epoch, known.lastFundedEpoch)
	}

	// each funded epoch's EmissionCaptured, mirrored as the sync turn mirrors it;
	// its fundedThrough is vault2's own
	for epoch := known.firstEpoch; epoch <= known.lastFundedEpoch; epoch++ {
		end, _, err := client.LedgerV2EpochWindow(ctx, epoch)
		if err != nil {
			t.Fatalf("epoch %d's window: %v", epoch, err)
		}
		events, _, err := client.SyncEvents(ctx, end, end+stMakeupChainScanBlocks)
		if err != nil {
			t.Fatalf("epoch %d's logs from block %d: %v", epoch, end, err)
		}
		stApplyLedgerV2Events(ctx, cfg, events)
		through, err := client.LedgerV2FundedThrough(ctx, cfg.NoId, epoch)
		if err != nil {
			t.Fatal(err)
		}
		want := known.captured[epoch]
		funding := model.GetStLedgerV2Funding(ctx, cfg.DeploymentKey(), cfg.NoId, epoch)
		if funding == nil || funding.Deferred || funding.BlockNumber != want.block || !funding.Observed.IsUint64() || funding.Observed.Uint64() != want.observed || !funding.Amount.Eq(&funding.Observed) {
			t.Fatalf("epoch %d's mirrored capture %+v, want %d observed and paid at block %d", epoch, funding, want.observed, want.block)
		}
		if !through.IsUint64() || through.Uint64() != want.fundedThrough || !funding.FundedThrough.Eq(&through) {
			t.Fatalf("epoch %d: vault2 fundedThrough %s, the capture's %s, want %d", epoch, through.Dec(), funding.FundedThrough.Dec(), want.fundedThrough)
		}
	}

	// until epoch 13 runs no epoch can be judged, and nothing is read
	before := requests()
	early, err := client.makeupFacts(ctx, &StEpochState{}, stMakeupFirstEpoch)
	if err != nil || len(early.Epochs) != 0 || early.CapNowRao != nil || requests() != before {
		t.Fatalf("the facts of epoch %d: %+v, %v, after %d reads", stMakeupFirstEpoch, early, err, requests()-before)
	}

	facts, err := client.makeupFacts(ctx, &StEpochState{}, stMakeupChainCurrent)
	if err != nil {
		t.Fatalf("makeupFacts(%d): %v", stMakeupChainCurrent, err)
	}
	if facts.Current != stMakeupChainCurrent || facts.RulesEpoch != 0 || facts.CapNowRao == nil || facts.CapNowRao.Cmp(new(big.Int).SetUint64(known.caps[stMakeupChainCurrent])) != 0 {
		t.Fatalf("facts of epoch %d: current %d, rules epoch %d, cap %v", stMakeupChainCurrent, facts.Current, facts.RulesEpoch, facts.CapNowRao)
	}
	// from 8 epochs before the first judged one, to the one before the running epoch
	if len(facts.Epochs) != int(stMakeupChainCurrent-known.firstEpoch) {
		t.Fatalf("facts of %d epochs", len(facts.Epochs))
	}
	for epoch := known.firstEpoch; epoch < stMakeupChainCurrent; epoch++ {
		f := facts.Epochs[epoch]
		if f == nil || f.Epoch != epoch {
			t.Fatalf("no facts of epoch %d", epoch)
		}
		want, captured := known.captured[epoch]
		if !captured {
			// not captured at the pinned block: closed, nothing else is read
			if f.Closed || f.ObservedRao != nil || f.DepositedRao != nil || f.CapRao != nil || f.PriceKnown || f.RequiredRao != nil {
				t.Fatalf("epoch %d, not captured, has facts %+v", epoch, f)
			}
			continue
		}
		// a reference epoch: its price is not read
		if !f.Closed || !f.PriceKnown || f.ZeroPrice || f.RequiredRao != nil {
			t.Fatalf("epoch %d's facts %+v", epoch, f)
		}
		if f.ObservedRao == nil || f.ObservedRao.Cmp(new(big.Int).SetUint64(want.observed)) != 0 {
			t.Fatalf("epoch %d observed %v, want %d", epoch, f.ObservedRao, want.observed)
		}
		if f.DepositedRao == nil || f.DepositedRao.Cmp(new(big.Int).SetUint64(known.deposits[epoch])) != 0 {
			t.Fatalf("epoch %d deposited %v, want %d", epoch, f.DepositedRao, known.deposits[epoch])
		}
		if f.CapRao == nil || f.CapRao.Cmp(new(big.Int).SetUint64(known.caps[epoch])) != 0 {
			t.Fatalf("epoch %d cap %v, want %d", epoch, f.CapRao, known.caps[epoch])
		}
	}
	// the plan judges only epoch 12, which has not closed: nothing to pay
	plan := stMakeupPlanFrom(facts)
	if len(plan.Items) != 1 || plan.Items[0].Epoch != stMakeupFirstEpoch || plan.Items[0].Verdict != stMakeupWait || plan.Pay != nil {
		t.Fatalf("plan %+v", plan.Items)
	}

	// epoch 10's deposit record: it runs at the pinned block, so the facts do not read it yet
	deposit, err := client.EpochDeposit(ctx, 10, cfg.NoId)
	if err != nil || deposit == nil || deposit.Cmp(new(big.Int).SetUint64(known.deposits[10])) != 0 {
		t.Fatalf("epochDeposits(10, %d) = %v, %v; want %d", cfg.NoId, deposit, err, known.deposits[10])
	}

	// before the upgrade STSettlement2 has no topUpTarget: the read reverts, and
	// no top-up is live
	if _, err := stViewAt(client, ctx, cfg.SettlementV2, stLedgerV2TopUpAbi.PackTopUpTarget(stBig(cfg.NoId)), stLedgerV2TopUpAbi.UnpackTopUpTarget); err == nil || !stMakeupReverted(err) {
		t.Fatalf("topUpTarget(%d) before the upgrade: %v, want a revert", cfg.NoId, err)
	}
	target, live, err := client.makeupTarget(ctx)
	if err != nil || live || target != 0 {
		t.Fatalf("the top-up target before the upgrade: %d, live %t, %v", target, live, err)
	}
}

// The make-up's facts and target, read from the live chain at the pinned block
// (read only), are the chain's known values there.
func TestStMakeupFactsReadTheLiveChain(t *testing.T) {
	if os.Getenv("URNETWORK_LIVE_THIRD_PARTY_TESTS") != "1" {
		t.Skip("reads the live chain; set URNETWORK_LIVE_THIRD_PARTY_TESTS=1 and URNETWORK_ST_LIVE_RPC_URL to run")
	}
	upstream := strings.TrimSpace(os.Getenv("URNETWORK_ST_LIVE_RPC_URL"))
	if upstream == "" {
		t.Skip("set URNETWORK_ST_LIVE_RPC_URL to an archive node's EVM RPC (state and logs at old blocks)")
	}
	realhosts.Live(t)
	transition, err := server.ParseProviderPayoutTransition(testConfigRepoFile(t, "main/sn.yml"))
	if err != nil {
		t.Fatalf("main/sn.yml: %v", err)
	}
	mainnet := transition.Mainnet
	real := stMakeupChainIdentity{
		ChainId:         mainnet.ChainId,
		Coordinator:     common.HexToAddress(mainnet.Coordinator),
		SettlementVault: common.HexToAddress(mainnet.SettlementVault),
		SettlementV2:    common.HexToAddress(mainnet.SettlementV2Address),
		VaultV2:         common.HexToAddress(mainnet.VaultV2Address),
	}
	if real.SettlementV2 == (common.Address{}) || real.VaultV2 == (common.Address{}) {
		t.Fatal("main/sn.yml names no settlement v2 pair")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		recorder, endpoint := newStMakeupChainRecorder(t, upstream, stMakeupChainPinnedBlock)
		client := newStMakeupChainClient(t, real, endpoint.URL)
		stMakeupChainCheck(t, ctx, client, recorder.Requests)
		if path := os.Getenv("URNETWORK_ST_MAKEUP_CHAIN_CAPTURE"); path != "" && !t.Failed() {
			encoded, err := json.MarshalIndent(recorder.capture(t, real), "", " ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// The same facts and target, read from the capture of the live chain at the
// pinned block: every captured exchange is asked for, and nothing else.
func TestStMakeupFactsReadTheCapturedChain(t *testing.T) {
	raw, err := os.ReadFile(stMakeupChainFixture)
	if err != nil {
		t.Fatal(err)
	}
	var capture stMakeupChainCapture
	if err := json.Unmarshal(raw, &capture); err != nil {
		t.Fatal(err)
	}
	if capture.Identity != stMakeupChainSynthetic || capture.PinnedBlock != stMakeupChainPinnedBlock {
		t.Fatalf("the capture is of %+v at block %d", capture.Identity, capture.PinnedBlock)
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		replay, endpoint := newStMakeupChainReplay(t, &capture)
		client := newStMakeupChainClient(t, capture.Identity, endpoint.URL)
		stMakeupChainCheck(t, ctx, client, replay.Requests)
		if unused := replay.Unused(); len(unused) != 0 {
			t.Fatalf("captured exchanges never asked for: %q", unused)
		}
	})
}

// A JSON-RPC endpoint for makeupTarget: the chain id, a finalized head, and
// topUpTarget's answer.
func newStMakeupTargetEndpoint(t testing.TB, answer func(writer http.ResponseWriter, id json.RawMessage)) string {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var rpcRequest stMakeupChainRequest
		if err := json.NewDecoder(request.Body).Decode(&rpcRequest); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		switch rpcRequest.Method {
		case "eth_chainId":
			stMakeupChainWrite(writer, &stMakeupChainResponse{ID: rpcRequest.ID, Result: json.RawMessage(`"` + hexutil.EncodeUint64(stMakeupChainSynthetic.ChainId) + `"`)})
		case "eth_getBlockByNumber":
			block, _ := json.Marshal(map[string]string{"number": "0x64", "timestamp": "0x6553f100", "hash": stMakeupChainSyntheticHash("block 0x64").Hex()})
			stMakeupChainWrite(writer, &stMakeupChainResponse{ID: rpcRequest.ID, Result: block})
		case "eth_call":
			answer(writer, rpcRequest.ID)
		default:
			http.Error(writer, "unexpected method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(endpoint.Close)
	return endpoint.URL
}

// makeupTarget reads topUpTarget: a revert is the phase C implementation, which
// has none, so no top-up is live; an answer for this deployment's hotkey and
// signer is the epoch a top-up funds now; another hotkey or signer is not live.
func TestStMakeupTargetReadsTopUpTarget(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hotkey := [32]byte(stMakeupChainSyntheticHash("deposit hotkey"))
	parsed, err := stabi.STSettlement2TopUpMetaData.ParseABI()
	if err != nil {
		t.Fatal(err)
	}
	targetOf := func(epoch int64, hotkey [32]byte, signer common.Address) func(http.ResponseWriter, json.RawMessage) {
		return func(writer http.ResponseWriter, id json.RawMessage) {
			encoded, err := parsed.Methods["topUpTarget"].Outputs.Pack(big.NewInt(epoch), hotkey, signer)
			if err != nil {
				t.Error(err)
			}
			result, _ := json.Marshal(hexutil.Encode(encoded))
			stMakeupChainWrite(writer, &stMakeupChainResponse{ID: id, Result: result})
		}
	}
	reverted := func(writer http.ResponseWriter, id json.RawMessage) {
		stMakeupChainWrite(writer, &stMakeupChainResponse{ID: id, Error: json.RawMessage(`{"code":-32603,"message":"VM Exception while processing transaction: revert","data":"0x"}`)})
	}
	cases := []struct {
		name   string
		answer func(http.ResponseWriter, json.RawMessage)
		epoch  uint64
		live   bool
	}{
		{"before the upgrade", reverted, 0, false},
		{"this deployment's", targetOf(14, hotkey, crypto.PubkeyToAddress(key.PublicKey)), 14, true},
		{"another hotkey", targetOf(14, [32]byte{1}, crypto.PubkeyToAddress(key.PublicKey)), 0, false},
		{"another signer", targetOf(14, hotkey, common.HexToAddress("0x00000000000000000000000000000000000c00ff")), 0, false},
	}
	for _, c := range cases {
		client := newStMakeupChainClient(t, stMakeupChainSynthetic, newStMakeupTargetEndpoint(t, c.answer))
		client.cfg.NoId, client.cfg.DepositHotkey, client.cfg.DepositKey = 1, hotkey, key
		epoch, live, err := client.makeupTarget(context.Background())
		if err != nil || epoch != c.epoch || live != c.live {
			t.Errorf("%s: %d, live %t, %v; want %d, live %t", c.name, epoch, live, err, c.epoch, c.live)
		}
	}
}

// A topUpTarget read that fails other than by a revert, an answer that does
// not decode or a node that refuses the read, is the run's error: the make-up
// counts it as a failure instead of taking it for the phase C implementation
// and never paying after the upgrade.
func TestStMakeupTargetFailsOnAReadThatIsNoRevert(t *testing.T) {
	cases := []struct {
		name   string
		answer func(http.ResponseWriter, json.RawMessage)
	}{
		{"an answer that does not decode", func(writer http.ResponseWriter, id json.RawMessage) {
			stMakeupChainWrite(writer, &stMakeupChainResponse{ID: id, Result: json.RawMessage(`"0x1234"`)})
		}},
		{"a refused read", func(writer http.ResponseWriter, id json.RawMessage) {
			http.Error(writer, "forbidden", http.StatusForbidden)
		}},
		{"a refused request shape", func(writer http.ResponseWriter, id json.RawMessage) {
			stMakeupChainWrite(writer, &stMakeupChainResponse{ID: id, Error: json.RawMessage(`{"code":-32601,"message":"Method not allowed","data":{"reason":"prohibited_shape"}}`)})
		}},
	}
	for _, c := range cases {
		client := newStMakeupChainClient(t, stMakeupChainSynthetic, newStMakeupTargetEndpoint(t, c.answer))
		client.cfg.NoId = 1
		epoch, live, err := client.makeupTarget(context.Background())
		if err == nil || live || epoch != 0 {
			t.Errorf("%s: %d, live %t, %v; want an error", c.name, epoch, live, err)
		}
	}
	// a revert names no failure, so it is still the phase C implementation
	if !stMakeupReverted(fmt.Errorf("st: no complete RPC observation: %w", stMakeupTestRevertError{})) || stMakeupReverted(fmt.Errorf("st: no complete RPC observation: %w", io.ErrUnexpectedEOF)) {
		t.Fatal("stMakeupReverted")
	}
}

type stMakeupTestRevertError struct{}

func (stMakeupTestRevertError) Error() string {
	return "VM Exception while processing transaction: revert"
}
func (stMakeupTestRevertError) ErrorCode() int { return -32603 }
func (stMakeupTestRevertError) ErrorData() any { return "0x" }
