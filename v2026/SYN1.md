# Connect SYN eviction: developer handoff

Two issues are open for handoff. A stale eviction decision has a tested local
fix that has not been merged or pushed. The intermittent Fast
`no-receive-syn` eviction is **not** attributed to that bug.

## Verified: stale timeout decision

The detector could act on an earlier timeout snapshot after receive evidence
had cleared the timer. The fix revalidates the timeout under the channel lock
as part of committing either quarantine or a terminal error. The invariant:
act only if the **same** timeout is still valid at commit. Leave an independent
unanswered opening and its deadline intact. Timeout durations and cooldowns
are unchanged.

`TestConnectVerdictRequiresCurrentEvidence` pauses the detector after its
snapshot, records receive evidence before the decision, and checks both
quarantine and terminal-error outcomes. A silent control still times out.
The test failed against unchanged Connect `c35ee65e`; with the patch, 29
focused tests passed three times normally and three times under the race
detector. This is focused verification, not a full post-patch qualification.

On the test host, see
`<campaign-root>/connect-syn-verdict-fence.g9cOLvCq/`:

- `connect-syn-verdict-fence.patch`: uncommitted patch. SHA-256:
  `87a3be19b32951e5f6bc020a22a215f32f1945c30f6c2e7f685e43c7f17a1382`.
- `red-invariants.log`, `green.log`, `green-race.log`: before/after receipts.
- `connect/`: isolated checkout containing the test and fix.

## Open: intermittent Fast eviction

The retained SDK32 trace shows that the opening used for the eviction
remained unresolved. Later confirmations were for different openings.
The first provider refill returned no candidates and armed the cooldown
bypass; no second refill was observed before readiness failed. The trace
does not establish whether the matching response was never sent, lost, or
not matched. It does not demonstrate a stale decision. A later confirmation
for a different opening must not clear the earlier timeout.

Campaign evidence under `<campaign-root>/`:

- `current-main-provider-lifecycle-sdk32.1i4932o7/`: retained eviction trace.
- `current-main-connect-full.7npZsBbx/status`: full unpatched Connect
  wrapper and source audit both returned 0.
- `current-main-provider-lifecycle-sdk32.WVGYE0ye/`: the follow-up
  diagnostic failed on a separate 2 KiB buffer remaining outstanding at
  teardown. Custody identified a buffered receive copy; that identifies its
  last recorded ownership, not the cause. Cleanup and the source-pin audit
  returned 0. This run did not establish the SYN root cause.

## Next developer actions

1. Review the patch against current Connect `origin/main` in a separate
   checkout. Follow `connect/CODESTYLE.md`: preserve the deterministic
   red/green check, rerun the focused race suite, and run full correctness on
   the resulting source before merging the fix independently of Apex.
2. Keep the Fast investigation separate. On the next isolated diagnostic
   run, look for evidence that follows the exact unresolved opening through
   provider-side ownership and sender-side confirmation. Investigate the
   buffered receive copy separately so teardown failures do not obscure the
   SYN question.
3. Do not count the focused fix tests or diagnostic runs as Apex performance
   qualification. Apex still needs clean correctness and matched 100-page
   and Fast results against main.
