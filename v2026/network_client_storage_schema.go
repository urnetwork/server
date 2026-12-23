// network_client keeps a tenth of each page free, and its vacuum runs at a pace
// of its own (owner, 2026-12-14). Table settings only: nothing is rewritten,
// and no query reads them.
//
// The fillfactor. Connect's write of has_connected and price_tier
// (network_client_connect_facts_schema.go), once per connection, changes no
// indexed column, so it can update the row in place on its page (HOT) and
// write no index entry. On Main on 2026-12-13 it did not: the pages were
// full, so each write put the row's new version on another page and an entry
// for it into each of the table's 12 indexes (about 430 GiB beside a 95 GiB
// heap). There were about 360 of these writes a second, and 2% of the table's
// updates were HOT. At fillfactor 90 every page a row is inserted into keeps a
// tenth free (819 bytes, a few versions of a row), which an update of that
// row then takes. The pages written before keep their rows: only a rewrite
// (VACUUM FULL) would repack them, and none is done. The free space builds as
// the table turns over: as vacuum frees a page, later inserts fill it to 90%.
//
// The vacuum's pace: a cost delay of 2 ms and a limit of 1000 a round,
// 500,000 cost units a second (a page read from disk costs 2, one found in
// shared_buffers 1, and each page dirtied 20 more). Without settings of its
// own, the table's vacuum shares the autovacuum trial's budget, 2 ms and 320
// a round (PARTITION-MAINTENANCE-PLAN.md A5), divided among the workers on
// tables without cost settings. Since the connect write began on 2026-12-13,
// a pass took about 3 h and the passes ran back to back. Such a pass costs at
// most the whole shared budget for 3 h, about 1.7B units, so at its own pace
// it ends within about an hour, before the dead rows (about 1,200 a second
// then) reach the trigger again. The trigger stays the earlier migrations' 1%
// of the rows, about 5.6M dead rows at Main's 558M. The pace stays bounded:
// in July, unthrottled vacuums of the largest tables at once evicted the
// buffer cache under live traffic. At most about 23,000 pages are dirtied a
// second, and a pass dirties no more pages than it did at the shared pace,
// only sooner. Its own delay keeps this pace whether or not the trial's file
// sets the global one.
//
// The lock. ALTER TABLE ... SET of these options takes the table's SHARE
// UPDATE EXCLUSIVE lock and changes only the catalog. Reads and writes of the
// table never wait for it, even while it waits; a vacuum, an analyze or an
// index build of the table holds a lock it waits for. So each attempt waits
// at most 5 s (lock_timeout). PostgreSQL cancels an autovacuum that blocks a
// lock request once the request has waited deadlock_timeout (1 s, Main's),
// unless the autovacuum runs to prevent wraparound: a routine pass of the
// table yields, and autovacuum's next round for the table starts a new pass,
// the first at the new pace. A running pass keeps the settings it started
// with, so the pace takes effect only from a pass that starts after this. A
// holder that does not yield (a pass to prevent wraparound, a manual VACUUM
// or ANALYZE, an index build) outlasts the attempt, which is tried 4 times
// with a 5 s pause between tries: at most 20 s in the lock queue and 35 s in
// all. Then the migration fails with lock_not_available, naming the holders,
// and nothing changes; a rerun of db migrate applies it once the lock is free.
//
// One transaction, as every SQL migration: the tries run inside it, a
// savepoint each, and it holds a snapshot for at most those 35 s. Applying it
// again sets the same values. The running release does not depend on it;
// apply it before, or with, the next deploy.
package server

// The migration's statement.
const networkClientStorageSql = `
	SET LOCAL lock_timeout = '5s';
	DO $network_client_storage$
	DECLARE
		attempts CONSTANT integer := 4;
		holders text;
	BEGIN
		FOR attempt IN 1..attempts LOOP
			BEGIN
				ALTER TABLE network_client SET (
					fillfactor = 90,
					autovacuum_vacuum_cost_delay = 2,
					autovacuum_vacuum_cost_limit = 1000
				);
				RETURN;
			EXCEPTION WHEN lock_not_available THEN
				IF attempt = attempts THEN
					SELECT string_agg(
						format('pid %s (%s, %s: %s)', activity.pid, activity.backend_type, held.mode, left(activity.query, 120)),
						'; ' ORDER BY activity.pid
					)
					INTO holders
					FROM pg_locks held
					JOIN pg_stat_activity activity ON activity.pid = held.pid
					WHERE held.locktype = 'relation'
						AND held.relation = 'network_client'::regclass
						AND held.granted
						AND held.mode IN ('ShareUpdateExclusiveLock', 'ShareLock', 'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock');
					RAISE EXCEPTION 'network_client storage settings: its lock was held past lock_timeout (%) on each of % attempts, by %; nothing changed, rerun db migrate once the lock is free',
						current_setting('lock_timeout'), attempts, coalesce(holders, 'a holder that has since let go')
						USING ERRCODE = 'lock_not_available';
				END IF;
			END;
			PERFORM pg_sleep(5);
		END LOOP;
	END
	$network_client_storage$;
`

// The position of the migration, for its tests and the monitor's contract.
// Zero when the binary lacks it.
func NetworkClientStorageMigrationVersion() int {
	return sqlMigrationVersion(networkClientStorageSql)
}
