//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The gits of a case's devices: STORE-1 gives the laptop the oldest stock git the design serves, 2.34 (DESIGN.md 22.9),
// and the desktop the current one.

package sidecare2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Names the folder that container/older-git.sh makes of a distribution's git package. Without it the laptop has the
// worker's own git, as every other device has.
const userStoreOlderGitEnv = "UR_E2E_OLDER_GIT"

// The laptop's git, by its absolute path: the older one that the run was handed, else gitBinary, the worker's own, which
// the other devices have. The log says which git each device has.
func userStoreLaptopGit(t testing.TB, gitBinary string) string {
	t.Helper()
	// not t.TempDir: a case asks before its close is set up, and what the test itself removes would then still be there
	// when the close looks for leftovers
	dir, err := os.MkdirTemp("", "laptop-git-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	open := func(binary string) *sidecar.EvsGitRunner {
		runner, err := sidecar.NewEvsGitRunner(t.Context(), binary, dir, sidecar.DefaultEvsSettings(), nil)
		if err != nil {
			t.Fatalf("the local tier does not take the git at %s: %v", binary, err)
		}
		return runner
	}
	ask := func(runner *sidecar.EvsGitRunner, argument string) string {
		answer, err := runner.Run(t.Context(), "", argument)
		if err != nil {
			t.Fatalf("git %s: %v", argument, err)
		}
		return strings.TrimSpace(string(answer))
	}
	current := open(gitBinary)
	folder := os.Getenv(userStoreOlderGitEnv)
	if folder == "" {
		t.Logf("the laptop and the other devices have %s: %s names no older one", ask(current, "--version"), userStoreOlderGitEnv)
		return gitBinary
	}
	laptopGit := filepath.Join(folder, "bin", "git")
	older := open(laptopGit)
	olderVersion, currentVersion := older.Version(), current.Version()
	if slices.Compare(olderVersion[:], currentVersion[:]) >= 0 {
		t.Fatalf("%s names %s, which is not older than the worker's %s", userStoreOlderGitEnv, ask(older, "--version"), ask(current, "--version"))
	}
	// one that ran the worker's own commands would be neither of the two
	if commands := ask(older, "--exec-path"); commands != filepath.Join(folder, "git-core") {
		t.Fatalf("the git of %s takes its commands from %s", folder, commands)
	}
	t.Logf("the laptop has %s and the other devices have %s", ask(older, "--version"), ask(current, "--version"))
	return laptopGit
}

// The PATH of a device whose git is gitBinary: the worker's, behind that git's folder where the worker's PATH finds another.
func userStoreGitPath(gitBinary string) string {
	path := os.Getenv("PATH")
	if found, err := exec.LookPath("git"); err == nil && found == gitBinary {
		return path
	}
	return filepath.Dir(gitBinary) + string(os.PathListSeparator) + path
}
