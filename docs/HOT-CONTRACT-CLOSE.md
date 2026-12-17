# HOT contract closes: the side-table plan

The owner chose the full redesign on 2026-12-17. This document is the phased plan, with what
each phase costs Main, its gate and its rollback. Phase 1 is built (§4). Each operator step
on Main needs the owner's go, and none runs inside a freeze. The freezes are daily
17:30–19:30Z, the export nights, and any epoch close window (12-18 14:00–23:00Z for epoch 10).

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
2. The open set's fill copies the contracts that were open before the triggers under FOR SHARE.
   - A close that commits first fails the fill's re-checked WHERE.
   - A close that waits behind the fill deletes the copied row when it runs.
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

- **Open set:** once `open_set_complete_time` has passed. The fill writes it after its last
  batch and a count check.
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
| companion/origin | the open arms of the origin reads and zero escrow (about 940/s, connect) | open set pair | 2 |
| pair reuse | `GetOpenTransferEscrowsOrderedByCreateTime` | open set pair | 2 |
| client close | removed client's open contracts | open set source and destination | 2 |
| prober | reported and unresolved payer scopes | open set payer (both dispute arms) | 2 |
| payer due (CLI) | summarize, digest | open set payer | 2 |
| retention | close evidence week blocker | open set primary key | 2 |
| epoch close | SN usage live arm and bound, amended usage, census arms (`st_provider_usage.go`, `st_extender_pool.go`, `st_provider_close_originals.go`) | close set; open arm open set; missing-time and unassigned arms unstamped set | 2, after epoch 10 closes |
| zero carry | evidence reads | destination_id_create_time; they already bound create_time, so no side table | 2 |
| legacy export (operator CLI) | keep rules on the legacy leaf | none: Main has no legacy partition; retire with the record | 7 |
| tests only | `CountOpenContracts`, `GetExpiredOpenContractIds`, pair hole, `GetOpenContractIds*` | delete or move with phase 2 | 2 |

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

### Phase 2: the remaining readers and the operator tools (inert code, from 12-19)

This waits until after epoch 10's close on 12-18, with no close-path code rushed into it.

**Code:**
- the phase-2 readers of §3, each with old-versus-new tests on one fixture and plan proofs. The
  companion arms get a plan proof with the indexes present and dropped, as the linger reads
  have.
- `bringyourctl db contract-open-set-fill`. It walks transfer_contract_outcome_null in
  contract-id batches of 1,000 with `INSERT … SELECT … FOR SHARE … ON CONFLICT DO NOTHING`,
  copies the outcome-with-no-close-time rows the same way, checks the counts against the old
  indexes, and then writes `open_set_complete_time`.
- `bringyourctl db contract-close-set-complete`. It writes `close_set_complete_time` only when
  the oldest contract left was created after `close_set_from`. That is one primary key probe.
- The close set in the partition registry: daily leaves by close time, three ahead, and an
  expiry once a day's leaf holds no live row. The leaves must exist before the triggers attach.
- A fillfactor of 60 on the contract family's new leaves, so a close's new version fits on its
  page. A day's heap is about 76 GB today, and each close already writes a second tuple. This
  only takes effect after phase 5.

**Main cost:** none beyond the registry creating empty leaves.

**Gate:**
- Phase-2 code is deployed in api, connect, proxy and taskworker.
- The close set's leaves cover today and three days ahead.
- Plan proofs on Main: EXPLAIN only, light, of every side statement against the empty side
  tables.

**Rollback:** revert.

### Phase 3: the triggers and the open set's fill (operator, owner go; earliest 12-21)

**Step A, attach:** one transaction with the three CREATE TRIGGERs and the state row
(`ContractHotCloseOperatorSql`).
- Run it in a vacuum gap with `lock_timeout = '500ms'`, retrying, never queued behind a
  vacuum (the stepd pattern).
- Check `backend_xmin` while it waits.
- Run it outside the freezes and after `db migrate`.

**Step B, fill:** `bringyourctl db contract-open-set-fill`, right after A.

**Main cost:**
- **Lock:** SHARE ROW EXCLUSIVE on transfer_contract and its 25 leaves, milliseconds once
  granted. Writers queue only during a wait, at most 500 ms an attempt.
- **Steady load:** about 6K plpgsql calls a second (creations, closes and reaper deletes).
  - A creation adds one open-set insert: heap plus 6 small indexes.
  - A close adds one open-set delete and one close-set insert: heap plus 2 indexes.
- **Fill:** about 730K rows in 730 batches. It reads outcome_null (9.6 GB) and holds each
  batch's row locks for milliseconds; about 1–3 min.
- **Disk:** the open set stays under 1 GB. The close set grows by an estimated 15 GB of heap
  and 15 GB of indexes a day, about 470 GB at today's 22 retained days. Against that, the 433 GB
  of dropped indexes go in phase 5. Measure it 24 h after A, before phase 4 continues.

**Gate (24 h):**
- The mirror check on Main, light and read only, over sampled windows: the side counts and sums
  match the old indexes for sampled payers, destinations and close-time hours.
- The open readers report `side_table` and the close readers report it for windows from
  `close_set_from` on.
- Contract create and close latency (p99), the WAL rate and the taskworker's overdue tasks do
  not regress.
- Autovacuum keeps up with contract_open_set.

**Rollback:**
1. `ContractHotCloseRollbackStateSql`. Every reader is back on its previous statement within
   30 s.
2. Wait 2 minutes.
3. `ContractHotCloseRollbackTriggersSql`, under the same 500 ms lock bound.
4. TRUNCATE the side tables, which nothing reads.

The fill alone rolls back by setting `open_set_complete_time` to NULL.

### Phase 4: wait for the close set to be complete (no Main change; about 22 days, to about 01-12)

The close set holds every close from `close_set_from` on. Readers of recent windows switch at
once:

- the provider transfer rollup after about a day;
- the degradation count after an hour;
- the audit rollup after 12 days;
- epoch usage for epochs that start after the triggers.

The provider stats and the clock tail need every retained close. That is true once the oldest
retained contract was created after `close_set_from`, which is the reaper's horizon past the
triggers. Then `bringyourctl db contract-close-set-complete` writes `close_set_complete_time`.
This is an operator step, but cheap: one row and one primary key probe.

A backfill of the close set from closed_usage would shorten the wait. It is about 2.84B rows and
on the order of 250 GB of WAL on a primary already writing 36 MB/s, so it is not recommended.

**Gate:** `path="legacy"` stays at zero for every side in every process for 7 days, including an
epoch close, and the mirror check passes again.

### Phase 5: drop the ten indexes (operator, owner go; about 01-12 or later)

**What:** drop the ten partitioned indexes with the escrow drop tool's admission (500 ms lock
bound, retries, never queued behind a vacuum), in a low-traffic window. It can run as one
transaction, or as three: destination_id_close_time, closed_usage, then the other eight.

**Main cost:**
- ACCESS EXCLUSIVE on transfer_contract and every leaf until commit, because a partitioned
  index drops only as a whole.
- The hold scales with the files unlinked. The 12-17 escrow drop of one 284 GB index held
  16.7 s with 642 backends queued, so expect about 25 s for all 433 GB in one transaction, or
  about 12, 7 and 5 s split three ways.
- It frees 433 GB.
- Every close becomes HOT where its page has room (phase 2's fillfactor applies to the newer
  leaves). The new-page versions also stop adding entries to the pkey and
  destination_id_create_time (382 GB together), which then shrink over a retention cycle.

**Gate:** the phase-4 gate.

**Rollback:** expensive. A dropped partitioned index is rebuilt leaf by leaf with CREATE INDEX
CONCURRENTLY and attached, hours per large index. The gate is long for that reason.

### Phase 6: verify HOT (no Main change)

On the first leaf created with the fillfactor after the drop:

- n_tup_hot_upd / n_tup_upd should approach 1;
- n_tup_newpage_upd should fall from about 127M a day toward zero;
- watch the WAL rate and the heap per day.

If HOT stays low, raise the free space (fillfactor 50) for the next leaves.

### Phase 7: the record (inert code, after phase 5)

- A migration that records the drop on every database (`DROP INDEX IF EXISTS`), and on a
  database with no contract attaches the triggers with a complete state row.
- The removal of every previous statement and the switch.
- The monitor contracts for the drop. Today `monitor/signal_migrations.go` pins closed_usage
  and `migration_current_suffix.go` pins audit_closed_null_day.
- `TestContractCloseIsAHotUpdate` merges to main, where it now passes.

## 5. Dates

| phase | what | kind | when |
|---|---|---|---|
| 1 | tables, function, switch, phase-1 readers, tests, monitor contract | inert code | 12-17 (built) |
| 2 | remaining readers, fill and complete tools, close set leaves, fillfactor | inert code | 12-19 to about 12-22, after epoch 10's close |
| 3 | triggers and state row, then the open set's fill | operator, owner go | earliest 12-21, after phase 2 is deployed |
| 4 | close set completes; recent-window readers switch on the way | wait, one cheap operator write | about 22 days, to about 01-12 |
| 5 | drop the ten indexes | operator, owner go | about 01-12 or later, low-traffic window |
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
