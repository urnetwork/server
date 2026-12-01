#!/usr/bin/env bash

# Build exactly one candidate image from a trusted evaluator base and the
# canonical patch/policy bytes accepted by the API. The build has no network.

set -Eeuo pipefail
umask 077

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
readonly RESOURCE_BOUNDARY="$SCRIPT_DIR/resource-boundary.sh"
readonly BUILD_TIMEOUT_SECONDS=600
readonly SOURCE_APPLICATION_TIMEOUT_SECONDS=70
source "$SCRIPT_DIR/subevaluation-ownership.sh"
subevaluation_ownership_init

base_image=""
patch_path=""
policy_path=""
source_root=""
image_tag=""
allow_local_base=false
staging=false
original_args=("$@")

# Exit 2 is reserved for evaluator/tooling failures; the caller must not turn
# them into a terminal candidate build rejection while Docker remains healthy.
infrastructure_failure() {
    printf 'evaluator infrastructure failure: %s\n' "$*" >&2
    exit 2
}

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

# Cache and fresh-image readbacks use identical release/source identity gates.
validate_submission_labels() {
    jq -e --arg base_sha "$base_sha" --arg candidate_sha "$candidate_sha" \
        --arg patch_sha256 "$patch_sha256" --arg policy_sha256 "$policy_sha256" \
        --arg builder_sha256 "$builder_sha256" --arg image_key "$image_key" \
        --arg patch_validator_sha256 "$patch_validator_sha256" \
        --arg candidate_commits_sha256 "$candidate_commits_sha256" \
        --arg original_source_identity_sha256 "$original_source_identity_sha256" \
        --argjson scoped "${subevaluation_scoped:-false}" --arg candidate_source_identity_sha256 "${candidate_source_identity_sha256:-}" \
        '."com.urnetwork.competition.image-kind" == "submission" and
         ."com.urnetwork.competition.base-sha" == $base_sha and
         ."org.opencontainers.image.revision" == $candidate_sha and
         ."com.urnetwork.competition.patch-sha256" == $patch_sha256 and
         ."com.urnetwork.competition.policy-sha256" == $policy_sha256 and
         ."com.urnetwork.competition.builder-sha256" == $builder_sha256 and
         ."com.urnetwork.competition.patch-validator-sha256" == $patch_validator_sha256 and
         ."com.urnetwork.competition.candidate-commits-sha256" == $candidate_commits_sha256 and
         ."com.urnetwork.competition.source-identity-sha256" == $original_source_identity_sha256 and
         ."com.urnetwork.competition.image-key" == $image_key and
         ($scoped == false or (."com.urnetwork.competition.source-materialization" == "required-readonly-run-source/v1" and
          ."com.urnetwork.competition.builtin-source-kind" == "pristine-evaluator-base" and
          ."com.urnetwork.competition.candidate-source-identity-sha256" == $candidate_source_identity_sha256))' <<<"$1" >/dev/null
}

# The runtime document must bind every repository, not just the server VCS head.
validate_submission_runtime_identity() {
    jq -e --arg base_sha "$base_sha" --arg candidate_sha "$candidate_sha" \
        --arg patch_sha256 "$patch_sha256" --arg policy_sha256 "$policy_sha256" \
        --arg builder_sha256 "$builder_sha256" --arg image_key "$image_key" \
        --arg patch_validator_sha256 "$patch_validator_sha256" \
        --arg candidate_commits_sha256 "$candidate_commits_sha256" \
        --arg original_source_identity_sha256 "$original_source_identity_sha256" \
        --argjson scoped "${subevaluation_scoped:-false}" --arg candidate_source_identity_sha256 "${candidate_source_identity_sha256:-}" \
        --argjson candidate_commits "$candidate_commits_json" \
        '.schema == 1 and .image_kind == "submission" and
         .base_sha == $base_sha and .build_sha == $candidate_sha and
         .patch_sha256 == $patch_sha256 and .policy_sha256 == $policy_sha256 and
         .builder_sha256 == $builder_sha256 and .image_key == $image_key and
         .patch_validator_sha256 == $patch_validator_sha256 and
         .candidate_commits_sha256 == $candidate_commits_sha256 and
         .original_source_identity_sha256 == $original_source_identity_sha256 and
         .candidate_commits == $candidate_commits and
         (.simulator_sha256 | test("^[0-9a-f]{64}$")) and (.paths | type == "array") and
         ($scoped == false or (.source_materialization == "required-readonly-run-source/v1" and
          .builtin_source_kind == "pristine-evaluator-base" and
          .candidate_source_identity_sha256 == $candidate_source_identity_sha256))' <<<"$1" >/dev/null
}

usage() {
    printf '%s\n' \
        'usage: build-submission.sh --base-image IMAGE@sha256:DIGEST --source-root DIR --patch FILE --policy FILE [--tag IMAGE] [--staging]' \
        '       build-submission.sh --allow-local-base --base-image LOCAL_IMAGE --source-root DIR --patch FILE --policy FILE [--tag IMAGE] [--staging]'
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --staging)
            staging=true
            shift
            ;;
        --base-image|--source-root|--patch|--policy|--tag)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            case "$1" in
                --base-image) base_image="$2" ;;
                --source-root) source_root="$2" ;;
                --patch) patch_path="$2" ;;
                --policy) policy_path="$2" ;;
                --tag) image_tag="$2" ;;
            esac
            shift 2
            ;;
        --allow-local-base)
            allow_local_base=true
            shift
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

[ -n "$base_image" ] && [ -n "$source_root" ] && [ -n "$patch_path" ] && [ -n "$policy_path" ] || { usage >&2; exit 2; }
if [ "$allow_local_base" != true ]; then
    [[ "$base_image" =~ @sha256:[0-9a-f]{64}$ ]] || {
        printf 'production base image must be a registry digest reference\n' >&2
        exit 1
    }
fi
for command in awk git jq sha256sum mktemp realpath sudo stat taskset timeout; do
    command -v "$command" >/dev/null 2>&1 || { printf 'missing command: %s\n' "$command" >&2; exit 1; }
done
evaluation_docker info >/dev/null
[ -x "$RESOURCE_BOUNDARY" ] || { printf 'trusted resource boundary is not executable\n' >&2; exit 1; }

resource_boundary_json="$($RESOURCE_BOUNDARY)"
evaluation_cpuset="$(jq -er '.evaluation_cpuset' <<<"$resource_boundary_json")"
management_cpuset="$(jq -er '.management_cpuset' <<<"$resource_boundary_json")"
build_memory_limit="$(jq -er '.build_memory_limit' <<<"$resource_boundary_json")"
expected_management_affinity="$(taskset -c "$management_cpuset" awk -F: \
    '$1 == "Cpus_allowed_list" {gsub(/[[:space:]]/, "", $2); print $2}' /proc/self/status)"
if [ "${COMPETITION_MANAGEMENT_CPUSET_APPLIED:-}" != "$management_cpuset" ]; then
    exec env COMPETITION_MANAGEMENT_CPUSET_APPLIED="$management_cpuset" \
        taskset -c "$management_cpuset" "$(realpath -e "$0")" "${original_args[@]}"
fi
actual_management_affinity="$(awk -F: \
    '$1 == "Cpus_allowed_list" {gsub(/[[:space:]]/, "", $2); print $2}' /proc/self/status)"
[ "$actual_management_affinity" = "$expected_management_affinity" ] || {
    printf 'submission builder is not confined to the dedicated management CPUs\n' >&2
    exit 1
}

[ -f "$patch_path" ] && [ ! -L "$patch_path" ] || { printf 'patch must be a regular non-symlink file\n' >&2; exit 1; }
[ -f "$policy_path" ] && [ ! -L "$policy_path" ] || { printf 'policy must be a regular non-symlink file\n' >&2; exit 1; }
[ -d "$source_root" ] && [ ! -L "$source_root" ] || { printf 'source root must be a directory, not a symlink\n' >&2; exit 1; }
patch_path="$(realpath -e "$patch_path")"
policy_path="$(realpath -e "$policy_path")"
source_root="$(realpath -e "$source_root")"

base_image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$base_image")"
image_staging="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.staging"}}' "$base_image_id")"
source_branch=sim-latency
if [ "$staging" = true ]; then
    [ "$image_staging" = true ] || infrastructure_failure "staging build requires an explicitly staging evaluator image"
    source_branch=sim-latency-staging
else
    case "$image_staging" in
        false|''|'<no value>') ;;
        *) infrastructure_failure "production build cannot use a staging evaluator image" ;;
    esac
fi
REPOSITORIES=(server connect sdk proxy glog goidenticons userwireguard sn warp gvisor sidecar operator-core)
readonly REPOSITORIES
repository_names_json="$(printf '%s\n' "${REPOSITORIES[@]}" | jq -Rsc 'split("\n")[:-1]')"
base_sha="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.base-sha"}}' "$base_image")"
image_kind="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.image-kind"}}' "$base_image")"
source_lock_sha256="$(evaluation_docker image inspect --format '{{index .Config.Labels "com.urnetwork.competition.source-lock-sha256"}}' "$base_image")"
[[ "$base_sha" =~ ^[0-9a-f]{40}$ ]] && [ "$image_kind" = evaluator-base ] || {
    printf 'base image is missing the trusted evaluator identity labels\n' >&2
    exit 1
}
[[ "$source_lock_sha256" =~ ^[0-9a-f]{64}$ ]] || {
    printf 'base image is missing its authenticated source lock\n' >&2
    exit 1
}

patch_sha256="$(sha256sum "$patch_path" | awk '{print $1}')"
policy_sha256="$(sha256sum "$policy_path" | awk '{print $1}')"
builder_identity="$(submission_builder_identity)" || infrastructure_failure "trusted builder release identity is unavailable"
builder_sha256="$(jq -er '.builder_sha256 | select(test("^[0-9a-f]{64}$"))' <<<"$builder_identity")"
patch_validator_sha256="$(jq -er '.patch_validator_sha256 | select(test("^[0-9a-f]{64}$"))' <<<"$builder_identity")"
trusted_validator="$SCRIPT_DIR/competitionpatch"
patch_path_base="$(jq -er '.path_base // ""' "$policy_path")"
case "$patch_path_base" in
    ''|mono_root_v1) ;;
    *) infrastructure_failure "unsupported frozen patch path base" ;;
esac
if [[ "$subevaluation_scoped" = true ]]; then
    build_parent="$(dirname "$(dirname "$source_root")")"
    [[ "$(basename "$build_parent")" = .evidence-runtime ]] || infrastructure_failure "tracked build source is outside its bounded run inventory"
    build_context="$(mktemp -d "$build_parent/urnetwork-submission.XXXXXXXX")"
else
    build_context="$(mktemp -d "${TMPDIR:-/tmp}/urnetwork-submission.XXXXXXXX")"
fi
cleanup() {
    if [[ "$subevaluation_scoped" = true ]] && declare -F tracked_submission_cleanup >/dev/null; then
        tracked_submission_cleanup || true
    fi
    if [ -n "${build_context:-}" ] && [ -d "$build_context" ]; then
        chmod -R u+w "$build_context" 2>/dev/null || true
        rm -rf -- "$build_context"
    fi
}
trusted_patch_conflict=false
cleanup_on_exit() {
    local status=$?
    cleanup
    if [ "$status" -eq 42 ] && [ "$trusted_patch_conflict" != true ]; then
        exit 2
    fi
}
trap cleanup_on_exit EXIT
trap cleanup INT TERM
if [[ "$subevaluation_scoped" = true ]]; then
    trap 'exit 2' INT TERM
fi

install -m 0400 "$patch_path" "$build_context/canonical.patch"
install -m 0400 "$policy_path" "$build_context/policy.json"
if [[ "$subevaluation_scoped" != true ]]; then
    install -m 0555 "$trusted_validator" "$build_context/competitionpatch"
fi
printf '%s\n' "$builder_identity" > "$build_context/builder-identity.json"

# Authenticate the freshly materialized checkout independently of the
# preparer. The checkout comes from the base image, never from the runner's
# repository worktrees, and every measured repository is on the temporary
# sim-latency branch at the source-lock commit.
source_identity="$source_root/.evaluation-source.json"
[ -f "$source_identity" ] && [ ! -L "$source_identity" ] || {
    printf 'evaluation source identity is missing\n' >&2
    exit 1
}
install -m 0400 "$source_identity" "$build_context/original-source.json"
original_source_identity_sha256="$(sha256sum "$build_context/original-source.json" | awk '{print $1}')"
jq -e --arg base_image_id "$base_image_id" --arg base_sha "$base_sha" \
    --argjson staging "$staging" --arg branch "$source_branch" \
    --arg source_lock_sha256 "$source_lock_sha256" \
    --argjson repositories "$repository_names_json" \
    '. as $identity |
     .schema == 1 and .kind == "sim-latency-evaluation-source" and
     .temporary == true and .base_image_id == $base_image_id and
     .base_sha == $base_sha and .branch == $branch and ((.staging // false) == $staging) and
     .source_lock_sha256 == $source_lock_sha256 and
     .candidate_patch_sha256 == null and
     ((.repositories | keys) == ($repositories | sort)) and
     ($repositories | all(. as $repository |
      $identity.repositories[$repository] | type == "string" and test("^[0-9a-f]{40}$")))' \
    "$source_identity" >/dev/null || {
        printf 'evaluation source identity does not match the base image\n' >&2
        exit 1
    }
if [[ ${patch_path_base:-} != mono_root_v1 ]]; then
for repository in "${REPOSITORIES[@]}"; do
    repository_root="$source_root/$repository"
    [ -d "$repository_root/.git" ] && [ ! -L "$repository_root" ] || {
        printf 'evaluation source repository is missing or unsafe: %s\n' "$repository" >&2
        exit 1
    }
    expected_commit="$(jq -er --arg repository "$repository" '.repositories[$repository]' "$source_identity")"
    actual_branch="$(evaluation_git -C "$repository_root" symbolic-ref --quiet --short HEAD)" ||
        infrastructure_failure "could not read evaluation $repository source branch"
    actual_commit="$(evaluation_git -C "$repository_root" rev-parse HEAD)" ||
        infrastructure_failure "could not read evaluation $repository source commit"
    source_status="$(evaluation_git -C "$repository_root" status --porcelain=v1 --untracked-files=all)" ||
        infrastructure_failure "could not inspect evaluation $repository source worktree"
    [ "$actual_branch" = "$source_branch" ] && [ "$actual_commit" = "$expected_commit" ] &&
        [ -z "$source_status" ] ||
        infrastructure_failure "evaluation source repository does not match its temporary source identity: $repository"
done
server_commit="$(evaluation_git -C "$source_root/server" rev-parse HEAD)" ||
    infrastructure_failure "could not read evaluation server source commit"
[ "$server_commit" = "$base_sha" ] || infrastructure_failure "evaluation server source does not match the base image"

# The simulator/scorer source is part of the trusted evaluator, never the
# submission surface. Authenticate its Git tree before and after applying the
# patch so this boundary fails closed independently of the API policy.
protected_simulator_tree="$(evaluation_git -C "$source_root/server" rev-parse --verify HEAD:connect/sim-latency)" ||
    infrastructure_failure "could not read the trusted sim-latency source tree"
[[ "$protected_simulator_tree" =~ ^[0-9a-f]{40}$ ]] ||
    infrastructure_failure "trusted sim-latency source tree is missing"
fi

# Broad mode uses the installed validator to route/apply every repository. Its
# exact original identity and expected map are independently replayed by Docker.
if [[ ${patch_path_base:-} == mono_root_v1 || "$subevaluation_scoped" = true ]]; then
    base_source_lock="$source_root/.evaluation-source-lock.json"
    [[ -f "$base_source_lock" && ! -L "$base_source_lock" ]] ||
        infrastructure_failure "broad candidate image source-lock evidence is absent"
    [[ "$(sha256sum "$base_source_lock" | awk '{print $1}')" == "$source_lock_sha256" ]] ||
        infrastructure_failure "broad candidate image source-lock evidence changed"
    jq -e --arg path_base "$patch_path_base" --slurpfile original "$build_context/original-source.json" \
        '($path_base == "" or (.candidate_path_base == "mono_root_v1" and
         $original[0].candidate_path_base == .candidate_path_base)) and
         .repositories == $original[0].repositories' "$base_source_lock" >/dev/null ||
        infrastructure_failure "base evaluator image does not support broad candidate source"
    if timeout --signal=TERM --kill-after=5s "$SOURCE_APPLICATION_TIMEOUT_SECONDS" "$trusted_validator" \
        --base-sha "$base_sha" \
        --patch "$build_context/canonical.patch" --expected-patch-sha256 "$patch_sha256" \
        --policy "$build_context/policy.json" --expected-policy-sha256 "$policy_sha256" \
        --apply-source-root "$source_root" \
        --source-identity "$build_context/original-source.json" \
        --expected-source-identity-sha256 "$original_source_identity_sha256" \
        > "$build_context/source-application.json"; then
        :
    else
        application_status=$?
        if [[ "$application_status" == 42 ]]; then
            trusted_patch_conflict=true
            exit 42
        fi
        [[ "$application_status" == 1 ]] || infrastructure_failure "trusted multi-repository source application failed"
        exit 1
    fi
    jq -e --arg base_sha "$base_sha" --arg patch_sha256 "$patch_sha256" \
        --arg policy_sha256 "$policy_sha256" --argjson repositories "$repository_names_json" \
        '.schema == 1 and .base_sha == $base_sha and .patch_sha256 == $patch_sha256 and
         .policy_sha256 == $policy_sha256 and
         ((.candidate_commits | keys) == ($repositories | sort)) and
         (.candidate_commits | all(.[]; type == "string" and test("^[0-9a-f]{40}$")))' \
        "$build_context/source-application.json" >/dev/null ||
        infrastructure_failure "multi-repository source receipt is invalid"
    candidate_sha="$(jq -er '.candidate_commits.server' "$build_context/source-application.json")"
else
# Historical server-relative application retains its exact commit and failure
# classification. The Docker validator independently reconstructs the same tree.
evaluation_git -C "$source_root/server" apply --check --whitespace=error-all "$build_context/canonical.patch"
evaluation_git -C "$source_root/server" apply --whitespace=error-all "$build_context/canonical.patch"
if evaluation_git -C "$source_root/server" diff --quiet -- connect/sim-latency; then
    :
else
    protected_diff_status=$?
    [ "$protected_diff_status" -eq 1 ] ||
        infrastructure_failure "could not compare the protected sim-latency source worktree"
    printf 'submission attempted to modify the protected sim-latency source tree\n' >&2
    exit 1
fi
protected_status="$(evaluation_git -C "$source_root/server" status --porcelain=v1 --untracked-files=all -- connect/sim-latency)" ||
    infrastructure_failure "could not inspect the protected sim-latency source worktree"
[ -z "$protected_status" ] || {
    printf 'submission created content in the protected sim-latency source tree\n' >&2
    exit 1
}
evaluation_git -C "$source_root/server" add --update || infrastructure_failure "could not stage the checked candidate patch"
evaluation_git -C "$source_root/server" diff --cached --check || infrastructure_failure "could not verify the checked candidate index"
GIT_AUTHOR_NAME='URnetwork Competition' \
GIT_AUTHOR_EMAIL='competition@invalid' \
GIT_COMMITTER_NAME='URnetwork Competition' \
GIT_COMMITTER_EMAIL='competition@invalid' \
GIT_AUTHOR_DATE='2000-01-01T00:00:00Z' \
GIT_COMMITTER_DATE='2000-01-01T00:00:00Z' \
    evaluation_git -C "$source_root/server" commit --quiet --no-gpg-sign -m "competition submission $patch_sha256" ||
    infrastructure_failure "could not commit the checked candidate patch"
candidate_sha="$(evaluation_git -C "$source_root/server" rev-parse HEAD)" ||
    infrastructure_failure "could not read the candidate source commit"
candidate_branch="$(evaluation_git -C "$source_root/server" symbolic-ref --quiet --short HEAD)" ||
    infrastructure_failure "could not read the candidate source branch"
candidate_status="$(evaluation_git -C "$source_root/server" status --porcelain=v1 --untracked-files=all)" ||
    infrastructure_failure "could not inspect the candidate source worktree"
[ "$candidate_branch" = "$source_branch" ] && [ -z "$candidate_status" ] ||
    infrastructure_failure "committed candidate source is not clean on the temporary branch"
candidate_simulator_tree="$(evaluation_git -C "$source_root/server" rev-parse --verify HEAD:connect/sim-latency)" ||
    infrastructure_failure "could not read the candidate protected sim-latency source tree"
[[ "$candidate_simulator_tree" =~ ^[0-9a-f]{40}$ ]] ||
    infrastructure_failure "candidate protected sim-latency source tree identity is invalid"
[ "$candidate_simulator_tree" = "$protected_simulator_tree" ] || {
    printf 'submission modified the protected sim-latency source tree\n' >&2
    exit 1
}
fi
chmod 0600 "$source_identity"
if [[ "$patch_path_base" == mono_root_v1 || "$subevaluation_scoped" = true ]]; then
    candidate_commits_json="$(jq -cS '.candidate_commits' "$build_context/source-application.json")"
else
    candidate_commits_json="$(jq -cS --arg candidate_sha "$candidate_sha" '.repositories + {server:$candidate_sha}' "$source_identity")"
fi
jq -nS --argjson commits "$candidate_commits_json" '$commits' > "$build_context/candidate-commits.json"
candidate_commits_sha256="$(sha256sum "$build_context/candidate-commits.json" | awk '{print $1}')"
chmod 0400 "$build_context/candidate-commits.json"
jq -S --argjson candidate_commits "$candidate_commits_json" --arg patch_sha256 "$patch_sha256" \
    '.repositories = $candidate_commits |
     .candidate_patch_sha256 = $patch_sha256' \
    "$source_identity" > "$source_identity.new"
mv -f -- "$source_identity.new" "$source_identity"
chmod 0400 "$source_identity"
candidate_source_identity_sha256="$(sha256sum "$source_identity" | awk '{print $1}')"
if [[ "$subevaluation_scoped" = true ]]; then
    evaluation_seal_build_source "$source_root" || infrastructure_failure "candidate source could not be sealed for the remapped compiler"
fi

image_key="$(printf '%s\000%s\000%s\000%s' \
    "$base_image_id" "$patch_sha256" "$policy_sha256" "$builder_sha256" | sha256sum | awk '{print $1}')"
build_cgroup_parent="urnetwork-submission-build-${image_key:0:32}.slice"
if [ -z "$image_tag" ]; then
    image_tag="urnetwork/sim-latency-submission:${image_key:0:32}"
fi

# A cache hit is accepted only when every trusted identity label agrees. A
# caller-supplied tag that points at unrelated content fails closed.
if evaluation_docker image inspect "$image_tag" >/dev/null 2>&1; then
    image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$image_tag")"
    cached_identity="$(evaluation_docker image inspect "$image_tag" | jq -er '.[0].Config.Labels')"
    validate_submission_labels "$cached_identity" || {
            printf 'existing candidate tag does not match authenticated build inputs: %s\n' "$image_tag" >&2
            exit 1
        }
else
if [[ "$subevaluation_scoped" = true ]]; then
    subevaluation_require_client || infrastructure_failure "fixed build client is unavailable"
    source "$SCRIPT_DIR/tracked-submission-build.sh"
    tracked_submission_build
else
DOCKER_BUILDKIT=1 timeout --signal=TERM --kill-after=30s "$BUILD_TIMEOUT_SECONDS" \
    "${subevaluation_docker_command[@]}" build \
    --platform linux/amd64 \
    --provenance=false \
    --no-cache \
    --pull=false \
    --network none \
    --cgroup-parent "$build_cgroup_parent" \
    --resource "cpuset-cpus=$evaluation_cpuset" \
    --resource "memory=$build_memory_limit" \
    --resource "memory-swap=$build_memory_limit" \
    --file "$SCRIPT_DIR/Dockerfile.submission" \
    --build-arg "EVALUATOR_BASE_IMAGE=$base_image" \
    --build-arg "BASE_SHA=$base_sha" \
    --build-arg "CANDIDATE_SHA=$candidate_sha" \
    --build-arg "PATCH_SHA256=$patch_sha256" \
    --build-arg "POLICY_SHA256=$policy_sha256" \
    --build-arg "BUILDER_SHA256=$builder_sha256" \
    --build-arg "PATCH_VALIDATOR_SHA256=$patch_validator_sha256" \
    --build-arg "CANDIDATE_COMMITS_SHA256=$candidate_commits_sha256" \
    --build-arg "ORIGINAL_SOURCE_IDENTITY_SHA256=$original_source_identity_sha256" \
    --build-arg "SUBMISSION_IDENTITY=$image_key" \
    --tag "$image_tag" \
    "$build_context" >&2
fi

image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$image_tag")"
fi

actual_image_id="$(evaluation_docker image inspect --format '{{.Id}}' "$image_tag")"
[ "$actual_image_id" = "$image_id" ] || {
    printf 'candidate image id changed after build\n' >&2
    exit 1
}
actual_labels="$(evaluation_docker image inspect "$image_id" | jq -er '.[0].Config.Labels')"
validate_submission_labels "$actual_labels" || {
        printf 'candidate image labels do not authenticate build inputs\n' >&2
        exit 1
    }
candidate_source_mount_args=()
if [[ "$subevaluation_scoped" = true ]]; then
    candidate_source_mount_args=(--mount "type=bind,src=$source_root,dst=/workspace,readonly")
fi
runtime_identity="$(evaluation_docker run --rm \
    "${subevaluation_legacy_probe_args[@]}" \
    "${candidate_source_mount_args[@]}" "${subevaluation_probe_args[@]}" "${subevaluation_docker_args[@]}" "$image_id" identity)"
validate_submission_runtime_identity "$runtime_identity" || {
        printf 'candidate runtime identity does not authenticate build inputs\n' >&2
        exit 1
    }

jq -n \
    --arg image "$image_tag" \
    --arg image_id "$image_id" \
    --arg base_image_id "$base_image_id" \
    --arg base_sha "$base_sha" \
    --arg candidate_sha "$candidate_sha" \
    --arg patch_sha256 "$patch_sha256" \
    --arg policy_sha256 "$policy_sha256" \
    --arg builder_sha256 "$builder_sha256" \
    --arg patch_validator_sha256 "$patch_validator_sha256" \
    --arg candidate_commits_sha256 "$candidate_commits_sha256" \
    --arg original_source_identity_sha256 "$original_source_identity_sha256" \
    --argjson candidate_commits "$candidate_commits_json" \
    --arg image_key "$image_key" \
    '{schema: 1, image: $image, image_id: $image_id,
      base_image_id: $base_image_id, base_sha: $base_sha,
      candidate_sha: $candidate_sha, patch_sha256: $patch_sha256,
      policy_sha256: $policy_sha256, builder_sha256: $builder_sha256,
      image_key: $image_key,patch_validator_sha256:$patch_validator_sha256,
      candidate_commits_sha256:$candidate_commits_sha256,
      original_source_identity_sha256:$original_source_identity_sha256,
      candidate_commits:$candidate_commits}'
