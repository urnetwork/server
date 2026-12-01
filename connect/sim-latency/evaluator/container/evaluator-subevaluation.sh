#!/usr/bin/env bash

# Prospective private worker-to-Compose evaluator for protocol v1.
# Submission bytes choose only the canonical patch. Every image, command,
# resource ceiling, mount, and artifact name below is evaluator-owned.
# This release measures the source graph of twelve repositories, the ten with
# sidecar and operator-core, and accepts only a request whose frozen policy
# names sidecar/1.

set -Eeuo pipefail
umask 077
export LANG=C LC_ALL=C

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
readonly COMPOSE_FILE="$SCRIPT_DIR/compose.yml"
readonly BUILD_SUBMISSION="$SCRIPT_DIR/build-submission.sh"
readonly PREPARE_EVALUATION_SOURCE="$SCRIPT_DIR/prepare-evaluation-source.sh"
readonly RESOURCE_BOUNDARY="$SCRIPT_DIR/resource-boundary.sh"
readonly NETWORK_BOUNDARY="$SCRIPT_DIR/network-boundary.sh"
readonly DOCKER_ID_MAP="$SCRIPT_DIR/docker-id-map.sh"
readonly HASH_LOCAL_MOUNT="$SCRIPT_DIR/hash-local-mount.sh"
readonly RETAIN_FAILURE_EVIDENCE="$SCRIPT_DIR/retain-failure-evidence.sh"
readonly POSTGRES_INIT="$SCRIPT_DIR/postgres-init.sh"
readonly TIMEOUT_BUDGET="$SCRIPT_DIR/timeout-budget.sh"
# Only a prospective agent supplies this all-or-none authenticated scope. Old
# releases and unscoped evaluations keep their exact Docker/Compose arguments.
source "$SCRIPT_DIR/subevaluation-ownership.sh"
subevaluation_ownership_init
[[ "$subevaluation_scoped" = true ]] || { printf 'private evaluation requires authenticated agent ownership scope\n' >&2; exit 2; }
readonly EMPTY_PATCH_SHA256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
readonly MAX_REQUEST_BYTES=$((2 * 1024 * 1024))
readonly MAX_PROVIDERS_BYTES=$((1024 * 1024 * 1024))
readonly MAX_BUILD_LOG_BYTES=$((4 * 1024 * 1024))
readonly EVIDENCE_WORK_LIMIT=5g
readonly EVIDENCE_WORK_BYTES=5368709120

# Season-frozen container ceilings. Host qualification verifies that their sum
# plus the host reserve fits the physical box.
readonly RUNNER_MEMORY_LIMIT=72g
readonly RUNNER_MEMORY_BYTES=77309411328
readonly RUNNER_PIDS_LIMIT=65536
readonly RUNNER_TMP_LIMIT=2g
readonly RUNNER_WORK_LIMIT=8g
readonly MIGRATOR_MEMORY_LIMIT=4g
readonly MIGRATOR_PIDS_LIMIT=4096
readonly MIGRATOR_TMP_LIMIT=1g
readonly POSTGRES_MEMORY_LIMIT=16g
readonly POSTGRES_MEMORY_BYTES=17179869184
readonly POSTGRES_PIDS_LIMIT=4096
readonly POSTGRES_DATA_LIMIT=12g
readonly POSTGRES_MAX_CONNECTIONS=512
readonly POSTGRES_SHARED_BUFFERS=2GB
readonly REDIS_MEMORY_LIMIT=8g
readonly REDIS_MEMORY_BYTES=8589934592
readonly REDIS_PIDS_LIMIT=4096
readonly REDIS_DATA_LIMIT=6g
readonly REDIS_MAX_CLIENTS=32768
readonly REDIS_TCP_BACKLOG=65535
readonly SCORER_MEMORY_LIMIT=4g
readonly SCORER_MEMORY_BYTES=4294967296
readonly SCORER_PIDS_LIMIT=1024
readonly SCORER_TMP_LIMIT=1g
readonly EVALUATION_NOFILE=1048576
readonly ACTIVE_EVALUATION_MEMORY_BYTES=103079215104
readonly MINIMUM_MANAGEMENT_MEMORY_RESERVE_BYTES=25769803776

request_path=""
result_path=""
artifact_dir=""
work_dir=""
active_project=""
active_compose_env=""
active_sampler_pid=""
active_work_mount=""
active_build_log_pid=""
active_build_log_pipe=""
active_source_root=""
cleanup_complete=false
failure_line=0
worker_uid="$(id -u)"
worker_gid="$(id -g)"

log() { printf '[competition-evaluator] %s\n' "$*" >&2; }
die() {
    failure_line="${BASH_LINENO[0]:-0}"
    log "ERROR: $*"
    exit 1
}
require_command() { command -v "$1" >/dev/null 2>&1 || die "required command missing: $1"; }
sha256_file() { sha256sum "$1" | awk '{print $1}'; }
file_bytes() { stat -c '%s' "$1"; }

# The caller is already trusted; authenticate the fixed helper before executing
# it so a writable helper cannot grant itself release authority after launch.
submission_builder_identity() {
    local current="$SCRIPT_DIR/submission-builder-identity.sh" owner permissions
    [[ -f "$current" && -x "$current" && ! -L "$current" ]] || return 1
    while :; do
        [[ ! -L "$current" ]] || return 1
        owner="$(stat -c %u "$current")" || return 1
        permissions="$(stat -c %a "$current")" || return 1
        [[ "$owner" == 0 && "$permissions" =~ ^[0-7]{3,4}$ ]] || return 1
        (( (8#$permissions & 8#022) == 0 )) || return 1
        [[ "$current" != / ]] || break
        current="$(dirname "$current")"
        [[ -d "$current" ]] || return 1
    done
    "$SCRIPT_DIR/submission-builder-identity.sh"
}

# Refuse mismatched image capability before any baseline control runs. The
# preparer authenticated this optional field against the raw image source lock.
validate_prepared_source_identity() {
    jq -e --arg base_image_id "$base_image_id" --arg base_sha "$base_sha" \
        --argjson source_epoch "$source_epoch" --arg path_base "$patch_path_base" \
        --argjson staging "$staging" --arg branch "$source_branch" \
        '.schema == 1 and .kind == "sim-latency-evaluation-source" and
         .temporary == true and .base_image_id == $base_image_id and
         .base_sha == $base_sha and .source_epoch == $source_epoch and
         .branch == $branch and ((.staging // false) == $staging) and .candidate_patch_sha256 == null and
         ((.candidate_path_base // "") == "" or .candidate_path_base == "mono_root_v1") and
         ($path_base == "" or ($path_base == "mono_root_v1" and .candidate_path_base == $path_base))' \
        <<<"$1" >/dev/null
}

# Legacy requests retain their exact three-key policy. A broad policy must
# explicitly select the one qualified repository-relative path convention.
validate_worker_request_schema() {
    local request_keys='["api_image_digest","artifact_directory","attempt","base_sha","competition_id","config_local_directory","evaluation_policy","evaluator_image_digest","job_id","patch_path","patch_policy","patch_sha256","providers_path","providers_sha256","round_baseline_path","round_baseline_sha256","round_id","round_seed_hex","schema","scorer_version","source_epoch","vault_local_directory","worker_image_digest"]'
    local patch_policy_keys='["allowed_paths","forbidden_paths","max_patch_bytes"]'
    local evaluation_policy_keys='["announce_timeout_ms","api_port","arrivals_per_minute","client_pool_size","client_warmup_timeout_ms","config_local_sha256","duration_ms","exchange_hosts","fleet_shards","hardware_id","host_qualification_sha256","impairment_enabled","pipeline_interval_ms","prewarm_ms","provider_count","quality_window_size","queue_limit","ramp_ms","replicates","request_timeout_ms","score_timeout_seconds","scorer_sha256","settle_ms","simulator_sha256","site_listen","source_graph_policy","takeover_margin","test_timeout_ms","vault_local_sha256"]'
    jq -e \
        --argjson request_keys "$request_keys" \
        --argjson patch_policy_keys "$patch_policy_keys" \
        --argjson evaluation_policy_keys "$evaluation_policy_keys" \
        'type == "object" and (.schema == 1) and
         ((keys - ["staging"] | sort) == $request_keys) and
         ((has("staging") | not) or (.staging | type == "boolean")) and
         (if .staging == true then .evaluation_policy.takeover_margin == 0 and (.evaluation_policy | has("work_coverage_policy") | not) else true end) and
         (.evaluation_policy | type == "object" and .source_graph_policy == "sidecar/1") and
         (.patch_policy | type == "object" and
           (if has("path_base") then
              ((keys | sort) == ($patch_policy_keys + ["path_base"] | sort)) and
              .path_base == "mono_root_v1"
            else (keys | sort) == $patch_policy_keys end)) and
         (.evaluation_policy | type == "object" and
           ((keys | sort) == ($evaluation_policy_keys + (if has("g2_volume_policy") then ["g2_volume_policy"] else [] end) + (if has("work_coverage_policy") then ["work_coverage_policy"] else [] end) | sort)) and
           ((has("g2_volume_policy") | not) or .g2_volume_policy == "minimum-work/1") and
           ((has("work_coverage_policy") | not) or (.g2_volume_policy == "minimum-work/1" and (.work_coverage_policy | type == "object" and .kind == "seeded-crawl-coverage/v1" and
             (keys | sort) == ["kind","minimum_byte_coverage_ratio","minimum_page_coverage_ratio"] and
             all(.minimum_page_coverage_ratio,.minimum_byte_coverage_ratio; type == "number" and isfinite and . > 0 and . < 1))))) and
         .scorer_version == (if .evaluation_policy.work_coverage_policy != null then "sim-latency-score/3" elif .evaluation_policy.g2_volume_policy == "minimum-work/1"
                             then "sim-latency-score/2" else "sim-latency-score/1" end)' \
        "$1" >/dev/null
}

# Derive helper names from the independently pinned host validator, never
# from candidate code or a caller-selected path list.
authenticate_work_coverage_patch_policy() {
    local request="$1" coverage_present
    coverage_protected_paths_json=""
    coverage_present="$(jq -r '.evaluation_policy | if type == "object" then has("work_coverage_policy") else error("evaluation policy is missing") end' "$request")" || die "frozen evaluation policy is unreadable"
    if [ "$coverage_present" = false ]; then
        return 0
    fi
    [ "$coverage_present" = true ] || die "frozen evaluation policy is ambiguous"
    submission_builder_identity >/dev/null || die "trusted coverage validator identity is unavailable"
    coverage_protected_paths_json="$("$SCRIPT_DIR/competitionpatch" --work-coverage-protected-paths)" ||
        die "trusted coverage helper census is unavailable"
    jq -e --argjson helpers "$coverage_protected_paths_json" '
        . as $request |
        (if ($request.patch_policy.path_base // "") == "mono_root_v1" then "server/" else "" end) as $prefix |
        ($helpers | type == "object" and (keys | sort) == ["kind","paths","schema"] and
         .schema == 1 and .kind == "seeded-crawl-coverage-protected-helpers/v1" and
         (.paths | type == "array" and length == 6 and (unique | length == 6) and
          all(.[]; type == "string" and test("^(controller|model)/competition_[a-z0-9_]+[.]go$")))) and
        ($request.evaluation_policy.g2_volume_policy == "minimum-work/1") and
        ($request.evaluation_policy.work_coverage_policy ==
          {kind:"seeded-crawl-coverage/v1",minimum_page_coverage_ratio:0.95,minimum_byte_coverage_ratio:0.95}) and
        all($helpers.paths[]; . as $path |
          ($request.patch_policy.forbidden_paths | index($prefix + $path)) != null) and
        ($request.patch_policy.forbidden_paths | index($prefix + "connect/sim-latency/**")) != null
    ' "$request" >/dev/null || die "frozen coverage patch policy omits its fixed trusted helper census"
}

local_tree_sha256() {
    "$HASH_LOCAL_MOUNT" "$1"
}

authenticate_local_mounts() {
    [ "$(local_tree_sha256 "$config_local_directory")" = "$config_local_sha256" ] ||
        die "direct config/local content does not match the frozen digest"
    [ "$(local_tree_sha256 "$vault_local_directory")" = "$vault_local_sha256" ] ||
        die "direct vault/local content does not match the frozen digest"
}

# This host admits one evaluator attempt at a time. Failed cleanup must block
# the next allocation rather than accumulating containers or evidence charges.
# Inspection only: recovery of any leftover resources requires the operator.
check_evaluator_residual_resources() {
    local containers networks mounts filesystem source
    containers="$(evaluation_timed_docker ps -aq \
        --filter label=com.urnetwork.competition.job-id)" || die "could not enumerate prior evaluator containers"
    [ -z "$containers" ] || die "prior evaluator containers still exist"
    networks="$(evaluation_timed_docker network ls -q \
        --filter label=com.urnetwork.competition.job-id)" || die "could not enumerate prior evaluator networks"
    [ -z "$networks" ] || die "prior evaluator networks still exist"
    mounts="$(timeout --signal=TERM --kill-after=1s 3s findmnt -rn -o FSTYPE,SOURCE)" ||
        die "could not enumerate prior evaluator evidence mounts"
    [ -n "$mounts" ] || die "host mount enumeration was empty"
    while read -r filesystem source; do
        if [ "$filesystem" = tmpfs ]; then
            case "$source" in
                urnetwork-evidence-*) die "prior evaluator evidence mount still exists" ;;
            esac
        fi
    done <<<"$mounts"
}

on_error() {
    local line="$1" rc="$2"
    if [ "$BASH_SUBSHELL" -eq 0 ]; then
        failure_line="$line"
        log "ERROR: evaluator command failed at line $line (exit $rc)"
    fi
    return "$rc"
}

usage() {
    printf '%s\n' 'usage: competition-evaluator --request ABSOLUTE_REQUEST --result ABSOLUTE_RESULT'
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --request|--result)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            case "$1" in
                --request) request_path="$2" ;;
                --result) result_path="$2" ;;
            esac
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            usage >&2
            exit 2
            ;;
    esac
done

cleanup() {
    local rc=$?
    set +e
    if [ -n "${active_build_log_pid:-}" ]; then
        kill "$active_build_log_pid" >/dev/null 2>&1 || true
        wait "$active_build_log_pid" >/dev/null 2>&1 || true
        active_build_log_pid=""
    fi
    if [ -n "${active_build_log_pipe:-}" ]; then
        rm -f -- "$active_build_log_pipe"
        active_build_log_pipe=""
    fi
    if [ -n "${active_sampler_pid:-}" ]; then
        kill "$active_sampler_pid" >/dev/null 2>&1 || true
        wait "$active_sampler_pid" >/dev/null 2>&1 || true
        active_sampler_pid=""
    fi
    if [ -n "${active_project:-}" ] && [ -n "${active_compose_env:-}" ] && [ -f "$active_compose_env" ]; then
        compose_with "$active_project" "$active_compose_env" --profile run --profile score \
            down --volumes --remove-orphans >/dev/null 2>&1 || true
    fi
    if [ -n "${job_id:-}" ]; then
        while IFS= read -r container_id; do
            [ -n "$container_id" ] && evaluation_docker rm -f "$container_id" >/dev/null 2>&1 || true
        done < <(evaluation_docker ps -aq --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}" 2>/dev/null || true)
        while IFS= read -r network_id; do
            [ -n "$network_id" ] && evaluation_docker network rm "$network_id" >/dev/null 2>&1 || true
        done < <(evaluation_docker network ls -q --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}" 2>/dev/null || true)
    fi
    if [[ "$subevaluation_scoped" = true ]] && [ -n "${active_work_mount:-}" ] && mountpoint -q "$active_work_mount"; then
        local role ordinal output
        for role in baseline candidate; do
            for ordinal in 01 02 03 04 05 06 07 08 09; do
                output="$active_work_mount/runs/$role-$ordinal/output"
                if [ -d "$output" ] && [ ! -L "$output" ]; then
                    evaluation_host reclaim-output "$output" >/dev/null 2>&1 || true
                fi
            done
            output="$active_work_mount/$role-score-output"
            if [ -d "$output" ] && [ ! -L "$output" ]; then
                evaluation_host reclaim-output "$output" >/dev/null 2>&1 || true
            fi
        done
    fi
    if [ -n "${artifact_dir:-}" ] && [ -f "$artifact_dir/evaluator-failure.json" ]; then
        local residual_containers residual_networks
        if residual_containers="$(evaluation_timed_docker ps -aq \
               --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" &&
           residual_networks="$(evaluation_timed_docker network ls -q \
               --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" &&
           [ -z "$residual_containers" ] && [ -z "$residual_networks" ]; then
            :
        else
            # A candidate failure cannot become terminal while failed host
            # cleanup might contaminate the next attempt's measurements.
            rm -f -- "$artifact_dir/evaluator-failure.json"
            log "ERROR: stage failure classification invalidated by incomplete cleanup"
        fi
    fi
    if [ "$rc" -ne 0 ] && [ -n "${active_work_mount:-}" ] &&
       [ "$active_work_mount" = "${artifact_dir:-}/.evidence-runtime" ] &&
       mountpoint -q "$active_work_mount" && [ -x "$RETAIN_FAILURE_EVIDENCE" ]; then
        if env \
            FAILURE_JOB_ID="${job_id:-}" \
            FAILURE_ROUND_ID="${round_id:-}" \
            FAILURE_ATTEMPT="${attempt:-}" \
            FAILURE_EXIT_CODE="$rc" \
            FAILURE_EVALUATOR_LINE="$failure_line" \
            "$RETAIN_FAILURE_EVIDENCE" \
                "$active_work_mount" "$artifact_dir/failed-evidence"; then
            log "retained sanitized failure evidence: $artifact_dir/failed-evidence"
        else
            log "ERROR: could not retain sanitized failure evidence"
        fi
    fi
    local work_cleanup_complete=true
    if [ -n "${active_work_mount:-}" ] && mountpoint -q "$active_work_mount"; then
        if [[ "$subevaluation_scoped" = true ]]; then
            evaluation_host unmount-evidence >/dev/null 2>&1 || work_cleanup_complete=false
        else
            sudo -n timeout --signal=TERM --kill-after=1s 3s umount "$active_work_mount" >/dev/null 2>&1 ||
                work_cleanup_complete=false
        fi
    fi
    if [ -n "${active_work_mount:-}" ] && [ -d "$active_work_mount" ]; then
        rmdir "$active_work_mount" >/dev/null 2>&1 || work_cleanup_complete=false
    fi
    if [ "$work_cleanup_complete" != true ]; then
        [ -z "${artifact_dir:-}" ] || rm -f -- "$artifact_dir/evaluator-failure.json"
        log "ERROR: stage failure classification invalidated by incomplete evidence tmpfs cleanup"
    fi
    if [[ "$subevaluation_scoped" != true ]] && [ -n "${artifact_dir:-}" ] && [ -d "$artifact_dir" ]; then
        sudo -n chown -R "$worker_uid:$worker_gid" "$artifact_dir" >/dev/null 2>&1 || true
    fi
    exit "$rc"
}
trap 'on_error "$LINENO" "$?"' ERR
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for command in awk cat cp date df find findmnt git head install jq mkfifo mount mountpoint openssl realpath sed sha256sum sort stat sudo sync tail taskset timeout umount; do
    require_command "$command"
done
check_evaluator_residual_resources
evaluation_docker info >/dev/null
[ -x "$BUILD_SUBMISSION" ] || die "trusted submission builder is not executable"
[ -x "$PREPARE_EVALUATION_SOURCE" ] || die "trusted evaluation source preparer is not executable"
[ -x "$RESOURCE_BOUNDARY" ] || die "trusted resource boundary is not executable"
[ -x "$NETWORK_BOUNDARY" ] || die "trusted network boundary is not executable"
[ -x "$DOCKER_ID_MAP" ] || die "trusted Docker id-map resolver is not executable"
[ -x "$HASH_LOCAL_MOUNT" ] || die "trusted local-mount digest helper is not executable"
[ -x "$RETAIN_FAILURE_EVIDENCE" ] || die "trusted failure evidence retainer is not executable"
[ -f "$POSTGRES_INIT" ] || die "trusted PostgreSQL initializer is missing"
[ -x "$TIMEOUT_BUDGET" ] || die "trusted timeout-budget calculator is not executable"
[ -f "$COMPOSE_FILE" ] || die "trusted Compose definition is missing"

[[ "$request_path" = /* && "$result_path" = /* ]] || die "request and result paths must be absolute"
[ -f "$request_path" ] && [ ! -L "$request_path" ] || die "request must be a regular non-symlink file"
[ ! -e "$result_path" ] || die "result path already exists"
[ "$(file_bytes "$request_path")" -le "$MAX_REQUEST_BYTES" ] || die "request is oversized"
request_path="$(realpath -e "$request_path")"
artifact_dir="$(dirname "$request_path")"
[ "$result_path" = "$artifact_dir/worker-result.json" ] || die "result path is outside the attempt directory"

validate_worker_request_schema "$request_path" || die "request schema or fields are invalid"
authenticate_work_coverage_patch_policy "$request_path"

job_id="$(jq -er '.job_id' "$request_path")"
staging="$(jq -r '.staging // false' "$request_path")"
source_branch=sim-latency
source_mode_args=()
if [ "$staging" = true ]; then
    source_branch=sim-latency-staging
    source_mode_args=(--staging)
fi
REPOSITORIES=(server connect sdk proxy glog goidenticons userwireguard sn warp gvisor sidecar operator-core)
readonly REPOSITORIES
repository_names_json="$(printf '%s\n' "${REPOSITORIES[@]}" | jq -Rsc 'split("\n")[:-1]')"
round_id="$(jq -er '.round_id' "$request_path")"
source_epoch="$(jq -er '.source_epoch' "$request_path")"
attempt="$(jq -er '.attempt' "$request_path")"
competition_id="$(jq -er '.competition_id' "$request_path")"
base_sha="$(jq -er '.base_sha' "$request_path")"
base_image="$(jq -er '.evaluator_image_digest' "$request_path")"
api_control_image="$(jq -er '.api_image_digest' "$request_path")"
worker_control_image="$(jq -er '.worker_image_digest' "$request_path")"
scorer_version="$(jq -er '.scorer_version' "$request_path")"
g2_volume_policy="$(jq -r '.evaluation_policy.g2_volume_policy // ""' "$request_path")"
work_coverage_policy="$(jq -c '.evaluation_policy.work_coverage_policy // null' "$request_path")"
coverage_policy_args=()
if [ "$work_coverage_policy" != null ]; then coverage_policy_args=(--work-coverage-policy "$(jq -er '.kind' <<<"$work_coverage_policy")"); fi
providers_path="$(jq -er '.providers_path' "$request_path")"
providers_sha256="$(jq -er '.providers_sha256' "$request_path")"
round_baseline_path="$(jq -er '.round_baseline_path' "$request_path")"
round_baseline_sha256="$(jq -er '.round_baseline_sha256' "$request_path")"
patch_path="$(jq -er '.patch_path' "$request_path")"
patch_sha256="$(jq -er '.patch_sha256' "$request_path")"
request_artifact_dir="$(jq -er '.artifact_directory' "$request_path")"
config_local_directory="$(jq -er '.config_local_directory' "$request_path")"
vault_local_directory="$(jq -er '.vault_local_directory' "$request_path")"
config_local_sha256="$(jq -er '.evaluation_policy.config_local_sha256' "$request_path")"
vault_local_sha256="$(jq -er '.evaluation_policy.vault_local_sha256' "$request_path")"
replicates="$(jq -er '.evaluation_policy.replicates' "$request_path")"

[[ "$job_id" =~ ^[0-9a-f-]{36}$ ]] || die "job id is invalid"
[[ "$round_id" =~ ^[0-9a-f-]{36}$ ]] || die "round id is invalid"
[[ "$source_epoch" =~ ^[0-6]$ ]] || die "source epoch is invalid"
[[ "$attempt" =~ ^[1-9][0-9]*$ ]] || die "attempt is invalid"
if [[ "$subevaluation_scoped" = true ]]; then
    subevaluation_require_identity "$job_id" "$round_id" "$attempt" || die "subevaluation ownership differs from its request"
fi
# A systemd slice may retain counters after its last Docker child disappears.
# Include the authenticated retry identity without truncating stage suffixes.
attempt_token="$(printf '%s:%s' "$job_id" "$attempt" | sha256sum | awk '{print substr($1, 1, 32)}')"
[[ "$competition_id" =~ ^[A-Za-z0-9._-]{1,128}$ ]] || die "competition id is invalid"
[[ "$base_sha" =~ ^[0-9a-f]{40}$ ]] || die "base SHA is invalid"
[[ "$base_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "base image id is invalid"
[[ "$api_control_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "API control image id is invalid"
[[ "$worker_control_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "worker control image id is invalid"
case "$g2_volume_policy:$scorer_version" in
    :sim-latency-score/1|minimum-work/1:sim-latency-score/2|minimum-work/1:sim-latency-score/3) ;;
    *) die "scorer version does not match frozen g2 volume policy" ;;
esac
[[ "$providers_sha256" =~ ^[0-9a-f]{64}$ ]] || die "providers SHA-256 is invalid"
[[ "$patch_sha256" =~ ^[0-9a-f]{64}$ ]] || die "patch SHA-256 is invalid"
[[ "$config_local_sha256" =~ ^[0-9a-f]{64}$ ]] || die "config/local SHA-256 is invalid"
[[ "$vault_local_sha256" =~ ^[0-9a-f]{64}$ ]] || die "vault/local SHA-256 is invalid"
[[ "$replicates" =~ ^[13579]$ ]] || die "replicate count must be odd and in 1..9"
[ "$request_artifact_dir" = "$artifact_dir" ] || die "request artifact directory identity mismatch"
[ "$patch_path" = "$artifact_dir/canonical.patch" ] || die "patch path identity mismatch"
[ -f "$patch_path" ] && [ ! -L "$patch_path" ] || die "canonical patch is missing or unsafe"
[ "$(sha256_file "$patch_path")" = "$patch_sha256" ] || die "canonical patch hash mismatch"
[ -f "$providers_path" ] && [ ! -L "$providers_path" ] || die "providers file is missing or unsafe"
[ "$(file_bytes "$providers_path")" -le "$MAX_PROVIDERS_BYTES" ] || die "providers file is oversized"
[ "$(sha256_file "$providers_path")" = "$providers_sha256" ] || die "providers file hash mismatch"
if [ -n "$round_baseline_path" ] || [ -n "$round_baseline_sha256" ]; then
    [ "$round_baseline_path" = "$artifact_dir/round-baseline.json" ] ||
        die "round baseline path identity mismatch"
    [[ "$round_baseline_sha256" =~ ^[0-9a-f]{64}$ ]] || die "round baseline SHA-256 is invalid"
    [ -f "$round_baseline_path" ] && [ ! -L "$round_baseline_path" ] ||
        die "round baseline is missing or unsafe"
    [ "$(file_bytes "$round_baseline_path")" -le "$MAX_REQUEST_BYTES" ] || die "round baseline is oversized"
    [ "$(sha256_file "$round_baseline_path")" = "$round_baseline_sha256" ] ||
        die "round baseline hash mismatch"
fi
jq -e '.round_seed_hex | type == "string" and test("^[0-9a-f]{64}$")' "$request_path" >/dev/null ||
    die "hidden round seed is malformed"

for local_directory in "$config_local_directory" "$vault_local_directory"; do
    [[ "$local_directory" = /* ]] || die "direct local mount path must be absolute"
    [ "$local_directory" = "$(realpath -e "$local_directory")" ] ||
        die "direct local mount path is not canonical"
done
[ "${config_local_directory##*/}" = local ] &&
    [ "${config_local_directory%/*}" != "$config_local_directory" ] &&
    [ "${config_local_directory%/*}" = "${config_local_directory%/config/local}/config" ] ||
    die "config mount is not the exact config/local leaf"
[ "${vault_local_directory##*/}" = local ] &&
    [ "${vault_local_directory%/*}" != "$vault_local_directory" ] &&
    [ "${vault_local_directory%/*}" = "${vault_local_directory%/vault/local}/vault" ] ||
    die "vault mount is not the exact vault/local leaf"
authenticate_local_mounts

resource_boundary_json="$($RESOURCE_BOUNDARY)" || die "host resource boundary is invalid"
jq -e \
    --arg runner_memory_limit "$RUNNER_MEMORY_LIMIT" \
    --argjson runner_memory_bytes "$RUNNER_MEMORY_BYTES" \
    --argjson postgres_memory_bytes "$POSTGRES_MEMORY_BYTES" \
    --argjson redis_memory_bytes "$REDIS_MEMORY_BYTES" \
    --argjson active_memory_bytes "$ACTIVE_EVALUATION_MEMORY_BYTES" \
    --argjson evidence_memory_bytes "$EVIDENCE_WORK_BYTES" \
    --argjson reserve_bytes "$MINIMUM_MANAGEMENT_MEMORY_RESERVE_BYTES" \
    '.schema == 1 and .kind == "sim-latency-resource-boundary" and
     .evaluation_physical_core_count == 10 and
     .management_physical_core_count == 2 and
     .evaluation_cpuset != "" and .management_cpuset != "" and
     .disjoint_cpu_sets == true and .memory_capacity_passed == true and
     .runner_memory_limit == $runner_memory_limit and
     .runner_memory_limit_bytes == $runner_memory_bytes and
     .postgres_memory_limit_bytes == $postgres_memory_bytes and
     .redis_memory_limit_bytes == $redis_memory_bytes and
     .active_memory_limit_bytes == $active_memory_bytes and
     .evidence_memory_limit_bytes == $evidence_memory_bytes and
     .total_evaluation_memory_limit_bytes == ($active_memory_bytes + $evidence_memory_bytes) and
     .capacity_reserve_bytes == (.host_memory_bytes - .total_evaluation_memory_limit_bytes) and
     .minimum_management_memory_reserve_bytes == $reserve_bytes and
     .capacity_reserve_bytes >= $reserve_bytes' \
    <<<"$resource_boundary_json" >/dev/null || die "resource boundary does not match the frozen evaluator policy"
cpuset="$(jq -er '.evaluation_cpuset' <<<"$resource_boundary_json")"
management_cpuset="$(jq -er '.management_cpuset' <<<"$resource_boundary_json")"
evaluation_cpu_count="$(jq -er '.evaluation_physical_core_count' <<<"$resource_boundary_json")"
expected_management_affinity="$(taskset -c "$management_cpuset" awk -F: \
    '$1 == "Cpus_allowed_list" {gsub(/[[:space:]]/, "", $2); print $2}' /proc/self/status)"
if [ "${COMPETITION_MANAGEMENT_CPUSET_APPLIED:-}" != "$management_cpuset" ]; then
    exec env COMPETITION_MANAGEMENT_CPUSET_APPLIED="$management_cpuset" \
        taskset -c "$management_cpuset" "$(realpath -e "$0")" \
        --request "$request_path" --result "$result_path"
fi
actual_management_affinity="$(awk -F: \
    '$1 == "Cpus_allowed_list" {gsub(/[[:space:]]/, "", $2); print $2}' /proc/self/status)"
[ "$actual_management_affinity" = "$expected_management_affinity" ] ||
    die "evaluator worker is not confined to the dedicated management CPUs"

work_dir="$artifact_dir/.evidence-runtime"
[ ! -e "$work_dir" ] || die "runtime evidence directory already exists"
install -d -m 0700 "$work_dir"
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_host mount-evidence
else
    sudo -n mount -t tmpfs \
        -o "size=$EVIDENCE_WORK_LIMIT,mode=0700,uid=$worker_uid,gid=$worker_gid,nosuid,nodev,noexec" \
        "urnetwork-evidence-${job_id//-/}-$attempt" "$work_dir"
fi
active_work_mount="$work_dir"
[ "$(stat -f -c '%T' "$work_dir")" = tmpfs ] || die "runtime evidence filesystem is not tmpfs"
work_capacity="$(df -B1 --output=size "$work_dir" | awk 'NR == 2 {print $1}')"
[ "$work_capacity" = "$EVIDENCE_WORK_BYTES" ] || die "runtime evidence byte limit is not frozen"
work_mount_options="$(findmnt -n -o OPTIONS --target "$work_dir")"
for required_option in nosuid nodev noexec; do
    case ",$work_mount_options," in
        *",$required_option,"*) ;;
        *) die "runtime evidence mount is missing $required_option" ;;
    esac
done
install -d -m 0700 "$work_dir/input" "$work_dir/runs" \
    "$work_dir/scorer-input" "$work_dir/score-output"
jq -n --arg filesystem tmpfs --arg mount_options "$work_mount_options" \
    --argjson limit_bytes "$EVIDENCE_WORK_BYTES" \
    '{schema:1,kind:"sim-latency-evidence-quota",filesystem:$filesystem,
      mount_options:$mount_options,limit_bytes:$limit_bytes,hard_limit:true}' \
    > "$work_dir/evidence-quota.json"
chmod 0400 "$work_dir/evidence-quota.json"
make_local_mount_evidence() {
    jq -n --arg config_local_sha256 "$config_local_sha256" \
        --arg vault_local_sha256 "$vault_local_sha256" \
        '{schema:1,kind:"sim-latency-local-mounts",direct_bind:true,
          read_only:true,parent_mounts:false,all_main_site_absent:true,
          config:{target:"/runtime/config/local",sha256:$config_local_sha256},
          vault:{target:"/runtime/vault/local",sha256:$vault_local_sha256}}' \
        > "$work_dir/local-mounts.json"
    chmod 0400 "$work_dir/local-mounts.json"
}
make_local_mount_evidence
printf '%s\n' "$resource_boundary_json" > "$work_dir/resource-boundary.json"
chmod 0400 "$work_dir/resource-boundary.json"
policy_path="$work_dir/policy.json"
jq -S '.patch_policy' "$request_path" > "$policy_path"
chmod 0400 "$policy_path"
policy_sha256="$(sha256_file "$policy_path")"
patch_path_base="$(jq -er '.path_base // ""' "$policy_path")"
case "$patch_path_base" in
    ''|mono_root_v1) ;;
    *) die "unsupported frozen patch path base" ;;
esac
builder_identity="$(submission_builder_identity)" || die "trusted builder release identity is unavailable"
builder_sha256="$(jq -er '.builder_sha256 | select(test("^[0-9a-f]{64}$"))' <<<"$builder_identity")"
patch_validator_sha256="$(jq -er '.patch_validator_sha256 | select(test("^[0-9a-f]{64}$"))' <<<"$builder_identity")"
printf '%s\n' "$builder_identity" > "$work_dir/builder-identity.json"
chmod 0400 "$work_dir/builder-identity.json"
base_image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$base_image")" || die "base image is unavailable offline"
[ "$base_image_id" = "$base_image" ] || die "base image id does not match frozen digest"
docker_id_map_json="$($DOCKER_ID_MAP --image "$base_image_id" --uid 65532 --gid 65532)" ||
    die "could not resolve the live Docker user-namespace map"
jq -e --arg image_id "$base_image_id" \
    '.schema == 1 and .kind == "sim-latency-docker-id-map" and
     .image_id == $image_id and .container_uid == 65532 and .container_gid == 65532 and
     (.host_uid | type == "number" and . >= 0) and
     (.host_gid | type == "number" and . >= 0) and
     (.root_host_uid | type == "number" and . >= 0) and
     (.root_host_gid | type == "number" and . >= 0) and
     (.uid_map_sha256 | test("^[0-9a-f]{64}$")) and
     (.gid_map_sha256 | test("^[0-9a-f]{64}$")) and
     (.remapped | type == "boolean") and (.daemon_security_options | type == "array")' \
    <<<"$docker_id_map_json" >/dev/null || die "Docker id-map evidence is invalid"
container_host_uid="$(jq -er '.host_uid' <<<"$docker_id_map_json")"
container_host_gid="$(jq -er '.host_gid' <<<"$docker_id_map_json")"
printf '%s\n' "$docker_id_map_json" > "$work_dir/docker-id-map.json"
chmod 0400 "$work_dir/docker-id-map.json"
evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
    "$providers_path" "$work_dir/input/providers.yml"
evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
    "$providers_path" "$work_dir/scorer-input/providers.yml"
if [[ "$subevaluation_scoped" = true ]]; then
    chmod 0755 "$work_dir/input" "$work_dir/scorer-input"
else
    sudo -n chown "$container_host_uid:$container_host_gid" "$work_dir/input" "$work_dir/scorer-input"
    sudo -n chmod 0500 "$work_dir/input" "$work_dir/scorer-input"
fi

base_build_ref="urnetwork/sim-latency-evaluator-base-id:${base_image_id#sha256:}"
if evaluation_docker image inspect "$base_build_ref" >/dev/null 2>&1; then
    [ "$(evaluation_docker image inspect --format '{{.Id}}' "$base_build_ref")" = "$base_image_id" ] ||
        die "daemon-local base alias points at the wrong image"
else
    evaluation_docker image tag "$base_image_id" "$base_build_ref"
fi
image_key="$(printf '%s\000%s\000%s\000%s' \
    "$base_image_id" "$patch_sha256" "$policy_sha256" "$builder_sha256" | sha256sum | awk '{print $1}')"
base_identity="$(evaluation_docker run --rm "${subevaluation_legacy_probe_args[@]}" \
    "${subevaluation_probe_args[@]}" "${subevaluation_docker_args[@]}" "$base_image_id" identity)"
jq -e --arg base_sha "$base_sha" --arg empty_patch "$EMPTY_PATCH_SHA256" --argjson source_epoch "$source_epoch" \
    '.schema == 1 and .image_kind == "evaluator-base" and
     .base_sha == $base_sha and .build_sha == $base_sha and
     .source_epoch == $source_epoch and
     .patch_sha256 == $empty_patch and (.simulator_sha256 | test("^[0-9a-f]{64}$"))' \
    <<<"$base_identity" >/dev/null || die "base image identity is invalid"
base_simulator_sha256="$(jq -er '.simulator_sha256' <<<"$base_identity")"
policy_scorer_sha256="$(jq -er '.evaluation_policy.scorer_sha256' "$request_path")"
policy_simulator_sha256="$(jq -er '.evaluation_policy.simulator_sha256' "$request_path")"
[ "$policy_scorer_sha256" = "$base_simulator_sha256" ] || die "frozen scorer digest does not match pristine image"
[ "$policy_simulator_sha256" = "$base_simulator_sha256" ] || die "frozen simulator digest does not match pristine image"
if [ -n "$g2_volume_policy" ]; then
    instrument_policy="$(evaluation_docker run --rm --network none --read-only --cap-drop ALL \
        --security-opt no-new-privileges:true --cpuset-cpus "$management_cpuset" \
        --memory "$SCORER_MEMORY_LIMIT" --memory-swap "$SCORER_MEMORY_LIMIT" --pids-limit "$SCORER_PIDS_LIMIT" \
        --entrypoint /opt/urnetwork/bin/sim-latency "${subevaluation_docker_args[@]}" "$base_image_id" \
        score-policy --g2-volume-policy "$g2_volume_policy" "${coverage_policy_args[@]}")" || die "pristine image does not implement the frozen scoring policy"
    jq -e --arg policy "$g2_volume_policy" --arg version "$scorer_version" --argjson coverage "$work_coverage_policy" \
        '.score_schema == 1 and .g2_volume_policy == $policy and .scorer_version == $version and (.work_coverage_policy // null) == $coverage' \
        <<<"$instrument_policy" >/dev/null || die "pristine scoring policy identity mismatch"
fi

# Every attempt gets independent baseline and candidate source checkouts. They
# are copied from the authenticated base image into this attempt's bounded
# tmpfs, never from the API/worker repository worktrees. The preparer creates
# a local sim-latency branch at each source-lock commit; only the candidate
# checkout is subsequently patched by the trusted builder.
active_source_root="$(mktemp -d "$work_dir/evaluation-sources.XXXXXXXX")"
baseline_source_root="$active_source_root/baseline"
candidate_source_root="$active_source_root/candidate"
baseline_source_identity="$($PREPARE_EVALUATION_SOURCE \
    "${source_mode_args[@]}" --base-image "$base_image_id" --destination "$baseline_source_root")" ||
    die "could not prepare the temporary baseline source checkout"
candidate_source_identity="$($PREPARE_EVALUATION_SOURCE \
    "${source_mode_args[@]}" --base-image "$base_image_id" --destination "$candidate_source_root")" ||
    die "could not prepare the temporary candidate source checkout"
candidate_original_source_identity_sha256="$(sha256_file "$candidate_source_root/.evaluation-source.json")"
install -m 0400 "$candidate_source_root/.evaluation-source.json" "$work_dir/candidate-original-source.json"
for prepared_identity in "$baseline_source_identity" "$candidate_source_identity"; do
    validate_prepared_source_identity "$prepared_identity" || die "temporary evaluation source identity or image capability is invalid"
done
source_evidence_path="$work_dir/evaluation-sources.json"
write_source_evidence() {
    local cleanup_complete="$1"
    local pending="${source_evidence_path}.new"
    jq -nS \
        --argjson baseline "$(jq -c . "$baseline_source_root/.evaluation-source.json")" \
        --argjson candidate "$(jq -c . "$candidate_source_root/.evaluation-source.json")" \
        --argjson cleanup_complete "$cleanup_complete" \
        '{schema:1,kind:"sim-latency-temporary-evaluation-sources",
          origin:"authenticated_evaluator_image",host_repositories_used:false,
          runtime_target:"/workspace",read_only_mount:true,
          baseline:$baseline,candidate:$candidate,
          cleanup_complete:$cleanup_complete}' > "$pending"
    chmod 0400 "$pending"
    mv -f -- "$pending" "$source_evidence_path"
}
write_source_evidence false
phase_source_workspace=false
if [[ "$subevaluation_scoped" = true && -n "$round_baseline_path" ]]; then
    phase_source_workspace=true
fi

kernel_release="$(uname -r)"
microcode_revision="$(awk -F: '$1 ~ /^microcode/ {gsub(/[[:space:]]/, "", $2); print $2}' /proc/cpuinfo | sort -u | paste -sd, -)"
[ -n "$microcode_revision" ] || die "microcode identity is unavailable"
hardware_id="$(jq -er '.evaluation_policy.hardware_id' "$request_path")"
qualification_sha256="$(jq -er '.evaluation_policy.host_qualification_sha256' "$request_path")"
[[ "$qualification_sha256" =~ ^[0-9a-f]{64}$ ]] || die "qualification digest is invalid"

duration_ms="$(jq -er '.evaluation_policy.duration_ms' "$request_path")"
request_timeout_ms="$(jq -er '.evaluation_policy.request_timeout_ms' "$request_path")"
ramp_ms="$(jq -er '.evaluation_policy.ramp_ms' "$request_path")"
prewarm_ms="$(jq -er '.evaluation_policy.prewarm_ms' "$request_path")"
settle_ms="$(jq -er '.evaluation_policy.settle_ms' "$request_path")"
client_warmup_timeout_ms="$(jq -er '.evaluation_policy.client_warmup_timeout_ms' "$request_path")"
pipeline_interval_ms="$(jq -er '.evaluation_policy.pipeline_interval_ms' "$request_path")"
test_timeout_ms="$(jq -er '.evaluation_policy.test_timeout_ms' "$request_path")"
announce_timeout_ms="$(jq -er '.evaluation_policy.announce_timeout_ms' "$request_path")"
fleet_shards="$(jq -er '.evaluation_policy.fleet_shards' "$request_path")"
exchange_hosts="$(jq -er '.evaluation_policy.exchange_hosts' "$request_path")"
site_listen="$(jq -er '.evaluation_policy.site_listen' "$request_path")"
api_port="$(jq -er '.evaluation_policy.api_port' "$request_path")"
impairment_enabled="$(jq -r '.evaluation_policy.impairment_enabled' "$request_path")"
# JSON zero is numeric; the immutable official runner requires decimal text.
takeover_margin="$(jq -er --argjson staging "$staging" '
    .evaluation_policy.takeover_margin | select(type == "number") |
    if $staging then select(. == 0) | "0.0"
    else select(. > 0 and . <= 0.5) end
    ' "$request_path")" || die "takeover margin does not match the explicit evaluation mode"
queue_limit="$(jq -er '.evaluation_policy.queue_limit' "$request_path")"
score_timeout_seconds="$(jq -er '.evaluation_policy.score_timeout_seconds' "$request_path")"
for numeric in client_warmup_timeout_ms duration_ms request_timeout_ms pipeline_interval_ms test_timeout_ms announce_timeout_ms exchange_hosts api_port score_timeout_seconds; do
    [[ "${!numeric}" =~ ^[1-9][0-9]*$ ]] || die "invalid positive policy field: $numeric"
done
for numeric in ramp_ms prewarm_ms settle_ms fleet_shards; do
    [[ "${!numeric}" =~ ^[0-9]+$ ]] || die "invalid nonnegative policy field: $numeric"
done
[ "$impairment_enabled" = true ] || [ "$impairment_enabled" = false ] || die "impairment policy is invalid"
[ "$queue_limit" -eq 0 ] || die "queue limit is not the frozen unbounded sentinel"
if [ "$impairment_enabled" = true ]; then no_impair=no; else no_impair=yes; fi
wall_timeout_seconds="$(
    "$TIMEOUT_BUDGET" stage \
        "$ramp_ms" "$settle_ms" "$client_warmup_timeout_ms" "$duration_ms" "$request_timeout_ms"
)" || die "could not calculate the stage timeout budget"
[ "$score_timeout_seconds" -eq 10800 ] || die "score timeout is not the frozen three-hour submission limit"

compose_run_with() {
    local project="$1" compose_env="$2"
    shift 2
    # Compose run defaults to interactive even with --no-tty. The private
    # owner permits stdout/stderr attach only; these batch jobs need no stdin.
    compose_with "$project" "$compose_env" --profile run run --interactive=false "$@"
}

compose_with() {
    local project="$1" env_file="$2"
    shift 2
    evaluation_docker compose --env-file "$env_file" --file "$COMPOSE_FILE" \
        "${subevaluation_compose_args[@]}" --project-name "$project" "$@"
}

new_secret() {
    openssl rand -hex 32
}

write_runner_env() {
    local path="$1" evaluation_id="$2" build_sha="$3" simulator_sha="$4" image_id="$5" candidate_patch_sha="$6"
    local pending="${path}.new"
    [ ! -e "$pending" ] || die "pending runner environment already exists"
    printf '%s\n' \
        "EVALUATION_DB_PASSWORD=$stage_db_password" \
        "EVALUATION_REDIS_PASSWORD=$stage_redis_password" \
        "APEX_BASE_SHA=$base_sha" \
        "APEX_BUILD_SHA=$build_sha" \
        'APEX_SCORER_BIN=/opt/urnetwork/bin/sim-latency' \
        "APEX_SCORER_SHA256=$simulator_sha" \
        'APEX_SIM_BIN=/opt/urnetwork/bin/sim-latency' \
        "APEX_SIM_SHA256=$simulator_sha" \
        'APEX_PROVIDERS_FILE=/input/providers.yml' \
        "APEX_PROVIDERS_SHA256=$providers_sha256" \
        'APEX_ARTIFACT_ROOT=/artifacts' \
        "APEX_EVALUATION_ID=$evaluation_id" \
        "APEX_EPOCH=$source_epoch" \
        "APEX_API_IMAGE_DIGEST=$image_id" \
        "APEX_HARDWARE_ID=$hardware_id" \
        "APEX_HOST_QUALIFICATION_SHA256=$qualification_sha256" \
        "APEX_KERNEL_RELEASE=$kernel_release" \
        "APEX_MICROCODE_REVISION=$microcode_revision" \
        'APEX_PATCH_FILE=/opt/urnetwork/submission/canonical.patch' \
        "APEX_PATCH_SHA256=$candidate_patch_sha" \
        "APEX_CPU_COUNT=$evaluation_cpu_count" \
        "APEX_DURATION=${duration_ms}ms" \
        "APEX_REQUEST_TIMEOUT=${request_timeout_ms}ms" \
        "APEX_RAMP=${ramp_ms}ms" \
        "APEX_PREWARM=${prewarm_ms}ms" \
        "APEX_SETTLE=${settle_ms}ms" \
        "APEX_CLIENT_WARMUP_TIMEOUT=${client_warmup_timeout_ms}ms" \
        "APEX_FLEET_SHARDS=$fleet_shards" \
        "APEX_HOSTS=$exchange_hosts" \
        "APEX_PIPELINE_INTERVAL=${pipeline_interval_ms}ms" \
        "APEX_TEST_TIMEOUT=${test_timeout_ms}ms" \
        "APEX_ANNOUNCE_TIMEOUT=${announce_timeout_ms}ms" \
        "APEX_SITE_LISTEN=$site_listen" \
        "APEX_API_PORT=$api_port" \
        "APEX_NO_IMPAIR=$no_impair" \
        "APEX_WALL_TIMEOUT=${wall_timeout_seconds}s" \
        'APEX_KILL_AFTER=30s' \
        'APEX_CALIBRATION_ACCEPTED=yes' \
        > "$pending"
    if [ -n "$g2_volume_policy" ]; then
        printf '%s\n' "APEX_G2_VOLUME_POLICY=$g2_volume_policy" >> "$pending"
    fi
    if [ "$work_coverage_policy" != null ]; then
        printf '%s\n' "APEX_WORK_COVERAGE_POLICY_JSON=$work_coverage_policy" >> "$pending"
    fi
    chmod 0400 "$pending"
    mv -f -- "$pending" "$path"
}

write_compose_env() {
    local path="$1" project="$2" stage="$3" image="$4" runner_env="$5" input="$6" output="$7" cgroup_parent="$8" source="$9"
    local pending="${path}.new"
    [ ! -e "$pending" ] || die "pending Compose environment already exists"
    printf '%s\n' \
        "COMPOSE_PROJECT_NAME=$project" \
        "EVALUATION_JOB_ID=$job_id" \
        "EVALUATION_ROUND_ID=$round_id" \
        "EVALUATION_STAGE=$stage" \
        'EVALUATION_ACTION=run' \
        "EVALUATION_CGROUP_PARENT=$cgroup_parent" \
        "EVALUATION_CPUSET=$cpuset" \
        "EVALUATION_IMAGE=$image" \
        "EVALUATOR_BASE_IMAGE=$base_image_id" \
        "EVALUATION_ENV_FILE=$runner_env" \
        "EVALUATION_SOURCE_DIR=$source" \
        "EVALUATION_CONFIG_LOCAL_DIR=$config_local_directory" \
        "EVALUATION_VAULT_LOCAL_DIR=$vault_local_directory" \
        "EVALUATION_INPUT_DIR=$input" \
        "EVALUATION_OUTPUT_DIR=$output" \
        "EVALUATION_POSTGRES_INIT=$POSTGRES_INIT" \
        "RUNNER_MEMORY_LIMIT=$RUNNER_MEMORY_LIMIT" \
        "RUNNER_PIDS_LIMIT=$RUNNER_PIDS_LIMIT" \
        "RUNNER_TMP_LIMIT=$RUNNER_TMP_LIMIT" \
        "RUNNER_WORK_LIMIT=$RUNNER_WORK_LIMIT" \
        "MIGRATOR_MEMORY_LIMIT=$MIGRATOR_MEMORY_LIMIT" \
        "MIGRATOR_PIDS_LIMIT=$MIGRATOR_PIDS_LIMIT" \
        "MIGRATOR_TMP_LIMIT=$MIGRATOR_TMP_LIMIT" \
        "POSTGRES_MEMORY_LIMIT=$POSTGRES_MEMORY_LIMIT" \
        "POSTGRES_PIDS_LIMIT=$POSTGRES_PIDS_LIMIT" \
        "POSTGRES_DATA_LIMIT=$POSTGRES_DATA_LIMIT" \
        "POSTGRES_MAX_CONNECTIONS=$POSTGRES_MAX_CONNECTIONS" \
        "POSTGRES_SHARED_BUFFERS=$POSTGRES_SHARED_BUFFERS" \
        "REDIS_MEMORY_LIMIT=$REDIS_MEMORY_LIMIT" \
        "REDIS_PIDS_LIMIT=$REDIS_PIDS_LIMIT" \
        "REDIS_DATA_LIMIT=$REDIS_DATA_LIMIT" \
        "REDIS_MAX_CLIENTS=$REDIS_MAX_CLIENTS" \
        "REDIS_TCP_BACKLOG=$REDIS_TCP_BACKLOG" \
        "SCORER_MEMORY_LIMIT=$SCORER_MEMORY_LIMIT" \
        "SCORER_PIDS_LIMIT=$SCORER_PIDS_LIMIT" \
        "SCORER_TMP_LIMIT=$SCORER_TMP_LIMIT" \
        "EVALUATION_NOFILE=$EVALUATION_NOFILE" \
        'EVALUATION_DB_USER=bringyour' \
        "EVALUATION_DB_ADMIN_PASSWORD=$stage_db_admin_password" \
        "EVALUATION_DB_PASSWORD=$stage_db_password" \
        'EVALUATION_DB_NAME=bringyour' \
        "EVALUATION_REDIS_PASSWORD=$stage_redis_password" \
        'EVALUATION_DB_MIN_CONNECTIONS=4' \
        'EVALUATION_DB_MAX_CONNECTIONS=32' \
        'EVALUATION_REDIS_MIN_CONNECTIONS=4' \
        'EVALUATION_REDIS_MAX_CONNECTIONS=32' \
        > "$pending"
    if [[ "${subevaluation_scoped:-false}" = true ]]; then
        printf '%s\n' "URNETWORK_SUBEVALUATION_RUN_ID=$subevaluation_run_id" >> "$pending"
        printf '%s\n' "URNETWORK_SUBEVALUATION_BRIDGE_NAME=$URNETWORK_SUBEVALUATION_BRIDGE_NAME" \
            "URNETWORK_SUBEVALUATION_CORE_PROFILE=$URNETWORK_SUBEVALUATION_CORE_PROFILE" >> "$pending"
    fi
    chmod 0400 "$pending"
    mv -f -- "$pending" "$path"
}

validate_output_tree() {
    local root="$1"
    local invalid
    if [[ "$subevaluation_scoped" = true && "$root" = "$work_dir" ]]; then
        invalid="$(evaluation_diagnostic_find "$root" -mindepth 1 ! -type f ! -type d -print -quit)" ||
            die "could not validate the diagnostic evidence tree"
    else
        invalid="$(evaluation_file find "$root" -mindepth 1 ! -type f ! -type d -print -quit)" ||
            die "could not validate the candidate output tree"
    fi
    [ -z "$invalid" ] ||
        die "candidate output contains a non-regular entry"
}

# The baseline has already been sealed for the container uid when the candidate
# is built. Trust only these authenticated attempt-local repositories for each
# read; never persist safe.directory or turn off Git's ownership check globally.
authenticate_protected_simulator_tree() {
    local baseline_tree candidate_tree
    baseline_tree="$(evaluation_git -c safe.directory= -c safe.directory="$baseline_source_root/server" \
        -C "$baseline_source_root/server" rev-parse --verify HEAD:connect/sim-latency)" ||
        die "could not read the baseline protected sim-latency source tree: Git invocation failed"
    candidate_tree="$(evaluation_git -c safe.directory= -c safe.directory="$candidate_source_root/server" \
        -C "$candidate_source_root/server" rev-parse --verify HEAD:connect/sim-latency)" ||
        die "could not read the candidate protected sim-latency source tree: Git invocation failed"
    [[ "$baseline_tree" =~ ^[0-9a-f]{40}$ ]] && [[ "$candidate_tree" =~ ^[0-9a-f]{40}$ ]] ||
        die "could not authenticate the protected sim-latency source tree: invalid Git object identity"
    [ "$candidate_tree" = "$baseline_tree" ] ||
        die "candidate changed the protected sim-latency source tree"
    if [ "${work_coverage_policy:-null}" != null ]; then
        local dependencies dependency baseline_dependency candidate_dependency
        dependencies="$(jq -er '.paths[]' <<<"$coverage_protected_paths_json")" || die "trusted coverage helper census is absent"
        [ -n "$dependencies" ] || die "trusted coverage helper census is empty"
        while IFS= read -r dependency; do
            baseline_dependency="$(git -c safe.directory= -c safe.directory="$baseline_source_root/server" -C "$baseline_source_root/server" --literal-pathspecs ls-tree HEAD -- "$dependency")" || die "missing trusted coverage dependency"
            candidate_dependency="$(git -c safe.directory= -c safe.directory="$candidate_source_root/server" -C "$candidate_source_root/server" --literal-pathspecs ls-tree HEAD -- "$dependency")" || die "missing candidate coverage dependency"
            [[ "$baseline_dependency" =~ ^100(644|755)\ blob\ [0-9a-f]{40}$'\t' ]] || die "coverage dependency is not a committed regular Go file"
            [ "$baseline_dependency" = "$candidate_dependency" ] || die "candidate changed a trusted coverage dependency"
        done <<<"$dependencies"
    fi
}

seal_evaluation_source() {
    local root="$1" expected_server="$2" expected_patch="$3"
    [ "$root" = "$baseline_source_root" ] || [ "$root" = "$candidate_source_root" ] ||
        die "refusing to seal an unexpected source directory"
    for repository in "${REPOSITORIES[@]}"; do
        local repository_root="$root/$repository"
        local expected_commit actual_branch actual_commit source_status
        expected_commit="$(jq -er --arg repository "$repository" \
            '.repositories[$repository]' "$root/.evaluation-source.json")"
        actual_branch="$(evaluation_git -C "$repository_root" symbolic-ref --quiet --short HEAD)" ||
            die "could not read temporary $repository source branch"
        actual_commit="$(evaluation_git -C "$repository_root" rev-parse HEAD)" ||
            die "could not read temporary $repository source commit"
        source_status="$(evaluation_git -C "$repository_root" status --porcelain=v1 --untracked-files=all)" ||
            die "could not inspect temporary $repository source worktree"
        [ "$actual_branch" = "$source_branch" ] && [ "$actual_commit" = "$expected_commit" ] &&
            [ -z "$source_status" ] ||
            die "temporary $repository source checkout is not clean and identity-bound"
    done
    local server_commit actual_patch
    server_commit="$(evaluation_git -C "$root/server" rev-parse HEAD)" ||
        die "could not read temporary server source commit"
    [ "$server_commit" = "$expected_server" ] ||
        die "temporary server source checkout has the wrong commit"
    actual_patch="$(jq -er '.candidate_patch_sha256 // ""' "$root/.evaluation-source.json")" ||
        die "could not read temporary source patch identity"
    [ "$actual_patch" = "$expected_patch" ] ||
        die "temporary source patch identity mismatch"

    # Preserve tracked executable bits while making both the bind itself and
    # the underlying host tree non-writable. The Docker bind adds a second,
    # independently inspected read-only boundary.
    evaluation_file find "$root" -type d -exec chmod 0555 {} +
    evaluation_file find "$root" -type f -perm /111 -exec chmod 0555 {} +
    evaluation_file find "$root" -type f ! -perm /111 -exec chmod 0444 {} +
    if [[ "$subevaluation_scoped" != true ]]; then
        sudo -n chown -R "$container_host_uid:$container_host_gid" "$root"
    fi
}

retire_phase_source_checkout() {
    local root="$1"
    [[ "$phase_source_workspace" = true && -n "$active_source_root" &&
        "$active_source_root" = "$work_dir"/evaluation-sources.* &&
        ( "$root" = "$active_source_root/baseline" || "$root" = "$active_source_root/candidate" ) &&
        -d "$root" && ! -L "$root" &&
        "$(realpath -e "$root")" = "$root" ]] ||
        die "refusing to retire an unexpected phase source checkout"
    find "$root" -type d -exec chmod u+rwx {} +
    rm -rf -- "$root"
    [ ! -e "$root" ] || die "phase source checkout survived retirement"
}

restore_phase_baseline_checkout() {
    local restored_identity
    [[ "$phase_source_workspace" = true && ! -e "$baseline_source_root" && ! -L "$baseline_source_root" ]] ||
        die "phase baseline destination is not empty"
    restored_identity="$($PREPARE_EVALUATION_SOURCE \
        "${source_mode_args[@]}" --base-image "$base_image_id" --destination "$baseline_source_root")" ||
        die "could not restore the authenticated baseline source checkout"
    validate_prepared_source_identity "$restored_identity" ||
        die "restored baseline source identity is invalid"
    jq -e --argjson original "$baseline_source_identity" '. == $original' <<<"$restored_identity" >/dev/null ||
        die "restored baseline source differs from its original authenticated identity"
    seal_evaluation_source "$baseline_source_root" "$base_sha" ""
}

remove_evaluation_sources() {
    [ -n "${active_source_root:-}" ] || return 0
    case "$active_source_root" in
        "$work_dir"/evaluation-sources.*) ;;
        *) die "refusing to remove an unexpected source directory" ;;
    esac
    [ "$(realpath -e "$(dirname "$active_source_root")")" = "$work_dir" ] ||
        die "temporary source directory escaped the attempt tmpfs"
    if [[ "$subevaluation_scoped" = true ]]; then
        find "$active_source_root" -type d -exec chmod u+rwx {} +
        rm -rf -- "$active_source_root"
    else
        sudo -n rm -rf -- "$active_source_root"
    fi
    [ ! -e "$active_source_root" ] || die "temporary evaluation sources survived cleanup"
    active_source_root=""
    jq -S '.cleanup_complete = true' "$source_evidence_path" > "$source_evidence_path.new"
    chmod 0400 "$source_evidence_path.new"
    mv -f -- "$source_evidence_path.new" "$source_evidence_path"
}

persist_evidence_tree() {
    if [[ "$subevaluation_scoped" != true ]]; then
        sudo -n chown -R "$worker_uid:$worker_gid" "$work_dir"
    fi
    evaluation_diagnostic_find "$work_dir" -type d -exec chmod u+rwx,go-rwx {} +
    evaluation_diagnostic_find "$work_dir" -type f -exec chmod 0400 {} +
    validate_output_tree "$work_dir"
    local runtime_work_dir="$work_dir"
    work_dir="$artifact_dir/evidence"
    [ ! -e "$work_dir" ] || die "retained evidence directory already exists"
    install -d -m 0700 "$work_dir"
    if [[ "$subevaluation_scoped" = true ]]; then
        evaluation_diagnostic_find "$runtime_work_dir" -mindepth 1 -maxdepth 1 -exec cp -a -t "$work_dir" -- {} +
    else
        cp -a "$runtime_work_dir/." "$work_dir/"
    fi
    sync "$work_dir"
    if [[ "$subevaluation_scoped" = true ]]; then
        evaluation_host unmount-evidence
    else
        sudo -n umount "$runtime_work_dir"
    fi
    active_work_mount=""
    rmdir "$runtime_work_dir"
    validate_output_tree "$work_dir"
    find "$work_dir" -type f -exec chmod 0400 {} +
    find "$work_dir" -type d -exec chmod 0500 {} +
}

write_evidence_manifest() {
    evidence_manifest="$artifact_dir/evidence-manifest.json"
    local evidence_lines="$artifact_dir/.evidence-lines"
    while IFS= read -r -d '' path; do
        local relative="${path#"$artifact_dir/"}"
        printf '%s\t%s\t%s\n' "$relative" "$(sha256_file "$path")" "$(file_bytes "$path")"
    done < <(find "$work_dir" -type f -print0 | sort -z) > "$evidence_lines"
    jq -Rn --arg job_id "$job_id" --arg round_id "$round_id" \
        '[inputs | split("\t") | {path:.[0],sha256:.[1],bytes:(.[2]|tonumber)}] |
         {schema:1,kind:"sim-latency-evidence-manifest",job_id:$job_id,
          round_id:$round_id,artifacts:.}' < "$evidence_lines" > "$evidence_manifest"
    rm -f -- "$evidence_lines"
    chmod 0400 "$evidence_manifest"
}

emit_candidate_build_failure() {
    local build_log="$1"
    local build_status="$2"
    local code="candidate_build_failed" message="candidate did not pass the frozen offline build"
    if [ "$build_status" -eq 42 ]; then
        code="patch_does_not_apply"
        message="submission patch does not apply to the frozen epoch source"
    fi
    write_evaluation_progress failed "$replicates" 0
    if [ -f "$build_log" ] && [ "$MAX_BUILD_LOG_BYTES" -lt "$(file_bytes "$build_log")" ]; then
        tail -c "$MAX_BUILD_LOG_BYTES" "$build_log" > "$build_log.tail"
        mv "$build_log.tail" "$build_log"
    fi
    rm -f -- "$work_dir/candidate-build.json"
    [ -z "$(evaluation_docker ps -aq --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" ] ||
        die "candidate build failure left job containers"
    [ -z "$(evaluation_docker network ls -q --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" ] ||
        die "candidate build failure left job networks"
    remove_evaluation_sources

    local submission_error="$artifact_dir/submission-error.json"
    jq -n --arg job_id "$job_id" --arg round_id "$round_id" \
        --arg patch_sha256 "$patch_sha256" \
        --arg code "$code" --arg message "$message" \
        '{schema:1,kind:"submission",code:$code,message:$message,
          retriable:false,job_id:$job_id,round_id:$round_id,
          patch_sha256:$patch_sha256}' > "$submission_error"
    chmod 0400 "$submission_error"

    persist_evidence_tree
    write_evidence_manifest
    local complete_path="$artifact_dir/evaluation.complete.json"
    jq -n --arg job_id "$job_id" --arg round_id "$round_id" --argjson attempt "$attempt" \
        --arg base_image_id "$base_image_id" --arg patch_sha256 "$patch_sha256" \
        --arg providers_sha256 "$providers_sha256" \
        --arg baseline_sha256 "$baseline_sha256" \
        --arg submission_error_sha256 "$(sha256_file "$submission_error")" --arg code "$code" \
        --arg evidence_manifest_sha256 "$(sha256_file "$evidence_manifest")" \
        '{schema:1,kind:"sim-latency-worker-evaluation-complete",job_id:$job_id,
          round_id:$round_id,attempt:$attempt,base_image_id:$base_image_id,
          candidate_image_id:null,patch_sha256:$patch_sha256,
          providers_sha256:$providers_sha256,cleanup_complete:true,
          terminal_error:$code,
          artifacts:{baseline:$baseline_sha256,submission_error:$submission_error_sha256,
            evidence_manifest:$evidence_manifest_sha256}}' > "$complete_path"
    chmod 0400 "$complete_path"
    sync -d "$artifact_dir/baseline.json" "$submission_error" "$evidence_manifest" "$complete_path"
    sync "$artifact_dir"

    local artifact_records=()
    local relative path
    for relative in baseline.json submission-error.json evaluation-progress.json evaluation.complete.json evidence-manifest.json; do
        path="$artifact_dir/$relative"
        artifact_records+=("$(jq -cn --arg path "$relative" --arg sha256 "$(sha256_file "$path")" \
            --argjson bytes "$(file_bytes "$path")" '{path:$path,sha256:$sha256,bytes:$bytes}')")
    done
    local artifacts_json
    artifacts_json="$(printf '%s\n' "${artifact_records[@]}" | jq -s '.')"
    local security_json
    security_json="$(jq -cn \
        '{template_database_reset:false,redis_reset:false,cgroup_contained:false,
          resource_limits:false,management_cpu_reserved:true,
          management_memory_reserved:true,default_deny_network:true,offline_build:true,
          offline_build_resource_limits:true,
          no_production_secrets:true,structural_patch_check:true,
          accounting_complete:false,resource_report_complete:false,
          cleanup_complete:true,immutable_reports:true,cgroup_id:"",
          template_database_id:"",redis_generation_id:""}')"
    local eval_error_json
    eval_error_json="$(jq '{kind,code,message,retriable}' "$submission_error")"
    local result_tmp="$artifact_dir/.worker-result.tmp"
    jq -n --arg job_id "$job_id" --argjson eval_error "$eval_error_json" \
        --argjson security "$security_json" --argjson artifacts "$artifacts_json" \
        '{schema:1,job_id:$job_id,score:null,eval_error:$eval_error,
          security:$security,artifacts:$artifacts}' > "$result_tmp"
    sync -d "$result_tmp"
    [ ! -e "$result_path" ] || die "worker result path appeared during evaluation"
    mv "$result_tmp" "$result_path"
    chmod 0400 "$result_path"
    sync -d "$result_path"
    sync "$artifact_dir"
    log "terminal submission build failure: job=$job_id"
}

container_cgroup() {
    local container_id="$1" pid rel
    if [[ "$subevaluation_scoped" = true ]]; then
        rel="$(evaluation_host verify-id-map "$container_id" | jq -er '.cgroup_path')" || return
        [[ "$rel" = /* && "$rel" != *..* && "$rel" != *$'\n'* && "$rel" != *$'\r'* ]] || return 1
        [ -d "/sys/fs/cgroup$rel" ] || return 1
        printf '%s' "$rel"
        return
    fi
    pid="$(evaluation_docker inspect --format '{{.State.Pid}}' "$container_id")"
    [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
    rel="$(sudo -n awk -F: '$1 == "0" {print $3}' "/proc/$pid/cgroup")"
    [ -n "$rel" ] && [ -d "/sys/fs/cgroup$rel" ] || return 1
    printf '%s' "$rel"
}

read_cgroup_usage_usec() {
    awk '$1 == "usage_usec" {print $2}' "/sys/fs/cgroup$1/cpu.stat"
}

read_cgroup_peak() {
    local value
    value="$(<"/sys/fs/cgroup$1/memory.peak")"
    [[ "$value" =~ ^[0-9]+$ ]] || return 1
    printf '%s' "$value"
}

read_cgroup_oom_kills() {
    awk '$1 == "oom_kill" {print $2; found=1} END {if (!found) exit 1}' \
        "/sys/fs/cgroup$1/memory.events"
}

sample_cgroup_counters() {
    local target="$1"
    shift
    local rel usage peak oom cpu_usec peak_bytes oom_kills valid sample_tmp
    sample_tmp="$target.new"
    while :; do
        cpu_usec=0
        peak_bytes=0
        oom_kills=0
        valid=true
        for rel in "$@"; do
            if ! usage="$(read_cgroup_usage_usec "$rel" 2>/dev/null)"; then
                valid=false
                break
            fi
            if ! peak="$(read_cgroup_peak "$rel" 2>/dev/null)"; then
                valid=false
                break
            fi
            if ! oom="$(read_cgroup_oom_kills "$rel" 2>/dev/null)"; then
                valid=false
                break
            fi
            if [[ ! "$usage" =~ ^[0-9]+$ ]] || [[ ! "$peak" =~ ^[0-9]+$ ]] || [[ ! "$oom" =~ ^[0-9]+$ ]]; then
                valid=false
                break
            fi
            cpu_usec=$((cpu_usec + usage))
            peak_bytes=$((peak_bytes + peak))
            oom_kills=$((oom_kills + oom))
        done
        if [ "$valid" = true ]; then
            printf '%s %s %s\n' "$cpu_usec" "$peak_bytes" "$oom_kills" > "$sample_tmp"
            mv "$sample_tmp" "$target"
        fi
        sleep 0.1
    done
}

# Docker inspection can contain credentials and bind-source paths. Persist
# only this allowlist, before any policy failure or cleanup can discard it.
write_container_inspection() {
    local path="$1" pending="$1.new"
    jq '[.[] | {
          id:.Id,name:.Name,image_id:.Image,
          config:{image:.Config.Image,user:.Config.User,labels:.Config.Labels},
          host_config:{readonly_rootfs:.HostConfig.ReadonlyRootfs,
            memory:.HostConfig.Memory,memory_swap:.HostConfig.MemorySwap,
            pids_limit:.HostConfig.PidsLimit,cgroup_parent:.HostConfig.CgroupParent,
            cpuset_cpus:.HostConfig.CpusetCpus,cap_drop:.HostConfig.CapDrop,
            security_opt:.HostConfig.SecurityOpt,network_mode:.HostConfig.NetworkMode,
            ipv6_all_disabled:.HostConfig.Sysctls["net.ipv6.conf.all.disable_ipv6"],
            ipv6_default_disabled:.HostConfig.Sysctls["net.ipv6.conf.default.disable_ipv6"]},
          mounts:[.Mounts[]? | {type:.Type,destination:.Destination,rw:.RW}],
          state:{status:.State.Status,exit_code:.State.ExitCode,
            oom_killed:.State.OOMKilled,started_at:.State.StartedAt,
            finished_at:.State.FinishedAt,running:.State.Running,
            dead:.State.Dead,restarting:.State.Restarting,paused:.State.Paused,
            restart_count:.RestartCount,health_status:.State.Health.Status,
            health_failing_streak:.State.Health.FailingStreak}}]' > "$pending"
    chmod 0400 "$pending"
    mv -f -- "$pending" "$path"
}

baseline_csv=()
baseline_stderr=()
baseline_accounting=()
baseline_samples=()
baseline_resources=()
baseline_markers=()
baseline_manifests=()
candidate_csv=()
candidate_stderr=()
candidate_accounting=()
candidate_samples=()
candidate_resources=()
candidate_markers=()
candidate_manifests=()
run_accounting_records=()
run_resource_records=()
migration_hashes=()
redis_generations=()
progress_records=()
progress_path="$artifact_dir/evaluation-progress.json"

join_csv() {
    local IFS=,
    printf '%s' "$*"
}

write_evaluation_progress() {
    local phase="$1" baseline_completed="$2" candidate_completed="$3"
    local pending="$progress_path.new"
    printf '%s\n' "${progress_records[@]}" | jq -s \
        --arg job_id "$job_id" --arg round_id "$round_id" --arg phase "$phase" \
        --argjson replicate_count "$replicates" \
        --argjson baseline_completed "$baseline_completed" \
        --argjson candidate_completed "$candidate_completed" \
        --argjson updated_unix_ms "$(date +%s%3N)" \
        '{schema:1,kind:"sim-latency-evaluation-progress",job_id:$job_id,
          round_id:$round_id,phase:$phase,replicate_count:$replicate_count,
          baseline_completed:$baseline_completed,
          candidate_completed:$candidate_completed,
          updated_unix_ms:$updated_unix_ms,metrics:.}' > "$pending"
    chmod 0400 "$pending"
    mv -f -- "$pending" "$progress_path"
    sync -d "$progress_path"
}

run_live_comparison() {
    local index="$1" ordinal compare_name compare_cgroup comparison
    ordinal="$(printf '%02d' "$index")"
    compare_name="urnetwork-eval-${job_id//-/}-live-${ordinal}"
    compare_name="${compare_name:0:63}"
    compare_cgroup="urnetwork-evaluation-${job_id//-/}-live-${ordinal}.slice"
    compare_cgroup="${compare_cgroup:0:95}.slice"
    compare_cgroup="${compare_cgroup/.slice.slice/.slice}"
    if [ -n "$round_baseline_path" ]; then
        # Official score commands accept results.csv and resolve its run.json
        # sidecar; compare below accepts the manifests directly.
        comparison="$(evaluation_docker run --rm --name "$compare_name" \
            --network none --read-only --user 65532:65532 \
            --cpuset-cpus "$cpuset" \
            --memory "$SCORER_MEMORY_BYTES" --memory-swap "$SCORER_MEMORY_BYTES" \
            --pids-limit "$SCORER_PIDS_LIMIT" --cgroup-parent "$compare_cgroup" \
            --cap-drop ALL --security-opt no-new-privileges:true \
            --label "com.urnetwork.competition.job-id=$job_id" \
            --label 'com.urnetwork.competition.stage=live-progress' \
            --label "com.urnetwork.competition.round-id=$round_id" \
            --mount "type=bind,src=$work_dir/scorer-input,dst=/artifacts,readonly" \
            --entrypoint /opt/urnetwork/bin/sim-latency "${subevaluation_core_args[@]}" "${subevaluation_run_label_args[@]}" \
            "$base_image_id" score-progress \
            --run "$(join_csv "${candidate_csv[@]}")" \
            --baseline /artifacts/baseline.json)" || die "candidate-$ordinal live comparison failed"
    else
        comparison="$(evaluation_docker run --rm --name "$compare_name" \
            --network none --read-only --user 65532:65532 \
            --cpuset-cpus "$cpuset" \
            --memory "$SCORER_MEMORY_BYTES" --memory-swap "$SCORER_MEMORY_BYTES" \
            --pids-limit "$SCORER_PIDS_LIMIT" --cgroup-parent "$compare_cgroup" \
            --cap-drop ALL --security-opt no-new-privileges:true \
            --label "com.urnetwork.competition.job-id=$job_id" \
            --label 'com.urnetwork.competition.stage=live-progress' \
            --label "com.urnetwork.competition.round-id=$round_id" \
            --mount "type=bind,src=$work_dir/scorer-input,dst=/artifacts,readonly" \
            --entrypoint /opt/urnetwork/bin/sim-latency "${subevaluation_core_args[@]}" "${subevaluation_run_label_args[@]}" \
            "$base_image_id" compare \
            --a "$(join_csv "${candidate_manifests[@]}")" \
            --b "$(join_csv "${baseline_manifests[@]}")" \
            --p 0.05 --json)" || die "candidate-$ordinal live comparison failed"
    fi
    jq -e \
        '.alpha == 0.05 and (.metrics | type == "array") and
         ([.metrics[] | select(.name == "ttfb_p50_ms" or
             .name == "ttfb_p95_ms" or
             .name == "throughput_p50_bytes_per_s" or
             .name == "throughput_p95_bytes_per_s")] | length) == 4' \
        <<<"$comparison" >/dev/null || die "candidate-$ordinal live comparison is invalid"
    printf '%s' "$comparison"
}

record_stage_progress() {
    local role="$1" index="$2" run_manifest="$3"
    local comparison_json=null metric quantile value metric_comparison
    local p_improvement p_regression significance
    if [ "$role" = candidate ]; then
        comparison_json="$(run_live_comparison "$index")"
    fi
    for metric in \
        ttfb_p50_ms ttfb_p95_ms \
        throughput_p50_bytes_per_s throughput_p95_bytes_per_s; do
        value="$(evaluation_file jq -er --arg metric "$metric" \
            '.metrics[$metric].value |
             select(type == "number" and isfinite and . >= 0)' \
            "$run_manifest")" || die "$role-$index live metric $metric is invalid"
        case "$metric" in
            *_p50_*) quantile=p50 ;;
            *_p95_*) quantile=p95 ;;
            *) die "unsupported live metric $metric" ;;
        esac
        if [ "$role" = baseline ]; then
            p_improvement=null
            p_regression=null
            significance=baseline
        else
            metric_comparison="$(jq -ec --arg metric "$metric" \
                '.metrics[] | select(.name == $metric)' <<<"$comparison_json")" ||
                die "candidate-$index comparison omitted $metric"
            p_improvement="$(jq -c 'if .testable then (.p_a // 0) else null end' \
                <<<"$metric_comparison")"
            p_regression="$(jq -c 'if .testable then (.p_b // 0) else null end' \
                <<<"$metric_comparison")"
            significance="$(jq -r --argjson alpha 0.05 \
                'if .testable != true then "not_testable"
                 elif (.p_a // 0) <= $alpha then "improved"
                 elif (.p_b // 0) <= $alpha then "regressed"
                 else "not_significant" end' <<<"$metric_comparison")"
        fi
        progress_records+=("$(jq -cn \
            --arg role "$role" --argjson replicate "$index" \
            --arg metric "$metric" --arg quantile "$quantile" \
            --argjson value "$value" \
            --argjson p_improvement "$p_improvement" \
            --argjson p_regression "$p_regression" \
            --arg significance "$significance" \
            '{role:$role,replicate:$replicate,metric:$metric,
              quantile:$quantile,value:$value,
              p_improvement:$p_improvement,p_regression:$p_regression,
              significance:$significance}')")
    done
    if [ "$role" = baseline ]; then
        write_evaluation_progress baseline "$index" 0
    else
        write_evaluation_progress candidate "$replicates" "$index"
    fi
}

write_evaluation_progress preparing 0 0

run_stage() {
    local role="$1" index="$2" image="$3" build_sha="$4" simulator_sha="$5" candidate_patch_sha="$6"
    local ordinal evaluation_id stage_token project cgroup_parent stage_root output runner_env compose_env source
    ordinal="$(printf '%02d' "$index")"
    evaluation_id="${role}-${ordinal}-${job_id:0:8}"
    stage_token="${role}-${ordinal}"
    project="urnetwork-eval-${attempt_token}-${stage_token}"
    cgroup_parent="urnetwork-evaluation-${attempt_token}-${stage_token}.slice"
    stage_root="$work_dir/runs/$stage_token"
    output="$stage_root/output"
    runner_env="$stage_root/runner.env"
    compose_env="$stage_root/compose.env"
    if [ "$role" = baseline ]; then
        source="$baseline_source_root"
    else
        source="$candidate_source_root"
    fi
    install -d -m 0700 "$stage_root" "$output"

    stage_db_admin_password="$(new_secret)"
    stage_db_password="$(new_secret)"
    stage_redis_password="$(new_secret)"
    authenticate_local_mounts
    write_runner_env "$runner_env" "$evaluation_id" "$build_sha" "$simulator_sha" "$image" "$candidate_patch_sha"
    write_compose_env "$compose_env" "$project" "$role" "$image" "$runner_env" \
        "$work_dir/input" "$output" "$cgroup_parent" "$source"
    if [[ "$subevaluation_scoped" = true ]]; then
        evaluation_host prepare-output "$output"
    else
        sudo -n chown -R "$container_host_uid:$container_host_gid" "$output"
        sudo -n chmod 0700 "$output"
    fi

    active_project="$project"
    active_compose_env="$compose_env"
    compose_with "$project" "$compose_env" --profile run config >/dev/null
    compose_with "$project" "$compose_env" --profile run up --detach --wait postgres redis >&2
    # Only trusted backing images have started. Reject a host-addressed bridge
    # before migration, preflight or candidate package initialization can run.
    "$NETWORK_BOUNDARY" "${project}_evaluation" > "$stage_root/network-boundary.json" ||
        die "$stage_token network boundary failed before runner admission"
    local migration_json migration_path migration_sha
    migration_json="$(compose_run_with "$project" "$compose_env" --rm --no-deps --no-tty migrate)"
    jq -e '.schema == 1 and .database_version > 0 and .database_version == .migration_count' \
        <<<"$migration_json" >/dev/null || die "$stage_token migration gate failed"
    migration_path="$stage_root/migration.json"
    printf '%s\n' "$migration_json" > "$migration_path"
    migration_sha="$(sha256_file "$migration_path")"
    migration_hashes+=("$migration_sha")
    redis_generations+=("$(new_secret)")

    compose_run_with "$project" "$compose_env" --rm --no-deps --no-tty runner preflight >&2
    local runner_id="" postgres_id redis_id runner_cgroup postgres_cgroup redis_cgroup
    local inspect_path="$stage_root/containers.json" inspect_json
    postgres_id="$(compose_with "$project" "$compose_env" --profile run ps --all --quiet postgres)"
    redis_id="$(compose_with "$project" "$compose_env" --profile run ps --all --quiet redis)"
    [ -n "$postgres_id" ] && [ -n "$redis_id" ] || die "$stage_token backing container identity missing"
    inspect_json="$(evaluation_docker inspect "$postgres_id" "$redis_id")"
    write_container_inspection "$inspect_path" <<<"$inspect_json"
    postgres_cgroup="$(container_cgroup "$postgres_id")" || die "$stage_token postgres cgroup membership unavailable"
    redis_cgroup="$(container_cgroup "$redis_id")" || die "$stage_token redis cgroup membership unavailable"
    [ "${postgres_cgroup%/*}" = "${redis_cgroup%/*}" ] || die "$stage_token backing cgroup parents disagree"
    case "$postgres_cgroup" in
        *"/$cgroup_parent/"*) ;;
        *) die "$stage_token backing container escaped the dedicated cgroup parent" ;;
    esac
    local pre_run_oom_kills
    pre_run_oom_kills="$(read_cgroup_oom_kills "${postgres_cgroup%/*}")" ||
        die "$stage_token pre-run memory events unavailable"
    [ "$pre_run_oom_kills" = 0 ] || die "$stage_token pre-run resource containment failure"
    compose_with "$project" "$compose_env" --profile run up --no-deps --detach runner >&2
    runner_id="$(compose_with "$project" "$compose_env" --profile run ps --all --quiet runner)"
    [ -n "$runner_id" ] && [ -n "$postgres_id" ] && [ -n "$redis_id" ] || die "$stage_token container identity missing"
    inspect_json="$(evaluation_docker inspect "$runner_id" "$postgres_id" "$redis_id")"
    write_container_inspection "$inspect_path" <<<"$inspect_json"
    for _ in $(seq 1 200); do
        runner_cgroup="$(container_cgroup "$runner_id" 2>/dev/null || true)"
        postgres_cgroup="$(container_cgroup "$postgres_id" 2>/dev/null || true)"
        redis_cgroup="$(container_cgroup "$redis_id" 2>/dev/null || true)"
        [ -n "$runner_cgroup" ] && [ -n "$postgres_cgroup" ] && [ -n "$redis_cgroup" ] && break
        # A fast crash removes its live cgroup before the first sample. Its
        # immutable Docker identity and terminal state remain inspectable.
        [ "$(evaluation_docker inspect --format '{{.State.Status}}' "$runner_id")" != exited ] || break
        sleep 0.1
    done
    local cgroup_membership_available=false
    [ -n "$runner_cgroup" ] && [ -n "$postgres_cgroup" ] && [ -n "$redis_cgroup" ] && cgroup_membership_available=true
    for rel in "$runner_cgroup" "$postgres_cgroup" "$redis_cgroup"; do
        case "$rel" in
            "") ;;
            *"/$cgroup_parent/"*) ;;
            *) die "$stage_token container escaped the dedicated cgroup parent" ;;
        esac
    done

    local exit_code resource_sample sampler_pid="" cpu_usec peak_bytes sampled_oom_kills=0 parent_oom_kills
    resource_sample="$stage_root/resource-counters.txt"
    if [ "$cgroup_membership_available" = true ]; then
        sample_cgroup_counters "$resource_sample" "$runner_cgroup" "$postgres_cgroup" "$redis_cgroup" &
        sampler_pid=$!
        active_sampler_pid="$sampler_pid"
    fi
    exit_code="$(evaluation_docker wait "$runner_id")"
    if [ -n "$sampler_pid" ]; then
        kill "$sampler_pid" >/dev/null 2>&1 || true
        wait "$sampler_pid" >/dev/null 2>&1 || true
    fi
    active_sampler_pid=""
    evaluation_docker logs "$runner_id" >&2 || true
    inspect_json="$(evaluation_docker inspect "$runner_id" "$postgres_id" "$redis_id")"
    write_container_inspection "$inspect_path" <<<"$inspect_json"
    [[ "$exit_code" =~ ^(0|[1-9][0-9]{0,2})$ ]] && [ "$exit_code" -le 255 ] ||
        die "$stage_token runner exit status is invalid"
    jq -e --arg parent "$cgroup_parent" --arg image "$image" \
        --arg cpuset "$cpuset" \
        --arg runner_id "$runner_id" --arg postgres_id "$postgres_id" --arg redis_id "$redis_id" \
        --arg project "$project" --arg role "$role" --arg job_id "$job_id" --arg round_id "$round_id" \
        --argjson exit_code "$exit_code" \
        --arg config_local "$config_local_directory" \
        --arg vault_local "$vault_local_directory" \
        --arg source "$source" \
        --argjson runner_memory "$RUNNER_MEMORY_BYTES" \
        --argjson runner_pids "$RUNNER_PIDS_LIMIT" \
        --argjson postgres_memory "$POSTGRES_MEMORY_BYTES" \
        --argjson postgres_pids "$POSTGRES_PIDS_LIMIT" \
        --argjson redis_memory "$REDIS_MEMORY_BYTES" \
        --argjson redis_pids "$REDIS_PIDS_LIMIT" \
        'length == 3 and
         (map(select(.Name | endswith("-runner-1"))) | length == 1) and
         (map(select(.Name | endswith("-runner-1")))[0] |
          .Id == $runner_id and .Name == ("/" + $project + "-runner-1") and
          .Config.Image == $image and .Config.User == "65532:65532" and
          .HostConfig.ReadonlyRootfs == true and .HostConfig.Memory == $runner_memory and
          .HostConfig.MemorySwap == $runner_memory and .HostConfig.PidsLimit == $runner_pids and
          .HostConfig.CgroupParent == $parent and .State.Status == "exited" and
          .State.Running == false and .State.ExitCode == $exit_code and
          (.State.OOMKilled == false or ($role == "candidate" and $exit_code > 0 and .State.OOMKilled == true)) and
          (.HostConfig.CapDrop | index("ALL") != null) and
          (.HostConfig.SecurityOpt | index("no-new-privileges:true") != null) and
          ([.Mounts[] | select(.Destination | startswith("/runtime"))] | length == 2) and
          (any(.Mounts[]; .Type == "bind" and .Source == $config_local and
            .Destination == "/runtime/config/local" and .RW == false)) and
          (any(.Mounts[]; .Type == "bind" and .Source == $vault_local and
            .Destination == "/runtime/vault/local" and .RW == false)) and
          (any(.Mounts[]; .Type == "bind" and .Source == $source and
            .Destination == "/workspace" and .RW == false))) and
         (map(select(.Name | endswith("-postgres-1"))) | length == 1) and
         (map(select(.Name | endswith("-postgres-1")))[0] |
          .Id == $postgres_id and .Name == ("/" + $project + "-postgres-1") and
          .Config.User == "999:999" and .HostConfig.Memory == $postgres_memory and
          .HostConfig.MemorySwap == $postgres_memory and .HostConfig.PidsLimit == $postgres_pids and
          .State.Status == "running" and .State.Running == true and .State.ExitCode == 0 and
          .State.OOMKilled == false and
          .State.Health.Status == "healthy" and .State.Health.FailingStreak == 0) and
         (map(select(.Name | endswith("-redis-1"))) | length == 1) and
         (map(select(.Name | endswith("-redis-1")))[0] |
          .Id == $redis_id and .Name == ("/" + $project + "-redis-1") and
          .Config.User == "999:999" and .HostConfig.Memory == $redis_memory and
          .HostConfig.MemorySwap == $redis_memory and .HostConfig.PidsLimit == $redis_pids and
          .State.Status == "running" and .State.Running == true and .State.ExitCode == 0 and
          .State.OOMKilled == false and
          .State.Health.Status == "healthy" and .State.Health.FailingStreak == 0) and
         ([.[] | .HostConfig.CgroupParent == $parent and .HostConfig.ReadonlyRootfs == true and
           .HostConfig.CpusetCpus == $cpuset and
           .HostConfig.Sysctls["net.ipv6.conf.all.disable_ipv6"] == "1" and
           .HostConfig.Sysctls["net.ipv6.conf.default.disable_ipv6"] == "1" and
           .RestartCount == 0 and .HostConfig.RestartPolicy.Name == "no" and
           .State.Dead == false and .State.Paused == false and
           .State.Restarting == false and .State.Error == "" and
           .Config.Labels["com.docker.compose.project"] == $project and
           .Config.Labels["com.urnetwork.competition.job-id"] == $job_id and
           .Config.Labels["com.urnetwork.competition.round-id"] == $round_id and
           .Config.Labels["com.urnetwork.competition.stage"] == $role and
           ((.HostConfig.CapDrop // []) | index("ALL") != null) and
           ((.HostConfig.SecurityOpt // []) | index("no-new-privileges:true") != null)] | all)' \
        <<<"$inspect_json" >/dev/null || die "$stage_token live container policy mismatch"
    local network_id="${project}_evaluation"
    "$NETWORK_BOUNDARY" "$network_id" > "$stage_root/network-boundary.post.json" ||
        die "$stage_token network is not isolated"

    [ -n "$postgres_cgroup" ] && [ -n "$redis_cgroup" ] &&
        [ "${postgres_cgroup%/*}" = "${redis_cgroup%/*}" ] || die "$stage_token service cgroup membership unavailable"
    # The dedicated parent survives a fast runner exit and records backend-only
    # OOM kills even when Docker keeps reporting a healthy container init.
    parent_oom_kills="$(read_cgroup_oom_kills "${postgres_cgroup%/*}")" ||
        die "$stage_token parent memory events unavailable"
    [[ "$parent_oom_kills" =~ ^[0-9]+$ ]] || die "$stage_token parent memory events invalid"
    if [ -s "$resource_sample" ]; then
        read -r cpu_usec peak_bytes sampled_oom_kills < "$resource_sample"
        [[ "$cpu_usec" =~ ^[0-9]+$ ]] && [[ "$peak_bytes" =~ ^[0-9]+$ ]] &&
            [[ "$sampled_oom_kills" =~ ^[0-9]+$ ]] || die "$stage_token resource counter sample invalid"
    fi
    local postgres_oom_kills redis_oom_kills
    postgres_oom_kills="$(read_cgroup_oom_kills "$postgres_cgroup")" || die "$stage_token postgres memory events unavailable"
    redis_oom_kills="$(read_cgroup_oom_kills "$redis_cgroup")" || die "$stage_token redis memory events unavailable"
    [[ "$postgres_oom_kills" =~ ^[0-9]+$ ]] && [[ "$redis_oom_kills" =~ ^[0-9]+$ ]] ||
        die "$stage_token backing memory events invalid"
    [ "$parent_oom_kills" -ge "$((postgres_oom_kills + redis_oom_kills))" ] &&
        [ "$parent_oom_kills" -ge "$sampled_oom_kills" ] || die "$stage_token memory event attribution inconsistent"
    local resource_state
    resource_state="$(jq --arg parent "$cgroup_parent" --arg cpuset "$cpuset" \
        --argjson oom_kills "$parent_oom_kills" \
        --argjson backing_oom_kills "$((postgres_oom_kills + redis_oom_kills))" \
        '{exit_code:(map(select(.Name | endswith("-runner-1")))[0].State.ExitCode),
          oom_killed:(any(.[]; .State.OOMKilled == true) or $oom_kills > 0),
          runner_oom_kills:($oom_kills - $backing_oom_kills),backing_oom_kills:$backing_oom_kills,
          runner_oom_killed:(map(select(.Name | endswith("-runner-1")))[0].State.OOMKilled),
          hard_killed:any(.[]; .State.ExitCode == 137),
          limit_escape:any(.[]; .HostConfig.CgroupParent != $parent or .HostConfig.CpusetCpus != $cpuset)}' \
        <<<"$inspect_json")"
    printf '%s\n' "$resource_state" > "$stage_root/container-resource-state.json"
    chmod 0400 "$stage_root/container-resource-state.json"
    unset inspect_json
    jq -e '.backing_oom_kills == 0 and .limit_escape == false and
        (.runner_oom_killed == false or .runner_oom_kills > 0)' <<<"$resource_state" >/dev/null ||
        die "$stage_token resource containment failure"

    if [ "$exit_code" -ne 0 ]; then
        if [ "$role" = candidate ]; then
            # Only trusted host inspection may publish this terminal failure;
            # no candidate mount contains the attempt-root sidecar or its temp.
            local failure_path="$artifact_dir/evaluator-failure.json" failure_tmp="$artifact_dir/.evaluator-failure.json.new"
            [ ! -e "$failure_path" ] && [ ! -L "$failure_path" ] &&
                [ ! -e "$failure_tmp" ] && [ ! -L "$failure_tmp" ] || die "stage failure path already exists"
            jq -n --arg job_id "$job_id" --arg round_id "$round_id" \
                --argjson attempt "$attempt" --argjson exit_code "$exit_code" \
                '{schema:1,kind:"sim-latency-stage-failure",job_id:$job_id,round_id:$round_id,
                  attempt:$attempt,role:"candidate",stage:"run",exit_code:$exit_code,
                  error:{kind:"submission",code:"run_process_failed",
                    message:"candidate runner exited unsuccessfully",retriable:false}}' > "$failure_tmp"
            chmod 0400 "$failure_tmp"
            sync -d "$failure_tmp"
            mv -- "$failure_tmp" "$failure_path"
            sync "$artifact_dir"
        fi
        die "$stage_token runner exited $exit_code"
    fi
    [ "$cgroup_membership_available" = true ] || die "$stage_token cgroup membership unavailable"
    [ -s "$resource_sample" ] || die "$stage_token resource counter sample missing"
    jq -e '.oom_killed == false and .hard_killed == false' <<<"$resource_state" >/dev/null ||
        die "$stage_token resource containment failure"
    rm -f -- "$resource_sample"

    local started_at finished_at resource_start_ms resource_end_ms
    started_at="$(jq -er 'map(select(.name | endswith("-runner-1")))[0].state.started_at' "$inspect_path")"
    finished_at="$(jq -er 'map(select(.name | endswith("-runner-1")))[0].state.finished_at' "$inspect_path")"
    resource_start_ms="$(date --date="$started_at" +%s%3N)"
    resource_end_ms="$(date --date="$finished_at" +%s%3N)"

    # Resource counters and timestamps have been captured. Prospective output
    # ownership cannot move until the whole cohort has stopped and joined.
    if [[ "$subevaluation_scoped" = true ]]; then
        compose_with "$project" "$compose_env" --profile run down --volumes --remove-orphans >&2
        evaluation_host reclaim-output "$output"
    fi

    local run_dir="$output/$evaluation_id"
    evaluation_file test -s "$run_dir/run.json" || die "$stage_token run manifest missing"
    evaluation_file test -s "$run_dir/accounting.source.json" || die "$stage_token provider accounting source missing"
    evaluation_file jq -e --arg evaluation_id "$evaluation_id" \
        '.schema == 1 and .kind == "sim-latency-provider-accounting-source" and
         .evaluation_id == $evaluation_id and .complete == true and .provider_egress_bytes >= 0' \
        "$run_dir/accounting.source.json" >/dev/null || die "$stage_token provider accounting source invalid"
    local accounting_tmp="$stage_root/accounting.json"
    evaluation_file jq \
        '{schema:1,kind:"sim-latency-accounting",evaluation_id:.evaluation_id,
          complete:.complete,measure_start_ms:.measure_start_ms,
          measure_end_ms:.measure_end_ms,provider_egress_bytes:.provider_egress_bytes}' \
        "$run_dir/accounting.source.json" > "$accounting_tmp"
    evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
        "$accounting_tmp" "$run_dir/accounting.json"
    local resource_tmp="$stage_root/resources.json"
    jq -n \
        --arg evaluation_id "$evaluation_id" \
        --arg cgroup_id "$cgroup_parent" \
        --argjson measurement_start_ms "$resource_start_ms" \
        --argjson measurement_end_ms "$resource_end_ms" \
        --argjson cpu_seconds "$(awk -v value="$cpu_usec" 'BEGIN {printf "%.6f", value / 1000000}')" \
        --argjson peak_rss_bytes "$peak_bytes" \
        --argjson resource_state "$resource_state" \
        '{schema:1,kind:"sim-latency-resource-report",evaluation_id:$evaluation_id,
          cgroup_id:$cgroup_id,measurement_start_ms:$measurement_start_ms,
          measurement_end_ms:$measurement_end_ms,complete:true,
          exit_code:$resource_state.exit_code,oom_killed:$resource_state.oom_killed,
          hard_killed:$resource_state.hard_killed,limit_escape:$resource_state.limit_escape,
          measurement_missing:false,cpu_seconds:$cpu_seconds,
          peak_rss_bytes:$peak_rss_bytes}' > "$resource_tmp"
    evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
        "$resource_tmp" "$run_dir/resources.json"
    evaluation_file sync -d "$run_dir/accounting.json" "$run_dir/resources.json"
    validate_output_tree "$output"

    local stats_root
    stats_root="$(evaluation_file jq -er '.stats_root' "$run_dir/run.json")"
    case "$stats_root" in
        "/artifacts/$evaluation_id/site/stats/"*) ;;
        *) die "$stage_token stats root identity mismatch" ;;
    esac
    local csv="/artifacts/$evaluation_id/results.csv"
    local stderr="/artifacts/$evaluation_id/stderr.log"
    local accounting="/artifacts/$evaluation_id/accounting.json"
    local resources="/artifacts/$evaluation_id/resources.json"
    local marker="/artifacts/$evaluation_id/run.complete.json"
    local manifest="/artifacts/$evaluation_id/run.json"
    if [ "$role" = baseline ]; then
        baseline_csv+=("$csv")
        baseline_stderr+=("$stderr")
        baseline_accounting+=("$accounting")
        baseline_samples+=("$stats_root")
        baseline_resources+=("$resources")
        baseline_markers+=("$marker")
        baseline_manifests+=("$manifest")
    else
        candidate_csv+=("$csv")
        candidate_stderr+=("$stderr")
        candidate_accounting+=("$accounting")
        candidate_samples+=("$stats_root")
        candidate_resources+=("$resources")
        candidate_markers+=("$marker")
        candidate_manifests+=("$manifest")
    fi
    local provider_bytes
    provider_bytes="$(evaluation_file jq -er '.provider_egress_bytes' "$run_dir/accounting.json")"
    run_accounting_records+=("$(jq -cn --arg evaluation_id "$evaluation_id" --arg role "$role" \
        --arg path "$accounting" --arg sha256 "$(evaluation_file sha256sum "$run_dir/accounting.json" | awk '{print $1}')" \
        --argjson bytes "$(evaluation_file stat -c '%s' "$run_dir/accounting.json")" \
        --argjson provider_egress_bytes "$provider_bytes" \
        '{evaluation_id:$evaluation_id,role:$role,path:$path,sha256:$sha256,bytes:$bytes,
          provider_egress_bytes:$provider_egress_bytes}')")
    run_resource_records+=("$(jq -cn --arg evaluation_id "$evaluation_id" --arg role "$role" \
        --arg path "$resources" --arg sha256 "$(evaluation_file sha256sum "$run_dir/resources.json" | awk '{print $1}')" \
        --argjson bytes "$(evaluation_file stat -c '%s' "$run_dir/resources.json")" \
        --argjson cpu_seconds "$(awk -v value="$cpu_usec" 'BEGIN {printf "%.6f", value / 1000000}')" \
        --argjson peak_rss_bytes "$peak_bytes" \
        '{evaluation_id:$evaluation_id,role:$role,path:$path,sha256:$sha256,bytes:$bytes,
          cpu_seconds:$cpu_seconds,peak_rss_bytes:$peak_rss_bytes}')")

    if [[ "$subevaluation_scoped" != true ]]; then
        compose_with "$project" "$compose_env" --profile run down --volumes --remove-orphans >&2
    fi
    [ -z "$(evaluation_docker ps -aq --filter "label=com.urnetwork.competition.job-id=$job_id" \
        --filter "label=com.urnetwork.competition.stage=$role" "${subevaluation_cleanup_filter_args[@]}")" ] || die "$stage_token cleanup left containers"
    evaluation_file cp -a "$output/." "$work_dir/scorer-input/"
    if [[ "$subevaluation_scoped" = true ]]; then
        find "$work_dir/scorer-input" -type d -exec chmod 0555 {} +
        find "$work_dir/scorer-input" -type f -exec chmod 0444 {} +
        chmod 0755 "$work_dir/scorer-input"
    fi
    validate_output_tree "$work_dir/scorer-input"
    record_stage_progress "$role" "$index" "$run_dir/run.json"
    authenticate_local_mounts
    active_project=""
    active_compose_env=""
    rm -f -- "$runner_env" "$compose_env" "$accounting_tmp" "$resource_tmp"
    if [[ "$subevaluation_scoped" != true ]]; then
        sudo -n chown -R "$worker_uid:$worker_gid" "$stage_root"
    fi
    log "$stage_token complete"
}

# Build submitted code only after the trusted round baseline has been measured
# or authenticated. Keeping this as a function lets the first round evaluation
# establish its control before any untrusted compiler workload can perturb the
# host used to measure that control.
build_candidate() {
write_evaluation_progress building "$replicates" 0
log "building authenticated candidate image offline"
candidate_build_json="$work_dir/candidate-build.json"
candidate_build_log="$work_dir/candidate-build.log"
candidate_build_pipe="$work_dir/.candidate-build.pipe"
mkfifo -m 0600 "$candidate_build_pipe"
{ head -c "$MAX_BUILD_LOG_BYTES"; cat >/dev/null; } \
    < "$candidate_build_pipe" > "$candidate_build_log" &
active_build_log_pid=$!
active_build_log_pipe="$candidate_build_pipe"
trap - ERR
set +e
$BUILD_SUBMISSION "${source_mode_args[@]}" --allow-local-base --base-image "$base_build_ref" \
    --source-root "$candidate_source_root" \
    --patch "$patch_path" --policy "$policy_path" \
    > "$candidate_build_json" 2> "$candidate_build_pipe"
candidate_build_status=$?
wait "$active_build_log_pid"
candidate_build_log_status=$?
active_build_log_pid=""
rm -f -- "$candidate_build_pipe"
active_build_log_pipe=""
set -e
trap 'on_error "$LINENO" "$?"' ERR
[ "$candidate_build_log_status" -eq 0 ] || die "bounded candidate build log capture failed"
if [ "$candidate_build_status" -ne 0 ]; then
    if [ "$candidate_build_status" -eq 2 ] ||
       ! evaluation_docker info >/dev/null 2>&1 ||
       ! evaluation_docker image inspect "$base_image_id" >/dev/null 2>&1; then
        die "candidate builder failed because evaluator infrastructure is unavailable"
    fi
    emit_candidate_build_failure "$candidate_build_log" "$candidate_build_status"
    exit 0
fi
chmod 0400 "$candidate_build_json" "$candidate_build_log"
readonly candidate_build_keys='["base_image_id","base_sha","builder_sha256","candidate_commits","candidate_commits_sha256","candidate_sha","image","image_id","image_key","original_source_identity_sha256","patch_sha256","patch_validator_sha256","policy_sha256","schema"]'
jq -e --argjson candidate_build_keys "$candidate_build_keys" \
    --argjson repositories "$repository_names_json" \
    'type == "object" and .schema == 1 and ((keys | sort) == $candidate_build_keys) and
     (.image | type == "string" and length > 0) and
     (.image_id | type == "string" and test("^sha256:[0-9a-f]{64}$")) and
     (.base_image_id | type == "string" and test("^sha256:[0-9a-f]{64}$")) and
     (.base_sha | type == "string" and test("^[0-9a-f]{40}$")) and
     (.candidate_sha | type == "string" and test("^[0-9a-f]{40}$")) and
     (.patch_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     (.policy_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     (.builder_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     (.patch_validator_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     (.candidate_commits_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     (.original_source_identity_sha256 | type == "string" and test("^[0-9a-f]{64}$")) and
     ((.candidate_commits | keys) == ($repositories | sort)) and
     (.candidate_commits | all(.[]; type == "string" and test("^[0-9a-f]{40}$"))) and
     (.image_key | type == "string" and test("^[0-9a-f]{64}$"))' \
    "$candidate_build_json" >/dev/null || die "candidate build record is invalid"
candidate_image_id="$(jq -er '.image_id' "$candidate_build_json")"
candidate_sha="$(jq -er '.candidate_sha' "$candidate_build_json")"
[ "$(jq -er '.base_image_id' "$candidate_build_json")" = "$base_image_id" ] || die "candidate base identity mismatch"
[ "$(jq -er '.base_sha' "$candidate_build_json")" = "$base_sha" ] || die "candidate base SHA mismatch"
[ "$(jq -er '.patch_sha256' "$candidate_build_json")" = "$patch_sha256" ] || die "candidate patch identity mismatch"
[ "$(jq -er '.policy_sha256' "$candidate_build_json")" = "$policy_sha256" ] || die "candidate policy identity mismatch"
[ "$(jq -er '.builder_sha256' "$candidate_build_json")" = "$builder_sha256" ] || die "candidate builder identity mismatch"
[ "$(jq -er '.patch_validator_sha256' "$candidate_build_json")" = "$patch_validator_sha256" ] || die "candidate patch-validator identity mismatch"
[ "$(jq -er '.original_source_identity_sha256' "$candidate_build_json")" = "$candidate_original_source_identity_sha256" ] || die "candidate original source identity mismatch"
candidate_commits_json="$(jq -cS '.candidate_commits' "$candidate_build_json")"
candidate_commits_sha256="$(jq -S '.candidate_commits' "$candidate_build_json" | sha256sum | awk '{print $1}')"
[ "$(jq -er '.candidate_commits_sha256' "$candidate_build_json")" = "$candidate_commits_sha256" ] || die "candidate commit-map digest mismatch"
jq -e --argjson commits "$candidate_commits_json" '.repositories == $commits' \
    "$candidate_source_root/.evaluation-source.json" >/dev/null || die "temporary candidate commit map does not match its image"
[ "$(jq -er '.image_key' "$candidate_build_json")" = "$image_key" ] || die "candidate image key mismatch"
[ "$(jq -er '.repositories.server' "$candidate_source_root/.evaluation-source.json")" = "$candidate_sha" ] ||
    die "temporary candidate checkout does not match the candidate image"
[ "$(jq -er '.candidate_patch_sha256' "$candidate_source_root/.evaluation-source.json")" = "$patch_sha256" ] ||
    die "temporary candidate checkout does not match the canonical patch"
[ "$(evaluation_docker image inspect --format '{{.Id}}' "$candidate_image_id")" = "$candidate_image_id" ] ||
    die "candidate image id is unavailable or changed"
candidate_identity="$(evaluation_docker run --rm "${subevaluation_legacy_probe_args[@]}" \
    --mount "type=bind,src=$candidate_source_root,dst=/workspace,readonly" \
    "${subevaluation_probe_args[@]}" "${subevaluation_docker_args[@]}" "$candidate_image_id" identity)"
candidate_simulator_sha256="$(jq -er '.simulator_sha256' <<<"$candidate_identity")"
jq -e --arg base_sha "$base_sha" --arg build_sha "$candidate_sha" \
    --arg patch_sha "$patch_sha256" --arg policy_sha "$policy_sha256" \
    --arg builder_sha "$builder_sha256" --arg image_key "$image_key" \
    --arg patch_validator_sha256 "$patch_validator_sha256" \
    --arg candidate_commits_sha256 "$candidate_commits_sha256" \
    --arg original_source_identity_sha256 "$candidate_original_source_identity_sha256" \
    --arg candidate_source_identity_sha256 "$(sha256_file "$candidate_source_root/.evaluation-source.json")" \
    --argjson candidate_commits "$candidate_commits_json" \
    '.schema == 1 and .image_kind == "submission" and .base_sha == $base_sha and
     .build_sha == $build_sha and .patch_sha256 == $patch_sha and
     .policy_sha256 == $policy_sha and .builder_sha256 == $builder_sha and
     .image_key == $image_key and (.simulator_sha256 | test("^[0-9a-f]{64}$")) and
     .patch_validator_sha256 == $patch_validator_sha256 and
     .candidate_commits_sha256 == $candidate_commits_sha256 and
     .original_source_identity_sha256 == $original_source_identity_sha256 and
     .candidate_source_identity_sha256 == $candidate_source_identity_sha256 and
     .source_materialization == "required-readonly-run-source/v1" and .builtin_source_kind == "pristine-evaluator-base" and
     .candidate_commits == $candidate_commits and
     (.paths | type == "array")' \
    <<<"$candidate_identity" >/dev/null || die "candidate image identity is invalid"
if [[ "$phase_source_workspace" = true ]]; then
    restore_phase_baseline_checkout
fi
authenticate_protected_simulator_tree
write_source_evidence false
seal_evaluation_source "$candidate_source_root" "$candidate_sha" "$patch_sha256"
if [[ "$phase_source_workspace" = true ]]; then
    retire_phase_source_checkout "$baseline_source_root"
fi
}

seal_evaluation_source "$baseline_source_root" "$base_sha" ""

# Refuse source-percent/request-fraction mismatches before paying for any
# baseline run. The pristine image performs this metadata-only check offline.
evaluation_docker run --rm --network none --read-only --cap-drop ALL \
    --security-opt no-new-privileges:true --cpuset-cpus "$management_cpuset" \
    --memory "$SCORER_MEMORY_LIMIT" --memory-swap "$SCORER_MEMORY_LIMIT" --pids-limit "$SCORER_PIDS_LIMIT" \
    --env APEX_SIM_BIN=/opt/urnetwork/bin/sim-latency \
    --env "APEX_SIM_SHA256=$base_simulator_sha256" \
    --env "APEX_EPOCH=$source_epoch" --env "APEX_TAKEOVER_MARGIN=$takeover_margin" \
    --env "APEX_G2_VOLUME_POLICY=$g2_volume_policy" \
    --env "APEX_WORK_COVERAGE_POLICY_JSON=$work_coverage_policy" \
    "${subevaluation_docker_args[@]}" "$base_image_id" margin-preflight >&2 || die "source epoch takeover margin preflight failed"

if [ -n "$round_baseline_path" ]; then
    jq -e --arg round_id "$round_id" --arg providers_sha256 "$providers_sha256" \
        --arg scorer_version "$scorer_version" --argjson replicates "$replicates" \
        --arg g2_volume_policy "$g2_volume_policy" \
        --argjson coverage "$work_coverage_policy" \
        --argjson request_timeout_ms "$request_timeout_ms" \
        --argjson takeover_margin "$takeover_margin" \
        '.score_schema == 1 and .kind == "sim-latency-score-baseline" and
         .scorer_version == $scorer_version and .round_id == $round_id and
         (.g2_volume_policy // "") == $g2_volume_policy and
         (.work_coverage_policy // null) == $coverage and
         .config_sha256 == $providers_sha256 and
         .request_timeout_ms == $request_timeout_ms and
         .takeover_margin == $takeover_margin and
         (.replicates | type == "array" and length == $replicates) and
         all(.replicates[];
           (.live_metrics | type == "object" and
            (keys | sort) == ["throughput_p50_bytes_per_s","throughput_p95_bytes_per_s","ttfb_p50_ms","ttfb_p95_ms"] and
            all(.[]; .value >= 0 and .n > 0 and (.block_se // 0) >= 0)))' \
        "$round_baseline_path" >/dev/null || die "frozen round baseline contract mismatch"
    evaluation_sealed_copy "$worker_uid" "$worker_gid" \
        "$round_baseline_path" "$artifact_dir/baseline.json"
    evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
        "$artifact_dir/baseline.json" "$work_dir/scorer-input/baseline.json"
    baseline_sha256="$(sha256_file "$artifact_dir/baseline.json")"
    [ "$baseline_sha256" = "$round_baseline_sha256" ] || die "materialized round baseline hash mismatch"
    while IFS= read -r progress_record; do
        progress_records+=("$progress_record")
    done < <(jq -c '
        .replicates | to_entries[] as $replicate |
        $replicate.value.live_metrics | to_entries[] |
        {role:"baseline",replicate:($replicate.key + 1),metric:.key,
         quantile:(if (.key | contains("_p50_")) then "p50" else "p95" end),
         value:.value.value,p_improvement:null,p_regression:null,significance:"baseline"}' \
        "$artifact_dir/baseline.json")
    write_evaluation_progress baseline "$replicates" 0
else
    for ((i = 1; i <= replicates; i++)); do
        run_stage baseline "$i" "$base_image_id" "$base_sha" "$base_simulator_sha256" "$EMPTY_PATCH_SHA256"
    done
fi

score_runner_env="$work_dir/scorer.env"
score_compose_env="$work_dir/scorer-compose.env"
if [ -z "$round_baseline_path" ]; then
stage_db_admin_password="$(new_secret)"
stage_db_password="$(new_secret)"
stage_redis_password="$(new_secret)"
write_runner_env "$score_runner_env" "score-${job_id:0:8}" "$base_sha" "$base_simulator_sha256" "$base_image_id" "$EMPTY_PATCH_SHA256"
sed -i 's|^APEX_PROVIDERS_FILE=.*|APEX_PROVIDERS_FILE=/artifacts/providers.yml|' "$score_runner_env"
chmod 0600 "$score_runner_env"
printf '%s\n' \
    "APEX_ROUND_ID=$round_id" \
    "APEX_TAKEOVER_MARGIN=$takeover_margin" \
    "APEX_BASELINE_RUNS=$(join_csv "${baseline_csv[@]}")" \
    "APEX_BASELINE_STDERR=$(join_csv "${baseline_stderr[@]}")" \
    "APEX_BASELINE_ACCOUNTING=$(join_csv "${baseline_accounting[@]}")" \
    "APEX_BASELINE_SAMPLES=$(join_csv "${baseline_samples[@]}")" \
    "APEX_BASELINE_RESOURCES=$(join_csv "${baseline_resources[@]}")" \
    "APEX_BASELINE_MARKERS=$(join_csv "${baseline_markers[@]}")" \
    'APEX_BASELINE_MANIFEST=/score-output/baseline.json' \
    >> "$score_runner_env"
chmod 0400 "$score_runner_env"

baseline_score_output="$work_dir/baseline-score-output"
install -d -m 0700 "$baseline_score_output"
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_host prepare-output "$baseline_score_output"
else
    sudo -n chown "$container_host_uid:$container_host_gid" "$baseline_score_output"
fi
score_project="urnetwork-eval-${attempt_token}-baseline-score"
score_cgroup_parent="urnetwork-evaluation-${attempt_token}-baseline-score.slice"
write_compose_env "$score_compose_env" "$score_project" score "$base_image_id" "$score_runner_env" \
    "$work_dir/scorer-input" "$baseline_score_output" "$score_cgroup_parent" "$baseline_source_root"
sed -i 's/^EVALUATION_ACTION=.*/EVALUATION_ACTION=baseline/' "$score_compose_env"
active_project="$score_project"
active_compose_env="$score_compose_env"
compose_with "$score_project" "$score_compose_env" --profile score up --detach scorer >&2
scorer_id="$(compose_with "$score_project" "$score_compose_env" --profile score ps --all --quiet scorer)"
[ -n "$scorer_id" ] || die "baseline scorer container missing"
scorer_exit="$(evaluation_docker wait "$scorer_id")"
baseline_scorer_log="$work_dir/baseline-scorer.log"
evaluation_docker logs "$scorer_id" > "$baseline_scorer_log" 2>&1 || true
cat "$baseline_scorer_log" >&2
chmod 0400 "$baseline_scorer_log"
[ "$scorer_exit" -eq 0 ] || die "baseline scorer exited $scorer_exit"
evaluation_docker inspect "$scorer_id" | jq -e --arg parent "$score_cgroup_parent" \
    --arg image "$base_image_id" --arg cpuset "$cpuset" \
    '.[0].Config.User == "65532:65532" and .[0].HostConfig.ReadonlyRootfs == true and
     .[0].HostConfig.NetworkMode == "none" and .[0].HostConfig.Memory == 4294967296 and
     .[0].HostConfig.MemorySwap == 4294967296 and .[0].HostConfig.PidsLimit == 1024 and
     .[0].Config.Image == $image and .[0].HostConfig.CgroupParent == $parent and
     .[0].HostConfig.CpusetCpus == $cpuset and
     (.[0].HostConfig.CapDrop | index("ALL") != null) and
     (.[0].HostConfig.SecurityOpt | index("no-new-privileges:true") != null)' >/dev/null ||
    die "baseline scorer containment mismatch"
if [[ "$subevaluation_scoped" != true ]]; then
    evaluation_file test -s "$baseline_score_output/baseline.json" || die "baseline manifest missing"
fi
compose_with "$score_project" "$score_compose_env" --profile score down --volumes --remove-orphans >&2
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_host reclaim-output "$baseline_score_output"
    test -s "$baseline_score_output/baseline.json" || die "baseline manifest missing"
fi
active_project=""
active_compose_env=""
evaluation_sealed_copy "$worker_uid" "$worker_gid" \
    "$baseline_score_output/baseline.json" "$artifact_dir/baseline.json"
evaluation_sealed_copy "$container_host_uid" "$container_host_gid" \
    "$artifact_dir/baseline.json" "$work_dir/scorer-input/baseline.json"
baseline_sha256="$(sha256_file "$artifact_dir/baseline.json")"
fi

# Nothing from trusted baseline scoring is needed while building the
# submission. Removing the ephemeral environment also keeps its one-time
# backing-service credentials out of a terminal build-failure archive.
rm -f -- "$score_runner_env" "$score_compose_env"
if [[ "$phase_source_workspace" = true ]]; then
    # The shared baseline is already authenticated. Keep the full pristine
    # checkout out of the evidence mount while the tracked compiler runs.
    retire_phase_source_checkout "$baseline_source_root"
fi
build_candidate
if [[ "$subevaluation_scoped" = true ]]; then
    subevaluation_retire_build "$work_dir/build-retirement.json" || die "build retirement did not prove its bounded frozen memory phase"
fi
for ((i = 1; i <= replicates; i++)); do
    run_stage candidate "$i" "$candidate_image_id" "$candidate_sha" "$candidate_simulator_sha256" "$patch_sha256"
done
if [[ "$phase_source_workspace" = true ]]; then
    retire_phase_source_checkout "$candidate_source_root"
    restore_phase_baseline_checkout
fi
write_evaluation_progress scoring "$replicates" "$replicates"

# Rebuild the scorer environment for candidate scoring; no baseline path was
# ever mounted into a candidate runner.
stage_db_admin_password="$(new_secret)"
stage_db_password="$(new_secret)"
stage_redis_password="$(new_secret)"
[ ! -e "$score_runner_env" ] || chmod 0600 "$score_runner_env"
write_runner_env "$score_runner_env" "score-${job_id:0:8}" "$base_sha" "$base_simulator_sha256" "$base_image_id" "$EMPTY_PATCH_SHA256"
sed -i 's|^APEX_PROVIDERS_FILE=.*|APEX_PROVIDERS_FILE=/artifacts/providers.yml|' "$score_runner_env"
chmod 0600 "$score_runner_env"
printf '%s\n' \
    'APEX_BASELINE_MANIFEST=/artifacts/baseline.json' \
    "APEX_BASELINE_SHA256=$baseline_sha256" \
    "APEX_CANDIDATE_RUNS=$(join_csv "${candidate_csv[@]}")" \
    "APEX_CANDIDATE_STDERR=$(join_csv "${candidate_stderr[@]}")" \
    "APEX_CANDIDATE_ACCOUNTING=$(join_csv "${candidate_accounting[@]}")" \
    "APEX_CANDIDATE_SAMPLES=$(join_csv "${candidate_samples[@]}")" \
    "APEX_CANDIDATE_RESOURCES=$(join_csv "${candidate_resources[@]}")" \
    "APEX_CANDIDATE_MARKERS=$(join_csv "${candidate_markers[@]}")" \
    'APEX_SCORE_OUTPUT=/score-output/score.json' \
    >> "$score_runner_env"
chmod 0400 "$score_runner_env"

candidate_score_output="$work_dir/candidate-score-output"
install -d -m 0700 "$candidate_score_output"
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_host prepare-output "$candidate_score_output"
else
    sudo -n chown "$container_host_uid:$container_host_gid" "$candidate_score_output"
fi
score_project="urnetwork-eval-${attempt_token}-candidate-score"
score_cgroup_parent="urnetwork-evaluation-${attempt_token}-candidate-score.slice"
write_compose_env "$score_compose_env" "$score_project" score "$base_image_id" "$score_runner_env" \
    "$work_dir/scorer-input" "$candidate_score_output" "$score_cgroup_parent" "$baseline_source_root"
sed -i 's/^EVALUATION_ACTION=.*/EVALUATION_ACTION=score/' "$score_compose_env"
active_project="$score_project"
active_compose_env="$score_compose_env"
compose_with "$score_project" "$score_compose_env" --profile score up --detach scorer >&2
scorer_id="$(compose_with "$score_project" "$score_compose_env" --profile score ps --all --quiet scorer)"
[ -n "$scorer_id" ] || die "candidate scorer container missing"
scorer_exit="$(evaluation_docker wait "$scorer_id")"
candidate_scorer_log="$work_dir/candidate-scorer.log"
evaluation_docker logs "$scorer_id" > "$candidate_scorer_log" 2>&1 || true
cat "$candidate_scorer_log" >&2
chmod 0400 "$candidate_scorer_log"
[ "$scorer_exit" -eq 0 ] || die "candidate scorer exited $scorer_exit"
evaluation_docker inspect "$scorer_id" | jq -e --arg parent "$score_cgroup_parent" \
    --arg image "$base_image_id" --arg cpuset "$cpuset" \
    '.[0].Config.User == "65532:65532" and .[0].HostConfig.ReadonlyRootfs == true and
     .[0].HostConfig.NetworkMode == "none" and .[0].HostConfig.Memory == 4294967296 and
     .[0].HostConfig.MemorySwap == 4294967296 and .[0].HostConfig.PidsLimit == 1024 and
     .[0].Config.Image == $image and .[0].HostConfig.CgroupParent == $parent and
     .[0].HostConfig.CpusetCpus == $cpuset and
     (.[0].HostConfig.CapDrop | index("ALL") != null) and
     (.[0].HostConfig.SecurityOpt | index("no-new-privileges:true") != null)' >/dev/null ||
    die "candidate scorer containment mismatch"
if [[ "$subevaluation_scoped" != true ]]; then
    evaluation_file test -s "$candidate_score_output/score.json" || die "score output missing"
fi
compose_with "$score_project" "$score_compose_env" --profile score down --volumes --remove-orphans >&2
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_host reclaim-output "$candidate_score_output"
    test -s "$candidate_score_output/score.json" || die "score output missing"
fi
active_project=""
active_compose_env=""
evaluation_sealed_copy "$worker_uid" "$worker_gid" \
    "$candidate_score_output/score.json" "$artifact_dir/score.json"

printf '%s\n' "${run_accounting_records[@]}" | jq -s \
    --arg job_id "$job_id" --arg round_id "$round_id" \
    '{schema:1,kind:"sim-latency-evaluation-accounting",job_id:$job_id,
      round_id:$round_id,complete:true,runs:.}' > "$artifact_dir/accounting.json"
printf '%s\n' "${run_resource_records[@]}" | jq -s \
    --arg job_id "$job_id" --arg round_id "$round_id" \
    '{schema:1,kind:"sim-latency-evaluation-resources",job_id:$job_id,
      round_id:$round_id,complete:true,runs:.}' > "$artifact_dir/resources.json"
chmod 0400 "$artifact_dir/accounting.json" "$artifact_dir/resources.json"

rm -f -- "$score_runner_env" "$score_compose_env"
authenticate_local_mounts
remove_evaluation_sources
persist_evidence_tree
write_evidence_manifest

template_database_id="$(printf '%s\n' "${migration_hashes[@]}" | sha256sum | awk '{print $1}')"
redis_generation_id="$(printf '%s\n' "${redis_generations[@]}" | sha256sum | awk '{print $1}')"
[ -z "$(evaluation_docker ps -aq --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" ] ||
    die "final cleanup left job containers"
[ -z "$(evaluation_docker network ls -q --filter "label=com.urnetwork.competition.job-id=$job_id" "${subevaluation_cleanup_filter_args[@]}")" ] ||
    die "final cleanup left job networks"
cleanup_complete=true
write_evaluation_progress complete "$replicates" "$replicates"

complete_path="$artifact_dir/evaluation.complete.json"
jq -n \
    --arg job_id "$job_id" --arg round_id "$round_id" --argjson attempt "$attempt" \
    --arg base_image_id "$base_image_id" --arg candidate_image_id "$candidate_image_id" \
    --arg patch_sha256 "$patch_sha256" --arg providers_sha256 "$providers_sha256" \
    --arg accounting_sha256 "$(sha256_file "$artifact_dir/accounting.json")" \
    --arg baseline_sha256 "$baseline_sha256" \
    --arg resources_sha256 "$(sha256_file "$artifact_dir/resources.json")" \
    --arg score_sha256 "$(sha256_file "$artifact_dir/score.json")" \
    --arg evidence_manifest_sha256 "$(sha256_file "$evidence_manifest")" \
    '{schema:1,kind:"sim-latency-worker-evaluation-complete",job_id:$job_id,
      round_id:$round_id,attempt:$attempt,base_image_id:$base_image_id,
      candidate_image_id:$candidate_image_id,patch_sha256:$patch_sha256,
      providers_sha256:$providers_sha256,cleanup_complete:true,
      artifacts:{accounting:$accounting_sha256,baseline:$baseline_sha256,
        resources:$resources_sha256,score:$score_sha256,
        evidence_manifest:$evidence_manifest_sha256}}' > "$complete_path"
chmod 0400 "$complete_path"
sync -d "$artifact_dir/accounting.json" "$artifact_dir/baseline.json" \
    "$artifact_dir/resources.json" "$artifact_dir/score.json" "$evidence_manifest" "$complete_path"
sync "$artifact_dir"

artifact_records=()
for relative in accounting.json baseline.json resources.json score.json evaluation-progress.json evaluation.complete.json evidence-manifest.json; do
    path="$artifact_dir/$relative"
    artifact_records+=("$(jq -cn --arg path "$relative" --arg sha256 "$(sha256_file "$path")" \
        --argjson bytes "$(file_bytes "$path")" '{path:$path,sha256:$sha256,bytes:$bytes}')")
done
artifacts_json="$(printf '%s\n' "${artifact_records[@]}" | jq -s '.')"
security_json="$(jq -cn \
    --arg cgroup_id "urnetwork-evaluation-${job_id//-/}.slice" \
    --arg template_database_id "$template_database_id" \
    --arg redis_generation_id "$redis_generation_id" \
    '{template_database_reset:true,redis_reset:true,cgroup_contained:true,
      resource_limits:true,management_cpu_reserved:true,
      management_memory_reserved:true,default_deny_network:true,offline_build:true,
      offline_build_resource_limits:true,
      no_production_secrets:true,structural_patch_check:true,
      accounting_complete:true,resource_report_complete:true,
      cleanup_complete:true,immutable_reports:true,cgroup_id:$cgroup_id,
      template_database_id:$template_database_id,
      redis_generation_id:$redis_generation_id}')"

if jq -e '.eval_error == null' "$artifact_dir/score.json" >/dev/null; then
    score_json="$(jq \
        '{score_schema,raw_score,normalized_score,placeable,
          takeover_eligible:(.diagnostics.baseline_takeover_eligible // false),
          gates,significance,diagnostics}' "$artifact_dir/score.json")"
    eval_error_json=null
else
    score_json=null
    eval_error_json="$(jq \
        '.eval_error | {kind,code,message,retriable:(.kind == "infrastructure" and .code != "score_result_invalid")}' \
        "$artifact_dir/score.json")"
fi

result_tmp="$artifact_dir/.worker-result.tmp"
jq -n \
    --arg job_id "$job_id" \
    --argjson score "$score_json" \
    --argjson eval_error "$eval_error_json" \
    --argjson security "$security_json" \
    --argjson artifacts "$artifacts_json" \
    '{schema:1,job_id:$job_id,score:$score,eval_error:$eval_error,
      security:$security,artifacts:$artifacts}' > "$result_tmp"
sync -d "$result_tmp"
[ ! -e "$result_path" ] || die "worker result path appeared during evaluation"
mv "$result_tmp" "$result_path"
chmod 0400 "$result_path"
sync -d "$result_path"
sync "$artifact_dir"
log "evaluation complete: job=$job_id candidate=$candidate_sha"
