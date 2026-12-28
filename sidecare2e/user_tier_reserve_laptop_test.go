//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The laptop of the storage reserve's cases: stock git and ur at a terminal, on the person's own device.

package sidecare2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

// Stock git with the paired ur beside it.
type tierReserveGit struct {
	binary string
	binDir string
}

// Skips the case without the paired ur and stock git.
func requireTierReserveGit(t *testing.T) *tierReserveGit {
	t.Helper()
	urBinary := os.Getenv("UR_S5_NATIVE_BINARY")
	if urBinary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired ur binary for git-remote-ur, git-hook and the terminal")
	}
	if !filepath.IsAbs(urBinary) {
		t.Fatal("UR_S5_NATIVE_BINARY must be an absolute path")
	}
	binary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	git := &tierReserveGit{binary: binary, binDir: t.TempDir()}
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(urBinary, filepath.Join(git.binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return git
}

// A person's laptop: a clone she pushes from, and ur at her terminal, on the daemon of her own device.
type tierReserveLaptop struct {
	*userStoreGitDevice
	ur  string
	url string
}

// Clones the repo on the person's device, with ur at a terminal there.
func newTierReserveLaptop(ctx context.Context, t testing.TB, device *sidecart3.T3Device, git *tierReserveGit, repoId sidecar.Id) *tierReserveLaptop {
	t.Helper()
	laptop := &tierReserveLaptop{userStoreGitDevice: newUserStoreGitDevice(ctx, t, device, git.binary, git.binDir), ur: filepath.Join(git.binDir, "ur")}
	laptop.environment = append(laptop.environment, "HOME="+filepath.Dir(laptop.cloneDir), "TERM=dumb")
	for _, method := range slices.Concat(
		sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{
			Personal: func(ctx context.Context, call *sidecar.DaemonCall) bool {
				return !call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
			},
		}),
		sidecar.DaemonStorageMethods(laptop.daemon),
		sidecar.DaemonStorageMigrateMethods(laptop.daemon),
	) {
		if err := laptop.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	laptop.url = "ur://" + laptop.label + "/id:" + repoId.String()
	laptop.run("clone", "--quiet", laptop.url, laptop.cloneDir)
	laptop.mount(repoId, "Dana")
	return laptop
}

// Commits one file and pushes it, answering what git printed.
func (self *tierReserveLaptop) push(path string, body []byte) (string, error) {
	self.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(self.cloneDir, path)), 0o700); err != nil {
		self.t.Fatal(err)
	}
	self.commit(path, string(body), "Add a file")
	return self.pushAgain()
}

// Pushes the clone's commit, and answers what Git printed.
func (self *tierReserveLaptop) pushAgain() (string, error) {
	output, err := self.command("-C", self.cloneDir, "push", "origin", "HEAD:refs/heads/main").CombinedOutput()
	return string(output), err
}

// Clones the store's repo afresh beside the laptop's own, holds files to what that clone has, and answers its head.
func (self *tierReserveWorld) download(device string, laptop *tierReserveLaptop, name string, files map[string][]byte) string {
	self.t.Helper()
	dir := filepath.Join(filepath.Dir(laptop.cloneDir), name)
	laptop.run("clone", "--quiet", laptop.url, dir)
	for path, want := range files {
		body, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			self.t.Fatalf("a downloaded repo lacks a stored file: %v", err)
		}
		self.opened(device, path, body, want)
	}
	return laptop.run("-C", dir, "rev-parse", "HEAD")
}

// Runs ur at her terminal, with no question to answer.
func (self *tierReserveLaptop) terminal(args ...string) string {
	self.t.Helper()
	command := exec.CommandContext(self.ctx, self.ur, args...)
	command.Env = self.environment
	command.WaitDelay = 5 * time.Second
	output, err := caseTyped(command).CombinedOutput()
	casePrinted(command, string(output))
	if err != nil {
		self.t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// Counts the segments and pushes for one repo that reach EVS from here on: a device also writes in the background. first,
// where set, holds the first one until it answers.
func (self *tierReserveWorld) countWrites(repoId sidecar.Id, first func()) *atomic.Int64 {
	self.t.Helper()
	repoPath := "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/"
	block := self.Block(WorldBlockEvs)
	lb := &worldLb{block: block}
	api := self.T3().Api()
	writes := &atomic.Int64{}
	if err := api.ServeService(block.service, nil); err != nil {
		self.t.Fatal(err)
	}
	if err := api.ServeService(block.service, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action, ok := strings.CutPrefix(r.URL.Path, repoPath)
		if ok && ((r.Method == http.MethodPut && strings.HasPrefix(action, "segments/")) || (r.Method == http.MethodPost && action == "push")) {
			if writes.Add(1) == 1 && first != nil {
				first()
			}
		}
		lb.ServeHTTP(w, r)
	})); err != nil {
		self.t.Fatal(err)
	}
	return writes
}

// Collects what one event kind of a device's says, from here on.
func watchTierReserveEvents(t testing.TB, device *sidecar.Sidecar, kind sidecar.SidecarEventKind) <-chan string {
	t.Helper()
	outcomes := make(chan string, 64)
	t.Cleanup(device.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == kind {
			select {
			case outcomes <- event.Outcome:
			default:
			}
		}
	}))
	return outcomes
}

// The next outcome, which events carry behind the act that raised them.
func awaitTierReserveEvent(ctx context.Context, t testing.TB, what string, outcomes <-chan string) string {
	t.Helper()
	select {
	case outcome := <-outcomes:
		return outcome
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
		return ""
	}
}
