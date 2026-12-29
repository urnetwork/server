# Apex merged-result handoff

Snapshot: 2026-12-07 07:06 UTC on the test host. Trimmed Apex and revised Apex2 are integrated into the local default branches. Qualification is still open. There is no final frozen aggregate, qualified eight-pair comparison, or landing decision.

Use [APEXMERGE2.md](APEXMERGE2.md) for the original receipts and [APEX.md](APEX.md) for the qualification criteria. Follow [Connect CODESTYLE.md](../connect/CODESTYLE.md). For each failure, demonstrate the root cause with a deterministic test on current code before changing it. Rerun the identical stimulus after the fix and retain adjacent controls, source audits, and failed attempts. Use a high-effort model for debugging and fixes, a second high-effort model for independent review of the exact changes, and a low-effort model for execution, evidence, and initial triage.

All artifact paths below are relative to `<campaign-root>` unless otherwise specified.

## Resume the running queue

Inspect the services and receipts before launching anything. At the snapshot all six units below were active. The Server continuation held the exclusive `run-all` lock, had started the root package, and had no package terminal. Its log had nine known fixture failures and the migration function monitor had reached version 1025. The PostgreSQL backend was actively computing during the preceding observation. The four diagnostics await the existing serialized queue.

| Order | User service | Receipt or launcher directory |
| --- | --- | --- |
| 1 | `apex-merged-correctness-continuation.service` | `apex-next-server-correctness.1lsUyKQj` |
| Watch | `apex-server-race-pending-watch.service` | `apex-server-race-pending-watch.dxpcyYHH` |
| 2 | `apex-fast-queued-stock-red-resume.service` | `apex-merged-diagnostic-resume.BjeXbut5` |
| 3 | `apex-closed-flow-cross-graph-proof.service` | `apex-closed-flow-cross-graph-queue.MtqsdGkx` |
| 4 | `apex-merged-ack-prefix-light-proof.service` | `apex-merged-ack-prefix-light-queue.R0oFHTWv` |
| 5 | `apex-merged-outage-contract-proof.service` | `apex-merged-outage-contract-queue.b8JLBIgV` |

Use `systemctl --user show UNIT -p ActiveState -p SubState -p MainPID -p Result` and `journalctl --user -u UNIT -o cat --no-pager`. The sealed launch inputs and order are in `apex-serial-queue-snapshot.wQIIfNkj`. Read the Server `wrapper.log` for named failures and package markers. The watcher records completed, unstarted, and interrupted package positions after the service terminates. A failed package terminal counts as covered work and still requires a fix for every failure.

If the Server run ends with omissions, verify the terminal inventory, stock pin, source audit, and fixture cleanup. Resume only interrupted and unstarted package positions on the same graph with the original per-package command and fixture rules. Keep the pending diagnostics' lock order. The original recovery runner in `apex-merged-server-race-coverage-recovery.qFwRambl` expects the complete 95-position inventory. A subset runner is being prepared in `apex-merged-server-race-timeout-continuation.IEnnyA4m`. At the snapshot it was a draft. Check its current review, manifest, and inventory controls before use.

## Source pins and verified corrections

The original 24-pin graph is `apex-trimmed-apex2-landing-graph.vQSmu07Q/expected.tsv`. The pre-Apex pins are Connect `15f9b985`, SDK `64cbaaa8`, gVisor `d53a537c`, and Server `2728cc71`. The locally integrated pins are Connect `e7e8d7ac`, SDK `8b9ba61c`, gVisor `0e19706f`, and Server `4a5e25e1`.

- **Reviewed candidate fixtures.** Detached Server `91c4eba3860840844cd1026f6a9314c3e7299058` includes the WireGuard snapshot, warm DNS certificate, and nine Server race fixture corrections. Its lock references Connect `6593cfba9fd21ba6382ca3513d0886d3691ebf24`, which includes the H3 registration fix. Use `apex-prospective-server-race-fixtures.M8EOoIOX/workspace`. Read `server.pin` alongside `prospective-pins.tsv`, which records the parent Server graph.
- **Verified Connect probe-accounting fix.** Detached merged Connect `7f4056bfab9172b42cb210dd1f6d2c1179631fa8` descends from `6593cfba`. Ordered probe replies retain their receive credit and no longer make an otherwise idle window unhealthy. Across both source pins and normal and race builds, three identical roots covering scalar TCP and fragmented IPv4 and IPv6 produced 36 expected failures on stock. Eleven adjacent controls supplied 132 passing checks. The same commands and test bytes produced 168 passes after the fix. Source audits and independent exact-diff review passed. See `apex-probe-window-cross-graph.2VIpWwLU/execution/stock.t1IPVnc4`, `execution/fixed.Los2dUle` under the same directory, and `independent-review/source-review.tsv`. Earlier attempts `stock.hF01iwJX` and `stock.UPdq3tXD` retain a fixture compile failure and an incorrectly encoded IPv4 fixture address, respectively.
- **Pre-Apex comparison fixtures.** `apex-pre-apex-fixture-stage.00gvF3iS/staged-pins.tsv` records detached Connect `28e93243ddbc8fb52c9881158014ef0d85a20680` and Server `ad51ab3cc89b181c932a38257912aa21e67bf297` on their pre-Apex parents. Their fixture diffs match the reviewed candidate fixture diffs byte-for-byte. Server locks corrected baseline Connect. `lock-method-audit.tsv` records matching source locks and unchanged fixture launchers. Probe-fixed pre-Apex Connect `b49a8d187d2a8e6a3e7610d9103e7421c4ba4758` is the focused diagnostic arm. Use the fixture-only pins for the declared pre-Apex comparison.

The earlier canonical SDK and both gVisor scopes passed, and all 18 omitted Connect race subpackages passed. The earlier standalone PERFVAR run recorded 793 passes, 2 skips, and 3 failures in destination outage, Fast64, and warm DNS. Those receipts cover earlier graphs. Run the full applicable gates on the final aggregate.

## Unresolved failures

| Failure | Evidence and next action |
| --- | --- |
| Fast64 readiness | A failing diagnostic reached 11 of 12 exits. The verified probe-accounting correction establishes a false idle health verdict. Its effect on the original readiness deficit remains unverified. Read the queued stock proof for the distinct canceled-opening clock hypothesis. Its intended failure is a canceled losing opening still supplying the no-receive-SYN verdict at its original deadline while the later opening retains its own clock. Check both peer terminals and the adjacent controls before changing accounting. |
| Fast32 buffer custody | A traced trimmed-baseline failure recorded a receive copy buffered after close drained the flow race. The queued proof forces both single and wide registration and compares stock with the staged guard on merged and both trimmed pins. Check the exact red assertion, matching green, cleanup, and adjacent controls. The trace does not identify registration width or establish Apex attribution. |
| Duplicate-ACK accounting | The canonical failure repaired loss in 14.56 ms and delivered 2 MiB, with one of 68 failed device Pack lifecycles uncredited. A 299-root instrumented prefix passed, and a focused control proved that retained replay can produce two Pack tokens from one public refusal. Inspect the queued lighter prefix for original first-write and terminal disposition before changing accounting. A clean prefix does not establish the cause. |
| Destination-outage recovery | One trace recorded 6.340 s to first byte, including 5.454 s opening TCP, against the 5 s gate. The selected provider waited 1.008 s for a contract after route installation in that trace, while another failed trace had a much shorter contract wait. Use the queued observer to correlate the winning SYN, contract activation, origin socket, and response owner. The cause and fix remain unverified. |

Use the named historical receipts in [APEXMERGE2.md](APEXMERGE2.md) when interpreting each terminal. Preserve incomplete and failed attempts and keep the existing gates.

## Finish qualification

1. Collect every queued terminal, named test verdict, source audit, and fixture cleanup result. Complete omitted Server coverage and resolve each newly observed failure with deterministic stock-red and same-stimulus fixed-green evidence. Obtain independent review of the exact fixes.
2. Materialize one clean detached aggregate with all reviewed corrections. Update the Server lock to the final Connect pin. Freeze all 24 source checkouts, the exact per-arm locks, benchmark methods, and fixture inputs. Use the pre-Apex arm with equivalent fixtures and shared dependencies. The older `apex-prospective-fixed-merged.4NZ2RNYi` graph uses the already integrated result as its baseline and measures a different comparison.
3. Run `apex-fixed-merged-sixteen-runner.cs1XffIt/wait.sh <graph> <freeze-sha256>`. Require every scoped terminal, including the two candidate stack build-only tracks. Then run `apex-fixed-merged-canonical-runner.fcu1kmcn/run.sh <graph> <freeze-sha256>` under the graph's exclusive `run-all` lock with `WARP_TEST_ENV_FAIL_FAST=1`. Require the canonical scopes and standalone unfiltered PERFVAR to pass on the same graph.
4. Run the original eight matched pairs in order `AB BA BA AB AB BA BA AB`. Preserve the original workload, readiness and cleanup gates, fail-closed eligibility, and sealed paired analysis. Evaluate 100-page browsing p95 and SDK32 and SDK64 Fast qualified median throughput with the predeclared 5% practical threshold and statistical criteria. Retain failed arms in the census without selectively replacing them. The earlier trimmed headline screen did not qualify the graph.
5. Recheck advertised upstream refs and verify that the proposed landing heads match the qualified pins. Requalify a refreshed graph if its source pins change. Publish only verified heads for merge review.
