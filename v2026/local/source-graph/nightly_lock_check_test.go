// nightly-lock-check.sh, which hand and hotfix build kits run first, refuses a
// lock that pins a sibling older than the head the running nightly built. On
// 2026-12-18 the lock still pinned connect, sdk, warp and sn commits older
// than the running nightly's, so a hotfix that took its siblings from the lock
// would have rolled the nightly's sn back.
package sourcegraph

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The 2026-12-18 drift in miniature: the nightly built connect past the
// lock's commit. Only a lock at or past the head the nightly built passes.
func TestReleaseSourceGraphNightlyLockCheckRefusesALockBehindTheNightly(t *testing.T) {
	root := t.TempDir()
	connect := filepath.Join(root, "connect")
	writeFixtureTree(t, connect, map[string]string{"go.mod": "module example.com/connect\n\ngo 1.24\n"})
	older := commitFixtureTree(t, connect, "The commit the lock pins")
	writeFixtureTree(t, connect, map[string]string{"protocol/transfer.go": "package protocol\n"})
	released := commitFixtureTree(t, connect, "The head the nightly built")
	// two stacked version commits, the tag on the second
	versionFixtureRelease(t, connect, released, "2026.12.17-1000", 2)
	writeFixtureTree(t, connect, map[string]string{"README.md": "connect\n"})
	later := commitFixtureTree(t, connect, "A later change")
	versionFixtureRelease(t, connect, later, "2026.12.18-2000", 1)

	sdk := filepath.Join(root, "sdk")
	writeFixtureTree(t, sdk, map[string]string{"go.mod": "module example.com/sdk\n"})
	sdkHead := commitFixtureTree(t, sdk, "An sdk without the nightly's tag")
	gvisor := filepath.Join(root, "gvisor")
	writeFixtureTree(t, gvisor, map[string]string{"go.mod": "module gvisor.dev/gvisor\n"})
	gvisorHead := commitFixtureTree(t, gvisor, "gVisor's go branch, which the builder does not tag")

	// the script's exit status and output for a lock of path/ref pairs
	check := func(tag string, siblings ...string) (int, string) {
		t.Helper()
		lock := "go: 1.24\nsiblings:\n"
		for i := 0; i < len(siblings); i += 2 {
			lock += fmt.Sprintf("  - repository: urnetwork/%s\n    path: %s\n    ref: %s\n", siblings[i], siblings[i], siblings[i+1])
		}
		lockFile := filepath.Join(t.TempDir(), "lock.yml")
		if err := os.WriteFile(lockFile, []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(t.Context(), "bash", filepath.Join(serverDirectory(t), "local", "source-graph", "nightly-lock-check.sh"), tag, lockFile, root)
		command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		output, err := command.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("run nightly-lock-check.sh: %v\n%s", err, output)
		}
		return command.ProcessState.ExitCode(), string(output)
	}

	status, output := check("v2026.12.17-1000", "connect", older)
	if status != 1 {
		t.Errorf("a lock behind the connect head the nightly built exited %d:\n%s", status, output)
	}
	for _, want := range []string{"connect " + older[:10], "lacks " + released[:10], "v2026.12.17-1000", "bump local/source-graph/lock.yml"} {
		if !strings.Contains(output, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, output)
		}
	}
	status, output = check("v2026.12.18-2000", "connect", released)
	if status != 1 || !strings.Contains(output, "lacks "+later[:10]) {
		t.Errorf("a lock behind the newer nightly's connect head exited %d:\n%s", status, output)
	}

	for _, revision := range []string{released, later} {
		if status, output := check("v2026.12.17-1000", "connect", revision, "gvisor", gvisorHead); status != 0 {
			t.Errorf("a lock that pins connect at %.10s exited %d:\n%s", revision, status, output)
		}
	}

	status, output = check("v2026.12.17-1000", "connect", released, "sdk", sdkHead)
	if status != 2 || !strings.Contains(output, "does not hold the builder's tag v2026.12.17-1000") {
		t.Errorf("a sibling without the nightly's tag exited %d:\n%s", status, output)
	}
	status, output = check("v2026.12.17-1000", "connect", strings.Repeat("0", 40))
	if status != 2 || !strings.Contains(output, "does not hold the locked connect commit") {
		t.Errorf("a lock pinning a commit connect does not hold exited %d:\n%s", status, output)
	}
	status, output = check("2026.12.17-1000", "connect", released)
	if status != 2 || !strings.Contains(output, "not a builder release tag") {
		t.Errorf("a version that is not a tag exited %d:\n%s", status, output)
	}
}

// Runs git in repository with commitFixtureTree's fixed identity and date.
func fixtureGit(t *testing.T, repository string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", arguments...)
	command.Dir = repository
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_AUTHOR_DATE=2026-12-18T19:00:00Z",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid", "GIT_COMMITTER_DATE=2026-12-18T19:00:00Z")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// The builder's release of head: count version commits on it, off the
// current branch, the last tagged v<version>.
func versionFixtureRelease(t *testing.T, repository, head, version string, count int) {
	t.Helper()
	branch := fixtureGit(t, repository, "rev-parse", "--abbrev-ref", "HEAD")
	fixtureGit(t, repository, "checkout", "--quiet", "--detach", head)
	for i := range count {
		writeFixtureTree(t, repository, map[string]string{"VERSION": fmt.Sprintf("%s %d\n", version, i)})
		fixtureGit(t, repository, "add", "--all")
		fixtureGit(t, repository, "commit", "--quiet", "--message", version)
	}
	fixtureGit(t, repository, "tag", "--annotate", "--message", "v"+version, "v"+version)
	fixtureGit(t, repository, "checkout", "--quiet", branch)
}
