#!/usr/bin/env bash
set -euo pipefail
umask 077

sidecare2e=$(cd -- "$(dirname -- "$0")" && pwd -P)
server=$(dirname -- "$sidecare2e")
fixture="$sidecare2e/testdata/life6-stock"
selector=TestE2eUserLife6HostedEvsProcessRollback
export GIT_OPTIONAL_LOCKS=0

usage() {
    printf '%s\n' \
        'life6-stock-private.sh build older|newer PAIR_ROOT ARTIFACT_DIR' \
        'life6-stock-private.sh run FIXTURE_ENV TEST_BINARY OLDER_DIR NEWER_DIR RECEIPT_ROOT' >&2
    exit 64
}

private_network() {
    local links ipv4_routes ipv6_routes
    links=$(ip -o link show | awk -F': ' '{ print $2 }')
    ipv4_routes=$(ip -4 route show)
    ipv6_routes=$(ip -6 route show)
    if [[ "$EUID" == 0 || "$links" != lo || -n "$ipv4_routes" || -n "$ipv6_routes" ]]; then
        printf '%s\n' 'LIFE-6 requires an unprivileged worker in a loopback-only namespace with no routes.' >&2
        exit 65
    fi
    ip -br link show
}

check_pins() {
    local leg=$1 root=$2 pin_leg repo revision status
    while IFS=$'\t' read -r pin_leg repo revision; do
        [[ "$pin_leg" == "$leg" ]] || continue
        [[ $(git -C "$root/$repo" rev-parse HEAD) == "$revision" ]]
        status=$(git -C "$root/$repo" status --porcelain --untracked-files=all) || return 1
        [[ -z "$status" ]]
        printf '%s\t%s\n' "$repo" "$revision"
    done < "$fixture/workspaces.tsv"
}

build_stock() {
    local leg=$1 root artifact work revision exit_receipt
    root=$(realpath -e -- "$2")
    artifact=$(realpath -m -- "$3")
    work=off
    if [[ "$leg" == newer ]]; then
        work="$root/life6.go.work"
        cmp -- "$fixture/newer.go.work" "$work"
        cmp -- "$fixture/newer.go.work.sum" "$work.sum"
    fi
    mkdir -- "$artifact"
    printf -v exit_receipt 'printf "%%s\\n" "$?" > %q' "$artifact/build.exit"
    trap "$exit_receipt" EXIT
    check_pins "$leg" "$root" > "$artifact/source.before.tsv"
    revision=$(awk -F '\t' '$1 == "server" { print $2 }' "$artifact/source.before.tsv")
    local -a stock_go=(env CGO_ENABLED=0 GOENV=off GOFLAGS= GOTOOLCHAIN=local GOWORK="$work"
        GOPROXY=off GONOPROXY=none GOSUMDB=off GOVCS='*:off' go)
    (
        cd -- "$root/server"
        "${stock_go[@]}" list -deps -mod=readonly ./cli/evs > "$artifact/packages.txt"
        "${stock_go[@]}" build -p 1 -mod=readonly -trimpath -buildvcs=true -o "$artifact/evs" ./cli/evs
        "${stock_go[@]}" version -m "$artifact/evs" > "$artifact/build-info.txt"
    ) > "$artifact/build.log" 2>&1
    awk -v revision="$revision" '
        $1 == "path" && $2 == "github.com/urnetwork/server/cli/evs" { path = 1 }
        $1 == "build" && $2 == "vcs.revision=" revision { pin = 1 }
        $1 == "build" && $2 == "vcs.modified=false" { clean = 1 }
        END { exit !(path && pin && clean) }
    ' "$artifact/build-info.txt"
    check_pins "$leg" "$root" > "$artifact/source.after.tsv"
    cmp -- "$artifact/source.before.tsv" "$artifact/source.after.tsv"
    if [[ "$work" != off ]]; then
        cmp -- "$fixture/newer.go.work" "$work"
        cmp -- "$fixture/newer.go.work.sum" "$work.sum"
        (cd -- "$fixture" && sha256sum -- newer.go.work newer.go.work.sum) > "$artifact/workspace.sha256"
    fi
    (cd -- "$artifact" && sha256sum -- evs > binary.sha256)
}

stock_digest() (
    local leg=$2 digest name source_pins
    cd -- "$1" || return 1
    [[ $(cat build.exit) == 0 && -f evs && -x evs ]] || return 1
    source_pins=$(awk -F '\t' -v leg="$leg" '$1 == leg { printf "%s\t%s\n", $2, $3 }' "$fixture/workspaces.tsv") || return 1
    [[ -n "$source_pins" ]] || return 1
    cmp -- source.before.tsv <(printf '%s\n' "$source_pins") || return 1
    cmp -- source.after.tsv source.before.tsv || return 1
    if [[ "$leg" == newer ]]; then
        cmp -- workspace.sha256 <(cd -- "$fixture" && sha256sum -- newer.go.work newer.go.work.sum) || return 1
    fi
    read -r digest name < binary.sha256 || return 1
    [[ "$digest" =~ ^[a-f0-9]{64}$ && "$name" == evs && $(wc -l < binary.sha256) == 1 ]] || return 1
    sha256sum --quiet -c binary.sha256 || return 1
    printf '%s\n' "$digest"
)

run_stock() {
    local fixture_env test_binary older newer receipt_root receipt older_digest newer_digest status=0
    fixture_env=$(realpath -e -- "$1")
    test_binary=$(realpath -e -- "$2")
    older=$(realpath -e -- "$3")
    newer=$(realpath -e -- "$4")
    receipt_root=$(realpath -e -- "$5")
    [[ -f "$fixture_env" && -r "$fixture_env" && -f "$test_binary" && -x "$test_binary" && -d "$receipt_root" ]]
    older_digest=$(stock_digest "$older" older)
    newer_digest=$(stock_digest "$newer" newer)
    [[ "$older_digest" != "$newer_digest" ]]
    receipt=$(mktemp -d -- "$receipt_root/life6-stock.XXXXXXXX")
    sha256sum -- "$test_binary" "$older/evs" "$newer/evs" > "$receipt/binaries.sha256"
    private_network > "$receipt/network.log"
    printf 'LIFE-6 logs in %s\n' "$receipt"

    bash -se -- "$server" "$fixture_env" "$test_binary" "$older" "$older_digest" "$newer" "$newer_digest" "$selector" \
        <<'RUN' > "$receipt/runtime.log" 2>&1 || status=$?
set -euo pipefail
cd -- "$1"
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy URNETWORK_TEST_REAL_VAULT
source "$2"
[[ -z ${URNETWORK_TEST_REAL_VAULT:-} ]]
export WARP_TEST_ENV_FAIL_FAST=1 UR_S12_PUBLIC_SDK=1
source ./test-env.sh
export UR_LIFE6_EVS_OLDER_BINARY="$4/evs" UR_LIFE6_EVS_OLDER_SHA256="$5"
export UR_LIFE6_EVS_NEWER_BINARY="$6/evs" UR_LIFE6_EVS_NEWER_SHA256="$7"
cd sidecare2e
exec timeout --kill-after=15s 10m "$3" -test.v -test.parallel=1 -test.count=1 -test.timeout=9m -test.run "^$8\$"
RUN
    printf '%s\n' "$status" > "$receipt/runtime.exit"
    (( status == 0 )) || return "$status"
    sha256sum --quiet -c "$receipt/binaries.sha256"
    awk -v selector="$selector" '
        $1 == "===" && $2 == "RUN" && $3 == selector { started++ }
        $1 == "---" && $2 == "PASS:" && $3 == selector { passed++ }
        $1 == "---" && $2 == "SKIP:" { skipped++ }
        END {
            printf "LIFE-6 RUN=%d PASS=%d SKIP=%d\n", started, passed, skipped
            exit !(started == 1 && passed == 1 && skipped == 0)
        }
    ' "$receipt/runtime.log" | tee "$receipt/verification.log"
}

case ${1-} in
    build)
        [[ $# == 4 && ( "$2" == older || "$2" == newer ) ]] || usage
        private_network
        build_stock "$2" "$3" "$4"
        ;;
    run)
        [[ $# == 6 ]] || usage
        private_network
        run_stock "$2" "$3" "$4" "$5" "$6"
        ;;
    *) usage ;;
esac
