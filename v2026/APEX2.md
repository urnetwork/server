# Apex qualification handoff

Apex is awaiting qualification. The latest matched cohort stopped at its first baseline arm and produced zero matched samples. The selected Apex changes have not been merged or pushed. The most recent SDK32 diagnostic passed with instrumentation, and stock teardown reliability remains unresolved.

## Goal and acceptance

Continue selecting the best parts of the Apex submissions for main. Follow [APEX.md](APEX.md) and [Connect CODESTYLE.md](../connect/CODESTYLE.md). Maintain one minimal aggregate and qualify independent correctness fixes separately. Establish a deterministic stock failure before a correctness fix. Use a high-effort model and a second high-effort model for review, and a low-effort model for test execution, initial evidence, and triage.

Before merging, require all applicable correctness suites, full PERFVAR, and a valid eight-pair comparison. Primary endpoints are 100-page navigation p95 (lower is better), SDK32 Fast median Mbps, and SDK64 Fast median Mbps (higher is better). Keep the retained paired analysis, including oriented log ratios, paired medians, seeded 95% bootstrap, exact two-sided sign-flip tests, Holm correction across all three endpoints, and the predeclared 5% practical improvement threshold. Preserve workload, throughput, readiness, custody, and memory gates. A failed arm invalidates the cohort. Preserve all planned positions and start a new pinned cohort when warranted.

## Source of truth

The campaign root on the test host is `<campaign-root>`. Artifact paths below are relative to that root. The latest frozen graph is `apex-next-graph-staging.RHodz0NF/expected.tsv`. Its initial audit matched all 24 clean, detached checkouts. The graph contains the following pins.

| Repo | Baseline | Candidate |
| --- | --- | --- |
| Connect | `d0ddaaf94fc4a91385ac1ae1d71fd2ffca5494ac` | `d5d2975dfc6c319bc723846f980138ad2f34c266` |
| gVisor | `d53a537cf6f4e80b973421df2c54d3574afbcdce` | `38f06197bd7a94b782d40b616ef2cf775f819d95` |
| Server | `25a774caa58ae7ab1d4b7f18b317b0d94329c47b` | same |
| quic-go | `dea870c3e5e6f20e98f0ff2ba38c06d877d1e521` | same |

The candidate adds the Connect NAT transport checksum optimization and gVisor IPv4 ingress temporary-view release. Both arms inherit the Connect shutdown and bounded discovery retry fixes and use Go 1.27.4. The Server canonical source lock still names quic-go `62b2f421`, which failed to compile the benchmark because it lacks the timer-census API. The symmetric qualification pin is the verified upstream descendant. Account for the canonical build lock separately when verifying release reproducibility.

The local Server checkout is an older main checkpoint with untracked handoff files. Use the detached graph for qualification. Local Connect main is at separately qualified shutdown commit `c48350a28c764eca03399c310989bcf9c8885e3b`, one commit ahead of its tracked origin and unpushed. The discovery fix and checksum are still detached. Recheck upstream before freezing a new graph or publishing.

## Verified evidence

| Receipt | Result |
| --- | --- |
| `matched-cohort.NnGGPuXh` | First baseline browsing passed with p95 2.085 s. SDK64 Fast passed with median 254.596 Mbps. SDK32 produced no qualified median. Iteration 1 averaged 193.359 Mbps against its 200 Mbps floor, iteration 2 averaged 256.740 Mbps, and iteration 3 failed pool reconciliation with one outstanding 2048-byte allocation. No SDK32 no-receive-SYN eviction was logged. Cleanup succeeded. Fifteen arms were unstarted. |
| `apex-next-sdk32-custody.Y9AUpSqY` | All four controls passed. The exact baseline with private custody instrumentation completed at 276.362 Mbps median with no pool discrepancy or no-receive-SYN eviction logged. Source audit and fixture cleanup passed. This diagnostic cannot establish that the stock failure was fixed and supplies no matched sample. |
| `current-main-provider-lifecycle-sdk32.WVGYE0ye` | On a different Connect revision, an instrumented run identified one exact 2 KiB receive-copy checkout held in a race buffer at teardown. The current stock run identifies size and count only. The two observations do not establish a shared cause. |
| `refreshed-shutdown-full.L9DRTeZz` | Standalone Connect shutdown fix passed the full Connect wrapper and source audit. The later stock pool mismatch occurred with this fix inherited. |
| `cooloff-acquisition-red-receipt.LARNRO5G` and `cooloff-acquisition-fix-receipt.B5bnuLDM` | Stock empty-listing retry regression failed as expected three times. The reviewed discovery fix passed all 83 roots three times each in normal and race modes, with identical before/after source. This establishes the bounded retry behavior. |
| `refreshed-full-perfvar.WZyj1bV2` | An older candidate failed full PERFVAR on duplicate-ACK recovery and SDK32 Fast. The isolated duplicate-ACK diagnostic in `refreshed-ack-run.EOaSgrGR` passed. Full qualification remains open on the final graph. |

For the current SDK32 pool finding, a late return and continued retention are hypotheses. The current stock receipt cannot distinguish them. An exact checkout observed returning after the failing census would support delayed return. A clean instrumented run leaves stock attribution open.

The first three SDK32 windows explain most of the observed throughput gap between stock iterations 1 and 2. First-payload latency in window 1 was nearly identical, while sustained payload rates differed. The faster iteration used two providers in windows 2–5 and the slower iteration used one despite equal normal-location readiness. That observation does not establish causation. No CPU profile was captured. See `SELECTION.md` and `nonwinner-review.zMEghBCT/` for previously screened patches and exclusions.

## Pickup order

1. Preserve the terminal receipts and frozen graph. At handoff the matched unit and custody unit were terminal, with no running Apex unit listed. Verify live state again before running anything.
2. Continue defensive ownership attribution on the exact baseline. The original observer is `apex-next-custody-overlay.Bc1FXIDi`. A separate observer is staged in `apex-next-custody-flow-cut-overlay.dnq5Gryg`. Verify its latest state and relevant controls before launch. Keep instrumentation out of product and matched samples. The benchmark evidence does not justify a production ownership fix yet.
3. Profile the SDK32 throughput miss independently of ownership. Use comparable, locked diagnostics and inspect sustained workload behavior before selecting additional competition changes. Avoid changing the aggregate without evidence that a patch affects the measured path.
4. Audit the next exact graph, then run all correctness and full PERFVAR gates and the original matched comparison with no competing suite. If the aggregate misses a gate or performance endpoint, preserve the result and revise only with evidence. Publish qualified heads for merge review after all gates pass.

## Launchers and receipts

Use the graph's `baseline/tests/network-intensive-suite-lock.sh` in `run-all` mode to serialize qualification. Use Go 1.27.4 and `WARP_TEST_ENV_FAIL_FAST=1` as required by the retained launchers. Confirm the manifest and source rows using `bash "$graph/audit-inputs.sh"` from any working directory. Keep output outside the graph checkouts.

- Matched cohort uses `apex-next-graph-staging.RHodz0NF/run.sh --run`. Review `status`, `census.tsv`, raw phase NDJSON, and the paired comparison result.
- Full correctness uses `apex-next-correctness-runner.IO9wnVL3/run.sh` with `connect`, `sdk`, `server`, or `gvisor`. It is bound to the current graph and stages disposable candidate worktrees. Rebind an audited copy if the graph changes.
- Unfiltered PERFVAR uses `next-full-perfvar-runner.2LoMOTTW/run.sh "$graph"`. It requires a package pass and passing terminals for all three primary roots. Both full launchers were prepared but have yet to qualify this graph.
- Check existing units with `systemctl --user show apex-next-discovery-matched-dec04.service apex-next-sdk32-custody-dec04.service -p ActiveState -p MainPID -p Result`. An active service is not a verdict.
