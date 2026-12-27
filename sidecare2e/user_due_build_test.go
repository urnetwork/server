//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// build1, the enclave of DUE-5. nspawn can't start the agents' container here,
// so the Harness's stand-in for it runs every command as a real process, on a
// repository with git and tests of its own.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The enclave's repository. The image has no Go toolchain, so its tests are Python's, run by its make test.
const (
	dueBuildLogin    = "auth/login.py"
	dueBuildBroken   = "def login(password, want):\n    return password != want\n"
	dueBuildFixed    = "def login(password, want):\n    return password == want\n"
	dueBuildTestPath = "tests/test_login.py"
	dueBuildTest     = "import unittest\n\nfrom auth.login import login\n\n\nclass TestLogin(unittest.TestCase):\n    def test_right_password(self):\n        self.assertTrue(login(\"synthetic\", \"synthetic\"))\n"
	dueBuildMake     = "test:\n\tpython3 -B -m unittest discover -s tests -v\n"
	dueBuildEmpty    = "tests/test_empty.py"
	dueBuildNoEmpty  = "import unittest\n\nfrom auth.login import login\n\n\nclass TestEmpty(unittest.TestCase):\n    def test_empty_password(self):\n        self.assertFalse(login(\"\", \"synthetic\"))\n"
	// a refactor that turns the answer around again
	dueBuildRefactor = "def same(left, right):\n    return left == right\n\n\ndef login(password, want):\n    return not same(password, want)\n"
	// a refactor that changes no answer
	dueBuildNamed = "def login(given, want):\n    return given == want\n"
	dueBuildDocs  = "docs/login.md"
	// a change whose second line no test reaches
	dueBuildGuard = "def login(given, want):\n    if not given:\n        return False\n    return given == want\n"
	// the repository's tests under a runner that reports the lines it ran, which make does not
	dueBuildUnittest = "python3 -m unittest discover -s tests"
)

// The agents' container, with the repository in its /workspace.
type dueContainer struct {
	*sidecar.HarnessProcessContainerForTest
}

// Makes the repository and enrolls build1, whose Harness serves the enclave's profile over it.
func addDueBuild(ctx context.Context, t testing.TB, network *WorldNetwork, adjust func(*sidecar.SidecarSettings)) (*sidecart3.T3Device, *dueContainer) {
	t.Helper()
	container := &dueContainer{HarnessProcessContainerForTest: sidecar.NewHarnessProcessContainerForTest(t, t.TempDir())}
	for name, text := range map[string]string{".gitignore": "__pycache__/\n", "Makefile": dueBuildMake, "auth/__init__.py": "", dueBuildLogin: dueBuildBroken, dueBuildTestPath: dueBuildTest} {
		file := filepath.Join(container.Workspace(), name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	container.git(ctx, t, "init", "-q", "-b", "main")
	container.git(ctx, t, "add", "--all")
	container.git(ctx, t, "commit", "-q", "-m", "Sign people in")
	devices, err := network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: "build1", Settings: func(_ string, core *sidecar.SidecarSettings) {
		adjust(core)
		if core.Harness == nil {
			core.Harness = sidecar.DefaultHarnessSettings()
		}
		container.Serve(t, core.Harness)
	}})
	if err != nil {
		t.Fatalf("enroll build1: %v", err)
	}
	if err := network.Admit(ctx, devices); err != nil {
		t.Fatalf("admit build1: %v", err)
	}
	network.Clients = append(network.Clients, devices...)
	return devices[0], container
}

// What git prints for args in the enclave's repository.
func (self *dueContainer) git(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	return dueIn(ctx, t, self.Workspace(), "git", append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@sidecar.example"}, args...)...)
}

// What a command prints in directory, which it must end well.
func dueIn(ctx context.Context, t testing.TB, directory, name string, args ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, output)
	}
	return strings.TrimSuffix(string(output), "\n")
}

// A scripted shell command that writes a whole file under the agent's working directory.
func dueShellWrite(name, text string) string {
	return "mkdir -p \"$(dirname " + name + ")\"\ncat > " + name + " <<'END'\n" + text + "END\n"
}

// Fails unless the commit holds exactly these files, besides the ones the repository began with.
func (self *dueContainer) wantTree(ctx context.Context, t testing.TB, commit string, files map[string]string) {
	t.Helper()
	want := map[string]string{".gitignore": "__pycache__/\n", "Makefile": dueBuildMake, "auth/__init__.py": "", dueBuildTestPath: dueBuildTest}
	for name, text := range files {
		want[name] = text
	}
	names := strings.Split(self.git(ctx, t, "ls-tree", "-r", "--name-only", commit), "\n")
	if len(names) != len(want) {
		t.Fatalf("%s holds %q, want %d files", commit, names, len(want))
	}
	for name, text := range want {
		if held := self.git(ctx, t, "show", commit+":"+name); held != strings.TrimSuffix(text, "\n") {
			t.Fatalf("%s in %s reads %q, want %q", name, commit, held, text)
		}
	}
}
