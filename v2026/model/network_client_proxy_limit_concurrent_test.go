package model

// Hosted proxy creates of one network at the same time. A create counted the
// network's active proxies before it wrote anything, and nothing held per
// network between that count and its insert, so creates that counted at the
// same time each found room under the cap and each inserted: free networks
// (cap 1) held 2 hosted proxies created in the same second (2026-12-11). Now a
// create counts the network's other proxies again under the network's cap
// lock once its own proxy is written, and is refused there, rolling back what
// it wrote, when they already reach the cap (lockNetworkProxyClientLimitInTx).
//
// The tests force the interleaving with the count hooks. The creates are held
// after their first count until every one of them has counted, so all of them
// count the same proxies, the race the recount must close. Before the
// recount, every one of them was created.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The free cap's refusal, word for word as before the recount.
var testFreeProxyCapRefusal = AuthNetworkClientError{
	ClientLimitExceeded: true,
	UpgradeRequired:     true,
	Message:             "Your plan's limit of 1 active proxy is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another, or upgrade to UR Pro for more.",
	agentMessage:        "Your plan's limit of 1 active proxy is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another. For more, a person can add a plan at https://ur.io.",
}

// The Pro cap's refusal, word for word as before the recount: no upgrade lifts
// it.
var testProProxyCapRefusal = AuthNetworkClientError{
	ClientLimitExceeded: true,
	UpgradeRequired:     false,
	Message:             "Your plan's limit of 20 active proxies is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another.",
}

// Holds the creates of one network after their first count until it opens,
// and records their counts and recounts. Safe for concurrent use.
type testProxyCreateGate struct {
	ctx       context.Context
	networkId server.Id
	release   chan struct{}
	open      func()
	// one value for each create held after its count
	parked chan struct{}
	// when set, the first create to recount fails with it there, before the
	// recount can refuse it
	failFirst error

	stateLock sync.Mutex
	// the active proxies each create counted first, in order
	counts []int
	// the other active proxies each create counted again under the cap lock,
	// in order
	recounts []int
	// what the creates did under the cap lock, in order
	events []string
}

func newTestProxyCreateGate(ctx context.Context, networkId server.Id, failFirst error) *testProxyCreateGate {
	release := make(chan struct{})
	return &testProxyCreateGate{
		ctx:       ctx,
		networkId: networkId,
		release:   release,
		open:      sync.OnceFunc(func() { close(release) }),
		parked:    make(chan struct{}, 64),
		failFirst: failFirst,
	}
}

// Sets the gate's hooks, and returns a function that restores them.
func (self *testProxyCreateGate) hook() func() {
	return Testing_SetProxyClientLimitHooks(self.counted, self.recounted)
}

// The counted hook: holds a create of the gate's network until the gate opens.
// A create of another network, or one after the gate opened, goes on at once.
func (self *testProxyCreateGate) counted(networkId server.Id, activeProxyCount int) {
	if networkId != self.networkId {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.counts = append(self.counts, activeProxyCount)
	}()
	select {
	case <-self.release:
		return
	default:
	}
	self.parked <- struct{}{}
	select {
	case <-self.release:
	case <-self.ctx.Done():
	}
}

// The recounted hook, which runs under the network's cap lock.
func (self *testProxyCreateGate) recounted(networkId server.Id, otherProxyCount int) {
	if networkId != self.networkId {
		return
	}
	fail := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.recounts = append(self.recounts, otherProxyCount)
		self.events = append(self.events, fmt.Sprintf("recounted %d", otherProxyCount))
		if self.failFirst != nil && len(self.recounts) == 1 {
			self.events = append(self.events, "failed")
			return true
		}
		return false
	}()
	if fail {
		// the create's transaction rolls back, as on any error between its
		// recount and its commit
		panic(self.failFirst)
	}
}

// Waits until `creates` creates are held after their first count. The
// context's deadline bounds a failed run; it is not part of the proof.
func (self *testProxyCreateGate) waitParked(creates int) error {
	for parked := 0; parked < creates; parked += 1 {
		select {
		case <-self.parked:
		case <-self.ctx.Done():
			return fmt.Errorf("%d of %d creates held after their count: %w", parked, creates, self.ctx.Err())
		}
	}
	return nil
}

func (self *testProxyCreateGate) countsSoFar() (counts []int, recounts []int, events []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.counts), slices.Clone(self.recounts), slices.Clone(self.events)
}

type testProxyCreateOutcome struct {
	result *AuthNetworkClientResult
	err    error
}

// Starts a hosted proxy create of the session's network, derived from
// sourceClientId when it is set, on a session of its own, as a request of its
// own would be. A panic out of the create is its error.
func testStartProxyCreate(ctx context.Context, userSession *session.ClientSession, sourceClientId *server.Id) <-chan testProxyCreateOutcome {
	createSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: userSession.ByJwt.NetworkId,
		UserId:    userSession.ByJwt.UserId,
	})
	args := &AuthNetworkClientArgs{
		SourceClientId: sourceClientId,
		Description:    "proxy",
		DeviceSpec:     "proxy",
		ProxyConfig: &ProxyConfig{
			InitialDeviceState: &ExtendedProxyDeviceState{
				ProxyDeviceState: ProxyDeviceState{
					Location: &sdk.ConnectLocation{
						ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
					},
				},
			},
		},
	}
	done := make(chan testProxyCreateOutcome, 1)
	go func() {
		outcome := testProxyCreateOutcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				if err, ok := recovered.(error); ok {
					outcome = testProxyCreateOutcome{err: fmt.Errorf("the create panicked: %w", err)}
				} else {
					outcome = testProxyCreateOutcome{err: fmt.Errorf("the create panicked: %v", recovered)}
				}
			}
			done <- outcome
		}()
		outcome.result, outcome.err = AuthNetworkClient(args, createSession)
	}()
	return done
}

// The creates' outcomes, in order. The context's deadline bounds a failed run.
func testAwaitProxyCreates(ctx context.Context, dones ...<-chan testProxyCreateOutcome) []testProxyCreateOutcome {
	outcomes := []testProxyCreateOutcome{}
	for _, done := range dones {
		select {
		case outcome := <-done:
			outcomes = append(outcomes, outcome)
		case <-ctx.Done():
			outcomes = append(outcomes, testProxyCreateOutcome{err: fmt.Errorf("the create did not end: %w", ctx.Err())})
		}
	}
	return outcomes
}

// Starts `creates` creates at once, holds each after its first count until all
// have counted, then lets them go on, and returns their outcomes. Every other
// create is derived from sourceClientId when it is set.
func testRaceProxyCreates(t testing.TB, gate *testProxyCreateGate, userSession *session.ClientSession, sourceClientId *server.Id, creates int) []testProxyCreateOutcome {
	dones := []<-chan testProxyCreateOutcome{}
	for i := range creates {
		var createSourceClientId *server.Id
		if i%2 == 1 {
			createSourceClientId = sourceClientId
		}
		dones = append(dones, testStartProxyCreate(gate.ctx, userSession, createSourceClientId))
	}
	parkedErr := gate.waitParked(creates)
	gate.open()
	outcomes := testAwaitProxyCreates(gate.ctx, dones...)
	if parkedErr != nil {
		t.Fatal(parkedErr)
	}
	return outcomes
}

// The created proxies among the outcomes. Every other outcome must be the
// cap's refusal, word for word, with nothing created.
func testCreatedProxies(t testing.TB, outcomes []testProxyCreateOutcome, refusal AuthNetworkClientError) (created []*AuthNetworkClientResult, refused int) {
	for i, outcome := range outcomes {
		if outcome.err != nil {
			t.Fatalf("create %d: %v", i, outcome.err)
		}
		result := outcome.result
		if result.Error == nil {
			if result.ClientId == nil || result.ProxyConfigResult == nil {
				t.Fatalf("create %d answered no refusal and no proxy", i)
			}
			created = append(created, result)
			continue
		}
		if *result.Error != refusal || result.ClientId != nil || result.ByClientJwt != nil || result.ProxyConfigResult != nil {
			t.Fatalf("create %d was answered %+v; want a proxy, or the cap's refusal %+v with nothing created", i, *result.Error, refusal)
		}
		refused += 1
	}
	return
}

// A create's answer must be the cap's refusal, word for word, with nothing
// created.
func testAssertProxyCapRefusal(t testing.TB, result *AuthNetworkClientResult, refusal AuthNetworkClientError) {
	if result.Error == nil {
		t.Fatalf("a create at the cap was created; want the cap's refusal %+v", refusal)
	}
	connect.AssertEqual(t, *result.Error, refusal)
	connect.AssertEqual(t, result.ClientId == nil, true)
	connect.AssertEqual(t, result.ByClientJwt == nil, true)
}

// The network's rows a create writes, active or not: its clients, its devices,
// and the proxy clients of its clients.
func testNetworkCreateRowCounts(ctx context.Context, networkId server.Id) (clients int, devices int, proxies int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					(SELECT count(*) FROM network_client WHERE network_id = $1),
					(SELECT count(*) FROM device WHERE network_id = $1),
					(
						SELECT count(*)
						FROM proxy_client
						INNER JOIN network_client ON network_client.client_id = proxy_client.client_id
						WHERE network_client.network_id = $1
					)
			`,
			networkId,
		).Scan(&clients, &devices, &proxies))
	})
	return
}

// A client of the network that is not a proxy, to derive proxies from. Its
// device has the spec and name the proxies send, so a derived create does not
// rewrite the device row, which would hold each derived create on the one
// before it.
func testProxySourceClient(t testing.TB, userSession *session.ClientSession) server.Id {
	result, err := AuthNetworkClient(
		&AuthNetworkClientArgs{Description: "proxy", DeviceSpec: "proxy"},
		userSession,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error == nil, true)
	return *result.ClientId
}

// Each held create keeps its transaction's pooled connection, beside the
// test's own reads. A smaller pool would hold a create before it counts, where
// the gate never sees it.
func testRequireProxyCreatePool(t testing.TB, connections int) {
	stat, ok := server.DbPoolAcquireStats()
	if !ok || stat.MaxConns < int32(connections) {
		t.Fatalf("the test holds %d pooled connections at once; the pool allows %d", connections, stat.MaxConns)
	}
}

// 6 creates of a free network at once, half top-level and half derived from
// one of its clients, each held after its first count until all 6 have
// counted 0: 1 is created, and the other 5 are refused on their recount with
// the free cap's refusal, and roll back every row they wrote. Under the cap
// lock the first recount found no other proxy and each later one found the
// first. A create at the cap after them, top-level or derived, gets the same
// refusal from the first count. Before the recount, all 6 were created.
func TestAuthNetworkClientConcurrentFreeProxyCreatesHoldTheCapOfOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		networkId, userSession := testProxyLimitNetwork(ctx)
		connect.AssertEqual(t, IsProFresh(ctx, &networkId), false)
		sourceClientId := testProxySourceClient(t, userSession)
		clients, devices, proxies := testNetworkCreateRowCounts(ctx, networkId)

		const creates = 6
		testRequireProxyCreatePool(t, creates+1)
		gate := newTestProxyCreateGate(ctx, networkId, nil)
		defer gate.hook()()
		defer gate.open()
		outcomes := testRaceProxyCreates(t, gate, userSession, &sourceClientId, creates)

		created, refused := testCreatedProxies(t, outcomes, testFreeProxyCapRefusal)
		active := testNetworkActiveProxyCount(ctx, networkId)
		counts, recounts, _ := gate.countsSoFar()
		if len(created) != 1 || active != 1 {
			t.Fatalf("%d creates that each counted %v were %d created, %d active, under the free cap of 1; recounts under the cap lock %v", creates, counts, len(created), active, recounts)
		}
		connect.AssertEqual(t, refused, creates-1)
		connect.AssertEqual(t, counts, []int{0, 0, 0, 0, 0, 0})
		connect.AssertEqual(t, recounts, []int{0, 1, 1, 1, 1, 1})
		// the refused creates rolled back their clients, devices and proxies
		createdDevices := 0
		if testNetworkClientSourceClientId(ctx, *created[0].ClientId) == nil {
			createdDevices = 1
		}
		afterClients, afterDevices, afterProxies := testNetworkCreateRowCounts(ctx, networkId)
		connect.AssertEqual(t, afterClients, clients+1)
		connect.AssertEqual(t, afterDevices, devices+createdDevices)
		connect.AssertEqual(t, afterProxies, proxies+1)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testFreeProxyCapRefusal)
		testAssertProxyCapRefusal(t, testAuthDerivedClient(t, userSession, sourceClientId, true), testFreeProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
	})
}

// A Pro network 2 below its cap of 20 gets 6 creates at once, each held after
// its first count until all 6 have counted 18: 2 are created, so it holds 20
// and never more, and the other 4 are refused on their recount with the Pro
// cap's refusal, with no upgrade offered. Under the cap lock the recounts
// found 18, 19, and then 20. A create at the cap after them gets the same
// refusal from the first count. Before the recount, all 6 were created, 24 in
// all.
func TestAuthNetworkClientConcurrentProProxyCreatesNeverPassTheCapOfTwenty(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		networkId, userSession := testProxyLimitNetwork(ctx)
		testProxyLimitAddPro(t, ctx, networkId)
		for range 18 {
			connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		}
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 18)
		clients, _, proxies := testNetworkCreateRowCounts(ctx, networkId)

		const creates = 6
		testRequireProxyCreatePool(t, creates+1)
		gate := newTestProxyCreateGate(ctx, networkId, nil)
		defer gate.hook()()
		defer gate.open()
		outcomes := testRaceProxyCreates(t, gate, userSession, nil, creates)

		created, refused := testCreatedProxies(t, outcomes, testProProxyCapRefusal)
		active := testNetworkActiveProxyCount(ctx, networkId)
		counts, recounts, _ := gate.countsSoFar()
		if len(created) != 2 || active != 20 {
			t.Fatalf("%d creates that each counted %v were %d created, %d active, under the Pro cap of 20; recounts under the cap lock %v", creates, counts, len(created), active, recounts)
		}
		connect.AssertEqual(t, refused, creates-2)
		connect.AssertEqual(t, counts, []int{18, 18, 18, 18, 18, 18})
		connect.AssertEqual(t, recounts, []int{18, 19, 20, 20, 20, 20})
		afterClients, _, afterProxies := testNetworkCreateRowCounts(ctx, networkId)
		connect.AssertEqual(t, afterClients, clients+2)
		connect.AssertEqual(t, afterProxies, proxies+2)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testProProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 20)
	})
}

// Two creates of a free network at once, each held after its first count
// until both have counted 0. The first to recount under the cap lock fails
// there, before it commits: its transaction rolls back what it wrote, and the
// cap lock ends with it. The other then recounts without the failed create's
// proxy, finds none, and is created rather than refused. A create at the cap
// after them gets the free cap's refusal. Before the recount, both were
// created.
func TestAuthNetworkClientProxyCreateFailingAfterItsRecountLeavesTheCapToTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		networkId, userSession := testProxyLimitNetwork(ctx)
		clients, devices, proxies := testNetworkCreateRowCounts(ctx, networkId)

		const creates = 2
		testRequireProxyCreatePool(t, creates+1)
		failure := errors.New("synthetic failure between the recount and the commit")
		gate := newTestProxyCreateGate(ctx, networkId, failure)
		defer gate.hook()()
		defer gate.open()
		outcomes := testRaceProxyCreates(t, gate, userSession, nil, creates)

		failed, created := 0, 0
		for i, outcome := range outcomes {
			switch {
			case errors.Is(outcome.err, failure):
				failed += 1
			case outcome.err == nil && outcome.result.Error == nil:
				created += 1
			default:
				t.Fatalf("create %d: %v %+v; want the synthetic failure or a proxy", i, outcome.err, outcome.result)
			}
		}
		active := testNetworkActiveProxyCount(ctx, networkId)
		_, _, events := gate.countsSoFar()
		if failed != 1 || created != 1 || active != 1 {
			t.Fatalf("%d creates at once were %d failed and %d created, %d active, under the free cap of 1; under the cap lock they went %v", creates, failed, created, active, events)
		}
		connect.AssertEqual(t, events, []string{"recounted 0", "failed", "recounted 0"})
		// the failed create rolled back its client, device and proxy
		afterClients, afterDevices, afterProxies := testNetworkCreateRowCounts(ctx, networkId)
		connect.AssertEqual(t, afterClients, clients+1)
		connect.AssertEqual(t, afterDevices, devices+1)
		connect.AssertEqual(t, afterProxies, proxies+1)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testFreeProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
	})
}
