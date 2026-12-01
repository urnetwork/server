#!/usr/bin/env bash

# Materialize one clean evaluation source tree from an authenticated evaluator
# image. Host repository worktrees are deliberately not inputs: an evaluation
# remains reproducible while the API/worker checkout advances on main or has
# unrelated local changes.

set -Eeuo pipefail
umask 077
export LANG=C LC_ALL=C
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/subevaluation-ownership.sh"
subevaluation_ownership_init

base_image=""
staging=false
destination=""
source_container=""
source_lock_path=""

usage() {
    printf '%s\n' \
        'usage: prepare-evaluation-source.sh --base-image IMAGE --destination ABSOLUTE_DIRECTORY [--staging]'
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --staging)
            staging=true
            shift
            ;;
        --base-image|--destination)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            case "$1" in
                --base-image) base_image="$2" ;;
                --destination) destination="$2" ;;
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

[ -n "$base_image" ] && [ -n "$destination" ] || { usage >&2; exit 2; }
for command in git install jq mktemp realpath sha256sum sudo; do
    command -v "$command" >/dev/null 2>&1 || {
        printf 'missing command: %s\n' "$command" >&2
        exit 1
    }
done
evaluation_docker info >/dev/null

[[ "$destination" = /* ]] || {
    printf 'evaluation source destination must be absolute\n' >&2
    exit 1
}
destination_parent="$(realpath -e "$(dirname "$destination")")"
destination_name="$(basename "$destination")"
[ "$destination_name" != . ] && [ "$destination_name" != .. ] && [ "$destination_name" != / ] || {
    printf 'evaluation source destination is unsafe\n' >&2
    exit 1
}
destination="$destination_parent/$destination_name"
[ ! -e "$destination" ] && [ ! -L "$destination" ] || {
    printf 'evaluation source destination already exists: %s\n' "$destination" >&2
    exit 1
}

cleanup() {
    local rc=$?
    if [ -n "${source_container:-}" ]; then
        evaluation_docker rm -f "$source_container" >/dev/null 2>&1 || true
    fi
    if [ -n "${source_lock_path:-}" ]; then
        rm -f -- "$source_lock_path"
    fi
    if [ "$rc" -ne 0 ] && [ -n "${destination:-}" ] && [ -d "$destination" ]; then
        if [[ "$subevaluation_scoped" = true ]]; then
            chmod -R u+rwX "$destination" >/dev/null 2>&1 || true
            rm -rf -- "$destination"
        else
            sudo -n chmod -R u+rwX "$destination" >/dev/null 2>&1 || true
            sudo -n rm -rf -- "$destination"
        fi
    fi
    exit "$rc"
}
trap cleanup EXIT INT TERM

base_image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$base_image")"
image_staging="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.staging"}}' "$base_image_id")"
source_branch=sim-latency
if [ "$staging" = true ]; then
    [ "$image_staging" = true ] || { printf 'staging source requires an explicitly staging evaluator image\n' >&2; exit 1; }
    source_branch=sim-latency-staging
else
    case "$image_staging" in
        false|''|'<no value>') ;;
        *) printf 'production source cannot use a staging evaluator image\n' >&2; exit 1 ;;
    esac
fi
REPOSITORIES=(server connect sdk proxy glog goidenticons userwireguard sn warp gvisor sidecar operator-core)
readonly REPOSITORIES
repository_names_json="$(printf '%s\n' "${REPOSITORIES[@]}" | jq -Rsc 'split("\n")[:-1]')"
image_kind="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.image-kind"}}' "$base_image_id")"
base_sha="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.base-sha"}}' "$base_image_id")"
source_epoch="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.source-epoch"}}' "$base_image_id")"
expected_source_lock_sha256="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.source-lock-sha256"}}' "$base_image_id")"
[ "$image_kind" = evaluator-base ] && [[ "$base_sha" =~ ^[0-9a-f]{40}$ ]] &&
    [[ "$source_epoch" =~ ^[0-6]$ ]] && [[ "$expected_source_lock_sha256" =~ ^[0-9a-f]{64}$ ]] || {
        printf 'base image is missing its evaluator source identity\n' >&2
        exit 1
    }

install -d -m 0700 "$destination"
source_lock_path="$(mktemp "$destination_parent/.evaluation-source-lock.XXXXXXXX.json")"
source_container="$(evaluation_docker create "${subevaluation_probe_args[@]}" "${subevaluation_docker_args[@]}" "$base_image_id")"
evaluation_docker cp "$source_container:/opt/urnetwork/source-lock.json" "$source_lock_path"
for repository in "${REPOSITORIES[@]}"; do
    evaluation_docker_copy_tree "$source_container:/workspace/$repository" "$destination/"
done
evaluation_docker rm "$source_container" >/dev/null
source_container=""
if [[ "$subevaluation_scoped" != true ]]; then
    sudo -n chown -R "$(id -u):$(id -g)" "$destination" "$source_lock_path"
fi

source_lock_sha256="$(sha256sum "$source_lock_path" | awk '{print $1}')"
[ "$source_lock_sha256" = "$expected_source_lock_sha256" ] || {
    printf 'evaluator source lock digest mismatch\n' >&2
    exit 1
}
jq -e --argjson repositories "$repository_names_json" '
    type == "object" and .schema == 1 and
    ((.candidate_path_base // "") == "" or .candidate_path_base == "mono_root_v1") and
    (([keys[] | select(ascii_downcase == "work_coverage_policy")] | length) == (if has("work_coverage_policy") then 1 else 0 end)) and
    ((has("work_coverage_policy") | not) or
      (.work_coverage_policy | type == "object" and
       (keys | sort) == ["kind","minimum_byte_coverage_ratio","minimum_page_coverage_ratio"] and
       .kind == "seeded-crawl-coverage/v1" and
       .minimum_page_coverage_ratio == 0.95 and .minimum_byte_coverage_ratio == 0.95)) and
    (.development_snapshot | type == "boolean") and
    (.repositories | type == "object") and
    ((.repositories | keys) == ($repositories | sort)) and
    ($repositories |
      all(. as $repository |
        $lock.repositories[$repository] | test("^[0-9a-f]{40}$")))
' --argjson lock "$(jq -c . "$source_lock_path")" "$source_lock_path" >/dev/null || {
    printf 'evaluator source lock is malformed\n' >&2
    exit 1
}

for repository in "${REPOSITORIES[@]}"; do
    repository_root="$destination/$repository"
    [ -d "$repository_root/.git" ] && [ ! -L "$repository_root" ] || {
        printf 'evaluation repository is missing or unsafe: %s\n' "$repository" >&2
        exit 1
    }
    expected_commit="$(jq -er --arg repository "$repository" '.repositories[$repository]' "$source_lock_path")"
    actual_commit="$(evaluation_git -C "$repository_root" rev-parse HEAD)"
    source_status="$(evaluation_git -C "$repository_root" status --porcelain=v1 --untracked-files=all)"
    [ "$actual_commit" = "$expected_commit" ] || {
        printf 'evaluation repository %s does not match the source lock\n' "$repository" >&2
        exit 1
    }
    [ -z "$source_status" ] || {
        printf 'evaluation repository is not clean: %s\n' "$repository" >&2
        exit 1
    }
    evaluation_git -C "$repository_root" checkout --quiet -B "$source_branch" "$expected_commit"
    actual_branch="$(evaluation_git -C "$repository_root" symbolic-ref --quiet --short HEAD)"
    actual_commit="$(evaluation_git -C "$repository_root" rev-parse HEAD)"
    source_status="$(evaluation_git -C "$repository_root" status --porcelain=v1 --untracked-files=all)"
    [ "$actual_branch" = "$source_branch" ]
    [ "$actual_commit" = "$expected_commit" ]
    [ -z "$source_status" ]
done

# Every locked head was just verified. Serialize that authenticated map instead
# of hiding another round of Git invocation failures inside jq's arguments.
source_repositories="$(jq -c .repositories "$source_lock_path")"
candidate_path_base="$(jq -er '.candidate_path_base // ""' "$source_lock_path")"
install -m 0400 "$source_lock_path" "$destination/.evaluation-source-lock.json"
identity_path="$destination/.evaluation-source.json"
jq -nS \
    --arg base_image_id "$base_image_id" \
    --arg base_sha "$base_sha" \
    --argjson source_epoch "$source_epoch" \
    --argjson staging "$staging" --arg branch "$source_branch" \
    --arg source_lock_sha256 "$source_lock_sha256" \
    --arg candidate_path_base "$candidate_path_base" \
    --argjson coverage_present "$(jq -r 'has("work_coverage_policy")' "$source_lock_path")" \
    --argjson coverage "$(jq -c '.work_coverage_policy // null' "$source_lock_path")" \
    --argjson repositories "$source_repositories" \
    '{schema:1,kind:"sim-latency-evaluation-source",temporary:true,
      base_image_id:$base_image_id,base_sha:$base_sha,source_epoch:$source_epoch,
      staging:$staging,branch:$branch,source_lock_sha256:$source_lock_sha256,
      repositories:$repositories,
      candidate_patch_sha256:null} +
      (if $candidate_path_base == "" then {} else {candidate_path_base:$candidate_path_base} end) +
      (if $coverage_present then {work_coverage_policy:$coverage} else {} end)' > "$identity_path"
chmod 0400 "$identity_path"
rm -f -- "$source_lock_path"
source_lock_path=""
jq --sort-keys . "$identity_path"
