package model

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// Pure

// What a probe has to show before a held exit goes back to its proxy.
func TestProxyExitProbeReturnsOnlyAnExitProbedSinceItFailed(t *testing.T) {
	failedAt := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	pinned, other := []byte{1}, []byte{2}
	assignment := func(reason string) *proxyExitAssignment {
		return &proxyExitAssignment{EgressKey: pinned, CountryCode: "de", FailingSince: &failedAt, FailingReason: reason}
	}
	cases := []struct {
		name       string
		assignment *proxyExitAssignment
		probe      *proxyExitProbe
		want       bool
	}{
		{"same address, probed since", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{pinned}, countryCode: "de", observedAt: failedAt.Add(time.Second)}, true},
		{"same address under a cutover's other key", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{other, pinned}, countryCode: "fr", observedAt: failedAt.Add(time.Second)}, true},
		{"probed before it failed", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{pinned}, countryCode: "de", observedAt: failedAt.Add(-time.Second)}, false},
		{"probed as it failed", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{pinned}, countryCode: "de", observedAt: failedAt}, false},
		{"new address, same country", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{other}, countryCode: "de", observedAt: failedAt.Add(time.Second)}, true},
		{"new address, another country", assignment(ProxyExitReasonOffline), &proxyExitProbe{keys: [][]byte{other}, countryCode: "fr", observedAt: failedAt.Add(time.Second)}, false},
		{"its device could not reach it", assignment(ProxyExitReasonUnreachable), &proxyExitProbe{keys: [][]byte{pinned}, countryCode: "de", observedAt: failedAt.Add(time.Second)}, false},
		{"no failure time", &proxyExitAssignment{EgressKey: pinned, CountryCode: "de"}, &proxyExitProbe{keys: [][]byte{pinned}, countryCode: "de", observedAt: failedAt}, false},
	}
	for _, c := range cases {
		if got := c.probe.returns(c.assignment); got != c.want {
			t.Errorf("%s: returns %t, want %t", c.name, got, c.want)
		}
	}
}

// The refusals' country label: a known country's code, or other. Nothing else
// can become a label value.
func TestUniqueExitCountryLabelIsAKnownCodeOrOther(t *testing.T) {
	known := map[string]server.Id{"de": server.NewId(), "us": server.NewId(), "": server.NewId(), "xyz": server.NewId()}
	cases := []struct {
		countryCodes []string
		want         string
	}{
		{[]string{"de"}, "de"},
		{[]string{" US "}, "us"},
		{[]string{"us", "us"}, "us"},
		{[]string{"us", "de"}, "other"},
		{[]string{"us", ""}, "other"},
		{[]string{"zz"}, "other"},
		{[]string{"xyz"}, "other"},
		{[]string{""}, "other"},
		{nil, "other"},
	}
	for _, c := range cases {
		if got := uniqueExitCountryLabel(c.countryCodes, known); got != c.want {
			t.Errorf("%q: label %q, want %q", c.countryCodes, got, c.want)
		}
	}
}

// The rate's refusal says when to try again: at the start of the next minute,
// when the count starts again.
func TestProxyClientCreateRateRefusalSaysWhenToTryAgain(t *testing.T) {
	cases := []struct {
		second int64
		want   int
	}{
		{0, 60}, {1, 59}, {59, 1}, {60, 60},
	}
	for _, c := range cases {
		now := time.Unix(1_762_380_000+c.second, 999_999_999)
		refusal := proxyClientCreateRateRefusal(true, now)
		if refusal.RetryAfterSeconds != c.want {
			t.Errorf("second %d: retry after %d, want %d", c.second, refusal.RetryAfterSeconds, c.want)
		}
		if next := now.Add(time.Duration(refusal.RetryAfterSeconds) * time.Second); proxyClientCreateBlock(next) != proxyClientCreateBlock(now)+1 {
			t.Errorf("second %d: a create %d seconds later is not in the next minute", c.second, refusal.RetryAfterSeconds)
		}
		connect.AssertEqual(t, refusal.ClientLimitExceeded, true)
		connect.AssertEqual(t, refusal.UpgradeRequired, false)
	}
}

// Database

// testOpenTx runs use in a transaction that stays open, holding what use wrote
// and locked, until the returned commit is called.
func testOpenTx(t testing.TB, ctx context.Context, use func(tx server.PgTx)) (commit func()) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan any, 1)
	go func() {
		done <- server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				use(tx)
				close(entered)
				<-release
			}, server.OptNoRetry(), server.TxReadCommitted)
		})
	}()
	select {
	case <-entered:
	case r := <-done:
		t.Fatalf("the open transaction failed: %v", r)
	case <-time.After(time.Minute):
		t.Fatal("the open transaction never started")
	}
	return sync.OnceFunc(func() {
		close(release)
		if r := <-done; r != nil {
			t.Errorf("the open transaction did not commit: %v", r)
		}
	})
}

// No two live exits of a network share an address while a held exit goes back
// to its proxy, whichever comes first. A second provider has the held exit's
// address. Another proxy of the network takes the address through it, and the
// return happens, with either one's transaction open while the other runs, and
// again after it commits. One of the two is live each time, never both.
func TestHeldExitReturnAndAnotherProxysExitNeverShareAnAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()
		pool := testExitProviders(ctx, []string{"192.0.2.230", "192.0.2.230", "192.0.2.231", "192.0.2.231"}, 2)
		assertOneLive := func(held *testHeldExit) {
			t.Helper()
			connect.AssertEqual(t, len(testLiveExitKeys(ctx, held.networkId)), 1)
		}
		back := func(held *testHeldExit) {
			signals.set(nil, nil)
			SetProviderEgressKey(ctx, held.provider.clientId, held.provider.ip, held.now.Add(time.Second))
		}

		// the other proxy first
		held := newTestHeldExit(t, ctx, &providers, pool[0], signals)
		back(held)
		key := UniqueExitEgressKey(pool[0].ip)
		var taken *proxyExitAssignment
		commit := testOpenTx(t, ctx, func(tx server.PgTx) {
			taken = insertProxyExitAssignmentInTx(ctx, tx, held.networkId, server.NewId(), []*uniqueExitCandidate{
				{ProviderClientId: pool[1].clientId, EgressKey: key, CountryCode: "us"},
			}, settings, held.now)
		})
		defer commit()
		connect.AssertEqual(t, taken != nil, true)
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, held.now.Add(2*time.Second), settings, nil).ReturnedCount, 0)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, held.proxy, held.held.AssignmentId, key, held.now.Add(3*time.Second)), ProxyExitConfirmStale)
		held.assertHeld(t, ctx)
		commit()
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, held.now.Add(4*time.Second), settings, nil).ReturnedCount, 0)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, held.proxy, held.held.AssignmentId, key, held.now.Add(5*time.Second)), ProxyExitConfirmStale)
		held.assertHeld(t, ctx)
		assertOneLive(held)
		// the other proxy gives the address up
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, releaseProxyExitAssignmentInTx(ctx, tx, taken, ProxyExitReasonProxyRemoved, held.now), true)
		})
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, held.now.Add(6*time.Second), settings, nil).ReturnedCount, 1)
		held.assertReturned(t, ctx, key)
		assertOneLive(held)

		// the return first
		held = newTestHeldExit(t, ctx, &providers, pool[2], signals)
		back(held)
		key = UniqueExitEgressKey(pool[2].ip)
		other := func() *proxyExitAssignment {
			var assignment *proxyExitAssignment
			server.Tx(ctx, func(tx server.PgTx) {
				assignment = insertProxyExitAssignmentInTx(ctx, tx, held.networkId, server.NewId(), []*uniqueExitCandidate{
					{ProviderClientId: pool[3].clientId, EgressKey: key, CountryCode: "us"},
				}, settings, held.now)
			})
			return assignment
		}
		returned := false
		commit = testOpenTx(t, ctx, func(tx server.PgTx) {
			live := loadLiveProxyExitAssignmentInTx(ctx, tx, held.proxy)
			returned = reactivateHeldProxyExitInTx(ctx, tx, live, [][]byte{key}, true, held.now.Add(time.Second))
		})
		defer commit()
		connect.AssertEqual(t, returned, true)
		connect.AssertEqual(t, other() == nil, true)
		commit()
		connect.AssertEqual(t, other() == nil, true)
		held.assertReturned(t, ctx, key)
		assertOneLive(held)
	})
}

// Two held exits of one network whose providers come back on one address, as
// two homes behind one carrier address do: one proxy gets its exit back, and
// the other stays held.
func TestTwoHeldExitsBackOnOneAddressReturnOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()
		// two held proxies are over a small network's hourly budget otherwise
		settings.MaxNetworkReplacementFractionPerHour = 1
		providers = testExitProviders(ctx, []string{"192.0.2.240", "192.0.2.241"}, 2)
		networkId, userSession := testUniqueExitProNetwork(ctx)
		proxies := []server.Id{}
		offline := map[server.Id]bool{}
		for range 2 {
			proxy := *testAuthUniqueExitProxy(t, userSession, UniqueExitReplaceAuto).ClientId
			proxies = append(proxies, proxy)
			offline[loadLiveProxyExitAssignment(ctx, proxy).ProviderClientId] = true
		}
		connect.AssertEqual(t, len(offline), 2)
		signals.set(offline, nil)
		now := server.NowUtc()
		SweepProxyExits(ctx, now, settings, nil)
		now = now.Add(settings.ReplacementGrace)
		connect.AssertEqual(t, SweepProxyExits(ctx, now, settings, nil).HeldCount, 2)

		signals.set(nil, nil)
		shared := netip.MustParseAddr("198.51.100.240")
		for _, provider := range providers {
			SetProviderEgressKey(ctx, provider.clientId, shared, now.Add(time.Second))
		}
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, now.Add(2*time.Second), settings, nil).ReturnedCount, 1)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, networkId)), 1)
		states := map[string]int{}
		for _, proxy := range proxies {
			// neither device had confirmed its exit, so the one back waits for
			// its first confirm
			states[loadLiveProxyExitAssignment(ctx, proxy).State] += 1
		}
		connect.AssertEqual(t, states, map[string]int{proxyExitAssignmentPending: 1, proxyExitAssignmentReplacing: 1})
	})
}

// A held exit stays held while what it was held for stands, and where its
// return would break a rule every exit keeps: the provider is offline, has a
// bad verdict, was last probed before the exit failed, is back in another
// country, or serves three other proxies by now. A manual proxy's hold ends
// only with a rotate, and an idle proxy's exit is left for parking.
func TestRetryHeldProxyExitsKeepsAHoldThatHasNotEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()

		cases := []struct {
			name    string
			address string
			// changes the world after the provider is back and probed, and
			// returns what undoes it
			change func(held *testHeldExit) (undo func())
		}{
			{"offline", "192.0.2.101", func(held *testHeldExit) func() {
				signals.set(map[server.Id]bool{held.provider.clientId: true}, nil)
				return func() { signals.set(nil, nil) }
			}},
			{"verdict", "192.0.2.102", func(held *testHeldExit) func() {
				signals.set(nil, map[server.Id]bool{held.provider.clientId: true})
				return func() { signals.set(nil, nil) }
			}},
			{"full", "192.0.2.103", func(held *testHeldExit) func() {
				pins := []*proxyExitAssignment{}
				for range settings.PinsPerProvider {
					server.Tx(ctx, func(tx server.PgTx) {
						pins = append(pins, insertProxyExitAssignmentInTx(ctx, tx, server.NewId(), server.NewId(), []*uniqueExitCandidate{
							{ProviderClientId: held.provider.clientId, EgressKey: held.held.EgressKey, CountryCode: "us"},
						}, settings, held.now))
					})
				}
				return func() {
					server.Tx(ctx, func(tx server.PgTx) {
						connect.AssertEqual(t, releaseProxyExitAssignmentInTx(ctx, tx, pins[0], ProxyExitReasonProxyRemoved, held.now), true)
					})
				}
			}},
			{"manual", "192.0.2.104", func(held *testHeldExit) func() {
				setMode := func(mode string) {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_unique_exit SET replace_mode = $2 WHERE proxy_client_id = $1`, held.proxy, mode))
					})
				}
				setMode(UniqueExitReplaceManual)
				return func() { setMode(UniqueExitReplaceAuto) }
			}},
			{"idle", "192.0.2.105", func(held *testHeldExit) func() {
				testSetProxyUse(ctx, held.proxy, held.now.Add(-settings.IdleParkAfter-time.Hour), nil)
				return func() { testSetProxyUse(ctx, held.proxy, held.now, nil) }
			}},
		}
		for _, c := range cases {
			provider := testExitProviders(ctx, []string{c.address}, 2)[0]
			held := newTestHeldExit(t, ctx, &providers, provider, signals)
			signals.set(nil, nil)
			if got := RetryHeldProxyExits(ctx, held.now.Add(time.Second), settings, nil).ReturnedCount; got != 0 {
				t.Fatalf("%s: returned on a probe from before the exit failed", c.name)
			}
			SetProviderEgressKey(ctx, provider.clientId, provider.ip, held.now.Add(2*time.Second))
			undo := c.change(held)
			if got := RetryHeldProxyExits(ctx, held.now.Add(3*time.Second), settings, nil).ReturnedCount; got != 0 {
				t.Fatalf("%s: the exit went back to its proxy", c.name)
			}
			held.assertHeld(t, ctx)
			undo()
			before := testutil.ToFloat64(proxyUniqueExitAllocations.WithLabelValues("returned", ""))
			if got := RetryHeldProxyExits(ctx, held.now.Add(4*time.Second), settings, nil).ReturnedCount; got != 1 {
				t.Fatalf("%s: the exit did not go back once the reason was gone", c.name)
			}
			held.assertReturned(t, ctx, held.held.EgressKey)
			connect.AssertEqual(t, testutil.ToFloat64(proxyUniqueExitAllocations.WithLabelValues("returned", ""))-before, float64(1))
		}
	})
}
