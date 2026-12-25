// Keeps the frozen evaluator's exact repository protocol consistent across
// consumers while allowing the main control-plane module graph to evolve.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/model"
	"gopkg.in/yaml.v3"
)

// Audit the repository under test through a private immutable Git object. The
// operator's deployed checkpoint may intentionally preserve historical pins;
// it must never choose this regression's input or require live Git access.
// It asserts server main can be frozen now, so it runs only while a round is
// being prepared (competitionRoundPreparationOpen).
func TestSourceRepositorySetMatchesRequiredLocalModules(t *testing.T) {
	skipUnlessCompetitionRoundPreparation(t)
	moduleBytes, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sourceTestRepository(t, root, "server")
	serverRoot := filepath.Join(root, "server")
	if err := os.WriteFile(filepath.Join(serverRoot, "go.mod"), moduleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := parseSourceModuleGraph(t.Context(), moduleBytes)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := requiredLocalSourceLayout(parsed)
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range layout.inTreePaths {
		content, err := os.ReadFile(filepath.Join("..", "..", relative, "go.mod"))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(serverRoot, relative, "go.mod")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sourceTestGit(t, serverRoot, "add", "--all")
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "synthetic repository-under-test module snapshot")
	commit := sourceTestGit(t, serverRoot, "rev-parse", "HEAD")
	if err := verifyFrozenSourceGraph(context.Background(), serverRoot, commit); err != nil {
		t.Fatal(err)
	}
	if err := verifyFrozenSourceGraphForMode(context.Background(), serverRoot, commit, true); err != nil {
		t.Fatalf("repository under test cannot use the retired staging graph: %v", err)
	}
}

// Removing the operational-checkpoint dependency from the graph test must not
// make historical ten-repository manifests eligible for a new activation.
func TestSourceRepositoryManifestRejectsMissingGvisorForNewActivation(t *testing.T) {
	production := reviewedSourceTestManifest(t)
	production.EvaluationSource.Epochs = nil
	staging := stagingSourceTestManifest(t)
	for _, manifest := range []*sourceManifest{production, staging} {
		manifest.EvaluationSource.Generations[0].Repositories.Gvisor.Commit = ""
		if err := validateSourceManifest(manifest); err == nil || !strings.Contains(err.Error(), "repository gvisor has an invalid commit") {
			t.Fatalf("staging=%t: new activation accepted missing required gvisor pin: %v", manifest.Staging, err)
		}
	}
}

// A local fork added only to main cannot rewrite the old evaluator graph.
// Freezing that same changed commit must still reject the missing repository.
func TestSourceRepositoryCoverageReadsPinnedCommitNotMovingMain(t *testing.T) {
	root := t.TempDir()
	frozen := sourceTestRepository(t, root, "server")
	serverRoot := filepath.Join(root, "server")
	content := "module module.example/server\n\ngo 1.23.0\n\nrequire module.example/synthetic-new-dependency v0.0.0\n\nreplace module.example/synthetic-new-dependency => ../synthetic-new-dependency\n"
	if err := os.WriteFile(filepath.Join(serverRoot, "go.mod"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, serverRoot, "add", "go.mod")
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "synthetic moving main dependency")
	current := sourceTestGit(t, serverRoot, "rev-parse", "HEAD")
	if err := verifyFrozenSourceGraph(context.Background(), serverRoot, frozen); err != nil {
		t.Fatalf("moving main contaminated frozen dependency audit: %v", err)
	}
	if err := verifyFrozenSourceGraph(context.Background(), serverRoot, current); err == nil || !strings.Contains(err.Error(), "synthetic-new-dependency is absent") {
		t.Fatalf("new frozen base accepted an unpinned dependency: %v", err)
	}
}

// This independent fixture prevents a removed main dependency from silently
// shrinking every serializer, validator, image copy, and source ledger together.
func TestSourceRepositorySetPreservesFrozenEvaluatorGraph(t *testing.T) {
	want := []string{"server", "connect", "sdk", "proxy", "glog", "goidenticons", "userwireguard", "sn", "warp", "gvisor", "sidecar", "operator-core"}
	if got := sourceRepositoryNames(); !slices.Equal(got, want) {
		t.Fatalf("frozen evaluator repositories = %v, want %v", got, want)
	}
	if got := model.CompetitionSourceRepositoryNames(); !slices.Equal(got, want) {
		t.Fatalf("the control plane's graph of the twelve = %v, want %v", got, want)
	}
}

// The ledger takes sidecar as it retired operator-proxy, strictly: every epoch
// and generation pins it, and a ledger of the ten is refused, not completed.
func TestSourceLedgerRequiresSidecarPin(t *testing.T) {
	repositoryCommits := map[string]string{}
	for index, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = fmt.Sprintf("%040x", index+1)
	}
	manifest := sourceTestManifest(repositoryCommits)
	if err := validateSourceManifest(manifest); err != nil {
		t.Fatal(err)
	}
	content, err := yaml.Marshal(manifest)
	if err != nil || strings.Count(string(content), "sidecar:") != 1 {
		t.Fatalf("the ledger does not serialize its sidecar pin: %v\n%s", err, content)
	}
	decoded, err := decodeSourceManifest(content)
	if err != nil || decoded.EvaluationSource.Epochs[0].Repositories.Sidecar.Commit != repositoryCommits["sidecar"] {
		t.Fatalf("the ledger's sidecar pin did not survive its codec: %v", err)
	}
	if commits := manifest.EvaluationSource.Epochs[0].Repositories.commits(); len(commits) != 12 || commits["sidecar"] != manifest.EvaluationSource.Epochs[0].Repositories.Sidecar.Commit {
		t.Fatalf("the epoch's source identity does not name sidecar: %v", commits)
	}
	var document map[string]any
	if err := yaml.Unmarshal(content, &document); err != nil {
		t.Fatal(err)
	}
	epochs := document["evaluation_source"].(map[string]any)["epochs"].([]any)
	delete(epochs[0].(map[string]any)["repositories"].(map[string]any), "sidecar")
	ten, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeSourceManifest(ten); err == nil || !strings.Contains(err.Error(), "repository sidecar has an invalid commit") {
		t.Fatalf("a ledger of the ten repositories was accepted: %v", err)
	}
	manifest.EvaluationSource.Epochs[0].Repositories.Sidecar.Commit = "not-a-commit"
	if err := validateSourceManifest(manifest); err == nil {
		t.Fatal("a malformed sidecar pin was accepted")
	}
}

// The ledger takes operator-core as it took sidecar (QD-1393): every epoch and
// generation pins it, and a ledger of the eleven, the ten with sidecar alone,
// is refused, not completed.
func TestSourceLedgerRequiresOperatorCorePin(t *testing.T) {
	repositoryCommits := map[string]string{}
	for index, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = fmt.Sprintf("%040x", index+1)
	}
	manifest := sourceTestManifest(repositoryCommits)
	if err := validateSourceManifest(manifest); err != nil {
		t.Fatal(err)
	}
	content, err := yaml.Marshal(manifest)
	if err != nil || strings.Count(string(content), "operator-core:") != 1 {
		t.Fatalf("the ledger does not serialize its operator-core pin: %v\n%s", err, content)
	}
	decoded, err := decodeSourceManifest(content)
	if err != nil || decoded.EvaluationSource.Epochs[0].Repositories.OperatorCore.Commit != repositoryCommits["operator-core"] {
		t.Fatalf("the ledger's operator-core pin did not survive its codec: %v", err)
	}
	if commits := manifest.EvaluationSource.Epochs[0].Repositories.commits(); commits["operator-core"] != repositoryCommits["operator-core"] {
		t.Fatalf("the epoch's source identity does not name operator-core: %v", commits)
	}
	var document map[string]any
	if err := yaml.Unmarshal(content, &document); err != nil {
		t.Fatal(err)
	}
	epochs := document["evaluation_source"].(map[string]any)["epochs"].([]any)
	delete(epochs[0].(map[string]any)["repositories"].(map[string]any), "operator-core")
	eleven, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeSourceManifest(eleven); err == nil || !strings.Contains(err.Error(), "repository operator-core has an invalid commit") {
		t.Fatalf("a ledger of the ten with sidecar alone was accepted: %v", err)
	}
	manifest.EvaluationSource.Epochs[0].Repositories.OperatorCore.Commit = "not-a-commit"
	if err := validateSourceManifest(manifest); err == nil {
		t.Fatal("a malformed operator-core pin was accepted")
	}
}

// The evaluator locks sidecar and operator-core but no submission may change
// either (QD-1393): every path the production template's mono-root policy
// allows lies in one of the ten product repositories.
func TestProductionTemplateAllowsNoPathInSidecarOrOperatorCore(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("launch", "competition-production.yml.template"))
	if err != nil {
		t.Fatal(err)
	}
	var template struct {
		PatchPolicy struct {
			PathBase     string   `yaml:"path_base"`
			AllowedPaths []string `yaml:"allowed_paths"`
		} `yaml:"patch_policy"`
	}
	if err := yaml.Unmarshal(content, &template); err != nil {
		t.Fatal(err)
	}
	if template.PatchPolicy.PathBase != "mono_root_v1" || len(template.PatchPolicy.AllowedPaths) == 0 {
		t.Fatalf("the production template's patch policy is not the mono-root one: %+v", template.PatchPolicy)
	}
	for _, path := range template.PatchPolicy.AllowedPaths {
		repository, _, _ := strings.Cut(path, "/")
		if !slices.Contains(model.CompetitionSourceRepositoryNamesBeforeSidecar(), repository) {
			t.Errorf("the production template allows %s outside the ten product repositories", path)
		}
	}
}

// Synthetic module inputs contain no checkout paths, remote Git, or network
// resolution; they exercise required/local/versioned replacement semantics.
type sourceModuleVersionFixture = sourceModuleVersion

type sourceModuleReplacementFixture = sourceModuleReplacement

type sourceModuleGraphFixture = sourceModuleGraph

func sourceModuleGraphBytes(t *testing.T, repositories []string) []byte {
	t.Helper()
	module := sourceModuleGraphFixture{Module: sourceModuleVersionFixture{Path: "module.example/server"}}
	for _, repository := range repositories {
		if repository == "server" {
			continue
		}
		dependency := sourceModuleVersionFixture{Path: "module.example/" + repository, Version: "v0.0.0"}
		module.Require = append(module.Require, dependency)
		module.Replace = append(module.Replace, sourceModuleReplacementFixture{
			Old: dependency, New: sourceModuleVersionFixture{Path: "../" + repository},
		})
	}
	encoded, err := json.Marshal(module)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// Removing Warp on main must not change the evaluator lock.
func TestSourceRepositoryCoverageRetainsFrozenDependencyRemovedFromMain(t *testing.T) {
	locked := sourceRepositoryNames()
	frozen := slices.Clone(locked)
	currentMain := slices.DeleteFunc(slices.Clone(locked), func(repository string) bool { return repository == "warp" })
	for _, graph := range [][]string{frozen, currentMain} {
		if err := requireLocalSourceRepositoryCoverage(sourceModuleGraphBytes(t, graph), locked); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(locked, frozen) || !slices.Contains(locked, "warp") {
		t.Fatalf("main module inspection changed the frozen lock: %v", locked)
	}
}

func TestSourceRepositoryCoverageRejectsNewUnpinnedDependency(t *testing.T) {
	locked := sourceRepositoryNames()
	required := append(slices.Clone(locked), "synthetic-new-dependency")
	err := requireLocalSourceRepositoryCoverage(sourceModuleGraphBytes(t, required), locked)
	if err == nil || !strings.Contains(err.Error(), "synthetic-new-dependency is absent") {
		t.Fatalf("new unpinned local module accepted: %v", err)
	}
}

// Several local modules can belong to one locked repository. Its direct root
// module need not be required, and repeated ownership must not duplicate it.
func TestSourceRepositoryCoverageIncludesNestedModules(t *testing.T) {
	for _, includeRootModule := range []bool{false, true} {
		repositories := []string{"server"}
		if includeRootModule {
			repositories = append(repositories, "connect")
		}
		var module sourceModuleGraphFixture
		if err := json.Unmarshal(sourceModuleGraphBytes(t, repositories), &module); err != nil {
			t.Fatal(err)
		}
		for index, localPath := range []string{"../connect/synthetic-transport", "../connect/synthetic-vendor/transport"} {
			dependency := sourceModuleVersionFixture{Path: fmt.Sprintf("module.example/transport%d", index), Version: "v1.0.0"}
			module.Require = append(module.Require, dependency)
			module.Replace = append(module.Replace, sourceModuleReplacementFixture{
				Old: dependency, New: sourceModuleVersionFixture{Path: localPath},
			})
		}
		moduleBytes, err := json.Marshal(module)
		if err != nil {
			t.Fatal(err)
		}
		got, err := requiredLocalSourceRepositories(moduleBytes)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"connect", "server"}; !slices.Equal(got, want) {
			t.Fatalf("includeRootModule=%t: owning repositories = %v, want %v", includeRootModule, got, want)
		}
		if err := requireLocalSourceRepositoryCoverage(moduleBytes, sourceRepositoryNames()); err != nil {
			t.Fatal(err)
		}
	}
}

// Being nested does not make a new repository part of the frozen lock, even
// when the nested directory has the same name as an already locked sibling.
func TestSourceRepositoryCoverageRejectsUnpinnedNestedModule(t *testing.T) {
	var module sourceModuleGraphFixture
	if err := json.Unmarshal(sourceModuleGraphBytes(t, []string{"server", "synthetic-new-dependency"}), &module); err != nil {
		t.Fatal(err)
	}
	module.Replace[0].New.Path += "/connect"
	moduleBytes, err := json.Marshal(module)
	if err != nil {
		t.Fatal(err)
	}
	err = requireLocalSourceRepositoryCoverage(moduleBytes, sourceRepositoryNames())
	if err == nil || !strings.Contains(err.Error(), "synthetic-new-dependency is absent") {
		t.Fatalf("unpinned nested module did not identify its owning repository: %v", err)
	}
}

// An unused, version-mismatched or remote replacement supplies no local source
// to the required graph and must not create a spurious repository obligation.
func TestSourceRepositoryCoverageIgnoresInactiveReplacements(t *testing.T) {
	var module sourceModuleGraphFixture
	if err := json.Unmarshal(sourceModuleGraphBytes(t, []string{"server", "connect"}), &module); err != nil {
		t.Fatal(err)
	}
	module.Require = append(module.Require,
		sourceModuleVersionFixture{Path: "module.example/versioned", Version: "v1.0.0"},
		sourceModuleVersionFixture{Path: "module.example/remote", Version: "v1.0.0"},
	)
	module.Replace = append(module.Replace,
		sourceModuleReplacementFixture{
			Old: sourceModuleVersionFixture{Path: "module.example/unused"},
			New: sourceModuleVersionFixture{Path: "../../synthetic-unused"},
		},
		sourceModuleReplacementFixture{
			Old: sourceModuleVersionFixture{Path: "module.example/versioned", Version: "v2.0.0"},
			New: sourceModuleVersionFixture{Path: "../../synthetic-version-mismatch"},
		},
		sourceModuleReplacementFixture{
			Old: sourceModuleVersionFixture{Path: "module.example/remote"},
			New: sourceModuleVersionFixture{Path: "module.example/remote-replacement", Version: "v2.0.0"},
		},
	)
	moduleBytes, err := json.Marshal(module)
	if err != nil {
		t.Fatal(err)
	}
	got, err := requiredLocalSourceRepositories(moduleBytes)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"connect", "server"}; !slices.Equal(got, want) {
		t.Fatalf("inactive replacements changed required repositories to %v, want %v", got, want)
	}
}

// Modules may descend into a sibling, but cannot escape it or rely on path
// aliases whose owner differs before and after cleaning.
func TestSourceRepositoryCoverageRetainsSiblingLayoutBoundary(t *testing.T) {
	var module sourceModuleGraphFixture
	if err := json.Unmarshal(sourceModuleGraphBytes(t, []string{"server", "connect"}), &module); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"../../connect", "/synthetic/connect", "./", "./nested/../connect", "../", "../.", "../..",
		"../connect/..", "../connect/../sdk", "../connect/nested/../../sdk",
		"../connect//nested", "../connect/./nested", "../connect/nested/",
		`../connect/nested\..\..\synthetic`,
	} {
		module.Replace[0].New.Path = path
		encoded, err := json.Marshal(module)
		if err != nil {
			t.Fatal(err)
		}
		if err := requireLocalSourceRepositoryCoverage(encoded, sourceRepositoryNames()); err == nil || !strings.Contains(err.Error(), "outside the sibling-repository layout") {
			t.Fatalf("module %q was not rejected at its layout boundary: %v", path, err)
		}
	}
}

// Every independently deployed shell consumer must agree with the Go policy,
// including both its iteration list and its exact-set JSON validator.
func TestEvaluatorSourceToolsUseCompleteRepositorySet(t *testing.T) {
	for _, fixture := range []struct {
		path         string
		validateJson bool
	}{
		{path: "evaluator/container/build-base.sh", validateJson: true},
		{path: "evaluator/container/prepare-evaluation-source.sh", validateJson: true},
		{path: "evaluator/container/build-submission.sh", validateJson: true},
		{path: "evaluator/container/evaluator-sidecar.sh", validateJson: false},
		{path: "evaluator/container/evaluator-minimum-work-sidecar.sh", validateJson: false},
		{path: "evaluator/container/evaluator-work-coverage-sidecar.sh", validateJson: false},
		{path: "evaluator/container/evaluator-subevaluation.sh", validateJson: false},
	} {
		scriptBytes, err := os.ReadFile(fixture.path)
		if err != nil {
			t.Fatal(err)
		}
		script := string(scriptBytes)
		if strings.Count(script, `for repository in "${REPOSITORIES[@]}"; do`) == 0 {
			t.Errorf("%s does not iterate exactly the complete source set", fixture.path)
		}
		start := strings.Index(script, "\nREPOSITORIES=(")
		end := strings.Index(script, "\nreadonly REPOSITORIES\n")
		if start < 0 || end <= start {
			t.Fatalf("%s lacks explicit mode-specific repository selection", fixture.path)
		}
		for _, staging := range []bool{false, true} {
			command := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+script[start:end]+"\nprintf '%s\\n' \"${REPOSITORIES[@]}\"\n")
			command.Env = []string{"PATH=" + os.Getenv("PATH"), "staging=" + strconv.FormatBool(staging)}
			output, err := command.CombinedOutput()
			if err != nil || !slices.Equal(strings.Fields(string(output)), sourceRepositoryNamesForMode(staging)) {
				t.Fatalf("%s staging=%t selected %q: %v", fixture.path, staging, output, err)
			}
		}
		if fixture.validateJson && (!strings.Contains(script, `--argjson repositories "$repository_names_json"`) ||
			!strings.Contains(script, `repository_names_json="$(printf '%s\n' "${REPOSITORIES[@]}" | jq -Rsc 'split("\n")[:-1]')"`)) {
			t.Errorf("%s JSON validation does not use its exact selected repository list", fixture.path)
		}
	}
}

// Image copying must not omit a locked dependency or silently add an unlocked
// repository beside the authenticated source graph.
func TestEvaluatorBaseCopiesExactlyLockedRepositories(t *testing.T) {
	dockerfileBytes, err := os.ReadFile(filepath.Join("evaluator", "container", "Dockerfile.base"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(dockerfileBytes)
	copyPattern := regexp.MustCompile(`(?m)^COPY source/.*$`)
	if copies := copyPattern.FindAllString(dockerfile, -1); !slices.Equal(copies, []string{"COPY source/ /workspace/"}) {
		t.Fatalf("image must copy only the builder's mode-specific source context: %v", copies)
	}
	if strings.Contains(dockerfile, "/workspace/operator-proxy") {
		t.Fatal("image still trusts a retired repository")
	}
}

// Execute the builder's real commit collection and lock serializer without
// Docker, remote Git, or Bash associative arrays, including hyphenated names.
func TestEvaluatorBaseSourceLockPreservesAllCommits(t *testing.T) {
	scriptBytes, err := os.ReadFile(filepath.Join("evaluator", "container", "build-base.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(scriptBytes)
	initializationStart := strings.Index(script, "\nREPOSITORIES=(")
	initializationEnd := strings.Index(script, "\n\nsource_record=")
	collectionStart := strings.Index(script, "\nfor repository in \"${REPOSITORIES[@]}\"; do\n")
	collectionEnd := strings.Index(script, "\nsource_lock_sha256=")
	if initializationStart < 0 || initializationEnd <= initializationStart || collectionStart < initializationEnd || collectionEnd <= collectionStart {
		t.Fatal("base source-lock collection or serializer is missing")
	}
	workspaceRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for index, repository := range sourceRepositoryNames() {
		commit := fmt.Sprintf("%040x", index+1)
		repositoryCommits[repository] = commit
		if err := os.MkdirAll(filepath.Join(workspaceRoot, repository, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	recordBytes, err := json.Marshal(sourceRecord{Repositories: repositoryCommits})
	if err != nil {
		t.Fatal(err)
	}
	const prelude = `set -Eeuo pipefail
# Enforce the Bash 3.2 boundary even when the host has a newer Bash.
declare() {
    [ "${1:-}" != -A ] || { printf 'fixture associative arrays are unavailable\n' >&2; return 2; }
    builtin declare "$@"
}
overlay_worktree() { :; }
git() {
    [ "$1" != init ] || return 0
    [ "$1" = -C ] || return 91
    local repository="${2##*/}"
    [ "$staging" != true ] || [ "$repository" != operator-proxy ] || return 95
    shift 2
    case "$1" in
        remote)
            case "$2" in
                get-url) printf 'file://%s/%s\n' "$WORKSPACE_ROOT" "$repository" ;;
                add) : ;;
                *) return 92 ;;
            esac ;;
        fetch|checkout|status) : ;;
        rev-parse)
            [ "$2" = HEAD ] || return 93
            jq -er --arg repository "$repository" '.repositories[$repository]' <<<"$source_record" ;;
        *) printf 'unexpected Git dependency: %s\n' "$*" >&2; return 94 ;;
    esac
}
`
	body := prelude + script[initializationStart:initializationEnd] + "\n" + script[collectionStart:collectionEnd] + "\nprintf '%s\\n' \"$base_sha\"\n"
	for _, mode := range []struct{ staging, includeWorktree bool }{
		{staging: false, includeWorktree: false}, {staging: false, includeWorktree: true}, {staging: true, includeWorktree: false},
	} {
		includeWorktree := mode.includeWorktree
		expectedCommits := maps.Clone(repositoryCommits)
		buildContext := t.TempDir()
		command := exec.CommandContext(t.Context(), "/bin/bash", "-c", body)
		command.Env = []string{
			"PATH=" + os.Getenv("PATH"), "LANG=C", "LC_ALL=C",
			"WORKSPACE_ROOT=" + workspaceRoot, "build_context=" + buildContext,
			"source_record=" + string(recordBytes), "include_worktree=" + strconv.FormatBool(includeWorktree),
			"staging=" + strconv.FormatBool(mode.staging),
		}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("include_worktree=%t: serialize base source lock: %v: %s", includeWorktree, err, output)
		}
		if strings.TrimSpace(string(output)) != repositoryCommits["server"] {
			t.Fatalf("include_worktree=%t: base SHA = %q, want %s", includeWorktree, output, repositoryCommits["server"])
		}
		lockPath := filepath.Join(buildContext, "source-lock.json")
		if !includeWorktree {
			if _, err := loadEvaluatorSourceLockForMode(lockPath, mode.staging); err != nil {
				t.Fatal(err)
			}
		}
		lockBytes, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		var lock evaluatorSourceLock
		if err := json.Unmarshal(lockBytes, &lock); err != nil {
			t.Fatal(err)
		}
		if lock.Schema != 1 || lock.DevelopmentSnapshot != includeWorktree || !maps.Equal(lock.Repositories, expectedCommits) {
			t.Fatalf("staging=%t include_worktree=%t: base source lock = %s, want commits %v", mode.staging, includeWorktree, lockBytes, expectedCommits)
		}
	}
}

// Exercise the actual staging preflight before any API side effect. A matching
// count alone must not accept a substituted dependency or a malformed commit.
func TestRunMainStagingSourceRequiresExactRepositorySet(t *testing.T) {
	scriptBytes, err := os.ReadFile("run-main.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(scriptBytes)
	start := strings.Index(script, "\nverify_staging_source() {\n")
	end := strings.Index(script, "\nlatest_source_epoch() {\n")
	if start < 0 || end <= start {
		t.Fatal("staging source preflight is missing")
	}
	binaryPath := filepath.Join(t.TempDir(), "sim-latency")
	if err := os.WriteFile(binaryPath, []byte("#!/bin/bash\nprintf '%s\\n' \"$SOURCE_TEST_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	prelude := `set -Eeuo pipefail
source_config=/synthetic/source.yml
workspace_root=/synthetic/repositories
sim_binary() { printf '%s\n' "$SOURCE_TEST_BINARY"; }
fail() { printf '%s\n' "$*" >&2; exit 1; }
write_evidence() { [[ $1 == staging-source.json ]]; printf '%s\n' "$2"; }
`
	for _, fixture := range []struct {
		name   string
		omit   string
		extra  string
		change string
	}{
		{name: "complete"},
		{name: "missing-userwireguard", omit: "userwireguard"},
		{name: "missing-warp", omit: "warp"},
		{name: "missing-gvisor", omit: "gvisor"},
		{name: "unexpected", extra: "unexpected"},
		{name: "substituted", omit: "warp", extra: "unexpected"},
		{name: "malformed-commit", change: "userwireguard"},
	} {
		repositoryCommits := sourceTestCommits(strings.Repeat("a", 40))
		delete(repositoryCommits, fixture.omit)
		if fixture.extra != "" {
			repositoryCommits[fixture.extra] = strings.Repeat("b", 40)
		}
		if fixture.change != "" {
			repositoryCommits[fixture.change] = "invalid"
		}
		recordBytes, err := json.Marshal(sourceRecord{Schema: 1, Epoch: 0, Branch: stagingEvaluationSourceBranch, Repositories: repositoryCommits})
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command("bash", "-c", prelude+script[start:end]+"\nverify_staging_source\n")
		command.Env = append(os.Environ(), "SOURCE_TEST_BINARY="+binaryPath, "SOURCE_TEST_RECORD="+string(recordBytes))
		output, err := command.CombinedOutput()
		if fixture.name == "complete" {
			if err != nil || strings.TrimSpace(string(output)) != string(recordBytes) {
				t.Fatalf("complete staging source: %v: %s", err, output)
			}
		} else if err == nil || !strings.Contains(string(output), "staging source check returned an invalid identity") {
			t.Errorf("%s staging source: error = %v, output = %s", fixture.name, err, output)
		}
	}
}

// The source preparer sees only synthetic Docker responses and test-local Git
// clones; no daemon, real image, root privileges, or operator checkout is used.
func TestPrepareEvaluationSourceAuthenticatesCompleteRepositorySet(t *testing.T) {
	root := t.TempDir()
	imageRoot := filepath.Join(root, "image")
	commandRoot := filepath.Join(root, "bin")
	for _, directory := range []string{imageRoot, commandRoot} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	repositoryCommits := map[string]string{}
	const nestedModulePath = "synthetic-transport/go.mod"
	const nestedModule = "module module.example/synthetic-transport\n"
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, imageRoot, repository)
		repositoryRoot := filepath.Join(imageRoot, repository)
		if repository == "connect" {
			modulePath := filepath.Join(repositoryRoot, nestedModulePath)
			if err := os.MkdirAll(filepath.Dir(modulePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modulePath, []byte(nestedModule), 0o600); err != nil {
				t.Fatal(err)
			}
			sourceTestGit(t, repositoryRoot, "add", "--", nestedModulePath)
			sourceTestGit(t, repositoryRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "tracked nested module")
			repositoryCommits[repository] = sourceTestGit(t, repositoryRoot, "rev-parse", "HEAD")
		}
		sourceTestGit(t, repositoryRoot, "checkout", "--quiet", "--detach")
	}
	sudoFixture := `#!/usr/bin/env bash
set -Eeuo pipefail
[[ $1 == -n ]]
shift
case $1 in
    chown) exit 0 ;;
    chmod|rm) exec "$@" ;;
    docker) shift ;;
    *) exit 91 ;;
esac
case $1 in
    info|rm) ;;
    create) printf '%s\n' synthetic-source-container ;;
    image)
        [[ $2 == inspect && $3 == --format ]]
        case $4 in
            '{{.Id}}') printf '%s\n' "$SOURCE_TEST_IMAGE_ID" ;;
            *competition.staging*) printf '%s\n' "$SOURCE_TEST_IMAGE_STAGING" ;;
            *image-kind*) printf '%s\n' evaluator-base ;;
            *base-sha*) git -C "$SOURCE_TEST_IMAGE_ROOT/server" rev-parse HEAD ;;
            *source-epoch*) printf '%s\n' 0 ;;
            *source-lock-sha256*) sha256sum "$SOURCE_TEST_IMAGE_ROOT/source-lock.json" | awk '{print $1}' ;;
            *) exit 92 ;;
        esac
        ;;
    cp)
        case $2 in
            synthetic-source-container:/opt/urnetwork/source-lock.json)
                cp "$SOURCE_TEST_IMAGE_ROOT/source-lock.json" "$3"
                ;;
            synthetic-source-container:/workspace/*)
                if [[ "$SOURCE_TEST_IMAGE_STAGING" == true && "$2" == */operator-proxy ]]; then
                    printf 'retired staging repository was accessed\n' >&2
                    exit 95
                fi
                cp -a "$SOURCE_TEST_IMAGE_ROOT/${2##*/}" "$3"
                ;;
            *) exit 93 ;;
        esac
        ;;
    *) exit 94 ;;
esac
`
	if err := os.WriteFile(filepath.Join(commandRoot, "sudo"), []byte(sudoFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const gitFixture = `#!/usr/bin/env bash
set -Eeuo pipefail
if [[ "$SOURCE_TEST_FAIL_STATUS" == true && "$3" == status ]]; then
    printf 'synthetic Git status failure\n' >&2
    exit 128
fi
exec "$SOURCE_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(commandRoot, "git"), []byte(gitFixture), 0o700); err != nil {
		t.Fatal(err)
	}
	imageId := "sha256:" + strings.Repeat("b", 64)
	for _, fixture := range []struct {
		name       string
		omit       string
		extra      string
		change     string
		failStatus bool
		staging    bool
		imageStage bool
		pathBase   string
		wantErr    string
	}{
		{name: "complete"},
		{name: "broad-capability", pathBase: "mono_root_v1"},
		{name: "unknown-capability", pathBase: "synthetic-unknown", wantErr: "source lock is malformed"},
		{name: "explicit-staging", staging: true, imageStage: true},
		{name: "production-retired-extra", extra: "operator-proxy", wantErr: "source lock is malformed"},
		{name: "staging-retired-extra", staging: true, imageStage: true, extra: "operator-proxy", wantErr: "source lock is malformed"},
		{name: "staging-rejects-production-image", staging: true, wantErr: "staging source requires an explicitly staging evaluator image"},
		{name: "production-rejects-staging-image", imageStage: true, wantErr: "production source cannot use a staging evaluator image"},
		{name: "git-status-failure", failStatus: true, wantErr: "synthetic Git status failure"},
		{name: "missing-userwireguard", omit: "userwireguard", wantErr: "source lock is malformed"},
		{name: "missing-warp", omit: "warp", wantErr: "source lock is malformed"},
		{name: "missing-gvisor", omit: "gvisor", wantErr: "source lock is malformed"},
		{name: "unexpected", extra: "unexpected", wantErr: "source lock is malformed"},
		{name: "substituted", omit: "warp", extra: "unexpected", wantErr: "source lock is malformed"},
		{name: "userwireguard-mismatch", change: "userwireguard", wantErr: "repository userwireguard does not match the source lock"},
		{name: "warp-mismatch", change: "warp", wantErr: "repository warp does not match the source lock"},
		{name: "gvisor-mismatch", change: "gvisor", wantErr: "repository gvisor does not match the source lock"},
	} {
		lockedCommits := maps.Clone(repositoryCommits)
		expectedCommits := maps.Clone(repositoryCommits)
		if fixture.omit != "" {
			delete(lockedCommits, fixture.omit)
		}
		if fixture.extra != "" {
			lockedCommits[fixture.extra] = strings.Repeat("c", 40)
		}
		if fixture.change != "" {
			lockedCommits[fixture.change] = strings.Repeat("d", 40)
		}
		lockBytes, err := json.Marshal(evaluatorSourceLock{Schema: 1, CandidatePathBase: fixture.pathBase, Repositories: lockedCommits})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(imageRoot, "source-lock.json"), lockBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(root, fixture.name)
		arguments := []string{"evaluator/container/prepare-evaluation-source.sh", "--base-image", imageId, "--destination", destination}
		if fixture.staging {
			arguments = append(arguments, "--staging")
		}
		command := exec.Command("bash", arguments...)
		command.Env = append(os.Environ(),
			"PATH="+commandRoot+string(os.PathListSeparator)+os.Getenv("PATH"),
			"SOURCE_TEST_IMAGE_ROOT="+imageRoot,
			"SOURCE_TEST_IMAGE_ID="+imageId,
			fmt.Sprintf("SOURCE_TEST_IMAGE_STAGING=%t", fixture.imageStage),
			"SOURCE_TEST_REAL_GIT="+gitPath,
			fmt.Sprintf("SOURCE_TEST_FAIL_STATUS=%t", fixture.failStatus),
		)
		output, err := command.CombinedOutput()
		if fixture.wantErr != "" {
			if err == nil || !strings.Contains(string(output), fixture.wantErr) {
				t.Fatalf("%s: error = %v, output = %s, want %q", fixture.name, err, output, fixture.wantErr)
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatalf("%s: rejected source checkout survived cleanup: %v", fixture.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("prepare complete source: %v: %s", err, output)
		}
		var identity struct {
			Staging           bool              `json:"staging"`
			Branch            string            `json:"branch"`
			BaseImageId       string            `json:"base_image_id"`
			CandidatePathBase string            `json:"candidate_path_base"`
			Repositories      map[string]string `json:"repositories"`
		}
		if err := json.Unmarshal(output, &identity); err != nil {
			t.Fatal(err)
		}
		if identity.Staging != fixture.staging || identity.Branch != sourceBranch(fixture.staging) || identity.BaseImageId != imageId || identity.CandidatePathBase != fixture.pathBase || !maps.Equal(identity.Repositories, expectedCommits) {
			t.Fatalf("prepared source identity = %+v, want image %s and repositories %v", identity, imageId, expectedCommits)
		}
		retainedLock, err := os.ReadFile(filepath.Join(destination, ".evaluation-source-lock.json"))
		if err != nil || !bytes.Equal(retainedLock, lockBytes) {
			t.Fatalf("preparer did not preserve authenticated raw source-lock bytes: %v", err)
		}
		if fixture.pathBase == "" && bytes.Contains(output, []byte(`"candidate_path_base"`)) {
			t.Fatal("legacy identity was silently relabeled with prospective capability")
		}
		moduleBytes, err := os.ReadFile(filepath.Join(destination, "connect", nestedModulePath))
		if err != nil || string(moduleBytes) != nestedModule {
			t.Fatalf("prepared nested module = %q, error = %v, want the locked repository's bytes", moduleBytes, err)
		}
		for _, repository := range sourceRepositoryNamesForMode(fixture.staging) {
			preparedRoot := filepath.Join(destination, repository)
			if branch := sourceTestGit(t, preparedRoot, "symbolic-ref", "--short", "HEAD"); branch != sourceBranch(fixture.staging) {
				t.Errorf("prepared %s branch = %s", repository, branch)
			}
			if status := sourceTestGit(t, preparedRoot, "status", "--porcelain=v1", "--untracked-files=all"); status != "" {
				t.Errorf("prepared %s is dirty: %s", repository, status)
			}
			if branch := sourceTestGit(t, filepath.Join(imageRoot, repository), "rev-parse", "--abbrev-ref", "HEAD"); branch != "HEAD" {
				t.Errorf("image fixture %s was modified: branch = %s", repository, branch)
			}
		}
	}
}
