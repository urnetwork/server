package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A strict proxy on its confirmed exit, and the checks its device would make:
// each sees the address the exit was pinned to, unless a test says otherwise.
type testStrictExit struct {
	proxy      server.Id
	provider   server.Id
	assignment server.Id
	key        []byte
	now        time.Time
}

func newTestStrictExit(t testing.TB, ctx context.Context, providers []*testExitProvider, exitClass string) *testStrictExit {
	_, userSession := testUniqueExitProNetwork(ctx)
	created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{
		UniqueExit:        true,
		UniqueExitReplace: UniqueExitReplaceStrict,
		ExitClass:         exitClass,
	})
	if created.Error != nil {
		t.Fatalf("create: %s", created.Error.Message)
	}
	live := loadLiveProxyExitAssignment(ctx, *created.ClientId)
	strict := &testStrictExit{
		proxy:      *created.ClientId,
		provider:   live.ProviderClientId,
		assignment: live.AssignmentId,
		now:        server.NowUtc(),
	}
	for _, provider := range providers {
		if provider.clientId == live.ProviderClientId {
			strict.key = UniqueExitEgressKey(provider.ip)
		}
	}
	connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
	strict.assertAssigned(t, ctx)
	return strict
}

// check is one check of the device, 15 s after whatever came before it, that
// saw the pinned address.
func (self *testStrictExit) check(ctx context.Context) string {
	self.now = self.now.Add(15 * time.Second)
	return ConfirmProxyExit(ctx, self.proxy, self.assignment, self.key, self.now)
}

// sweep is one pass of the sweep, after the replacement grace.
func (self *testStrictExit) sweep(ctx context.Context) *ProxyExitSweepResult {
	settings := DefaultUniqueExitSettings()
	self.now = self.now.Add(settings.ReplacementGrace + time.Second)
	return SweepProxyExits(ctx, self.now, settings, nil)
}

func (self *testStrictExit) assertAssigned(t testing.TB, ctx context.Context) {
	t.Helper()
	exit := GetProxyExits(ctx, []server.Id{self.proxy})[self.proxy]
	live := loadLiveProxyExitAssignment(ctx, self.proxy)
	if exit.State != ProxyExitStateAssigned || live.State != proxyExitAssignmentActive || live.FailingReason != "" {
		t.Fatalf("the exit reads %s %q (%s %q), want assigned and active", exit.State, exit.StateReason, live.State, live.FailingReason)
	}
}

func (self *testStrictExit) assertHeld(t testing.TB, ctx context.Context, reason string) {
	t.Helper()
	exit := GetProxyExits(ctx, []server.Id{self.proxy})[self.proxy]
	live := loadLiveProxyExitAssignment(ctx, self.proxy)
	if exit.State != ProxyExitStateReplacing || exit.StateReason != reason || live.State != proxyExitAssignmentReplacing || live.FailingReason != reason {
		t.Fatalf("the exit reads %s %q (%s %q), want held for %s", exit.State, exit.StateReason, live.State, live.FailingReason, reason)
	}
}

// The cause, pinned: a strict exit that the sweep holds for a bad verdict (a
// failed TLS check, for example) reopened at its device's next check, because
// its address had not changed, and carried traffic until the sweep came round
// to it again. It stays held while the verdict stands, at every check, and
// reopens at the first check after the verdict clears.
func TestStrictUniqueExitHeldForAVerdictStaysHeldUntilItClears(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.240", "192.0.2.241"}, 2)
		strict := newTestStrictExit(t, ctx, providers, "")

		signals.set(nil, map[server.Id]bool{strict.provider: true})
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
		strict.assertHeld(t, ctx, ProxyExitReasonVerdict)
		for range 3 {
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
			strict.assertHeld(t, ctx, ProxyExitReasonVerdict)
		}

		signals.set(nil, nil)
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
		// the sweep agrees
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 0)
		strict.assertAssigned(t, ctx)
	})
}

// A strict exit held because its provider went offline reopens once the sweep
// would no longer call the provider offline. It reopened while it still did,
// and the sweep marked it failing again, which closed the proxy and ended its
// connections over and over.
func TestStrictUniqueExitHeldOfflineStaysHeldWhileItsProviderIsOffline(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.242", "192.0.2.243"}, 2)
		strict := newTestStrictExit(t, ctx, providers, "")

		// the sweep marks it, and holds it at its next pass after the grace
		signals.set(map[server.Id]bool{strict.provider: true}, nil)
		connect.AssertEqual(t, strict.sweep(ctx).MarkedFailingCount, 1)
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
		strict.assertHeld(t, ctx, ProxyExitReasonOffline)
		for range 3 {
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
			strict.assertHeld(t, ctx, ProxyExitReasonOffline)
		}

		signals.set(nil, nil)
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
		connect.AssertEqual(t, strict.sweep(ctx).MarkedFailingCount, 0)
		strict.assertAssigned(t, ctx)
	})
}

// A check that sees the pinned address answers the two failures it measures
// itself, through the proxy's own tunnel: that the device reaches the exit
// (unreachable) and that the address is the pinned one (ip_changed). An exit
// held for either reopens at that check, and the next sweep leaves it open. It
// stays held when the provider fails for another reason by then.
func TestStrictUniqueExitHeldUnreachableOrChangedReopensAtAMatchingCheck(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.244", "192.0.2.245", "192.0.2.246"}, 2)
		otherKey := UniqueExitEgressKey(providers[2].ip)

		hold := func(strict *testStrictExit, reason string) {
			if reason == ProxyExitReasonIpChanged {
				connect.AssertEqual(t, ConfirmProxyExit(ctx, strict.proxy, strict.assignment, otherKey, strict.now), ProxyExitConfirmChangedHeld)
			} else {
				ReportProxyExitFailing(ctx, strict.proxy, strict.assignment, reason, strict.now)
			}
			connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
			strict.assertHeld(t, ctx, reason)
		}
		for _, reason := range []string{ProxyExitReasonUnreachable, ProxyExitReasonIpChanged} {
			signals.set(nil, nil)
			strict := newTestStrictExit(t, ctx, providers, "")
			hold(strict, reason)
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
			strict.assertAssigned(t, ctx)
			connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 0)
			strict.assertAssigned(t, ctx)

			// the provider gets a bad verdict while the exit is held
			hold(strict, reason)
			signals.set(nil, map[server.Id]bool{strict.provider: true})
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
			strict.assertHeld(t, ctx, reason)
			// or goes offline
			signals.set(map[server.Id]bool{strict.provider: true}, nil)
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
			strict.assertHeld(t, ctx, reason)
			signals.set(nil, nil)
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		}
	})
}

// A locked strict exit held because it is no longer residential stays held
// until it is again.
func TestStrictUniqueExitHeldForItsClassStaysHeldUntilItIsResidential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.247", "192.0.2.248"}, 2)
		residential := true
		defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
			admitted := map[server.Id]bool{}
			for _, clientId := range clientIds {
				admitted[clientId] = residential
			}
			return admitted, nil
		})()
		strict := newTestStrictExit(t, ctx, providers, ExitClassResidential)

		residential = false
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
		strict.assertHeld(t, ctx, ProxyExitReasonExitClass)
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
		strict.assertHeld(t, ctx, ProxyExitReasonExitClass)
		residential = true
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
	})
}

// What a held strict exit is held for is read without the assignment's row
// locked: the read may wait for Redis or for a connection of its own. The read
// used to hold the row, and a connection, through the residential lock's read.
// A hold that changed while it was read is not reopened on what was read: the
// next check reads again.
func TestStrictUniqueExitReadsItsHoldWithoutHoldingItsRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.249", "192.0.2.250"}, 2)

		// called while a check reads the provider's verdict; returns whether
		// the assignment's row could be locked then
		lockRow := func(assignmentId server.Id) (locked bool) {
			server.HandleError(func() {
				server.Tx(ctx, func(tx server.PgTx) {
					result, err := tx.Query(ctx, `SELECT 1 FROM proxy_exit_assignment WHERE assignment_id = $1 FOR UPDATE NOWAIT`, assignmentId)
					server.WithPgResult(result, err, func() {
						locked = result.Next()
					})
				}, server.OptNoRetry())
			})
			return
		}
		var duringRead func()
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, nil
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				if duringRead != nil {
					duringRead()
				}
				return map[server.Id]bool{}, nil
			},
		)()
		residentialReads, residentialLocked := 0, 0
		strict := newTestStrictExit(t, ctx, providers, "")
		defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
			residentialReads += 1
			if lockRow(strict.assignment) {
				residentialLocked += 1
			}
			return map[server.Id]bool{strict.provider: true}, nil
		})()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_unique_exit SET exit_class = $2 WHERE proxy_client_id = $1`, strict.proxy, ExitClassResidential))
		})
		live := func() *proxyExitAssignment { return loadLiveProxyExitAssignment(ctx, strict.proxy) }

		holdProxyExit(ctx, live(), ProxyExitReasonUnreachable, ProxyExitStateReplacing, ProxyExitReasonUnreachable, strict.now)
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		connect.AssertEqual(t, residentialReads, 1)
		connect.AssertEqual(t, residentialLocked, 1)

		// the sweep holds the exit for a bad verdict just after the check read
		// that there was none
		holdProxyExit(ctx, live(), ProxyExitReasonUnreachable, ProxyExitStateReplacing, ProxyExitReasonUnreachable, strict.now)
		duringRead = func() {
			holdProxyExit(ctx, live(), ProxyExitReasonVerdict, ProxyExitStateReplacing, ProxyExitReasonVerdict, strict.now)
		}
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
		strict.assertHeld(t, ctx, ProxyExitReasonVerdict)
		duringRead = nil
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
	})
}

// A read that fails says nothing about the exit, so it stays held, and reopens
// at the first check that reads everything.
func TestStrictUniqueExitStaysHeldWhileItsHoldCannotBeRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.251", "192.0.2.252"}, 2)
		unreadable := errors.New("unreadable")
		var offlineErr, excludedErr error
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, offlineErr
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, excludedErr
			},
		)()
		strict := newTestStrictExit(t, ctx, providers, "")
		holdProxyExit(ctx, loadLiveProxyExitAssignment(ctx, strict.proxy), ProxyExitReasonUnreachable, ProxyExitStateReplacing, ProxyExitReasonUnreachable, strict.now)

		excludedErr = unreadable
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
		excludedErr, offlineErr = nil, unreadable
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
		strict.assertHeld(t, ctx, ProxyExitReasonUnreachable)
		offlineErr = nil
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
	})
}

// What a matching check asks before it reopens a held strict exit: the same
// reads the sweep decides by, in its order. A bad verdict holds whatever else
// is true, the class is asked of a locked proxy only, and a read that fails is
// an error, never "nothing is wrong".
func TestStrictProxyExitFailureIsWhatTheSweepWouldHoldFor(t *testing.T) {
	ctx := context.Background()
	provider := server.NewId()
	unreadable := errors.New("unreadable")
	for _, test := range []struct {
		name                                         string
		exitClass                                    string
		excluded, residential, offline               bool
		excludedErr, residentialErr, offlineErr, err error
		reason                                       string
	}{
		{name: "nothing is wrong"},
		{name: "a bad verdict", excluded: true, reason: ProxyExitReasonVerdict},
		{name: "a bad verdict comes first", exitClass: ExitClassResidential, excluded: true, offline: true, reason: ProxyExitReasonVerdict},
		{name: "not locked, not residential"},
		{name: "locked and residential", exitClass: ExitClassResidential, residential: true},
		{name: "locked and not residential", exitClass: ExitClassResidential, offline: true, reason: ProxyExitReasonExitClass},
		{name: "offline", offline: true, reason: ProxyExitReasonOffline},
		{name: "locked, residential and offline", exitClass: ExitClassResidential, residential: true, offline: true, reason: ProxyExitReasonOffline},
		{name: "the verdict cannot be read", excludedErr: unreadable, err: unreadable},
		{name: "the class cannot be read", exitClass: ExitClassResidential, residentialErr: unreadable, err: unreadable},
		{name: "the class is not read without a lock", residentialErr: unreadable},
		{name: "the liveness cannot be read", offlineErr: unreadable, err: unreadable},
	} {
		only := func(set bool) map[server.Id]bool { return map[server.Id]bool{provider: set} }
		restoreSignals := Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return only(test.offline), test.offlineErr
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return only(test.excluded), test.excludedErr
			},
		)
		restoreResidential := Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
			return only(test.residential), test.residentialErr
		})
		reason, err := strictProxyExitFailure(ctx, provider, test.exitClass, server.NowUtc())
		if reason != test.reason || !errors.Is(err, test.err) {
			t.Errorf("%s: %q, %v, want %q, %v", test.name, reason, err, test.reason, test.err)
		}
		restoreResidential()
		restoreSignals()
	}
}
