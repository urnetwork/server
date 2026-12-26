#!/usr/bin/env bash
# §22.4's T3 (TEST-M1-08): server hosting sidecar's engines on the private test stores, which
# sidecar/test.sh runs after connect in RUN-ALL (D-TEST-1). sidecart3's doc says what T3 is.
#
#   sidecar-t3.sh suites    each merge (QD-374): every store suite on its real store, sidecart3's checks
#                           of T3 itself, and, when lock.yml's connect pin moved since the last run here,
#                           the T3 rows at once (Q-TEST-1: a connect pin change reruns both tiers; T2's
#                           run every merge in sidecar/test.sh)
#   sidecar-t3.sh nightly   the suites, then every FS row and clause registered on T3, under §22.8's rules with the
#                           100 nightly explorer seeds, then §22.7's scenarios and CC3's leak self-test, then
#                           FS-86's card commits on the 4-host file-cluster layouts
#                           (server/local/file-cluster-t3/t3.sh up), a whole peak hour at the Team limit's
#                           rate held to §16.11's cards ref commits row, which is that row's reading only with
#                           nothing else running on the machine (RECORD-M10-07; QD-1068, owner decision 598),
#                           printing its phases' numbers and the machine's load average whether it passes or not
#                           (the local stack's run of it is the reduced-scale form, which nothing here runs), then
#                           T3's cluster faults on the same layouts (TEST-M2-07), which kill and start hosts and
#                           so run only here, the two saying "not run" when the layouts do not answer, then
#                           §22.8's disruption rows (TEST-M2-15), which use real time and real processes, then
#                           §22.9's file-cluster suite on the same layouts (EVSB-M2-17; FS-114, FS-63), and last
#                           FS-41's storage losses there (EVSB-M2-20; local/file-cluster-t3/wipe.sh), which remove
#                           every drive the layouts have and leave them up and empty
#   sidecar-t3.sh nightly <phase>
#                           the nightly run from that phase on, after one that ended there: suites, rows, scenarios,
#                           card_commits, cluster_faults, disruptions, cluster_suite, site_loss, in this order. It
#                           names every phase before it as not run, which is never a pass
#
# Everything builds with -tags sidecar_testhooks,sidecar_pending, so the hooks and the pending migration
# groups are in, and runs with -count=1 and WARP_TEST_ENV_FAIL_FAST=1: server's TestEnv reruns a failed
# attempt 4 times otherwise, and a failed attempt must fail the run (R-TEST-9). Nothing is retried, and a
# phase that fails ends the run. The tests that need the local stack's MinIO (sidecar/local, Docker) carry
# sidecar_localstack: nightly runs them and fails when the stack is down; suites runs them when the stack
# answers and says "not run" otherwise, which is never a pass.
#
# The stores are the private ones test-env.sh attests, and it is sourced here, so its guards hold: no
# dial outside the attested list, never port 5432, 6432 or 6379-6427. This takes no suite lock, as
# sidecar/test.sh takes none: tests/run-all.sh holds the network-intensive lock around both.
#
# GO names the go command (as in GO=lowgo), TEST_TIMEOUT go test's -timeout, CARD_COMMITS_TIMEOUT the card
# commits' -timeout, past their hour, SIDECAR_T3_STATE_DIR where the last connect pin run is kept (a lost one
# only reruns the rows). FILECLUSTER_T3_DRIVE_TIMEOUT, where it is set, is what the layouts were started with
# (local/file-cluster-t3/README.md): the suite and the storage losses count by it.
#
# exit: 0 every phase that ran passed; the failing phase's status otherwise; 64 usage.

set -u

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
GO=${GO:-go}
TEST_TIMEOUT=${TEST_TIMEOUT:-30m}
CARD_COMMITS_TIMEOUT=${CARD_COMMITS_TIMEOUT:-90m}
state_dir=${SIDECAR_T3_STATE_DIR:-${TMPDIR:-/tmp}/sidecar-t3-state}
export WARP_TEST_ENV_FAIL_FAST=1
tags=sidecar_testhooks,sidecar_pending
minio_health=http://127.0.0.1:59000/minio/health/cluster
# the first host of T3's meta-1 layout (local/file-cluster-t3/clusters.yml)
layout_health=http://127.0.0.1:52101/minio/health/cluster

# nightly's phases, each a function below, in the order they run
phases=(suites rows scenarios card_commits cluster_faults disruptions cluster_suite site_loss)

usage() {
  echo "usage: sidecar-t3.sh suites | nightly [phase to go on from: ${phases[*]}]" >&2
  exit 64
}

cadence=${1:-}
from=${2:-}
case $cadence in
  suites) [ -z "$from" ] || usage ;;
  nightly)
    from=${from:-${phases[0]}}
    known=""
    for phase in "${phases[@]}"; do
      [ "$phase" != "$from" ] || known=yes
    done
    [ -n "$known" ] || usage
    ;;
  *) usage ;;
esac

say() {
  printf '[sidecar-t3.sh] %s\n' "$*"
}

# shellcheck source=test-env.sh
source "$here/test-env.sh" || exit $?

# One go test in server's tree: a directory, then go test's arguments. A failure ends the run.
go_t3() {
  local directory=$1 status
  shift
  say "go test $directory $*"
  (cd "$here" && "$GO" test -count=1 -timeout "$TEST_TIMEOUT" "$@" "$directory")
  status=$?
  if [ "$status" -ne 0 ]; then
    say "$directory failed with status $status; nothing is retried, so the run fails"
    exit "$status"
  fi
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
  go_t3 ./sidecart3 -tags "$tags" -run '^(TestEveryStoreSuiteRunsOnT3|TestSuiteProblemsFailAFakeWithNoSuite|TestSidecarT3RunsEverySuiteTest|TestFailFastLeavesNoRerun|TestCrossslotKeysSpreadOverTheMasters|TestCrossslotCallsKeepEachShapeOnce|TestRunCrossslotRefusesOneNode|TestADialOutsideTheAttestedListIsRefused|TestInlinePathFailsAPlantedPostgresRead|TestInlinePathFailsOneRedisCallOverItsRow|TestInlinePathReadsAnUnsetLimitAsMissing|TestEveryPathRowResolvesOrReadsMissing|TestCapturePartReaderMakesAPartOnlyWhenTheScanReachesIt|TestCapturePartReaderEndsWithAPartsError|TestCapturePartReaderClosedPartWayEndsItsProducer)$'
  go_t3 ./sidecarhost -tags "$tags" -run '^(TestRedisConformsOnTheTestStore|TestCountingRedisConformsOnTheTestStore)$'
  go_t3 ./model -tags "$tags" -run '^(TestSidecarPushStorePassesItsSuite|TestSocketStorePassesItsSuite|TestMxEdgeStorePassesTheSuite|TestTlsEdgeStorePassesItsSuite|TestSmtpEdgeStorePassesTheSuite|TestConfigLogSequencerPassesTheStoreSuite)$'
  go_t3 ./dnshost -tags "$tags" -run '^(TestStoreRunsTheDnsStoreSuite|TestRestoreStoreRunsItsSuite|TestCustomHostMapsRunsItsSuite|TestEdgeReportsRunsItsSuite)$'
  # §12 on T3 (DNS-M5-24): §22.5's §12 row through DnsHarness on dnshost.Store, R-DNS-7, CC4 and the static
  # CROSSSLOT lint; FS-42's and FS-41's dns and labels steps; FS-52; and §22.9's validators, each saying not run
  # where its tool is not on the host (local/dns-conformance)
  go_t3 ./cli/dns -tags "$tags" -run '^(TestDnsT3|TestFs42|TestFs52|TestDnsConformance|TestRestoreStepRegeneratesTheCustomHostMap)'
  if [ "$cadence" = nightly ] || stack_up; then
    go_t3 . -tags "$tags,sidecar_localstack" -run '^TestFileClustersConformOnTheLocalStack$'
    go_t3 ./model -tags "$tags,sidecar_localstack" -run '^TestConfigLogSequencerPassesTheStoreSuiteOnMinio$'
    go_t3 ./gkm -tags "$tags,sidecar_localstack" -run '^(TestGkmStoreSuiteOnTheLocalStack|TestGkmRoutesOnTheLocalStack)$'
    go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^TestT3' -skip '^TestT3Rows$'
  else
    skip "blobsuite on FileClusters, the config log on MinIO, gkm's store suite and routes and T3's Nets: the local stack's MinIO does not answer (sidecar/local/stack.sh up)"
  fi
}

# Each registered case, then each registered clause in the package that supplies its real test host.
rows() {
  go_t3 ./sidecart3 -tags "$tags,sidecar_localstack" -run '^TestT3Rows$'
  (cd "$here" && GO="$GO" TEST_TIMEOUT="$TEST_TIMEOUT" \
    SIDECAR_GATE_STORE_WRAPPER="${SIDECAR_GATE_STORE_WRAPPER:-$here/local/sidecar-gate/test-stores.sh}" \
    "$GO" run ./local/sidecar-gate nightly-clauses) || exit $?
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

if [ "$cadence" = nightly ]; then
  begun=""
  for phase in "${phases[@]}"; do
    [ "$phase" != "$from" ] || begun=yes
    if [ -n "$begun" ]; then
      "$phase"
    else
      skip "$phase, since this run began at $from"
    fi
  done
else
  suites
  pin=$(connect_pin)
  last_pin=$(cat "$state_dir/connect-pin" 2>/dev/null || true)
  if [ -z "$pin" ]; then
    say "lock.yml names no connect pin, so the rows run as for a changed one"
  fi
  if [ -z "$pin" ] || [ "$pin" != "$last_pin" ]; then
    if stack_up; then
      say "connect's pin is ${pin:-unknown}, last run at ${last_pin:-none}: T3's rows run now (Q-TEST-1)"
      rows
      mkdir -p "$state_dir" && printf '%s\n' "$pin" >"$state_dir/connect-pin"
    else
      skip "T3's rows after connect's pin moved to ${pin:-unknown}: the local stack's MinIO does not answer"
    fi
  fi
fi

if [ -n "$not_run" ]; then
  say "cadence $cadence: passed what ran; not run: $not_run"
else
  say "cadence $cadence: every phase ok"
fi
exit 0
