# transfer_contract's escrow revision trigger locked every escrow partition (incident 2026-12-01)

Branch `fix/escrow-revision-trigger-bounds-1201`, from `fix/contract-partition-lock-fanout-1201`
(333cc80b6, on main 2cea6c4c9), merged with main 1458d7887 and, to land, with main 9fcff2ce8 and 63fbf5155. A new migration: **1026**, its final number.

- **It lands as migration 1026.** It was 1022 on main 1458d7887. Main's own 1022 to 1025 (the feedback's email answer, the hosted proxies' WireGuard peer table, the Pro (Founder) table and its cutoff) landed first, and the landing merge kept this migration last (Landing, below).
- **The monitor must be updated before or with the roll that applies it** (Monitor, below).

## Root cause

`transfer_contract_escrow_revision()` fires once for each statement that inserts, updates or deletes contracts (`db_net_escrow_revision.go`; the body on Main is `NetEscrowContractsRedisRevisionFunctionBodySql`, migration 755). It reads `transfer_escrow` through a lateral on each contract id of the statement's transition tables:

```sql
CROSS JOIN LATERAL (SELECT … FROM transfer_escrow WHERE contract_id = contract.contract_id OFFSET 0)
```

Those ids are values of the rows, not of the plan, so no plan prunes `transfer_escrow` by them. Every execution opened and locked every escrow partition, and every contract insert and outcome claim paid for it.

The contract statement bounds (`fix/contract-partition-lock-fanout-1201`, CONTRACT-DAY-BOUNDS-REVIEW.md) left exactly this fan-out on the claim path. Their root-cause test logged 20 relations of other days' escrow partitions per outcome claim.

## The fix

A new migration, the last one (`netEscrowContractsBoundedRevisionSql` in `db_net_escrow_revision_bounds.go`), replaces the function under the same name and signature. The three statement triggers keep calling it.

The new body:
- **Bounds first.** Each branch first reads the smallest and the largest id of the contracts it would read escrow for. uuid has no min or max aggregate in PostgreSQL 18, so each is the first of a sorted `array_agg`. The sets are the ones each branch already reads:
  - INSERT: the new contracts that are open;
  - DELETE: the old contracts that were open;
  - UPDATE: the contracts inserted, deleted, closed or reopened.
- **Returns early.** If there are none, the branch returns before reading any escrow. `advance_net_escrow_revision` of no balance writes nothing, so this is the same result. It also skips the escrow read entirely for every update that changes no outcome.
- **Bounds the read.** The escrow read adds `contract_id >= lower AND contract_id <= upper`. The bounds hold every id the lateral is joined to, so they remove no row.
- **Plans with the bounds known.** The function is created with `SET plan_cache_mode = force_custom_plan`. Its plpgsql variables are then constants in every plan, so PostgreSQL prunes `transfer_escrow` at plan time: one partition for a statement of one contract, two around midnight.

Every filter, branch and result is the Redis body's.

**Why this form.** The opt-in benchmark `TestEscrowRevisionTriggerBoundsBenchmark` timed an outcome claim and its rollback: backend CPU from schedstat, 4 rounds of 300.

| Form | 11 escrow partitions: CPU | Locked outside the day | 18 partitions: CPU | Locked outside the day |
|---|---|---|---|---|
| Redis body (before) | 1,293 µs | 10 | 669 µs | 17 |
| bounded, custom plans by config (chosen) | 1,221 µs | 0 | 742 µs | 0 |
| bounded, default plan cache mode | 1,182 µs | 0 | 659 µs | 0 |
| bounded, EXECUTE with literal bounds | 1,367 µs | 0 | 779 µs | 0 |

- **The difference is locks, not CPU.** The claim's CPU is dominated by the update, its other triggers and the rollback, so the four forms are within the rounds' noise (734–2,289 µs at 11 partitions). Every bounded form locks the contract's day alone; the Redis body locks every other day's partition.
- **Default plan cache mode** also pruned in the benchmark, but only because PostgreSQL kept choosing custom plans. Once the cached generic plan wins its cost comparison, its plan keeps every partition and locks them all before pruning. The function's configuration rules that out.
- **EXECUTE** parses every call and costs ~10% more.

## Tests (local test env, PostgreSQL 18.6)

- **`TestEscrowRevisionTriggerLocksOnlyTheContractsDay`.** The database is cut over six days back, so each table has 11 partitions. Under the bounded body the migrations install (body and configuration checked), a contract insert and an outcome claim lock no `transfer_escrow` partition outside the contract's day. Under the Redis body, put back in the same database, both lock all 10 other partitions.
  - **Fail before:** with the migration out of the list, so the Redis body is installed, the contract insert locks `transfer_escrow_p20261204` … `_p20261126` and `_legacy`.
  - **Pass after:** passes.
- **`TestEscrowRevisionTriggerBoundsAdvanceTheSameRevisions`.** The fixture is contracts on two days, open and closed, with unsettled, settled, zero and Redis-reserved escrow. The operations:
  - inserting both days' contracts;
  - closing both days' open contracts in one statement, and closing one contract;
  - reopening both days' closed contracts (the usage guard refuses a reopen, so it steps aside in that transaction alone);
  - an update that changes no outcome;
  - deleting every contract.

  The bounded body advances exactly the revisions the Redis body advances: 2, 2, 1, 2, 0 and 2. Passes.
- **`TestContractIdStatementsPlanAndLockOnlyTheirDay`** (the parent branch's) passes. The outcome claims fall from 33 to 19 relation locks in a generic plan, and no longer log trigger locks outside their day.
- **`TestNetEscrowRevisionTriggerUsesContractKeyAfterUpgrade`** now expects the bounded body after the upgrade. It needs auto_explain, which the local test env lacks, so it was skipped here.
- **`TestSchemaMigrationVersionsNameTheirMigrations`** registers the new migration and passes.
- **Vet** is clean on the server, model and monitor packages.

**After the landing merges** (local test env, PostgreSQL 18.6). This branch was merged with main 9fcff2ce8, then tested on the 12-07 landing sweep's server tip 63fbf5155, which then became main unchanged:
- `go build ./...` and `go vet` of the server, model and monitor packages are clean.
- `TestEscrowRevisionTriggerLocksOnlyTheContractsDay`, `TestEscrowRevisionTriggerBoundsAdvanceTheSameRevisions` and `TestContractIdStatementsPlanAndLockOnlyTheirDay` pass again, with the same figures:
  - the bounded body locks no escrow partition outside the contract's day, where the Redis body locks 10;
  - both bodies advance 2, 2, 1, 2, 0 and 2 revisions;
  - the outcome claim takes 19 relation locks.

  The benchmark is opt-in, and the upgrade test still needs auto_explain.
- The root package's 67 migration tests pass. Among them are `TestApplyDbMigrations`, the migration catalog tests, `TestSchemaMigrationVersionsNameTheirMigrations` and `TestNetworkFounderMigrationsAreAppendedInOrder`.
- The 108 model tests of the net escrow cache and the contract day bounds pass; the 109th is an opt-in benchmark.
- `go test ./grafana/` (224 tests) and `TestBuildsForDarwin` pass.

## Monitor: needed from the monitor developer, NOT verified here

No monitor test or binary ran for this branch (owner rule: they run on the monitor's host). The branch carries the contract changes, type-checked only (`go vet ./monitor/`):

- **`monitor/migration_net_escrow_revision_bounds.go`** (new): the new migration's contract, versioned by its position (`server.NetEscrowContractsBoundedRevisionMigrationVersion()`, 1026). It pins the function's body and `proconfig = {plan_cache_mode=force_custom_plan}`. It is registered at the end of `migrationCurrentSuffixContracts`.
- **`monitor/migrations_net_escrow.go`**: `netEscrowRevisionArtifactQuery` accepts the bounded body from the new version on.
- **`monitor/migrations_prober_shard_snapshot.go`**: `netEscrowContractPointRevisionArtifactQuery` accepts the bounded body and its configuration from the new version on. Before, it required `proconfig IS NULL` at every version.

The monitor developer should run, on the monitor's host:
- the catalog tests: `TestMigrationsCatalogAuthorityRequiresContiguousExplicitContracts`, `TestMigrationsCompiledHeadBeyondCatalogStaysUnknown`;
- the net escrow and prober shard snapshot migration tests (`monitor/signal_migrations_net_escrow_test.go`, `monitor/signal_migrations_merge_test.go` — the latter replaces this function's body as a fault, and its restore puts back the Redis body without the configuration, which from the new version on is itself drift, so the test fails from 1026 on until its restore installs the bounded body with `SET plan_cache_mode = force_custom_plan`);
- a contract test for the new migration in the style of `migration_proxy_residential_lock_test.go`: it refuses the schema one version behind, admits its version's, and refuses a body or configuration fault.

Without the contract change, the monitor would report migration drift on this function as soon as the migration is applied.

## Landing: migration 1026

The migration is versioned by its position. It was 1022 on main 1458d7887; main's own migrations took 1022 to 1025 before it landed (the feedback's email answer, the hosted proxies' WireGuard peer table, the Pro (Founder) table and its cutoff). It landed on 2026-12-07 (owner: "Next roll regardless"):

1. **Merged main into this branch** with `git merge --no-ff origin/main`, no rebase: main 9fcff2ce8, then main 63fbf5155 after that day's landing sweep, which added no migration.
2. **Kept this branch's three entries last,** after main's:
   - `newSqlMigration(netEscrowContractsBoundedRevisionSql)` at the end of `migrations` in `db_migrations.go`: version **1026**;
   - its row at the end of the list in `schema_migration_version_test.go`;
   - `netEscrowContractsBoundedRevisionMigrationContract` at the end of `migrationCurrentSuffixContracts` in `monitor/migration_current_suffix.go`.

   `NetEscrowContractsBoundedRevisionMigrationVersion()` and the monitor's version cases follow its position; no code names the number.
3. **One test pinned main's head.** `TestNetworkFounderMigrationsAreAppendedInOrder` required the Pro (Founder) cutoff to be the list's last migration. It now pins their published versions, 1024 and 1025.
4. **Reran the tests on the merged tree** (Tests, above), then landed with `git merge --no-ff`. The monitor's tests run on the monitor's host (Monitor, above).

## Rollout

- **Migration only.** `CREATE OR REPLACE FUNCTION` takes a short lock on the function and invalidates every session's cached plans of the old body. Nothing is scanned or rewritten.
- **Apply it before the services that carry it roll.** No code reads the new body, and every release runs the triggers it installs. But a service built from a main with 1026 reports ready only at migration head 1026 (`MinimumRuntimeMigrationVersion` has no allowance for it), so the roll's db migrate applies it first.
- **The order with the contract statement bounds doesn't matter.**
- **Watch** the claim's and the insert's relation locks per backend, and `transfer_escrow` partitions in `pg_locks`.

## Risks

- **A statement that writes many contracts across many days** bounds its read by the whole id range between them, and plans the partitions in between too. No such statement exists today: the reaper deletes by id arrays in id order, and a day's batch stays within a day or two. It is never worse than before.
- **Custom planning of the trigger's statements**, including `advance_net_escrow_revision`'s insert, which runs under the same configuration. Within noise in the benchmark.

## Rollback

Put the Redis body back, without the configuration, as a new migration with the same statement migration 755 runs:

```sql
CREATE OR REPLACE FUNCTION transfer_contract_escrow_revision()
RETURNS trigger LANGUAGE plpgsql AS $contract$ … NetEscrowContractsRedisRevisionFunctionBodySql … $contract$;
```

The monitor's version cases revert with it.
