# Contract statements locked every partition of the contract tables (incident 2026-12-01)

Branch `fix/contract-partition-lock-fanout-1201`, from main 2cea6c4c9.

## What happened

From 2026-11-26 the database did the same work at a rising cost. On 2026-12-01 its latency stayed high all day.

Same hour every night, 02:00–04:00 UTC, below the load at which anything queues:

| Night | Transactions/s | CPU cores per 1k transactions/s | Active time per transaction | Relation locks (all backends) |
|---|---|---|---|---|
| 11-22 | 44.2k | 0.75 | 0.4 ms | 3.3k |
| 11-23 | 38.0k | 0.83 | 0.5 ms | 3.0k |
| 11-24 | 39.3k | 0.99 | 0.6 ms | 7.4k |
| 11-25 | 38.5k | 0.95 | 0.5 ms | 6.2k |
| 11-26 | 35.6k | 1.28 | 0.7 ms | 10.0k |
| 11-28 | 39.8k | 1.29 | 0.8 ms | 10.6k |
| 11-30 | 38.9k | 1.28 | 1.1 ms | 8.6k |
| 12-01 | 39.3k | 1.43 | 2.3 ms | 7.5k |

- Contracts created (2.2–3.0k/s), rows read and written, and buffer hits were flat or lower across those nights.
- The steps line up with the contract partition milestones: the cutover swap on 11-23/24, and the first daily partitions from 11-25.
- On 11-27, max_locks_per_transaction went from 64 to 512 for "fast-path lock overflow since the daily contract partitions".
- By 12-01 the database ran at its CPU ceiling even at night (load 110–166 on 96 CPUs; 200–330 by day).
- At that point the hottest pages convoyed.
  - The contract insert took 42 ms a call against 2.6 ms long-run, while doing the same 43 buffer hits and 2 KB of WAL.
  - 39–91 insert backends at a time waited on LWLock BufferContent.
  - ProcArray group commit and WALInsert waits followed.
- PgBouncer's 704 servers filled, and its queue reached 300–750 clients. Callers that gave up in that queue cost connect ~240 new database connections a second.
- edge-2's TCP retransmits rose with the churn, not ahead of it. Over 10 days hourly, they correlate +0.98 with new connections, against +0.78 with database active time; that is ~4.3 retransmitted segments per new connection.

## Root cause

Every contract table is partitioned by `contract_id`, a partition a UTC day (CONTRACT-PARTITION.md).

A statement that names one contract by its id, `WHERE contract_id = $1`, prunes to that contract's partition only when its plan knows the id:
- **A custom plan knows it.** PostgreSQL makes one for a prepared statement's first five executions.
- **The generic plan doesn't.** PostgreSQL may cache it from the sixth execution on. It keeps every partition and prunes when the executor starts.
- **PostgreSQL 18 locks first.** Before the executor starts, it locks every relation of a cached generic plan: every partition of every contract table the statement names.

The contract lifecycle's statements are such statements. Admission, the close report's lock and reads, the close increment, settlement's locks and reads, the outcome claim, the escrow reservation read and the extender insert all name their contract by id. Each one took a lock on every partition of each contract table it touched. On 12-01, read from `pg_locks`:
- the lifecycle backends held 57–82 relation locks each on average;
- a contract insert's transaction held 7.5 of the 11 `transfer_contract` partitions on average, with 39 index locks;
- a settlement lock's transaction held 107 locks, 21.5 of them partitions of the other contract tables.

Each day adds a partition to every contract table, and three days ahead are made in advance. They retire only at the contract horizon reaper's horizon, which is 18 days on Main. So the locks, and the executor work per statement, grow by a partition a day until about 23 a table.

The hot reads of unexpired contracts had the same problem, found before the first daily partitions (C1 readiness, 2026-11-17). They were fixed with day bounds the planner prunes on (contract_id_bound.go). The statements that name a contract by its id were left to `contract_id = $1`, which prunes only in a custom plan.

## The fix

Each of these statements bounds its contract id column to the partition day of the id it names. It uses the hot reads' one-element ALL arrays:

```sql
contract_id = $1 AND contract_id >= ALL (ARRAY['<day start>'::uuid]) AND contract_id < ALL (ARRAY['<next day start>'::uuid])
```

The bounds are literals written into the statement when it runs (`renderContractIdDays`):
- PostgreSQL prunes every other day's partition when it plans the statement, in a generic plan as in a custom one. A cached generic plan then names and locks one partition of each table.
- An ALL array is never an index condition, and the planner doesn't pair it with the equality into a range estimate. Each statement keeps the plan its contract id equality gives it.
- A contract id always lies in its own day's bounds. Its leading 48 bits are its minting millisecond, and the partition key's day is that millisecond's day. So the bounds never remove a row the statement would otherwise read.
  - On the plain tables before a cutover, and on the legacy partition, they are filters every row of the id passes.
- The last day an id can name (year 10889) bounds above at the largest id instead of wrapping.

**Why this form.** It is the safest of the three that prune at plan time:
- **Addressing a partition directly by name** (`transfer_contract_p20261201`) bypasses the parent: its triggers, the legacy and default partitions, and a partition that isn't made yet. It would also need a partition-name map that the registry already owns.
- **Custom plans for these statements** (`SET LOCAL plan_cache_mode = force_custom_plan` in their transactions, or an unnamed statement each time) would plan every execution. The benchmark below measures that cost against the bounds.
- **The bounds** keep the parent, keep the statements' plans, and add no planning: a generic plan is made once per statement per day.

**How statements take their bounds.** A long statement takes them with `boundContractIdEqualities(sql, "contract_id=$1", n)`:
- it wraps each of the statement's `n` equalities as `(contract_id=$1 AND <bounds>)`;
- it skips `contract_id=$10` and qualified or longer names;
- it fails at process start if the count drifts.

A join that carries the id to a second contract table by equality bounds that table's column too. The planner propagates equalities, not the bounds.

### Statements bounded

| Statement | File | Rate on Main (12-01) |
|---|---|---|
| close increment (`WITH prior …`, contract_close and contract_close_report reads) | subscription_model.go | 3.4–7.7k/s |
| close report order lock and prior report | subscription_model.go | 1.2–4.7k/s |
| close report admission lock, legacy increment, pending | contract_close_report.go | 2.5k/s |
| escrow reservation rows (lateral) | subscription_net_escrow_settlement_cache.go | 2.5k/s |
| outcome claim, and the retired contract's | subscription_model.go | 1.5–2.5k/s |
| settlement rows lock and closes | subscription_settlement_owner.go | 1.5k/s |
| admission's published check | subscription_redis_admission.go | 1.5k/s |
| escrow settlement: contract lock, mode, balances, legacy balance lock | subscription_model.go | 1.5k/s |
| contract extender insert (the contract join) | subscription_model.go, subscription_contract_publication_clock.go | 1.4k/s |
| settle: completion lock, escrow, outcome lock | subscription_model.go | 1.1k/s |
| reservation recovery state (contract, escrow, journal) | subscription_redis_recovery.go | 0.6k/s |
| companion origin unexpired, with and without the shard clock | subscription_contract_expiration.go | 0.5k/s |
| settlement metadata contract lock | subscription_net_escrow_settlement_cache.go | — |

These are the statements by one contract id at or above ~500 calls/s in `pg_stat_statements` on Main, plus their transactions' siblings. The model inventory has 79 statements by `contract_id = $N` on the contract tables. The rest are rare: expiry repair, legacy settlement, force close, stream binding reads. They are left as they were, and each could take the same bound the same way.

### Not changed, and why

- **Days ahead (`ContractPartitionAheadDays` = 3).**
  - The statements above no longer plan or lock any day ahead, so the days ahead cost only the reads without a contract id bound: for example the payer open sum, ~18 calls/s a partition.
  - Cutting them to 1 also lowers the runway the monitor pages on (SIGNALS.md §2.4h; MonitorRunwayRanges 2), which the registry refuses below the ahead count.
  - That is a monitor change, run and verified elsewhere, for a small gain after this fix. It is left for the owner and the monitor's developer to decide.
- **transfer_contract's escrow revision trigger.**
  - `transfer_contract_escrow_revision` fires once for each statement that inserts, updates or deletes contracts (`db_net_escrow_revision.go`, `db_net_escrow_redis_admission.go`).
  - It reads `transfer_escrow` through a lateral on the contract ids of its transition tables. Those ids are values of the rows, not of the plan, so no plan prunes by them, and the read opens and locks every escrow partition.
  - The root-cause test logs this for the outcome claims: 20 relations of other days' escrow partitions.
  - Fixing it is a migration: a new function body that bounds the escrow read by the days of the transition table's contracts, planned with those days known (`SET plan_cache_mode = force_custom_plan` on the function, or dynamic SQL).
  - Every migration needs its monitor contract, and the monitor's tests run only on the monitor developer's machine. It is the next step, for the owner to schedule with them.
- **The bound on daily partitions per table.** The contract horizon reaper's horizon retires days: 18 days on Main, 14 at the floor. The count of partitions a table therefore stays at the horizon plus the current day, the days ahead and the legacy partition. With the bounds, the statements by contract id lock one of them whatever the count; the benchmark shows it at 2, 11 and 18.

## Services

The bounded statements are in `model` and run in:
- **connect, and api's `/connect/control`**: contract creation, close reports and foreground settlement, through `controller/connect_controller.go`;
- **taskworker**: scheduled and force closes, expiry, deadline settlement and reservation recovery (`taskworker/work`).

The change is SQL text only. There are no migrations, no new settings and no new metrics. A process with the fix and one without it can run side by side.

## Tests

Pure (model):
- `TestContractDaysOfIdsAreTheirPartitionDays`, `TestContractDaysOfIdsSpanTheirDays`, `TestContractDaysOfTheLastDayEndAtTheLargestId`: the bounds are exactly the id's partition day, at its edges and across days, and saturate at the last day.
- `TestBoundContractIdEqualitiesBoundsEachEquality`: each equality is bounded, `$10` and qualified names are not matched, and a drifted count fails.
- `TestRenderContractIdDaysWritesTheDays`.

Root cause (model, DB, local test env), `TestContractIdStatementsPlanAndLockOnlyTheirDay`:
- The database is cut over six days back, so each table has 11 partitions.
- Each statement above runs as its caller runs it, prepared, in a generic and in a custom plan.
- It plans and locks no partition, or index of one, outside its contract's day.
- The same statement without its bounds, as it ran before, locks other days' partitions in the generic plan. This shows the root cause against each statement's own text.

`TestContractIdStatementLocksDoNotGrowWithPartitions` is the same check at 5, 11 and 18 partitions a table: one partition locked with the bounds, all of them without.

Fail before: with the bounds emptied (`contractIdDaysBoundSql` returning `true`, so the statements run as they did before), `TestContractIdStatementsPlanAndLockOnlyTheirDay` fails at its first statement. The close report order lock, in a generic plan, locks `transfer_contract_p20261127`, the other days' partitions and their indexes.

Pass after: both tests pass, along with the pure tests. With the bounds, every statement holds 8–33 relation locks in a generic plan; without them it holds 29–245, of which 20–190 are other days' partitions and their indexes. The claim updates also show a remaining fan-out from a trigger, described under Not changed.

## Benchmark

`TestContractIdDayLifecycleBenchmark` is opt-in (`URNETWORK_CONTRACT_DAY_BENCH=1`). It runs a lifecycle transaction of 11 statements by the contract's id and rolls it back. The variants run interleaved, ABAB, for several rounds. CPU is the backend's own, from `/proc/<pid>/schedstat` in the local test database container (PostgreSQL 18.6).

Backend CPU per transaction is the median of 8 runs of 200 transactions each. Relation locks are those the transaction holds at its end, counting the catalog locks of the `pg_locks` read; the second figure is contract partitions and their indexes.

| Partitions a table | Plan cache mode | Before (no bounds) | After (day bounds) | CPU change | Locks before → after |
|---|---|---|---|---|---|
| 2 | default (auto) | 1,530 µs | 1,137 µs | −26% | 100 (48) → 32 (16) |
| 11 | default (auto) | 2,089 µs | 1,239 µs | −41% | 145 (92) → 50 (34) |
| 18 | default (auto) | 2,023 µs | 1,106 µs | −45% | 180 (127) → 64 (48) |
| 2 | generic forced | 1,450 µs | 1,230 µs | −15% | 42 (23) → 32 (16) |
| 11 | generic forced | 1,067 µs | 1,160 µs | noise | 123 (104) → 50 (34) |
| 18 | generic forced | 1,078 µs | 871 µs | −19% | 186 (167) → 64 (48) |
| 2 | custom forced | 2,222 µs | 2,882 µs | noise | 133 (63) → 129 (59) |
| 11 | custom forced | 2,487 µs | 2,832 µs | noise | 187 (117) → 147 (77) |
| 18 | custom forced | 2,155 µs | 2,040 µs | noise | 229 (159) → 161 (91) |

What it shows:
- **Under PostgreSQL's default plan cache mode, which is Main's,** the bounds cut the lifecycle transaction's database CPU by 41–45% at 11–18 partitions a table. Its cost no longer grows with partitions: 1,137, 1,239 and 1,106 µs at 2, 11 and 18, against 1,530, 2,089 and 2,023 µs without the bounds.
  - The default mode explains why the cost grew. Without the bounds, a statement's generic plan is costed over every partition. Against the custom plan's one partition it looks many times dearer, so PostgreSQL plans most executions anew, and the generic plan it does use locks every partition.
  - With the bounds, the generic plan names one partition. It costs what the custom plan does, and PostgreSQL keeps it cached.
- **Forcing custom plans, the alternative to the bounds, costs the most**: 2,000–2,900 µs per transaction, about twice the bounded generic plans, because it plans every statement every time.
- **Locks fall to the contract's day.** The transaction holds 48 relation locks at 18 partitions, the same as at 2, against 127 without the bounds.

## Rollout

1. Merge to main. The nightly deploys every service from main, or deploy connect, api and taskworker with the next release.
2. Order doesn't matter: each statement is independent, and every process may run either version.
3. Watch on Main after the roll:
   - relation locks per backend (`pg_locks` by pid) should fall to the contract's day;
   - the night CPU per 1k transactions/s should fall back toward 0.8;
   - the contract insert's mean should fall back to a few ms, and BufferContent waiters should drop;
   - PgBouncer waiting, and connect's new connections, should drop.

## Risks

- **A contract id that doesn't lead with its minting millisecond.** Every server-minted id does (`server.NewId`), and the partition key relies on it, so any id the tables hold lies in its partition's bounds by construction. A foreign id names the day of its leading bytes and lies in that day's bounds.
- **Plan cache entries.** A statement's text carries its day, so each connection prepares each statement once a day, and twice around midnight. That is ~25 more entries a connection in pgx's statement cache (512) and PgBouncer's (`max_prepared_statements` 1024).
- **Rendering cost.** One string replacement a call, microseconds.

## Rollback

Revert the merge, or deploy the previous build. No data or schema changes to undo.
