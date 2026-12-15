#!/usr/bin/env bash
set -euo pipefail

sidecare2e=$(cd -- "$(dirname -- "$0")" && pwd -P)
server=$(dirname -- "$sidecare2e")
fixture="$sidecare2e/testdata/store5"

if [[ ${1-} == --overlay && $# == 2 ]]; then
    exec python3 - "$2" "$fixture/api_hosts_v1.json" <<'PY'
import json
import pathlib
import sys

source = (pathlib.Path(sys.argv[1]).resolve(strict=True) / "api_hosts_v1.json").resolve(strict=True)
replacement = pathlib.Path(sys.argv[2]).resolve(strict=True)
if not source.is_file() or not replacement.is_file() or source == replacement:
    raise SystemExit("expected distinct production and test host tables")
print(json.dumps({"Replace": {str(source): str(replacement)}}, indent=2))
PY
fi

if [[ $# != 4 || ! $1 =~ ^[1-9][0-9]+$ || $EUID == 0 ]]; then
    printf '%s\n' 'store5-private.sh --overlay SIDECAR_CHECKOUT' \
        'store5-private.sh PRIVATE_NETWORK_PID FIXTURE_ENV TEST_BINARY UR_BINARY' >&2
    exit 64
fi
namespace_pid=$1
fixture_env=$(realpath -e -- "$2")
test_binary=$(realpath -e -- "$3")
native_binary=$(realpath -e -- "$4")
[[ -f "$fixture_env" && -f "$test_binary" && -x "$test_binary" && -f "$native_binary" && -x "$native_binary" ]]
receipt=$(mktemp -d "${TMPDIR:-/tmp}/store5-replay.XXXXXXXX")
sha256sum -- "$test_binary" "$native_binary" "$fixture/hosts" > "$receipt/inputs.sha256"
read -r native_hash _ < <(sha256sum -- "$native_binary")
printf 'STORE-5 logs in %s\n' "$receipt"

status=0
sudo -n nsenter --target "$namespace_pid" --net -- unshare --mount --propagation private bash -se -- \
    "$fixture/hosts" "$server" "$fixture_env" "$test_binary" "$native_binary" "$(id -un)" <<'PRIVATE' > "$receipt/run.log" 2>&1 || status=$?
set -euo pipefail
links=$(ip -o link show | awk -F': ' '{print $2}')
ipv4_routes=$(ip -4 route show)
ipv6_routes=$(ip -6 route show)
if [[ "$links" != lo || -n "$ipv4_routes" || -n "$ipv6_routes" ]]; then
    printf '%s\n' 'STORE-5 requires a loopback-only network namespace with no routes' >&2
    exit 65
fi
ip -br link show
printf '%s\n' 'IPv4 and IPv6 route tables empty'
mount --bind "$1" /etc/hosts
mount -o remount,bind,ro /etc/hosts
exec runuser -u "$6" -- bash -se -- "$2" "$3" "$4" "$5" <<'RUN'
set -eo pipefail
cd "$1"
source "$2"
source ./test-env.sh
export UR_S12_PUBLIC_SDK=1 UR_S5_NATIVE_BINARY="$4" WARP_TEST_ENV_FAIL_FAST=1
cd sidecare2e
exec timeout 10m "$3" -test.v -test.parallel=1 -test.count=1 -test.timeout=540s -test.run '^TestE2eUserStore5$'
RUN
PRIVATE
printf '%s\n' "$status" > "$receipt/launcher.exit"
if ((status != 0)); then exit "$status"; fi
sha256sum --quiet -c "$receipt/inputs.sha256"
awk -v native="$native_hash" '
    /^=== RUN[[:space:]]+TestE2eUserStore5$/ { starts++ }
    /^--- PASS: TestE2eUserStore5 \([0-9.]+s\)$/ { passes++ }
    /--- SKIP:/ { skips++ }
    /ur binary SHA-256 / && $NF == native { native_matches++ }
    END {
        printf "STORE-5 RUN=%d PASS=%d SKIP=%d matching native digest logs=%d\n", starts, passes, skips, native_matches
        exit !(starts == 1 && passes == 1 && skips == 0 && native_matches == 1)
    }
' "$receipt/run.log" | tee "$receipt/verification.log"
