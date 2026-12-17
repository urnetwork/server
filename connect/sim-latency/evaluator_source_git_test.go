// Exercises the host Git boundary with native ownership checks and injected
// command failures, without Docker, root privileges, or production checkouts.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Git's own test switch forces its ownership check without requiring chown.
// The wrapper applies it only to the sealed baseline, matching the incident.
func TestEvaluatorReadsSealedProtectedSourceWithoutPersistentGitTrust(t *testing.T) {
	root := t.TempDir()
	for _, role := range []string{"baseline", "candidate"} {
		sourceTestRepository(t, filepath.Join(root, role), "server")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const prelude = `set -Eeuo pipefail
baseline_source_root="$SOURCE_TEST_ROOT/baseline"
candidate_source_root="$SOURCE_TEST_ROOT/candidate"
die() { printf '%s\n' "$*" >&2; exit 1; }
git() {
    case " $* " in
        *" -C $baseline_source_root/server "*)
            GIT_TEST_ASSUME_DIFFERENT_OWNER=1 "$SOURCE_TEST_GIT" "$@" ;;
        *) "$SOURCE_TEST_GIT" "$@" ;;
    esac
}
if refusal="$(git -c safe.directory= -C "$baseline_source_root/server" rev-parse HEAD 2>&1)"; then
    die 'ownership fixture did not trigger the native Git refusal'
fi
[[ "$refusal" == *'detected dubious ownership'* ]] || die "$refusal"
`
	const verify = `
authenticate_protected_simulator_tree
if git -c safe.directory= -C "$baseline_source_root/server" rev-parse HEAD >/dev/null 2>&1; then
    die 'ownership trust escaped the protected-tree read'
fi
printf 'protected source authenticated\n'
`
	command := exec.Command("bash", "-c", prelude+evaluatorShellFunction(t, "authenticate_protected_simulator_tree")+verify)
	command.Env = append(os.Environ(), "SOURCE_TEST_ROOT="+root, "SOURCE_TEST_GIT="+gitPath,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(root, "gitconfig"))
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "protected source authenticated\n" {
		t.Fatalf("sealed protected source: %v: %s", err, output)
	}
	if _, err := os.Lstat(filepath.Join(root, "gitconfig")); !os.IsNotExist(err) {
		t.Fatalf("protected read wrote persistent Git configuration: %v", err)
	}
}

// A successful read of different object ids still rejects a protected edit.
func TestEvaluatorRejectsChangedProtectedSource(t *testing.T) {
	root := t.TempDir()
	for _, role := range []string{"baseline", "candidate"} {
		sourceTestRepository(t, filepath.Join(root, role), "server")
	}
	candidateRoot := filepath.Join(root, "candidate", "server")
	if err := os.WriteFile(filepath.Join(candidateRoot, "connect", "sim-latency", "main.go"), []byte("package main\n// changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, candidateRoot, "add", "--all")
	sourceTestGit(t, candidateRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "protected change")
	command := exec.Command("bash", "-c", `set -Eeuo pipefail
baseline_source_root="$SOURCE_TEST_ROOT/baseline"
candidate_source_root="$SOURCE_TEST_ROOT/candidate"
die() { printf '%s\n' "$*" >&2; exit 1; }
`+evaluatorShellFunction(t, "authenticate_protected_simulator_tree")+"\nauthenticate_protected_simulator_tree\n")
	command.Env = append(os.Environ(), "SOURCE_TEST_ROOT="+root)
	output, err := command.CombinedOutput()
	if err == nil || strings.TrimSpace(string(output)) != "candidate changed the protected sim-latency source tree" {
		t.Fatalf("changed protected source: %v: %s", err, output)
	}
}

// Two failed reads must not compare equal; a failed read must not masquerade
// as candidate tampering or a successful empty/malformed object identity.
func TestEvaluatorSeparatesProtectedSourceGitFailuresFromChanges(t *testing.T) {
	function := evaluatorShellFunction(t, "authenticate_protected_simulator_tree")
	for _, fixture := range []struct {
		role      string
		malformed bool
		want      string
	}{
		{role: "baseline", want: "baseline protected sim-latency source tree: Git invocation failed"},
		{role: "candidate", want: "candidate protected sim-latency source tree: Git invocation failed"},
		{role: "both", want: "baseline protected sim-latency source tree: Git invocation failed"},
		{role: "baseline", malformed: true, want: "invalid Git object identity"},
		{role: "candidate", malformed: true, want: "invalid Git object identity"},
	} {
		command := exec.Command("bash", "-c", `set -Eeuo pipefail
baseline_source_root=/synthetic/baseline
candidate_source_root=/synthetic/candidate
die() { printf '%s\n' "$*" >&2; exit 1; }
git() {
    if [[ "$SOURCE_TEST_ROLE" == both || " $* " == *" -C /synthetic/$SOURCE_TEST_ROLE/server "* ]]; then
        if [[ "$SOURCE_TEST_MALFORMED" == true ]]; then
            printf 'not-an-object-id\n'
            return 0
        fi
        printf 'synthetic Git invocation failure\n' >&2
        return 128
    fi
    printf '%040d\n' 1
}
`+function+"\nauthenticate_protected_simulator_tree\n")
		malformed := "false"
		if fixture.malformed {
			malformed = "true"
		}
		command.Env = append(os.Environ(), "SOURCE_TEST_ROLE="+fixture.role, "SOURCE_TEST_MALFORMED="+malformed)
		output, err := command.CombinedOutput()
		if err == nil || !strings.Contains(string(output), fixture.want) || strings.Contains(string(output), "candidate changed") {
			t.Errorf("role=%s malformed=%s: %v: %s", fixture.role, malformed, err, output)
		}
	}
}

// All fixtures authenticate real repositories and apply a real patch. Only
// the selected Git failure is synthetic; no Docker command is in this section.
func runSourceGitBuilderFixture(t *testing.T, mode string, protectedPatch bool) ([]byte, error) {
	t.Helper()
	return runSourceGitBuilderFixtureForMode(t, mode, protectedPatch, false)
}

// The real candidate path must keep the temporary stage ref after patching.
func runSourceGitBuilderFixtureForMode(t *testing.T, mode string, protectedPatch, staging bool) ([]byte, error) {
	t.Helper()
	return runSourceGitBuilderFixtureForScope(t, mode, protectedPatch, staging, false)
}

// Both ownership modes execute the same extracted Git helper as the builder.
func runSourceGitBuilderFixtureForScope(t *testing.T, mode string, protectedPatch, staging, scoped bool) ([]byte, error) {
	t.Helper()
	root := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNamesForMode(staging) {
		repositoryCommits[repository] = sourceTestRepository(t, root, repository)
		if staging {
			sourceTestGit(t, filepath.Join(root, repository), "branch", "-m", stagingEvaluationSourceBranch)
		}
	}
	serverRoot := filepath.Join(root, "server")
	patchRelative := "source.txt"
	original := "server\n"
	if protectedPatch {
		patchRelative = "connect/sim-latency/main.go"
		original = "package main\n"
	}
	patchPath := filepath.Join(serverRoot, filepath.FromSlash(patchRelative))
	if err := os.WriteFile(patchPath, []byte(original+"// changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch := sourceTestGit(t, serverRoot, "diff", "--binary") + "\n"
	if err := os.WriteFile(patchPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "canonical.patch"), []byte(patch), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := func(content []byte) string {
		sum := sha256.Sum256(content)
		return hex.EncodeToString(sum[:])
	}
	// The approved producer (prepare-evaluation-source.sh) installs the image's
	// source lock beside the identity and binds its digest. The scoped builder
	// authenticates that evidence before its installed validator applies source.
	lockBytes, err := json.Marshal(map[string]any{"schema": 1, "development_snapshot": false, "repositories": repositoryCommits})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".evaluation-source-lock.json"), lockBytes, 0o400); err != nil {
		t.Fatal(err)
	}
	policyBytes := []byte("{}\n")
	if err := os.WriteFile(filepath.Join(root, "policy.json"), policyBytes, 0o400); err != nil {
		t.Fatal(err)
	}
	// Stands in for the installed validator, which routes and applies source
	// with its own Git invocations (applyRepositoryPatchesContext in competitionpatch):
	// the injected Git below also reaches it, and a Git failure is its exit 2.
	validatorPath := filepath.Join(t.TempDir(), "competitionpatch")
	const validator = `#!/usr/bin/env bash
set -Eeuo pipefail
while [[ $# -gt 0 ]]; do
    case "$1" in
        --base-sha) base_sha="$2" ;;
        --patch) patch="$2" ;;
        --expected-patch-sha256) expected_patch="$2" ;;
        --policy) policy="$2" ;;
        --expected-policy-sha256) expected_policy="$2" ;;
        --apply-source-root) apply_root="$2" ;;
        --source-identity) identity="$2" ;;
        --expected-source-identity-sha256) expected_identity="$2" ;;
        *) exit 2 ;;
    esac
    shift 2
done
[[ "$(sha256sum "$patch" | awk '{print $1}')" == "$expected_patch" &&
   "$(sha256sum "$policy" | awk '{print $1}')" == "$expected_policy" &&
   "$(sha256sum "$identity" | awk '{print $1}')" == "$expected_identity" ]] || exit 2
server="$apply_root/server"
protected_tree="$(git -C "$server" rev-parse HEAD:connect/sim-latency)" || exit 2
git -C "$server" apply --check --whitespace=error-all "$patch" || exit 42
git -C "$server" apply --index --whitespace=error-all "$patch" || exit 2
git -C "$server" diff --cached --check || exit 2
git -C "$server" commit --quiet --no-gpg-sign -m "competition submission $expected_patch" || exit 2
candidate="$(git -C "$server" rev-parse HEAD)" || exit 2
candidate_status="$(git -C "$server" status --porcelain=v1 --untracked-files=all)" || exit 2
[[ -z "$candidate_status" ]] || exit 2
candidate_tree="$(git -C "$server" rev-parse HEAD:connect/sim-latency)" || exit 2
[[ "$candidate_tree" == "$protected_tree" ]] || { printf 'candidate changed protected evaluator source\n' >&2; exit 2; }
jq -cn --arg base_sha "$base_sha" --arg patch_sha256 "$expected_patch" --arg policy_sha256 "$expected_policy" \
    --arg server "$candidate" --slurpfile identity "$identity" \
    '{schema:1,base_sha:$base_sha,patch_sha256:$patch_sha256,policy_sha256:$policy_sha256,
      candidate_commits:($identity[0].repositories + {server:$server})}'
`
	if err := os.WriteFile(validatorPath, []byte(validator), 0o700); err != nil {
		t.Fatal(err)
	}
	identityBytes, err := json.Marshal(map[string]any{
		"schema": 1, "kind": "sim-latency-evaluation-source", "temporary": true,
		"base_image_id": "sha256:" + strings.Repeat("b", 64), "base_sha": repositoryCommits["server"],
		"staging": staging, "branch": sourceBranch(staging), "source_lock_sha256": digest(lockBytes),
		"repositories": repositoryCommits, "candidate_patch_sha256": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".evaluation-source.json"), identityBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const prelude = `set -Eeuo pipefail
source_root="$SOURCE_TEST_ROOT"
staging="$SOURCE_TEST_STAGING"
source_branch="$SOURCE_TEST_BRANCH"
build_context="$SOURCE_TEST_ROOT"
base_image_id="sha256:$(printf 'b%.0s' {1..64})"
base_sha="$SOURCE_TEST_BASE"
source_lock_sha256="$SOURCE_TEST_LOCK_SHA256"
patch_sha256="$SOURCE_TEST_PATCH_SHA256"
patch_path_base=""
policy_sha256="$SOURCE_TEST_POLICY_SHA256"
SOURCE_APPLICATION_TIMEOUT_SECONDS=70
trusted_validator="$SOURCE_TEST_VALIDATOR"
subevaluation_scoped="$SOURCE_TEST_SCOPED"
git() {
    local fail=false operation="" option_value=false argument
    for argument in "$@"; do
        if [[ "$option_value" = true ]]; then option_value=false; continue; fi
        case "$argument" in
            -C|-c|--git-dir|--work-tree) option_value=true ;;
            -*) ;;
            *) operation="$argument"; break ;;
        esac
    done
    case "$SOURCE_TEST_MODE" in
        status) [[ "$operation" != status ]] || fail=true ;;
        protected-status) [[ "$*" != *'status --porcelain=v1 --untracked-files=all -- connect/sim-latency' ]] || fail=true ;;
        protected-diff) [[ "$operation" != diff || "$*" != *'--quiet -- connect/sim-latency' ]] || fail=true ;;
        protected-tree) [[ "$*" != *'HEAD:connect/sim-latency' ]] || fail=true ;;
        candidate-tree)
            if [[ -f "$SOURCE_TEST_ROOT/committed" && "$*" == *'HEAD:connect/sim-latency' ]]; then fail=true; fi ;;
        candidate-status)
            if [[ -f "$SOURCE_TEST_ROOT/committed" && "$operation" == status ]]; then fail=true; fi ;;
        candidate-commit) [[ "$operation" != commit ]] || fail=true ;;
    esac
    if [[ "$fail" == true ]]; then
        printf 'synthetic Git invocation failure\n' >&2
        return 128
    fi
    "$SOURCE_TEST_GIT" "$@" || return $?
    if [[ "$operation" == commit ]]; then
        : > "$SOURCE_TEST_ROOT/committed"
    fi
}
export -f git
`
	errorFunction := sourceGitScriptSection(t, "build-submission.sh", "infrastructure_failure() {\n", "\nusage() {")
	repositoryPolicy := sourceGitScriptSection(t, "build-submission.sh", "REPOSITORIES=(", "\nbase_sha=")
	buildSection := sourceGitScriptSection(t, "build-submission.sh", "source_identity=", "\nchmod 0600 \"$source_identity\"")
	command := exec.CommandContext(t.Context(), "bash", "-c", prelude+sourceBuilderGitDependency(t)+errorFunction+repositoryPolicy+"\n"+buildSection+"\nprintf 'candidate source authenticated\\n'\n")
	command.Env = append(os.Environ(), "SOURCE_TEST_ROOT="+root, "SOURCE_TEST_GIT="+gitPath,
		"SOURCE_TEST_STAGING="+strconv.FormatBool(staging), "SOURCE_TEST_BRANCH="+sourceBranch(staging),
		"SOURCE_TEST_BASE="+repositoryCommits["server"], "SOURCE_TEST_MODE="+mode,
		"SOURCE_TEST_SCOPED="+strconv.FormatBool(scoped), "SOURCE_TEST_LOCK_SHA256="+digest(lockBytes),
		"SOURCE_TEST_PATCH_SHA256="+digest([]byte(patch)), "SOURCE_TEST_POLICY_SHA256="+digest(policyBytes),
		"SOURCE_TEST_VALIDATOR="+validatorPath)
	return command.CombinedOutput()
}

// Missing helper dependencies are fixture failures, not synthetic Git errors.
// Extract the production helper itself; do not replace it with a Git shim.
func sourceBuilderGitDependency(t *testing.T) string {
	t.Helper()
	return sourceGitScriptSection(t, "subevaluation-ownership.sh", "evaluation_git() {\n", "\n}\n") + `
}
command_not_found_handle() {
    printf 'source fixture helper dependency is absent: %s\n' "$1" >&2
    exit 97
}
declare -F evaluation_git >/dev/null || exit 97
`
}

// A benign candidate still crosses the exact same source verification path.
func TestSubmissionBuilderAuthenticatesUnchangedProtectedSource(t *testing.T) {
	output, err := runSourceGitBuilderFixture(t, "", false)
	if err != nil || string(output) != "candidate source authenticated\n" {
		t.Fatalf("valid candidate source: %v: %s", err, output)
	}
}

// Safe Git global/diff options must not bypass the fixture's failure injector.
func TestScopedSubmissionBuilderAuthenticatesUnchangedProtectedSource(t *testing.T) {
	output, err := runSourceGitBuilderFixtureForScope(t, "", false, false, true)
	if err != nil || string(output) != "candidate source authenticated\n" {
		t.Fatalf("valid scoped candidate source: %v: %s", err, output)
	}
}

// A staging candidate is built on the staging-only temporary branch while
// retaining exactly the same patch/protected-source enforcement as production.
func TestStagingSubmissionBuilderRetainsStageBranchAndProtectedSource(t *testing.T) {
	output, err := runSourceGitBuilderFixtureForMode(t, "", false, true)
	if err != nil || string(output) != "candidate source authenticated\n" {
		t.Fatalf("valid staging candidate source: %v: %s", err, output)
	}
	output, err = runSourceGitBuilderFixtureForMode(t, "", true, true)
	exitError, ok := err.(*exec.ExitError)
	if !ok || exitError.ExitCode() != 1 || !strings.Contains(string(output), "submission attempted to modify the protected sim-latency source tree") {
		t.Fatalf("staging lost protected-source enforcement: %v: %s", err, output)
	}
}

// Exit 2 keeps trusted Git failures out of terminal submission rejection.
func TestSubmissionBuilderClassifiesSourceGitFailuresAsInfrastructure(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, mode := range []string{"status", "protected-status", "protected-diff", "protected-tree", "candidate-tree", "candidate-status", "candidate-commit"} {
			// The scoped builder has no server-relative protected status or diff:
			// its validator authenticates the clean candidate and protected tree.
			if scoped && (mode == "protected-status" || mode == "protected-diff") {
				continue
			}
			output, err := runSourceGitBuilderFixtureForScope(t, mode, false, false, scoped)
			exitError, ok := err.(*exec.ExitError)
			if !ok || exitError.ExitCode() != 2 || !strings.Contains(string(output), "evaluator infrastructure failure:") ||
				!strings.Contains(string(output), "synthetic Git invocation failure") ||
				strings.Contains(string(output), "source fixture helper dependency is absent:") ||
				strings.Contains(string(output), "submission attempted") || strings.Contains(string(output), "candidate source authenticated") {
				t.Errorf("scoped=%t %s: error=%v, output=%s", scoped, mode, err, output)
			}
		}
	}
}

// A real diff exit 1 remains distinct from invocation/error exit codes.
func TestSubmissionBuilderRejectsProtectedSourceChanges(t *testing.T) {
	output, err := runSourceGitBuilderFixture(t, "", true)
	exitError, ok := err.(*exec.ExitError)
	if !ok || exitError.ExitCode() != 1 || !strings.Contains(string(output), "submission attempted to modify the protected sim-latency source tree") ||
		strings.Contains(string(output), "infrastructure failure") {
		t.Fatalf("changed protected source: %v: %s", err, output)
	}
}

// A healthy daemon does not convert the builder's Git infrastructure exit into
// a terminal candidate result at the next boundary in the real evaluator.
func TestEvaluatorPreservesBuilderSourceGitInfrastructureFailure(t *testing.T) {
	root := t.TempDir()
	builderPath := filepath.Join(root, "builder")
	if err := os.WriteFile(builderPath, []byte("#!/usr/bin/env bash\nprintf 'synthetic Git infrastructure failure\\n' >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", "-c", `set -Eeuo pipefail
work_dir="$SOURCE_TEST_ROOT"
BUILD_SUBMISSION="$SOURCE_TEST_ROOT/builder"
MAX_BUILD_LOG_BYTES=1024
replicates=1
base_build_ref=synthetic-base
base_image_id=synthetic-base
candidate_source_root=/synthetic/candidate
source_mode_args=()
patch_path=/synthetic/canonical.patch
policy_path=/synthetic/policy.json
write_evaluation_progress() { :; }
log() { :; }
die() { printf '%s\n' "$*" >&2; exit 1; }
on_error() { return "$2"; }
sudo() { return 0; }
emit_candidate_build_failure() { printf 'unexpected terminal submission failure\n'; exit 99; }
`+evaluatorShellFunction(t, "build_candidate")+"\nbuild_candidate\n")
	command.Env = append(os.Environ(), "SOURCE_TEST_ROOT="+root)
	output, err := command.CombinedOutput()
	exitError, ok := err.(*exec.ExitError)
	if !ok || exitError.ExitCode() != 1 || !strings.Contains(string(output), "candidate builder failed because evaluator infrastructure is unavailable") ||
		strings.Contains(string(output), "unexpected terminal submission failure") {
		t.Fatalf("Git failure through evaluator build stage: %v: %s", err, output)
	}
}

// Empty stdout from a failed status command must never mean a clean checkout.
// Run the real mode selection before the extracted function so both the first
// and last source entries must be inspected before ownership can be sealed.
func TestEvaluatorRefusesToSealSourceWhenGitStatusFails(t *testing.T) {
	repositoryPolicy := sourceGitScriptSection(t, "evaluator-sidecar.sh", "REPOSITORIES=(", "\nround_id=")
	const prelude = `set -Eeuo pipefail
baseline_source_root="$SOURCE_TEST_ROOT"
candidate_source_root=/synthetic/candidate
staging="$SOURCE_TEST_STAGING"
source_branch="$SOURCE_TEST_BRANCH"
die() { printf '%s\n' "$*" >&2; exit 1; }
git() {
    local repository="${2##*/}"
    case "$3" in
        symbolic-ref) printf '%s\n' "$source_branch" ;;
        rev-parse) printf '%s\n' aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ;;
        status)
            printf '%s\n' "$repository" >> "$SOURCE_TEST_ROOT/status-repositories"
            if [ "$repository" = "$SOURCE_TEST_FAIL_REPOSITORY" ]; then
                printf 'synthetic Git status failure\n' >&2
                return 128
            fi
            ;;
        *) exit 99 ;;
    esac
}
sudo() { printf 'unexpected source seal\n'; exit 99; }
`
	for _, staging := range []bool{false, true} {
		for _, failedRepository := range []string{"server", "operator-core"} {
			root := t.TempDir()
			commits := map[string]string{}
			repositories := sourceRepositoryNamesForMode(staging)
			for _, repository := range repositories {
				commits[repository] = strings.Repeat("a", 40)
			}
			identity, err := json.Marshal(map[string]any{"repositories": commits})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".evaluation-source.json"), identity, 0o600); err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(t.Context(), "bash", "-c", prelude+repositoryPolicy+"\n"+evaluatorShellFunction(t, "seal_evaluation_source")+"\nseal_evaluation_source \"$baseline_source_root\" aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ''\n")
			command.Env = append(os.Environ(), "SOURCE_TEST_ROOT="+root, "SOURCE_TEST_STAGING="+strconv.FormatBool(staging),
				"SOURCE_TEST_BRANCH="+sourceBranch(staging), "SOURCE_TEST_FAIL_REPOSITORY="+failedRepository)
			output, err := command.CombinedOutput()
			exitError, ok := err.(*exec.ExitError)
			if !ok || exitError.ExitCode() != 1 || !strings.Contains(string(output), "synthetic Git status failure") ||
				!strings.Contains(string(output), "could not inspect temporary "+failedRepository+" source worktree") || strings.Contains(string(output), "unexpected source seal") {
				t.Fatalf("staging=%t failed=%s: Git status failure during sealing: %v: %s", staging, failedRepository, err, output)
			}
			if failedRepository == "server" {
				repositories = repositories[:1]
			}
			inspected, err := os.ReadFile(filepath.Join(root, "status-repositories"))
			if err != nil || string(inspected) != strings.Join(repositories, "\n")+"\n" {
				t.Fatalf("staging=%t failed=%s: unexpected Git inspection sequence %q: %v", staging, failedRepository, inspected, err)
			}
		}
	}
}
