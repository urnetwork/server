# Apex2 qualification handoff

This checkpoint brings the Apex work into Server, Connect, and SDK main after reconciling with upstream. **Qualification is incomplete.** Of the 268 historical Server failures, 216 are verified fixed and 52 remain open. The focused results below were collected before upstream reconciliation and need to be checked against the graph selected for final qualification.

## Historical Server failures still open

| Area | Open | Evidence needed |
| --- | ---: | --- |
| Controller protected fixture | 21 | Fixture-owner receipts for 15 non-database cases and six PostgreSQL cases. |
| Controller archive coverage | 5 | Approval for the recorded archived source activation. |
| Controller evaluator | 1 | A receipt that binds the evaluator producer identity. |
| Simulation and evaluator | 7 | Two archive source-lock receipts, four matching evaluator producer identities, and one historical inventory entry for the local quic-go module. |
| Private heap profiling | 13 | Native verification for fixture socket paths that exceeded the Unix socket path limit. |
| Private provider capture | 4 | Native verification for the same socket-path limit. Automatic review rejected the proposed native runs for these 17 socket cases. |
| Historical QA capacity guard | 1 | The fixture-binding correction passed the file-reader proof. The remaining root, `TestGuardHistoricalPartialFailureLosesMonitoring`, invokes two retired scripts outside the reviewed native scope. The ten current roots passed. |

## Workload failures and gaps

| Area | Last verified result | Evidence needed |
| --- | --- | --- |
| Fast32 readiness | The uninstrumented workload dropped from six ready exits to five. An instrumented failure identified the exact offer that owned the no-receive-SYN timer. Two later diagnostics passed. | The failed offer's race disposition and qualifying same-offer reset or ordered return before the verdict. Without that evidence, the observed timer retention is consistent with the implementation. |
| Fast64 readiness | The uninstrumented run dropped from 12 ready exits to 11 in window two. Both instrumented runs passed all 15 windows. | A failing capture that ties the removal to a specific offer and records the timeout decision. Check the newer upstream Connect no-receive-SYN changes before interpreting another run. |
| Destination outage | The canonical run took 6.445 seconds from controller tap to first byte. The latest failing diagnostic took 5.305 seconds against the same five-second gate. | The outage root cause remains open. The original observer test reproduced two separate observer defects. Automatic cybersecurity screening interrupted the fixed rerun, so that correction remains unverified. |
| Duplicate-ACK accounting | The failing workload repaired the loss and delivered 2 MiB, with one of 68 failed device send lifecycles unexplained. A later 299-root prefix passed without reproducing it. | The original record needs first-write and terminal disposition tied to the same token. The independently reviewed offline receipt-validator correction passed 27 checks and a bounded producer-model comparison. |
| Mixed-version Fast64 | Generated codec checks passed. | The old/new native compatibility run remains unverified after automatic review rejected it. |
| Warm DNS | Resolver policy passed in normal and race mode, and the owned-provider route test passed on the provisional candidate. | Final-graph revalidation is pending. The route fixture had no IPv6 transport, so that run only verified the IPv4 path and expected empty AAAA behavior. |

## Source and receipt pointers

The provisional qualification graph used Server `5ce84617a`, Connect `7363e54c`, SDK `26fe6036`, and gVisor `0e19706f06`. The per-repository branch `checkpoint/apex-merge3-20261208` preserves those commits. Server's source-graph lock keeps the provisional sibling pins at this checkpoint. Check the source graph explicitly before rerunning the final suites.

The receipts are under the local campaign directory `/mnt/data/apex-qualification.1sdNGGUw`. The following names identify the sealed artifacts to request if that directory is unavailable.

| Evidence | Artifact |
| --- | --- |
| Exact open Server rows | `apex-merge3-controller-successor-policy-integrated.eZ5Keo48/remaining.tsv` |
| Qualification checkpoint | `apex-merge3-current-qualification-checkpoint.i5ASzVtN/qualification.tsv` |
| Fast32 causal audit | `apex-merge3-fast32-owner-transition-readback.6z4L4ypH/final.sha256` |
| Fast64 window comparison | `apex-merge3-fast64-v4-v5-window-comparison.fUM4vuR1/window-report-semantics.sha256` |
| Outage failure | `apex-merge3-outage-v2-native-readback.YrQ8erim/custody.sha256` |
| Duplicate-ACK receipt validator | `apex-merge3-ack-receipt-ordinal-proof-v3.9v3r6uoq/final.sha256` |
| Warm DNS policy and route | `apex-merge3-warmdns-current-control.erP4JapP/final.sha256` and `apex-merge3-warmdns-owned-route-current-result.bNItDwvY/final.sha256` |

For each remaining failure, preserve a deterministic failing test on the relevant current code, rerun the identical stimulus after the fix, and retain adjacent controls. Final qualification still needs the frozen 24-checkout graph, the 16-track gVisor suite, canonical suites, standalone unfiltered PERFVAR, and the eight matched benchmark pairs in order `AB BA BA AB AB BA AB`.
