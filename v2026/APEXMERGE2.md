# Apex merged-result handoff

The local integration of trimmed Apex and revised Apex2 is already done. **Qualification is still open.** Pick up the running Server coverage and the queued diagnostics before freezing a corrected aggregate. This handoff supersedes the pickup order in [APEXMERGE.md](APEXMERGE.md) for the merged result. [APEX.md](APEX.md) contains the original qualification criteria.

Read [Connect CODESTYLE.md](../connect/CODESTYLE.md). Every fix needs a deterministic root-cause test that fails on the current code before the change and passes afterward with the same stimulus. Check adjacent paths and retain their controls. Use a high-effort model and a second high-effort model together for debugging and fixes, with Astra independently reviewing the exact changes. Use a low-effort model for execution, receipts, and initial triage.

## Source pins

All artifact names below are relative to `<campaign-root>`. The original audited graph is `apex-trimmed-apex2-landing-graph.vQSmu07Q`. Use its `expected.tsv` for full hashes and all sibling pins.

| Repository | Pre-Apex baseline | Locally integrated tip |
|---|---|---|
| Connect | `15f9b985` | `e7e8d7ac` |
| SDK | `64cbaaa8` | `8b9ba61c` |
| gVisor | `d53a537c` | `0e19706f` |
| Server | `2728cc71` | `4a5e25e1` |

The latest detached Server candidate is `91c4eba3860840844cd1026f6a9314c3e7299058` at `apex-prospective-server-race-fixtures.M8EOoIOX/workspace/server`. It adds the nine race fixture corrections above prospective Server `27cf91b21`, which contains the WireGuard and warm DNS corrections and pins Connect `6593cfba` with the H3 fixture correction. Read `server.pin` alongside `prospective-pins.tsv`. The latter describes the parent graph. The combined fixture changes have focused proof and review. The final aggregate freeze is still pending.

## Running work

At the December 7 queue snapshot, the Server race continuation held the exclusive `run-all` lock. The root package was running with nine failed tests, zero package terminals, and 94 packages unstarted. The runner continues to later positions after an ordinary test failure. Inspect the current service and receipts before launching anything. The passive watcher records exact unstarted and interrupted positions on terminal.

| Order | User service | Receipt or queue |
|---|---|---|
| 1 | `apex-merged-correctness-continuation.service` | `apex-next-server-correctness.1lsUyKQj` |
| Watch | `apex-server-race-pending-watch.service` | `apex-server-race-pending-watch.dxpcyYHH` |
| 2 | `apex-fast-queued-stock-red-resume.service` | `apex-merged-diagnostic-resume.BjeXbut5/run-fast-queued-red.sh` |
| 3 | `apex-closed-flow-cross-graph-proof.service` | `apex-closed-flow-cross-graph-queue.MtqsdGkx` |
| 4 | `apex-merged-ack-prefix-light-proof.service` | `apex-merged-ack-prefix-light-queue.R0oFHTWv` |
| 5 | `apex-merged-outage-contract-proof.service` | `apex-merged-outage-contract-queue.b8JLBIgV` |

`apex-serial-queue-snapshot.wQIIfNkj` contains the sealed units, inputs, and workload order. Use `systemctl --user show UNIT` and `journalctl --user -u UNIT -o cat` to locate current receipts. Preserve failed attempts and continue omitted positions from the exact terminal inventory.

## Completed checks and focused fixes

- Canonical SDK and both gVisor scopes passed. All 18 omitted Connect race subpackages passed in `apex-next-connect-correctness.IznXd3OR`. The initial canonical census is `apex-merged-main-canonical-series.49rldodH/census.tsv`.
- H3 could publish its first DNS route between a fixture read and subscription. The forced registration test was red on stock and green after subscribing before the read and waiting for publication, in ordinary and race builds. WireGuard's fixture used a snapshot cutoff earlier than an omitted view's stored read time. The scripted case was red on stock and green with the corrected cutoff. Warm DNS used fixture certificate IP SANs but omitted the TLS DNS names selected by the resolver. Verification failed before adding those names and passed afterward in ordinary and race builds. Receipts are `apex-landed-h3-registration-validation.WFtZ2sGL`, `apex-landed-wg-snapshot-validation.ywXCVQkb`, and `apex-merged-warmdns-proof.uFlzDpH0`.
- Four Server race roots failed twice and passed twice under the same race settings. They covered a Docker absence-list mock variable collision, two initdb children attempting to write a relative race log under an unwritable root, and startup logs included in a raw-stderr assertion. See `apex-merged-server-file-regressions.kqrrpau6`.
- Another five Server race roots were red on stock and green with four adjacent controls passing on both arms. Three PostgreSQL parity tests left test-binary refusal enabled while simulating production, a synthetic Redis pipeline used an implicit dialer, and the rescue-handler inventory named two former constructors. See `apex-merged-server-race-deterministic.LRh0w3tQ`. The seven corrected test files match the two proof versions byte-for-byte at detached Server `91c4eba38608`. Its resident-renewal model control also passed.

## Failures still blocking qualification

The probe-accounting correction is independently reviewed and ready to include in the eventual detached aggregate. Merged Connect commit `7f4056bfab9172b42cb210dd1f6d2c1179631fa8` descends from the H3 fixture pin `6593cfba`. On merged and pre-Apex diagnostic pins, in both normal and race builds, the same three roots produced 36 expected stock failures and 132 adjacent control passes, then all 168 checks passed after the correction. Both phases passed their source audits. See `apex-probe-window-cross-graph.2VIpWwLU/execution/stock.t1IPVnc4`, `apex-probe-window-cross-graph.2VIpWwLU/execution/fixed.Los2dUle`, and `apex-probe-window-cross-graph.2VIpWwLU/independent-review/source-review.tsv`. The fixed pre-Apex commit `b49a8d187d2a8e6a3e7610d9103e7421c4ba4758` is a diagnostic arm. The fixture-only pre-Apex comparison pins are recorded in `apex-pre-apex-fixture-stage.00gvF3iS/staged-pins.tsv`. The original Fast64 readiness failure remains open.

| Failure | Evidence and next decision |
|---|---|
| Fast64 readiness | The original PERFVAR root lost default-window readiness. A later failing diagnostic saw 11 of 12 exits. `TestProbeReceiptKeepsIdleWindowHealthy` separately reproduced a probe reply being counted as ordinary activity, with three reds and greens per build mode. See `apex-merged-probe-receive-red.1VTUnRLZ` and `apex-merged-probe-window-fix.KnB54i9d`. Neither that proof nor the passing Fast64 lineage run establishes the original readiness cause. Read the queued stock result for the distinct canceled-opening deadline hypothesis before changing it. |
| Fast32 buffer custody | On a traced trimmed baseline failure, checkout 1032002 held a receive copy buffered after flow close drained the race, through outer unwind. See `apex-trimmed-fast32-custody-trace.yTmInHYl`. The trace does not identify registration width or establish Apex attribution. The queued proof forces both registration widths, requires stock red before fixed green, and covers merged and both trimmed pins. |
| Duplicate-ACK accounting | The canonical failure repaired the loss in 14.56 ms and delivered 2 MiB, but one of 68 failed device Pack lifecycles was uncredited. See `apex-next-server-correctness.H9BS69d8/wrapper.log`. The 299-root instrumented prefix passed without a residual. A focused control showed one public refusal can produce two Pack tokens through retained replay. The queued lighter prefix needs to capture the original first-write and terminal disposition for a recurring unknown before any accounting change. |
| Destination-outage recovery | A trace recorded 6.340 s from request to first byte, including 5.454 s opening TCP, against the existing 5 s recovery gate. The selected late provider had a 1.008 s contract wait after route installation in that trace. Another failed trace had a much shorter contract wait. See `apex-merged-outage-tls-delivery.vGWw7iTl`. The queued observer correlates the winning SYN, contract activation, origin socket, and response owner while preserving the original workload. The overall delay has no verified root cause or fix. |

The initial standalone unfiltered PERFVAR run was **793 pass, 2 skip, 3 fail**, with source and cleanup audits passing. It failed destination outage, Fast64, and warm DNS. See `exact-full-perfvar.T82ACiMm`. The trimmed-only headline screen is a separate experiment. Browsing p95 improved 15.19% and 2.90% by order, with no eligible Fast32 or Fast64 pairs. It did not clear the 5% rule. See `matched-cohort.apex-trimmed-headline.ynjvofrm/headline-decision.json`.

## Finish in this order

1. Collect each queued terminal, source and fixture audit, and named test result. Triage any new failure with an exact deterministic stock-red test. Keep passing diagnostics as evidence about the conditions they exercised.
2. Materialize one clean detached aggregate with all reviewed corrections. Freeze both arms, exact locks, test methods, and fixture inputs. For the eventual Apex+2 comparison, use the pre-Apex baseline in the pin table with equivalent fixture corrections and shared dependencies. The earlier prospective graph uses the already integrated Apex+2 result as baseline and measures only the corrections.
3. Run the 16-track launcher `apex-fixed-merged-sixteen-runner.cs1XffIt/wait.sh <graph> <freeze-sha256>`. It seals the exact per-arm inventory and includes two candidate stack build-only tracks. Then use `apex-fixed-merged-canonical-runner.fcu1kmcn/run.sh <graph> <freeze-sha256>` under the graph's exclusive `run-all` lock with `WARP_TEST_ENV_FAIL_FAST=1`. It runs the canonical scopes and standalone unfiltered PERFVAR. Require all applicable gates and terminal audits on the combined graph.
4. Run the original eight matched pairs in order `AB BA BA AB AB BA BA AB` after those gates pass. Preserve original workload, readiness, cleanup and eligibility checks, paired analysis, and the 5% practical threshold. Retain failures without selective replacement.
5. Recheck advertised refs and verify that the heads proposed for landing match the qualified source pins. The prior check saw Connect `e207126e`, SDK `64cbaaa8`, Server `9fcff2ce8`, and gVisor `d53a537c`. Requalify a refreshed graph if its pins change before landing.
