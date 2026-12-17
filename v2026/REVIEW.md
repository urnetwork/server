# Close evidence retention stall, 2026-11-30: review

Branch `fix/close-evidence-retention-stall-1130`, from `origin/main` 81e4f8f92.

## What happened

The close evidence row retention (`remove_expired_close_evidence`,
`db_contract_close_evidence_retention.go`) deletes rows of
`contract_close_report_evidence` in passes. A pass walks the index
`contract_close_original_census` (contract_id, client_id, report_id), and the
task's arguments carry its cursor.

- **11-24.** A pass started from the low water at contract time 10-18. With
  the 7-day window it was clearing the backlog at the brake's 5,000 rows/s,
  about 3M rows per 10-minute run.
- **11-30 14:00:10Z.** A run's first brake read
  (`WithCloseEvidenceRetentionControl`) hit a Redis dial timeout.
  - The run fell back to the 91-day retention.
  - Its batch read the brake again, found it on, and resumed the pass at its
    key: contract time 11-19 12:06Z. That key lies above the 91-day bound
    (08-31), so the batch read nothing.
  - The pass therefore "completed" with 0 rows deleted. Its low water fell to
    the 91-day bound, and `full_pass_day` stayed 11-24. The run logged
    nothing, because 0 removed with stop `done` is not logged.
- **14:15Z.** The next run was on a new UTC day relative to `full_pass_day`,
  so it started the day's first pass from the very first key.
  - The head of the census index was all dead entries: rows deleted days
    earlier, whose index entries were never removed.
  - The table's autovacuums are insert-triggered. PG18 scales the insert
    threshold by the table's unfrozen share, so one runs about hourly. They
    average 186 s over 963 runs, far too short to vacuum 394 GiB of indexes.
    That fits vacuums that bypass index vacuuming while pages with LP_DEAD
    items stay under 2% of the table.
  - The heap pages behind those entries were no longer cached, so the first
    batch could not get through them before its 30-second statement timeout
    (SQLSTATE 57014).
  - A failed batch saves no progress, so every run from 14:15Z on repeated
    the same walk and timed out (26 in a row through 20:43Z). Nothing was
    deleted while about 2,400 rows/s kept arriving.

## Root causes

1. **Two brake reads per run could disagree.** The window came from the
   task's read; the go-ahead came from the read before each batch. A failed
   or off first read meant 91 days, while an on second read meant "delete".
   A pass in progress above the 91-day bound then ended and dropped its low
   water to that bound.
2. **The day's first pass started from the first key.** It walked through
   every index entry of rows deleted since the index was last vacuumed. When
   those entries' heap pages are cold, one batch cannot get through them
   within its statement timeout, and a timed-out batch saves no progress.

## Changes

| Commit | What |
|---|---|
| 9d7784fca | Key history retention: brake read through the settings, a test seam (no behavior change) |
| 97fb0793e | The root-cause tests below, ahead of the fixes |
| f90e66dfa | Fix 1: a run whose brake read failed or found the brake off deletes nothing and keeps its pass |
| 3fecfa06e | Fix 2: every pass starts at the low water the last pass left |
| 9f9b3014b | Key history retention: a run whose first brake read fails stops and keeps its cursor |
| 46bb2f75c | Guard body read through the run's steps, a test seam (no behavior change) |
| 101cf6b6d | The guard-read root-cause test, ahead of its fix |
| a411793f2 | Fix 3: a run whose guard read fails stops and keeps its pass |

### Fix 1: the run's own brake read binds the run

`WithCloseEvidenceRetentionControl` now records in the context whether its
read failed or found the brake off. `RemoveExpiredCloseEvidence` checks this
before anything else:
- If the read failed, the run stops `brake_unread`.
- If it found the brake off, the run stops `brake_off`.

In both cases the run returns its cursor unchanged, and the next scheduled
run, 15 minutes later, reads again. The run never takes its window from a
read that failed or disagreed.

I first proposed doing this through the steps seam: the run would read the
brake itself and take the window from that read. I chose the context marker
instead, for three reasons:
- It keeps the meaning of a context with no window, which is 91 days.
  Existing tests rely on that, and so does the brake-off design for the
  weekly drops.
- It closes the off-then-on race between the two reads as well as the unread
  case.
- Its root-cause test runs the real Redis read path. The test flips Redis
  between the task's read and the run.

**Effect on the other tasks that read the evidence brake.** The partition
registry's retention task (`MaintainPartitionRetention`) also calls
`WithCloseEvidenceRetentionControl`. It ignores the new marker. With an
unread or off brake, the evidence weeks keep 91 days as before; no week
drops that a read brake would keep. Its per-family state (the analyzed
period and the archive cursor) does not depend on the window, so nothing
resets. Nothing else reads this brake.

### Fix 2: every pass starts at the low water

`startIn` used to start the day's first pass (by UTC day) from the first
key. Now a new pass always starts at the last completed pass's low water.
Only a cursor with no low water starts from the first key; that means the
retention's first pass, or a task row that was deleted and rescheduled
fresh.

**Why this is the smallest correct change.** Below the low water, the last
pass deleted every row except two kinds:
- the evidence of contracts that were still unresolved when it read them;
- rows written there since.

A report is written only while its contract is unresolved, and contracts are
closed soon after their 60-minute deadline (`DefaultContractExpiration`). So
both kinds belong to contracts still unresolved past the 7-day window, which
is the exception: in practice, disputes. On 11-30 Main had no unresolved
contract older than 8 days; a bounded, read-only count returned 0. The day's
first-key pass existed for those rows, and it walked the whole dead range
below the low water every day to find none.

The alternative was to keep the full pass and bound each batch, for example
by a contract-id span. That only spreads the walk over more batches. A cold
dead entry costs a heap page read, so a large dead head still takes hours to
days to walk, and the due rows above the low water would wait behind it.

**What fix 2 gives up.** The row passes no longer go back below the low water
for the evidence of a contract that stays unresolved past the window and
resolves later. Once the evidence is partitioned, such a week stays out of
the drop only while its contract is unresolved. While the table is plain,
those rows stay until a later sweep, which is worth adding only if disputes
outlasting 7 days start to appear.

### Fix 3: a failed guard read stops the run (found by the independent review)

The run's retention is never less than the installed guard admits
(`closeEvidenceRetentionIn`). When the read of the guard's body failed,
`closeEvidenceGuardFloor` fell back to 91 days, the same reset as a failed
brake read. The weekly drops keep that fail-safe. The row retention's
retention step now fails the run instead (stop `error`), with its cursor as
it was.

### The key history retention, the same path

`RemoveGoneStClientKeyHistory` reads its brake once for its horizon
(`horizonDays`) and again before every batch. A failed first read used to run
at the code's Retention while the second read let it delete. With a Retention
longer than the brake's horizon, such a run read past the pass's cursor,
found a short page and ended the pass. It now stops `brake_unread` with its
cursor as it was, and does no discovery in that run.

Today `horizonDays` clamps to Retention, and both are 7 days, so the
horizons agreed and the fix changes nothing in production. It closes the
path for any future Retention.

### Other retention tasks checked, not changed

| Task | Brake or control read | Why it is safe |
|---|---|---|
| Contract horizon reaper | first read doubles as each worker's first batch read | stops on a failed read, before any batch |
| Prober shard retention | reads the control first and before each drop | stops on a failed read; its cutoff comes only from reads that succeeded. The settle step's default on a failed read deletes nothing |
| Session state retention | rate only; windows from settings | stops in place on a failed read |
| Client location reliability retention | rate only; cutoff from settings | stops in place on a failed read |
| Partition registry retention (evidence weeks, work session weeks, usage archive) | evidence brake, contract horizon, export control, once per run | a failed read keeps the longest retention or drops nothing early; family state does not depend on the window |
| Contract days (`maintain_contract_partitions`) | contract horizon, once per run | a failed read keeps 91 days; the cursor holds only the analyzed day |

## Restart behavior under the new rule

- **A taskworker restart never resets the cursor.** At startup,
  `ScheduleRemoveExpiredCloseEvidence` schedules empty arguments under the
  task's run-once key. The run-once insert's `ON CONFLICT (run_once_key) DO
  UPDATE` sets only `run_at` (to no later than now plus 1 minute),
  `run_priority`, `run_max_time_seconds`, `run_once_generation` and
  `run_once_wake_at`. It never sets `args_json` (`task/task.go`,
  `ScheduleTaskInTx`).
  - The only startup args reset, `ReplaceUnleasedRunOnceArgsInTx`, is called
    only for the contract expiry sweep's keys.
  - On Main, all 7 runs between 21:15Z and 22:45Z on 11-30 started from
    byte-identical args across two taskworker restarts; the restarts only
    pulled `run_at` forward.
- **A restart that kills a run in flight.** The run's committed batches stay
  deleted, but its progress never reaches the cursor. Once the lease lapses,
  within about 5 minutes, the next run starts from the killed run's start
  cursor. It re-reads up to one run's worth of rows that were just deleted;
  their heap pages are recent and cached, unlike the cold head of 11-30.
  Under the new rule nothing else changes: an interrupted pass is resumed,
  never restarted.
- **Only a missing task row gives an empty cursor**, and so a pass from the
  first key. Restore a stuck cursor by replacing the row's arguments under
  its claim generation (`ReplaceUnleasedRunOnceArgsInTx`). Don't delete and
  reschedule the row.
- **A cursor stuck by an older build stays stuck.** A pass in progress at the
  all-zero key resumes there under the new code too, because a pass in
  progress always resumes. Main's cursor was restored separately, by an
  owner-run, guarded replacement of the task's arguments.

## Remaining risk

- **A deliberate lengthening still drops the low water.** Examples are a
  guard body other than the window guard's, or an operator restoring the
  91-day guard. A pass in progress above the longer bound still completes,
  and its low water falls to that bound
  (`TestCloseEvidenceRemovalLengthenedMidPass`). When the window returns, the
  next pass starts at that bound and re-reads everything deleted above it
  since. That is the same slow walk if the index has not been vacuumed.
  Suggested follow-up: when the resumed key is above the run's upper bound,
  end the run without completing the pass.
- **Dead index entries are cleaned only by index vacuuming.** At 5,000
  deletes a second, pages with LP_DEAD items should pass 2% of the table
  within a few hours of deletes resuming, and the next autovacuum then
  vacuums the indexes. Neither fix needs a manual VACUUM.

## Tests

All DB tests ran against the attested local test env only. Each run first
checked that local-pg and local-redis resolve to 10.213.0.1 and that
`test-env.sh` attests `10.213.0.1:5432,10.213.0.1:6379`, and ran with
`WARP_TEST_ENV_FAIL_FAST=1`.

### Root-cause tests, before (97fb0793e, the tests without the fixes)

`TestCloseEvidenceRetentionRunKeepsItsPassWhenItsBrakeReadFailed` (DB) fails
the same way Main failed at 14:00:11Z:

```
a run whose task's brake read failed: stop done, removed 0, more false,
cursor {"low_water":"01a059f9-a449-0000-0000-000000000000","full_pass_day":"2026-11-24"};
want stop brake_unread, nothing removed, and the pass where it stood, {"leaf":...}
--- FAIL: TestCloseEvidenceRetentionRunKeepsItsPassWhenItsBrakeReadFailed (8.01s)
```

`TestCloseEvidenceRemovalStartsEveryPassAtItsLowWater` (pure):

```
the pass after one that left its low water (last pass from the first key on "2026-11-29")
started after contract 00000000-0000-0000-0000-000000000000, full pass true;
want after the low water 01a20569-202f-0000-0000-000000000000
--- FAIL: TestCloseEvidenceRemovalStartsEveryPassAtItsLowWater (0.00s)
```

`TestGoneStClientKeyHistoryRunStopsWhenItsFirstBrakeReadFails` (DB):

```
a run whose first brake read failed: stop due, removed 0, 2 brake reads,
cursor {DeleteAfterGoneTime:<nil> DeleteAfterClientId:<nil> DeletePassStartTime:<nil> ...};
want brake_unread, nothing removed, one read, and the cursor as it was
--- FAIL: TestGoneStClientKeyHistoryRunStopsWhenItsFirstBrakeReadFails (4.95s)
```

`TestCloseEvidenceRetentionRunKeepsItsPassWhenItsGuardReadFailed` (DB), run at
101cf6b6d, which has the test but not fix 3:

```
a run whose guard read failed: stop done, retention 2184h0m0s, removed 0, more false,
cursor {"low_water":"01a05a4c-0b52-0000-0000-000000000000","full_pass_day":"2026-11-25"};
want stop error, nothing removed, and the pass where it stood, {"leaf":...}
--- FAIL: TestCloseEvidenceRetentionRunKeepsItsPassWhenItsGuardReadFailed (5.47s)
```

### Root-cause tests, after (a411793f2)

```
--- PASS: TestCloseEvidenceRetentionRunKeepsItsPassWhenItsBrakeReadFailed (4.08s)
--- PASS: TestCloseEvidenceRetentionRunKeepsItsPassWhenItsGuardReadFailed (3.70s)
--- PASS: TestCloseEvidenceRemovalStartsEveryPassAtItsLowWater (0.00s)
ok  	github.com/urnetwork/server	9.655s
--- PASS: TestGoneStClientKeyHistoryRunStopsWhenItsFirstBrakeReadFails (4.40s)
ok  	github.com/urnetwork/server/model	5.393s
```

Each test also passed at its own fix commit: f90e66dfa, 3fecfa06e, 9f9b3014b
and a411793f2.

### The packages' tests and go vet

All of these run on a411793f2 unless noted.

- **server (root).** The 59 close-evidence tests pass, in 154.9 s
  (`-run 'CloseEvidence|ContractCloseEvidence|MaintainContractPartitionsLeavesTheEvidence'`).
  They cover the brake, pace, batch, cutover, guard migration, week drop and
  low-water tests, including the two tests fix 2 updates:
  `TestCloseEvidenceRemovalCursorStart` and
  `TestCloseEvidenceRetentionStartsAtTheLowWater`.
- **model.**
  - The 40 key-history retention tests pass at 9f9b3014b, in 349.7 s
    (`-run '^(TestGoneStClientKeyHistory.*|TestStClientKeyHistory.*|TestNarrowStClientKeyHistoryRetentionControl)$'`).
  - `TestCloseEvidenceIgnoresTheReaperControl` and
    `TestCloseEvidenceGoesAtItsWindow` pass.
- **taskworker/work.** The five retention task tests pass
  (`-run 'CloseEvidence|ClientKeyHistory'`).
- **taskworker.** `TestCloseEvidenceRetentionRegisteredInBothProfiles` passes.
- **bringyourctl.** `TestCloseEvidenceRetentionCommandParses` passes.
- **grafana.** `TestCloseEvidenceRetentionDashboardPanels` passes. No metric
  or stop label changed.
- **go vet.** `go vet -p 2 . ./model/ ./taskworker/ ./taskworker/work/ ./bringyourctl/`
  is clean.
- **Not run:**
  - the whole root and model packages, which take hours locally and have known
    unrelated failures;
  - controller, which this branch does not touch;
  - `./monitor`, whose tests run on the monitor developer's host.
