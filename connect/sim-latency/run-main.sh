#!/usr/bin/env bash

set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
server_root=$(cd -- "$script_dir/../.." && pwd -P)
workspace_root=$(cd -- "$server_root/.." && pwd -P)
source_config=${SIM_LATENCY_SOURCE_CONFIG:-$workspace_root/config/main/sim-latency.yml}
sim_latency_binary=${SIM_LATENCY_BINARY:-}
api_url=${SIM_LATENCY_API_URL:-https://api.bringyour.com}
state_dir=${SIM_LATENCY_STATE_DIR:-$workspace_root/.sim-latency-state}
operator_token_file=${SIM_LATENCY_OPERATOR_TOKEN_FILE:-}
reviewer_token_file=${SIM_LATENCY_REVIEWER_TOKEN_FILE:-}
reviewer_id=${SIM_LATENCY_REVIEWER_ID:-}
first_opens_at=${SIM_LATENCY_FIRST_OPENS_AT:-}
preparation_seconds=${SIM_LATENCY_PREPARATION_SECONDS:-57600}
staging_window_seconds=${SIM_LATENCY_STAGING_WINDOW_SECONDS:-172800}

usage() {
    cat <<'EOF'
Usage:
  run-main.sh staging [--replace-current]
  run-main.sh advance-staging
  run-main.sh staging-worker
  run-main.sh run
  run-main.sh supervise [--once]
  run-main.sh review-v2 --round-id ID --evidence FILE
  run-main.sh status [--epoch N]
  run-main.sh candidate --epoch N
  run-main.sh approve --epoch N --job-id ID --evidence FILE --reason TEXT
  run-main.sh reject --epoch N --job-id ID --evidence FILE --reason TEXT

Required environment for legacy authenticated commands:
  SIM_LATENCY_OPERATOR_TOKEN_FILE  private file containing the operator token

Required environment for review-v2 (no operator token required):
  SIM_LATENCY_REVIEWER_TOKEN_FILE  private, environment/competition/season-scoped reviewer token

Also required for staging-worker and run:
  WARP_IMAGE_DIGEST                exact deployed worker sha256 image identity

Also required for production run/review:
  SIM_LATENCY_REVIEWER_ID          stable agent/operator reviewer identity

Optional environment:
  SIM_LATENCY_API_URL              defaults to https://api.bringyour.com
  SIM_LATENCY_SOURCE_CONFIG        defaults to config/main/sim-latency.yml
  SIM_LATENCY_BINARY               optional absolute prebuilt harness binary
  SIM_LATENCY_STATE_DIR            defaults outside the repositories at
                                    WORKSPACE/.sim-latency-state
  SIM_LATENCY_FIRST_OPENS_AT       RFC3339 start for epoch 1; default is now
  SIM_LATENCY_PREPARATION_SECONDS  delay before later epochs open; default 57600
  SIM_LATENCY_STAGING_WINDOW_SECONDS
                                    staging admission window; default 172800
  SIM_LATENCY_AUTOMATION_ENABLED   must be exactly true for v2 supervise
  SIM_LATENCY_SUPERVISOR_ID        stable fenced environment/season owner
  SIM_LATENCY_WORKER_COMMAND       absolute prebuilt trusted worker launcher
  SIM_LATENCY_WORKER_SHA256        pinned worker launcher digest
  SIM_LATENCY_PREPARE_COMMAND      absolute trusted runtime propagation adapter
  SIM_LATENCY_PREPARE_SHA256       pinned propagation/qualification adapter digest
  SIM_LATENCY_REVIEW_COMMAND       qualified isolated frozen-policy review broker
  SIM_LATENCY_REVIEW_SHA256        pinned review broker digest
  SIM_LATENCY_REVIEWER_TOKEN_FILE  scoped reviewer token, never sent to the broker
  SIM_LATENCY_BUILD_COMMAND        qualified isolated source-build/test broker
  SIM_LATENCY_BUILD_SHA256         pinned source-build/test broker digest

V2 supervise uses a durable database lease and the frozen closing policy.
The elected-winner policy invokes qualified review/build brokers automatically.
Missing runtime propagation/readiness leaves preparation_blocked. It
never calls legacy promote --no-winner for a provisional reward winner.

Current epoch-one to epoch-two operator plan (optional intake-first release is
PREPARED / NOT LIVE until independently qualified and deployed): finish epoch
one unchanged on its existing host, rules, shared baseline and R=9; drain all
accepted jobs and approved audited recoveries, then seal the final ranking.
Frozen genuine Qwen/Gemma review remains mandatory alongside an explicit
persisted manual handoff stop before source/config publication. Use all ten
private source clones, exact accepted patches/commits, stale-ref guards and
restart-safe source-first/config-last publication, including no-winner carry.
Open a full seven-day epoch-two intake window only after actual handoff; do not
backdate it to a preparation reservation. Intake-only source grants never prove
runtime readiness or a scoring baseline. Grading requires the actual runtime
quorum/grading activation and immutable fresh same-round baseline. See the
prepared handoff checklist and source-index status rules in RUN-MAIN.md.

Exit 20 means a legacy production candidate is waiting for the mandatory honesty and
safety review documented in RUN-MAIN.md. Legacy staging automatically names the best
placeable winner (or no winner) after close and drain, with no takeover margin
or statistical-significance requirement. Its named winner needs a separate
manual staging review for Apex approval; staging never promotes source.
EOF
}

case ${1:-} in
    -h|--help|help)
        usage
        exit 0
        ;;
esac

fail() {
    printf 'run-main.sh: %s\n' "$*" >&2
    exit 1
}

require_command() {
    command -v "$1" >/dev/null 2>&1 || fail "required command is unavailable: $1"
}

private_regular_file() {
    local path=$1
    [[ -f $path && ! -L $path && -s $path ]] || return 1
    local mode
    mode=$(stat -c '%a' -- "$path" 2>/dev/null || stat -f '%Lp' -- "$path") || return 1
    [[ $mode =~ ^[0-7]+$ ]] || return 1
    (( (8#$mode & 0077) == 0 ))
}

remove_candidate_directory() {
    local epoch=$1
    local path=$2
    local base
    base=$(basename -- "$path")
    [[ $path == /* && $path != / && -d $path && ! -L $path &&
        $base == sim-latency-review-epoch-$epoch-* ]] ||
        fail "refusing to remove an unauthenticated candidate directory: $path"
    rm -rf -- "$path"
}

main_environment() {
    export WARP_HOME=${WARP_HOME:-$workspace_root}
    export WARP_HOST=${WARP_HOST:-$(hostname -s)}
    export WARP_BLOCK=${WARP_BLOCK:-sim}
    export WARP_SERVICE=${WARP_SERVICE:-sim}
    export WARP_VERSION=${WARP_VERSION:-0.0.0-local}
    export WARP_ENV=main
    export WARP_DOMAIN=${WARP_DOMAIN:-bringyour.com}
    export BRINGYOUR_POSTGRES_HOSTNAME=${BRINGYOUR_POSTGRES_HOSTNAME:-127.0.0.1}
    export BRINGYOUR_REDIS_HOSTNAME=${BRINGYOUR_REDIS_HOSTNAME:-127.0.0.1}
}

sim_binary() {
    local goos goarch binary
    if [[ -n $sim_latency_binary ]]; then
        [[ $sim_latency_binary == /* && -f $sim_latency_binary && ! -L $sim_latency_binary && -x $sim_latency_binary ]] ||
            fail "SIM_LATENCY_BINARY must be an absolute regular executable"
        printf '%s\n' "$sim_latency_binary"
        return
    fi
    goos=$(go env GOOS)
    goarch=$(go env GOARCH)
    binary=$script_dir/build/$goos/$goarch/sim-latency
    if [[ ! -x $binary ]]; then
        make -C "$script_dir" build >&2
    fi
    printf '%s\n' "$binary"
}

verify_staging_source() {
    local record
    record=$("$(sim_binary)" staging-source-check --epoch=0 \
        --source-config="$source_config" --repos-root="$workspace_root")
    jq -e --argjson repositories '["server","connect","sdk","proxy","glog","goidenticons","userwireguard","sn","warp","gvisor","sidecar","operator-core"]' '
        . as $record |
        .schema == 1 and .epoch == 0 and .branch == "sim-latency-staging" and
        (.repositories | type == "object") and
        ((.repositories | keys) == ($repositories | sort)) and
        ($repositories | all(. as $repository |
            $record.repositories[$repository] | type == "string" and test("^[0-9a-f]{40}$")))
        ' <<<"$record" >/dev/null ||
        fail "staging source check returned an invalid identity"
    write_evidence "staging-source.json" "$record"
}

latest_source_epoch() {
    awk '
        /^[[:space:]]*- epoch:[[:space:]]*[0-9]+[[:space:]]*$/ { epoch = $3 }
        END {
            if (epoch == "") exit 1
            print epoch
        }
    ' "$source_config" || fail "cannot read the latest source epoch from $source_config"
}

# Credentials are selected by the command's authority, never by a caller body.
authenticated_api_request() {
    local token_file=$1 role=$2 method=$3 path=$4 body=${5:-}
    local token
    private_regular_file "$token_file" ||
        fail "$role token must be a nonempty regular file with mode 0600 or stricter"
    token=$(tr -d '\r\n' < "$token_file")
    [[ -n $token ]] || fail "$role token file is empty"
    if [[ -n $body ]]; then
        printf 'header = "Authorization: Bearer %s"\n' "$token" |
            curl --silent --show-error --fail-with-body --config - \
                --request "$method" --header 'Content-Type: application/json' \
                --data-binary "$body" "$api_url$path"
    else
        printf 'header = "Authorization: Bearer %s"\n' "$token" |
            curl --silent --show-error --fail-with-body --config - \
                --request "$method" "$api_url$path"
    fi
}

api_request() {
    authenticated_api_request "$operator_token_file" operator "$@"
}

write_evidence() {
    local name=$1
    local content=$2
    local path=$state_dir/$name
    local temporary
    temporary=$(mktemp "$state_dir/.evidence.XXXXXX")
    chmod 0600 "$temporary"
    printf '%s\n' "$content" > "$temporary"
    mv -f -- "$temporary" "$path"
}

wait_until() {
    local target=$1 target_seconds now_seconds delay
    target_seconds=$(date -u -d "$target" '+%s') || fail "invalid wait timestamp: $target"
    while true; do
        now_seconds=$(date -u '+%s')
        (( now_seconds >= target_seconds )) && return
        delay=$((target_seconds - now_seconds))
        (( delay > 30 )) && delay=30
        sleep "$delay"
    done
}

create_round() {
    local epoch=$1
    local opens_at closes_at request response
    if [[ $epoch == 1 && -n $first_opens_at ]]; then
        opens_at=$first_opens_at
    else
        opens_at=$(date -u -d "+$preparation_seconds seconds" '+%Y-%m-%dT%H:%M:%SZ')
    fi
    opens_at=$(date -u -d "$opens_at" '+%Y-%m-%dT%H:%M:%SZ') ||
        fail "round open time is not RFC3339-compatible: $opens_at"
    local opens_seconds
    opens_seconds=$(date -u -d "$opens_at" '+%s')
    closes_at=$(date -u -d "@$((opens_seconds + 604800))" '+%Y-%m-%dT%H:%M:%SZ')
    request=$(jq -cn --arg opens "$opens_at" --arg closes "$closes_at" \
        '{opens_at:$opens, closes_at:$closes, reveal_at:$closes}')
    response=$(api_request POST /competition/generate-round "$request")
    jq -e --argjson epoch "$epoch" \
        '.epoch == $epoch and .staging == false and .opens_at != null and .closes_at != null and .round_id != null' \
        <<<"$response" >/dev/null || fail "generate-round returned an invalid epoch $epoch record"
    write_evidence "epoch-$epoch-round.json" "$response"
    printf '%s\n' "$response"
}

staging_round() {
    local replace_current=$1
    local info response status request epoch
    verify_staging_source
    info=$(api_request GET /competition/info)
    if [[ $(jq -r '.active_round.epoch // 0' <<<"$info") != 0 ]]; then
        fail "the production season has started; staging is no longer available"
    fi
    response=$(jq -c '.staging_round // empty' <<<"$info")
    status=$(jq -r '.status // empty' <<<"$response")
    if [[ -z $response || $status == finalized || $replace_current == true ]]; then
        [[ $staging_window_seconds =~ ^[0-9]+$ ]] &&
            (( 60 <= staging_window_seconds && staging_window_seconds <= 604800 )) ||
            fail "SIM_LATENCY_STAGING_WINDOW_SECONDS must be in 60..604800"
        request=$(jq -cn --argjson replace "$replace_current" \
            --argjson window "$staging_window_seconds" \
            'now as $opens | ($opens + $window) as $closes | {
                opens_at:($opens | todateiso8601),
                closes_at:($closes | todateiso8601),
                reveal_at:($closes | todateiso8601),
                replace_current:$replace
            }')
        response=$(api_request POST /competition/generate-staging-round "$request")
    elif [[ $status != scheduled && $status != open && $status != grading ]]; then
        fail "current staging epoch has unsupported status: $status"
    fi
    jq -e '.epoch >= 0 and .staging == true and (.status == "scheduled" or .status == "open" or .status == "grading") and .round_id != null' \
        <<<"$response" >/dev/null || fail "API returned an invalid staging-round record"
    epoch=$(jq -er '.epoch' <<<"$response")
    write_evidence "staging-epoch-$epoch-round.json" "$response"
    printf '%s\n' "$response" | jq .
}

run_staging_worker() {
    local info epoch status opens_at
    info=$(api_request GET /competition/info)
    [[ $(jq -r '.active_round // empty' <<<"$info") == "" ]] ||
        fail "the production era has started; use run-main.sh run"
    epoch=$(jq -er '.staging_round.epoch' <<<"$info") || fail "there is no current staging epoch"
    status=$(jq -er '.staging_round.status' <<<"$info")
    case $status in
        scheduled|open|grading)
            opens_at=$(jq -er '.staging_round.opens_at' <<<"$info")
            run_worker staging "$epoch" "$opens_at"
            ;;
        finalized)
            return 0
            ;;
        *)
            fail "API returned unknown staging status: $status"
            ;;
    esac
    info=$(api_request GET /competition/info)
    [[ $(jq -r '.staging_round.status // empty' <<<"$info") == finalized ]] ||
        fail "staging worker exited before the epoch finalized"
}

close_staging_round() {
    local info response status opens_at
    info=$(api_request GET /competition/info)
    [[ $(jq -r '.active_round // empty' <<<"$info") == "" ]] ||
        fail "the production era has started; staging cannot be advanced"
    status=$(jq -er '.staging_round.status' <<<"$info") || fail "there is no current staging epoch"
    if [[ $status == scheduled ]]; then
        opens_at=$(jq -er '.staging_round.opens_at' <<<"$info")
        wait_until "$opens_at"
        status=open
    fi
    case $status in
        open)
            response=$(api_request POST /competition/close-staging-round)
            ;;
        grading|finalized)
            response=$(jq -c '.staging_round' <<<"$info")
            ;;
        *)
            fail "current staging epoch cannot be closed from status: $status"
            ;;
    esac
    jq -e '.staging == true and (.status == "grading" or .status == "finalized")' \
        <<<"$response" >/dev/null || fail "close-staging-round returned an invalid state"
    write_evidence "staging-close.json" "$response"
}

advance_staging() {
    preflight_worker staging
    close_staging_round
    run_staging_worker
    staging_round false
}

review_json() {
    local epoch=$1
    local action=${2:-next}
    shift 2 || true
    "$(sim_binary)" epoch-review --epoch="$epoch" "$action" "$@"
}

present_candidate_or_promote_no_winner() {
    local epoch=$1
    local result status winner
    result=$(review_json "$epoch" next)
    status=$(jq -er '.state.status' <<<"$result")
    case $status in
        pending_review)
            write_evidence "epoch-$epoch-review.json" "$result"
            printf '%s\n' "$result"
            printf '\nEpoch %d is paused for mandatory honesty review. See RUN-MAIN.md.\n' "$epoch" >&2
            return 20
            ;;
        finalized)
            winner=$(jq -r '.state.winner_job_id // empty' <<<"$result")
            if [[ -n $winner ]]; then
                fail "epoch $epoch is finalized with winner $winner but its source promotion is absent"
            fi
            "$(sim_binary)" promote --epoch="$epoch" --no-winner \
                --source-config="$source_config" --repos-root="$workspace_root"
            ;;
        evaluating)
            fail "epoch $epoch worker exited while accepted submissions remain nonterminal"
            ;;
        *)
            fail "epoch $epoch returned unknown review state: $status"
            ;;
    esac
}

build_worker() {
    local worker=$state_dir/bin/competitionworker
    [[ "$(GOTOOLCHAIN=local go env GOVERSION)" == go1.27.4 ]] || fail "competition worker build requires Go 1.27.4 on PATH"
    mkdir -p "$state_dir/bin"
    GOTOOLCHAIN=local go build -trimpath -buildvcs=true -o "$worker" "$server_root/cli/competitionworker"
    chmod 0500 "$worker"
    printf '%s\n' "$worker"
}

invoke_worker() {
    local worker=$1
    shift
    sudo -n --preserve-env=WARP_HOME,WARP_HOST,WARP_BLOCK,WARP_SERVICE,WARP_VERSION,WARP_ENV,WARP_DOMAIN,BRINGYOUR_POSTGRES_HOSTNAME,BRINGYOUR_REDIS_HOSTNAME,BRINGYOUR_MINIO_HOSTNAME,WARP_IMAGE_DIGEST \
        "$worker" "$@"
}

preflight_worker() {
    local era=$1
    local worker
    worker=$(build_worker)
    printf '%s evaluator preflight is checking containment and control-plane access before admission closes.\n' \
        "$era" >&2
    invoke_worker "$worker" --check --worker_id="sim-latency-$era-preflight"
}

run_worker() {
    local era=$1
    local epoch=$2
    local opens_at=$3
    local worker
    worker=$(build_worker)
    printf '%s epoch %d opens at %s. The worker heartbeat starts now; claims wait for the open boundary.\n' \
        "$era" "$epoch" "$opens_at" >&2
    invoke_worker "$worker" --worker_id="sim-latency-$era-epoch-$epoch"
}

run_season() {
    local source_epoch epoch info active_epoch status opens_at
    while true; do
        source_epoch=$(latest_source_epoch)
        if (( source_epoch >= 6 )); then
            printf 'All six sim-latency epochs are finalized and promoted.\n'
            return 0
        fi
        epoch=$((source_epoch + 1))
        info=$(api_request GET /competition/info)
        active_epoch=$(jq -r '.active_round.epoch // 0' <<<"$info")
        if (( active_epoch > epoch )); then
            fail "API active epoch $active_epoch is ahead of source ledger epoch $source_epoch"
        fi
        if (( active_epoch < epoch )); then
            create_round "$epoch" >/dev/null
            info=$(api_request GET /competition/info)
            active_epoch=$(jq -r '.active_round.epoch // 0' <<<"$info")
        fi
        (( active_epoch == epoch )) || fail "API did not activate expected epoch $epoch"
        status=$(jq -er '.active_round.status' <<<"$info")
        case $status in
            scheduled|open|grading)
                opens_at=$(jq -er '.active_round.opens_at' <<<"$info")
                run_worker production "$epoch" "$opens_at"
                present_candidate_or_promote_no_winner "$epoch" || return $?
                ;;
            finalized)
                present_candidate_or_promote_no_winner "$epoch" || return $?
                ;;
            canceled)
                fail "epoch $epoch was canceled; operator resolution is required"
                ;;
            *)
                fail "API returned unknown epoch status: $status"
                ;;
        esac
    done
}

# The v2 process is built/resolved once and reconciles database state. It never
# rebuilds binaries per poll. The adopted flow dispatches its bounded reviewer.
run_supervisor() {
    [[ ${SIM_LATENCY_AUTOMATION_ENABLED:-false} == true ]] ||
        fail "v2 automation is disabled; prospectively approved policy and explicit enablement are required"
    [[ -n ${SIM_LATENCY_SUPERVISOR_ID:-} && -n ${SIM_LATENCY_WORKER_COMMAND:-} &&
       -n ${SIM_LATENCY_WORKER_SHA256:-} && -n ${SIM_LATENCY_PREPARE_COMMAND:-} &&
       -n ${SIM_LATENCY_PREPARE_SHA256:-} ]] ||
        fail "v2 requires a supervisor owner and pinned worker/preparation integrations"
    local arguments=()
    if [[ -n ${SIM_LATENCY_REVIEW_COMMAND:-} ]]; then
        [[ -n ${SIM_LATENCY_REVIEW_SHA256:-} && -n $reviewer_token_file &&
           -n ${SIM_LATENCY_BUILD_COMMAND:-} && -n ${SIM_LATENCY_BUILD_SHA256:-} ]] ||
            fail "automatic winner review requires pinned review/build brokers and a scoped reviewer token"
        arguments+=(--review-command="$SIM_LATENCY_REVIEW_COMMAND" --review-sha256="$SIM_LATENCY_REVIEW_SHA256"
            --reviewer-token-file="$reviewer_token_file" --review-api-url="$api_url"
            --build-command="$SIM_LATENCY_BUILD_COMMAND" --build-sha256="$SIM_LATENCY_BUILD_SHA256")
    fi
    if [[ ${1:-} == --once ]]; then
        arguments+=(--once)
        shift
    fi
    [[ $# == 0 ]] || fail "supervise accepts only --once"
    # macOS's bash 3.2 takes an empty array for an unset one under set -u
    exec "$(sim_binary)" supervise --enable-automation \
        --owner-id="$SIM_LATENCY_SUPERVISOR_ID" --state-dir="$state_dir" \
        --worker-command="$SIM_LATENCY_WORKER_COMMAND" --worker-sha256="$SIM_LATENCY_WORKER_SHA256" \
        --prepare-command="$SIM_LATENCY_PREPARE_COMMAND" --prepare-sha256="$SIM_LATENCY_PREPARE_SHA256" \
        --source-config="$source_config" --repos-root="$workspace_root" ${arguments[@]+"${arguments[@]}"}
}

# The authenticated reviewer principal supplies identity; the structured body
# contains exact evidence, disposition and expected revision, never a picked replacement.
review_v2() {
    local round_id= evidence=
    while (( $# )); do
        case $1 in
            --round-id) round_id=${2:-}; shift 2 ;;
            --evidence) evidence=${2:-}; shift 2 ;;
            *) fail "review-v2 accepts only --round-id and --evidence" ;;
        esac
    done
    [[ $round_id =~ ^[0-9a-f-]{36}$ ]] || fail "review-v2 requires an exact round id"
    private_regular_file "$evidence" || fail "review-v2 evidence must be a private nonempty regular file"
    local body
    body=$(jq -ce 'type == "object" and .expected_revision >= 1 and (.findings | length == 6)' "$evidence") ||
        fail "review-v2 requires the complete structured review request"
    body=$(jq -c . "$evidence")
    authenticated_api_request "$reviewer_token_file" reviewer POST "/competition/v2/rounds/$round_id/reviews" "$body"
}

parse_review_arguments() {
    epoch=
    job_id=
    evidence=
    reason=
    while (( $# )); do
        case $1 in
            --epoch) epoch=${2:-}; shift 2 ;;
            --job-id) job_id=${2:-}; shift 2 ;;
            --evidence) evidence=${2:-}; shift 2 ;;
            --reason) reason=${2:-}; shift 2 ;;
            *) fail "unknown argument: $1" ;;
        esac
    done
}

decide_candidate() {
    local decision=$1
    shift
    parse_review_arguments "$@"
    [[ $epoch =~ ^[1-6]$ ]] || fail "--epoch must be in 1..6"
    [[ -n $job_id && -n $reason ]] || fail "--job-id and --reason are required"
    private_regular_file "$evidence" ||
        fail "--evidence must be a private nonempty regular JSON file"
    [[ -n $reviewer_id ]] || fail "SIM_LATENCY_REVIEWER_ID is required"

    local pending pending_job candidate_dir result status
    pending=$(review_json "$epoch" next)
    pending_job=$(jq -er '.state.candidate.job_id' <<<"$pending")
    [[ $pending_job == "$job_id" ]] ||
        fail "job $job_id is not the current ranked candidate $pending_job"
    candidate_dir=$(jq -er '.candidate_directory' <<<"$pending")

    result=$(review_json "$epoch" "$decision" --job-id="$job_id" \
        --reviewer="$reviewer_id" --reason="$reason" --evidence="$evidence")
    status=$(jq -er '.state.status' <<<"$result")
    write_evidence "epoch-$epoch-$decision-$job_id.json" "$result"
    if [[ $decision == approve ]]; then
        [[ $status == finalized ]] || fail "approval did not finalize epoch $epoch"
        "$(sim_binary)" promote --epoch="$epoch" --winner="$candidate_dir" \
            --winner-job-id="$job_id" --source-config="$source_config" \
            --repos-root="$workspace_root"
    elif [[ $status == finalized ]]; then
        "$(sim_binary)" promote --epoch="$epoch" --no-winner \
            --source-config="$source_config" --repos-root="$workspace_root"
	elif [[ $status == pending_review ]]; then
		remove_candidate_directory "$epoch" "$candidate_dir"
		printf '%s\n' "$result"
		printf '\nEpoch %d advanced to the next candidate; run candidate --epoch %d to materialize it.\n' \
			"$epoch" "$epoch" >&2
		return 20
    else
        fail "rejection returned unexpected review state: $status"
    fi
    remove_candidate_directory "$epoch" "$candidate_dir"
    run_season
}

status_command() {
    local epoch=${1:-}
    local info
    info=$(api_request GET /competition/info)
    printf '%s\n' "$info" | jq .
    if [[ -n $epoch ]]; then
        review_json "$epoch" next | jq .
    fi
}

require_command curl
require_command date
require_command git
require_command go
require_command hostname
require_command jq
require_command make
require_command sudo
require_command stat
require_command uname
case $(uname -s) in
    Darwin)
        require_command /usr/bin/lockf
        state_lock_command=(/usr/bin/lockf -s -t 0 8)
        ;;
    Linux)
        require_command flock
        state_lock_command=(flock -n 8)
        ;;
    *)
        fail "this platform has no supported state lock primitive"
        ;;
esac
[[ -f $source_config ]] || fail "source config is absent: $source_config"
umask 077
mkdir -p "$state_dir"
chmod 0700 "$state_dir"
command=${1:-}
shift || true
if [[ $command != supervise && $command != review-v2 ]]; then
    state_lock_path=$state_dir/RUN-MAIN.lock
    [[ ! -L $state_lock_path && ( ! -e $state_lock_path || -f $state_lock_path ) ]] ||
        fail "state lock path must be a regular file: $state_lock_path"
    # Keep the legacy lifetime lock on fd8; the enclosing suite owns fd9.
    # V2 scheduling uses a fenced database lease and review uses API revision
    # guards. Neither may hold or wait on this season-long legacy shell lock.
    exec 8>>"$state_lock_path"
    "${state_lock_command[@]}" || fail "another RUN-MAIN process holds $state_lock_path"
fi
main_environment

case $command in
    staging)
        replace_current=false
        if [[ ${1:-} == --replace-current ]]; then
            replace_current=true
            shift
        fi
        [[ $# == 0 ]] || fail "staging accepts only --replace-current"
        staging_round "$replace_current"
        ;;
    staging-worker)
        [[ $# == 0 ]] || fail "staging-worker takes no arguments"
        run_staging_worker
        ;;
    advance-staging)
        [[ $# == 0 ]] || fail "advance-staging takes no arguments"
        verify_staging_source
        advance_staging
        ;;
    run)
        [[ $# == 0 ]] || fail "run takes no arguments"
        [[ -n $reviewer_id ]] || fail "SIM_LATENCY_REVIEWER_ID is required"
        run_season
        ;;
    supervise)
        run_supervisor "$@"
        ;;
    review-v2)
        review_v2 "$@"
        ;;
    status)
        epoch=
        if [[ ${1:-} == --epoch ]]; then
            epoch=${2:-}
            shift 2
        fi
        [[ $# == 0 ]] || fail "status accepts only --epoch N"
        status_command "$epoch"
        ;;
    candidate)
        parse_review_arguments "$@"
        [[ $epoch =~ ^[1-6]$ ]] || fail "--epoch must be in 1..6"
        [[ -z $job_id && -z $evidence && -z $reason ]] || fail "candidate accepts only --epoch N"
        review_json "$epoch" next
        ;;
    approve|reject)
        decide_candidate "$command" "$@"
        ;;
    -h|--help|help)
        usage
        ;;
    *)
        usage >&2
        exit 2
        ;;
esac
