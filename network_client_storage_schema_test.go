// The network_client storage migration (network_client_storage_schema.go), read
// back from the migration list, applied to a populated table, and applied while
// another session holds the lock it needs.
package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// The migration is a plain SQL migration in the list, after the migration that
// added the columns whose write it keeps on its page, and its version is its
// position.
func TestNetworkClientStorageMigrationIsAppended(t *testing.T) {
	version := NetworkClientStorageMigrationVersion()
	if version <= NetworkClientConnectFactsSchemaVersion() || len(migrations) < version {
		t.Fatalf("network_client storage migration version %d is not after the connect facts' %d", version, NetworkClientConnectFactsSchemaVersion())
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != networkClientStorageSql {
		t.Fatalf("network_client storage migration version %d is not its position", version)
	}
}

// Table settings only. The lock bound comes first and is past
// deadlock_timeout's 1 s, so a routine autovacuum of the table yields to the
// wait; then one ALTER TABLE ... SET of the three settings, tried 4 times with
// a 5 s pause between tries, and the lock_not_available it ends in. Nothing
// rewrites, scans or changes a row.
func TestNetworkClientStorageMigrationIsBoundedAndCatalogOnly(t *testing.T) {
	sql := strings.Join(strings.Fields(networkClientStorageSql), " ")
	for _, marker := range []string{
		"SET LOCAL lock_timeout = '5s'; DO $network_client_storage$ DECLARE attempts CONSTANT integer := 4;",
		"FOR attempt IN 1..attempts LOOP BEGIN ALTER TABLE network_client SET ( fillfactor = 90, autovacuum_vacuum_cost_delay = 2, autovacuum_vacuum_cost_limit = 1000 ); RETURN; EXCEPTION WHEN lock_not_available THEN IF attempt = attempts THEN",
		"USING ERRCODE = 'lock_not_available'; END IF; END; PERFORM pg_sleep(5); END LOOP; END $network_client_storage$;",
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the migration does not contain %q", marker)
		}
	}
	if strings.Count(sql, "ALTER TABLE") != 1 || strings.Count(sql, "lock_timeout =") != 1 || strings.Count(sql, "pg_sleep(") != 1 {
		t.Error("the migration does more than one bounded ALTER TABLE, retried")
	}
	if regexp.MustCompile(`(?i)\b(VACUUM|CLUSTER|REINDEX|TRUNCATE|UPDATE|INSERT|DELETE|DROP|RENAME|INDEX|CONSTRAINT|ADD|TYPE|ANALYZE|RESET)\b`).MatchString(sql) {
		t.Error("the migration does more than set network_client's storage parameters")
	}
}

// After every migration network_client keeps a tenth of each page free and
// vacuums at a pace of its own, beside the trigger the earlier migrations gave
// it. Applying the migration again changes nothing and rewrites nothing, and
// db migrate on a migrated database applies nothing.
func TestNetworkClientStorageAfterMigrations(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		want := []string{
			"autovacuum_analyze_scale_factor=0.02",
			"autovacuum_vacuum_cost_delay=2",
			"autovacuum_vacuum_cost_limit=1000",
			"autovacuum_vacuum_scale_factor=0.01",
			"fillfactor=90",
		}
		if options := testNetworkClientReloptions(ctx); !slices.Equal(options, want) {
			t.Fatalf("network_client options = %v, want %v", options, want)
		}
		filenodes := testNetworkClientFilenodes(ctx)
		version := DbVersion(ctx)

		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, networkClientStorageSql))
		})
		ApplyDbMigrations(ctx)
		if options := testNetworkClientReloptions(ctx); !slices.Equal(options, want) {
			t.Fatalf("network_client options after applying again = %v, want %v", options, want)
		}
		if again := testNetworkClientFilenodes(ctx); !maps.Equal(again, filenodes) {
			t.Fatalf("applying again rewrote network_client or an index: %v, then %v", filenodes, again)
		}
		if again := DbVersion(ctx); again != version || again != MigrationCount() {
			t.Fatalf("database version %d, then %d, want %d", version, again, MigrationCount())
		}
	})
}

// The root cause (Main, 2026-12-13): connect's write of has_connected and
// price_tier, which no index covers, put the row's new version on another page
// and an entry into each of the table's indexes, because network_client's
// pages were full. Before the migration a client on a page that later clients
// did not fit on moves when it connects. The migration rewrites nothing, so a
// client on such a page moves after it too. A client written after it fills
// its page only to 90%, and its connect write stays on the page, HOT.
func TestNetworkClientConnectWriteStaysOnItsPageAfterStorageMigration(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		version := NetworkClientStorageMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)

		before := testNetworkClientInsertClientsOnLeftPages(t, ctx, 600)
		if len(before) < 2 {
			t.Fatalf("the clients inserted before the migration left %d pages, want at least 2", len(before))
		}
		if write := testNetworkClientConnectWrite(ctx, before[0]); write.hot || !write.newPage || write.fromPage == write.toPage {
			t.Fatalf("before the migration, a connect write on a full page = %+v, want a move to a new page", write)
		}

		filenodes := testNetworkClientFilenodes(ctx)
		ApplyDbMigrationsUpTo(ctx, version)
		if again := testNetworkClientFilenodes(ctx); !maps.Equal(again, filenodes) {
			t.Fatalf("the migration rewrote network_client or an index: %v, then %v", filenodes, again)
		}
		if write := testNetworkClientConnectWrite(ctx, before[1]); write.hot || !write.newPage || write.fromPage == write.toPage {
			t.Fatalf("after the migration, a connect write on a page filled before it = %+v, want a move to a new page", write)
		}

		after := testNetworkClientInsertClientsOnLeftPages(t, ctx, 600)
		if len(after) < 1 {
			t.Fatal("the clients inserted after the migration left no page")
		}
		if write := testNetworkClientConnectWrite(ctx, after[0]); !write.hot || write.newPage || write.fromPage != write.toPage {
			t.Fatalf("after the migration, a connect write on a page filled to 90%% = %+v, want HOT on its page", write)
		}
	})
}

// A holder that does not yield, as a vacuum to prevent wraparound does not,
// keeps network_client's lock through every try. Each try waits in the lock
// queue and gives up at the bound, and reads and writes of the table go on
// while it waits. After the fourth try db migrate fails with
// lock_not_available, naming the holder, and nothing has changed. Once the lock
// is free, a rerun of db migrate applies the migration.
func TestNetworkClientStorageMigrationFailsCleanlyBehindAHolder(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		version := NetworkClientStorageMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)
		before := testNetworkClientReloptions(ctx)

		holds, release := testDbMaintenanceHoldTableLock(t, ctx, "SHARE UPDATE EXCLUSIVE", "network_client")
		defer release()
		holderPid := testNetworkClientLockHolderPid(t, ctx)

		started := time.Now()
		failures := make(chan any, 1)
		go func() {
			failures <- HandleError(func() {
				ApplyDbMigrationsUpTo(ctx, version)
			})
		}()

		// A write of the table, under a lock bound shorter than a try, completes
		// while the migration's request waits in the queue: its lock does not
		// conflict with the request.
		written := false
		for try := 0; try < 4 && !written; try += 1 {
			testAwaitNetworkClientStorageMigration(t, ctx, "waits in network_client's lock queue", func(state testNetworkClientStorageMigrationState) bool {
				return state.queued
			})
			written = testNetworkClientWriteBesideQueuedMigration(t, ctx)
		}
		if !written {
			t.Fatal("no write of network_client completed while the migration waited in its lock queue")
		}

		var failure any
		select {
		case failure = <-failures:
		case <-time.After(35*time.Second + testDbMaintenanceBarrierTimeout):
			t.Fatal("the migration did not give up behind a holder that keeps the lock")
		}
		elapsed := time.Since(started)

		err, _ := failure.(error)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.LockNotAvailable {
			t.Fatalf("the migration ended in %v, want lock_not_available", failure)
		}
		for _, part := range []string{
			"network_client storage settings: its lock was held past lock_timeout (5s) on each of 4 attempts",
			fmt.Sprintf("pid %d (client backend, ShareUpdateExclusiveLock: ", holderPid),
			"nothing changed, rerun db migrate once the lock is free",
		} {
			if !strings.Contains(pgErr.Message, part) {
				t.Fatalf("the failure %q does not say %q", pgErr.Message, part)
			}
		}
		// four tries of 5 s in the queue and three pauses of 5 s, which the
		// server's timers bound from below
		if elapsed < 35*time.Second {
			t.Fatalf("the migration gave up after %s, before its four tries could", elapsed)
		}
		if !holds("network_client") {
			t.Fatal("the holder lost its lock: the migration canceled it")
		}
		if got := DbVersion(ctx); got != version-1 {
			t.Fatalf("database version %d after the failure, want %d", got, version-1)
		}
		if options := testNetworkClientReloptions(ctx); !slices.Equal(options, before) {
			t.Fatalf("network_client options after the failure = %v, want %v", options, before)
		}

		release()
		ApplyDbMigrationsUpTo(ctx, version)
		if got := DbVersion(ctx); got != version {
			t.Fatalf("database version %d after the rerun, want %d", got, version)
		}
		if options := testNetworkClientReloptions(ctx); !slices.Contains(options, "fillfactor=90") || !slices.Contains(options, "autovacuum_vacuum_cost_limit=1000") {
			t.Fatalf("network_client options after the rerun = %v", options)
		}
	})
}

// A holder that lets go after the first try's bound: the migration pauses,
// tries again, and applies the settings on that try, and db migrate records it.
func TestNetworkClientStorageMigrationAppliesOnALaterTry(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		version := NetworkClientStorageMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)

		_, release := testDbMaintenanceHoldTableLock(t, ctx, "SHARE UPDATE EXCLUSIVE", "network_client")
		defer release()

		failures := make(chan any, 1)
		go func() {
			failures <- HandleError(func() {
				ApplyDbMigrationsUpTo(ctx, version)
			})
		}()
		testAwaitNetworkClientStorageMigration(t, ctx, "pauses after a try", func(state testNetworkClientStorageMigrationState) bool {
			return state.pausing
		})
		release()

		select {
		case failure := <-failures:
			if failure != nil {
				t.Fatalf("the migration failed after the holder let go: %v", failure)
			}
		case <-time.After(testDbMaintenanceBarrierTimeout):
			t.Fatal("the migration did not finish after the holder let go")
		}
		if got := DbVersion(ctx); got != version {
			t.Fatalf("database version %d, want %d", got, version)
		}
		if options := testNetworkClientReloptions(ctx); !slices.Contains(options, "fillfactor=90") || !slices.Contains(options, "autovacuum_vacuum_cost_delay=2") || !slices.Contains(options, "autovacuum_vacuum_cost_limit=1000") {
			t.Fatalf("network_client options = %v", options)
		}
	})
}

// network_client's storage parameters, sorted.
func testNetworkClientReloptions(ctx context.Context) []string {
	var options []string
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(
			ctx,
			`
				SELECT coalesce(array_agg(reloption ORDER BY reloption COLLATE "C"), ARRAY[]::text[])
				FROM pg_class relation
				CROSS JOIN LATERAL unnest(coalesce(relation.reloptions, ARRAY[]::text[])) reloption
				WHERE relation.oid = to_regclass('public.network_client')
			`,
		).Scan(&options))
	}, OptReadOnly())
	return options
}

// The files of network_client and its indexes, by name: a rewrite gives each a
// new one.
func testNetworkClientFilenodes(ctx context.Context) map[string]int64 {
	filenodes := map[string]int64{}
	MaintenanceDb(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT relation.relname, pg_relation_filenode(relation.oid)::bigint
				FROM pg_class relation
				WHERE relation.oid = to_regclass('public.network_client')
					OR relation.oid IN (
						SELECT index_record.indexrelid
						FROM pg_index index_record
						WHERE index_record.indrelid = to_regclass('public.network_client')
					)
			`,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				var filenode int64
				Raise(result.Scan(&name, &filenode))
				filenodes[name] = filenode
			}
		})
	}, OptReadOnly())
	return filenodes
}

// Inserts count clients one at a time, as a client is created before its first
// connect, and returns one client of each page the inserts left: a page whose
// run of clients ended because the next client did not fit, and that no later
// client went on. Each returned client is on a page of its own, so a write of
// one leaves no dead version on another's page.
func testNetworkClientInsertClientsOnLeftPages(t testing.TB, ctx context.Context, count int) []Id {
	clientIds := make([]Id, 0, count)
	pages := make([]int64, 0, count)
	Tx(ctx, func(tx PgTx) {
		networkId := NewId()
		for range count {
			clientId := NewId()
			var page int64
			Raise(tx.QueryRow(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id)
					VALUES ($1, $2)
					RETURNING (ctid::text::point)[0]::bigint
				`,
				clientId,
				networkId,
			).Scan(&page))
			clientIds = append(clientIds, clientId)
			pages = append(pages, page)
		}
	})
	if len(pages) != count {
		t.Fatalf("inserted %d clients, want %d", len(pages), count)
	}
	left := []Id{}
	for start := 0; start < len(pages); {
		end := start
		for end < len(pages) && pages[end] == pages[start] {
			end += 1
		}
		// the run's page was left if a later client went elsewhere and none
		// came back to it
		if end < len(pages) && !slices.Contains(pages[end:], pages[start]) {
			left = append(left, clientIds[start])
		}
		start = end
	}
	return left
}

// What connect's write of has_connected and price_tier did to the row: the
// page it was on and the page its new version is on, and whether the update
// was HOT or moved the row to a new page, as the session's statistics count
// it.
type testNetworkClientWrite struct {
	fromPage int64
	toPage   int64
	hot      bool
	newPage  bool
}

// Writes has_connected and price_tier as connect does at a client's first
// connect (model/network_client_model.go), in a transaction of its own. The
// session's counts of HOT and new-page updates are read before and after the
// update in that transaction: they also hold the session's earlier updates
// until it flushes them, which it does only while idle outside a transaction.
func testNetworkClientConnectWrite(ctx context.Context, clientId Id) testNetworkClientWrite {
	var write testNetworkClientWrite
	Tx(ctx, func(tx PgTx) {
		counts := func() (hotUpdates int64, newPageUpdates int64) {
			Raise(tx.QueryRow(
				ctx,
				`
					SELECT
						coalesce(sum(n_tup_hot_upd), 0)::bigint,
						coalesce(sum(n_tup_newpage_upd), 0)::bigint
					FROM pg_stat_xact_user_tables
					WHERE relid = to_regclass('public.network_client')
				`,
			).Scan(&hotUpdates, &newPageUpdates))
			return
		}
		Raise(tx.QueryRow(
			ctx,
			`SELECT (ctid::text::point)[0]::bigint FROM network_client WHERE client_id = $1`,
			clientId,
		).Scan(&write.fromPage))
		hotBefore, newPageBefore := counts()
		Raise(tx.QueryRow(
			ctx,
			`
				UPDATE network_client
				SET
					has_connected = true,
					price_tier = CASE
						WHEN network_client.source_client_id IS NULL THEN $2::varchar(32)
						ELSE network_client.price_tier
					END
				WHERE network_client.client_id = $1
				RETURNING (ctid::text::point)[0]::bigint
			`,
			clientId,
			"standard",
		).Scan(&write.toPage))
		hotAfter, newPageAfter := counts()
		hotUpdates := hotAfter - hotBefore
		newPageUpdates := newPageAfter - newPageBefore
		write.hot = hotUpdates == 1 && newPageUpdates == 0
		write.newPage = newPageUpdates == 1 && hotUpdates == 0
	})
	return write
}

// The one session that holds network_client's SHARE UPDATE EXCLUSIVE lock.
func testNetworkClientLockHolderPid(t testing.TB, ctx context.Context) int32 {
	var pids []int32
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(
			ctx,
			`
				SELECT coalesce(array_agg(held.pid), ARRAY[]::integer[])
				FROM pg_locks held
				WHERE held.locktype = 'relation'
					AND held.relation = to_regclass('public.network_client')
					AND held.mode = 'ShareUpdateExclusiveLock'
					AND held.granted
			`,
		).Scan(&pids))
	}, OptReadOnly())
	if len(pids) != 1 {
		t.Fatalf("network_client's lock holders = %v, want one", pids)
	}
	return pids[0]
}

// The migration's statement as its backend runs it: whether it waits in
// network_client's lock queue, or pauses between tries.
type testNetworkClientStorageMigrationState struct {
	pid     int32
	queued  bool
	pausing bool
}

func testNetworkClientStorageMigrationStates(ctx context.Context) []testNetworkClientStorageMigrationState {
	states := []testNetworkClientStorageMigrationState{}
	MaintenanceDb(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					activity.pid,
					EXISTS (
						SELECT 1
						FROM pg_locks queued
						WHERE queued.pid = activity.pid
							AND queued.locktype = 'relation'
							AND queued.relation = to_regclass('public.network_client')
							AND NOT queued.granted
					),
					coalesce(activity.wait_event = 'PgSleep', false)
				FROM pg_stat_activity activity
				WHERE activity.datname = current_database()
					AND activity.pid <> pg_backend_pid()
					AND activity.state = 'active'
					AND strpos(activity.query, '$network_client_storage$') > 0
			`,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var state testNetworkClientStorageMigrationState
				Raise(result.Scan(&state.pid, &state.queued, &state.pausing))
				states = append(states, state)
			}
		})
	}, OptReadOnly())
	return states
}

// Waits until the migration's statement is in the state ready accepts.
func testAwaitNetworkClientStorageMigration(
	t testing.TB,
	ctx context.Context,
	what string,
	ready func(testNetworkClientStorageMigrationState) bool,
) testNetworkClientStorageMigrationState {
	deadline := time.Now().Add(testDbMaintenanceBarrierTimeout)
	for {
		states := testNetworkClientStorageMigrationStates(ctx)
		if len(states) == 1 && ready(states[0]) {
			return states[0]
		}
		if 1 < len(states) {
			t.Fatalf("%d backends run the migration, want one", len(states))
		}
		if time.Now().After(deadline) {
			t.Fatalf("the migration never %s (found %v)", what, states)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Creates a client and writes its connect facts under a one-second lock bound,
// then reports whether the migration's request still waited in the lock queue
// once both writes held their locks: a write that queued behind the request
// would have failed at the bound instead.
func testNetworkClientWriteBesideQueuedMigration(t testing.TB, ctx context.Context) bool {
	queued := false
	Tx(ctx, func(tx PgTx) {
		clientId := NewId()
		RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id) VALUES ($1, $2)`, clientId, NewId()))
		RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET has_connected = true WHERE client_id = $1`, clientId))
		var count int
		Raise(tx.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE client_id = $1`, clientId).Scan(&count))
		if count != 1 {
			t.Fatalf("the written client reads %d rows", count)
		}
		Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM pg_locks queued
					WHERE queued.locktype = 'relation'
						AND queued.relation = to_regclass('public.network_client')
						AND queued.mode = 'ShareUpdateExclusiveLock'
						AND NOT queued.granted
				)
			`,
		).Scan(&queued))
	}, TxLockTimeout(time.Second))
	return queued
}
