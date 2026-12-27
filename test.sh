#!/usr/bin/env bash

set -o pipefail

script_path="${BASH_SOURCE[0]}"
script_dir="${script_path%/*}"
[[ "$script_dir" != "$script_path" ]] || script_dir="."
script_dir="$(cd -- "$script_dir" >/dev/null 2>&1 && pwd)" || exit $?
cd "$script_dir" || exit $?
workspace_root="${URNETWORK_ROOT:-${WARP_HOME:-${script_dir%/*}}}"
network_test_gate="$workspace_root/tests/network-intensive-suite-lock.sh"
if [[ ! -x "$network_test_gate" ]]; then
    echo "server test suite gate is missing or not executable: $network_test_gate" >&2
    exit 127
fi
if [[ "${URNETWORK_NETWORK_TEST_LOCK_HELD:-}" != 1 ]]; then
    exec "$network_test_gate" run-all run-all-server -- "$script_dir/test.sh" "$@"
fi
if ! "$network_test_gate" --verify-held run-all; then
    echo "server test suite inherited an invalid network-intensive lock" >&2
    exit 70
fi

# No test starts while a loopback Redis port is open outside Docker. Clients
# that don't use the fixtures, the vendored suites' first, dial localhost's
# default Redis ports directly, and on 2026-11-25 a developer machine forwarded
# 6379-6427 through an ssh tunnel to the production cluster, where a vendored
# suite's FLUSHALL landed. The fixtures dial only the endpoints test-env.sh
# attests, Docker's on their own address. A listener on a loopback or wildcard
# address in that range that isn't Docker's is refused, unless
# URNETWORK_TEST_LOOPBACK_REDIS_OK=1 accepts it as a disposable local Redis.
# lsof without root sees only this user's processes, as an ssh tunnel is.
loopback_redis_first_port=6379
loopback_redis_last_port=6427
# Lines of "<command> <local address:port>" for each TCP listener.
test_tcp_listeners() {
    if command -v lsof >/dev/null 2>&1; then
        # lsof exits 1 when it lists nothing; its header line is dropped
        { lsof -nP -iTCP -sTCP:LISTEN 2>/dev/null || true; } | awk 'NR > 1 { print $1, $9 }'
    elif command -v ss >/dev/null 2>&1; then
        { ss -Hltnp 2>/dev/null || true; } |
            awk '{ name = $6; sub(/^users:\(\("/, "", name); sub(/".*$/, "", name); if (name == "") name = "?"; print name, $4 }'
    else
        return 127
    fi
}
test_loopback_redis_guard() {
    [[ "${URNETWORK_TEST_LOOPBACK_REDIS_OK:-}" == 1 ]] && return 0
    local listeners listener_command address host port
    local -a refused=()
    if ! listeners="$(test_tcp_listeners)"; then
        echo "test.sh: neither lsof nor ss can list TCP listeners, so loopback Redis ports $loopback_redis_first_port-$loopback_redis_last_port can't be checked; URNETWORK_TEST_LOOPBACK_REDIS_OK=1 runs anyway where none forwards elsewhere" >&2
        return 69
    fi
    while read -r listener_command address; do
        [[ -n "$address" ]] || continue
        port="${address##*:}"
        host="${address%:*}"
        [[ "$port" =~ ^[0-9]+$ ]] || continue
        (( port >= loopback_redis_first_port && port <= loopback_redis_last_port )) || continue
        case "$host" in
            127.*|localhost|'*'|0.0.0.0|'[::1]'|'[::]'|'::1'|'::'|'[::ffff:127.'*) ;;
            *) continue ;;
        esac
        case "$listener_command" in
            com.docke*|docker-proxy*|vpnkit*) continue ;;
        esac
        refused+=("$listener_command on $address")
    done <<< "$listeners"
    if [[ "${#refused[@]}" -gt 0 ]]; then
        local joined
        joined="$(printf '%s; ' "${refused[@]}")"
        echo "test.sh: refusing to start: a loopback Redis port is open outside Docker (${joined%; }). Tests dial localhost's default Redis ports, so a FLUSHALL would land wherever it leads. Close it, or set URNETWORK_TEST_LOOPBACK_REDIS_OK=1 for a disposable local Redis." >&2
        return 75
    fi
}
test_loopback_redis_guard || exit $?

# A whole run needs programs that its tests ask for only hours in. A filtered
# one, ./test.sh -run 'pattern', needs those of its own tests and is not checked.
if [[ $# -eq 0 ]]; then
    bash "$script_dir/local/suite-tools.sh" || exit $?
fi

source "$script_dir/test-env.sh" || exit $?

# Dashboard expressions use the official evaluator against synthetic series.
# An explicit tool path keeps frozen/offline campaigns out of the installer.
URNETWORK_PROMTOOL="$(bash "$script_dir/grafana/promtool.sh")" || exit $?
export URNETWORK_PROMTOOL

# Propagates a real output-filter failure before the upstream test status. A
# filter that closes early otherwise turns the test process into a misleading
# SIGPIPE exit and hides the component that actually failed.
test_pipeline_status() {
    local test_status="$1"
    local filter_status="$2"
    if [[ "$filter_status" != 0 ]]; then
        echo "test output filter failed with status $filter_status (upstream test status $test_status)" >&2
        return "$filter_status"
    fi
    return "$test_status"
}

# Mandatory admission regression, even when a later package run is filtered.
# Real PostgreSQL+Redis and independent processes must prove the same-network
# shared-grant path does not regain financial row queues or a local payer gate.
# No retries or skip-on-short mode: a missing fixture fails the release gate.
# Go's alarm covers a whole package, including every disposable database's
# migrations. Give each mandatory root its own unchanged five-minute bound so
# completed cases cannot consume a healthy successor's setup/operation budget.
run_mandatory_admission_tests() {
    local admission_pattern='^(TestRedisAdmission.*|TestAsyncDebit.*|TestTransferDebitTaskPartitionsAndBoundedContinuation|TestSettlementParticipantReadsDoNotHoldSharedGrant|TestRedisSettlementCompletesWithSharedFinancialRowsHeld|TestContractCreationSameNetworkLargeNContentionFree|TestContractSettlementSameNetworkLargeNContentionFree|TestPrivateProviderCreationDoesNotQueueOnSharedFinancialRows)$'
    local admission_package admission_listing admission_status admission_test previous_test
    local -a admission_tests
    for admission_package in ./model ./taskworker/work; do
        admission_listing="$(WARP_TEST_ENV_FAIL_FAST=1 go test -p=1 -race -count=1 -timeout=5m "$admission_package" -list "$admission_pattern")"
        admission_status=$?
        printf '%s\n' "$admission_listing"
        [[ "$admission_status" -eq 0 ]] || return "$admission_status"
        admission_tests=()
        while IFS= read -r admission_test; do
            [[ "$admission_test" == Test* ]] || continue
            if [[ ! "$admission_test" =~ ^Test[[:alnum:]_]+$ || ! "$admission_test" =~ $admission_pattern ]]; then
                echo "invalid mandatory admission test census for $admission_package: $admission_test" >&2
                return 65
            fi
            for previous_test in "${admission_tests[@]}"; do
                if [[ "$admission_test" == "$previous_test" ]]; then
                    echo "duplicate mandatory admission test for $admission_package: $admission_test" >&2
                    return 65
                fi
            done
            admission_tests+=("$admission_test")
        done <<< "$admission_listing"
        if [[ "${#admission_tests[@]}" -eq 0 ]]; then
            echo "empty mandatory admission test census for $admission_package" >&2
            return 65
        fi
        for admission_test in "${admission_tests[@]}"; do
            printf 'server admission test: %s %s\n' "$admission_package" "$admission_test"
            # -v prints a skip and its reason, which RUN-ALL counts and judges
            # against tests/run-all-skip-allowlist/server.tsv
            WARP_TEST_ENV_FAIL_FAST=1 go test -p=1 -race -count=1 -timeout=5m "$admission_package" -run "^${admission_test}$" -v || return $?
        done
    done
}
run_mandatory_admission_tests || exit $?

# The sidecar's pending migration groups link only under their build tag
# (db_migrations_sidecar.go), so the runs below never reach them. Every test in a
# file with that tag runs here, in its package, with the tag.
while IFS= read -r pending_dir; do
    pending_tests="$(grep -lx '//go:build sidecar_pending' "$pending_dir"/*_test.go \
        | xargs sed -n 's/^func \(Test[A-Za-z0-9_]*\)(.*/\1/p' | paste -s -d '|' -)"
    WARP_TEST_ENV_FAIL_FAST=1 go test -tags sidecar_pending -count=1 -timeout=10m "$pending_dir" \
        -run "^($pending_tests)$" || exit $?
done < <(grep -rlx --include='*_test.go' '//go:build sidecar_pending' . | xargs -n1 dirname | sort -u)

# The proxy integration tests (./proxy) drive real-time wireguard/gvisor packet
# paths and real outbound TLS. Like the connect packet-translation tests, the
# race detector's scheduling overhead slows that real-time delivery enough to
# stall them, and with the main loop's `-timeout 0` a stall hangs the whole
# integration run indefinitely. Run the proxy package on its own, up front in a
# fresh process, the way proxy/test.sh runs it: no -race, and a finite timeout
# so a stall fails the step instead of hanging forever. It is skipped in the
# -race loop below.
proxy_dir="./proxy"
if [[ -d $proxy_dir ]]; then
    pushd $proxy_dir
    match="/${PWD##*/}/\\S*\.go\|^\\S*_test.go"
    go test -timeout 30m -v "$@" | grep --binary-files=text --line-buffered --color=always -e "^" -e "$match"
    pipeline_status=("${PIPESTATUS[@]}")
    test_pipeline_status "${pipeline_status[0]}" "${pipeline_status[1]}" || exit $?
    popd
fi

# PERFVAR separates production-shaped, wall-clock-sensitive DB correctness
# from race-instrumented ownership and concurrency checks. Running its regional,
# loss, outage, and throughput fixtures under -race changes their modeled timing
# enough to create false route and workload timeouts. Run the complete serial
# correctness tier first, then the package's documented short race tier.
perfvar_dir="./connect/perfvar"
if [[ -d $perfvar_dir ]]; then
    pushd $perfvar_dir
    match="/${PWD##*/}/\S*\.go\|^\S*_test.go"
    go test -timeout 0 -p=1 -parallel=1 -v "$@" | grep --binary-files=text --line-buffered --color=always -e "^" -e "$match"
    pipeline_status=("${PIPESTATUS[@]}")
    test_pipeline_status "${pipeline_status[0]}" "${pipeline_status[1]}" || exit $?
    GORACE="log_path=profile/race.out halt_on_error=1" go test -timeout 30m -p=1 -parallel=1 -short -v -race -cpuprofile profile/cpu -memprofile profile/memory "$@" | grep --binary-files=text --line-buffered --color=always -e "^" -e "$match"
    pipeline_status=("${PIPESTATUS[@]}")
    test_pipeline_status "${pipeline_status[0]}" "${pipeline_status[1]}" || exit $?
    popd
fi

# The geo solver's scale test extrapolates a production solve from measured time
# and holds it to a time budget (connect/GEOMAP.md section 5.8). The race
# detector multiplies that time, so in the -race loop below the test reports it
# and checks the rest. Run it once here without -race, in its own process, so
# the budget stays tested. go test keeps only the last -run, so a caller's own
# -run replaces this one.
geo_solve_dir="./geo/solve"
if [[ -d $geo_solve_dir ]]; then
    pushd $geo_solve_dir
    match="/${PWD##*/}/\\S*\.go\|^\\S*_test.go"
    go test -timeout 30m -v -run '^TestSolveScaleExtrapolatesWithinBudget$' "$@" | grep --binary-files=text --line-buffered --color=always -e "^" -e "$match"
    pipeline_status=("${PIPESTATUS[@]}")
    test_pipeline_status "${pipeline_status[0]}" "${pipeline_status[1]}" || exit $?
    popd
fi

# Evaluator and baseline outputs are immutable evidence, not Go packages. Some
# retained campaigns contain standalone *_test.go policy fixtures and
# root-owned trees; verify the preserved baseline through its manifest, then
# keep all evidence out of source test discovery.
baseline_dir="./connect/sim-latency/baseline"
if [[ -d $baseline_dir ]]; then
    "$baseline_dir/verify.sh" || exit $?
fi

# The six public native-fee roots, four in ./model and two in ./controller,
# settle the native-fee fixtures with the mainnet.test verifier that exported
# them. The sn release gate builds both (sn/scripts/build-mainnet-exports.sh)
# and runs the roots with them exported as URNETWORK_NATIVE_FEE_SETTLEMENT_*.
# With none of those set, the roots build the same exports from ../sn the
# gate's way themselves (internal/nativefeefixture), so on Linux they always
# run. That verifier builds and runs only on Linux (sn's mainnet tests and
# nativefee.Invoke), and an unexecuted fixture is never a skip, so on another
# host the roots fail by design. There, with none of the variables set, this
# leaves exactly those six out of the two package runs and says so; with any
# of them set, even empty, they run as the caller asked. go test keeps only the
# last -skip, so a caller's own -skip replaces this one.
native_fee_model_skip_args=()
native_fee_controller_skip_args=()
if [[ "$(uname -s)" != Linux &&
      -z "${URNETWORK_NATIVE_FEE_SETTLEMENT_FIXTURE_DIRECTORY+set}${URNETWORK_NATIVE_FEE_SETTLEMENT_VERIFIER+set}${URNETWORK_NATIVE_FEE_SETTLEMENT_VERIFIER_SHA256+set}" ]]; then
    native_fee_model_skip_args=(-skip '^TestStNativeFeeSettlementPublic(OwnedProofRetainsAllOriginals|MissingRefundKeepsFullCeiling|ProofRecoversLostSignerResult|FractionalConflictRevokesCredit)$')
    native_fee_controller_skip_args=(-skip '^TestNativeFeeControllerPublic(ProofSettlesWithoutSignerConfiguration|UnknownRefundKeepsOriginalCeiling)$')
    echo "test.sh: the six public native-fee roots are left out of ./model and ./controller: their sn verifier runs only on Linux, and this host is $(uname -s)" >&2
fi

# The tests of ./stmonitor create roles and databases as an administrator and
# fail without a PostgreSQL that is there for it (STMONITOR_TEST_ADMIN_URL). The
# release gate names its own. Otherwise it is the throwaway pair the run tests on
# (WARP_TEST_ENV_THROWAWAY_SERVICES), or a pair started for this one command and
# removed after it. It is never the shared PostgreSQL of the local environment.
# Only the command gets the URL. The status is the command's, also when it fails
# or the run is interrupted.
run_with_stmonitor_services() (
    source "$script_dir/local/throwaway/lib.sh" || exit $?
    directory="${WARP_TEST_ENV_THROWAWAY_SERVICES:-}"
    if [[ -z "$directory" ]]; then
        directory="$(mktemp -d)" || exit $?
        trap 'remove_stmonitor_services "$directory" "$?"' EXIT
        trap 'exit 129' HUP
        trap 'exit 130' INT
        trap 'exit 143' TERM
        "$script_dir/local/throwaway/up.sh" "$directory" </dev/null >&2 || exit $?
        # the tests dial only what test-env.sh attested, here this pair in place
        # of the services the rest of the run uses
        unset WARP_TEST_ENV_SUITE_PROXY_STATE_DIR WARP_TEST_ENV_PORTABLE_ROOT
        export WARP_TEST_ENV_THROWAWAY_SERVICES="$directory"
        source "$script_dir/test-env.sh" || exit $?
    fi
    throwaway_read_admin_url "$directory" || exit $?
    export STMONITOR_TEST_ADMIN_URL="$THROWAWAY_ADMIN_URL"
    "$@"
)

# Ends run_with_stmonitor_services: a pair that cannot be removed fails a
# command that passed. Without an owner token up.sh started nothing, or removed
# it itself.
remove_stmonitor_services() {
    local directory="$1"
    local status="$2"
    trap '' HUP INT TERM
    if [[ -e "$directory/owner" ]]; then
        if ! "$script_dir/local/throwaway/down.sh" "$directory" </dev/null >&2 && [[ "$status" == 0 ]]; then
            status=1
        fi
    elif [[ -d "$directory" ]]; then
        rmdir -- "$directory"
    fi
    exit "$status"
}

test_directories="$(./test-dirs.sh -race "$@")" || exit $?
while IFS= read -r d; do
    [[ -n "$d" ]] || continue
    if [[ $d == $proxy_dir || $d == $perfvar_dir ]]; then
        # run separately above with each integration package's timing contract
        continue
    fi
    package_args=()
    profile_args=(-cpuprofile profile/cpu -memprofile profile/memory)
    if [[ $d == ./internal/loopbackpprof ]]; then
        # its tests take the process's one CPU profiler themselves
        profile_args=(-memprofile profile/memory)
    fi
    if [[ $d == ./model ]]; then
        package_args=("${native_fee_model_skip_args[@]}")
    elif [[ $d == ./controller ]]; then
        package_args=("${native_fee_controller_skip_args[@]}")
    fi
    # if [[ $1 == "" || $1 == `basename $d` ]]; then
        pushd "$d"
        package_launcher=()
        # ${VAR+set}, not [[ -v VAR ]]: the stock bash 3.2 on macOS lacks -v
        if [[ "$d" == ./stmonitor && -n "${WARP_TEST_ENV_STMONITOR_FIXTURE+set}" ]]; then
            source "$script_dir/local/release-gate-services.sh" || exit $?
            package_launcher=(release_gate_stmonitor_command)
        elif [[ "$d" == ./stmonitor ]]; then
            package_launcher=(run_with_stmonitor_services)
        elif [[ "$d" == ./tools/competition-qa-capacity-guard ]]; then
            guard_dir=$(pwd -P) || exit $?
            if command -v sha256sum >/dev/null 2>&1; then
                sha256sum --strict -c SOURCE.sha256 >/dev/null || exit $?
            else
                shasum -a 256 --strict -c SOURCE.sha256 >/dev/null || exit $?
            fi
            package_launcher=(env
                "QA_GUARD_NORMAL=$guard_dir/normal.sh"
                "QA_GUARD_RACE=$guard_dir/race.sh"
                "QA_GUARD_OLD_NORMAL=$guard_dir/normal-before-measurement-fix.sh"
                "QA_GUARD_OLD_RACE=$guard_dir/race-before-measurement-fix.sh")
        fi
        # highlight source files in this dir
        match="/${PWD##*/}/\\S*\.go\|^\\S*_test.go"
        if [[ "$d" == ./monitor || "$d" == ./model ]]; then
            source "$script_dir/local/test-parts.sh" || exit $?
            if test_parts_apply "$d" "$@"; then
                test_parts_run "$match" "$@" || exit $?
                popd
                continue
            fi
        fi
        # go test -v "$@" | grep --color=always -e "^" -e "$match"
        GORACE="log_path=profile/race.out halt_on_error=1" "${package_launcher[@]}" go test -timeout 0 -v -race "${profile_args[@]}" "${package_args[@]}" "$@" | grep --binary-files=text --line-buffered --color=always -e "^" -e "$match"
        pipeline_status=("${PIPESTATUS[@]}")
        test_pipeline_status "${pipeline_status[0]}" "${pipeline_status[1]}" || exit $?
        popd
    # fi
done <<< "$test_directories"
# stdbuf -i0 -o0 -e0

# ./test.sh -run 'pattern'
# ./test.sh -short
