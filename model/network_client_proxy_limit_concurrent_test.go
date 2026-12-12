package model

// Hosted proxy creates of one network at the same time. A create counted the
// network's active proxies and then inserted its own, with nothing held per
// network between the two, so creates that counted at the same time each found
// room under the cap and each inserted: free networks (cap 1) held 2 hosted
// proxies created in the same second (2026-12-11). A create now holds the
// network's cap lock from its count to the end of its transaction
// (lockNetworkProxyClientLimitInTx).
//
// The tests force the interleaving. A hook parks each create of the network
// once it has counted, before it writes anything, and the creates go on only
// once every one of them is held: parked after its count, or waiting for the
// network's cap lock, which pg_locks shows. Neither can move while the gate is
// closed, since a parked create holds the lock the others wait for. Before the
// lock, every create counted while the others were parked, so all of them
// counted the same proxies and all of them inserted.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The free cap's refusal, word for word as before the lock.
var testFreeProxyCapRefusal = AuthNetworkClientError{
	ClientLimitExceeded: true,
	UpgradeRequired:     true,
	Message:             "Your plan's limit of 1 active proxy is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another, or upgrade to UR Pro for more.",
}

// The Pro cap's refusal, word for word as before the lock: no upgrade lifts it.
var testProProxyCapRefusal = AuthNetworkClientError{
	ClientLimitExceeded: true,
	UpgradeRequired:     false,
	Message:             "Your plan's limit of 20 active proxies is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another.",
}

// Holds the creates of one network between their count and their insert until
// it opens. Safe for concurrent use.
type testProxyCreateGate struct {
	ctx       context.Context
	networkId server.Id
	release   chan struct{}
	open      func()
	// when set, the first create to count fails with it once the gate opens,
	// before it writes anything
	failFirst error

	stateLock sync.Mutex
	// the active proxies each create counted, in the order they counted
	counts []int
	// what the creates did, in order
	events []string
	// the creates parked now
	parked int
}

func newTestProxyCreateGate(ctx context.Context, networkId server.Id, failFirst error) *testProxyCreateGate {
	release := make(chan struct{})
	return &testProxyCreateGate{
		ctx:       ctx,
		networkId: networkId,
		release:   release,
		open:      sync.OnceFunc(func() { close(release) }),
		failFirst: failFirst,
	}
}

// The counted hook (Testing_SetProxyClientLimitCountedHook). A create of
// another network goes on at once.
func (self *testProxyCreateGate) counted(networkId server.Id, activeProxyCount int) {
	if networkId != self.networkId {
		return
	}
	first := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.counts = append(self.counts, activeProxyCount)
		self.events = append(self.events, fmt.Sprintf("counted %d", activeProxyCount))
		self.parked += 1
		return len(self.counts) == 1
	}()
	select {
	case <-self.release:
	case <-self.ctx.Done():
	}
	fail := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.parked -= 1
		if first && self.failFirst != nil {
			self.events = append(self.events, "failed")
			return true
		}
		return false
	}()
	if fail {
		// the create's transaction rolls back, as on any error between its
		// count and its insert
		panic(self.failFirst)
	}
}

func (self *testProxyCreateGate) countsSoFar() []int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.counts)
}

func (self *testProxyCreateGate) eventsSoFar() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.events)
}

// Waits until `creates` creates of the network are held: parked after their
// count, or waiting for the network's cap lock. While the gate is closed
// neither number falls, so the sum reaches `creates` only once all are held.
// The context's deadline bounds a failed run; it is not part of the proof.
func (self *testProxyCreateGate) waitHeld(creates int) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		parked := func() int {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.parked
		}()
		waiting, err := testProxyCapLockWaiters(self.ctx, self.networkId)
		if err != nil {
			return err
		}
		if parked+waiting == creates {
			return nil
		}
		select {
		case <-self.ctx.Done():
			return fmt.Errorf("%d of %d creates held (%d parked after their count, %d waiting for the cap lock): %w", parked+waiting, creates, parked, waiting, self.ctx.Err())
		case <-ticker.C:
		}
	}
}

// The sessions of this database that wait for the network's cap lock. An
// advisory lock's bigint key shows as classid (its high 32 bits) and objid
// (its low 32 bits), with objsubid 1.
func testProxyCapLockWaiters(ctx context.Context, networkId server.Id) (waiting int, returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT count(*)
					FROM pg_locks
					WHERE
						locktype = 'advisory' AND
						NOT granted AND
						database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND
						classid::bigint = ((hashtextextended($1, 0) >> 32) & 4294967295) AND
						objid::bigint = (hashtextextended($1, 0) & 4294967295) AND
						objsubid = 1
				`,
				proxyClientLimitLockKey(networkId),
			).Scan(&waiting))
		})
	}, func(err error) {
		returnErr = fmt.Errorf("read the cap lock's waiters: %w", err)
	})
	return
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

// Every client row of the network, active or not.
func testNetworkClientRowCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM network_client WHERE network_id = $1`,
			networkId,
		).Scan(&count))
	})
	return
}

// Each held create keeps its transaction's pooled connection, beside the
// test's own reads. A pool smaller than that would hold a create before its
// transaction, where the gate never sees it.
func testRequireProxyCreatePool(t testing.TB, connections int) {
	stat, ok := server.DbPoolAcquireStats()
	if !ok || stat.MaxConns < int32(connections) {
		t.Fatalf("the test holds %d pooled connections at once; the pool allows %d", connections, stat.MaxConns)
	}
}

// 6 creates of a free network at once, half top-level and half derived from
// one of its clients: 1 is created, and the other 5 get the free cap's
// refusal and write nothing. Each counted once the create ahead of it had
// ended, the first 0 and every later one 1. A create at the cap after them,
// top-level or derived, gets the same refusal as before the lock. The lock is
// the network's own: another network creates a proxy while these are held.
// Before the lock, all 6 counted 0 while the others were held between their
// count and their insert, and all 6 were created.
func TestAuthNetworkClientConcurrentFreeProxyCreatesHoldTheCapOfOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		networkId, userSession := testProxyLimitNetwork(ctx)
		connect.AssertEqual(t, IsProFresh(ctx, &networkId), false)
		device := testAuthDeviceClient(t, userSession)
		connect.AssertEqual(t, device.Error == nil, true)
		otherNetworkId, otherSession := testProxyLimitNetwork(ctx)
		clientRows := testNetworkClientRowCount(ctx, networkId)

		const creates = 6
		testRequireProxyCreatePool(t, creates+2)
		gate := newTestProxyCreateGate(ctx, networkId, nil)
		defer Testing_SetProxyClientLimitCountedHook(gate.counted)()
		defer gate.open()
		dones := []<-chan testProxyCreateOutcome{}
		for i := range creates {
			var sourceClientId *server.Id
			if i%2 == 1 {
				sourceClientId = device.ClientId
			}
			dones = append(dones, testStartProxyCreate(ctx, userSession, sourceClientId))
		}
		heldErr := gate.waitHeld(creates)
		var other testProxyCreateOutcome
		if heldErr == nil {
			other = testAwaitProxyCreates(ctx, testStartProxyCreate(ctx, otherSession, nil))[0]
		}
		gate.open()
		outcomes := testAwaitProxyCreates(ctx, dones...)
		if heldErr != nil {
			t.Fatal(heldErr)
		}

		if other.err != nil || other.result.Error != nil {
			t.Fatalf("another network's create while this network's creates were held: %v %+v", other.err, other.result)
		}
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, otherNetworkId), 1)

		created, refused := testCreatedProxies(t, outcomes, testFreeProxyCapRefusal)
		active := testNetworkActiveProxyCount(ctx, networkId)
		counts := gate.countsSoFar()
		if len(created) != 1 || active != 1 {
			t.Fatalf("%d creates at once were %d created, %d active, under the free cap of 1; they counted %v: each counted while the others were between their count and their insert", creates, len(created), active, counts)
		}
		connect.AssertEqual(t, refused, creates-1)
		connect.AssertEqual(t, counts, []int{0, 1, 1, 1, 1, 1})
		// the refused creates wrote no client
		connect.AssertEqual(t, testNetworkClientRowCount(ctx, networkId), clientRows+1)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testFreeProxyCapRefusal)
		testAssertProxyCapRefusal(t, testAuthDerivedClient(t, userSession, *device.ClientId, true), testFreeProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
	})
}

// A Pro network 2 below its cap of 20 gets 6 creates at once: 2 are created,
// so it holds 20 and never more, and the other 4 get the Pro cap's refusal,
// with no upgrade offered. A create at the cap after them gets the same
// refusal as before the lock. The network starts near its cap so that the
// creates the cap admits, which hold the lock one after another for a whole
// create each, stay few: every wait is bounded by the lock timeout. Before the
// lock, all 6 counted 18 and were created, 24 in all.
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
		clientRows := testNetworkClientRowCount(ctx, networkId)

		const creates = 6
		testRequireProxyCreatePool(t, creates+1)
		gate := newTestProxyCreateGate(ctx, networkId, nil)
		defer Testing_SetProxyClientLimitCountedHook(gate.counted)()
		defer gate.open()
		dones := []<-chan testProxyCreateOutcome{}
		for range creates {
			dones = append(dones, testStartProxyCreate(ctx, userSession, nil))
		}
		heldErr := gate.waitHeld(creates)
		gate.open()
		outcomes := testAwaitProxyCreates(ctx, dones...)
		if heldErr != nil {
			t.Fatal(heldErr)
		}

		created, refused := testCreatedProxies(t, outcomes, testProProxyCapRefusal)
		active := testNetworkActiveProxyCount(ctx, networkId)
		counts := gate.countsSoFar()
		if len(created) != 2 || active != 20 {
			t.Fatalf("%d creates at once with 18 held were %d created, %d active, under the Pro cap of 20; they counted %v: each counted while the others were between their count and their insert", creates, len(created), active, counts)
		}
		connect.AssertEqual(t, refused, creates-2)
		connect.AssertEqual(t, counts, []int{18, 19, 20, 20, 20, 20})
		connect.AssertEqual(t, testNetworkClientRowCount(ctx, networkId), clientRows+2)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testProProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 20)
	})
}

// A create that fails between its count and its insert rolls back, and the cap
// lock ends with its transaction: the create waiting behind it then counts the
// network without the failed create's proxy, and is created rather than
// refused. A create at the cap after them gets the free cap's refusal. Before
// the lock, the second create counted while the first was still between its
// count and its insert.
func TestAuthNetworkClientProxyCreateFailingAfterItsCountLeavesTheCapToTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		networkId, userSession := testProxyLimitNetwork(ctx)
		clientRows := testNetworkClientRowCount(ctx, networkId)

		testRequireProxyCreatePool(t, 3)
		failure := errors.New("synthetic failure between the count and the insert")
		gate := newTestProxyCreateGate(ctx, networkId, failure)
		defer Testing_SetProxyClientLimitCountedHook(gate.counted)()
		defer gate.open()
		firstDone := testStartProxyCreate(ctx, userSession, nil)
		heldErr := gate.waitHeld(1)
		var secondDone <-chan testProxyCreateOutcome
		if heldErr == nil {
			secondDone = testStartProxyCreate(ctx, userSession, nil)
			heldErr = gate.waitHeld(2)
		}
		gate.open()
		first := testAwaitProxyCreates(ctx, firstDone)[0]
		var second testProxyCreateOutcome
		if secondDone != nil {
			second = testAwaitProxyCreates(ctx, secondDone)[0]
		}
		if heldErr != nil {
			t.Fatal(heldErr)
		}

		if !errors.Is(first.err, failure) {
			t.Fatalf("the first create: %v %+v; want the synthetic failure", first.err, first.result)
		}
		if events := gate.eventsSoFar(); !slices.Equal(events, []string{"counted 0", "failed", "counted 0"}) {
			t.Fatalf("the creates went %v; want the second to count only once the first had failed", events)
		}
		connect.AssertEqual(t, second.err, nil)
		if second.result.Error != nil {
			t.Fatalf("the second create was refused %+v; want it created", *second.result.Error)
		}
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
		// the failed create wrote nothing
		connect.AssertEqual(t, testNetworkClientRowCount(ctx, networkId), clientRows+1)

		testAssertProxyCapRefusal(t, testAuthProxyClient(t, userSession), testFreeProxyCapRefusal)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
	})
}
