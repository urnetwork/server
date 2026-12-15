#!/usr/bin/env bash
set -euo pipefail
umask 077

sidecare2e=$(cd -- "$(dirname -- "$0")" && pwd -P)
server=$(dirname -- "$sidecare2e")
fixture="$sidecare2e/testdata/web1-browser"

if [[ ${1-} == --overlay && $# == 2 ]]; then
    exec python3 - "$2" "$fixture/api_hosts_v1.json" <<'PY'
import json
from pathlib import Path
import sys

original = (Path(sys.argv[1]) / 'api_hosts_v1.json').resolve(strict=True)
fixture = Path(sys.argv[2]).resolve(strict=True)
if not original.is_file() or not fixture.is_file() or original == fixture:
    raise SystemExit('expected separate Sidecar and WEB-1 fixture host tables')
print(json.dumps({'Replace': {str(original): str(fixture)}}, indent=2))
PY
fi

if [[ $# != 5 || ! $1 =~ ^[1-9][0-9]+$ || $EUID == 0 || -z ${UR_WEB1_CHROMIUM_EXECUTABLE:-} ]]; then
    printf '%s\n' 'web1-browser-private.sh --overlay SIDECAR_CHECKOUT' \
        'UR_WEB1_CHROMIUM_EXECUTABLE=/path/to/chromium web1-browser-private.sh PRIVATE_NETWORK_PID FIXTURE_ENV TEST_BINARY UR_BINARY BROWSER_STAGE' >&2
    exit 64
fi
namespace_pid=$1
fixture_env=$(realpath -e -- "$2")
test_binary=$(realpath -e -- "$3")
native_binary=$(realpath -e -- "$4")
assets=$(realpath -e -- "$5")
node=$(realpath -e -- "${UR_WEB1_CHROMIUM_NODE:-$(command -v node)}")
chromium=$(realpath -e -- "$UR_WEB1_CHROMIUM_EXECUTABLE")
[[ -f "$fixture_env" && -f "$test_binary" && -x "$test_binary" && -f "$native_binary" && -x "$native_binary" &&
    -f "$node" && -x "$node" && -f "$chromium" && -x "$chromium" ]]

python3 - "$fixture/api_hosts_v1.json" "$test_binary" "$native_binary" <<'PY'
from mmap import ACCESS_READ, mmap
from pathlib import Path
import sys

expected = Path(sys.argv[1]).read_bytes()
for filename in sys.argv[2:]:
    with Path(filename).open('rb') as source, mmap(source.fileno(), 0, access=ACCESS_READ) as binary:
        if binary.find(expected) < 0:
            raise SystemExit(f'{filename} does not embed the WEB-1 fixture host table')
PY

verify_browser_assets() {
    cmp -- "$fixture/browser-member.mjs" "$assets/browser-member.mjs"
    (cd -- "$assets" && sha256sum --quiet -c browser-inputs.sha256)
    (cd -- "$assets/browser/astro" && sha256sum --quiet -c "$assets/authorize-dist.sha256")
}

verify_browser_assets
receipt=$(mktemp -d "${TMPDIR:-/tmp}/web1-browser.XXXXXXXX")
sha256sum -- "$test_binary" "$native_binary" "$fixture/hosts" "$fixture/api_hosts_v1.json" \
    "$assets/browser-inputs.sha256" "$node" "$chromium" > "$receipt/inputs.sha256"
printf 'WEB-1 browser logs in %s\n' "$receipt"

status=0
sudo -n nsenter --target "$namespace_pid" --net -- unshare --mount --propagation private bash -se -- \
    "$fixture/hosts" "$server" "$fixture_env" "$test_binary" "$native_binary" "$(id -un)" "$assets" "$node" "$chromium" \
    <<'PRIVATE' > "$receipt/run.log" 2>&1 || status=$?
set -euo pipefail
links=$(ip -o link show | awk -F': ' '{print $2}')
if [[ "$links" != lo || -n $(ip -4 route show) || -n $(ip -6 route show) ]]; then
    printf '%s\n' 'WEB-1 requires a loopback-only network namespace with empty route tables.' >&2
    exit 65
fi
ip -br link show
printf '%s\n' 'IPv4 and IPv6 route tables are empty.'
mount --bind "$1" /etc/hosts
mount -o remount,bind,ro /etc/hosts
trust_roots="$7/trust-chromium-roots"
mount --bind "$trust_roots" "$trust_roots"
mount -o remount,bind,exec "$trust_roots"
exec runuser -u "$6" -- bash -se -- "$2" "$3" "$4" "$5" "$7" "$8" "$9" <<'RUN'
set -eo pipefail
cd -- "$1"
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy URNETWORK_TEST_REAL_VAULT
source "$2"
source ./test-env.sh
export UR_S5_NATIVE_BINARY="$4" WARP_TEST_ENV_FAIL_FAST=1
export UR_WEB1_CHROMIUM_STAGE="$5" UR_WEB1_CHROMIUM_NODE="$6" UR_WEB1_CHROMIUM_EXECUTABLE="$7"
cd sidecare2e
exec timeout 9m "$3" -test.v -test.parallel=1 -test.count=1 -test.timeout=8m -test.run '^TestE2eUserWeb1Chromium$'
RUN
PRIVATE
printf '%s\n' "$status" > "$receipt/launcher.exit"
(( status == 0 )) || exit "$status"
sha256sum --quiet -c "$receipt/inputs.sha256"
verify_browser_assets
awk '
    /^=== RUN[[:space:]]+TestE2eUserWeb1Chromium$/ { starts++ }
    /^--- PASS: TestE2eUserWeb1Chromium \([0-9.]+s\)$/ { passes++ }
    /completed the shipped authorization UI, edge cookie,/ { browsers++ }
    /--- SKIP:/ { skips++ }
    END {
        printf "WEB-1 RUN=%d PASS=%d Chromium=%d SKIP=%d\n", starts, passes, browsers, skips
        exit !(starts == 1 && passes == 1 && browsers == 1 && skips == 0)
    }
' "$receipt/run.log" | tee "$receipt/verification.log"
