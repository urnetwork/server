// A client-key read while st.yml lists no client_key_rpc_urls: the configured
// rpc_urls in order on every read, ten seconds each, the read's own requests and
// no other, and the first answer that passes the read's own verification. It is
// the read of before the endpoint rules (st_client_key_endpoints.go): this file
// uses nothing they added, and passes unchanged on the code before them. The
// owner is the one a registration builds from its config. The only external party
// is raw JSON-RPC on loopback.
package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/stabi"

	"github.com/urnetwork/server/v2026"
)

// One endpoint that keeps the requests it took, in order. Its fixture and its
// block time change only between reads.
type stClientKeyRecordedEndpointTest struct {
	fixture *stClientKeyHistoryRPCFixture
	url     string
	// drops the connection without an answer, like a host that is down
	down atomic.Bool
	// the time of the blocks it answers with, in place of the fixture's
	blockTime string

	stateLock sync.Mutex
	requests  []string
}

func newStClientKeyRecordedEndpointTest(t *testing.T) *stClientKeyRecordedEndpointTest {
	t.Helper()
	fixture, _ := newStClientKeyFallbackEndpoint(t, "")
	endpoint := &stClientKeyRecordedEndpointTest{fixture: fixture}
	rpcServer := gethrpc.NewServer()
	for _, namespace := range []string{"eth", "chain"} {
		if err := rpcServer.RegisterName(namespace, fixture); err != nil {
			t.Fatal(err)
		}
	}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err = errors.Join(err, endpoint.record(body)); err != nil {
			t.Error(err)
			return
		}
		if endpoint.down.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		answer := httptest.NewRecorder()
		rpcServer.ServeHTTP(answer, r)
		encoded := answer.Body.Bytes()
		if endpoint.blockTime != "" {
			encoded = bytes.ReplaceAll(encoded, []byte(`"0x65000000"`), []byte(`"`+endpoint.blockTime+`"`))
		}
		w.Header().Set("Content-Type", answer.Header().Get("Content-Type"))
		w.WriteHeader(answer.Code)
		_, _ = w.Write(encoded)
	}))
	endpoint.url = httpServer.URL
	t.Cleanup(func() {
		httpServer.Close()
		rpcServer.Stop()
	})
	return endpoint
}

// A request is its members' methods and parameters.
func (self *stClientKeyRecordedEndpointTest) record(body []byte) error {
	type member struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	members := make([]member, 1)
	var err error
	if bytes.HasPrefix(body, []byte("[")) {
		err = json.Unmarshal(body, &members)
	} else {
		err = json.Unmarshal(body, &members[0])
	}
	if err != nil {
		return err
	}
	calls := make([]string, len(members))
	for index, member := range members {
		calls[index] = member.Method + string(member.Params)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.requests = append(self.requests, strings.Join(calls, " "))
	return nil
}

// The requests since the last call.
func (self *stClientKeyRecordedEndpointTest) taken() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	requests := self.requests
	self.requests = nil
	return requests
}

// The requests of a connection's identity probe, and those of one authority read
// by itself.
func (self *stClientKeyRecordedEndpointTest) alone(t *testing.T, requested *protocol.ClientKeyEffectiveBoundary) (probe []string, read []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := ethclient.DialContext(ctx, self.url)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	self.taken()
	if _, err := client.ChainID(ctx); err != nil {
		t.Fatal(err)
	}
	probe = self.taken()
	if _, _, err := readStClientKeyAuthorityAt(ctx, client, self.fixture.domain, requested); err != nil {
		t.Fatal(err)
	}
	return probe, self.taken()
}

// The owner a registration builds from a config that lists these endpoints in
// rpc_urls and nothing else.
func newStClientKeyRpcUrlsAloneOwnerTest(t *testing.T, endpoints ...*stClientKeyRecordedEndpointTest) (*stClientKeyAuthorityOwner, *StConfig) {
	t.Helper()
	root, err := crypto.HexToECDSA(strings.Repeat("12", 32))
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := crypto.HexToECDSA(strings.Repeat("13", 32))
	if err != nil {
		t.Fatal(err)
	}
	urls := []string{}
	for _, endpoint := range endpoints {
		urls = append(urls, endpoint.url)
	}
	domain := endpoints[0].fixture.domain
	cfg := &StConfig{Enabled: true, ChainId: domain.ChainID, GenesisHash: domain.GenesisHash, Netuid: uint64(domain.Netuid), ContractAddress: domain.Coordinator, SettlementVault: domain.SettlementVault, DeploymentId: "key-history-test", PolicyHash: domain.PolicyHash, NoId: domain.NoID, RootKey: root, ArtifactKey: artifact, RpcUrls: urls}
	client := &CoreStClient{cfg: cfg, coordinator: stabi.NewSTCoordinator(), clients: map[string]*ethclient.Client{}}
	SetStConfig(cfg)
	SetStClient(client)
	server.UseLocalBlobStoreForTest(t, t.TempDir(), "test", 1024*1024)
	t.Cleanup(func() {
		SetStClient(nil)
		SetStConfig(nil)
		client.stateLock.Lock()
		defer client.stateLock.Unlock()
		for _, rpcClient := range client.clients {
			rpcClient.Close()
		}
	})
	owner, err := newStClientKeyAuthorityOwner()
	if err != nil {
		t.Fatal(err)
	}
	if owner.domain != domain || !slices.Equal(owner.rpcURLs, urls) {
		t.Fatalf("the owner reads %v for %+v", owner.rpcURLs, owner.domain)
	}
	return owner, cfg
}

// Reads one boundary, which must be the endpoint's.
func stClientKeyRpcUrlsAloneReadTest(t *testing.T, owner *stClientKeyAuthorityOwner, endpoint *stClientKeyRecordedEndpointTest, requested *protocol.ClientKeyEffectiveBoundary) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	boundary, operator, err := owner.readBoundary(ctx, requested)
	if err != nil || boundary != endpoint.fixture.boundary || operator.RootSigner != endpoint.fixture.root || !operator.Active {
		t.Fatalf("read %+v of %+v, want %+v: %v", boundary, operator, endpoint.fixture.boundary, err)
	}
}

// A read costs what it costs by itself, at a block never read before, the same
// block again, the next one, and a boundary a validator names; the first also
// probes its new connection.
func TestStClientKeyRpcUrlsAloneReadsCostTheReadByItself(t *testing.T) {
	endpoint := newStClientKeyRecordedEndpointTest(t)
	owner, _ := newStClientKeyRpcUrlsAloneOwnerTest(t, endpoint)
	probe, read := endpoint.alone(t, nil)
	if len(probe) != 1 || len(read) != 4 {
		t.Fatalf("a probe of %d requests and a read of %d, want 1 and 4", len(probe), len(read))
	}
	stClientKeyRpcUrlsAloneReadTest(t, owner, endpoint, nil)
	if requests := endpoint.taken(); !slices.Equal(requests, slices.Concat(probe, read)) {
		t.Fatalf("the first read requested\n%s", strings.Join(requests, "\n"))
	}
	for range 3 {
		stClientKeyRpcUrlsAloneReadTest(t, owner, endpoint, nil)
		if requests := endpoint.taken(); !slices.Equal(requests, read) {
			t.Fatalf("a read of the same block requested\n%s", strings.Join(requests, "\n"))
		}
	}
	endpoint.fixture.boundary.Block, endpoint.fixture.boundary.Hash = 101, [32]byte{8}
	_, next := endpoint.alone(t, nil)
	if slices.Equal(next, read) {
		t.Fatal("the next block is read like the one before it")
	}
	stClientKeyRpcUrlsAloneReadTest(t, owner, endpoint, nil)
	if requests := endpoint.taken(); !slices.Equal(requests, next) {
		t.Fatalf("a read of the next block requested\n%s", strings.Join(requests, "\n"))
	}
	requested := endpoint.fixture.boundary
	_, historical := endpoint.alone(t, &requested)
	stClientKeyRpcUrlsAloneReadTest(t, owner, endpoint, &requested)
	if requests := endpoint.taken(); !slices.Equal(requests, historical) {
		t.Fatalf("a read of a named boundary requested\n%s", strings.Join(requests, "\n"))
	}
}

// The first endpoint's verified answer is used whatever its age, whatever was
// read before it and whatever the second endpoint would say, which is asked
// nothing.
func TestStClientKeyRpcUrlsAloneReadsUseTheFirstVerifiedAnswer(t *testing.T) {
	first, second := newStClientKeyRecordedEndpointTest(t), newStClientKeyRecordedEndpointTest(t)
	owner, _ := newStClientKeyRpcUrlsAloneOwnerTest(t, first, second)
	for _, answer := range []struct {
		name   string
		change func()
	}{
		{"a block years old", func() {}},
		{"the same block with another hash", func() { first.fixture.boundary.Hash = [32]byte{6} }},
		{"an earlier block", func() { first.fixture.boundary.Block, first.fixture.boundary.Hash = 90, [32]byte{7} }},
		{"a block dated an hour ahead", func() {
			first.blockTime = hexutil.EncodeUint64(uint64(time.Now().Add(time.Hour).Unix()))
		}},
		{"a block the second endpoint gives another hash", func() {
			first.fixture.boundary.Block, second.fixture.boundary.Block = 100, 100
			first.fixture.boundary.Hash, second.fixture.boundary.Hash = [32]byte{5}, [32]byte{66}
		}},
		{"a block the second endpoint is far past", func() {
			first.blockTime, second.blockTime = "", hexutil.EncodeUint64(uint64(time.Now().Unix()))
			second.fixture.boundary.Block = 5000
		}},
	} {
		t.Run(answer.name, func(t *testing.T) {
			answer.change()
			stClientKeyRpcUrlsAloneReadTest(t, owner, first, nil)
			if requests := second.taken(); len(requests) != 0 {
				t.Fatalf("the second endpoint was asked\n%s", strings.Join(requests, "\n"))
			}
		})
	}
}

// Nothing is remembered about an endpoint: one that is down is tried first on
// every read, and serves the next read once it is back.
func TestStClientKeyRpcUrlsAloneReadsTryTheFirstEndpointEveryTime(t *testing.T) {
	first, second := newStClientKeyRecordedEndpointTest(t), newStClientKeyRecordedEndpointTest(t)
	first.fixture.boundary.Hash = [32]byte{6}
	owner, _ := newStClientKeyRpcUrlsAloneOwnerTest(t, first, second)
	stClientKeyRpcUrlsAloneReadTest(t, owner, first, nil)
	first.taken()
	first.down.Store(true)
	for read := range 5 {
		stClientKeyRpcUrlsAloneReadTest(t, owner, second, nil)
		if len(first.taken()) == 0 || len(second.taken()) == 0 {
			t.Fatalf("read %d did not try the first endpoint before the second", read)
		}
	}
	first.down.Store(false)
	stClientKeyRpcUrlsAloneReadTest(t, owner, first, nil)
	if len(first.taken()) == 0 || len(second.taken()) != 0 {
		t.Fatal("the first endpoint does not serve again at once")
	}
}

// Every endpoint has the same bound, ten seconds, and a stalled one holds every
// read for all of it.
func TestStClientKeyRpcUrlsAloneReadsHoldAStalledEndpointForItsBound(t *testing.T) {
	second := newStClientKeyRecordedEndpointTest(t)
	stalled, stalledRequests := newStClientKeyStalledEndpoint(t)
	owner, _ := newStClientKeyRpcUrlsAloneOwnerTest(t, &stClientKeyRecordedEndpointTest{fixture: second.fixture, url: stalled}, second)
	if bound := owner.client.clientKeyAuthorityAttemptBudget(); bound != 10*time.Second {
		t.Fatalf("an endpoint's bound is %s", bound)
	}
	owner.client.clientKeyAttemptBudget = 2 * time.Second
	for read := range 2 {
		start := time.Now()
		stClientKeyRpcUrlsAloneReadTest(t, owner, second, nil)
		if elapsed := time.Since(start); elapsed < 2*time.Second || stalledRequests.Swap(0) == 0 {
			t.Fatalf("read %d was held for %s", read, elapsed)
		}
	}
}
