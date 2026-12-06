package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// Pure: the split changed when exits are looked at, not what is decided about
// them. The grace, the caps, the released provider's exclusion and the held
// back-off keep their values; the held lane walks in the single walk's runs,
// gap and batch; and one run of the health pass walks every pending and
// active exit (13,400 on Main on 2026-12-04) many times over.
func TestUniqueExitSweepSplitKeepsTheGraceCapsAndBackOff(t *testing.T) {
	settings := DefaultUniqueExitSettings()
	connect.AssertEqual(t, settings.ReplacementGrace, 120*time.Second)
	connect.AssertEqual(t, settings.MaxReplacementsPerProxyPerHour, 6)
	connect.AssertEqual(t, settings.MaxNetworkReplacementFractionPerHour, 0.10)
	connect.AssertEqual(t, settings.ReleasedProviderExclusion, 24*time.Hour)
	connect.AssertEqual(t, settings.HeldRetryInterval, 5*time.Minute)
	connect.AssertEqual(t, settings.HeldNoSupplyRetryMaxInterval, 30*time.Minute)
	connect.AssertEqual(t, settings.SweepInterval, 30*time.Second)
	connect.AssertEqual(t, settings.SweepWalkTime, 8*time.Minute)
	connect.AssertEqual(t, settings.SweepMaxTime, 10*time.Minute)
	connect.AssertEqual(t, settings.HeldSweepBatchSize, 10000)
	connect.AssertEqual(t, settings.SweepBatchSize, 100000)
}

// The two lanes run as two tasks, at the same time. Each assignment state is
// one lane's: the health pass moves an active exit that failed, the held lane
// a held proxy whose wait is over. Each lane is stopped inside its search
// while the other makes a whole run, in both orders: each proxy moves exactly
// once, and neither lane searches for the other's proxy.
func TestUniqueExitLanesMoveEachProxyOnceWhateverTheirOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		signals := newTestExitSignals()
		defer signals.install()()
		clock := newTestSweepClock()
		pool := newTestNetworkExitPool()
		defer testInstallNetworkDraws(clock, pool)()
		settings := DefaultUniqueExitSettings()

		for _, heldFirst := range []bool{true, false} {
			heldAt := server.NowUtc()
			heldNetworkId, _, heldProxyIds := testHeldProxiesAhead(t, ctx, pool, signals, 1, heldAt)
			held := heldProxyIds[0]
			heldFirstAssignment := loadLiveProxyExitAssignment(ctx, held)

			activeNetworkId, activeSession := testUniqueExitProNetwork(ctx)
			pool.set(activeNetworkId, testExitProviders(ctx, []string{"198.51.100.80", "198.51.100.81"}, 2))
			active := *testAuthUniqueExitProxy(t, activeSession, "").ClientId
			activeFirstAssignment := loadLiveProxyExitAssignment(ctx, active)

			// past the held proxy's wait, with supply for it again, the active
			// proxy's provider gets a bad verdict
			pool.set(heldNetworkId, testExitProviders(ctx, []string{"198.51.100.90"}, 2))
			signals.set(nil, map[server.Id]bool{
				heldFirstAssignment.ProviderClientId:   true,
				activeFirstAssignment.ProviderClientId: true,
			})
			t0 := heldAt.Add(6 * time.Minute)
			heldDrawsBefore := pool.drawsOf(heldNetworkId)
			activeDrawsBefore := pool.drawsOf(activeNetworkId)

			health := func() *ProxyExitSweepResult {
				return SweepProxyExits(ctx, t0, settings, nil)
			}
			retry := func() *ProxyExitSweepResult {
				return RetryHeldProxyExits(ctx, t0, settings, nil)
			}
			firstLane, secondLane, blockedNetworkId := retry, health, heldNetworkId
			if !heldFirst {
				firstLane, secondLane, blockedNetworkId = health, retry, activeNetworkId
			}
			entered := make(chan struct{})
			release := make(chan struct{})
			pool.block(blockedNetworkId, entered, release)
			firstDone := make(chan *ProxyExitSweepResult, 1)
			go func() {
				firstDone <- firstLane()
			}()
			select {
			case <-entered:
			case <-time.After(time.Minute):
				t.Fatalf("held first %t: the first lane never searched", heldFirst)
			}
			second := secondLane()
			close(release)
			first := <-firstDone

			connect.AssertEqual(t, first.ReplacedCount, 1)
			connect.AssertEqual(t, second.ReplacedCount, 1)
			for proxyId, firstAssignment := range map[server.Id]*proxyExitAssignment{
				held:   heldFirstAssignment,
				active: activeFirstAssignment,
			} {
				live := loadLiveProxyExitAssignment(ctx, proxyId)
				if live == nil || live.AssignmentId == firstAssignment.AssignmentId || live.ProviderClientId == firstAssignment.ProviderClientId {
					t.Fatalf("held first %t: proxy %s did not move", heldFirst, proxyId)
				}
				var releases int
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(
						ctx,
						`SELECT count(*) FROM proxy_exit_assignment WHERE proxy_client_id = $1 AND state = 'released'`,
						proxyId,
					).Scan(&releases))
				})
				connect.AssertEqual(t, releases, 1)
			}
			// a successful search draws once for the exit and once more to look
			// for others; each network was drawn for by its own lane only
			connect.AssertEqual(t, pool.drawsOf(heldNetworkId)-heldDrawsBefore, 2)
			connect.AssertEqual(t, pool.drawsOf(activeNetworkId)-activeDrawsBefore, 2)
		}
	})
}

// The held lane keeps the single walk's pace and back-off: a held proxy is
// searched for again once its wait is over, never before, a run stops at its
// walk time and the next resumes from its cursor. It releases a removed
// proxy's held exit. The health pass never searches for a held proxy.
func TestRetryHeldProxyExitsRetriesOnItsWaitAndReleasesRemovedProxies(t *testing.T) {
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
		networkId, userSession, heldProxyIds := testHeldProxiesAhead(t, ctx, pool, signals, 5, heldAt)
		// the newest held proxy is removed
		removed := heldProxyIds[4]
		testRemoveClient(t, userSession, removed)

		// within the wait nothing is searched for, and the removed proxy's held
		// exit is released
		drawsBefore := pool.drawsOf(networkId)
		waiting := RetryHeldProxyExits(ctx, heldAt.Add(settings.HeldRetryInterval-time.Second), settings, nil)
		connect.AssertEqual(t, waiting.WalkedCount, 5)
		connect.AssertEqual(t, waiting.HeldWaitingCount, 4)
		connect.AssertEqual(t, waiting.ReleasedCount, 1)
		connect.AssertEqual(t, waiting.HeldCount, 0)
		connect.AssertEqual(t, waiting.Next == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, removed) == nil, true)
		connect.AssertEqual(t, pool.drawsOf(networkId)-drawsBefore, 0)

		// once the wait is over each is searched for, a minute each: the walk
		// time ends the first run after three, and the next resumes after the
		// last one walked
		clock.setDrawCost(time.Minute)
		settings.SweepWalkTime = 150 * time.Second
		first := RetryHeldProxyExits(ctx, heldAt.Add(settings.HeldRetryInterval), settings, nil)
		connect.AssertEqual(t, first.WalkedCount, 3)
		connect.AssertEqual(t, first.HeldCount, 3)
		connect.AssertEqual(t, first.Next != nil, true)
		connect.AssertEqual(t, first.Next.AssignmentId, loadLiveProxyExitAssignment(ctx, heldProxyIds[2]).AssignmentId)
		second := RetryHeldProxyExits(ctx, heldAt.Add(settings.HeldRetryInterval+4*time.Minute), settings, first.Next)
		connect.AssertEqual(t, second.WalkedCount, 1)
		connect.AssertEqual(t, second.HeldCount, 1)
		connect.AssertEqual(t, second.Next == nil, true)
		connect.AssertEqual(t, pool.drawsOf(networkId)-drawsBefore, 4)

		// the health pass never searches for them, however long they wait
		healthDrawsBefore := pool.drawsOf(networkId)
		health := SweepProxyExits(ctx, heldAt.Add(time.Hour), settings, nil)
		connect.AssertEqual(t, health.WalkedCount, 0)
		connect.AssertEqual(t, pool.drawsOf(networkId)-healthDrawsBefore, 0)
		for _, proxyId := range heldProxyIds[:4] {
			connect.AssertEqual(t, testProxyExitState(ctx, proxyId), ProxyExitStateNoSupply)
		}
	})
}

// Each lane reads its pages through proxy_exit_assignment_assigned_at_live, in
// a custom plan and in the generic plan a cached statement can switch to, from
// the oldest and from a cursor: never a scan of the whole table, which keeps
// 90 days of released assignments. The lanes' state lists are literals, so the
// planner can prove the index's predicate in the generic plan too.
func TestProxyExitSweepLanesReadTheLiveIndex(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			// 20,000 released assignments, and 1,000 each pending, active and
			// replacing
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO proxy_exit_assignment (assignment_id,network_id,proxy_client_id,provider_client_id,egress_key,state,assigned_at,released_at)
				SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
					decode(md5(n::text), 'hex'),
					CASE WHEN n <= 20000 THEN 'released' ELSE (ARRAY['pending','active','replacing'])[n % 3 + 1] END,
					$1::timestamp - n * interval '1 second',
					CASE WHEN n <= 20000 THEN $1::timestamp END
				FROM generate_series(1, 23000) n`, now))
		})
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE proxy_exit_assignment`))
		})

		for _, statesSql := range []string{proxyExitSweepHealthStatesSql, proxyExitSweepHeldStatesSql} {
			for _, cursor := range []bool{false, true} {
				for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
					var raw []byte
					server.Db(ctx, func(conn server.PgConn) {
						defer func() {
							cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
							defer cancel()
							// by name: pgx keeps its own cached statements on this connection
							_, _ = conn.Exec(cleanup, `DEALLOCATE sweep_walk`)
							_, _ = conn.Exec(cleanup, `RESET plan_cache_mode`)
						}()
						server.RaisePgResult(conn.Exec(ctx, `SET plan_cache_mode = `+mode))
						execute := `EXECUTE sweep_walk(500)`
						if cursor {
							server.RaisePgResult(conn.Exec(ctx, `PREPARE sweep_walk(int, timestamp, uuid) AS `+proxyExitSweepWalkSql(statesSql, true)))
							execute = `EXECUTE sweep_walk(500, '` + now.Add(-time.Hour).Format("2006-01-02 15:04:05") + `', '` + server.NewId().String() + `')`
						} else {
							server.RaisePgResult(conn.Exec(ctx, `PREPARE sweep_walk(int) AS `+proxyExitSweepWalkSql(statesSql, false)))
						}
						server.Raise(conn.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+execute, pgx.QueryExecModeSimpleProtocol).Scan(&raw))
					})
					indexes, _, scans := networkLiveExitPlan(raw)
					if !indexes["proxy_exit_assignment_assigned_at_live"] {
						t.Fatalf("%s, %s, cursor %t: the walk read %v, want proxy_exit_assignment_assigned_at_live", statesSql, mode, cursor, scans)
					}
					for _, scan := range scans {
						if strings.HasPrefix(scan, "Seq Scan") {
							t.Fatalf("%s, %s, cursor %t: the walk scans the table: %v", statesSql, mode, cursor, scans)
						}
					}
				}
			}
		}
	})
}
