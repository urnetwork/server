// Service commands and release tests share a reviewed source graph. Resolve it
// without service imports so missing, stale or dirty siblings fail clearly.
package sourcegraph

import (
	"encoding/json"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"
)

// Only the effective module identity matters; local replacements can silently
// override a correct requirement and must remain visible to the assertions.
type sourceModule struct {
	Path    string
	Version string
	Dir     string
	Replace *sourceModule
}

func serverDirectory(t *testing.T) string {
	t.Helper()
	directory, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return directory
}

// Resolve the checked-in server main module with no workspace or network fallback.
// Qualification downloads dependencies first and runs with a frozen go.sum.
func resolvedSourceModule(t *testing.T, modulePath string) sourceModule {
	t.Helper()
	return resolvedSourceModuleIn(t, serverDirectory(t), modulePath)
}

func resolvedSourceModuleIn(t *testing.T, directory, modulePath string) sourceModule {
	t.Helper()
	command := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-json", modulePath)
	command.Dir = directory
	command.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly", "GOPROXY=off", "GOSUMDB=off")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("resolve %s without changing source or downloading modules: %v\n%s", modulePath, err, output)
	}
	var module sourceModule
	if err := json.Unmarshal(output, &module); err != nil {
		t.Fatalf("decode resolved %s: %v\n%s", modulePath, err, output)
	}
	return module
}

// lock.yml beside this file is the source lock a clean checkout follows.
type sourceLock struct {
	Go       string `yaml:"go"`
	Siblings []struct {
		Repository string `yaml:"repository"`
		Path       string `yaml:"path"`
		Ref        string `yaml:"ref"`
	} `yaml:"siblings"`
}

// Every assertion reads the one checked-in lock rather than a second,
// eventually contradictory pin list.
func readSourceLock(t *testing.T) sourceLock {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(serverDirectory(t), "local", "source-graph", "lock.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var lock sourceLock
	if err := yaml.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	return lock
}

// The lock's exact revision for one sibling checkout.
func reviewedRevision(t *testing.T, sibling, repository string) string {
	t.Helper()
	var revisions []string
	for _, checkout := range readSourceLock(t).Siblings {
		if checkout.Path == sibling {
			if checkout.Repository != repository || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(checkout.Ref) {
				t.Fatalf("%s checkout must pin a complete %s commit: %+v", sibling, repository, checkout)
			}
			revisions = append(revisions, checkout.Ref)
		}
	}
	if len(revisions) != 1 {
		t.Fatalf("expected one reviewed %s checkout, got %d", sibling, len(revisions))
	}
	return revisions[0]
}

func requireReviewedSibling(t *testing.T, modulePath, sibling, repository, subdirectory string) {
	t.Helper()
	module := resolvedSourceModule(t, modulePath)
	wantPath := filepath.ToSlash(filepath.Join("..", sibling, subdirectory))
	wantDirectory := filepath.Join(serverDirectory(t), wantPath)
	if module.Path != modulePath || module.Replace == nil || module.Replace.Path != wantPath || module.Replace.Version != "" || module.Replace.Dir != wantDirectory {
		t.Fatalf("%s resolved outside its reviewed sibling: %+v replacement=%+v", modulePath, module, module.Replace)
	}
	requireReviewedCheckout(t, sibling, repository)
}

// The sibling stands at its locked commit, and holds nothing else that go reads
// to build or test server's packages or the sibling's own testedPackages.
func requireReviewedCheckout(t *testing.T, sibling, repository string, testedPackages ...string) {
	t.Helper()
	revision := reviewedRevision(t, sibling, repository)
	root := filepath.Join(serverDirectory(t), "..", sibling)
	gitOutput := func(arguments ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), "git", arguments...)
		command.Dir = root
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("inspect %s source: %v\n%s", sibling, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	actualRoot, err := filepath.EvalSymlinks(gitOutput("rev-parse", "--show-toplevel"))
	if err != nil || actualRoot != canonicalRoot {
		t.Fatalf("%s must be its own checkout: root=%q want=%q err=%v", sibling, actualRoot, canonicalRoot, err)
	}
	if actual := gitOutput("rev-parse", "HEAD"); actual != revision {
		t.Fatalf("%s HEAD = %s, reviewed service graph requires %s", sibling, actual, revision)
	}
	// Untracked and ignored Go or embedded files can alter the effective graph
	// even when HEAD matches. Any changed or untracked file is refused; an
	// ignored one, such as another suite's test binary, only when go reads it.
	var refused []string
	ignored := map[string]bool{}
	for entry := range strings.SplitSeq(gitOutput("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching"), "\x00") {
		if name, ok := strings.CutPrefix(entry, "!! "); ok {
			ignored[filepath.Clean(filepath.FromSlash(name))] = true
		} else if entry != "" {
			refused = append(refused, entry)
		}
	}
	refuseIgnored := func(inputs map[string]string, err error) {
		if err != nil {
			refused = append(refused, fmt.Sprintf("ignored files that go may read: %v", err))
			return
		}
		for _, line := range ignoredSourceInputs(canonicalRoot, ignored, inputs) {
			if !slices.Contains(refused, line) {
				refused = append(refused, line)
			}
		}
	}
	if 0 < len(ignored) {
		refuseIgnored(serverSourceInputs())
		if 0 < len(testedPackages) {
			refuseIgnored(sourceInputs(t.Context(), canonicalRoot, testedPackages...))
		}
	}
	if 0 < len(refused) {
		t.Fatalf("%s has source changes outside reviewed commit %s:\n%s", sibling, revision, strings.Join(refused, "\n"))
	}
}

func TestReleaseSourceGraphPinsSdkWithoutSiblingOverride(t *testing.T) {
	requireReviewedSibling(t, "github.com/urnetwork/sdk", "sdk", "urnetwork/sdk", "")
}

func TestReleaseSourceGraphPinsConnectWithoutSiblingOverride(t *testing.T) {
	requireReviewedSibling(t, "github.com/urnetwork/connect", "connect", "urnetwork/connect", "")
}

// Dependency replacements are not inherited: SCTP must resolve to the tracked
// subtree of the same reviewed Connect revision as the service transport.
func TestReleaseSourceGraphPinsReviewedSctpFork(t *testing.T) {
	requireReviewedSibling(t, "github.com/pion/sctp", "connect", "urnetwork/connect", "sctp")
}

func TestReleaseSourceGraphPinsNativeFeeOwner(t *testing.T) {
	requireReviewedSibling(t, "github.com/urfoundation/sn", "sn", "urfoundation/sn", "")
	requireReviewedSibling(t, "github.com/centrifuge/go-substrate-rpc-client/v4", "sn", "urfoundation/sn", "third_party/go-substrate-rpc-client")
}

// Dependency replacements are not inherited, so server repeats sidecar's, and
// smtpproof is that same reviewed revision's nested module. Build's sidecar
// gitlink pins this commit too (build/.gitmodules).
func TestReleaseSourceGraphPinsSidecar(t *testing.T) {
	requireReviewedSibling(t, "github.com/urnetwork/sidecar", "sidecar", "urnetwork/sidecar", "")
	requireReviewedSibling(t, "github.com/urnetwork/sidecar/smtpproof", "sidecar", "urnetwork/sidecar", "smtpproof")
}

// Dependency replacements are not inherited, so server repeats sidecar's
// operator-core replace, and coretest is that same reviewed revision's nested
// module. Build's operator-core gitlink pins this commit too (build/.gitmodules).
func TestReleaseSourceGraphPinsOperatorCore(t *testing.T) {
	requireReviewedSibling(t, "github.com/urnetwork/operator-core", "operator-core", "urnetwork/operator-core", "")
	requireReviewedSibling(t, "github.com/urnetwork/operator-core/coretest", "operator-core", "urnetwork/operator-core", "coretest")
}

// The quality probes live in qualityprobe/ with their history, and their
// standalone repository is retired. A pin for it would send every clean
// checkout after source that nothing builds or tests.
func TestReleaseSourceGraphLockOmitsRetiredSiblings(t *testing.T) {
	retiredSiblings := []string{"operator-proxy"}
	for _, checkout := range readSourceLock(t).Siblings {
		for _, retiredSibling := range retiredSiblings {
			if checkout.Path == retiredSibling || checkout.Repository == "urnetwork/"+retiredSibling {
				t.Errorf("source lock pins retired sibling %s: %+v", retiredSibling, checkout)
			}
		}
	}
}

func TestReleaseSourceGraphPinsRemainingServiceSiblings(t *testing.T) {
	for _, sibling := range []string{"proxy", "glog", "goidenticons", "userwireguard", "quic-go"} {
		t.Run(sibling, func(t *testing.T) {
			requireReviewedSibling(t, "github.com/urnetwork/"+sibling, sibling, "urnetwork/"+sibling, "")
		})
	}
}

// Server and the SN fixture generator must consume the same reviewed sibling.
// A cached module at that revision would bypass the frozen PERF arm's source.
func TestReleaseSourceGraphPinsSharedGvisorFork(t *testing.T) {
	requireReviewedSibling(t, "gvisor.dev/gvisor", "gvisor", "urnetwork/gvisor", "")
	snDirectory := filepath.Join(serverDirectory(t), "..", "sn")
	module := resolvedSourceModuleIn(t, snDirectory, "gvisor.dev/gvisor")
	if module.Path != "gvisor.dev/gvisor" || module.Replace == nil || module.Replace.Path != "../gvisor" || module.Replace.Version != "" {
		t.Fatalf("SN's fixture generator resolved a different gVisor source: %+v replacement=%+v", module, module.Replace)
	}
	// go resolves ../gvisor from where a symlinked sn really stands, which must
	// be the checkout reviewed above
	reviewedDirectory, err := filepath.EvalSymlinks(filepath.Join(serverDirectory(t), "..", "gvisor"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := filepath.EvalSymlinks(module.Replace.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if directory != reviewedDirectory {
		t.Fatalf("SN's fixture generator resolved gVisor in %s, not the reviewed %s", directory, reviewedDirectory)
	}
}

// The one Go a locked sibling may declare below the release, held back by name.
// The Windows release image builds the cgo SDK with its pinned Go 1.27.4 until
// the build repo reprovisions it (build 8062d9b moved only the release host and
// F-Droid to Go 1.27.5). The SDK's module closure is sdk, connect, glog,
// quic-go, goidenticons and gvisor, and a dependency that declares go 1.27.5
// stops that build. sn requires server, so it moves to the release Go with
// server. Once the image moves, move the other siblings and delete this
// hold-back.
const releaseSourceGraphHeldBackGo = "1.27.4"

// A compiler-only lock bump must not leave the selected first-party modules on
// older Go declarations, except the named hold-back. Inspect the locked
// commits, not the sibling HEADs: otherwise newer working checkouts could hide
// a stale source lock.
func TestReleaseSourceGraphLockedModulesUseReleaseGoToolchain(t *testing.T) {
	server := serverDirectory(t)
	lock := readSourceLock(t)
	moduleGoVersion := func(t *testing.T, name string, raw []byte) string {
		t.Helper()
		module, err := modfile.Parse(name, raw, nil)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if module.Go == nil || module.Go.Version == "" {
			t.Fatalf("%s has no Go declaration", name)
		}
		return module.Go.Version
	}
	raw, err := os.ReadFile(filepath.Join(server, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	want := moduleGoVersion(t, "server/go.mod", raw)
	if lock.Go != want {
		t.Fatalf("source lock Go = %q, server go.mod requires %q", lock.Go, want)
	}
	// a hold-back at or above the release would admit a sibling the release
	// can't build, or one that is no longer held back
	if version.Compare("go"+releaseSourceGraphHeldBackGo, "go"+want) >= 0 {
		t.Fatalf("held-back Go%s is not older than the release Go%s; delete the hold-back", releaseSourceGraphHeldBackGo, want)
	}
	for _, sibling := range lock.Siblings {
		t.Run(sibling.Path, func(t *testing.T) {
			revision := reviewedRevision(t, sibling.Path, sibling.Repository)
			command := exec.CommandContext(t.Context(), "git", "show", revision+":go.mod")
			command.Dir = filepath.Join(server, "..", sibling.Path)
			command.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
			raw, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("read locked %s go.mod at %s without fetching: %v\n%s", sibling.Path, revision, err, raw)
			}
			if got := moduleGoVersion(t, sibling.Path+"@"+revision+"/go.mod", raw); got != want && got != releaseSourceGraphHeldBackGo {
				t.Fatalf("locked %s at %s declares Go%s; release source graph requires Go%s, or the held-back Go%s", sibling.Path, revision, got, want, releaseSourceGraphHeldBackGo)
			}
		})
	}
}
