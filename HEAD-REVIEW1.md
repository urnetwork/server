# Server code review, November 25 through December 23, 2026

**I would hold the live pay-in sweep and fix the reliability drain before relying on its weights for awards.** The sweep can sell unrelated BTC, let excess funds roll into another week without approval, or stop all future sends after one cancellation. A partial drain can count one subnet twice or give it no weight. These findings concern code paths, with no assertion that any of them occurred in production.

The first six findings apply to both local `main` and the integrated tip. Finding 7 applies only to the integrated tip. All line numbers refer to `4a0748918`. From the server repository, use `git show 4a0748918:path/to/file.go | nl -ba` to see those lines even if the checkout differs.

## Findings

### 1. P1 · Historical BTC deposits can be sold as new XMR proceeds

`controller/payin_sweep.go:1657–1673, 891–901, 943–950, 1777–1794` · `controller/payin_sweep_coinbase.go:250–261, 366–392` · introduced in `3f04b24b4`

With XMR and a swap venue enabled, the first live pass accepts every completed, previously unseen BTC deposit returned for the configured address. The adapter drops the transaction time. The state starts with an empty set of deposit IDs and checks neither the configured start nor whether an XMR transfer was ever sent. The batch treats those BTC as already approved wallet proceeds. The cap applies earlier, at the wallet transfer.

In a standalone Go check, the exchange returned one existing 0.01 BTC deposit. With zero XMR transfers and a zero cap, the sweep still planned 1,000,000 units of BTC for sale on BTC-USDC. An old deposit that has already been spent can also cause other available BTC to be sold.

**Fix and regression test.** Match proceeds to a recorded swap settlement and exclude pre-start activity. Leave unmatched deposits for reconciliation. Extend `TestPayinSweepXmrHeldWithoutVenueAndTransferredWithIt` with an existing deposit at first live start, an unrelated later deposit and a matched settlement returned twice. Only the matched amount should reach the sale plan, once.

### 2. P1 · An interrupted drain can double or erase a subnet’s reliability weight

`model/network_client_reliability_model.go:486–499, 595–641, 685, 758–773` · `model/network_client_reliability_running_stage.go:251–264` · `model/operator_block_points_plan.go:45–63` · introduced in `83a1a0a4c`

The drain allocates one billion parts across all valid members of a subnet using the current latency snapshot. It then commits separate transactions every 5,000 rows. A subnet can straddle the boundary. After an interruption, the next run may use a different snapshot. The conflict clause preserves each previously committed non-null share, while the new rows take their shares from the second snapshot. The running scores and award calculation sum these values directly.

With 4,999 preceding rows and two members of the same subnet, the Go split function gave shares of `[1,000,000,000, 0]` at 10 and 20 ms. Reversing the latencies reversed the shares. Keeping the first committed row and inserting the second on retry gives **2,000,000,000** parts. Reversing the order of the snapshots gives **zero**. The existing test at `model/subnet_latency_split_ab_db_test.go:113–123` retries a fully committed group.

**Fix and regression test.** Commit each subnet as a unit, or durably stage one allocation before publishing its rows. Preserve the initial equal-share fallback when retrying. Interrupt after the first committed batch, change the cached snapshot and resume. Assert one unit per subnet through both the running and award queries, including a retry with no snapshot.

### 3. P1 · A canceled USDC send blocks later weekly pay-in sweeps to the treasury wallet

`controller/payin_sweep.go:291–294, 1679–1687, 1692–1727` · `controller/payin_sweep_run.go:208–225` · introduced in `3f04b24b4`

This send moves proceeds from customer crypto pay-ins to the configured demand USDC wallet. It is separate from provider payouts and awards. The sweep defaults to shadow mode, and the finding concerns the send path when live mode is enabled.

[Coinbase documents that an asynchronous send can be canceled](https://docs.cdp.coinbase.com/coinbase-app/track-apis/transactions#send-money). The polling branch advances only on `completed`. A canceled transfer stays in stage `sent`, continues to reduce the owed amount and returns success with `active=true` before the current week is considered. The operator’s settlement command handles wallet transfers in `state.Transfers` only.

In a Go check with 200 USDC in proceeds and an earlier 50 USDC send, three weekly polls returning `canceled` left one send in stage `sent`, 150 USDC reported owed and no error. Even the unrelated subsequent proceeds remained blocked.

**Fix and regression test.** Persist terminal cancellation separately, restore the confirmed unsent amount to the amount due exactly once and surface the outcome to operators. Keep unresolved results protected against duplicate sends. Extend `TestPayinSweepWeeklySendIsIdempotent` with pending, canceled, restart and next-week steps. Verify one later send for the correct total and no resend while status is unknown.

### 4. P1 · Low available balance sidesteps the requirement to hold excess pay-ins

`controller/payin_sweep.go:933–954, 1484–1494` · `controller/payin_sweep_test.go:752–785` · introduced in `3f04b24b4`

The exchange and wallet paths truncate the amount to the available balance before comparing it to the weekly allowance. Above-cap funds that are temporarily unavailable therefore stay in ordinary pending funds. A later week can take them automatically. This breaks the explicit requirement that the excess remain held for an owner release, even though neither individual week exceeds its numerical cap.

A Go check used a fixed bid of 50,000, pending BTC worth 500, a cap of 200 and an available balance worth 200. The first pass committed 200, held zero and left 300 pending. With availability restored and no new receipts or release, the next week committed another 200 and held only the last 100.

**Fix and regression test.** Classify the full eligible amount against the allowance first. Hold the excess against its original week and apply balance limits only to the allowed and explicitly released amounts. Test this two-week sequence for exchange and wallet coins with a fixed price and a partial balance. Require the original 300 to stay held until released.

### 5. P2 · One expired unused close can cause an unnecessary proxy refusal

`proxy/proxy_device_unused_reopen.go:65–70, 80–89, 184–192, 228–234` · `proxy/proxy_device.go:679–685, 939–942` · introduced in `3e8734ef1`

An entry below the two-close threshold returns before the six-hour expiry check. The next unused close increments the stale count. A quiet proxy can therefore be refused after only one recent unused device. The warmup endpoint turns that into a 503 with a retry delay at `proxy/proxy_api.go:256–261`.

**Fix and regression test.** Expire an entry before testing its count and before incrementing it. With one proxy and the default settings, record one unused close, advance exactly six hours, admit an open, record a second unused close one minute later and open again. The Go check returned a 30-second refusal. The last open should succeed. Keep the control where two recent closes still cause a refusal.

### 6. P2 · A full proxy history can stop accepting new entries indefinitely

`proxy/proxy_device_unused_reopen.go:164–172, 228–234, 251–264` · introduced in `3e8734ef1`

The expiry sweep depends on map growth. At the default limit, one sweep of a full, fresh map sets its next threshold to 524,288 entries, twice the maximum size. The map can never reach that threshold. Unless existing entries are explicitly removed, new proxy IDs stay untracked even after every old entry expires. This defeats the protection against repeated cold device construction.

**Fix and regression test.** Give a full map a time-based or bounded incremental expiry pass. Avoid a whole-map scan on every rejected insert. Fill the map, try one more insert while fresh, advance beyond the memory period and insert a new ID. The Go check still had 262,144 stale entries and dropped the new ID. The current small-cap test at `proxy/proxy_device_unused_reopen_test.go:374–382` checks only the size bound.

### 7. P2 · A delayed activity clock can retire a forward immediately after activity

`connect/resident_activity_clock.go:54–68, 78–113` · `connect/resident.go:836, 5045–5069, 6426–6445` · introduced in `8a6d06aeb`, after local HEAD

A mark reads the last tick. The allowance for a late tick increases only when the clock goroutine next runs. If a process resumes after a long stall and a message handler and idle watcher both run before that goroutine, the handler can report success yet store an already expired timestamp. The idle watcher can cancel the forward. The shared maximum lag then extends the lifetime of unrelated future owners for the rest of the process.

With a manually initialized 181-second-old tick, a prior lag of 100 ms and the default three-minute forward timeout, the copied Go methods classified a fresh mark as idle immediately. After advancing the clock, a fresh mark instead had roughly 361 seconds left. The existing late-tick test advances the clock before checking expiry.

**Fix and regression test.** Resolve a potentially stale tick before retiring an owner, and limit lag compensation to marks that could have been affected. In the existing manual-clock fixture, hold the tick past a forward’s allowance, deliver activity, run the watcher first and only then publish the tick. Verify the forward survives its full allowance and that a new owner receives its normal idle budget.

## Scope and verification

I reviewed changes integrated into the local and tracked main branches over the four weeks ending December 23, 2026, in America/Chicago. The first-parent base was `ebd48ee6865030aa8a63bcc46955c9e3ed9beed7` on November 24. The next first-parent commit was November 27, so a November 25 midnight or midday cutoff selects the same integrated diff. The tracked tip was recorded at 12:17 p.m. Central on December 23.

| Range | Commits including merges | Files changed | Added | Removed |
| --- | ---: | ---: | ---: | ---: |
| Base to local HEAD `b722f7396e579fee88a9d1d26561e53247110c4f` | 2,708 | 3,900 | 574,049 | 40,837 |
| Local HEAD to tracked `origin/main` `4a07489185e60dfb2d71b1235f3dc0a003c6d055` | 264 | 504 | 37,227 | 5,027 |
| Base to tracked tip, net | 2,972 | 4,114 | 609,630 | 44,218 |

The full range contains 636 first-parent commits and 1,826 non-merge commits. Of the 2,972, 2,916 have committer dates on or after November 25 at midnight Central. The range includes 56 older commits brought in through merges. I excluded unpublished work and commits reachable only from other refs. No branch was updated.

I inventoried the full range and prioritized manual review by impact. I traced pay-in attribution and recovery, reliability and awards, proxy admission and exit handling, and activity timers. I also sampled route idempotency, subscription changes, daily grants, task scheduling, location scoring, database pool changes, telemetry and test infrastructure. The net change spans 1,988 additions, 2,093 modifications, 29 deletions and four renames. This was a risk-based review, with automated checks across the range and selective manual tracing.

- **Integrated build graph.** I used an isolated archive of the tracked tip and the Go dependencies pinned in `local/source-graph/lock.yml`, with a temporary module file redirecting sibling paths to their archived commits. With Go 1.27.5 on darwin/arm64, `go vet -modfile=.checks/graph.mod -p=2 ./...` passed across the root module’s 119 packages without diagnostics. I ran it with `GOWORK=off`, `GOPROXY=off` and `GOMAXPROCS=2`.
- **Breadth checks.** Parsed all 3,867 changed Go files present at the tip, including 2,371 test files. All 34 changed JSON files and five YAML files parsed, and 22 shell scripts and three Python files passed syntax checks. Four native-memory time-namespace fixture tests passed in `monitor/diagnostics/test_connect_native_memory.py`. A Go syntax-tree check of 2,233 literal `Exec`, `Query` and `QueryRow` calls in changed non-test files found six apparent placeholder-count mismatches, all named-argument queries. This check does not execute SQL or inspect dynamically generated statements.
- **API checks.** The companion route check against Connect `c0eb3aad` and SN `2111e375` passed with 319 registered and 323 documented routes, the four planned abuse routes accounting for the difference. All 35 companion Connect spec tests passed. Those checks establish route coverage only.
- **Finding checks.** I used temporary standalone Go programs with copied production functions, synthetic identifiers, fake exchange responses and controlled state. The reliability check ran the actual split arithmetic and modeled the SQL conflict rule. The clock check supplied a stale tick directly. These are focused logic checks. They do not exercise an actual crash, scheduler stall, payment provider, database or running service. The proposed regressions above are for the eventual fixes.
- **Limits.** I did not run the full Go or race suites, stateful PostgreSQL or Redis fixtures, nested-module suites, live integrations or load tests. `git diff --check ebd48ee68 4a0748918` reported a trailing blank line at `CPUOPT10.md:841` and mixed indentation in SQL strings at `model/network_client_location_model.go:4295–4297` and `model/network_client_reliability_model.go:3299–3300`. No source changes were made.
