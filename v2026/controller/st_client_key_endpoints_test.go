// A registration's chain read with several endpoints: one that is down, one that
// trails, one on another chain, all of them down, and their recovery. The only
// external party is raw JSON-RPC on loopback, and the clock is the test's own,
// so a rest or an age passes without waiting.
package controller

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/stabi"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	stClientKeyEndpointAnswers int32 = iota
	// drops the connection without an answer, like a host that is down
	stClientKeyEndpointDown
	// accepts the connection and never answers, like a path that drops packets
	stClientKeyEndpointStalls
)

// The clock the endpoints and their fixtures share.
type stClientKeyClockTest struct {
	stateLock sync.Mutex
	time      time.Time
}

func newStClientKeyClockTest() *stClientKeyClockTest {
	return &stClientKeyClockTest{time: time.Unix(1796000000, 0)}
}

func (self *stClientKeyClockTest) now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.time
}

func (self *stClientKeyClockTest) advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.time = self.time.Add(duration)
}

// One endpoint whose requests are counted and whose health can change.
type stClientKeyEndpointTest struct {
	clock    *stClientKeyClockTest
	fixture  *stClientKeyHistoryRPCFixture
	url      string
	requests atomic.Int32
	mode     atomic.Int32
}

// The fixture's values are changed only between joined reads.
func newStClientKeyEndpointTest(t *testing.T, clock *stClientKeyClockTest, fault string) *stClientKeyEndpointTest {
	t.Helper()
	root, err := crypto.HexToECDSA(strings.Repeat("12", 32))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := newStClientKeyFallbackEndpoint(t, fault)
	if base.root != crypto.PubkeyToAddress(root.PublicKey) {
		t.Fatal("the fallback fixture no longer uses the shared root signer")
	}
	endpoint := &stClientKeyEndpointTest{clock: clock, fixture: base}
	endpoint.finalize(100, 5)
	rpcServer := gethrpc.NewServer()
	for _, namespace := range []string{"eth", "chain"} {
		if err := rpcServer.RegisterName(namespace, base); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint.requests.Add(1)
		switch endpoint.mode.Load() {
		case stClientKeyEndpointDown:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		case stClientKeyEndpointStalls:
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			rpcServer.ServeHTTP(w, r)
		}
	}))
	endpoint.url = httpServer.URL
	t.Cleanup(func() {
		close(release)
		httpServer.Close()
		rpcServer.Stop()
	})
	return endpoint
}

// Moves the endpoint's finalized head, with Finney's usual finality lag. The head
// keeps its time until it moves again.
func (self *stClientKeyEndpointTest) finalize(block uint64, hash byte) {
	self.finalizeAt(block, hash, self.clock.now().Add(-36*time.Second))
}

func (self *stClientKeyEndpointTest) finalizeAt(block uint64, hash byte, blockTime time.Time) {
	self.fixture.boundary.Block, self.fixture.boundary.Hash, self.fixture.blockTime = block, [32]byte{hash}, blockTime
}

func (self *stClientKeyEndpointTest) taken() int32 {
	return self.requests.Swap(0)
}

// The owner of a registration's chain read over the endpoints, in order.
func newStClientKeyEndpointsOwnerTest(t *testing.T, clock *stClientKeyClockTest, endpoints ...*stClientKeyEndpointTest) (*stClientKeyAuthorityOwner, *stClientKeyEndpoints) {
	t.Helper()
	urls := []string{}
	for _, endpoint := range endpoints {
		urls = append(urls, endpoint.url)
	}
	owner := newStClientKeyFallbackOwner(t, endpoints[0].fixture.domain, urls...)
	owner.endpointRules = true
	settings := defaultStClientKeyEndpointSettings()
	settings.FailoverAfter = time.Second
	settings.AttemptBudget = 2 * time.Second
	settings.CheckBudget = 200 * time.Millisecond
	owner.client.clientKeyChain = newStClientKeyEndpoints(settings, newStClientKeyEndpointMetrics(), clock.now)
	// a pass that failed on the way to an endpoint's recovery is not repeated:
	// each read is one pass, so a test sees what it cost
	owner.client.readHooks = stRpcReadHooks{now: time.Now, wait: func(context.Context, time.Duration) error {
		return errStClientKeyOnePassTest
	}}
	return owner, owner.client.clientKeyChain
}

var errStClientKeyOnePassTest = errors.New("the read's one pass ended")

// Reads the current boundary once, and checks what came back.
func stClientKeyReadTest(t *testing.T, owner *stClientKeyAuthorityOwner) (protocol.ClientKeyEffectiveBoundary, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	boundary, operator, err := owner.readBoundary(ctx, nil)
	if err != nil && (boundary != (protocol.ClientKeyEffectiveBoundary{}) || operator != (stabi.STCoordinatorOperatorVersion{})) {
		t.Fatal("a failed read returned an authority", boundary, operator, err)
	}
	return boundary, err
}

func stClientKeyReadBlockTest(t *testing.T, owner *stClientKeyAuthorityOwner, block uint64) {
	t.Helper()
	boundary, err := stClientKeyReadTest(t, owner)
	if err != nil || boundary.Block != block {
		t.Fatalf("read block %d, want %d: %v", boundary.Block, block, err)
	}
}

func (self *stClientKeyEndpoints) readsTest(position string, result string) float64 {
	return testutil.ToFloat64(self.metrics.reads.WithLabelValues(position, result))
}

// Root cause of the second half of the 2026-12-02 outage: with a second endpoint
// configured, every read still waited out the dead first endpoint's bound, as
// nothing remembered that it was dead. A dead first endpoint is asked once, then
// left alone until its rest ends, and it serves again after that without a
// restart.
func TestStClientKeyEndpointsADeadPrimaryIsTriedOncePerRest(t *testing.T) {
	for _, mode := range []struct {
		name string
		mode int32
	}{{"down", stClientKeyEndpointDown}, {"stalled", stClientKeyEndpointStalls}} {
		t.Run(mode.name, func(t *testing.T) {
			clock := newStClientKeyClockTest()
			primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
			owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)

			stClientKeyReadBlockTest(t, owner, 100)
			if primary.taken() == 0 || endpoints.readsTest("0", stClientKeyChainReadOk) != 1 {
				t.Fatal("the first endpoint did not serve while it answered")
			}

			primary.mode.Store(mode.mode)
			for read := range 5 {
				stClientKeyReadBlockTest(t, owner, 100)
				taken := primary.taken()
				if read == 0 && taken == 0 {
					t.Fatal("the failed endpoint was never tried")
				}
				if 0 < read && taken != 0 {
					t.Fatalf("read %d asked the dead endpoint %d times", read, taken)
				}
			}
			if endpoints.readsTest("1", stClientKeyChainReadOk) != 5 || endpoints.readsTest("0", stClientKeyChainReadUnreachable) != 1 {
				t.Fatal("the reads were not counted by endpoint")
			}

			// still dead when its rest ends: asked once more, and rests for longer
			clock.advance(6 * time.Second)
			stClientKeyReadBlockTest(t, owner, 100)
			if primary.taken() == 0 {
				t.Fatal("the endpoint was not tried again after its rest")
			}
			clock.advance(6 * time.Second)
			stClientKeyReadBlockTest(t, owner, 100)
			if primary.taken() != 0 {
				t.Fatal("a second failure in a row did not double the rest")
			}

			// back: the next read after its rest uses it, and the one after too
			primary.mode.Store(stClientKeyEndpointAnswers)
			clock.advance(time.Minute)
			backup.taken()
			stClientKeyReadBlockTest(t, owner, 100)
			stClientKeyReadBlockTest(t, owner, 100)
			if primary.taken() == 0 || backup.taken() != 0 {
				t.Fatal("the recovered first endpoint does not serve again")
			}
		})
	}
}

// A first endpoint that stopped following the chain answers at once, and was
// used: a registration was signed over a boundary hours old. It is refused, and
// the endpoint that follows the chain is used. It serves again once it catches up.
func TestStClientKeyEndpointsATrailingPrimaryIsNotUsed(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)

	// ten minutes on, the first endpoint is where it was
	clock.advance(10 * time.Minute)
	backup.fixture.served.put(100, [32]byte{5})
	backup.finalize(150, 9)
	stClientKeyReadBlockTest(t, owner, 150)
	if endpoints.readsTest("0", stClientKeyChainReadStale) != 1 || endpoints.readsTest("1", stClientKeyChainReadOk) != 1 {
		t.Fatal("the trailing endpoint was not counted as stale")
	}

	clock.advance(time.Minute)
	primary.fixture.served.put(100, [32]byte{5})
	primary.finalizeAt(150, 9, backup.fixture.blockTime)
	stClientKeyReadBlockTest(t, owner, 150)
	if endpoints.readsTest("0", stClientKeyChainReadOk) != 2 || endpoints.readsTest("1", stClientKeyChainReadOk) != 1 {
		t.Fatal("the endpoint that caught up does not serve again")
	}
}

// With no other endpoint to tell, the block's own age is the bound: a node that
// stopped is used for half an hour, as it may be the chain that stopped, and not
// after that. A block dated ahead of the clock is never used.
func TestStClientKeyEndpointsALoneEndpointHasAnAgeBound(t *testing.T) {
	clock := newStClientKeyClockTest()
	endpoint := newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, endpoint)
	stClientKeyReadBlockTest(t, owner, 100)

	clock.advance(29 * time.Minute)
	stClientKeyReadBlockTest(t, owner, 100)
	clock.advance(2 * time.Minute)
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointStale) {
		t.Fatal("a block 31 minutes old was used:", err)
	}
	if endpoints.readsTest("0", stClientKeyChainReadStale) != 1 {
		t.Fatal("the stale answer was not counted")
	}

	// it follows the chain again
	endpoint.finalize(300, 6)
	clock.advance(time.Minute)
	stClientKeyReadBlockTest(t, owner, 300)
	endpoint.finalizeAt(301, 7, clock.now().Add(5*time.Minute))
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointStale) {
		t.Fatal("a block dated five minutes ahead was used:", err)
	}
}

// When finality stops everywhere, every endpoint trails alike, and registrations
// go on: nothing is fresher than what they read.
func TestStClientKeyEndpointsAStoppedChainIsNotAStoppedEndpoint(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, _ := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)
	clock.advance(10 * time.Minute)
	stClientKeyReadBlockTest(t, owner, 100)
}

// A first endpoint that reports another hash for a finalized block both know is
// on another chain, or lies. With one other endpoint nobody can tell which, so
// the read fails closed and neither is used. With two others against it, theirs
// is used.
func TestStClientKeyEndpointsADisagreementIsNeverUsed(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	primary.finalize(100, 66)
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointContested) {
		t.Fatal("one of two endpoints that disagree was used:", err)
	}
	if endpoints.readsTest("0", stClientKeyChainReadContested) != 1 || endpoints.readsTest("1", stClientKeyChainReadContested) != 1 {
		t.Fatal("the disagreement was not counted for both endpoints")
	}

	third := newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints = newStClientKeyEndpointsOwnerTest(t, clock, primary, backup, third)
	boundary, err := stClientKeyReadTest(t, owner)
	if err != nil || boundary.Hash != ([32]byte{5}) {
		t.Fatalf("the two endpoints that agree were not used: %x %v", boundary.Hash[:1], err)
	}
	if endpoints.readsTest("0", stClientKeyChainReadContested) != 1 || endpoints.readsTest("1", stClientKeyChainReadOk) != 1 {
		t.Fatal("the outvoted endpoint was not counted as contested")
	}
}

// A backup that takes over must know the last block accepted from the endpoint
// before it: a chain that left ours at an earlier block is refused although
// nothing else answers.
func TestStClientKeyEndpointsABackupMustExtendTheAcceptedChain(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)

	primary.mode.Store(stClientKeyEndpointDown)
	backup.fixture.served.put(100, [32]byte{77})
	backup.finalize(101, 8)
	clock.advance(12 * time.Second)
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointContested) {
		t.Fatal("a backup on another chain was used:", err)
	}
	if endpoints.readsTest("1", stClientKeyChainReadContested) != 1 {
		t.Fatal("the backup's answer was not counted as contested")
	}

	// the same backup on the right chain takes over
	backup.fixture.served.put(100, [32]byte{5})
	stClientKeyReadBlockTest(t, owner, 101)
}

// An endpoint on another network is refused whoever is asked first, and it says
// nothing about another endpoint's block.
func TestStClientKeyEndpointsAnotherNetworkIsNeverUsed(t *testing.T) {
	clock := newStClientKeyClockTest()
	for _, fault := range []string{"native-wrong", "chain"} {
		primary, backup := newStClientKeyEndpointTest(t, clock, fault), newStClientKeyEndpointTest(t, clock, "")
		primary.finalize(100, 66)
		owner, _ := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
		boundary, err := stClientKeyReadTest(t, owner)
		if err != nil || boundary.Hash != ([32]byte{5}) {
			t.Fatalf("%s: %x %v", fault, boundary.Hash[:1], err)
		}
	}
}

// Nothing answers: the read fails closed, names every endpoint and returns
// nothing. When either returns, the next read works.
func TestStClientKeyEndpointsFailClosedAndRecover(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)
	primary.mode.Store(stClientKeyEndpointDown)
	backup.mode.Store(stClientKeyEndpointDown)
	for range 3 {
		_, err := stClientKeyReadTest(t, owner)
		if err == nil || !strings.Contains(err.Error(), primary.url) || !strings.Contains(err.Error(), backup.url) {
			t.Fatal("the failure does not name both endpoints:", err)
		}
	}
	// endpoints at rest are still tried when no other is left
	if endpoints.readsTest("0", stClientKeyChainReadUnreachable) != 3 || endpoints.readsTest("1", stClientKeyChainReadUnreachable) != 3 {
		t.Fatal("an endpoint at rest was not tried although none was left")
	}

	backup.mode.Store(stClientKeyEndpointAnswers)
	stClientKeyReadBlockTest(t, owner, 100)
	primary.mode.Store(stClientKeyEndpointAnswers)
	clock.advance(time.Minute + time.Second)
	stClientKeyReadBlockTest(t, owner, 100)
	if endpoints.readsTest("0", stClientKeyChainReadOk) != 2 || endpoints.readsTest("1", stClientKeyChainReadOk) != 1 {
		t.Fatal("the endpoints did not recover in order")
	}
}

// A healthy read of a block already accepted asks no endpoint anything more, and
// each new block costs the endpoint that answers one request more and each other
// endpoint one.
func TestStClientKeyEndpointsCostOneRequestPerNewBlock(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, _ := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)
	primary.taken()
	backup.taken()
	stClientKeyReadBlockTest(t, owner, 100)
	if primaryTaken, backupTaken := primary.taken(), backup.taken(); primaryTaken != 4 || backupTaken != 0 {
		t.Fatalf("a read of an accepted block cost %d and %d requests, want 4 and 0", primaryTaken, backupTaken)
	}
	for _, endpoint := range []*stClientKeyEndpointTest{primary, backup} {
		endpoint.finalize(101, 8)
	}
	clock.advance(12 * time.Second)
	stClientKeyReadBlockTest(t, owner, 101)
	if primaryTaken, backupTaken := primary.taken(), backup.taken(); primaryTaken != 5 || backupTaken != 1 {
		t.Fatalf("a read of a new block cost %d and %d requests, want 5 and 1", primaryTaken, backupTaken)
	}
}

// A backup that does not answer, or trails, says nothing: the first endpoint's
// answers are used, and the dead backup is not waited for on every block.
func TestStClientKeyEndpointsASilentBackupDoesNotStopThePrimary(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	backup.mode.Store(stClientKeyEndpointStalls)
	stClientKeyReadBlockTest(t, owner, 100)
	if backup.taken() == 0 {
		t.Fatal("the backup was not asked about the first block")
	}
	primary.finalize(101, 8)
	clock.advance(time.Second)
	stClientKeyReadBlockTest(t, owner, 101)
	if backup.taken() != 0 || endpoints.readsTest("0", stClientKeyChainReadOk) != 2 {
		t.Fatal("a backup at rest was asked about the next block")
	}

	backup.mode.Store(stClientKeyEndpointAnswers)
	clock.advance(time.Minute)
	primary.finalize(102, 9)
	stClientKeyReadBlockTest(t, owner, 102)
	if testutil.ToFloat64(endpoints.metrics.checks.WithLabelValues("1", stClientKeyChainCheckUnknown)) != 2 {
		t.Fatal("a backup that had not reached the block did not count as unknown")
	}
}

// An endpoint cannot talk a current one out of its answer: the newer block it
// claims to have finalized is dated ahead of the clock, and is not heard.
func TestStClientKeyEndpointsAClaimAheadOfTheClockIsNotHeard(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	backup.finalizeAt(5000, 66, clock.now().Add(10*time.Minute))
	owner, _ := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	stClientKeyReadBlockTest(t, owner, 100)
}

// What a process accepted binds the next endpoint for half an hour. Past that it
// says nothing, so a process that accepted a block from a chain the others are
// not on does not refuse theirs until it restarts.
func TestStClientKeyEndpointsAnAcceptedChainLapses(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, _ := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	primary.mode.Store(stClientKeyEndpointDown)
	backup.finalize(100, 66)
	stClientKeyReadBlockTest(t, owner, 100)

	// the endpoint on the right chain returns, and the one that served is gone
	primary.mode.Store(stClientKeyEndpointAnswers)
	backup.mode.Store(stClientKeyEndpointDown)
	primary.fixture.served.put(100, [32]byte{5})
	primary.finalize(101, 8)
	clock.advance(time.Minute)
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointContested) {
		t.Fatal("an endpoint that does not know the accepted block was used:", err)
	}
	clock.advance(31 * time.Minute)
	primary.finalize(250, 10)
	stClientKeyReadBlockTest(t, owner, 250)
}

// A validator's read at a boundary an endpoint does not answer for rests no
// endpoint: the next registration still reads the first one first.
func TestStClientKeyEndpointsAHistoricalRefusalRestsNoEndpoint(t *testing.T) {
	clock := newStClientKeyClockTest()
	primary, backup := newStClientKeyEndpointTest(t, clock, ""), newStClientKeyEndpointTest(t, clock, "")
	owner, endpoints := newStClientKeyEndpointsOwnerTest(t, clock, primary, backup)
	unknown := protocol.ClientKeyEffectiveBoundary{Block: 40, Hash: [32]byte{9}, Epoch: 1}
	if _, _, err := owner.readBoundary(t.Context(), &unknown); err == nil {
		t.Fatal("an unknown boundary was read")
	}
	backup.taken()
	stClientKeyReadBlockTest(t, owner, 100)
	if endpoints.readsTest("0", stClientKeyChainReadOk) != 1 || endpoints.readsTest("1", stClientKeyChainReadOk) != 0 || endpoints.readsTest("0", stClientKeyChainReadRefused) != 0 {
		t.Fatal("the refused historical read changed the endpoints' order")
	}
}

// The endpoints of client-key reads are rpc_urls and then their own, each once.
// Nothing else reads the second list.
func TestStClientKeyEndpointsAppendTheirOwnList(t *testing.T) {
	cfg := &StConfig{RpcUrls: []string{"http://a", "http://b"}, ClientKeyRpcUrls: []string{"http://c", "http://b", "http://c"}}
	if urls := cfg.clientKeyRpcUrls(); !slices.Equal(urls, []string{"http://a", "http://b", "http://c"}) {
		t.Fatalf("client-key endpoints %v", urls)
	}
	if !slices.Equal(cfg.RpcUrls, []string{"http://a", "http://b"}) {
		t.Fatalf("the settlement endpoints changed: %v", cfg.RpcUrls)
	}
}

// The rules come with the list. Without it a read that fails and one that
// succeeds leave nothing behind, and an answer years old is used; with it the
// same answer is refused. st_client_key_rpc_urls_alone_test.go has the read
// without the list.
func TestStClientKeyEndpointsRulesComeWithTheirOwnList(t *testing.T) {
	down, endpoint := newStClientKeyRecordedEndpointTest(t), newStClientKeyRecordedEndpointTest(t)
	down.down.Store(true)
	owner, cfg := newStClientKeyRpcUrlsAloneOwnerTest(t, down, endpoint)
	endpoints := newStClientKeyEndpoints(defaultStClientKeyEndpointSettings(), newStClientKeyEndpointMetrics(), time.Now)
	owner.client.clientKeyChain = endpoints
	for range 2 {
		stClientKeyRpcUrlsAloneReadTest(t, owner, endpoint, nil)
	}
	if len(endpoints.urlRests) != 0 || len(endpoints.accepted) != 0 || testutil.CollectAndCount(endpoints.metrics.checks) != 0 || testutil.CollectAndCount(endpoints.metrics.finalizedBlock) != 0 {
		t.Fatalf("a read without the list left %d rests and %d blocks", len(endpoints.urlRests), len(endpoints.accepted))
	}
	for _, result := range []string{stClientKeyChainReadOk, stClientKeyChainReadUnreachable, stClientKeyChainReadRefused, stClientKeyChainReadStale, stClientKeyChainReadContested} {
		if endpoints.readsTest("0", result) != 0 || endpoints.readsTest("1", result) != 0 {
			t.Fatal("a read without the list was counted as", result)
		}
	}

	cfg.RpcUrls, cfg.ClientKeyRpcUrls = []string{down.url}, []string{endpoint.url}
	owner, err := newStClientKeyAuthorityOwner()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stClientKeyReadTest(t, owner); !errors.Is(err, errStClientKeyEndpointStale) {
		t.Fatal("an answer years old was used with the list:", err)
	}
	if endpoints.readsTest("0", stClientKeyChainReadUnreachable) != 1 || endpoints.readsTest("1", stClientKeyChainReadStale) != 1 {
		t.Fatal("the reads with the list were not counted by endpoint")
	}
}

// The newest accepted blocks are remembered, each once.
func TestStClientKeyEndpointsRememberABoundedChain(t *testing.T) {
	settings := defaultStClientKeyEndpointSettings()
	settings.AcceptedBlocks = 3
	endpoints := newStClientKeyEndpoints(settings, newStClientKeyEndpointMetrics(), time.Now)
	for _, block := range []uint64{10, 12, 11, 12, 13, 9} {
		endpoints.accept(stClientKeyAcceptedBlock{block: block, time: time.Now()})
	}
	if len(endpoints.accepted) != 3 || endpoints.accepted[0].block != 11 || endpoints.accepted[2].block != 13 {
		t.Fatalf("remembered %+v", endpoints.accepted)
	}
	known, before := endpoints.recall(12)
	if known == nil || known.block != 12 || before == nil || before.block != 11 {
		t.Fatalf("recall(12) = %+v, %+v", known, before)
	}
	if known, before := endpoints.recall(50); known != nil || before == nil || before.block != 13 {
		t.Fatalf("recall(50) = %+v, %+v", known, before)
	}
}

// The real control dispatch, Sql and publication: with the first endpoint
// stalled, every registration is stored over the second one's boundary, and only
// the first of them waits for the dead endpoint.
func TestStClientKeyEndpointsARegistrationSurvivesADeadPrimary(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, credential, cfg := newStClientKeyHistoryControllerFixture(tb)
		fixture.blockTime = time.Now().Add(-36 * time.Second)
		stalled, requests := newStClientKeyStalledEndpoint(tb)
		cfg.RpcUrls, cfg.ClientKeyRpcUrls = []string{stalled}, cfg.RpcUrls
		settings := defaultStClientKeyEndpointSettings()
		settings.FailoverAfter = time.Second
		settings.MinRest = time.Minute
		stClient().(*CoreStClient).clientKeyChain = newStClientKeyEndpoints(settings, newStClientKeyEndpointMetrics(), time.Now)
		for index := range 3 {
			key := bytes.Repeat([]byte{byte(20 + index)}, 32)
			if err := SetClientKey(tb.Context(), *credential.ClientId, &connectprotocol.ClientKey{PublicKey: key}); err != nil {
				tb.Fatalf("registration %d with a dead first endpoint: %v", index, err)
			}
			history, err := model.LoadStClientKeyHistory(tb.Context(), fixture.domain, *credential.ClientId, model.MaxStClientKeyHistoryRegistrations, model.MaxStClientKeyHistoryBytes)
			if err != nil || len(history) != index+1 || history[index].Registration.EffectiveBoundary.Block != fixture.boundary.Block || history[index].Registration.PublicKey != [32]byte(key) {
				tb.Fatalf("registration %d was not stored over the second endpoint's boundary: %v", index, err)
			}
			if taken := requests.Swap(0); index == 0 && taken == 0 || 0 < index && taken != 0 {
				tb.Fatalf("registration %d asked the dead endpoint %d times", index, taken)
			}
		}
	})
}
