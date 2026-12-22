# HOT contract closes: the side-table plan

The owner chose the full redesign on 2026-12-17 and approved all of its steps on 2026-12-22:
moving the code over, switching it on and filling the tables, and dropping the ten indexes
after the fill and a week of checks. The results of the checks are shown to the owner before
the drop. This document is the phased plan, with what each phase costs Main, its gate and its
rollback. Phases 1 and 2 are built (§4). No operator step runs inside a freeze. The freezes are
daily 17:30–19:30Z, the export nights, and any epoch close window.

Main keeps contracts for 16 days (the reaper's horizon, 18 until 2026-12-20).

## 1. Why a close is never HOT

A contract's close sets `outcome`, `close_time` and `provider_usage`, and with them the stored
generated `open`. Ten indexes of `transfer_contract` read one of those columns in their keys or
predicates, so each close writes:

- a new heap tuple, usually on another page;
- an entry in every index of the table.

Catalog reads on 2026-12-17:

- 25 daily partitions;
- heap 1,248 GB, indexes 815 GB;
- about 213M updates of a day's partition, 10M of them HOT and 127M moved to another page.

The ten indexes are 250 leaf indexes, 433 GB in all:

| index | size | replaced by |
|---|---|---|
| destination_id_close_time (all rows) | 210 GB | close set (destination_id, close_time) |
| closed_usage (close_time, contract_id) WHERE outcome IS NOT NULL | 116 GB | close set primary key |
| unresolved_destination_pair_create_time | 40 GB | open set destination pair |
| unresolved_source_pair_create_time | 39 GB | open set source pair |
| unresolved_payer_transfer_byte_count | 11 GB | open set payer |
| outcome_null (contract_id) WHERE outcome IS NULL | 9.6 GB | open set primary key |
| open_partial_create_time | 6.9 GB | open set open create time |
| audit_closed_null_day | 0.4 MB | close set unresolved close time |
| dispute_partial_create_time | 0.4 MB | open set dispute create time |
| usage_missing_time | 0.2 MB | unstamped set |

The index study of 2026-12-17 found every one of them needed. Each leaf was scanned that day.
Hiding each index from its readers' plans on Main multiplies their cost 10× to 30,000×, and
no subset drop makes a close HOT. The design branch `design/hot-contract-close-1216` shows two
things:

- With all ten gone, the same close is one HOT update. The triggers, the generated column and
  the remaining three indexes (pkey, destination_id_create_time, reap_time) block nothing.
- A partitioned index cannot be dropped CONCURRENTLY.

## 2. The design: trigger-kept side tables

The pattern is the one OPEN-SOURCE-ID-RETIRE.md used for one index, here applied to ten. The
tables come from migration 1071 (`contract_hot_close_schema.go`):

- **`contract_open_set`**: one row per contract whose outcome is NULL, open or disputed and
  unresolved. About 730K rows on Main.
  - Columns: id, endpoints, payer, create and expiration time, dispute, bytes, companion and
    priority. All are set at creation except dispute.
  - The primary key replaces outcome_null.
  - Partial indexes replace the open and dispute create time partials, the two unresolved pair
    partials and the payer partial; the payer index is keyed (payer, dispute, contract_id) and
    includes the bytes.
  - Churn: an insert at every creation and a delete at every close, about 2.1K/s each.
- **`contract_close_set`**: one row per contract with a close time, holding the close time, id,
  destination and outcome (NULL for a dispute closed without one).
  - The primary key (close_time, contract_id) replaces closed_usage.
  - A partial index WHERE outcome IS NULL replaces audit_closed_null_day.
  - The destination index replaces destination_id_close_time.
  - It is partitioned by close time (RANGE), with a DEFAULT partition, so a capture never fails
    for want of a leaf.
- **`contract_close_unstamped`**: contracts with an outcome and no close time. The usage guard
  refuses that for credited outcomes, and no current writer sets it, so the table is empty in
  practice. The census and the usage probes read it instead of scanning.
- **`contract_hot_close_state`**: one row, written by the operator. Its columns are
  `capture_time`, `close_set_from`, `close_set_complete_time` and `open_set_complete_time`.

**The capture.** `contract_hot_close_capture()` runs from three triggers:

- AFTER INSERT and AFTER DELETE enter it for every row.
- AFTER UPDATE OF the side columns enters it only through a WHEN clause that sees one of them
  change. So provider_usage, usage_unverified, stream_id and reap_time updates never enter
  plpgsql.

For the old row, the capture deletes the side entries it no longer has. For the new row, it
upserts the entries it has. It covers:

- creation;
- a dispute, which stamps a close time with the outcome NULL;
- a dispute settled back to open with its close time kept;
- the outcome claim, which re-stamps the close time;
- the reaper's delete;
- an origin unlink, which rewrites a final contract's endpoints;
- any path added later.

**Why the side tables are exact.** Readers that need only side columns read the side table
alone; readers that need more take its ids and read each contract by its primary key.
Exactness rests on four facts:

1. The capture runs in the transaction of every change, so every snapshot sees both tables
   agree.
2. The open set's fill copies the contracts that were open before the triggers, and proves the
   copy (`contract_hot_close_fill.go`). Neither a row lock nor a count is proof. A transaction
   whose snapshot is older than the copy's commit closes the contract, its capture deletes a
   side row it cannot see, and the copied row stays behind as an open contract for good, in the
   payer's open bytes. FOR SHARE does not prevent it: a repeatable read closer that waited
   behind the copy still reads its older snapshot. So the fill:
   - copies in batches, taking no contract's lock;
   - settles: waits until every transaction that began before the copy's last commit has ended,
     so every later capture sees every copied row and no new row goes wrong;
   - compares every side row with its contract, and every contract with its side row, each page
     in one snapshot;
   - repairs what differs, and starts again from the settle;
   - writes the state row only after a round that found nothing.
3. A contract day's partitions retire only once the reaper has deleted every row
   (`db_contract_day_retirement.go`: a leaf with a live row is never dropped), and each delete
   captures. Partition drops therefore never orphan a side row.
4. Nothing writes transfer_contract with row triggers off. Main has no logical replica and no
   `session_replication_role` use, and TRUNCATE is guarded.

`TestContractHotCloseSideTablesMirrorEveryWritePath` checks that each side table equals its
projection of transfer_contract after every write path above.

**The switch.** Each moved reader keeps its previous statement byte for byte. The side statement
is derived from it by replacing only the access path, and a mismatch panics at package init,
so no test binary starts. A reader picks the statement before it acquires its connection
(`model/contract_hot_close.go`):

- **Open set:** once `open_set_complete_time` has passed. The fill writes it after a round of
  comparisons that found nothing.
- **Close set:**
  - for a read whose window starts at or after `close_set_from`, which is the triggers' commit
    plus the 15-minute clock margin;
  - for every read once `close_set_complete_time` has passed.

A process reads the state row at most every 30 s, on its own connection, and never guesses
complete. Reads on a replica check the row in their own snapshot.
`urnetwork_contract_hot_close_reads_total{side,path}` counts the decisions, and the taskworker
dashboard shows them.

## 3. The readers

Two read-only inventories of all non-test code (2026-12-17) found:

- **Open-predicate statements:** 35 open-set scans (8 used only by tests, 5 legacy linger
  fallbacks), 32 primary-key reads and 3 triggers.
- **Close-time statements:** 13 close-time scans, 8 destination plus close-time scans, 12
  primary-key reads and 5 triggers.

A primary-key reader (`contract_id = $1`, `= ANY($1)`, or a join driven by another table) is
served by transfer_contract_pkey once the indexes go and needs no change.

| family | reader | access | phase |
|---|---|---|---|
| force-close pages | open and disputed pages (`subscription_close_page.go`) | open set, ids then pkey | 1 |
| expiry | deadline scan (`ReadOpenContractDeadlines`) | open set, ids then pkey | 1 |
| stats | open contract statistics (replica) | open set alone | 1 |
| billing | payer's open bytes (`openTransferByteCountSql`, /subscription/balance) | open set alone, index-only | 1 |
| billing | payer's due contracts (`payerDueContractsSql`) | open set, ids then pkey | 1 |
| rollups | provider transfer rollup chunk | close set alone | 1 |
| rollups, reconcile | close byte sum chunk: audit rollup and the block-9 clock tail | close set alone | 1 |
| other | degradation close count | close set alone | 1 |
| provider stats | list fallback, overview, one provider, served clients | close set; served clients ids then pkey | 1 |
| settlement, payout, escrow, horizon reaper, prober retention, origin unlink | claims, sweeps joined by id, `= ANY` windows | pkey, unchanged | 1 (tested) |
| companion/origin | the open arms of the origin reads and zero escrow (about 940/s, connect); they also need the lingering origins' own switch | open set pair, then pkey | 2 |
| pair reuse | `GetOpenTransferEscrowsOrderedByCreateTime` | open set pair | 2 |
| client close | removed client's open contracts | open set source and destination | 2 |
| prober | reported and unresolved payer scopes | open set payer (both dispute arms) | 2 |
| payer due (CLI) | summarize, digest | open set payer | 2 |
| closure scans | the startup closure page and the synchronous closure page, which walked outcome_null | open set primary key, then pkey | 2 |
| retention | close evidence week blocker (`db_contract_close_evidence_partition.go`) | open set primary key | 2 |
| epoch close | SN usage live arm and bound, amended usage, census arms (`st_provider_usage.go`, `st_extender_pool.go`, `st_provider_close_originals.go`) | close set, then pkey, once it covers the window; open arm open set, missing-time and unassigned arms unstamped set, as soon as the fill is complete | 2 |
| zero carry | evidence and confirming reads | close set destination index, then pkey. The plan of 12-17 left them on destination_id_create_time. That index has no close time, so after the drop the reads could not take a candidate's newest closes and stop at their limit | 2 |
| legacy export (operator CLI) | keep rules on the legacy leaf | none: Main has no legacy partition; retire with the record | 7 |
| no caller | `CountOpenContracts`, `GetExpiredOpenContractIds`, pair hole and resumable lease, `GetOpenContractIds*` | not moved: only tests call them; delete with the record | 7 |

An epoch's whole window was read in one block-ordered bitmap pass over the contracts. The close
set gives no bitmap of their pages, so its statement sorts the window's ids first: an id leads
with its creation time and a day's leaf is written in creation order, so the contracts are read
nearly in block order, one primary key lookup each. An hour's slice sorts in memory. A whole
7-day window, which only the v1 census still reads, sorts on disk.

The close set must be complete for most of these reads, not just recent. The provider stats
read `close_time >= now - window` with windows of 24 h to 366 days, so in practice every
retained closed contract. An SN epoch's usage reads a 7-day window during and after the epoch.
The clock tail is unbounded when an audit rollup day is missing, and the audit rollup reaches
back 12 days. No close-time reader depends on close_time − create_time being bounded.

## 4. Phases

Inert code merges with the server merge test set, as any change does. It changes nothing on
Main until an operator step. **Operator** steps run on Main, by hand, with the owner's go.

### Phase 1: inert code (built 2026-12-17)

**Code:**
- migration 1071: the four tables, their indexes and the capture function, each created only
  when absent;
- the switch;
- the side statements of the phase-1 readers (§3);
- `server.ContractHotCloseOperatorSql` and the rollback statements;
- the monitor contract: the tables, indexes, storage options and capture body, and the three
  triggers either all absent or exactly the published ones.

**Tests:**
- `TestContractHotCloseSideTablesMirrorEveryWritePath`: every write path keeps the side tables
  equal to their projections.
- `TestContractHotCloseReadersMatchTheirPreviousStatements`: each phase-1 reader returns the
  same rows in the same order from both statements on one fixture, with the ten indexes and
  again without them.
- `TestContractHotCloseReaderFunctionsAnswerAlikeOnEitherPath`: the model functions answer
  alike through the switch.
- `TestContractHotCloseSwitchWaitsForTheStateRow`.
- `TestContractCloseIsHotWithTheSideTablesInPlaceOfTheCloseColumnIndexes`: with the triggers
  attached and the ten indexes dropped, the close is one HOT update and the side tables follow
  it.
- `TestContractCloseIsAHotUpdate` stays on the design branch until the drop.

**Main cost.** The nightly's `db migrate` creates four empty tables, their indexes and one
function. It locks, scans and rewrites nothing that exists, under a 5 s lock bound, in under a
second. Every process then reads the empty state table every 30 s and keeps every previous
statement.

**Gate:** none on Main; the merge set passes.

**Rollback:** revert the merge. The empty tables are harmless, and a later migration can drop
them.

### Phase 2: the remaining readers and the operator tools (inert code, built 2026-12-22)

**Code:**
- the phase-2 readers of §3 (`model/contract_hot_close_readers_*.go`). Until the state row
  says complete, every statement is byte-identical to the one before phase 2.
- `bringyourctl db contract-open-set-fill`: the copy of §2, into the open and the unstamped
  set, then `open_set_complete_time`.
- `bringyourctl db contract-close-set-complete`: reads the contracts from before the triggers.
  With more than `--max-copy` of their closes missing (100,000) it refuses, names the oldest and
  changes nothing. Fewer are contracts the reaper keeps past its horizon: it copies and proves
  them as the fill does, then writes `close_set_complete_time`.
- The close set in the partition registry (`contract_hot_close_partition.go`): daily leaves by
  close time, today and three ahead. A day expires with its contract day and drops only when it
  holds no row. The rows of days without a leaf stay in DEFAULT until the reaper's deletes take
  them.
- A fillfactor of 42 on the contract family's new leaves, so a close's new version fits on its
  page. An open row takes about 188 bytes with its line pointer and a closed one about 432, so
  a page holds the closes of 18 rows, and 18 open rows fill 42% of it. It starts by itself once
  no index of transfer_contract reads a column a close writes, which is after phase 5: free
  room before then buys nothing. A day's leaf is no larger for it once its contracts close.

**Tests** (`model/contract_hot_close_phase2_*_test.go`, `contract_hot_close_fill_db_test.go`,
`contract_hot_close_partition_test.go`):
- each reader returns the same rows from both statements, with the ten indexes and without them;
- the state row alone moves each reader, and only as far as it says;
- the plans without the ten indexes read contracts by their primary key alone, and the zero
  carry judge and the epoch's window read no more of them than before;
- the fill finds and removes the row that a closer with an older snapshot leaves;
- the close set's days are created without waiting for a close, and drop only when empty.

**Main cost:** none beyond the registry creating empty leaves of the empty close set.

**Gate:**
- Phase-2 code is deployed in api, connect, proxy and taskworker. A process without it keeps
  the previous statements, which stay right until phase 5.
- The close set's leaves cover today and three days ahead.
- Plan proofs on Main: EXPLAIN only, light, of every side statement against the empty side
  tables.

**Rollback:** revert.

### Phase 3: the triggers and the open set's fill (operator; after phase 2 is deployed)

No step runs beside a backup or an export: a transaction that stays open for hours holds up
both the triggers' lock and the fill's settle.

**Step A, attach:** one transaction with the three CREATE TRIGGERs and the state row
(`server.ContractHotCloseOperatorSql`).

1. `bringyourctl db migrate` has run, and the gate of phase 2 holds.
2. Pick a time outside the freezes with no vacuum on transfer_contract or a leaf of it, and no
   transaction older than a minute that holds a lock there. Check `backend_xmin` while waiting.
3. Run, in one transaction: `SET LOCAL lock_timeout = '500ms';` then the statements. On a lock
   timeout, wait and try again. Never queue behind a vacuum.
4. Check that the three triggers are enabled on the parent and on every leaf, that
   `contract_hot_close_state` has its row, and that `contract_open_set` and today's leaf of
   `contract_close_set` grow. If contract writes fail, roll back at once.

**Step B, fill:** 75 minutes or more after A. A contract lives an hour, so by then the triggers
hold nearly every open contract and little is left to copy. It moves the open side of the epoch
reads too, so run it after the epoch close that is due next has finished (from 12-26 05:00Z),
not days before it.

1. `bringyourctl db contract-open-set-fill --dry-run`: counts what is missing, changes nothing.
2. `bringyourctl db contract-open-set-fill`. Options: `--batch=<n>` (1000 contracts a
   statement), `--max-rows-per-second=<n>` (20000; 0 does not pace),
   `--settle-timeout=<duration>` (30m). It ends by writing `open_set_complete_time`, and every
   process reads the open set within 30 s.
   - If it reports transactions older than the copy, end them or wait, and run it again.
   - A run that stops at any step has moved no reader.
3. `bringyourctl db contract-open-set-fill --dry-run` again: the mirror check. It must report
   nothing missing, stale or different. Repeat it through the 24 hours of the gate.

**Main cost:**
- **Lock:** SHARE ROW EXCLUSIVE on transfer_contract and its leaves, milliseconds once
  granted. Writers queue only during a wait, at most 500 ms an attempt.
- **Steady load, from A until phase 5, on top of today's:** about 6K plpgsql calls a second
  (creations, closes and reaper deletes).
  - A creation adds one open-set insert: heap plus 6 small indexes.
  - A close adds one open-set delete and one close-set insert: heap plus 2 indexes.
  - Until the ten indexes go, every close writes both the old and the new structures, so the
    waits this plan removes can get worse first.
- **Fill:** the contracts still open from before the triggers, and one comparison of about 730K
  open contracts with their side rows.
- **Disk:** the open set stays under 1 GB. The close set grows by an estimated 15 GB of heap
  and 15 GB of indexes a day, about 480 GB at 16 retained days, before the 433 GB of dropped
  indexes go in phase 5. Measure it 24 h after A, before phase 4 continues.

**Gate (24 h):**
- The mirror check stays clean.
- `urnetwork_contract_hot_close_reads_total`: the open readers report `side_table`, and the
  close readers report it for windows from `close_set_from` on.
- Contract create and close latency (p99), the WAL rate and the taskworker's overdue tasks do
  not regress.
- Autovacuum keeps up with contract_open_set.

**Rollback:**
1. `server.ContractHotCloseRollbackStateSql`. Every reader is back on its previous statement
   within 30 s.
2. Wait 2 minutes.
3. `server.ContractHotCloseRollbackTriggersSql`, under the same 500 ms lock bound.
4. TRUNCATE the side tables, which nothing reads.

The fill alone rolls back by setting `open_set_complete_time` to NULL.

### Phase 4: wait for the close set to be complete (no Main change; about 16 days after the triggers)

The close set holds every close from `close_set_from` on. Readers of recent windows switch at
once:

- the provider transfer rollup after about a day;
- the degradation count after an hour;
- the zero carry judge after its window;
- the audit rollup after 12 days;
- epoch usage for epochs that start after the triggers.

The provider stats and the clock tail need every retained close. That is true once the oldest
retained contract was created after the triggers, which is the reaper's horizon of 16 days past
them. Then:

1. `bringyourctl db contract-close-set-complete --dry-run`: counts the closes still missing.
2. `bringyourctl db contract-close-set-complete`. Options as the fill's, and `--max-copy=<n>`
   (100000). It copies the closes of the contracts the reaper kept past its horizon, proves
   them, and writes `close_set_complete_time`. Over the limit it changes nothing: run it again
   later.

Copying the closes of the days before the triggers ahead of time shortens the wait, at the cost
of its WAL: every retained close is about 2.8B rows, on the order of 250 GB. The command then
finds them in place and only proves them.

**Gate:** `path="legacy"` stays at zero for every side in every process for 7 days, including an
epoch close, and the mirror check passes again.

### Phase 5: drop the ten indexes (operator; once phase 4 has completed and its week of checks is shown to the owner)

**What:** drop the ten partitioned indexes with the escrow drop tool's admission (500 ms lock
bound, retries, never queued behind a vacuum), in a low-traffic window, in two transactions.
The monitor accepts each group as published or wholly gone, and reports a part of one as drift:

1. the seven that the open and unstamped sets replace: outcome_null, open_partial_create_time,
   dispute_partial_create_time, unresolved_source_pair_create_time,
   unresolved_destination_pair_create_time, unresolved_payer_transfer_byte_count,
   usage_missing_time;
2. the three that the close set replaces: closed_usage, destination_id_close_time,
   audit_closed_null_day.

The first group can go earlier than the second: a week of clean checks after the open set's
fill, without waiting for the close set. Every reader of the seven moves with
`open_set_complete_time` alone. The epoch reads are in between until the close set covers their
window: their undated probe and open arm read the side tables, their window still reads
closed_usage (`stEpochUsageOpenSideStatements`). The drop of the seven makes
no close HOT by itself, since the other three still read the close columns, but a creation then
writes five index entries fewer.

Run the last mirror check before the first drop. After it `contract-open-set-fill` refuses to
compare: without outcome_null it would walk every contract.

**Main cost:**
- ACCESS EXCLUSIVE on transfer_contract and every leaf until commit, because a partitioned
  index drops only as a whole.
- The locks are held for the catalog work alone. The 16.7 s of the 12-17 escrow drop were the
  removal of its files after the commit, with the locks already released.
- It frees 433 GB.
- Every close becomes HOT where its page has room (the leaves with the fillfactor). The
  new-page versions also stop adding entries to the pkey and destination_id_create_time (382 GB
  together), which then shrink over a retention cycle.

**With the drop:** the leaves that exist by then, today's and those ahead, take the fillfactor
by hand: `ALTER TABLE <leaf> SET (fillfactor = <the constant of
contract_hot_close_partition.go>)`. Later leaves take it when they are created.

**Until phase 7's migration records the drop**, `bringyourctl db audit --fix` would build the
missing indexes again: do not run it. The weekly REINDEX skips a dropped name of
`priorityReindexIndexes` by itself.

**Gate:** the phase-4 gate, and the monitor's own uses of the ten indexes moved first: the open
set probe of `monitor/postgres_checks.go`, and the pinned indexes of
`monitor/signal_migrations.go`, `monitor/migrations_usage_time.go` and the statistics checks.

**Rollback:** expensive. A dropped partitioned index is rebuilt leaf by leaf with CREATE INDEX
CONCURRENTLY and attached, hours per large index. The gate is long for that reason.

### Phase 6: verify HOT (no Main change)

On the first leaf created with the fillfactor after the drop:

- n_tup_hot_upd / n_tup_upd should approach 1;
- n_tup_newpage_upd should fall from about 127M a day toward zero;
- watch the WAL rate and the heap per day.

A page has room for its closes only once the versions they replaced are pruned, which waits for
the server's oldest running transaction. While a backup or an export holds one, closes leave
their pages whatever the fillfactor: read these numbers outside those nights. If HOT stays low
then, lower the fillfactor for the next leaves.

### Phase 7: the record (inert code, after phase 5)

- A migration that records the drop on every database (`DROP INDEX IF EXISTS`), and on a
  database with no contract attaches the triggers with a complete state row.
- The removal of every previous statement and the switch.
- The monitor contracts for the drop. `monitor/signal_migrations.go` pins closed_usage and
  `migration_current_suffix.go` audit_closed_null_day.
- The dropped names leave `priorityReindexIndexes` in `db_maintenance.go`.
- `TestContractCloseIsAHotUpdate` merges to main, where it now passes.

## 5. Dates

| phase | what | kind | when |
|---|---|---|---|
| 1 | tables, function, switch, phase-1 readers, tests, monitor contract | inert code | 12-17 (built) |
| 2 | remaining readers, fill and complete commands, close set leaves, fillfactor | inert code | 12-22 (built) |
| 3 | triggers and state row, then the open set's fill | operator | triggers once phase 2 is deployed; fill from 12-26 05:00Z, after the epoch close |
| 4 | close set completes; recent-window readers switch on the way | wait, one operator command | 16 days after the triggers, sooner with the older days copied |
| 5 | drop the ten indexes | operator, check results to the owner first | the seven open-side ones after a week of checks on the filled open set, the other three after a week on a complete close set; low-traffic window |
| 6 | verify HOT on the fillfactor leaves | read only | the week after 5 |
| 7 | record migration, cleanup, TestContractCloseIsAHotUpdate | inert code | after 6 |

## 6. Risks

- **A capture that raises fails the contract write it runs in.** For that reason:
  - the close set has a DEFAULT partition;
  - every upsert names its conflict key;
  - the function touches only the side tables.
- **A disabled or partial trigger set breaks exactness.** The monitor contract reports any
  state but none or all three exactly.
- **The billing sum reads the open set alone.** It trusts the side table's exactness, because a
  payer can hold hundreds of thousands of open contracts, too many to re-read by primary key.
  The phase-3 mirror check samples it before the drop.
- **Changing a previous statement without its rewrite fails at package init**, in every test
  and every service. That is deliberate, so a side statement can never keep an old access path
  in silence.
- **The load gets heavier before it gets lighter.** From the triggers to the drop, a close
  writes the ten indexes and the side tables. The state row's rollback takes 30 s, the
  triggers' a 500 ms lock.
- **An epoch's window becomes one primary key lookup per contract.** Locally, 300,000 closes
  with warm caches took 2.0 s from the side tables and 0.6 s before, about 5 µs more a
  contract. An hour of Main, about 2.4M closes in 15 to 20 s, should then take 25 to 30 s; the
  precompute pauses past 60 s. The first slices on the side path are compared with the previous
  statement's time before the second drop, while that statement can still run.
- **Dropping a day of the close set needs ACCESS EXCLUSIVE on its parent**, since a DEFAULT
  partition rules out a concurrent detach, and every close queues behind the request. The drop
  refuses while an old transaction holds a lock there and waits no longer than the contract
  steps' lock bound. A reaper batch can hold its lock longer than that, so drops may need several
  tries. The first one is due 16 days after the triggers.
- **Some closes from days without a leaf go to DEFAULT**: those the completion copies, and those
  an origin unlink captures when it rewrites a closed contract's destination. They leave with
  their contracts.
- **A day in which the reaper keeps a contract stays whole**, as the contract day does.
