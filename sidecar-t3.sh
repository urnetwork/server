#!/usr/bin/env bash
# §22.4's T3 (TEST-M1-08): server hosting sidecar's engines on the private test stores, which
# sidecar/test.sh runs after connect in RUN-ALL (D-TEST-1). sidecart3's doc says what T3 is.
#
#   sidecar-t3.sh suites    each merge (QD-374): every store suite on its real store, sidecart3's checks
#                           of T3 itself, and, when lock.yml's connect pin moved since the last run here,
#                           the T3 rows at once (Q-TEST-1: a connect pin change reruns both tiers; T2's
#                           run every merge in sidecar/test.sh)
#   sidecar-t3.sh nightly [phase ...]
#                           the suites, then every FS row and clause registered on T3, under §22.8's rules with the
#                           100 nightly explorer seeds, then the tests on the local stack that no other phase
#                           names, package by package, then §22.7's scenarios and CC3's leak self-test, then
#                           FS-86's card commits on the 4-host file-cluster layouts
#                           (server/local/file-cluster-t3/t3.sh up), a whole peak hour at the Team limit's
#                           rate held to §16.11's cards ref commits row, which is that row's reading only with
#                           nothing else running on the machine (RECORD-M10-07; QD-1068, owner decision 598),
#                           printing its phases' numbers and the machine's load average whether it passes or not
#                           (the local stack's run of it, in the packages before it, is the reduced-scale form), then
#                           T3's cluster faults on the same layouts (TEST-M2-07), which kill and start hosts and
#                           so run only here, the two saying "not run" when the layouts do not answer, then
#                           §22.8's disruption rows (TEST-M2-15), which use real time and real processes, then
#                           §22.9's file-cluster suite on the same layouts (EVSB-M2-17; FS-114, FS-63), and last
#                           FS-41's storage losses there (EVSB-M2-20; local/file-cluster-t3/wipe.sh), which remove
#                           every drive the layouts have and leave them up and empty
#   sidecar-t3.sh nightly <phase> [<last phase>]
#                           the nightly run from that phase on, after one that ended there, up to the last phase where
#                           one is named: suites, rows, clauses, packages, scenarios, card_commits, cluster_faults,
#                           disruptions, cluster_suite, site_loss, in this order. It names every phase it leaves out as
#                           not run, which is never a pass
#
# Everything builds with -tags sidecar_testhooks,sidecar_pending, so the hooks and the pending migration
# groups are in, and runs with -count=1 and WARP_TEST_ENV_FAIL_FAST=1: server's TestEnv reruns a failed
# attempt 4 times otherwise, and a failed attempt must fail the run (R-TEST-9). Nothing is retried, and a
# phase that fails ends the run, or with KEEP_GOING=1 the run goes on with its next step and fails at its end,
# naming each step that failed. The tests that need the local stack's MinIO (sidecar/local, Docker) carry
# sidecar_localstack: nightly runs them and fails when the stack is down; suites runs them when the stack
# answers and says "not run" otherwise, which is never a pass.
#
# The stores are the private ones test-env.sh attests, and it is sourced here, so its guards hold: no
# dial outside the attested list, never port 5432, 6432 or 6379-6427. This takes no suite lock, as
# sidecar/test.sh takes none: tests/run-all.sh holds the network-intensive lock around both.
#
# Each step's whole output is a file of the run's log directory, named as the step starts. What is printed here is
# that without the blocks' own log lines: each test's verdict, its time and what it logged. A test that skipped itself
# is named as not run.
#
# GO names the go command (as in GO=lowgo), TEST_TIMEOUT go test's -timeout, CARD_COMMITS_TIMEOUT the card
# commits' -timeout, past their hour, ROWS_TIMEOUT and CLAUSE_TIMEOUT those of the rows and of each clause, which run
# 100 seeds each and for FS-1 a run more for each of its writes (on 2026-12-22, on a busy machine, FS-1 took 2 h 40 min
# and the 55 rows 10 hours together), SIDECAR_T3_STATE_DIR where the logs and the last connect pins run are kept (a lost
# pin only reruns the rows). SIDECAR_T3_ROWS_DIR makes a stopped run of the rows go on (sidecart3's rows_test.go).
# FILECLUSTER_T3_DRIVE_TIMEOUT, where it is set, is what the layouts were started with
# (local/file-cluster-t3/README.md): the suite and the storage losses count by it.
#
# ROWS_PARTS and CLAUSES_PARTS split the rows and the clauses into that many parts, at most as many as there are rows
# or clauses, and ROWS_JOBS and CLAUSES_JOBS run so many parts at once, each a process of its own with its own
# database, Redis database and buckets. Every part runs, whichever fails. PARTS_RESUME=1 leaves out a part that
# passed before on the same build, and says so.
#
# exit: 0 every phase that ran passed; the failing phase's status otherwise; 64 usage.

set -u

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
GO=${GO:-go}
TEST_TIMEOUT=${TEST_TIMEOUT:-90m}
CARD_COMMITS_TIMEOUT=${CARD_COMMITS_TIMEOUT:-90m}
ROWS_TIMEOUT=${ROWS_TIMEOUT:-24h}
CLAUSE_TIMEOUT=${CLAUSE_TIMEOUT:-6h}
ROWS_PARTS=${ROWS_PARTS:-1}
ROWS_JOBS=${ROWS_JOBS:-1}
CLAUSES_PARTS=${CLAUSES_PARTS:-1}
CLAUSES_JOBS=${CLAUSES_JOBS:-1}
PARTS_RESUME=${PARTS_RESUME:-0}
KEEP_GOING=${KEEP_GOING:-0}
state_dir=${SIDECAR_T3_STATE_DIR:-${TMPDIR:-/tmp}/sidecar-t3-state}
export WARP_TEST_ENV_FAIL_FAST=1
tags=sidecar_testhooks,sidecar_pending
minio_health=http://127.0.0.1:59000/minio/health/cluster
# the first host of T3's meta-1 layout (local/file-cluster-t3/clusters.yml)
layout_health=http://127.0.0.1:52101/minio/health/cluster

# nightly's phases, each a function below, in the order they run
phases=(suites rows clauses packages scenarios card_commits cluster_faults disruptions cluster_suite site_loss)

usage() {
  echo "usage: sidecar-t3.sh suites | nightly [phase to go on from [last phase]], the phases: ${phases[*]}" >&2
  exit 64
}

cadence=${1:-}
from=${2:-}
to=${3:-}
[ $# -le 3 ] || usage
case $cadence in
  suites) [ -z "$from$to" ] || usage ;;
  nightly)
    from=${from:-${phases[0]}}
    to=${to:-${phases[${#phases[@]} - 1]}}
    # the last phase is known only from the first on, so one before it is refused as an unknown one is
    known=""
    for name in "${phases[@]}"; do
      [ "$name" != "$from" ] || known=from
      if [ -n "$known" ] && [ "$name" = "$to" ]; then
        known=both
        break
      fi
    done
    [ "$known" = both ] || usage
    ;;
  *) usage ;;
esac

say() {
  printf '[sidecar-t3.sh] %s\n' "$*"
}

# shellcheck source=test-env.sh
source "$here/test-env.sh" || exit $?

log_dir=$state_dir/logs/$(date +%m%d-%H%M%S)-$$
mkdir -p "$log_dir" || exit $?
step_count=0

# What a step's log says without the blocks' own log lines and go test's marks of where a test goes on.
quiet() {
  grep -vE '^([IWEF][0-9]{4} [0-9:.]+ |=== (RUN|PAUSE|CONT|NAME) )' "$1"
}

failed=""
failed_status=0

# A step failed with a status: $1, then what it was. Nothing is retried, so it fails the run, here or with
# KEEP_GOING=1 at the run's end.
step_failed() {
  local status=$1
  shift
  say "$* failed with status $status; nothing is retried, so the run fails"
  failed="${failed:+$failed; }$*"
  [ "$failed_status" -ne 0 ] || failed_status=$status
  [ "$KEEP_GOING" = 1 ] || exit "$status"
}

# The run's status is its first failure's, wherever it ends.
finish() {
  local status=$?
  if [ -n "$failed" ]; then
    say "cadence $cadence: failed: $failed; the logs are in $log_dir"
    [ "$status" -ne 0 ] || status=$failed_status
  fi
  exit "$status"
}
trap finish EXIT

# One go test in server's tree: a directory, then go test's arguments. Its output is a log file, printed without what
# quiet drops; the tests that skipped themselves are named; and a failure ends the run, or with KEEP_GOING=1 is kept.
go_t3() {
  local directory=$1 status name log skipped
  shift
  name=${directory#./}
  [ "$name" != . ] || name=server
  step_count=$((step_count + 1))
  log=$log_dir/$(printf '%02d' "$step_count")-${name//\//-}.log
  say "go test $directory $*, its whole output in $log"
  # into the file, not a pipe, which a process a test left behind would hold open
  (cd "$here" && "$GO" test -v -count=1 -timeout "$TEST_TIMEOUT" "$@" "$directory") >"$log" 2>&1
  status=$?
  quiet "$log"
  while IFS= read -r skipped; do
    skip "$skipped"
  done < <(skipped_tests "$directory" "$log")
  if [ "$status" -ne 0 ]; then
    step_failed "$status" "$directory $*"
  fi
  return "$status"
}

# Each test of the log $2 that skipped itself, with the reason it gave, in the package $1.
skipped_tests() {
  awk -v directory="$1" '
    /^=== RUN / { reason = "" }
    /^ +[^ ]+\.go:[0-9]+: / { reason = $0; sub(/^ +[^ ]+\.go:[0-9]+: /, "", reason); sub(/^not run(, which is no pass)?: /, "", reason) }
    /^--- SKIP: / { print directory " " $3 ": " reason }
  ' "$2"
}

stack_up() {
  curl -sf -o /dev/null --max-time 5 "$minio_health"
}

not_run=""
skip() {
  say "not run, which is no pass: $*"
  not_run="${not_run:+$not_run; }$*"
}

# The store suites on their real stores (sidecart3.Suites names each test), and T3's own checks.
suites() {
  go_t3 ./sidecart3 -tags "$tags" -run '^(TestEveryStoreSuiteRunsOnT3|TestSuiteProblemsFailAFakeWithNoSuite|TestSidecarT3RunsEverySuiteTest|TestSidecarT3RunsEveryLocalStackTest|TestSidecarT3RunsTheLeaksUnderTheirTagAlone|TestFailFastLeavesNoRerun|TestCrossslotKeysSpreadOverTheMasters|TestCrossslotCallsKeepEachShapeOnce|TestRunCrossslotRefusesOneNode|TestADialOutsideTheAttestedListIsRefused|TestInlinePathFailsAPlantedPostgresRead|TestInlinePathFailsOneRedisCallOverItsRow|TestInlinePathReadsAnUnsetLimitAsMissing|TestEveryPathRowResolvesOrReadsMissing|TestCapturePartReaderMakesAPartOnlyWhenTheScanReachesIt|TestCapturePartReaderEndsWithAPartsError|TestCapturePartReaderClosedPartWayEndsItsProducer)$'
  go_t3 ./sidecarhost -tags "$tags" -run '^(TestRedisConformsOnTheTestStore|TestCountingRedisConformsOnTheTestStore)$'
  go_t3 ./model -tags "$tags" -run '^(TestSidecarPushStorePassesItsSuite|TestSocketStorePassesItsSuite|TestMxEdgeStorePassesTheSuite|TestTlsEdgeStorePassesItsSuite|TestSmtpEdgeStorePassesTheSuite|TestConfigLogSequencerPassesTheStoreSuite|TestCertsStorePassesTheSuite)$'
  # on model by itself, and again with api's handlers between
  go_t3 ./quotahost -tags "$tags" -run '^(TestLocalQuotaConformsToTheSuite|TestApiQuotaOverHttpConformsToTheSuite)$'
  go_t3 ./dnshost -tags "$tags" -run '^(TestStoreRunsTheDnsStoreSuite|TestRestoreStoreRunsItsSuite|TestCustomHostMapsRunsItsSuite|TestEdgeReportsRunsItsSuite)$'
  # §12 on T3 (DNS-M5-24): §22.5's §12 row through DnsHarness on dnshost.Store, R-DNS-7, CC4 and the static
  # CROSSSLOT lint; FS-42's and FS-41's dns and labels steps; FS-52; and §22.9's validators, each saying not run
  # where its tool is not on the host (local/dns-conformance)
  go_t3 ./cli/dns -tags "$tags" -run '^(TestDnsT3|TestFs42|TestFs52|TestDnsConformance|TestRestoreStepRegeneratesTheCustomHostMap)'
  if [ "$cadence" = nightly ] || stack_up; then
    go_t3 . -tags "$tags,sidecar_localstack" -run '^TestFileClustersConformOnTheLocalStack$'
    go_t3 ./model -tags "$tags,sidecar_localstack" -run '^TestConfigLogSequencerPassesTheStoreSuiteOnMinio$'
    go_t3 ./gkm -tags "$tags,sidecar_localstack" -run '^(TestGkmStoreSuiteOnTheLocalStack|TestGkmRoutesOnTheLocalStack)$'
    # the leaks link only under the leak leg's tag, so scenarios runs their two tests and here they would skip themselves
    go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^TestT3' -skip '^(TestT3Rows|TestT3EveryStoreClassCatchesItsLeak|TestT3EveryEdgeClassCatchesItsLeak)$'
  else
    skip "blobsuite on FileClusters, the config log on MinIO, gkm's store suite and routes and T3's Nets: the local stack's MinIO does not answer (sidecar/local/stack.sh up)"
  fi
}

# Runs the function $1 for each part from 1 to $2, $3 at once, each worker taking the next part nobody has, and fails
# when a part failed. Every part runs, whichever fails.
run_parts() {
  local run_part=$1 count=$2 jobs=$3 claims worker pids="" pid result=0
  claims=$(mktemp -d "$log_dir/$run_part.XXXXXX") || return 1
  for worker in $(seq "$jobs"); do
    (
      worker_result=0
      for part in $(seq "$count"); do
        # the directory is the claim: one worker makes it
        mkdir "$claims/$part" 2>/dev/null || continue
        "$run_part" "$part" "$count" || worker_result=1
      done
      exit "$worker_result"
    ) &
    pids="$pids $!"
  done
  for pid in $pids; do
    wait "$pid" || result=1
  done
  return "$result"
}

# The end of one part: its name, status, log, and the file that says it passed on this build.
part_ended() {
  local name=$1 status=$2 log=$3 passed=$4 seconds=$5
  if [ "$status" -eq 0 ]; then
    : >"$passed"
    say "$name passed in $seconds s"
    return 0
  fi
  say "$name failed with status $status after $seconds s, its whole output in $log; what it said:"
  quiet "$log" | tail -n 120
  return "$status"
}

# Where the parts of $1 that passed on the build $2 are noted, $3 parts in all.
passed_parts() {
  local directory=$state_dir/passed/$1-$2-of-$3
  mkdir -p "$directory" && printf '%s\n' "$directory"
}

# connect's pin when $1, the rows or the clauses, last passed whole here.
keep_pin() {
  local pin
  pin=$(connect_pin)
  [ -z "$pin" ] || printf '%s\n' "$pin" >"$state_dir/$1-connect-pin"
}

row_part() {
  local part=$1 count=$2 log=$log_dir/rows-$1-of-$2.log start=$SECONDS status
  if [ "$PARTS_RESUME" = 1 ] && [ -e "$rows_passed/$part" ]; then
    say "rows $part/$count passed before on this build, so it is left out"
    return 0
  fi
  (cd "$here/sidecart3" && SIDECAR_T3_ROWS_PART=$part/$count \
    "$rows_binary" -test.v -test.count=1 -test.timeout "$ROWS_TIMEOUT" -test.run '^TestT3Rows$') >"$log" 2>&1
  status=$?
  # a binary that holds no such test passes having run nothing
  if [ "$status" -eq 0 ] && ! grep -q '^--- PASS: TestT3Rows ' "$log"; then
    status=1
  fi
  part_ended "rows $part/$count" "$status" "$log" "$rows_passed/$part" $((SECONDS - start)) || return $?
  grep -E ' on T3: ' "$log"
}

# Each case registered on T3: the ones server/controller runs, on a platform only its tests hold (sidecart3's
# t3RowsElsewhere), then the rest.
rows() {
  local before=$failed status
  go_t3 ./controller -tags "$tags" -run '^(TestFs38OnT3|TestFs38ShareOnT3|TestFs56OnT3)$'
  if [ "$ROWS_PARTS" = 1 ]; then
    [ -z "${SIDECAR_T3_ROWS_PART:-}" ] || skip "the rows outside part $SIDECAR_T3_ROWS_PART (SIDECAR_T3_ROWS_PART)"
    TEST_TIMEOUT=$ROWS_TIMEOUT go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^TestT3Rows$'
  else
    rows_binary=$log_dir/sidecart3.test
    say "go test -c ./sidecart3, then TestT3Rows in $ROWS_PARTS parts, $ROWS_JOBS at once, each with a log in $log_dir"
    (cd "$here" && "$GO" test -c -o "$rows_binary" -tags "$tags,sidecar_localstack" ./sidecart3)
    status=$?
    if [ "$status" -ne 0 ]; then
      step_failed "$status" "the build of ./sidecart3's TestT3Rows"
    else
      rows_passed=$(passed_parts rows "$(git hash-object --no-filters "$rows_binary")" "$ROWS_PARTS")
      run_parts row_part "$ROWS_PARTS" "$ROWS_JOBS" || step_failed $? "./sidecart3's TestT3Rows, in the parts named above"
    fi
  fi
  if [ "$failed" = "$before" ] && [ -z "${SIDECAR_T3_ROWS_PART:-}" ]; then
    keep_pin rows
  fi
}

run_clauses() {
  (cd "$here" && GO="$GO" TEST_TIMEOUT="$CLAUSE_TIMEOUT" SIDECAR_T3_CLAUSES_PART="$1" \
    SIDECAR_GATE_STORE_WRAPPER="${SIDECAR_GATE_STORE_WRAPPER:-$here/local/sidecar-gate/test-stores.sh}" \
    "$GO" run ./local/sidecar-gate nightly-clauses)
}

clause_part() {
  local part=$1 count=$2 log=$log_dir/clauses-$1-of-$2.log start=$SECONDS
  if [ "$PARTS_RESUME" = 1 ] && [ -e "$clauses_passed/$part" ]; then
    say "clauses $part/$count passed before on this build, so it is left out"
    return 0
  fi
  run_clauses "$part/$count" >"$log" 2>&1
  part_ended "clauses $part/$count" $? "$log" "$clauses_passed/$part" $((SECONDS - start)) || return $?
  grep -E '^FS-[0-9]+ .*: pass$' "$log"
}

# Each registered clause, in the package that supplies its real test host.
clauses() {
  local before=$failed
  if [ "$CLAUSES_PARTS" = 1 ]; then
    [ -z "${SIDECAR_T3_CLAUSES_PART:-}" ] || skip "the clauses outside part $SIDECAR_T3_CLAUSES_PART (SIDECAR_T3_CLAUSES_PART)"
    run_clauses "${SIDECAR_T3_CLAUSES_PART:-}" || step_failed $? "sidecar-gate nightly-clauses"
  else
    say "sidecar-gate nightly-clauses in $CLAUSES_PARTS parts, $CLAUSES_JOBS at once, each with a log in $log_dir"
    clauses_passed=$(passed_parts clauses "$(source_state)" "$CLAUSES_PARTS")
    run_parts clause_part "$CLAUSES_PARTS" "$CLAUSES_JOBS" || step_failed $? "sidecar-gate nightly-clauses, in the parts named above"
  fi
  if [ "$failed" = "$before" ] && [ -z "${SIDECAR_T3_CLAUSES_PART:-}" ]; then
    keep_pin clauses
  fi
}

# The sources the clauses' packages build from, as one name: the commit and the changes of this checkout and of each
# sibling its go.mod replaces.
source_state() {
  local repo
  for repo in . $(sed -n 's|^replace .*=> \.\./\([^/ ]*\).*|../\1|p' "$here/go.mod" | sort -u); do
    git -C "$here/$repo" rev-parse HEAD
    git -C "$here/$repo" status --porcelain
    git -C "$here/$repo" diff HEAD
  done 2>/dev/null | git hash-object --stdin
}

# The tests on the local stack's MinIO, and those that need both the pending groups and the hooks, that no other step
# names, each in the package whose block or host it drives. A test
# that is one row's run alone (TestFs1OnT3 in ./evshost, for the milestone gates) is the rows' and not named again, and a
# clause's is the clauses'; sidecart3's TestSidecarT3RunsEveryLocalStackTest fails for any other test that is in no step.
packages() {
  # each block's MinIO user held to its policy, a lost site's close, FS-86's card commits at reduced scale, which are no
  # reading of the row (owner decision 598), and FS-99's mutant exchange
  go_t3 . -tags "$tags,sidecar_localstack" -run '^(TestApiFileClusterUserReachesItsPrefixesAlone|TestEvsFileClusterUserDeletesNoSegmentUntilThePurge|TestGkmFileClusterUserIsRefusedTheSegmentBucket|TestMonitorFileClusterUserReadsNoObject|TestSocketsFileClusterUserReadsRevAlone|TestTaskworkerFileClusterUserDeletesSegments|TestFileClustersReadyOnceTheSentinelIsThere|TestSiteCloseWithRestrictedUsersAcrossMetadataClusters|TestFs86CardCommitsAtTheTeamLimitOnT3|TestFs86CardCommitsAtTheStressCaseOnT3|TestFs86CardCommitsOnTheLocalStackLogTheirP99MissesAndHoldTheRest|TestFs99EvsScopeMutantExchangeMintingXAdminFailsOnT3)$'
  # the config log's adoption, and the holds api writes under FS-66, FS-69 and FS-92
  go_t3 ./model -tags "$tags,sidecar_localstack" -run '^(TestConfigLogAdoptOneAdoptionOnMinio|TestConfigLogAdoptRefusesWithNothingWrittenOnMinio|TestConfigLogAdoptKillThenRetryOnMinio|TestConfigLogAdoptRenewalOnMinio|TestConfigLogAdoptRenewalKillThenRetryOnMinio|TestConfigLogSequencerPassesTheAdoptSuiteOnMinio|TestLegalHoldSourceReadsScopedSoftStateOnT3|TestFs66HoldPlacedByApiOnT3|TestFs69HoldsPlacedByApiOnT3|TestFs92HoldsPlacedByApiOnT3|TestFs92SealedHoldAnswersEqualANoHoldTwinOnT3)$'
  go_t3 ./gkm -tags "$tags,sidecar_localstack" -run '^TestFsKeysT3'
  # admission, the ACL and the Team through api's own routes, and the ACL's canary leaked under the leak leg's tag
  go_t3 ./api -tags "$tags,sidecar_localstack" -run '^(TestAdmission.*OnT3|TestTheCascadeReadsEveryConfirmationOnT3|TestAclS13GrantStepsOnT3|TestAclMemberAddsOnlyForReadersOnT3|TestAclMemberRemovalDropsEveryRightOnT3|TestAclPolicyCanariesReachNoStoreOnT3|TestFs21TeamOnT3|TestFs97TeamAdminSetMemberOnT3|TestFs97TeamCleanupOnT3|TestTeam.*OnT3|TestS3bMemberAdmitStatementsOnT3|TestS4bMemberRevokeStatementsOnT3)$'
  go_t3 ./api -tags "$tags,sidecar_localstack,sidecar_leaktest" -run '^TestAclPolicyCanaryLeakedIntoPostgresIsCaughtOnT3$'
  # the evs block: stock git and git-lfs, the push histories, the rollback through the block config and on the pinned
  # build, then the purge's rows with their deletes made for real (owner decision 1586), and format 2's sweep of every case
  # and clause this package runs, at a merge's seeds
  go_t3 ./evshost -tags "$tags,sidecar_localstack" -run '^(TestFs5OnT3|TestFs5OnT3PushInPartsRidesOutRefusedParts|TestFs10TwinOnT3|TestFs72RollbackThroughTheBlockConfigOnT3|TestFs72RollbackOnThePinnedBuildOnT3|TestFs73OnT3|TestFs91WithinTheWindowOnT3|TestPorcupineHistoriesOnT2|TestPorcupineHistoriesOnT3|TestPorcupineRefusesARefusedPushThatCommits|TestM10Format2SweepOnT3NamesItsCases)$'
  # the versionless purge's rows with the store's settle rule recorded as passed, so that content is deleted from a real
  # store (owner decision 1586); the rows' own phase holds these drops back
  go_t3 ./evshost -tags "$tags,sidecar_localstack" -run '^(TestFs64OnT3|TestFs65OnT3|TestFs66OnT3)$'
  # by itself: it took 56 of ./evshost's 80 minutes on a busy machine, 2026-12-25
  go_t3 ./evshost -tags "$tags,sidecar_localstack" -run '^TestM10Format2SweepOnT3$'
  go_t3 ./sidecarctl -tags "$tags,sidecar_localstack" -run '^TestEvsDropReindexOnTheLocalStack$'
  go_t3 ./smtpedgehost -tags "$tags,sidecar_localstack" -run '^(TestScenarioS6ProofGatedReleaseOnT3|TestScenarioS6UnauthenticatedMxOnT3|TestScenarioS6DataCeilingOnT3|TestScenarioS6ForwardingOnT3)$'
  # what only the pending groups and the hooks together build, which test.sh doesn't: the compute ledger's stops, the
  # tlsedge block's custom hosts, the mail meter, and single hosts' and routes' own
  go_t3 ./computet3 -tags "$tags" -run '^(TestComputeTeeChutesStreamHost|TestSearchBookingUninterruptedOnT3|TestSearchBookingRecoversBeforeCommitWithRetainedRedisOnT3|TestSearchBookingRecoversAfterDropWithRetainedRedisOnT3|TestComputeEnclaveKeeperStartsOnT3|TestComputeEnclaveKeeperStartsAgainOnT3|TestComputeEnclaveKeeperRefusalsOnT3|TestComputeEnclaveKeeperAfterBalanceOnT3|TestComputeStopBetweenHoldAndRowStrandsNoRoom|TestComputeEnclaveRequestedConfirmRechecksRestoredFunding|TestComputeEnclaveRunningReplayRestoresExactFloorReserve|TestComputeTeeGammaHost|TestComputeTeeGammaHostShortBalance|TestComputeTeeChutesUsdcOperatorPage|TestComputeSettlementSurvivesEveryStop|TestComputeRebuildRacingABatchCountsItOnce|TestComputeTeeInstalledHostNeedsBothChecks|TestComputeTeeInstalledHost)$'
  # a search that committed and was cut before its booking ended is booked once, whatever Redis kept
  go_t3 ./computet3 -tags "$tags,sidecar_ledger_diagnostics" -run '^(TestSearchBookingRecoversAfterCommitWithRetainedRedisOnT3|TestSearchBookingRecoversAfterCommitWithRebuiltRedisOnT3)$'
  go_t3 ./tlsedgehost -tags "$tags" -run '^TestT3'
  go_t3 ./quotahost -tags "$tags" -run '^TestSmtpMeterT3'
  go_t3 ./searchsignerhost -tags "$tags" -run '^TestSearchSignerJobsRunOnceAcrossTwoHosts$'
  go_t3 ./controller -tags "$tags" -run '^(TestComputeProviderPricesRunStopsWhereThePolicyIsNoLongerConfirmed|TestComputeTierPriceListReadsTheInstalledPolicy)$'
  go_t3 ./api -tags "$tags" -run '^TestConfirmedTeamDeletionThroughTheApi$'
  go_t3 ./feedback -tags "$tags" -run '^TestSupportEndToEndWithTheApp$'
  # what the generic Net runs beside the rows: the schedules registered on T2 alone, single cases of a row, the mail
  # rows' cases, the invariants after every step and the revocation suite
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^(TestCloudInviteMintedAsTheAdminCommandOnT3|TestCloudInviteMintSurvivesALostAnswerOnT3|TestCloudAdminCommandsRefuseOnAClosedTier|TestFs14OnT3|TestFs16OnT3|TestFs16ActivationAcrossFoldsOnT3|TestFs21OnT3|TestFs98CliMemberOnT3|TestFs98CliCompromiseOnT3|TestFs98CliProposalOnT3|TestFs98CliProposalExpiresOnT3|TestFs102ForgedOnT3|TestFs124ForgedOnT3|TestFs124CliApprovalsOnT3|TestFs124CliCosignOnT3|TestFs124CliRecoveryRotateOnT3|TestFs137OnT3|TestFs137OneReceiverOnT3|TestFs137SendOnT3|TestFs137DepositOnT3|TestFs143WizardOnT3|TestFs144KeptCredentialOnT3|TestFs145CloudEnclavesOnT3|TestFs148MailOnT3|TestFs148AppHostOnT3|TestFs148SendOnT3|TestAclReadersRowsEqualTheWritersCompileOnT3|TestAclRowsALyingWriterForksEveryFullReaderOnT3|TestFi11RunsAfterEveryStepOnT3|TestFi12RunsAfterEveryStepOnT3|TestFs1HistoriesLinearizeOnT3|TestFs58HistoriesLinearizeOnT3|TestRevocationSuiteDeviceFormOnT3|TestRevocationSuiteMemberFormOnT3|TestStoreViewDecodesEachFamilyOnT3)$'
  # the end-to-end tests' T3 world, which only their tag builds: on real keys by default, whom a device takes a program
  # for, and evs under bursts
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack,sidecar_e2e" -run '^(TestT3WorldRunsOnRealKeysByDefault|TestT3WorldRealKeysBootstrapRefusesWithoutGkmOrEvs|TestT3WorldInstallsTheReportKeySource|TestT3DeviceTellsTheTestsPersonFromAnAgentsProgram|TestT3NetworkSyncEndsItsWaitOnADeviceRetiredMeanwhile|TestT3WorldEvsBursts|TestT3WorldEvsBurstsShareEachClient|TestT3WorldEvsReadAnsweredBeforeItsOwnWrite)$'
}

layout_up() {
  curl -sf -o /dev/null --max-time 5 "$layout_health"
}

# §22.7's scenarios on T3 (TEST-M2-11), and CC3's self-test (TEST-M2-09) and CC4's M5 classes' (TEST-M5-01) under the
# leak leg's tag.
scenarios() {
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^TestScenario'
  # §14's S6, FS-123 and privacy row on the smtpedge block over the private stack (SMTP-M9-31; smtpedgehost's
  # s6_test.go), sidecartest's rows T2 runs on the stub edge
  go_t3 ./smtpedgehost -tags "$tags" -run '^TestT3'
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack,sidecar_leaktest" -run '^(TestT3EveryStoreClassCatchesItsLeak|TestT3EveryEdgeClassCatchesItsLeak)$'
}

# FS-86's card commits on T3's 4-host layouts (RECORD-M10-07; sidecar_directory_load_layout_t3_test.go): 16 devices'
# card writes on the one cards ref for a whole peak hour at the Team limit's rate, then its 3x burst, held to §16.11's
# row. A miss fails the run, as a Team-limit miss blocks the gate (D-TEST-17). It runs before the cluster faults, on
# layouts no fault has touched, and its hour is real time, so it takes CARD_COMMITS_TIMEOUT. The numbers are the
# reading, and go test shows a passing test's log only with -v: each phase's commits, median, p99, reruns, BUSY and
# FOLD_BEHIND, and the machine's load average when the hour began and ended, which says whether it was a quiet one
# (owner decision 598).
card_commits() {
  if layout_up; then
    TEST_TIMEOUT=$CARD_COMMITS_TIMEOUT go_t3 . -v -tags "$tags,sidecar_filecluster_t3" -run '^TestFs86CardCommitsAtTheTeamLimitOnTheLayouts$'
  else
    skip "FS-86's card commits: the 4-host file-cluster layouts do not answer (local/file-cluster-t3/t3.sh up)"
  fi
}

# QuorumLoss, DriveMiss, HostDown and HostUp on T3's 4-host layouts, which take hosts down for real.
cluster_faults() {
  if layout_up; then
    go_t3 ./sidecart3 -tags "$tags,sidecar_filecluster_t3" -run '^(TestT3LayoutTakesRequestsOnAFakeClock|TestT3QuorumLossGives503AndAnUnknownOutcome|TestT3DriveMissLeavesTheObjectReadableUntilASecondHostGoesDown|TestT3AHostReturningHeals)$'
  else
    skip "T3's cluster faults: the 4-host file-cluster layouts do not answer (local/file-cluster-t3/t3.sh up)"
  fi
}

# §22.8's disruption rows beyond the schedules (TEST-M2-15; sidecart3/disruption.go): a resident killed mid-stream, a
# Redis master's restart under an evs world and a Postgres restart mid-request, carried out for real on the private
# stores, and an lb drain through nginx from warp's directives (local/sidecar-lb-fixture), with its client half, an evs
# world's segment PUT the drain cut retried from the client and landing once, on the local stack's MinIO (QD-758); and
# sockets' half of the Redis restart, a listener's lease back by its next heartbeat (SOCK-M5-17; socketshost).
# They use real time, so they run here and never at merge.
disruptions() {
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack,sidecar_disruption" -run '^(TestT3ResidentKilledMidStreamResetsTransferFailed|TestT3ResidentMigrationKeepsAStreamWholeOrResetsIt|TestT3ResidentKilledMidCallRetriesWithOneEffect|TestT3ResidentKilledUnderACallItsRetryJoinsTheRun|TestT3RedisMasterRestartLosesOnlyRebuildableState|TestT3PostgresRestartMidRequest)$'
  go_t3 ./socketshost -tags "$tags,sidecar_disruption" -run '^TestT3RedisRestartHealsByTheNextHeartbeat$'
  if command -v "${SIDECAR_LB_NGINX:-nginx}" >/dev/null 2>&1; then
    go_t3 ./sidecart3 -tags "$tags,sidecar_disruption" -run '^(TestT3LbDrainCutsAStreamedPutWith502|TestT3LbDrainRetriesABufferedPutOnTheSibling)$'
    go_t3 ./sidecart3 -tags "$tags,sidecar_localstack,sidecar_disruption" -run '^TestT3LbDrainCutSegmentPutRetriesFromTheClientAndLandsOnce$'
  else
    skip "the lb drain rows: no nginx (SIDECAR_LB_NGINX or nginx on PATH)"
  fi
}

# §22.9's file-cluster suite on the three layouts (EVSB-M2-17; file_cluster_suite_t3_test.go): FS-114's held commits
# past the drive timeout the hosts run with, and blobsuite's store cases, on buckets that have served the runs before
# it. site_loss runs the suite once more on the new empty buckets a lost site gets.
cluster_suite() {
  if layout_up; then
    go_t3 . -tags "$tags,sidecar_filecluster_t3" -run '^TestFileClusterSuitePassesOnT3$'
  else
    skip "§22.9's file-cluster suite: the 4-host file-cluster layouts do not answer (local/file-cluster-t3/t3.sh up)"
  fi
}

# FS-41's storage losses on the 4-host layouts (EVSB-M2-20; file_cluster_reseed_test.go): drives lost past parity,
# then the site, through local/file-cluster-t3/wipe.sh, which runs t3tool with the go this run names. It removes every
# drive the layouts have, so it runs after everything else that reads them.
site_loss() {
  if layout_up; then
    (
      export GO
      go_t3 . -tags "$tags,sidecar_filecluster_t3" -run '^TestFileClusterReseedStorageLossesOnT3$'
    ) || exit $?
  else
    skip "FS-41's storage losses: the 4-host file-cluster layouts do not answer (local/file-cluster-t3/t3.sh up)"
  fi
}

connect_pin() {
  awk '/path: connect$/ { found = 1; next } found && /ref:/ { print $2; exit }' "$here/local/source-graph/lock.yml"
}

# One phase of the cadence, with its footer.
phase() {
  local failed_before=$failed not_run_before=$not_run start=$SECONDS outcome=ok
  "$1"
  if [ "$failed" != "$failed_before" ]; then
    outcome=failed
  elif [ "$not_run" != "$not_run_before" ]; then
    outcome="passed what ran, and not all of it did"
  fi
  say "phase $1: $outcome, in $((SECONDS - start)) s"
}

if [ "$cadence" = nightly ]; then
  begun=""
  ended=""
  for name in "${phases[@]}"; do
    [ "$name" != "$from" ] || begun=yes
    if [ -z "$begun" ]; then
      skip "$name, since this run began at $from"
    elif [ -n "$ended" ]; then
      skip "$name, since this run ended at $to"
    else
      phase "$name"
    fi
    [ "$name" != "$to" ] || ended=yes
  done
else
  phase suites
  pin=$(connect_pin)
  rows_pin=$(cat "$state_dir/rows-connect-pin" 2>/dev/null || true)
  clauses_pin=$(cat "$state_dir/clauses-connect-pin" 2>/dev/null || true)
  if [ -z "$pin" ]; then
    say "lock.yml names no connect pin, so the rows run as for a changed one"
  fi
  if [ -z "$pin" ] || [ "$pin" != "$rows_pin" ] || [ "$pin" != "$clauses_pin" ]; then
    if stack_up; then
      say "connect's pin is ${pin:-unknown}, last run at ${rows_pin:-none}, the clauses at ${clauses_pin:-none}: T3's rows run now (Q-TEST-1)"
      phase rows
      phase clauses
    else
      skip "T3's rows after connect's pin moved to ${pin:-unknown}: the local stack's MinIO does not answer"
    fi
  fi
fi

if [ -n "$failed" ]; then
  # finish names what failed
  exit "$failed_status"
fi
if [ -n "$not_run" ]; then
  say "cadence $cadence: passed what ran; not run: $not_run"
else
  say "cadence $cadence: every phase ok"
fi
exit 0
