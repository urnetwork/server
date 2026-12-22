#!/usr/bin/env bash
# Run the Sidecar integration leg against the worker's private test stack.
set -u

usage() {
    printf 'usage: %s smoke|nightly|full private-environment.sh log-directory [--leg stack|live] [--shard i/n] [--test CASE]... [--variant VARIANT] [--seed SEED]\n' "$0" >&2
}

if (( $# < 3 )); then
    usage
    exit 64
fi
mode=$1
case "$mode" in
    smoke) deadline=1h ;;
    nightly) deadline=90m ;;
    full) deadline=4h ;;
    *)
        usage
        exit 64
        ;;
esac

fixture_env=$(realpath -e -- "$2") || exit $?
if [[ ! -f "$fixture_env" || ! -r "$fixture_env" ]]; then
    printf 'sidecar-e2e: expected a readable private fixture environment file\n' >&2
    exit 64
fi
server_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P) || exit $?

umask 077
mkdir -p -- "$3" || exit $?
log_root=$(cd -- "$3" && pwd -P) || exit $?
started=$(date -u '+%Y%m%dT%H%M%SZ') || exit $?
run_dir=$(mktemp -d -- "$log_root/$started-$mode.XXXXXXXX") || exit $?
printf 'sidecar-e2e: %s logs in %s\n' "$mode" "$run_dir" >&2

runner_pid=
signal_status=0
stop_runner() {
    signal_status=$1
    if [[ -n "$runner_pid" ]]; then
        kill -TERM "$runner_pid" 2>/dev/null || :
    fi
}
trap 'stop_runner 129' HUP
trap 'stop_runner 130' INT
trap 'stop_runner 143' TERM

(
    source "$fixture_env" || exit $?
    cd -- "$server_dir" || exit $?

    root=${WARP_TEST_ENV_PORTABLE_ROOT:-}
    if [[ "$root" != /* || ! -d "$root" || ! -O "$root" || -L "$root" ]] ||
        [[ "$(cd -- "$root" && pwd -P)" != "$root" ]]; then
        printf 'sidecar-e2e: expected an owned physical private portable root\n' >&2
        exit 64
    fi
    if [[ -n ${URNETWORK_TEST_REAL_VAULT:-} ]]; then
        printf 'sidecar-e2e: the private fixture vault is required\n' >&2
        exit 64
    fi

    # Every run on the same private stack takes the same lock.
    exec {stack_lock}<"$root" || exit $?
    lock_status=0
    flock --exclusive --nonblock --conflict-exit-code 75 "$stack_lock" || lock_status=$?
    if (( lock_status != 0 )); then
        if (( lock_status == 75 )); then
            printf 'sidecar-e2e: another run holds the private stack lock\n' >&2
        fi
        exit "$lock_status"
    fi

    export WARP_TEST_ENV_PORTABLE_ROOT="$root"
    export WARP_TEST_ENV_FAIL_FAST=1 GOFLAGS='-mod=readonly -trimpath' GOWORK=off
    exec timeout --kill-after=15s "$deadline" bash -c '
        source ./test-env.sh || exit $?
        exec python3 sidecare2e/run.py "$@"
    ' sidecar-e2e "$mode" "$run_dir" "${@:4}"
) >"$run_dir/runner.log" 2>&1 &
runner_pid=$!
if (( signal_status != 0 )); then
    stop_runner "$signal_status"
fi

status=0
wait "$runner_pid" || status=$?
if (( signal_status != 0 )); then
    # A trapped signal interrupts wait before timeout finishes its process group.
    trap '' HUP INT TERM
    wait "$runner_pid" 2>/dev/null || :
    status=$signal_status
fi

printf 'sidecar-e2e: %s exit %d\n' "$mode" "$status" >>"$run_dir/runner.log"
printf 'sidecar-e2e: %s exit %d, logs in %s\n' "$mode" "$status" "$run_dir" >&2
exit "$status"
