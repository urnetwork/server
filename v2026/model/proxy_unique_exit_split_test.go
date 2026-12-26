package model

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The sweep split in two, a health pass and a held lane
// (HOSTED-PROXY-UNIQUE-EXIT.md §13.3), pinned. One walk used to do both. On
// Main on 2026-12-04 about 23,200 held auto proxies, none with a unique exit
// to take, were searched for again at every pass, about 90 ms a search, so a
// pass took 31 to 41 minutes. An exit that failed waited that long to be
// reached, and an offline exit, which needs two visits the grace apart, about
// an hour to be moved. Here 30 held proxies whose searches cost a minute each
// stand ahead of the exits under test in the walk: the same half hour a pass.
// These tests use only what the single walk had, so they fail on it.

// Each network's providers, for a candidate source that answers each network
// from its own, and the draws made for each network. Safe for concurrent use.
type testNetworkExitPool struct {
	stateLock sync.Mutex
	providers map[server.Id][]*testExitProvider
	draws     map[server.Id]int
	// a draw for blockNetworkId closes blockEntered once and waits for
	// blockRelease
	blockNetworkId *server.Id
	blockEntered   chan struct{}
	blockRelease   chan struct{}
	blockOnce      *sync.Once
}

func newTestNetworkExitPool() *testNetworkExitPool {
	return &testNetworkExitPool{
		providers: map[server.Id][]*testExitProvider{},
		draws:     map[server.Id]int{},
	}
}

func (self *testNetworkExitPool) set(networkId server.Id, providers []*testExitProvider) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.providers[networkId] = providers
}

func (self *testNetworkExitPool) drawsOf(networkId server.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.draws[networkId]
}

// block makes the next draw for networkId close entered and wait for release.
func (self *testNetworkExitPool) block(networkId server.Id, entered chan struct{}, release chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.blockNetworkId = &networkId
	self.blockEntered = entered
	self.blockRelease = release
	self.blockOnce = &sync.Once{}
}

// the time the sweep's clock reads now
func (self *testSweepClock) current() time.Time {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.now
}

// testInstallNetworkDraws makes clock the sweep's clock, and installs a
// candidate source that moves it by its draw cost per draw, counts the draws
// by network, and answers each network from its own providers in their
// order, honoring the exclusions, as testExitSource does. Returns the restore.
func testInstallNetworkDraws(clock *testSweepClock, pool *testNetworkExitPool) func() {
	restoreClock := Testing_SetUniqueExitSweepClock(clock.current)
	restoreSource := Testing_SetUniqueExitCandidateSource(func(clientSession *session.ClientSession, specs []*ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*FindProvidersProvider, error) {
		var networkId server.Id
		if clientSession != nil && clientSession.ByJwt != nil {
			networkId = clientSession.ByJwt.NetworkId
		}
		func() {
			clock.mutex.Lock()
			defer clock.mutex.Unlock()
			clock.now = clock.now.Add(clock.drawCost)
			clock.draws += 1
		}()
		var providers []*testExitProvider
		var entered chan struct{}
		var release chan struct{}
		var once *sync.Once
		func() {
			pool.stateLock.Lock()
			defer pool.stateLock.Unlock()
			pool.draws[networkId] += 1
			providers = pool.providers[networkId]
			if pool.blockNetworkId != nil && *pool.blockNetworkId == networkId {
				entered, release, once = pool.blockEntered, pool.blockRelease, pool.blockOnce
				pool.blockNetworkId = nil
			}
		}()
		if once != nil {
			once.Do(func() {
				close(entered)
			})
			select {
			case <-release:
			case <-time.After(time.Minute):
				return nil, fmt.Errorf("the blocked draw was never released")
			}
		}
		return testExitSource(func() []*testExitProvider { return providers })(clientSession, specs, excludeClientIds, count, exitClass)
	})
	return func() {
		restoreSource()
		restoreClock()
	}
}

// testHeldProxiesAhead creates count auto proxies in a network of their own,
// each on its own provider, and holds them all for no supply at heldAt: their
// providers get a bad verdict and the network's pool empties. They are created
// first, so they come first in the walk, as the oldest held proxies did on
// Main. Each one's wait is over 5 minutes after heldAt.
func testHeldProxiesAhead(t testing.TB, ctx context.Context, pool *testNetworkExitPool, signals *testExitSignals, count int, heldAt time.Time) (networkId server.Id, userSession *session.ClientSession, proxyIds []server.Id) {
	// more held proxies than new Pro's cap of 20 (Pro (Founder), merged after
	// this test): the cap is lifted while they are made
	proLimit := proProxyClientLimit
	proProxyClientLimit = 0
	defer func() { proProxyClientLimit = proLimit }()
	networkId, userSession = testUniqueExitProNetwork(ctx)
	addresses := []string{}
	for i := range count {
		addresses = append(addresses, fmt.Sprintf("203.0.113.%d", i+1))
	}
	providers := testExitProviders(ctx, addresses, 2)
	pool.set(networkId, providers)
	for range count {
		created := testAuthUniqueExitProxy(t, userSession, "")
		if created.Error != nil {
			t.Fatalf("create a held proxy: %s", created.Error.Message)
		}
		proxyIds = append(proxyIds, *created.ClientId)
	}
	excluded := map[server.Id]bool{}
	for _, provider := range providers {
		excluded[provider.clientId] = true
	}
	signals.set(nil, excluded)
	pool.set(networkId, nil)
	held := SweepProxyExits(ctx, heldAt, DefaultUniqueExitSettings(), nil)
	connect.AssertEqual(t, held.HeldCount, count)
	for _, proxyId := range proxyIds {
		connect.AssertEqual(t, testProxyExitState(ctx, proxyId), ProxyExitStateNoSupply)
	}
	return
}

// testRunHealthPasses runs the health pass as its task does, from start until
// done holds or until: each run starts SweepInterval after the last one ended,
// by the sweep clock, and resumes from the last one's cursor. It returns the
// start of the run after which done held (zero if none did) and the runs it
// made.
func testRunHealthPasses(ctx context.Context, clock *testSweepClock, settings *UniqueExitSettings, start time.Time, until time.Time, done func() bool) (doneAt time.Time, runs int) {
	runAt := start
	var cursor *ProxyExitSweepCursor
	for runAt.Before(until) {
		before := clock.current()
		sweep := SweepProxyExits(ctx, runAt, settings, cursor)
		runs += 1
		if done() {
			return runAt, runs
		}
		cursor = sweep.Next
		runAt = runAt.Add(clock.current().Sub(before)).Add(settings.SweepInterval)
	}
	return time.Time{}, runs
}

// The cause, pinned: an auto exit whose provider goes offline is marked at
// the first health pass and moved at the first pass the 120 s grace later,
// about two minutes in all, whatever stands ahead of it. With one walk the
// held proxies' searches came first: the exit was marked half an hour later,
// and moved half an hour after that.
func TestSweepProxyExitsMovesAnOfflineAutoExitWithinMinutesBehindHeldProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		signals := newTestExitSignals()
		defer signals.install()()
		clock := newTestSweepClock()
		pool := newTestNetworkExitPool()
		defer testInstallNetworkDraws(clock, pool)()
		settings := DefaultUniqueExitSettings()

		heldAt := server.NowUtc()
		heldNetworkId, _, heldProxyIds := testHeldProxiesAhead(t, ctx, pool, signals, 30, heldAt)

		networkId, userSession := testUniqueExitProNetwork(ctx)
		pool.set(networkId, testExitProviders(ctx, []string{"198.51.100.10", "198.51.100.11"}, 2))
		target := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		first := loadLiveProxyExitAssignment(ctx, target)

		// six minutes on every held proxy's wait is over, and the target's
		// provider goes offline; each search now costs a minute
		t0 := heldAt.Add(6 * time.Minute)
		signals.set(map[server.Id]bool{first.ProviderClientId: true}, nil)
		clock.setDrawCost(time.Minute)
		heldDrawsBefore := pool.drawsOf(heldNetworkId)

		movedAt, runs := testRunHealthPasses(ctx, clock, settings, t0, t0.Add(10*time.Minute), func() bool {
			return loadLiveProxyExitAssignment(ctx, target).AssignmentId != first.AssignmentId
		})
		if movedAt.IsZero() {
			t.Fatalf(
				"the offline exit was not moved in 10 minutes of health passes (%d runs): they searched for held proxies %d times",
				runs,
				pool.drawsOf(heldNetworkId)-heldDrawsBefore,
			)
		}
		// marked at the first pass, held to the grace, moved at the first pass
		// after it
		if movedAt.Before(t0.Add(settings.ReplacementGrace)) || t0.Add(settings.ReplacementGrace+settings.SweepInterval).Before(movedAt) {
			t.Fatalf("moved by the pass at t0+%s, want the first pass at or after the grace, %s", movedAt.Sub(t0), settings.ReplacementGrace)
		}
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, target).ProviderClientId != first.ProviderClientId, true)
		// the health passes made no search for a held proxy, and left them held
		connect.AssertEqual(t, pool.drawsOf(heldNetworkId)-heldDrawsBefore, 0)
		for _, proxyId := range heldProxyIds {
			connect.AssertEqual(t, testProxyExitState(ctx, proxyId), ProxyExitStateNoSupply)
		}
	})
}

// A bad verdict, a collision a confirm saw, and a locked exit that stops being
// residential are acted on at the next health pass, with the held proxies'
// searches ahead of them: an auto proxy moves (each in its own network, so the
// network's cap of a tenth an hour, at least one, allows it), and a strict
// proxy is held at once, never moved. With one walk the first run spent its
// 8 minutes on the held proxies and reached none of them.
func TestSweepProxyExitsActsOnAVerdictACollisionOrALostClassAtTheNextHealthPass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		signals := newTestExitSignals()
		defer signals.install()()
		clock := newTestSweepClock()
		pool := newTestNetworkExitPool()
		defer testInstallNetworkDraws(clock, pool)()
		settings := DefaultUniqueExitSettings()

		heldAt := server.NowUtc()
		heldNetworkId, _, _ := testHeldProxiesAhead(t, ctx, pool, signals, 30, heldAt)

		allProviders := []*testExitProvider{}
		residential := func(addresses ...string) []*testExitProvider {
			entries := []testClassedProvider{}
			for _, address := range addresses {
				entries = append(entries, testClassedProvider{address: address, egressClass: ProviderEgressClassResidential})
			}
			providers := testClassedExitProviders(ctx, entries)
			allProviders = append(allProviders, providers...)
			return providers
		}
		create := func(userSession *session.ClientSession, proxyConfig *ProxyConfig) server.Id {
			created := testAuthConfiguredProxy(t, userSession, proxyConfig)
			if created.Error != nil {
				t.Fatalf("create: %s", created.Error.Message)
			}
			return *created.ClientId
		}

		verdictNetworkId, verdictSession := testUniqueExitProNetwork(ctx)
		pool.set(verdictNetworkId, residential("198.51.100.20", "198.51.100.21"))
		autoVerdict := create(verdictSession, &ProxyConfig{UniqueExit: true})

		collisionNetworkId, collisionSession := testUniqueExitProNetwork(ctx)
		pool.set(collisionNetworkId, residential("198.51.100.30", "198.51.100.31", "198.51.100.32"))
		autoCollision := create(collisionSession, &ProxyConfig{UniqueExit: true})
		keyOwner := create(collisionSession, &ProxyConfig{UniqueExit: true})

		lockedNetworkId, lockedSession := testUniqueExitProNetwork(ctx)
		pool.set(lockedNetworkId, residential("198.51.100.40", "198.51.100.41"))
		autoLocked := create(lockedSession, &ProxyConfig{UniqueExit: true, ExitClass: ExitClassResidential})

		strictNetworkId, strictSession := testUniqueExitProNetwork(ctx)
		pool.set(strictNetworkId, residential("198.51.100.50", "198.51.100.51", "198.51.100.52"))
		strictVerdict := create(strictSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict})
		strictLocked := create(strictSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict, ExitClass: ExitClassResidential})

		firsts := map[server.Id]*proxyExitAssignment{}
		for _, proxyId := range []server.Id{autoVerdict, autoCollision, keyOwner, autoLocked, strictVerdict, strictLocked} {
			firsts[proxyId] = loadLiveProxyExitAssignment(ctx, proxyId)
		}
		providerOf := func(proxyId server.Id) *testExitProvider {
			for _, provider := range allProviders {
				if provider.clientId == firsts[proxyId].ProviderClientId {
					return provider
				}
			}
			t.Fatalf("no provider for proxy %s", proxyId)
			return nil
		}

		// six minutes on every held proxy's wait is over. Two providers get a
		// bad verdict; a confirm sees the collision proxy's exit answer from the
		// key owner's address; two locked exits' next probes classify their
		// addresses as hosting. Each search now costs a minute
		t0 := heldAt.Add(6 * time.Minute)
		signals.set(nil, map[server.Id]bool{
			firsts[autoVerdict].ProviderClientId:   true,
			firsts[strictVerdict].ProviderClientId: true,
		})
		connect.AssertEqual(
			t,
			ConfirmProxyExit(ctx, autoCollision, firsts[autoCollision].AssignmentId, firsts[keyOwner].EgressKey, t0),
			ProxyExitConfirmChangedCollision,
		)
		for _, proxyId := range []server.Id{autoLocked, strictLocked} {
			provider := providerOf(proxyId)
			SetProviderEgressKeyAndClass(ctx, provider.clientId, provider.ip, ProviderEgressClassExcluded, 1_764_000_000, t0)
		}
		clock.setDrawCost(time.Minute)
		heldDrawsBefore := pool.drawsOf(heldNetworkId)

		SweepProxyExits(ctx, t0, settings, nil)

		for _, proxyId := range []server.Id{autoVerdict, autoCollision, autoLocked} {
			live := loadLiveProxyExitAssignment(ctx, proxyId)
			if live == nil || live.ProviderClientId == firsts[proxyId].ProviderClientId {
				t.Fatalf("auto proxy %s was not moved at the next health pass", proxyId)
			}
			connect.AssertEqual(t, testProxyExitState(ctx, proxyId), ProxyExitStateAssigned)
		}
		lockedNext := loadLiveProxyExitAssignment(ctx, autoLocked)
		admitted, err := ResidentialExitClientIds(ctx, []server.Id{lockedNext.ProviderClientId}, t0)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, admitted[lockedNext.ProviderClientId], true)

		// a strict proxy is held at once, on the exit it was pinned to
		for proxyId, reason := range map[server.Id]string{
			strictVerdict: ProxyExitReasonVerdict,
			strictLocked:  ProxyExitReasonExitClass,
		} {
			exit := GetProxyExits(ctx, []server.Id{proxyId})[proxyId]
			live := loadLiveProxyExitAssignment(ctx, proxyId)
			if exit.State != ProxyExitStateReplacing || exit.StateReason != reason || live.AssignmentId != firsts[proxyId].AssignmentId {
				t.Fatalf("strict proxy %s reads %s %q on assignment %s, want held for %s on %s", proxyId, exit.State, exit.StateReason, live.AssignmentId, reason, firsts[proxyId].AssignmentId)
			}
		}
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, keyOwner).AssignmentId, firsts[keyOwner].AssignmentId)
		connect.AssertEqual(t, pool.drawsOf(heldNetworkId)-heldDrawsBefore, 0)
	})
}

// The health pass makes no search for a held proxy, even one whose wait is
// over and for which supply has appeared: that is the held lane's
// (RetryHeldProxyExits). It still moves an active exit that failed. With one
// walk the same pass searched for both, so the two tasks would both act on a
// held proxy.
func TestSweepProxyExitsLeavesHeldExitsToTheHeldLane(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		signals := newTestExitSignals()
		defer signals.install()()
		clock := newTestSweepClock()
		pool := newTestNetworkExitPool()
		defer testInstallNetworkDraws(clock, pool)()
		settings := DefaultUniqueExitSettings()

		heldAt := server.NowUtc()
		heldNetworkId, _, heldProxyIds := testHeldProxiesAhead(t, ctx, pool, signals, 1, heldAt)
		held := heldProxyIds[0]
		heldFirst := loadLiveProxyExitAssignment(ctx, held)

		activeNetworkId, activeSession := testUniqueExitProNetwork(ctx)
		pool.set(activeNetworkId, testExitProviders(ctx, []string{"198.51.100.70", "198.51.100.71"}, 2))
		active := *testAuthUniqueExitProxy(t, activeSession, "").ClientId
		activeFirst := loadLiveProxyExitAssignment(ctx, active)

		// past the held proxy's wait, with supply for it again, the active
		// proxy's provider gets a bad verdict
		pool.set(heldNetworkId, testExitProviders(ctx, []string{"198.51.100.60"}, 2))
		signals.set(nil, map[server.Id]bool{
			heldFirst.ProviderClientId:   true,
			activeFirst.ProviderClientId: true,
		})
		t0 := heldAt.Add(6 * time.Minute)
		heldDrawsBefore := pool.drawsOf(heldNetworkId)

		sweep := SweepProxyExits(ctx, t0, settings, nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 1)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, active).ProviderClientId != activeFirst.ProviderClientId, true)
		heldNow := loadLiveProxyExitAssignment(ctx, held)
		connect.AssertEqual(t, heldNow.AssignmentId, heldFirst.AssignmentId)
		connect.AssertEqual(t, heldNow.State, proxyExitAssignmentReplacing)
		connect.AssertEqual(t, pool.drawsOf(heldNetworkId)-heldDrawsBefore, 0)
	})
}
