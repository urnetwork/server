# Partitioning and maintenance plan: ongoing bloat

Status: PLAN with the owner's final decisions (2026-10-24); implementation in
progress. Written 2026-10-23 during the edge-2 disk-full outage, then revised
after a code review of each table and a design review
(`PARTITION-MAINTENANCE-PLAN-REVIEW.md`), whose findings are folded in
throughout. Each section marks its **Decided** choice; "Final decisions" below
lists them together.

Companion to `CONTRACT-PARTITION.md`, which covers the six contract tables
(built, not cut over). This plan covers the rest of the database, plus the
`db_maintenance` changes that keep bloat from coming back.

**Owner constraint:** no `pg_repack` or similar external tool. Online table
compaction waits for the built-in support in PostgreSQL 19, which main will
upgrade to soon. Until then, a table shrinks only in a maintenance window
(`VACUUM FULL`, as on 2026-10-23). Index rebuilds stay online with core
`REINDEX CONCURRENTLY`, as the rotation does today.

Sizes are decimal GB, as SIGNALS.md §5.14 measures them.

## Final decisions (2026-10-24)

| Item | Decision |
|---|---|
| A4 | Online compaction is deferred until PostgreSQL 19, at least a month away. The bloat measurement and its signal are built now. |
| A5 | Autovacuum pacing, workers, memory and the A1 per-table settings are coded in `playbook-dbs.yml` behind their own tag, and applied only when the owner runs it. |
| A6 | `transaction_timeout` of 15 minutes for the application role, after the long-reader inventory, plus the horizon signal. |
| C2 | `provider_egress_health_history`: daily partitions, 7 days. |
| C3 | `finished_task`: built. Daily partitions kept 8 days, dropped behind the owner fence. |
| C4 | `provider_work_session_event`: weekly partitions, dropped after 13 weeks. |
| C5 | `contract_close_report_evidence`: weekly `report_id` partitions dropped once they expire, with the built row deletes kept for the rest. |
| C6 | `st_provider_usage_archive`: weekly partitions by contract week, 1-year retention. |
| D | Retired hosted identities and their provide keys are hard-deleted after 1 day. Key history of a client that is gone is deleted 91 days after it's gone; since 2026-11-01, at the contract reaper's horizon (see Part D). The mint rate is a product question outside this plan. |
| Contract-dependent work | A7's reuse of the contract checks and retiring `legacy_settlement_intent` go ahead now: the contract-partition review fixes are merged (`09cd98565`). |
| `search_projection` | Left as is. |
| `search_provider_stats` | Change guard only; the open hour keeps its one-minute rollup. |

## Summary

The 2026-10-23 VACUUM FULL separated main's tables into three kinds. Each
needs a different fix.

1. **Churn tables** hold a small live set that is rewritten constantly: the
   task queue, journals, probe and score tables, and the connection table.
   - Almost all of their size was dead. Vacuum fell behind.
   - Their time-ordered indexes kept pages that vacuum cannot give back.
   - The REINDEX rotation dropped them once they bloated.
   - Partitioning does not fix this. `db_maintenance` (Part A) and the write
     paths that create needless row versions (Part B) do.
2. **Append-only history that nothing deletes** is live, not bloated. Examples:
   - `provider_egress_health_history`, which has no retention;
   - `provider_work_session_event`, which is guarded against deletes;
   - `contract_close_report_evidence`, whose deletes start in January.

   Partitioning makes their retention a partition drop (Part C).
3. **Identity churn.** `network_client`, `provide_key` and
   `st_client_key_history` hold about 1.1 TB, mostly live. They grow with
   hosted window identities and need retention, not partitioning (Part D).

## Evidence (2026-10-23)

With the edges down, VACUUM FULL reclaimed 266 GB across 299 tables by 21:41Z.
The five largest tables wait for the storage expansion: `transfer_escrow`,
`transfer_contract`, `contract_close`, `st_client_key_history` and
`network_client`.

Sizes are heap, toast and indexes, before and after the rewrite. "Reclaimed"
is the difference between the two: dead rows, free space and index bloat
together.

| Table | Before | After | Reclaimed |
|---|---|---|---|
| `pending_task` | 87.0 GB | 0.6 GB | 99% |
| `finished_task` | 44.5 GB | 3.4 GB | 92% |
| `legacy_settlement_intent` | 33.6 GB | 0.0 GB | 100% |
| `network_client_connection` | 21.7 GB | 2.6 GB | 88% |
| `search_projection` | 17.1 GB | 9.2 GB | 46% |
| `device` | 12.4 GB | 1.6 GB | 87% |
| `provider_url_probe_run` | 7.4 GB | 5.4 GB | 27% |
| `search_provider_stats` | 7.3 GB | 4.3 GB | 41% |
| `network_client_location` | 7.2 GB | 2.1 GB | 71% |
| `transfer_balance` | 6.0 GB | 3.3 GB | 45% |
| `transfer_debit_journal` | 2.1 GB | 0.0 GB | 99% |
| `client_connection_reliability_score` | 1.6 GB | 0.1 GB | 94% |
| `provider_egress_probe_cycle` | 1.6 GB | 0.2 GB | 87% |
| `user_auth_attempt` | 1.0 GB | 0.0 GB | 100% |
| `audit_device_event` | 33.0 GB | 31.0 GB | 6% |
| `provide_key` | 225.6 GB | 194.7 GB | 14% |
| `provider_egress_health_history` | 134.1 GB | 130.4 GB | 3% |

Lifecycles, measured on the compacted tables:

- **`finished_task`:**
  - about 3.1M rows a day, kept about 29 hours;
  - creation to finish: p50 7 minutes, p99 11.5 hours, maximum 96 days.
    Run-once tasks keep their `task_id` when rescheduled.
- **`pending_task`:**
  - 870k rows after the 9-hour outage, almost all due;
  - the oldest task was created 2026-08-16.
- **`network_client_connection`:** about 3.2M connections a day, deleted 8
  hours after disconnect.

Settings on main (PostgreSQL 18):

- **Autovacuum:**
  - `autovacuum_max_workers = 6` (changed by reload) and
    `autovacuum_worker_slots = 16` (changed by restart).
  - Global `autovacuum_vacuum_cost_delay = 0`, so workers are unthrottled
    unless a table sets its own delay.
- **Per-table settings:**
  - On 2026-07-13, nine tables went back to the database default (v494–v502).
  - Settings were then re-added where measured:
    - `pending_task`, with a fixed threshold of 50. At default settings its
      poll query took 39% of all database time.
    - `device`.
    - 2 ms pacing for `contract_close`, `transfer_escrow`,
      `transfer_escrow_sweep` and `transfer_contract`. Three concurrent
      unthrottled vacuums of multi-hundred-GB tables had evicted the buffer
      cache under live traffic, with 130+ backends in BufferMapping waits.
  - Every other large table vacuums unthrottled.
- **`vacuum_truncate = off`** server-wide. A plain vacuum makes space reusable
  inside a table but never returns it to the filesystem.
- **Timeouts:**
  - `statement_timeout = 0` server-wide; each caller sets its own.
  - `idle_in_transaction_session_timeout = 60s`, from `postgresql.conf`.
    `migrationSetIdleInTransactionTimeout`'s database-level 5-minute setting
    is not present on main, and the file's value is stricter anyway.
  - `transaction_timeout = 0`.
- **`db_maintenance`** runs daily:
  - a REINDEX rotation that rebuilds each table once per 8 runs;
  - opt-in rebuilds of seven named contract partial indexes when bloated
    (`priorityReindexIndexes`);
  - one explicit `VACUUM (ANALYZE, SKIP_LOCKED) pending_task`;
  - a final database-wide `ANALYZE`.

  Nothing else vacuums on a schedule.
- **Dead-tuple warning (SIGNALS.md §2.4):** it fires only above 10M dead
  rows, and treats an old `backend_xmin` horizon as context, not as a trigger
  of its own.
- **Extensions:** `pgstattuple` is installed.

## Why the churn tables bloated

1. **Vacuum fell behind, or could not remove rows.**
   - Six autovacuum workers serve a database of several TB. Passes over the
     largest tables hold a worker for hours, so small tables wait.
   - A dead row is removable only after every older transaction ends. Idle
     transactions stop at 60 s, but neither statements nor transactions have
     a server-wide bound. Any long reader holds back cleanup in every table:
     - multi-minute usage and stats reads;
     - the contract orphan sweep, which never completed;
     - an operator's VALIDATE, REINDEX or dump.
2. **Time-ordered indexes keep pages vacuum cannot free.**
   - A btree page is freed only once every entry on it is dead. New keys land
     at the right edge, so a page holding one long-lived row is never reused.
   - Vacuum cannot shrink these indexes. Only a rebuild can.
   - Examples:
     - `pending_task`'s poll indexes are keyed by `available_block`, a time.
       On 2026-10-21 it had 94 GB of indexes for about 200 MB of rows
       (SIGNALS.md).
     - `finished_task_run_end_time`.
     - The connection table's time and flag indexes.
     - `transfer_debit_journal`'s age index.
3. **The rotation drops a table once it bloats.**
   - The REINDEX rotation skips tables over 16 GB
     (`DefaultDbMaintenanceMaxReindexTableBytes`).
   - It measures them with `dbMaintenanceTableBytesQuery`: heap, toast and
     indexes as they are on disk, bloat included.
   - So `pending_task` (87 GB), `finished_task` (44.5 GB) and
     `network_client_connection` (21.7 GB) left the rotation exactly when they
     needed a rebuild.
   - `dbMaintenanceSkipReindexTables` also lists `network_client_connection`
     permanently, as partition-managed per STORAGE.md. It is a plain table.
4. **Write paths make row versions they don't need.** Part B lists them:
   - updates that touch an indexed column and so cannot be HOT;
   - upserts with no change guard;
   - 32 task chains that re-arm every 2 s when idle.

A queue does not benefit from partitioning: its partitions still need vacuum,
and a partition can be dropped only once every row in it is gone.

## Part A: `db_maintenance`

### A1. Vacuum the churn tables every 5 minutes

Add a run-once task, `vacuum_hot_tables`, so only one run is active at a time.
Schedule it in `taskworker/work/maintenance_work.go` and implement it beside
`DbMaintenance` in `db_maintenance.go`.

- **Each run:** for every table on the list, `VACUUM (SKIP_LOCKED) <table>` on
  an autocommit maintenance connection. Once an hour, also ANALYZE.
  - SKIP_LOCKED keeps it from queueing behind, or cancelling, an autovacuum.
    See the 2026-10-13 note at `dbMaintenanceVacuumPendingTaskStatement`.
  - Each statement gets a 2-minute timeout, and the run a 4-minute budget.
  - A run that stops early resumes at the next table, so every table gets
    its turn.
  - Session settings changed for the run are reset before the connection goes
    back to the pool.
- **The list, from the evidence:**
  - `pending_task`, `finished_task`
  - `network_client_connection`, `network_client_location`, `network_client_handler`
  - `transfer_debit_journal`, `transfer_balance`
  - `client_connection_reliability_score`
  - `provider_egress_probe_cycle`, `provider_url_probe_run`
  - `device`, `search_provider_stats`
- **Output:**
  - Per table, the dead rows removed and the dead rows not yet removable,
    from the `VACUUM (VERBOSE)` summary through a notice handler.
    `pg_stat_progress_vacuum` does not report the second number.
  - Each table's last successful vacuum. A table skipped or timed out for an
    hour raises a warning: a vacuum that started is not one that finished.
  - Rows not yet removable mean the horizon (A6) is the problem. The task
    then logs the oldest holder instead of vacuuming harder.
- **Retire the daily step:** remove the `pending_task` vacuum from
  `DbMaintenance`. This task supersedes it.
- **Tests:**
  - a locked table followed by an eligible one: the skip must not stall the
    run;
  - a statement that times out on every run: the warning fires, and later
    tables still get their turn;
  - a pinned horizon: rows are reported as not yet removable, and the holder
    is logged.

An explicit vacuum does not need an autovacuum worker, so a pass over a large
table can no longer starve these tables. Compact, they are each under 10 GB,
so a pass over all of them takes seconds. A plain vacuum stops the heap from
growing, but does not shrink a time-ordered index (A2).

Implemented (2026-10-24): `VacuumHotTables` (`db_maintenance_hot_vacuum.go`),
run by the run-once chain `vacuum_hot_tables`
(`taskworker/work/maintenance_work.go`), armed by `InitTasks` and in the
subnet-operator workload.
- Each run gives the 12 tables a turn in order with
  `VACUUM (SKIP_LOCKED, VERBOSE, SKIP_DATABASE_STATS)`, adding ANALYZE once a
  table's last one is an hour old, on a direct maintenance session.
  `statement_timeout` is the smaller of 2 minutes and what is left of the
  4-minute budget, set per statement and reset before the session goes back to
  the pool; a session that cannot be reset is discarded.
- The resume table, each table's last finished vacuum and analyze, and the last
  index pass travel in the task arguments. A timed-out table gives way to the
  next; a statement the budget cut short keeps its table's turn.
- The VERBOSE summaries arrive through a per-connection notice dispatcher that
  only the maintenance pool installs (`db_notice.go`).
- A table with no finished vacuum for an hour logs a warning and counts
  `urnetwork_db_hot_vacuum_stale_total`; every turn counts
  `urnetwork_db_hot_vacuum_attempts_total` by outcome.
- At 10,000 rows not yet removable in a table, the run logs the oldest holder of
  each kind (session, slot `xmin`, slot `catalog_xmin`, prepared transaction) by
  pid, application name, state and ages only.
- `DbMaintenance` no longer vacuums `pending_task`.
- Deviations: `SKIP_DATABASE_STATS` is added, since the database-wide frozen-xid
  update scans `pg_class` and waits for a lock SKIP_LOCKED does not skip, and
  autovacuum keeps it current. The summaries are matched in English, so a
  translated `lc_messages` shows as every table going stale.

### A2. Rebuild a churn table's bloated indexes

The priority rebuild already does the right thing for seven contract indexes:

- it measures each index against its estimated compact size
  (`dbMaintenanceEstimateBtreeBytes`);
- it runs `REINDEX INDEX CONCURRENTLY` once an index is at least twice that
  size (`dbMaintenancePriorityIndex.bloated`).

It is off unless `db_maintenance.yml` sets `priority_reindex_enabled`.

Extend it to every index of the A1 tables:

- Measure on the hot-vacuum task's hourly pass. Rebuild indexes that are at
  least 2× their compact estimate and have at least 64 MB to reclaim, so tiny
  indexes are not rebuilt every hour.
- **On by default for this list.** A compact churn table's rebuild takes
  seconds. The large contract indexes keep their opt-in.
- **Same safeguards as the rotation:**
  - wait for the table's lock without queueing (`dbMaintenanceAwaitTableUnlocked`);
  - defer under load or long transactions (`dbMaintenanceDeferReason`);
  - drop `_ccnew` debris after an interrupted rebuild.

Implemented (2026-10-24): the hot vacuum's hourly pass
(`dbHotVacuumRun.rebuildBloatedIndexes`).
- It measures every valid index of the 12 tables, each leaf of a partitioned
  one on its own (`dbMaintenanceTableIndexSizes`), and rebuilds those at 2× their
  compact estimate with 64 MiB to reclaim: on by default, most reclaimable first,
  at most 3 a pass, within what is left of the run budget.
- Guards: the load guard (a transaction older than a minute defers the pass, and
  the next run retries it), a skip while the table is vacuumed,
  `dbMaintenanceAwaitTableUnlocked` through `dbMaintenanceRunReindex`, and debris
  dropped before and after each rebuild, on a detached context after a failure.
- An index on a heap over 8 GiB, which a rebuild may not read twice within the
  budget, is left to the rotation. The seven priority indexes keep their opt-in.
- Every REINDEX (rotation, priority and hourly) runs under
  `WithoutTransactionTimeout` (`db_transaction_timeout.go`, whose
  implementation `feat/pm-horizon` owns).

### A3. Fix the rotation's size bound and skip list

- **Bound:** measure what a rebuild reads and writes:
  - the heap and toast it scans;
  - the estimated compact size of the indexes it builds.

  Not the current index sizes, which the rebuild throws away. A table then
  stays eligible while it is bloated.
- **Skip list:** remove `network_client_connection` from
  `dbMaintenanceSkipReindexTables`. It is 2.6 GB compact, and its indexes are
  on the A2 list as well.
  - Keep the partitioned families (`client_reliability`, the contract tables).
  - Keep `network_client` and `network_client_location_reliability` until
    Parts B and D shrink them.
- **Comments:** the skip list's comment and the one in `db_migrations.go`
  still plan "a one-time pg_repack". Replace both with the owner's rule: a
  maintenance-window VACUUM FULL until PostgreSQL 19, then its built-in online
  compaction (A4).

Implemented (2026-10-24):
- `dbMaintenanceTableBytes` is the heap and toast (`pg_table_size`) plus each
  index's compact estimate, or its size on disk when it has none (not a btree,
  or never vacuumed or analyzed).
- `network_client_connection` left `dbMaintenanceSkipReindexTables`, and the
  monitor's `db-maintenance-legacy-reindex` pattern no longer pages on it.
- Both comments now state the owner's rule.

### A4. Measure bloat now; compact online after PostgreSQL 19

- **Measure weekly, under a time budget:**
  - **Heap:** `pgstattuple_approx` for tables under 50 GB. It skips
    all-visible pages but reads every other page, so a heavily updated table
    still costs a scan. Resume next week where the budget ran out, and record
    the share scanned.
  - **Indexes and TOAST:** measured separately. `pgstattuple_approx` covers
    only the relation it is given. Indexes use the btree estimate the
    priority rebuild already uses.
  - **Tables over 50 GB:** the statistics estimate the 2026-10-23 driver used
    (live rows × average width, against heap size).
  - Subtract the free space a fillfactor leaves on purpose.
  - Keep the raw measurements, so thresholds can be checked against them.
- **Monitor:**
  - Add a bloat signal that scales with table size: reclaimable share, or
    dead rows against live rows.
  - The §2.4 warning starts at 10M dead rows. A queue of a few hundred live
    rows stays under that while its indexes grow to 94 GB.
- **Until PostgreSQL 19:**
  - A1–A3 and Part B stop new bloat.
  - Existing heap bloat is reused in place, or removed in a maintenance window.
  - Nothing external (owner decision).
- **After the upgrade, `REPACK (CONCURRENTLY)`.** The PostgreSQL 19
  documentation sets the requirements for running it on main:
  - **Disk:** room for a copy of the table and all its indexes, plus every
    change made during the run, which it stores on disk separately. Add the
    WAL of the copy, beyond the disk reserve.
  - **Horizon:** it counts as one long transaction for its whole run, so it
    holds back cleanup in every other table: the horizon A6 bounds. Watch its
    `backend_xid`.
  - **Visibility:** it is not MVCC-safe. Once it commits, a transaction whose
    snapshot predates the run sees the table as empty. `server.Tx` defaults to
    REPEATABLE READ, so any application transaction that outlives a run and
    first reads the table after the swap is exposed.
  - **Locks:** SHARE UPDATE EXCLUSIVE for most of the run, so no vacuum or
    concurrent index build on that table meanwhile. Then ACCESS EXCLUSIVE for
    the swap. Concurrent DDL can make it fail.
  - **Eligibility:** not a partitioned parent (only its leaves), and not a
    table without a primary key or an index-based replica identity. It runs
    outside a transaction block.
  - **Replication:** it captures changes with logical decoding through a
    replication slot (`max_repack_replication_slots`). Confirm what it needs
    from `wal_level` at the upgrade.

  Pin the release's behavior at the upgrade. Then define eligibility,
  headroom, lock and runtime bounds, cancellation and retry, and horizon
  monitoring while it runs.

  Start by reporting candidates for an operator. Because of the visibility
  hazard, run it with the application drained, or only on a table that no
  long REPEATABLE READ transaction reads. Automate only after that: one table
  at a time, under the rotation's load deferrals, with its own budget apart
  from routine vacuum.
  - **Decided (2026-10-24): deferred.** PostgreSQL 19 is at least a month
    away, so compaction and any automation of it wait for the upgrade. The
    measurement and the bloat signal above are built now.
- **Hand-off:** a table over 50 GB with persistent bloat goes to Part C or D,
  not to repeated compaction.

**Implemented (2026-10-24): the measurement and its signal.** No compaction.
- **Measurement:** `MeasureDbBloat` (`db_bloat_measure.go`) runs as the weekly
  run-once chain `measure_db_bloat` (`taskworker/work/db_bloat_measure_work.go`),
  at Sunday 12:00 UTC, away from the rotation's slots.
  - Startup seeds the chain only when it has no task, so a deploy never pulls
    a scheduled run forward. A new chain runs 10 minutes after its deploy.
  - Each week's first run records the catalog pass: every index, TOAST indexes
    included, against `dbMaintenanceEstimateBtreeBytes`, and each heap or TOAST
    relation that is not scanned against the statistics estimate.
  - Then heap and TOAST relations under 50 GB are scanned with
    `pgstattuple_approx`, by table name from a cursor, under a one-hour weekly
    budget. A run that spends it leaves the cursor for next week.
  - Each scan is bounded at 10 minutes, below A6's 15-minute horizon warning,
    on a maintenance session exempt from `transaction_timeout` (a minimal
    `WithoutTransactionTimeout`; A6's version replaces it). The rotation's load
    check (`dbMaintenanceDeferReason`) defers it, with the priority rebuild's
    one-hour age bound, since a scan waits for no snapshot. A deferral retries
    the same week an hour later.
  - A scan that times out or fails gets the statistics estimate. A scan
    refused for privilege ends the scans: the rest of the cycle gets the
    statistics estimate too.
- **Raw rows:** `db_bloat_measurement` (new migration), one row per relation
  and run, with the method, the fallback reason, the scanned share, the
  pgstattuple fields, the estimate's inputs and the heap's dead and live
  counters. The task deletes rows after 90 days.
- **Choices beyond the text:**
  - Relations under 1 MiB are not measured.
  - A TOAST relation's statistics estimate is its chunk count at four chunks a
    page, an upper bound on its compact size.
  - Reclaimable bytes are capped at the relation's size.
- **Signal:** SIGNALS.md §2.4k, `table-bloat` (`monitor/signal_table_bloat.go`),
  hourly.
  - It warns when a relation has at least 5 GB and half its current size
    reclaimable, per its newest measurement, less any shrink since.
  - The 94 GB queue under the 10M dead-row line is its fixture test.
  - A missing, empty or 9-day-stale table is `table-bloat-unobservable`.
- **Ops step, not applied:** on main, as a superuser:
  `GRANT pg_stat_scan_tables TO <the role pg_maintenance.yml connects as>;`
  - Until then, unless that role is a superuser, every heap gets the
    statistics estimate with reason `pgstattuple-no-execute`.
  - Check: `SELECT has_function_privilege('pgstattuple_approx(regclass)',
    'EXECUTE');` as that role returns true.

### A5. Autovacuum pacing, then capacity

More unthrottled workers would repeat the July buffer-cache eviction. So
change the pacing first, then add workers:

1. **Pacing:**
   - Set the global `autovacuum_vacuum_cost_delay` back to 2 ms, the
     PostgreSQL default.
   - Raise `autovacuum_vacuum_cost_limit` so the shared budget still keeps up.
   - Give the A1 tables `autovacuum_vacuum_cost_delay = 0` per table, as
     `pending_task` and `device` have.

   Every large table then vacuums paced by default, including those that set
   nothing today: `network_client`, `st_client_key_history`, `provide_key`,
   `provider_work_session_event` and `contract_close_report_evidence`.

   After the change, watch anti-wraparound progress on the large tables:
   `age(relfrozenxid)` against `autovacuum_freeze_max_age` (200M).
2. **Workers:** raise `autovacuum_max_workers` from 6 to 10–12. This is a
   reload, since `autovacuum_worker_slots` is already 16.
3. **Thresholds:** give the A1 tables fixed thresholds:
   - `autovacuum_vacuum_scale_factor = 0` and
     `autovacuum_vacuum_insert_scale_factor = 0`;
   - base thresholds near their hourly churn.
4. **Memory:** set `autovacuum_work_mem` to 1 GB. Today each worker inherits
   `maintenance_work_mem`, 2 GB.

A setting change alone doesn't show it worked. Judge the result by measured
pass durations, dead-row growth, wraparound margin, and whether the A1 tables
keep finishing their vacuums.

Check each table's trigger arithmetic too. A table qualifies once its dead
rows pass min(`autovacuum_vacuum_max_threshold`, base threshold + scale factor
× rows). At scale 0.2, the 100M cap applies to every table over 500M rows, so
raising a large table's base threshold alone changes nothing.

**Decided (2026-10-24): code it, apply later.** The global pacing, worker count
and memory go into the PostgreSQL config that `playbook-dbs.yml` manages. The
A1 per-table settings go into a task beside it. Both sit behind their own tag,
so nothing changes until the owner runs that tag, as a trial after the storage
expansion with the §2.4 signals watched.

Implemented (2026-10-24), coded and not applied: xops branch
`feat/pm-autovacuum`. One `playbook-dbs.yml` block, tagged `never` and
`autovacuum_tuning`, does both parts. It reloads PostgreSQL and never restarts
it.

- **Global settings:** in `autovacuum-tuning.conf`, which `postgresql.conf`
  now includes last (`include_if_exists`). Its `conf.d` comes before the
  file's own settings, so a drop-in there could not replace them.
  - `autovacuum_vacuum_cost_delay = 2ms`.
  - `autovacuum_vacuum_cost_limit = 320`: 160,000 cost units a second,
    shared by the workers on tables without cost settings.
    - That covers one vacuum at the fastest read pace seen (network_client on
      2026-10-13: 38,700 blocks a second, 77,400 units at 2 a block read).
    - It also covers, at the same time, what all of autovacuum dirtied on
      2026-10-19 (34 MB/s: 4,150 blocks a second, 83,000 units at 20 a block
      dirtied).
    - Left unset, the limit would be `vacuum_cost_limit`'s 200.
  - `autovacuum_max_workers = 10`. That is within the 16 slots, so a reload
    applies it, and it is the most workers whose 256 MB vacuum rings stay
    within 1% of shared_buffers.
  - `autovacuum_work_mem = 1GB`: ten workers hold at most 10 GB, less than
    six held at 2 GB.
- **Per-table options:**
  - The block applies them with psql on the database host: one `ALTER TABLE
    ... RESET (...), SET (...)` for each table whose options differ.
  - It sets `lock_timeout = 500ms`, which is under `deadlock_timeout`, so
    the ALTER never cancels an autovacuum. It retries on lock timeouts only.
  - Every A1 table gets `autovacuum_vacuum_cost_delay = 0` and both scale
    factors 0.
  - The thresholds use the low end of each table's churn estimate.

  | Table | Dead rows / inserts an hour | Vacuum / insert threshold |
  |---|---|---|
  | `finished_task` | 129k / 129k | 130,000 / 130,000 |
  | `network_client_connection` | 0.3-0.8M / 150-400k | 300,000 / 150,000 |
  | `network_client_location` | 0.15-0.4M / 150-400k | 150,000 / 150,000 |
  | `transfer_balance` | ~50k / ~1M a day, in one burst | 50,000 / 40,000 |
  | `provider_url_probe_run` | 0.26-0.53M / 86-177k | 260,000 / 85,000 |
  | `device` | ~40k / ~40k | 40,000 / 40,000 |
  | `search_provider_stats` | 1.7-2.4M / 30-40k | 1,700,000 / 30,000 |
  | `pending_task` | 0.28-0.35M / 129k | 50 (measured, kept) / 1,000 |
  | `network_client_handler` | 12-16k / ~0, 25 live rows | 50 / 1,000 |
  | `transfer_debit_journal` | 1.4-2.5M / 0.7-1.3M, 582 live rows | 50 / 1,000 |
  | `client_connection_reliability_score` | 0.45-0.6M / 15-60k (a guess), ~0.3M rows | 60,000 / 60,000 |
  | `provider_egress_probe_cycle` | 0.34-0.7M / ~0, 132k rows | 25,000 / 25,000 |

- **Ordinary deploys:** they never install or remove the file. While the
  file is present, the ordinary verification expects
  `autovacuum_max_workers` from it.
- **Verification, under the tag:** the four settings and
  `autovacuum_worker_slots` as new bringyour sessions see them, and each
  table's options after the change.
- **Revert:** `-e autovacuum_tuning_revert=true` removes the file and gives
  each table back the options the server's migrations gave it, then verifies
  the `postgresql.conf` values and those options.
- **To run:**
  1. Deploy `postgresql.conf` with its include line (`run-dbs.sh
     --postgresql-config-only`). That is a reload that changes no setting and
     logs "skipping missing configuration file". The trial refuses to start
     until the live file includes its own.
  2. Dry run: `run-dbs.sh --tags autovacuum_tuning --check --diff`. It
     reports each table option it would change.
  3. Apply: the same command without `--check`.
- **Deviations:**
  - Five A1 tables keep a trigger at or before the one the defaults give them
    now, fixed, rather than an hour of churn. For each, an hour of churn is
    more than its live rows, so an hourly trigger would let it grow to
    several times its size whenever A1's 5-minute vacuum lapses. Vacuuming
    them takes about a second. `pending_task` keeps its measured 50.
  - `network_client`, `provide_key` and `network_client_location_reliability`
    set `autovacuum_vacuum_cost_delay = 0` themselves: the 2026-07-14
    re-add migrations did it, so the "set nothing today" above does not hold
    for the first two. The global 2 ms would not pace them, so the trial
    removes their own delay.
  - The four contract tables get a per-table `autovacuum_vacuum_cost_limit =
    200`, the pace they have run at since July. Without it, their own 2 ms
    delay would run at the raised global limit, 1.6 times faster.
- **Assumptions:**
  - A1's `vacuum_hot_tables` runs on main before the trial. The hourly
    thresholds then back it up rather than replace it.
  - The contract tables are not cut over to partitions yet. A partitioned
    parent takes no autovacuum options, so the per-table step would fail at
    it, and the play would stop before verifying.
- **Once the trial is accepted:**
  - The per-table options become a `db_migrations.go` migration, appended as
    the July ones were.
  - The global settings move into `postgresql.conf`.
  - The trial file, its include line and the block go.
- **Tests:** `main/ansible/tests/test_postgresql_autovacuum_tuning.py` pins:
  - the `never` gating, through `ansible-playbook --list-tasks`;
  - the values and their derivations;
  - reload-only;
  - the rendered SQL, the lock-timeout retry and check mode;
  - both verifications and the ordinary deploy's verification.

  The rendered statements were also run on PostgreSQL 18.4: apply, verify,
  revert and verify, keeping options the trial does not manage.

### A6. Bound the transaction horizon

- **Timeout:** set `transaction_timeout` for the application role, for example
  `ALTER ROLE bringyour SET transaction_timeout = '15min'` (PostgreSQL 17+).
  - It applies only to new sessions. The pools keep a connection up to 8
    hours plus 15 minutes of jitter (`db.go`), so recycle them, then check
    `SHOW transaction_timeout` through both the application and maintenance
    pools.
  - It ends the session, not only the statement. Check that callers roll
    back, reconnect and retry correctly.
- **Exemptions per operation, not per pool:**
  - The maintenance pool also carries ordinary application work
    (`MaintenanceTx`, `MaintenanceDb`).
  - So a long maintenance operation raises the timeout for its own session
    only, and gets its own horizon alarm.
- **Before setting it:** inventory the long readers.
  - Callers that set `statement_timeout` are in `task/`, `taskworker/`,
    `stmonitor/`, `bringyourctl/` and the maintenance code.
  - A reader longer than the bound either moves to the replica once one
    exists, or pages its work, as CloseExpiredContracts does.
- **Monitor:** make an old horizon a signal of its own in SIGNALS.md §2.4,
  instead of only context for the dead-tuple warning.
  - Warn at 15 minutes; page at 1 hour.
  - Count every holder of the horizon:
    - sessions (`backend_xmin`, `backend_xid`);
    - replication slots;
    - prepared transactions.

    If slots or prepared transactions are unused on main, confirm that
    instead.
  - Name the holder, ranked as §2.4 already ranks horizon candidates.
- **Decided (2026-10-24): 15 minutes,** set once the inventory confirms that
  every request and task path fits.

Implemented (2026-10-24): the bound, the exemptions the inventory below
calls for, and the horizon signal.

- **The setting.** A code migration
  (`20261024_set_application_transaction_timeout`,
  `migrationSetApplicationTransactionTimeout` in `db_transaction_timeout.go`)
  runs `ALTER ROLE CURRENT_USER IN DATABASE <db> SET transaction_timeout =
  '15min'` once through each pool, so it bounds the role the main pool's
  PgBouncer servers run as and the maintenance pool's role. Each pool names
  only the role it connects as, so no role name is written in code or logged;
  an ordinary role may set its own default without CREATEROLE.
  - A role default in this database, not `ALTER DATABASE`: a database
    default would also bound the operator's `postgres` sessions. A superuser
    role is skipped, with a log line, for the same reason.
  - Unaffected unless they set it themselves: `postgres` and every other
    role, other databases, physical replication (a walsender returns from
    `InitPostgres` before it reads role settings), autovacuum (it forces 0),
    and pg_dump (17 and 18 run `SET transaction_timeout = 0` against a 17+
    server, and pg_restore emits it). The logical backup runs as `postgres`
    anyway.
  - The monitor's migration contract checks that an ordinary role carries
    the default in the database, so a lost default is drift, as the
    2026-08-13 database-level idle timeout went missing on main. The contract
    names the migration by its id (`server.CodeMigrationVersion`), never a
    number.
- **PostgreSQL 18, checked on 18.4:**
  - The timer is armed when a transaction starts, with the value then in
    effect, and ends the session with FATAL 25P04; one autocommit statement
    is covered too.
  - Inside a transaction a positive value leaves a running timer alone, zero
    disarms it, and a positive value set after that arms a new timer counted
    from then.
  - REINDEX and CREATE INDEX CONCURRENTLY and VACUUM get a fresh timer for
    each internal transaction.
- **A transaction the bound ends** fails at once with its cause. 25P04 is
  never rerun, at a statement or at commit, is not taken for a retryable
  connection error, and the pool destroys the dead session. Wire tests pin all
  three; database tests repeat the statement and autocommit cases on both
  pools.
- **Exemptions, per operation:**
  - `WithoutTransactionTimeout(ctx, conn, callback)` lifts the bound for one
    maintenance session and restores the default when the callback returns or
    panics, on a context detached from ctx.
    - It refuses a main pool session (a session SET through the transaction
      pooler would reach other clients). Maintenance pool sessions are marked
      direct when they connect.
    - Inside an explicit transaction it refuses as well: a RESET there could
      not restore that transaction's deadline, and a rollback would undo it.
      A whole transaction is exempted from inside instead (next point).
    - A session it cannot restore (closed, busy, left in a transaction, or a
      failed RESET) is closed, so the pool destroys it. A nested call keeps
      the outer exemption.
  - `SetTransactionTimeoutInTx(ctx, tx, bound)` replaces the bound for the
    rest of one transaction, also on the main pool: zero lifts it, and a
    positive bound disarms the running timer and arms a new one.
  - A source test enforces that a statement list lifting statement_timeout
    lifts the transaction bound too, and that each exemption in the table
    below stays wired; operations of the A1-A4 and A7 branches are checked
    once their files are present.

The long-reader inventory (2026-10-24). "Fits" means no single transaction or
statement approaches 15 minutes; an exempted operation keeps its own bound
(its task's MaxTime, whose cancel reaches a direct session, or a statement
bound) and §2.4l warns while it holds the horizon.

| Path | What it does | Typical / maximum | Disposition |
|---|---|---|---|
| `/stats/providers*`, provider and overview stats routes | Main pool statements over contracts, payouts and intervals, no statement_timeout | seconds; unmeasured, cancelled by the 2-minute fill or nginx's 30 s upstream timeout | fits; the bound is now their server-side backstop (alt has no balancer); replica later |
| Location directory load | One statement over the valid, connected location reliabilities (about 53M rows) | seconds to minutes; unmeasured | fits; replica later |
| Search sync, leaderboards, transfer stats, verify, prober and provider-work routes | Paged or bounded reads | seconds | fits |
| Subnet epoch census (`st_epoch_close`, `st_ledger_v2_step`, `st commit`, `st payout-dry-run`) | One statement reads the epoch's live and archived work in one snapshot | 195-419 s for the 24-hour epoch 0; 30-55 min projected for a 7-day epoch | exempted per session: a direct maintenance session (it ran on the main pool); replica later |
| Payment plan (`Payout`, `payouts plan`) | One transaction per 4-day slice | 1,121 s (2026-08-31) to over 3 h (2026-09-27) before the October rewrites; unmeasured since | exempted per transaction; measure, then smaller slices |
| `UpdateClientLocationReliabilities`, `UpdateClientReliabilityScores`, `UpdateNetworkReliabilityWindow` | One transaction each over every client; the network window widens after a rollup stall | whole runs 701-1,356 s with every lookback in one transaction before the checkpoints; unmeasured per transaction since | exempted per transaction at the checkpoints' 2-hour ceiling; page the window later (cap it per run) |
| Reliability running-window checkpoints | Plan, 30-block reads, apply | reads about 10 s | paged; keep the role's bound |
| `IndexSearchLocations` | One transaction re-indexes changed location search values | short; a full re-index after a search-format change, unmeasured | exempted per transaction |
| `db_maintenance` rebuilds (rotation, priority, A2 hot indexes) | REINDEX CONCURRENTLY on a discarded session, 2-hour statement bound | rotation phases 0.5-2 min, waits up to 10 min; priority passes read 421-588 GB of heap, 20-65 min each | exempted per session |
| `db_maintenance` debris drops, final ANALYZE; A1 hot vacuum | 10 s lock waits; one transaction per table (468.7 s for the whole database); 2-minute VACUUM statements | seconds to minutes | fits |
| A4 bloat scan (`dbBloatScanRelation`) | pgstattuple_approx under its own statement bound | minutes | exempted per session |
| Partition maintenance: create, drop, archive and evidence batches; contract, `client_reliability` and `network_ping` families | 5 s locks, 60 s statements, 10k- and 5k-row batches | seconds | fits / paged |
| Partition ANALYZE of closed leaves and parents | ANALYZE with statement_timeout 0 | 1-5 min each; a legacy leaf longer | exempted per transaction (on main, `partitionRegistryAnalyze` still needs the lift) |
| `CloseExpiredContracts` | Keyset pages of 256, one short transaction per contract, cursor checkpoint | seconds per page | paged (the model) |
| `RemoveCompletedContracts`, orphan sweeps, close-evidence retention, net-escrow reconcile, flush and settlement chains, client reap, rollups, `TaskCleanup`, audit retention | 1k-50k-row batches, each committed | seconds per batch | paged |
| `RemoveOldClientLocationReliabilities` | One unbatched DELETE on the 132 GB table, MaxTime 2 min | under its MaxTime | fits (Part B batches it) |
| `RefreshFreeTransferBalances`, `CheckFreeTransferBalances`, `refresh-transfer-balances` (free grant) | Pages of 5,000 networks, one transaction per page, the day's cursor in `transfer_balance_grant_progress` (until 12-22 one transaction for the whole day, which ran past 20 minutes) | seconds per page | paged |
| `SweepProviderAuditEvents`, `DeriveLocations` ingest cursors, `RebuildPointsLeaderboard`, `ExportStats` | One transaction or statement each | 60-80 s (`ExportStats`); the others unmeasured, estimated minutes | fits; §2.4l shows any that do not |
| Tasks with MaxTime of 15 minutes or less; claims, heartbeats, startup scheduling | Bounded by deadline-derived statement timeouts | seconds | fits |
| stmonitor | Its own observer role, 60 s budgets | under 60 s | fits; not an application role |
| `db migrate` | One transaction per SQL migration; online migrations' concurrent builds; code migrations | seconds; a concurrent build on a large table takes hours | online migrations exempted per session; a long SQL migration starts with `SET LOCAL transaction_timeout = 0` |
| `db vacuum` (`VacuumFullAllTables`) | VACUUM FULL table by table | hours on large tables | exempted per session (its own discarded session; its settings no longer return to the pool) |
| `db audit --fix`, `db backfill-sweep-destination-id` | A plain index build or validating constraint per transaction; 50k-row batches that full-scan the 101 GB sweep heap | minutes to hours; 4-11 min a late batch | exempted per transaction |
| `model migrate contract-partition` (prepare, finalize, rollback) | VALIDATE of the legacy bounds, ANALYZE ONLY of the parents, foreign key validations | hours for the four large tables | exempted per transaction; the printed manual VALIDATE runs as `postgres` |
| `model migrate client-reliability-partition`, `model upgrade-client-reliability-index` | Copies, a one-shot index build, the swap; per-partition concurrent builds | hours (dormant: already partitioned); 3-15 min a partition | exempted per transaction / per session |
| `model migrate provider-egress-health-partition` (C2) | Chunked copy, counts and missing rows; a swap with 60 s statements | minutes | exempted per session (the copy, the swap's unlocked pre-check, missing rows); the locked swap fits |
| `stats backfill`, `stats migrate-202608` | One main pool transaction each over the retained windows | hours | exempted per transaction |
| `db backfill-contract-reap-time`, `db sweep-orphans`, `db scrub-client-addresses`, `payouts sn-reconcile`, `model migrate provide-mode`, `refresh-transfer-balances` | Batched or per-item statements | seconds to minutes; late OFFSET blocks and sn-reconcile on payments with millions of sweeps unmeasured | fits |
| Logical backup (pg_dump, Sunday and Thursday) | One snapshot for 14+ hours, as `postgres` | 14+ h | unaffected by the bound; §2.4l pages on it after an hour; replica later (or physical base backups only) |

Rollout, after `db migrate` applies the migration:

1. Recycle the pools. Restart the services, or wait for the pools' connection
   lifetime (8 hours plus up to 15 minutes by default). The main pool's
   sessions are PgBouncer's servers, which keep the old default until they
   reconnect: run `RECONNECT bringyour` on each PgBouncer instance, or wait
   for `server_lifetime` (3600 s).
2. Verify through both pools: `SHOW transaction_timeout` as the application
   role through PgBouncer (6432) and directly (5432) reads `15min`. As
   `postgres`, no session of the application roles predates the migration:
   `SELECT count(*) FROM pg_stat_activity WHERE usename = <role> AND
   backend_start < <time the migration ran>` reads 0. `bringyourctl db
   migrate` logs which pools' roles it set, without their names.
3. Watch §2.4l (`transaction-horizon`) and the task canaries for 25P04
   failures in the first days. A path the inventory missed fails fast with
   `terminating connection due to transaction timeout` and its task's own
   retry policy; it is fixed by paging it or by one of the two exemptions.
4. To roll back, `ALTER ROLE <role> IN DATABASE bringyour RESET
   transaction_timeout` for each role, then recycle as in step 1. The
   monitor's contract then reports drift until a migration retires it.

Monitor: §2.4l (`transaction-horizon`, `monitor/signal_transaction_horizon.go`)
warns once the oldest horizon is 15 minutes old and pages at an hour,
counting sessions, replication slots and prepared transactions (the last two
even when there are none) and naming the holder as §2.4 ranks horizon
candidates, without statement text, application names, client addresses, role
names or prepared-transaction identifiers. On main slots and prepared
transactions are unused: `max_prepared_transactions` is 0, `wal_level` is
replica, and the base backup's slot holds WAL, not an xmin; the census
catches a future one.

Deviations:

- The signal is §2.4l: §2.4k is A4's bloat signal.
- No per-pool metric of the effective value: the only per-connection hook
  is the pools' startup path, whose failure cleanup is deliberately bounded,
  and a query added there could fail connection construction. The rollout's
  `SHOW` and `pg_stat_activity` checks cover it.
- The census moved from the main pool to a maintenance session, and
  `VacuumFullAllTables` to a discarded session of its own.
- The payment plan, the reliability transactions and the census are
  exempted, not paged: their runs since the October rewrites are unmeasured,
  and the bound ending them would end payouts and reliability scoring. §2.4l
  will measure them; page each once it does.

### A7. One partition maintenance registry

Partitioned families today and after this plan:

- `client_reliability` (`MaintainClientReliabilityPartitions`);
- `network_ping` and its tallies: daily by `create_time`, GEOMAP §5.7
  (`model/network_ping_model.go`);
- the contract tables (`MaintainContractPartitions`);
- C2, and later C3–C6.

They share one shape: create partitions ahead, analyze each once its range
closes, drop expired partitions once their preconditions pass, and stay out of
the REINDEX rotation.

Move them into one registry beside `db_maintenance`. Each table declares:

- its key, granularity and how far ahead to create partitions;
- its retention, or "never drop";
- its drop precondition: none for logs, the contract checks for contracts;
- an optional archive step before a drop.

The registry keeps each family's own rules:

- late writes into old ranges;
- leaves that keep changing after their range closes. They need analyzing
  again, and may need index rebuilds, as the contract legacy leaf's priority
  indexes do;
- families that are never dropped;
- the contract checks, as completed by the contract-partition review fixes
  (`09cd98565`): rollback under its locks, and the row reaper's payment
  guards in retirement.

It also needs, for every family:

- **Canonical bounds:** daily partitions start at 00:00 UTC and weekly ones at
  Monday 00:00 UTC, as the contract weeks do, so a range never straddles two
  partitions.
- **Parent statistics:** autovacuum never analyzes a partitioned parent, so
  the registry analyzes each parent on a schedule, not only each leaf.
- **Create-ahead on its own cadence,** apart from slow archive or compaction
  work, and catching up after downtime. An outage must not leave an insert
  with no partition.
- **A drop that rechecks its precondition** in the same transaction that
  detaches the partition.
- **Resume state,** so an interrupted pass continues where it stopped.

A new family does not wait for the registry. It ships with its own
maintenance, as C2 would, and moves into the registry later.

The monitor's runway and blocked-retention probes then cover every registered
table, not only contracts.

**Decided (2026-10-24): build it now, including the contract family.** The
contract-partition fixes are merged.

**Implemented (2026-10-24):** `db_partition_registry.go` (package `server`),
API documented in its file comment. A family registers one static
declaration (`RegisterPartitionFamily`): tables, key and key kind (utc
timestamp, uuid id through `contract_id_floor`, epoch minutes), daily or
weekly granularity, ranges ahead, retention or never-drop, DEFAULT and
legacy partitions (`KeepLegacyPartition` for never-dropped legacy), an
opt-in GUC the drop transaction sets (`DropGuardSetting`), and hooks for its
own rules (`CreateFrom` for late writes, `CreateLeaf`, `RangeExpired`,
`DropFence`, `DropPrecondition`, `Archive`). The registry gives canonical
bounds and names, create-ahead with catch-up in one pass (`EnsureRunway`,
and `EnsureRangeFor` for a writer), parent `ANALYZE ONLY` once per range
period and closed-leaf analyze, the guarded drop (guard, fence, every
detach, the precondition again on the detached leaves, the drops, in one
transaction) and the retirement pass, with resume state in the task
arguments. Two chains drive every family: `maintain_partition_runway` every
10 minutes, apart from archive work, and `maintain_partition_retention`
every 15. Families moved in, keeping their tasks and rules: contract (its
task creates, analyzes and drops through the registry; the archive, evidence
deletes and cutover guard unchanged; `contractWeekBlocker` is the drop
precondition, with the legacy settlement intent check still one block),
`client_reliability` (runway from the retention cutoff; drops unchanged)
and `network_ping` with its tallies (registered by the controller, which owns
the keep timeout; its sweep unchanged). Added for all three, as planned:
parent statistics and the separate runway cadence. db_maintenance skips the
parents and leaves of `ReindexExempt` families (contract, client_reliability,
the C2 history); network_ping keeps its rotation place as before. Monitor:
§2.4p `partition-runway` and §2.4q `partition-retention-blocked` watch every
family whose declaration names no dedicated probe (client_reliability and
the C2 history); the contract family names §2.4h/§2.4i and network_ping
§2.19c, and a test holds every family to exactly one probe of each.
`CutoverTables` keeps a cutover's staged and old tables out of db audit.
Deviation: the existing families keep their own drop code (the contract's
goes through the registry's guarded drop); network_ping keeps its own
planner, whose coverage counts only finite bounds.

## Part B: write paths

The changes below stop row versions from being written in the first place.
Each one is small, and each needs a test.

| Table | What writes the dead versions | Change |
|---|---|---|
| `pending_task` | A running task's heartbeat, every 10 s, rewrites `release_time` (`task/task.go:refreshTaskTimestampLeases`). That moves the generated `available_block` column, which is in both poll indexes, so every heartbeat is non-HOT: about 720 versions for a 2-hour task. | Write `claim_time` every heartbeat. Extend `release_time` only when less than half the lease remains: the claim's session advisory lock guards live ownership, and `release_time` only bounds crash recovery. Fillfactor 50–70. |
| `pending_task`, `finished_task` | 16 `flush_transfer_debits_*` and 16 `flush_legacy_settlements_*` chains re-arm every 2 s even when they find nothing. That is at least 16 completions a second, about 1.4M `finished_task` rows a day, each also a `pending_task` insert, claim and delete. The legacy queue is empty. | Back off an idle chain from 2 s to 30 s, and have the enqueue path kick its shard's chain (`KickTasks`) so latency stays low when work arrives. Stop the legacy chains when that table retires. |
| `network_client_connection` | Disconnect flips `connected`, which is in five indexes: a non-HOT update writing six index entries. About 97% of rows are closed and waiting out the 8 hours, and all of them sit in the indexes the open-row reads use. | Partial indexes for open rows: `(client_id, extender_id) WHERE connected`, `(client_address_hash) WHERE connected`, keep `(handler_id) WHERE connected`, and add `(disconnect_time) WHERE NOT connected` for the reaper. The hot indexes then hold about 90k entries instead of 3.3M. Check that each reader's predicate matches. |
| `network_client_location_reliability` (132 GB) | `UpdateClientLocationReliabilitiesInTx` upserts every connected client every 30 minutes with no change guard. It sets the indexed `update_block_number`, so every rewrite is non-HOT. The retention delete is one unbatched statement every 15 minutes. | Add an `IS DISTINCT FROM` guard. Refresh `update_block_number` only when it is about a day old. Fillfactor 85. Batch the delete. Measure how many rows are hosted child identities (`source_client_id IS NOT NULL`), which most readers exclude anyway. |
| `search_provider_stats` | `RollupSearchProviderStats` re-upserts every row of the open hour every minute: about 60 versions per row. A closed hour rolls up once, and its Redis bucket is then deleted. | Add a change guard, so an unchanged row is not rewritten. Fillfactor 70. The open hour keeps its one-minute rollup: a 10-minute cadence would delay current-hour stats, and isn't adopted. Do not regenerate the table: a closed hour's Redis source no longer exists. |
| `device` | The re-auth branch of `authNetworkClientWithParentState` rewrites `device_spec` on every re-auth, changed or not. | Change guard. Fillfactor 90. |
| `client_connection_reliability_score` | Each reliability pass upserts every client × lookback, then deletes stale rows. The upserts are non-HOT because `max_block_number` is indexed. | Drop that index, or narrow it to `(lookback_index)`. Skip unchanged rows. Fillfactor 50. |
| `transfer_debit_journal` | Insert, then `applied = true`, then delete seconds later. The update is non-HOT because `applied` is in the age index. | Re-key the age index to `(shard, create_time)`. Fillfactor 70. |
| `provider_egress_probe_cycle` | One state row per provider, updated across 8 indexes. The slot and non-slot index pairs duplicate each other, and the priority-mode indexes are nearly empty. | Index diet; fixed thresholds (A5). |
| `provider_url_probe_run` | Insert, two non-HOT updates, delete at 7 days. Readers look back at most 24 hours. | Cut retention to 2 days. |
| `network_client_handler` | A heartbeat every 5 s per handler, non-HOT only because `heartbeat_time` is indexed, on a table of a few dozen rows. | Drop the index. |
| `transfer_balance` | In-place updates on the admission path. | Fillfactor 85–90. |
| `user_auth_attempt` | Nothing writes or reads it any more; rate limiting moved to Redis. | Drop the table, and retire `RemoveExpiredAuthAttempts` through `removedTaskTargets`. |
| `legacy_settlement_intent` | A drained queue: Redis admission now marks escrows `redis_reserved`. The 33.6 GB was a past backlog plus non-HOT retries. | Once all 16 shards are empty, drop the table, its outcome trigger on `transfer_contract`, and its FK, along with the weekly contract drop's check on it (`db_contract_partition_maintenance.go`). Built now: the contract-partition fixes are merged. |
| `search_projection` | The search fallback's inverted index. Each value's projections are replaced, and its update record is published, in one transaction (`search/search.go:AddRawInTx`). Since f071c331c an unchanged value is skipped, so most of the 46% is older than that. The table is read only until the in-memory search sync completes. | Leave it (decided 2026-10-24). Dropping it together with the fallback stays possible later. Do not rebuild and swap it: a write between the copy and the swap would be lost. |

**Implemented (2026-10-24): the first two rows** (`feat/pm-queue`). A heartbeat
writes `claim_time` every 10 s and moves `release_time` only once less than
half of the 5-minute lease remains (`task.refreshTaskTimestampLeasesInTx`), so
the beats between extensions are HOT: about 45 non-HOT versions for a two-hour
task instead of 720. `pending_task` fillfactor is 50, which leaves room for two
versions of a row at the 2 kB TOAST threshold where 70 leaves one. A debit or
legacy chain backs off straight to 30 s at its second consecutive empty pass
(`work.SettlementChainSettings`); the first only counts, so debits arriving
every few seconds keep the 2 s cadence instead of trading each run for a kick.
After its commit, a settlement or deadline close that journaled a debit kicks
its partition's chain only if the chain left a Redis idle mark, which it sets
once its backed-off successor has committed and then rereads the journal
(`task.WakeIdleRunOnce`: `KickTasks`'s update in a pooled transaction that
skips a held queue key, so producers need no direct maintenance session). An
active chain gets no queue write, and concurrent producers coalesce into one
kick. A scoped expiry repair does not kick: its debit workers finish
independently of the deadline its contracts share, and a stalled wake would
spend that deadline. Deviation: legacy enqueuers do not
kick, since current contracts no longer queue legacy intents and the scheduled
close handoff and expiry recovery already wake the dispatcher through the
RunOnce merge; the legacy pending warning moved from 60 s to 90 s (SIGNALS.md
§2.5b). The debit bands are unchanged.

A new fillfactor applies only to pages written after the change. Existing pages
take it at the next compaction: a VACUUM FULL window, or PostgreSQL 19's online
compaction.

**Implemented (2026-10-24), the rows from `network_client_connection` to
`transfer_balance` and `user_auth_attempt`:** each migration is a named value
(`db_write_path_migrations.go`), and its monitor catalog contract reads its
version from its position in the list (`WritePathMigrationVersion`).

- `network_client_connection`: the three partial indexes are built
  concurrently, then the full `(connected, client_id)`,
  `(client_id, connected, extender_id)`, `(client_address_hash, connected)` and
  `(connected, disconnect_time)` are dropped. Every reader filters a literal
  `connected` or `connected = false`, which implies the partial predicates;
  none passes `connected` as a parameter. Reads of all a client's rows keep
  `(client_id, connect_time)`.
- `network_client_location_reliability`:
  - The upsert rewrites a row only when a value changed, or once its
    `update_block_number` is a day old; the block never moves back.
  - The block's only reader is the retention delete. It now keeps a row a day
    longer for the refresh lag, so a row goes 30 to 31 days after its client
    was last seen, never sooner than before.
  - The 15-minute delete runs in 10,000-row transactions for at most 90 s.
    Fillfactor 85.
  - The pass publishes `urnetwork_client_location_reliability_pass_clients{identity}`
    (`hosted_child` or `top_level`) and `..._pass_written_rows`. The hosted-child
    share of the table's own rows needs a scan; sample it:

    ```sql
    SELECT count(*) AS sampled_rows,
           count(*) FILTER (WHERE client.source_client_id IS NOT NULL) AS hosted_child_rows,
           count(*) FILTER (WHERE client.client_id IS NULL) AS gone_client_rows
    FROM network_client_location_reliability AS reliability TABLESAMPLE SYSTEM (0.01)
    LEFT JOIN network_client AS client USING (client_id);
    ```
- `search_provider_stats`: change guard on `(period_end, match_count)`;
  fillfactor 70. The open hour keeps its one-minute rollup.
- `device`: the re-auth locks the device row and rewrites `device_spec` only
  when it differs. Fillfactor 90.
- `client_connection_reliability_score`:
  - The `(lookback_index, max_block_number)` index is dropped, not narrowed:
    every reader reads a whole lookback or probes the primary key. Fillfactor 50.
  - **Deviation:** the upsert skips only a row identical to its recomputation,
    window included. `max_block_number` is each row's publication marker, read
    by the stale-row delete and the freshness signal (SIGNALS.md §2.15a), and it
    moves every pass. So a row whose scores are unchanged is still rewritten,
    now as a HOT update. Skipping it needs a per-lookback publication marker and
    a freshness signal change first, left for the owner.
- `transfer_debit_journal`: `(shard, create_time)` replaces
  `(shard, applied, create_time)`, so marking a row applied is HOT. Fillfactor
  70. The age readers read a shard oldest first and filter the state; during a
  backlog the applied age reads the shard's pending rows.
- `provider_egress_probe_cycle`: only `provider_egress_probe_cycle_next_attempt`
  is dropped, since every next-attempt read requires `eligible`. Kept:
  - the slot and non-slot partial pairs: `shard_count` 1 reads only the
    non-slot indexes, and larger counts only the slot ones. If production's
    `shard_count` stays above one, the non-slot trio can go along with
    `shard_count` 1 (owner decision);
  - the completed-priority pair, which priority admission reads. Outside
    priority mode it is nearly empty, and a write adds no entry to it.
- `provider_url_probe_run`: retention 2 days. Readers of an old claim look
  back at most 28 hours: 24 hours of completion acceptance, plus the 4-hour
  failure streak before that claim.
- `network_client_handler`: the `heartbeat_time` index is dropped, so the
  heartbeat is HOT.
- `transfer_balance`: fillfactor 85. Grants are inserted together, so one page
  holds many balances debited at the same time.
- `user_auth_attempt`: dropped. `RemoveExpiredAuthAttempts` is deleted and
  listed in `removedTaskTargets`.

**Implemented (2026-10-24), the `legacy_settlement_intent` row and its 16
`flush_legacy_settlements_*` chains:** the queue is retired in two steps. This
release removes every reader and writer and drops the queue's guards; a later
release drops the empty table.
- No writer remains. The only INSERT was `queueLegacySettlementInTx`, reached
  from the foreground settlement for a contract whose escrows were not all
  `redis_reserved`, and from expired-dispute settlement. Both are gone. In SQL,
  the outcome guard only reads the table, and its two row triggers
  (`legacy_settlement_intent_assign_payer`,
  `legacy_settlement_intent_resolve_close_owner`) only read other tables and
  fill the row being written; nothing else writes it. Every public admission
  has marked its escrow `redis_reserved` since the policy switched on
  2026-10-03 01:16:08Z (`75b409734` made it unconditional), and the contracts
  admitted before it expired by about 04:00Z on 2026-10-22. `model`'s
  `TestModelSourcesDoNotReferenceRetiredLegacySettlementQueue` keeps every
  model source free of the table.
- Settlement: an open contract with a legacy reservation settles inline in its
  own close, through the path the queue's worker ran: the debit, outcome,
  exact earnings, escrow metadata, and the durable mirror and provider-total
  owners commit together (`settleEscrowWithOptionsInTx` with
  `inlineFinancial`). Public close, expiry, expired disputes, expiry repair and
  `SettleEscrow` use it. The deadline close already settled inline; it no
  longer reads or deletes an intent.
- Removed: the queue, its payer, source and cohort owners, the chains with
  their scheduling, ownership keys, kicks and idle backoff (the transfer-debit
  chains keep theirs), `bringyourctl contracts
  drain-legacy`, and the monitor's `legacy-settlements` probe with its two
  classes. `removedTaskTargets` reaps `work.FlushLegacySettlements`,
  `model.ApplyLegacyPayerSettlements` and `model.ApplyLegacySourceSettlements`.
  The close pages, the deadline owner batch, expiry, the reaper, expiry repair
  (its `legacy_intent_present` status and field) and the weekly contract drop
  (`contractWeekBlocker`) no longer read the table.
- Migration, appended last (`legacySettlementIntentRetirementSql`,
  `db_legacy_settlement_intent.go`; its version is found by identity,
  `LegacySettlementIntentRetirementMigrationVersion`): with `lock_timeout` 5s
  it locks `transfer_contract`, then `legacy_settlement_intent`, in ACCESS
  EXCLUSIVE mode, raises if any intent remains, then drops the trigger
  `transfer_contract_legacy_settlement_owner`, the function
  `guard_legacy_settlement_intent_outcome()` and the key
  `legacy_settlement_intent_contract_id_fkey`. The outcome guard runs inside
  writers that already hold `transfer_contract`, so locking in that order
  cannot deadlock with them, and the check after both locks sees every
  committed intent. A refusal or lock timeout leaves it unapplied; rerun
  `db migrate`.
- Monitor: the 763 contract ends at the retirement's version, and a new
  contract at that version requires the table's published shape plus the
  guard, function and key gone (also on every contract partition). Both read
  the version from the migration's position. SIGNALS.md §2.5b records the
  retirement.
- Before deploying (owner, read-only on main):
  `SELECT count(*) FROM legacy_settlement_intent` must be 0, or the migration
  refuses. Also check, with the same expectation, that no open contract still
  holds a legacy reservation:
  `SELECT count(*) FROM transfer_contract c WHERE c.outcome IS NULL AND EXISTS (SELECT 1 FROM transfer_escrow e WHERE e.contract_id = c.contract_id AND NOT e.redis_reserved)`.
  One would settle correctly under this release, but a previous-release binary
  can still queue an intent for it during the rollout. The migration takes
  ACCESS EXCLUSIVE on `transfer_contract` for a moment: apply it when quiet.
- Deviations:
  - The table and its two row triggers stay one release. Migrations apply
    before the new binaries serve (startup readiness requires the head), and
    the previous release still reads the table on expiry, the deadline close,
    the close pages and the reaper. Drop the table, with
    `assign_legacy_settlement_intent_payer()` and
    `assign_legacy_settlement_close_owner()`, once every job (api, connect,
    taskworker, alt, proxy, monitor) runs this release; that change also
    retires the monitor's payer and close-owner contracts and the tests that
    insert a leftover intent row.
  - A legacy reservation's close now meets its payer's grant owner directly:
    a busy owner refuses the close (`errTransferBalanceOwnershipBusy`) for the
    client or expiry to retry, and an accounting refusal at expiry takes the
    same no-payout quarantine as a Redis contract, where the queue retried
    both with backoff. No such contract is expected to remain.
  - Tests of the queue machinery itself were deleted; tests of settlement,
    expiry, repair, mirrors and provider totals were converted to the inline
    owner.

## Part C: partitioning

A candidate is a table whose retention can drop a whole time range, and whose
hot reads carry that range. The partition key must be in every unique index.
The key must also be the table's retention timestamp. An id from
`server.NewId()` leads with the millisecond it was minted, which differs from
the row's own time when a backfill or a delayed write mints a new id.

### C1. Contract tables

Built: see `CONTRACT-PARTITION.md`. Weekly partitions by `contract_id`, with
13-week retention. Cut over after the storage expansion. Once the tables are
partitioned, `maintain_contract_partitions` starts retiring weeks by itself
(`db_contract_partition_maintenance.go:78`).

### C2. `provider_egress_health_history`: partition now

- **Size:** 130 GB after VACUUM FULL (134 GB before), so it is live, not
  bloated.
- **Writes:** one `INSERT ... ON CONFLICT (run_id) DO NOTHING` per probe result
  (`model/provider_egress_health_model.go:SetProviderEgressHealth`, the only
  writer), about 60 wide jsonb rows per provider a day.
  - When the insert inserts nothing, the result is not published to health or
    cycle progress again. The conflict is the deduplication.
  - A delayed result keeps its original `measured_at`.
- **Retention:** none. No code ever deletes from it.
- **Reads:** every reader bounds `measured_at` to 8 hours or less:
  - `providerEgressHealthWindowSql`;
  - the 4-hour windows in `provider_url_probe_due.go`;
  - `provider_intent_model.go`;
  - `provider_egress_destination_model.go`.

  One diagnostic has no lower bound.
- **No FKs or triggers.**
- **Key:** daily `RANGE (measured_at)`, with primary key and conflict target
  `(run_id, measured_at)`. A replay repeats both, since a delayed result keeps
  its `measured_at`.
  - `run_id` cannot be the key. A submission without a run id gets one derived
    from a SHA-256 of the client and the measurement time, which has no time
    order. Production submitters send their own.
- **Replays with a new time:** the composite key catches a replay only if it
  repeats `measured_at`. Before the cutover, confirm that every submitter's
  retry does. If any can resend a run id with a new time, check `run_id`
  across the retained partitions under a per-run advisory lock before
  inserting.
- **Ingest:** today it rejects only future timestamps
  (`controller/provider_egress_ingest_controller.go:SubmitProviderEgressHealth`).
  Add a lower bound of about a day, because without a DEFAULT partition an
  older timestamp would fail the insert.
- **Retention after:** must stay longer than the ingest lower bound. A replay
  is then either refused at ingest, or meets its row still present, so it can
  never credit cycle progress twice.
- **Cutover:**
  1. Create the partitioned table and copy the last 1–2 days. Older rows are
     not carried over; only the one diagnostic reads past 8 hours.
  2. In one transaction:
     - lock the old table against writes (`LOCK ... IN EXCLUSIVE MODE`, with
       a short `lock_timeout` and retry);
     - copy the rows inserted since step 1;
     - swap the names.

     Ingest waits on the lock for that moment, then writes to the new table.
  3. Verify, then drop the old table, which returns about 125 GB.

  Until the drop, renaming back is the rollback, after copying back the rows
  written since the swap.
- **Monitor:** `monitor/migration_fp2.go` pins this table's exact columns and
  indexes. Update that catalog contract for the partitioned shape in the same
  change, as the contract work did for its tables.
- **Tests:**
  - a result with no run id, before and after the cutover;
  - a delayed result;
  - a replay at the retention boundary, which must not credit cycle progress
    twice;
  - writes during the swap.
- **Decided (2026-10-24): 7 days.** Daily partitions, each dropped once its
  upper bound is 7 days past.
- **Implemented (2026-10-24):** the registry's first new family
  (`model/provider_egress_health_history_partition.go`): daily by
  `measured_at`, 7 days, three days ahead, created back to the ingest's oldest
  day, out of the REINDEX rotation.
  - **Submitters:** the taskworker URL pass and the standalone egress prober
    both submit URL evidence, whose `measured_at` is the measurement time,
    fixed on the result, and the run id is minted once onto the result; each
    run is published once, and a resend of the same result repeats both. But
    the ingest also takes reports without evidence, which the server times at
    arrival, so their resend repeats a run id with a new time. So the writer
    takes a lock per run, looks the run id up across the retained partitions,
    and inserts with a targetless `ON CONFLICT DO NOTHING`, at read committed
    (as the ping ingest does), on both layouts. An insert that finds no
    partition creates the day, unless the measurement is older than the
    ingest takes.
  - **Ingest:** URL evidence measured more than a day ago is refused, so a
    replay is refused or meets its row.
  - **Readers:** the four bound `measured_at` to 8 hours or less; the fleet
    diagnostic's receipt history now reaches back at most the retention.
  - **Cutover:** `bringyourctl model migrate provider-egress-health-partition
    [--copy-days=<n>] [--dry-run] [--swap] [--verify] [--rollback] [--abort]
    [--drop-old]`. Prepare stages the partitioned table and the days through a
    week ahead, installs a mirror trigger (the change capture) and then copies
    the window hour by hour; `--swap` checks each day's counts under the lock
    and swaps the names; `--rollback` mirrors back, copies back and swaps back,
    keeping later writes; `--drop-old` runs after `--verify` passes. The long
    copies and checks are exempt from `transaction_timeout`. Deviations: the
    rows written since prepare are captured by the mirror, not copied under the
    lock, since the table has no insertion order; and the swap takes ACCESS
    EXCLUSIVE, not EXCLUSIVE, because the writer reads its run id before it
    inserts and an EXCLUSIVE lock upgraded at the rename would deadlock with it.
  - **Monitor:** `monitor/migration_fp2.go` accepts the partitioned shape
    (leaves, indexes read without ONLY, key `(run_id, measured_at)`).
  - **Vacuum (2026-12-23):** a day vacuums every 50,000 new rows
    (`VacuumInsertThreshold`), about 130 times at 6.5 million rows a day,
    instead of after a fifth of the day. The URL probe census reads the last
    four hours through an index only, and fetches from the heap each row that
    no vacuum has seen; late in the day that could be every row it reads.
    Only days made after the change have the setting. An older one takes it
    with `ALTER TABLE <day> SET (autovacuum_vacuum_insert_scale_factor = 0,
    autovacuum_vacuum_insert_threshold = 50000)`, a catalog change under SHARE
    UPDATE EXCLUSIVE, which blocks no read or write.

### C3. `finished_task`: daily partitions kept 8 days (decided 2026-10-24)

- **Writes:** insert-only at completion. The row moves from `pending_task` in
  one fenced statement (`DELETE ... RETURNING` in `task/task_run_once.go`;
  `taskCompletionOwnerSql`, `taskCompletionBatchSql`). Its rare updates are
  HOT-eligible.
- **Two retention classes** (`task/task_cleanup.go`):
  - 24 hours by default;
  - 7 days for a failed Post that has not completed (`post_error` set,
    `post_completed` false), which RunPost may still retry.

  `TaskCleanup` admits each row's finished owner before deleting it, even
  past 7 days.
- **What a drop must not break:**
  - **Post retries.** RunPost treats a missing row as a permanent no-op
    (`task/task.go`). Dropping a failed Post before its 7 days would silently
    end its retries.
  - **Owner admission.** A drop bypasses the owner admission, so it needs an
    equivalent fence against a Post retry running at that moment.
  - **Task identity.** `task_id` is the primary key today, and readers key on
    it alone: the `GetFinishedTasks` map, the Post acknowledgement and owner
    validation.
    - A partitioned table can enforce only `(task_id, run_end_time)`. That
      allows two rows for one task, even in the same partition.
    - The fenced move inserts once per completion. The design must prove that
      for every writer, the cutover and every retry, or keep identity in a
      separate relation. A unique `task_id` index on each leaf does not stop a
      duplicate in another leaf.
- **Key:** `run_end_time`, not `task_id`. A task's id is minted when it is
  scheduled, and one task finished 96 days later.
- **Chosen: keep daily partitions 8 days,** dropping each 7 days after its
  upper bound, behind the owner fence. That is about 14 GB at today's volume
  and about 7 GB after B2. Lookups by `task_id` probe up to 9 partitions.
  - Not chosen: moving a failed Post's row to a side table when it fails, and
    dropping history at 24 hours.
- **Identity:** the fenced move from `pending_task` stays the only writer. A
  test pins that a completion inserts exactly one row, and the cutover copies
  nothing (the old table attaches as is), so no backfill can duplicate a task.
- **Cutover:** attach the current table as a legacy partition behind a
  validated `CHECK (run_end_time < C)`, as the contract cutover does. It then
  ages out as one partition.
- **Tests:**
  - with a fixed clock, a 25-hour-old and a 6-day-old failed Post that still
    retry successfully;
  - a drop racing a Post retry, and a 7-day-old row whose finished owner is
    held while the drop runs: the drop waits or defers;
  - one task id with two end times, both in one partition and across two;
  - an interrupted cutover overlapping a live completion, and a completion
    repeated after an unacknowledged commit: one durable row and one Post
    effect;
  - the existing `task/task_queue_retention_test.go` cases, against the
    partitioned schema.

B1, B2 and A1 alone would keep the table small. The owner chose to partition it
as well (2026-10-24), so its retention is a drop that doesn't depend on vacuum.

**Implemented (2026-10-24):** branch `feat/pm-finished`, on the registry (A7).

- **Schema:** three migrations on the plain table. They build a unique
  `(task_id, run_end_time)` index online, make it the primary key, and add a
  partial index of failed Posts (`finished_task_post_retry`). The key change
  lands at deploy, before any cutover.
- **Identity:** both fenced moves now also refuse a task id that already
  finished, in any partition (`errFinishedTaskIdentityExists`). Without it,
  the new key would accept a second end time. A batch that meets such a task
  falls back to completing its members one by one. A pure test pins that the
  two moves are the only `INSERT INTO finished_task` outside tests.
- **Family:** `finished_task` registers daily partitions, 3 days ahead, kept 7
  days past each upper bound. There is no DEFAULT partition, and the legacy
  partition retires at C + 7 days.
- **Fence, as built:**
  - Only a failed Post (`post_error` set, Post not completed) can have a live
    finished owner. A day gains no new failed Post after it ends.
  - The archive step first removes the expired day's failed Posts through
    TaskCleanup's own owner-admitted group delete. A busy group is left whole.
  - The drop transaction then:
    - defers while a transaction older than 5 s holds a `finished_task` lock;
    - takes ACCESS EXCLUSIVE on the parent and the day;
    - refuses while the day still holds a failed Post.
  - After the detach, it checks again that no row ended within the last 7 days.
  - A held row defers every day's drop, not only its own. Each drop waits at
    most its 2 s lock bound and retries on the next pass.
- **Cleanup:** on the partitioned table, TaskCleanup deletes nothing. It
  creates today's and tomorrow's partitions if they are missing, so a stalled
  runway cannot leave completions without a partition. On the plain table it
  keeps today's row retention, and abandons a prepare still unfinalized 2
  hours before its cutover day.
- **Cutover:** `bringyourctl model migrate finished-task-partition
  --cutover-day=<day, at least 12 h ahead> [--dry-run] [--finalize]
  [--rollback [--max-copy-rows=<n>]] [--abort]`.
  - It copies nothing. Prepare is resumable, finalize probes the attach in a
    rolled-back transaction, and the swap is one transaction.
  - Rollback copies the daily partitions' rows back into the legacy table
    under its lock. It checks the copy's row count and refuses a task id
    that is in both. Up to 200,000 rows by default, and nothing before C.
  - Validate, analyze and the rollback run without `transaction_timeout`.
  - The registry's runway and retention tasks must be deployed first, and
    every taskworker must run this build. An older TaskCleanup would keep
    deleting rows through the partitioned parent by row address. It would
    only delete eligible rows whose owners it admitted, but it could wait on a
    held row.
- **Lookups:** each lookup by task id is one index probe per partition,
  about 12 with the days ahead, and reads that bound `run_end_time` prune. A
  DB test pins both.
- **Monitor:** the three migrations' §8.9 contracts are in
  `monitor/migration_finished_task_partition.go`, with versions from the
  server's migration list. They read the catalogs directly, so they hold on
  the plain table, through a prepared cutover and on the partitioned parent.
  The unique index's contract ends where the primary key takes the index over.
- **Future index migrations** on `finished_task` must be partition-aware, like
  the contract tables'.

### C4. `provider_work_session_event` (136 GB): weekly partitions, 13 weeks (decided 2026-10-24)

- **Writes:** the connection trigger (`provider_work_session_append`) appends
  an admit and a retire event for every connection of every client, provider
  or not.
- **All live:** guard triggers refuse UPDATE, DELETE and TRUNCATE.
- **Signer not deployed:** the signer these events exist for has not shipped
  (migration 824; `providerWorkSignSessionEventsInTx`).
- **Not chosen:** stopping events for non-provider clients while no signer
  runs.
- **Reversed (owner, 2026-11-16; DBDISK-STABILIZE.md S4):** since migration 979
  the append journals provider clients only, those with a friends and family or
  public provide key, and a retire whose connection's admit is in the journal
  (`db_provider_work_session_providers.go`). A client that does not provide
  gets no event and no head.
- **Design:**
  - weekly `RANGE (observed_at)`, with primary key
    `(client_id, sequence, observed_at)`;
  - rework the FK from `provider_work_session_receipt`;
  - give the retire lookup a lower bound from the connection id's timestamp;
  - cut over without copying: the current table attaches as a legacy
    partition behind a validated `CHECK (observed_at < C)`;
  - drop only behind an explicit policy check, since a drop bypasses the
    guards: only the retention task drops, only weeks whose upper bound is 13
    weeks past, and only under an opt-in setting it alone sets (as migration
    857 does for close evidence).
- **Decided (2026-10-24): 13 weeks,** matching contract retention, so a
  session's events never outlive the contracts they describe.
- **Implemented (2026-10-24):** branch `feat/pm-events`
  (`db_provider_work_session_partition.go`, `..._cutover.go`).
  - **Migration** (`providerWorkSessionPartitionSchemaSql`): functions and a
    receipt trigger only, so no lock on the event table. The append's retire
    lookup is bounded by `provider_work_session_admit_floor(connection)`, the
    id's mint millisecond less a day, and falls back to the unbounded lookup
    when that finds nothing. Its monitor contract takes the migration's
    position as its version (`ProviderWorkSessionPartitionMigrationVersion`),
    reads all three layouts (plain, prepared, partitioned), and supersedes
    824's contract.
  - **Sequence identity:** no identity relation. The append is the only
    writer, and the head guard keeps each client's generator monotonic (the
    proof is in the file comment).
  - **Receipt reference: trigger-enforced, not `observed_at` in the receipt.**
    - A foreign key into the partitioned table runs a referencing-row check of
      the whole receipt table inside each detach. On PostgreSQL 18 that took
      1.75 s for a week of a million events against a million receipts, under
      the parent's ACCESS EXCLUSIVE lock. It would also refuse every week a
      receipt references.
    - Receipts are self-contained signed originals, and their readers (chain
      replay, payout originals) read receipts only, from sequence 1. So
      receipts outlive the events they sign; dropping them with their events
      would break those chains.
    - The trigger checks the reference at insert, the only time a receipt is
      written: today's weeks first, then every week. The cutover drops the
      foreign key.
    - The signer's event lookup is bounded a day below its transaction's
      start.
  - **Cutover:** `bringyourctl model migrate provider-work-session-partition
    [--cutover-week=<Monday>] [--dry-run] [--finalize] [--rollback] [--abort]`.
    - Prepare builds `(client_id, sequence, observed_at)` concurrently and
      swaps it in as the primary key, dropping the receipt key and the old key
      (an estimated 31 GB built and 28 GB returned).
    - It then stages the parent with `LIKE ... INCLUDING INDEXES` and weeks
      C..C+4, and adds and validates the bound. The build and the validation
      run on a session exempt from `transaction_timeout`.
    - Finalize runs the rolled-back attach probe, then the swap.
    - Every exclusive step waits for a quiet table, then for at most 3 s per
      lock, with retries. Every step is resumable; a build that another backend
      is still running is never dropped.
    - Rollback keeps every event until the first one at or after C.
    - The runway pass abandons a cutover not finalized 6 h before C, through
      the registry's new additive `BeforeCutover` hook.
  - **Drop:** the family (`AheadRanges` 4, `KeepLegacyPartition` false) sets
    `urnetwork.provider_work_session_retention` in the drop transaction. Its
    fence, `provider_work_session_event_drop_guard`, refuses a leaf whose upper
    bound is not 91 days past by the database's clock. Neither DETACH nor DROP
    fires a trigger, and event triggers need a superuser, so the database
    cannot refuse a manual drop.
  - **Not built:**
    - an insert-side `EnsureRangeFor` retry; the runway and its monitor cover
      that case;
    - receipt retention, which is left for when the signer ships.
  - **At the contract horizon (owner decision pending, 2026-11-01):** the
    13 weeks matched the contracts the events describe; the contract horizon
    reaper now deletes contracts at its runtime horizon, 35 days from about
    11-08. This change drops event weeks at the same horizon, 35 days to 13
    weeks after their week (`ProviderWorkSessionEventRetentionAt`), as close
    evidence does.
    - **Guard migration:** the drop guard with its age at 35 days. It only
      admits; the fence refuses a week whose upper bound is not past the
      horizon the retention task read, by the database's clock. Without a
      horizon, 13 weeks as before.
    - **Effect:** the legacy partition (everything before the cutover week C)
      drops at C + H instead of C + 13 weeks, while no open connection still
      needs an admit in it; production connections reconnect within a day.
  - **Early drop of the legacy partition (owner, 2026-11-15; DBDISK-STABILIZE
    I4):** C was 2026-11-16 on Main, and the legacy partition held 366 GiB.
    - **Accepted:** a connection admitted before C and still open at the drop
      retires without its network id. The retire lookup reads the parent,
      finds no admit, and the append writes `network_id` NULL, which the
      journal allows. No event was ever signed, so no signed chain breaks.
    - **Guard migration** (`providerWorkSessionEventLegacyDropGuardSql`): the
      horizon drop guard plus one clause, which admits the legacy partition
      (`FROM (MINVALUE)`) an hour after its upper bound, once no event can land
      in it. It replaces the function body only. Its monitor contract
      supersedes the horizon guard's.
    - **Step:** `bringyourctl model migrate provider-work-session-partition
      --drop-legacy [--dry-run]` (`db_provider_work_session_legacy_drop.go`).
      It runs in two transactions:
      - The detach transaction sets the opt-in, calls the guard, and runs
        DETACH. It first waits for a quiet journal, then waits at most 1 s
        for its locks, half a main-pool writer's `PgLockTimeout`, with
        retries.
      - The drop of the detached table runs under that table's own lock.
      The registry's `DropRange` would do both in one transaction, holding
      the parent's ACCESS EXCLUSIVE lock while the commit unlinks every file.
      A rerun resumes after the detach.
    - **Unchanged:** the registry's own retirement still keeps the legacy
      partition until C + H and the open-admission check.

### C5. `contract_close_report_evidence` (170 GB): weekly partitions plus the row deletes (decided 2026-10-24)

Deletes start about 91 days after the oldest evidence rows, around 2027-01-05;
at the contract horizon (below), 35 days after, around 2026-11-10.

- **Built, and kept:** migration 857 and `RemoveExpiredCloseEvidence` (every 15
  minutes) delete rows accepted more than 91 days ago whose contracts are
  resolved; since the horizon guard (below), more than the contract horizon
  ago while the reaper's mode is on, 35 days at the shortest.
  - At 1.3 GB an hour (SIGNALS.md §2.4f), 91 days is about 2.8 TB. Row deletes
    alone would mean tens of millions of guarded deletes a day.
- **Design: weekly `RANGE (report_id)`, dropped when a week expires.**
  - `report_id` is in the primary key and time-ordered: the reporting client
    mints it with `NewId()` (connect's `transfer_contract_manager.go`). So
    `ON CONFLICT (client_id, report_id)` stays enforceable.
  - **Drop rule:** a week drops once its upper bound is 91 days past and every
    row in it meets the 857 rule (accepted more than 91 days ago, contract
    resolved or gone); at the contract horizon (below), the same rule at the
    horizon's age. The check runs again in the transaction that detaches
    the week. A week holding a straggler stays. Its qualifying rows are
    row-deleted as today, and it drops once the rest qualify.
  - **Guard:** a drop bypasses the 857 row guard, so only the retention task
    drops, under the same opt-in setting, and only weeks the check passed.
  - **Clock skew:** clients mint `report_id` with their own clocks. A catch-all
    (DEFAULT) partition takes ids outside the created weeks, so no report is
    ever refused. It is never dropped; the row deletes empty it. Before a week
    is created, any of that week's rows in the catch-all move into it, because
    PostgreSQL refuses to create a partition whose rows sit in DEFAULT.
  - **Cutover without copying:** the current table attaches as a legacy
    partition behind a validated `CHECK (report_id < floor(C))`. Rows already
    past that bound, from clients running ahead, move into the catch-all
    first. The legacy partition is never dropped automatically; the row
    deletes empty it over time.
  - **Census:** the ST epoch census (`model/st_provider_close_originals.go`)
    bounds `report_id` using the contract's times, so it prunes to the weeks
    it needs.
  - **Tests:**
    - a report minted ahead of the server clock lands in the catch-all, and
      later in its week;
    - a week with one unresolved contract isn't dropped, and its other rows
      are still row-deleted;
    - the census prunes;
    - the cutover runs with inserts arriving.
  - **Implemented (2026-10-24):** a registry family, `close_evidence`
    (`db_contract_close_evidence_partition.go`): weekly by `report_id`, 4
    weeks ahead, 91-day retention, a DEFAULT and a kept legacy partition, the
    drop guarded by `urnetwork.close_evidence_retention`. The cutover is
    `bringyourctl model migrate close-evidence-partition [--cutover-week=<date>] [--dry-run] [--finalize] [--rollback] [--abort]`
    (`db_contract_close_evidence_cutover.go`). One migration: the evidence
    guard also admits a move, the delete half of a row whose identical copy
    is already in the partition it moves to. Where the build differs:
    - **Census:** each contract's reports are bounded by its receipts' report
      ids (`contract_close_report`, written in the same transaction as the
      evidence and removed only with the contract), not by its times. Times
      plus a skew window cannot be complete: a client clock days off puts a
      report in another retained week, and the census never publishes a
      partial component. The receipts prune to exactly the weeks (or DEFAULT,
      or legacy) holding the reports. An archived contract, whose receipts
      left with it, reads every partition. The bound applies only once the
      evidence is partitioned; on the plain table it would prune nothing, and
      the census reads every report as before.
    - **Checks:** the staged parent copies the table's checks with `LIKE ...
      INCLUDING CONSTRAINTS` rather than re-adding them from their printed
      definitions. On PostgreSQL 18 the `party` and `original_key_issue`
      checks re-parse into a different tree (the varchar array's cast moves
      into its elements), and the attach refuses a check that differs. A
      `NOT VALID` check on the table blocks the prepare. The contract tables'
      checks print stably, so their cutover keeps re-adding them.
    - **Locks:** creating a week takes ACCESS EXCLUSIVE on the parent, then
      DEFAULT, for milliseconds. Locking DEFAULT alone would let an insert
      route its row to DEFAULT and then fail the partition check once the
      week attached; on the parent it waits and then routes into the week.
      The drop fence takes the same locks and refuses without the opt-in or
      before 91 days.
    - **Drop check by index:** each week gets a partial index of the rows it
      accepts more than a day after the week ends, so the precondition reads
      only that index and the unresolved contracts older than 90 days
      (`transfer_contract_outcome_null`). A week therefore drops a day after
      its retention at the earliest.
    - **Row deletes** cover the DEFAULT and legacy partitions and the expired
      weeks a straggler keeps. Weeks not yet expired, and weeks the drop will
      take, are left to the drop.
    - **Cutover window:** from adding the bound until the swap, a new report
      at or past the cutover week is refused, and its client (`ControlSync`)
      retries it after the swap. The rows already past the bound are moved
      into the staged DEFAULT first. Until the swap, readers of the table don't
      see them, so the epoch census waits (`ErrCloseEvidenceCutoverMoving`),
      and an exact retry of one is refused rather than counted again. The
      contract task abandons a prepare still unfinalized 6 hours before its
      week.
    - **Rollback point:** rollback copies the rows outside the legacy
      partition back into it, while there are at most 100,000 of them
      (about until the cutover week).
    - **Order with C1:** none needed, either way. The evidence has no foreign
      key, the cutovers lock disjoint tables, and the drop and census reads
      work on both contract layouts.
    - **Monitor:** the move guard's artifact reads the custody in both
      layouts. Its version comes from the migration list, not a literal.
    - **Owner notes:** one client clock 1-90 days behind keeps every week it
      reports into for up to its skew past retention, and those weeks are then
      row-deleted as before (`MonitorRetentionGrace` is 13 weeks for this
      reason). With `vacuum_truncate = off`, row-deleted space in the legacy
      partition is reused but not returned. Once the row deletes empty it,
      reclaiming it is an owner step.
  - **At the contract horizon (owner, 2026-11-01):** the evidence follows the
    contract horizon reaper's runtime horizon (`horizonDays`), 35 to 91 days,
    instead of a fixed 91 (`db_contract_close_evidence_horizon.go`).
    - **Guard migration:** the move guard with its retention age at 35 days,
      the shortest horizon (`CloseEvidenceRetentionFloor`). It only admits:
      the row deletes take a report accepted longer ago than the horizon,
      never less than 35 days, of a contract resolved or gone, so the
      evidence of every contract the reaper deleted goes once it is as old.
    - **Horizon:** the contract task and the registry's retention task read
      the control once per run, before any transaction, and pass it in their
      context (`model.WithContractHorizonControl`). The horizon applies only
      while the reaper's mode is on; off, a dry run or an unreadable control
      keeps 91 days. The weekly drops expire, fence and check their weeks at
      the same horizon (`RangeExpired`, the fence, the precondition); the
      family's `Retention` stays 91 days, the bound the monitor judges by.
    - **Installed guard:** the row deletes and the drops never go below what
      the installed guard admits: 35 days only while its body is the horizon
      guard's, otherwise 91 (`closeEvidenceGuardFloor`); a missing guard or a
      failed read keeps 91 too. So the code may deploy before the migration,
      and restoring the move guard's body stops the deletes below 91 days
      without touching the reaper, though the migration's monitor contract
      then pages migration-schema-drift; the brake below is the way to stop
      them.
    - **Readers:** admission reads the retained report first, to answer an
      exact retry and refuse a reused report id; it writes a report only
      while its contract is unresolved, and unresolved contracts keep their
      evidence at any age. After the deletion an exact retry is answered from
      the contract's close report, the receipt, while the contract stays, and
      refused once it is gone. The SN census reads evidence only for an epoch
      window of at most 32,768 closed contracts, which no production epoch
      is. Nothing else reads it.
    - **Not the reaper's keep rules:** a resolved contract the reaper keeps
      (a payment hold, block points, an unsettled escrow) loses its evidence
      at the horizon all the same. With the reaper's mode on at
      `horizonDays 35`, the deletes permanently remove about a billion rows,
      the evidence accepted from 2026-10-06 on, as each day of it passes 35
      days.
    - **Brake and pace (review, 2026-11-02):** the row deletes have their own
      brake, the Redis hash `{close_evidence_retention}control` (`mode`
      on/off, `maxRowsPerSecond`), read before every batch, so they slow or
      stop without touching the reaper. Without it they run at 1,000 rows a
      second, about 65M a day of a backlog's day (the deletes take a third of
      the task's run, which continues a minute later while work is left); the
      brake goes up to 5,000. `bringyourctl db close-evidence-retention
      [--mode=on|off] [--max-rows-per-second=<n>] [--remove]` shows and sets
      it. The brake is the way to stop the row deletes. It does not stop the
      weekly drops after the cutover, which never read it
      (`fenceCloseEvidenceDrop`); the reaper's `mode off` stops those below 91
      days, from the next run. Restoring the move guard's body stops both
      below 91 days, but pages migration-schema-drift. A run's pace ends with
      it and the next run's first batch follows a minute later, so a rate
      below about 83 rows a second (5,000 a minute) reads smaller batches, and
      holds down to one row a minute.
      `urnetwork_close_evidence_retention_removed_rows_total` counts the rows,
      `urnetwork_close_evidence_retention_seconds` is the retention the last
      run applied, and `urnetwork_close_evidence_retention_stops_total` counts
      each run by why it stopped, so a brake left off does not chart as caught
      up. The task's log line names the retention and the stop on a run that
      did anything.
    - **The batch:** each reads the next 5,000 rows in the census index's
      order, (contract_id, client_id, report_id), and deletes the expired ones
      by ctid in the same statement, with `statement_timeout` 30 s and
      `lock_timeout` 2 s, the reaper's. Both name `ONLY` the target. A run
      reads its targets once, so a cutover during the run can leave a batch
      naming the partitioned parent, where a ctid is not unique: without
      `ONLY` the delete takes the row at each ctid in every leaf, which on
      PostgreSQL 18.4 took a 50-day-old report of an unresolved contract along
      with an expired report. With it the parent reads no row.
    - **Low water:** a new pass starts at the lowest contract of a row the
      last pass kept for being accepted inside the retention, or at the last
      pass's retention bound, instead of contract id 0, so a caught-up pass
      reads only what came due since. The day's first pass (by UTC day)
      starts from the first key, for the evidence of contracts that resolved
      since and anything written below the low water.
    - **Load:** at 35 days the deletes follow the evidence written 35 days
      before: about 18-24M rows a day from about 11-10, about 60M a day by
      late November, and 100M a day and more from about 12-06. The default
      1,000 rows a second (about 65M a day of a backlog's day) keeps up until
      about 12-06; from then the brake needs about 1,500 a second for 100M a
      day, and more beyond. The table then levels off near 35 days of
      evidence, about 2-3.5B rows or 0.6-1.0 TB at 60-100M rows a day, against
      1.6-2.7 TB at 91 days.
    - **Autovacuum (drafted for the owner, not applied):** on 11-02 at 05:21Z
      the table was 349 GB (heap 154.6 GB, census index 101.4 GB, primary key
      86.2 GB) and 1.15B rows, with no options of its own and no deletes yet.
      The A5 trial is live: `autovacuum-tuning.conf` sets the global pace to
      2 ms and 320 a round, which the workers share, and 10 workers; the scale
      factor stays 0.2 under `autovacuum_vacuum_max_threshold` 100M.
      PostgreSQL 18's insert trigger vacuums the table about 33 times a day
      (310 vacuums from 10-23, 0.4 h in all), and the db maintenance task's
      database-wide ANALYZE covers it (19 since 10-23), so analyze needs no
      setting.
      - **Index passes (estimates):** those vacuums skip index cleanup until
        2% of the heap's pages hold dead items (about 380k pages now, about
        30-40M rows by 11-10 and 40-70M at the plateau). The primary key leads
        with `client_id`, so the deletes scatter across it: every pass with
        index cleanup reads both indexes whole (188 GB now, about 0.35-0.55 TB
        at the plateau) and writes nearly every primary key leaf page as a
        full-page image (`checkpoint_timeout` is 5 min). That makes about one
        such pass every day or two from 11-10, and 1-2 a day at the plateau:
        about 0.1-0.2 TB of WAL a day there, a few percent of the cluster's
        3.7 TB, and 0.5-1 TB of index reads.
      - **The draft** is the table's entry in the A5 block's table list
        (xops `feat/close-evidence-autovacuum`, `playbook-dbs.yml`): a fixed
        threshold of 50M dead rows (scale factor 0), and the pace the list
        sets for the contract tables, 2 ms and 200 a round, so a pass over the
        plateau's indexes (about 2 h by the cost settings; about 1 h now) does
        not draw on the workers' shared 320.
        The insert trigger stays PostgreSQL's, so vacuums keep landing
        between `vacuum_freeze_table_age` and `autovacuum_freeze_max_age` at
        this XID rate and the freezing stays in cancellable passes.
      - **Monitor:** the `pg/dead-tuples` warning fires above max(10M, the
        table's own threshold) dead rows. At 60-100M deletes a day dead rows
        grow 2.5-4M an hour, so 2.5-4 hours without a finished vacuum (a long
        index pass, or a stalled one) crosses 10M on the planned stream; with
        the draft the line is 50M.
      - **Apply to this table alone.** On 11-02, 17 of the trial's 19 tables
        had their options. `transfer_contract` and `transfer_escrow` still
        lacked their limit of 200, so they run at 2 ms and the global 320;
        `transfer_contract` spent about 207 of the 228 hours since 10-23 under
        autovacuum, which probably outlasted the play's retries. Running the
        tag as it stands would lower those two as well, a separate decision
        while the reaper feeds their vacuums. So replace the list for the run
        (the entry is in `playbook-dbs.yml`, whose note has the full `-e`),
        `--check` first, as `./run-dbs.sh --tags autovacuum_tuning -e
        '{"autovacuum_tuning_tables": [<this table's entry>]}'`. That is one
        `ALTER TABLE ... SET` (SHARE UPDATE EXCLUSIVE, catalog only) under
        `lock_timeout = '500ms'`, retried while an autovacuum holds the table,
        so set it before about 11-10: this table's vacuums are short today, and
        index passes of hours will outlast those retries too. A later
        `-e autovacuum_tuning_revert=true` reverts the whole trial, this table
        included only while it is in the list. A plain run of the tag refuses,
        so it cannot lower those two by accident;
        `-e autovacuum_tuning_full_list=true` asks for the whole list. As a
        reviewed migration instead it would need the same lock timeout and a
        retry:

        ```sql
        ALTER TABLE contract_close_report_evidence SET (
            autovacuum_vacuum_cost_delay = 2,
            autovacuum_vacuum_cost_limit = 200,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 50000000
        );
        ```

      - **At the C5 cutover** the entry moves to
        `contract_close_report_evidence_legacy`, the plain table's new name,
        which keeps its options. The old name is then the partitioned parent,
        where `ALTER TABLE ... SET` of these options errors ("cannot specify
        storage parameters for a partitioned table"), so the tag would fail.

### C6. Later, on size triggers or decisions

- **`audit_device_event`** (31 GB):
  - About 1.4M rows a day, deleted hourly at 180 days by `event_time`. It
    should level off near 75 GB.
  - Only if it passes about 100 GB, switch to monthly `RANGE (event_time)`.
    Its primary key already leads with `event_time`; `UNIQUE (event_id)`
    would go.
  - Partition by `event_time`, not `event_id`: backfills mint fresh ids for
    historical event times (`model/audit_provider_sweep_model.go`).
  - A backfill or rollup can write an `event_time` older than the oldest
    partition. Without a DEFAULT partition the insert fails, so refuse or skip
    such rows explicitly.
  - Tests: a historical event with a fresh id; a daily rollup rerun across a
    partition boundary, contributing once; pruning in the stats queries.
  - Name the event tables one by one:
    - The other event feeds are small.
    - `audit_provider_state` and `audit_device_state` are mutable state, not
      event feeds.
    - `audit_account_payment` keeps its unique event id, which is the Circle
      idempotency key.
- **`search_provider_stats`:** daily `RANGE (period_start)` would match its
  30-day retention, but buys little at 4.3 GB once Part B fixes its upsert.
- **`st_provider_usage_archive`** (1.5 GB): one-year retention (decided
  2026-10-24). It grows about 20 GB a week once contract retention archives
  every retired week.
  - **Partitions:** weekly by contract week, on the contract tables' bounds
    (Monday 00:00 UTC, through `contract_id_floor()`). Archive writes land in
    weeks long past, so weeks exist from the oldest contract (2026-06-01)
    onward, created ahead of the contract weeks being retired.
  - **Retention:** a week drops once its upper bound is 52 weeks past. A drop
    bypasses the append-only guard, so only the retention registry drops it.
  - **Cutover:** not a plain copy. The insert guard requires the matching live
    `transfer_contract` row (`db_provider_usage_archive.go`), so an
    already-archived row can't pass it again once its contract is gone. The
    table is small, so one migration copies it into the partitioned table
    with the guard bypassed for that copy only. It then checks the copy
    exactly (row count, and per-week sums of usage) and swaps the names under
    a write lock.
  - **Tests:**
    - an archived row whose contract is gone;
    - a terminal contract archived during the migration;
    - proof fields and usage totals compared before and after;
    - the migration restarted midway;
    - a week dropped at 52 weeks and not before.
  - **Implemented (2026-10-24):** `db_provider_usage_archive_partition.go`.
    - **Family:** registered in the A7 registry as `st_provider_usage_archive`:
      weekly by `contract_id` on the contract weeks, 4 weeks ahead, 52 weeks'
      retention, out of the REINDEX rotation. The runway and retention tasks
      and the REINDEX exemption come from the registry's wiring.
    - **Cutover:** one SQL migration, one transaction, so an interruption
      leaves the plain table as it was and the next run starts over:
      - read committed, then an EXCLUSIVE write fence on the archive;
      - a staged parent with the published columns, keys and the old table's
        grants, a partition per week, and a DEFAULT partition;
      - the copy, then the per-week check: rows, rows without proof, usage
        bytes and a hash of every row's proof fields;
      - the row and TRUNCATE guards, then the swap under ACCESS EXCLUSIVE.

      A capture waiting at the fence lands in the partitioned table.
    - **Guard bypass:** the staged parent has no guard until the copy is
      checked, and no other session can see it before the commit. The guard
      function is unchanged, so no opt-in exists that could forge proof later.
    - **Deviations:**
      - *A DEFAULT partition, never dropped.* It takes ids outside every week,
        such as test contracts with random ids, contracts older than the first
        week, or a contract archived after its week was dropped. A capture
        therefore never fails. The trade: a week whose rows reached DEFAULT
        because the runway was 4 weeks behind can no longer be attached, so the
        runway alarm matters.
      - *Weeks start at the oldest live or archived contract's week,* clamped
        to 2026-06-01 and the current week. That is 2026-06-01 on main; a fresh
        database starts at the current week.
      - *The drop opt-in is checked in the drop transaction, not by the
        database.* Refusing a plain `DROP TABLE` takes an event trigger, which
        needs a superuser, and the application role is not one
        (`local/postgres/initdb`). The family's `DropFence` refuses a drop
        without `urnetwork.usage_archive_retention`, a range that is not one
        week, and a week the database's clock does not yet put 52 weeks past.
      - *No drop precondition.* A contract archived after its week was dropped
        lands in DEFAULT.
    - **Monitor:** the v746 custody contract reads the partitioned layout,
      with the archive's guards on every partition. A new catalog contract pins
      the partitioned shape at the cutover's version, which comes from the
      migration list.

### C7. Not partitioned

| Table | Why not | Instead |
|---|---|---|
| `pending_task` | `UNIQUE (run_once_key)` cannot include a partition key, and every run-once producer depends on `ON CONFLICT (run_once_key)`. Rows can live indefinitely (backoff, far-future run times), so no range empties. Keyed on `available_block`, rows would move between partitions on every claim and heartbeat. | A1, A2, B |
| `network_client_connection` | Rows go 8 hours after disconnect, but provider connections last for days, so a connect-time range does not empty. The hot reads have no time bound. | B. If that is not enough, move closed rows to an append-only history partitioned hourly by `disconnect_time`. |
| `st_client_key_history` | A `client_id` range is a cohort of clients, not an age: an old, active client appends a new generation today, so its range never empties. A time key would make every `client_id` lookup probe every partition. | D |
| `network_client`, `provide_key` | Mostly live. Retention is per row, by state. `network_id` reads and the reap scans would probe every partition, and a drop would bypass the client-delete triggers and cascades. | D |
| `network_client_location_reliability` | One mutable row per client. No reader has a time bound. | B |
| `network_client_location` | A 1:1 child of the connection table. | It follows that table's lifecycle. |
| `device`, `transfer_balance`, `transfer_debit_journal`, `client_connection_reliability_score`, `provider_egress_probe_cycle`, `provider_url_probe_run`, `network_client_handler` | Entities, queues or derived tables with no droppable time range. | A1, B |
| `legacy_settlement_intent`, `user_auth_attempt` | Being retired. | B |

## Part D: identity churn needs retention

`network_client` (455 GB), `provide_key` (195 GB) and `st_client_key_history`
(495 GB) hold about 1.1 TB, mostly live.

Hosted proxy windows mint one child client per candidate exit
(`authNetworkClientWithParentState`). That was 57 a second at baseline and
240–760 a second on 10-21 and 10-22 (SIGNALS.md §14.8). Each child adds:

- a `network_client` row and its provide keys;
- a key registration of about 4.7 KB on disk. `st_client_key_history` grew
  4.3 GB an hour on 10-22, the largest share of the database's 15.1 GB an
  hour (SIGNALS.md §2.4f);
- connections and contracts.

Changes:

- **Hard-delete retired hosted identities sooner.**
  - Today a retire is a soft delete (`RemoveNetworkClient`), and the hard
    delete comes 30 days later (`NetworkClientReapAfterDeactivate`).
  - Hard-delete them 1 day after retirement, well past the 75-minute contract
    linger, after checking the close and settlement readers. Top-level
    clients keep their current policy.
- **Delete provide keys at deactivation.** An inactive client cannot be a
  contract destination.
- **Make `SetProvide` write only the difference.** It deletes and re-inserts
  every key on every Provide message, changed or not.
- **Give `st_client_key_history` retention, for clients that are gone.**
  - Its immutability trigger needs a guarded opt-in, as migration 857 gives
    close evidence.
  - Original-close verification reads this history
    (`model/contract_close_original.go`). So the horizon must outlast every
    close report that can still arrive for the client's contracts.
  - Delete the heads first. `st_client_key_head` references history, and a
    retained head marks a complete archived history
    (`db_client_key_policy_history.go`), so a client's history goes only after
    all of its heads.
- **Decided (2026-10-24):**
  - retired hosted identities and their provide keys: hard-deleted 1 day after
    retirement;
  - key history of a client that is gone: deleted 91 days after it's gone,
    aligned with contract retention, so it outlasts every close report;
  - bringing the mint rate down at the source is a protocol and product
    change outside this plan.
- **Implemented (2026-10-24):** branch `feat/pm-identity`
  (`db_identity_retention.go`, `model/network_client_retired_hosted.go`,
  `model/st_client_key_history_retention.go`).
  - **Which children are hosted.** `source_client_id` marks every child, not
    only hosted ones. A hosted identity is a child whose parent has a
    `proxy_device_config`: a proxy's local authority mints only under the
    proxy's own client. This is the same test as SIGNALS.md §14.8. Other
    children keep the 30-day reap, for two readers:
    - ST epoch reliability joins `network_client` with no `active` filter
      (`GetStEpochClientReliability`), so a child that earns would lose an
      unclosed epoch's payout;
    - the client ancestry walk reads inactive parents
      (`ResolveClientRootInTx`), so a deleted child would break its own
      children.

    Hosted windows are leaves, and payers behind the proxy host's shared
    egress.
  - **Readers checked for the 1-day delete:**
    - **Contract creation:** reads only active rows.
    - **Close, expiry, settlement and payout:** use the network ids copied
      onto `transfer_contract`, `contract_participant` and the sweeps, and
      never read the client directory.
    - **Original-close verification:** reads key history, not
      `network_client`.
    - **Usage metering:** reads a payer child's row about 2 minutes after
      settlement.
    - **Stats:** filter `active AND source_client_id IS NULL`.
    - **Contract route rejection cache:** a missing destination is not
      terminal, so a deleted window's stale return route is re-read once a
      minute per API process instead of every 6 hours. Not changed.
  - **Reap.** Task `remove_retired_hosted_network_clients`: every 5 minutes,
    a 2-minute budget, pages of 5,000.
    - It reads a new partial index, `network_client_retired_child_deactivate_time
      (deactivate_time, client_id) WHERE NOT active AND source_client_id IS
      NOT NULL`, with a cursor, so each retired child is examined once. A
      window that is still connected is passed.
    - The index migration is enrolled in completion recovery, so the index
      can be built out of band beforehand with the same `CREATE INDEX
      CONCURRENTLY`, and the deploy then only checks it.
    - Dependents go after each page commits. The shared cascade now also
      deletes roles and the whole provide mirror.
    - A chain starts at the horizon. Windows retired before its first run
      age out through the 30-day reap, so a deploy deletes no backlog at
      once.
  - **Removed and expired proxies (2026-11-05).** Task
    `remove_retired_hosted_proxy_clients` hard deletes an inactive client
    with a `proxy_device_config` two days after its deactivation
    (`model.RemoveRetiredHostedProxyClients`).
    - **Why.** Nothing reactivates a client, so a removed or idle-expired
      proxy is dead at its deactivation. Its `proxy_client` row stayed until
      the 30-day reap, though, and every proxy instance restores and
      reconciles all rows of its (host, block) as WireGuard clients. On Main,
      92% of the 3.79M `proxy_device_config` rows were inactive, and about 93%
      of the 823k configured WireGuard clients were theirs.
    - **Order.** Two days is after the 1-day window reap, whose hosted test
      reads the proxy's config, so a proxy's windows go first.
    - **Walk.** `proxy_device_config` in `proxy_id` order with a cursor, pages
      of 5,000, at most 5,000 deletions a run. A run with work left continues
      a minute later, and a finished pass starts the next an hour later. A
      deploy paces the existing backlog instead of deleting it at once.
    - **Unchanged.** The idle window (`TopLevelClientIdleExpiration`, 30
      days) is untouched: of the active proxies used again after their first
      day, about 16% were last used 21 to 30 days ago.
  - **Provide keys at deactivation.** Every deactivation deletes the
    client's keys in its own transaction, and their mirror after the commit:
    `deactivateLockedNetworkClientsInTx`, which covers every removal path, the
    prober drain and session cleanup, and the abandoned top-level marker.
    `SetProvide` locks the client row FOR KEY SHARE before it writes. So it
    commits before a deactivation, or it finds the client inactive and
    writes nothing (counted, logged at V(1)). A client with no row is still
    written: the tests rely on it, and the orphan sweep removes such keys.
  - **`SetProvide` writes the difference.** One read committed transaction
    under a per-client advisory lock: an unchanged set writes no
    `provide_key` row, and a changed one deletes, upserts or keeps each mode.
    **Deviation:** it still records one `provide_key_change` per provide. The
    announce loop counts it as a provide change, which invalidates a
    reliability block, so stopping it for unchanged sets would change
    provider reliability scoring. That is the owner's decision.
  - **Key history retention.**
    - A new table, `st_client_key_gone (client_id, gone_time)`, is written
      by the `network_client` delete trigger. A child is gone at its
      deactivation, or at its delete if it was still active. A top-level
      client is gone at its own reap.
    - The history guard admits a delete only under
      `urnetwork.client_key_history_retention = on`, and only for a client
      gone more than 91 days that has no client row and no head left.
      Update and truncate (a new statement trigger) stay refused.
    - Task `remove_gone_st_client_key_history`: every 15 minutes, a 4-minute
      budget. In one short transaction per 500 clients, ordered by
      `st_client_key_gone_gone_time`, it deletes their heads, then their
      history, then their records, and then their legacy Redis key.
    - A weekly discovery pass over the heads records clients deleted before
      the migration, as gone from the first pass. Their history goes 91 days
      after it.
  - Both migrations have monitor suffix contracts, which find their versions
    by migration content rather than by number.
  - The index build on `network_client` outlasts A6's 15-minute
    `transaction_timeout`, so the migration runner now runs every online
    migration through `WithoutTransactionTimeout`. This branch carries a
    minimal version of it; `feat/pm-horizon` owns the helper.

- **Updated (owner, 2026-11-01): key history follows the contract horizon.**
  - The retention deletes a gone client's history once the contract horizon
    reaper's horizon has passed since the client went, while the reaper's
    `mode` is `on`: the `horizonDays` of `{contract_horizon}control` as the
    reaper narrows it. That is 91 days by default, down to the reaper's floor,
    35 days since 6558752b0. A dry run, the reaper off, no control or an
    unreadable one keep 91 days.
  - Migration 904 moves the guard's fixed 91 days to
    `st_client_key_history_retention_floor()`, 30 days
    (`server.ClientKeyHistoryRetentionFloor`). Both the guard and the
    retention's batch read it. It changes function definitions only, and its
    rollback (`ClientKeyHistoryRetentionFloorRollbackSql`) restores 91 days for
    both. The readers it keeps safe are listed in `db_identity_retention.go`.
  - The deletes have their own brake, `{client_key_history_retention}control`:
    `mode` on or off and `maxClientsPerSecond`, read before every batch, 150 a
    second by default (about 5M clients a day) so a backlog ramps under
    watch. A pass resumes from a (gone_time, client_id) cursor. The first
    deletes come when the oldest records (2026-10-24) reach the horizon:
    about 2026-11-28 at 35 days, when the 2026-10-24..27 records (about 58M
    clients) come due together.
- **Measured on main (2026-11-02): the records already carry the true time,
  and the first deletes come about 2026-11-13, not 11-28.**
  - The table starts at 2026-10-09 17:52, its first signed row. Nothing in it
    reaches the guard's 30 days before 11-08.
  - A child's record carries its deactivation whenever the record is written.
    In a sample of 1,656 gone clients, `gone_time` was within an hour of the
    client's last key registration for 92.5% and within a day for all, and no
    close report landed more than 3.3 s after it. The 2026-10-24..27 records are
    hosted windows that went on those days, so they have no earlier time to
    move to.
  - About 94M registrations of children deactivated 10-09..10-23 (three samples:
    88M to 101M) are still in `network_client`. The 30-day reap records them from
    11-08 with those deactivation times, so they come due first, 11-13..11-27 at
    35 days. About 43M more, of children deactivated since 10-24 and not yet
    reaped, come due with their own day.
  - Top-level clients, the only ones recorded at their reap rather than at their
    deactivation, hold under 1% of the rows and add under 100k a day. Recording
    their deactivation would save 3 to 7 GB at steady state, which doesn't justify
    a trigger migration.
  - There is nothing to backfill. Recorded children already carry their
    deactivation, and no top-level client with key history can reach its 30-day
    reap before 11-08. A child reaped while active leaves only `auth_time`, which
    a connection lasting weeks doesn't move, so it proves no earlier time.
  - The brake's default of 150 a second is 5M to 8.6M clients a day. That is below
    today's 13.7M registrations a day and the cohorts of up to 19M a day due from
    11-15, so it has to be raised before then.
- **Updated (2026-11-02): the brake can set the retention's own horizon.**
  - `horizonDays` on `{client_key_history_retention}control` takes the place of
    the reaper's horizon for key history, whatever the reaper's mode, down to the
    guard's 30-day floor. A value that doesn't parse keeps 91 days. Without the
    field nothing changes. It is read once a run.
  - At 30 days the first deletes come about 11-08, when the 30-day reap first
    records children with key history, and the table peaks about five days of
    registrations lower, about 190 GB at today's rate. The readers it keeps safe
    are the ones `db_identity_retention.go` lists for the floor; none reads key
    history for a contract the reaper keeps.

## Cutover requirements

Every table swap or partition cutover in this plan needs:

- a write fence or change capture, and an exact-copy check under it;
- bounded lock waits (`lock_timeout` and retry), never an unbounded queue;
- restart behavior for each step;
- a task drain, where one is used, that covers running completions and Post
  retries, not only new claims;
- a rollback point that keeps writes made after the swap;
- tests with fixed clocks and barriers: concurrent writers, a crash before and
  after the swap, and the first partition boundary.

## Decisions

All decided on 2026-10-24; see "Final decisions" at the top. No open owner
questions remain. Two confirmations happen during implementation:

- **C2:** confirm that every egress submitter's retry repeats its
  `measured_at`. If one doesn't, add the per-run `run_id` check.
- **A4:** at the PostgreSQL 19 upgrade, confirm REPACK's `wal_level` needs and
  its lock behavior.

## Order of work

1. **Edge-2 maintenance:** VACUUM FULL of everything that fit (done). The five
   largest tables wait for the storage expansion (in progress) and the
   contract cutover.
2. **Phase 1, stop the queue bloat:** A1, A2, A3, and Part B's first two rows
   (`pending_task` heartbeats, idle chains).
3. **Phase 2, the rest of Part B,** including retiring `user_auth_attempt`
   and `legacy_settlement_intent`.
4. **Phase 3, the horizon and measurement:** A6 (inventory, timeout, horizon
   signal) and the A4 bloat measurement and signal. A5 is coded behind its
   playbook tag, not applied.
5. **Phase 4, the registry:** A7, with C2 as its first new family.
6. **Phase 5:** C3 and C4.
7. **Phase 6:** C5 and C6.
8. **Phase 7:** Part D.
9. **Contract cutover** (`CONTRACT-PARTITION.md`), when the owner schedules it.
10. **After the PostgreSQL 19 upgrade:** A4 compaction, reported first.

Every change ships with tests (owner rule). A change with a migration merges
to main before any database test applies it.
