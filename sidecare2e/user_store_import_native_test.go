//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-3: a stock ur imports a repository over a connection that drops.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	// The repository's size, a tenth of the case's commits, and two large files past what a laptop may hold in memory in
	// place of its 6 GB: the container's disk is 3 GB, and each byte is on it four times.
	userStore3CommitCount    = 4000
	userStore3LargeByteCount = 128 * 1024 * 1024
	// the pushes the import is cut into, and the plain file each one brings beside its commits
	userStore3PushCount      = 5
	userStore3PhotoByteCount = 1024 * 1024
	// How much more a daemon may keep in memory while large files pass through it: a quarter of one file, so a daemon
	// that held one, or its sealed segments, is past it.
	userStore3GrowthByteCount = userStore3LargeByteCount / 4
	userStore3Large           = "large-%d.raw"
	userStore3Notes           = "notes.txt"
)

// STORE-3's import on a stock `ur` over a connection that drops, beside TestE2eUserStore3's import at the storage limit:
// the network drops while a large file, the history and the answers of each are on their way, the person stops the
// import once and the laptop loses its power once, and what the store has taken is not sent to it again.
func TestE2eUserStore3Drops(t *testing.T) {
	run := newUserVariantRun(t, "STORE-3", userVariantHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	laptopGit := userStoreLaptopGit(t, git)
	closing := newCaseClose(t, "STORE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(run.Variant)
		settings.CollectorTraced = []string{userVariantLaptop, userStore1Desktop}
		settings.Phone, settings.Laptop = true, true
		settings.GitBinaries = map[string]string{userVariantLaptop: laptopGit}
		settings.TerminalTimeout = 5 * time.Minute
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		laptop := world.Laptop
		journey := &userStore3Drops{userStore1Journey: &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary),
			author: "Dana", fileName: userStore3Notes}}
		journey.desktop = world.AddNative(ctx, t, userStore1Desktop)
		journey.repoId, err = sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", "Imported archive", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, journey.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		laptop.AwaitConfig(ctx, t, world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: journey.repoId.Bytes(), SidecarId: laptop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}))
		journey.makeSource(ctx, t)
		journey.awaitRepo(ctx, t, laptop)
		checkout := journey.gitIn(laptop, t.TempDir())
		checkout.run(ctx, t, "init", "--quiet", "--object-format=sha1", "--initial-branch=main")
		if output, err := laptop.run(ctx, "mount", "add", checkout.dir, "--repo="+journey.repoId.String()); err != nil {
			t.Fatalf("ur mount add on the laptop: %v\n%s", err, output)
		}

		journey.stopWhileUploading(ctx, t)
		journey.losePowerWhilePushing(ctx, t)
		journey.finishImport(ctx, t)
		journey.checkNothingSentAgain(t)
		clone := journey.readOnDesktop(ctx, t)
		log := journey.exportOnDesktop(ctx, t, clone)
		journey.settle(ctx, t)
		if journey.outage != nil {
			run.AddFaults(journey.outage.Stop())
		}
		journey.arrangeImportClose(ctx, t, closing, log)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The import and what has passed of it.
type userStore3Drops struct {
	*userStore1Journey
	// the repository of before, and its commits, oldest first
	source  *userStartReturnGit
	commits []string
	// the large files' SHA-256
	large []string
	// the import's id, as `ur evs status` names it
	importId string
	// how many segments one large file takes, as the first one's upload showed
	largeSegments int
	// how often the laptop's network went while it sent
	cuts int
	// evs away for a moment, nil without chaos
	outage *userVariantFaultRun
}

// What the laptop sent to its repo and the store took, from a call on.
type userStore3Sent struct {
	segments []string
	// the segments before the first accepted push
	firstSegments int
	pushes        int
}

// Where evs serves the repo.
func (self *userStore3Drops) repoPath() string {
	return "/evs/v1/repos/" + sidecar.EvsKeyId(sidecar.Id(self.repoId.Bytes()))
}

// The laptop's calls for the repo.
func (self *userStore3Drops) calls() []userVariantCall {
	return self.world.Ingress.Calls(self.world.Laptop.Name, "evs", self.repoPath())
}

// What the laptop sent and the store took from the call at from on.
func (self *userStore3Drops) sentSince(from int) *userStore3Sent {
	sent := &userStore3Sent{}
	for _, call := range self.calls()[from:] {
		if call.Status != http.StatusOK {
			continue
		}
		switch {
		case call.Method == http.MethodPut && strings.HasPrefix(call.Path, self.repoPath()+"/segments/"):
			if !slices.Contains(sent.segments, call.Path) {
				sent.segments = append(sent.segments, call.Path)
			}
			if sent.pushes == 0 {
				sent.firstSegments = len(sent.segments)
			}
		case call.Method == http.MethodPost && call.Path == self.repoPath()+"/push":
			sent.pushes += 1
		}
	}
	return sent
}

// Two large files with stock Git LFS, then thousands of small commits by three people over some years.
func (self *userStore3Drops) makeSource(ctx context.Context, t testing.TB) {
	t.Helper()
	self.source = self.gitIn(self.world.Laptop, filepath.Join(t.TempDir(), "archive"))
	if err := os.Mkdir(self.source.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// seeded, so a run repeats byte for byte, and no compression shrinks what it fills
	random := rand.NewChaCha8([32]byte{3, byte(self.run.Seed)})
	for _, arguments := range [][]string{
		{"init", "--quiet", "--object-format=sha1", "--initial-branch=main"}, {"lfs", "install", "--local"}, {"lfs", "track", "*.raw"},
		{"config", "user.name", "Morgan Archive"}, {"config", "user.email", "morgan@authors.example"},
	} {
		self.source.run(ctx, t, arguments...)
	}
	for index := range 2 {
		path := filepath.Join(self.source.dir, fmt.Sprintf(userStore3Large, index))
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.CopyN(file, random, userStore3LargeByteCount)
		if closeErr := file.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		digest, _ := userStoreImportDigest(t, path)
		self.large = append(self.large, digest)
	}
	self.source.run(ctx, t, "add", "--", ".")
	self.source.run(ctx, t, "commit", "--quiet", "-m", "Add the large files")
	for index := range self.large {
		// Git LFS keeps its own copy, which the import reads
		if err := os.Remove(filepath.Join(self.source.dir, fmt.Sprintf(userStore3Large, index))); err != nil {
			t.Fatal(err)
		}
	}

	history := &bytes.Buffer{}
	const step = userStore3CommitCount / userStore3PushCount
	for index := 1; index < userStore3CommitCount; index += 1 {
		author := []string{"Morgan Archive <morgan@authors.example>", "Sam Archive <sam@authors.example>", "Kim Archive <kim@authors.example>"}[index%3]
		at := 1_600_000_000 + index*3600
		message := userStoreImportNote(index)
		fmt.Fprintf(history, "commit refs/heads/main\nauthor %s %d +0100\ncommitter %s %d +0100\ndata %d\n%s", author, at, author, at+60, len(message), message)
		if index == 1 {
			history.WriteString("from refs/heads/main^0\n")
		}
		line := fmt.Sprintf("%x%x\n", random.Uint64(), random.Uint64())
		fmt.Fprintf(history, "M 100644 inline days/%02d.txt\ndata %d\n%s", index%64, len(line), line)
		if (index+1)%step == 0 {
			// the last commit of each push
			photo := make([]byte, userStore3PhotoByteCount)
			if _, err := random.Read(photo); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(history, "M 100644 inline %s\ndata %d\n%sM 100644 inline photo-%d.bin\ndata %d\n", userStore3Notes, len(message), message, index/step, len(photo))
			history.Write(photo)
		}
		history.WriteString("\n")
	}
	command := exec.CommandContext(ctx, self.git, "fast-import", "--quiet")
	command.Dir, command.Env, command.Stdin = self.source.dir, self.source.env, history
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git fast-import: %v\n%s", err, output)
	}
	self.commits = strings.Fields(self.source.run(ctx, t, "rev-list", "--reverse", "refs/heads/main"))
	if len(self.commits) != userStore3CommitCount {
		t.Fatalf("the source has %d commits", len(self.commits))
	}
}

// The commits each push but the last ends at.
func (self *userStore3Drops) cutsOfHistory() []string {
	commits := []string{}
	for push := 1; push < userStore3PushCount; push += 1 {
		commits = append(commits, self.commits[push*userStore3CommitCount/userStore3PushCount-1])
	}
	return commits
}

// `ur evs import`, the same command each time.
func (self *userStore3Drops) startImport(ctx context.Context, t testing.TB) *userVariantTerminal {
	t.Helper()
	arguments := []string{"evs", "import", self.repoId.String(), self.source.dir, "refs/heads/main"}
	for _, commit := range self.cutsOfHistory() {
		arguments = append(arguments, "--cut="+commit)
	}
	return self.world.Laptop.Terminal(ctx, t, arguments...)
}

// Waits until the laptop has lost its network with importing under way.
func (self *userStore3Drops) awaitCut(ctx context.Context, t testing.TB, importing *userVariantTerminal, cut <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-cut:
		self.cuts += 1
	case <-importing.done:
		t.Fatalf("the import ended before %s with %q: %v\n%s", what, strings.TrimSpace(importing.screen()), importing.waitErr, importing.native.recentLogs())
	case <-ctx.Done():
		t.Fatalf("the import never came to %s: %v\n%s", what, ctx.Err(), self.world.recentCalls(self.world.Laptop.Name))
	}
}

// The network goes in the middle of the second large file and the person presses Ctrl-C. The first file is in the store,
// and the daemon never held a large file in memory.
func (self *userStore3Drops) stopWhileUploading(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop, ingress := self.world.Laptop, self.world.Ingress
	before := startUserStore3Memory(t, laptop)
	cut := ingress.CutAfter(laptop.Name, userStore3LargeByteCount+userStore3LargeByteCount*3/8)
	importing := self.startImport(ctx, t)
	self.awaitCut(ctx, t, importing, cut, "the second large file")
	before.check(t, "it sent a large file and a part of another", userStore3GrowthByteCount)
	if _, err := importing.file.WriteString("\x03"); err != nil {
		t.Fatalf("press Ctrl-C: %v", err)
	}
	if words, err := importing.End(); err == nil {
		t.Errorf("an import the person stopped ends well: %q", words)
	}
	ingress.SetOffline(laptop.Name, false)
	sent := self.sentSince(0)
	self.largeSegments = sent.firstSegments
	if sent.pushes != 1 || sent.firstSegments == 0 {
		t.Fatalf("the first large file took %d segments, and %d pushes were taken", sent.firstSegments, sent.pushes)
	}
	t.Logf("STORE-3 a file of %d bytes went in %d segments, and the import was stopped with %d of the next one's sent",
		userStore3LargeByteCount, self.largeSegments, len(sent.segments)-sent.firstSegments)
}

// The same command again, typed as soon as the stopped one gave the terminal back, sends the second large file alone, over a
// network that goes and comes back by itself and loses the answers of two uploads and two pushes. Then the laptop loses its
// power in the middle of the history.
func (self *userStore3Drops) losePowerWhilePushing(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop, ingress := self.world.Laptop, self.world.Ingress
	from := len(self.calls())
	lost := []*userVariantFaultRun{
		ingress.AddFault(userVariantFault{Device: laptop.Name, Service: "evs", Method: http.MethodPut, PathPrefix: self.repoPath() + "/segments/", Count: 2}),
		ingress.AddFault(userVariantFault{Device: laptop.Name, Service: "evs", Method: http.MethodPost, PathPrefix: self.repoPath() + "/push", Count: 2}),
	}
	self.disturb(0)
	cut := ingress.CutAfter(laptop.Name, userStore3LargeByteCount*3/8)
	importing := self.startImport(ctx, t)
	self.awaitCut(ctx, t, importing, cut, "a drop in the second large file")
	ingress.SetOffline(laptop.Name, false)
	// one push says the first file is still used, the next one brings the second
	interval := time.NewTicker(20 * time.Millisecond)
	defer interval.Stop()
	for self.sentSince(from).pushes < 2 {
		select {
		case <-interval.C:
		case <-importing.done:
			t.Fatalf("the import ended before the history with %q: %v\n%s", strings.TrimSpace(importing.screen()), importing.waitErr, laptop.recentLogs())
		case <-ctx.Done():
			t.Fatalf("the second large file did not arrive: %v\n%s", ctx.Err(), self.world.recentCalls(laptop.Name))
		}
	}
	cut = ingress.CutAfter(laptop.Name, 3*userStore3PhotoByteCount)
	self.awaitCut(ctx, t, importing, cut, "a loss of power in the history")
	if err := laptop.process.Kill(); err != nil {
		t.Fatalf("kill the laptop's daemon: %v", err)
	}
	<-laptop.done
	if words, err := importing.End(); err == nil {
		t.Errorf("an import whose daemon died ends well: %q", words)
	}
	for _, fault := range lost {
		if acted := fault.Stop(); acted != 2 {
			t.Errorf("a fault on the laptop's calls lost %d answers", acted)
		}
	}
	if sent := self.sentSince(from); 2*self.largeSegments <= len(sent.segments) {
		t.Errorf("the second run sent %d segments, as if the first large file were not in the store", len(sent.segments))
	}
	laptop.EndSpawned(ctx, t)
	ingress.SetOffline(laptop.Name, false)
	laptop.Start(ctx, t)
}

var (
	userStore3Open     = regexp.MustCompile(`unfinished import (\S+) into main, at ([0-9a-f]{40})`)
	userStore3Finished = regexp.MustCompile(`import (\S+): ([0-9]+) push\(es\), the target at ([0-9a-f]{40})`)
)

// `ur evs status` names the import and the commit it reached, and the same command brings the rest, whatever answers are
// lost on the way.
func (self *userStore3Drops) finishImport(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop, ingress := self.world.Laptop, self.world.Ingress
	from, unfinished := len(self.calls()), []string(nil)
	userRecoveryWait(ctx, t, "the import's record on the laptop", func() (bool, error) {
		output, err := laptop.run(ctx, "evs", "status", self.repoId.String())
		unfinished = userStore3Open.FindStringSubmatch(output)
		return unfinished != nil, fmt.Errorf("%w: %s", err, output)
	})
	self.importId = unfinished[1]
	reached := slices.Index(self.cutsOfHistory(), unfinished[2])
	if reached < 0 {
		t.Fatalf("the import stands at %s, which ends no push of it", unfinished[2])
	}
	lost := []*userVariantFaultRun{
		ingress.AddFault(userVariantFault{Device: laptop.Name, Service: "evs", Method: http.MethodPost, PathPrefix: self.repoPath() + "/push", Count: 1}),
		ingress.AddFault(userVariantFault{Device: laptop.Name, Service: "evs", Method: http.MethodGet, PathPrefix: self.repoPath(), Count: 1}),
	}
	self.disturb(1)
	words := self.startImport(ctx, t).Finish()
	for index, fault := range lost {
		if acted := fault.Stop(); acted != 1 {
			t.Errorf("fault %d on the laptop's calls lost %d answers", index, acted)
		}
	}
	finished := userStore3Finished.FindStringSubmatch(words)
	if finished == nil || finished[1] != self.importId || finished[3] != self.commits[len(self.commits)-1] {
		t.Fatalf("the same import did not end at the source's tip: %q", words)
	}
	// the push the power went in may have landed unseen, and then it is not made again
	left := userStore3PushCount - reached - 1
	if pushes, _ := strconv.Atoi(finished[2]); pushes < left-1 || left < pushes {
		t.Errorf("%d pushes were left, and the import made %s", left, finished[2])
	}
	if sent := self.sentSince(from); self.largeSegments <= len(sent.segments) {
		t.Errorf("the last run sent %d segments, as if a large file were not in the store", len(sent.segments))
	}
	if output, err := laptop.run(ctx, "evs", "status", self.repoId.String()); err != nil || strings.Contains(output, "unfinished import") {
		t.Errorf("the finished import left something open: %v\n%s", err, output)
	}
	t.Logf("STORE-3 the import of %d commits resumed after %d of its %d pushes", len(self.commits), reached+1, userStore3PushCount)
}

// A segment whose answer reached the laptop is not sent again, over every run and drop. An answer on its way as the
// network went may not have reached it: at most one for each upload at once.
func (self *userStore3Drops) checkNothingSentAgain(t testing.TB) {
	t.Helper()
	taken, again := map[string]bool{}, 0
	for _, call := range self.calls() {
		if call.Method != http.MethodPut || !strings.HasPrefix(call.Path, self.repoPath()+"/segments/") {
			continue
		}
		if taken[call.Path] {
			again += 1
		}
		if call.Status == http.StatusOK {
			taken[call.Path] = true
		}
	}
	if most := self.cuts * sidecar.DefaultEvsSettings().UploadConcurrency; most < again {
		t.Errorf("%d of %d segments were sent again after the store took them, past the %d that %d drops may have caught", again, len(taken), most, self.cuts)
	}
	t.Logf("STORE-3 %d segments, %d sent again", len(taken), again)
}

// With chaos, evs itself is away for a moment too, in the run the seed picks.
func (self *userStore3Drops) disturb(at uint64) {
	if self.run.Chaos && self.run.Seed%2 == at {
		self.outage = self.world.Ingress.AddFault(userVariantFault{Device: self.world.Laptop.Name, Service: "evs", Status: http.StatusServiceUnavailable, Count: 3})
	}
}

// Dana's desktop clones the repo and fetches one of the large files, each over a connection that drops, and the other
// large file stays where it is.
func (self *userStore3Drops) readOnDesktop(ctx context.Context, t testing.TB) *userStartReturnGit {
	t.Helper()
	desktop, ingress := self.desktop, self.world.Ingress
	before := startUserStore3Memory(t, desktop)
	lost := ingress.AddFault(userVariantFault{Device: desktop.Name, Service: "evs", PathPrefix: self.repoPath(), Count: 1})
	parent := t.TempDir()
	cloning := &userStore1Clone{journey: self.userStore1Journey, native: desktop, userStartReturnGit: self.gitIn(desktop, parent)}
	if output, err := cloning.try(ctx, "clone", "--quiet", "ur://"+self.world.NetworkId().String()+"/id:"+self.repoId.String(), "archive"); err != nil {
		t.Fatalf("the desktop's clone: %v\n%s\n%s", err, output, desktop.recentLogs())
	}
	if acted := lost.Stop(); acted != 1 {
		t.Errorf("the clone lost %d answers", acted)
	}
	clone := self.gitIn(desktop, filepath.Join(parent, "archive"))
	if head, tip := clone.run(ctx, t, "rev-parse", "HEAD"), self.commits[len(self.commits)-1]; head != tip {
		t.Fatalf("the desktop cloned %s, want %s", head, tip)
	}
	before.check(t, "it cloned the history", userStore3HistoryGrowthByteCount())
	clone.run(ctx, t, "lfs", "install", "--local")
	before = startUserStore3Memory(t, desktop)
	fetched, left := fmt.Sprintf(userStore3Large, 0), fmt.Sprintf(userStore3Large, 1)
	lost = ingress.AddFault(userVariantFault{Device: desktop.Name, Service: "evs", PathPrefix: self.repoPath(), Count: 2})
	clone.run(ctx, t, "lfs", "fetch", "--include="+fetched, "origin", "main")
	clone.run(ctx, t, "lfs", "checkout", fetched)
	if acted := lost.Stop(); acted != 2 {
		t.Errorf("the fetch of a large file lost %d answers", acted)
	}
	if digest, byteCount := userStoreImportDigest(t, filepath.Join(clone.dir, fetched)); digest != self.large[0] || byteCount != userStore3LargeByteCount {
		t.Errorf("the desktop's large file has %d bytes with the SHA-256 %s, want %s", byteCount, digest, self.large[0])
	}
	if pointer, err := os.ReadFile(filepath.Join(clone.dir, left)); err != nil || !strings.Contains(string(pointer), "oid sha256:"+self.large[1]) {
		t.Errorf("the file nobody fetched is not Git LFS's pointer: %d bytes, %v", len(pointer), err)
	}
	before.check(t, "it fetched a large file", userStore3GrowthByteCount)
	return clone
}

// `ur evs export` on the desktop writes plain git, which stock git holds equal to the source object by object, as it
// does the clone. Answers the export's log.
func (self *userStore3Drops) exportOnDesktop(ctx context.Context, t testing.TB, clone *userStartReturnGit) string {
	t.Helper()
	before := startUserStore3Memory(t, self.desktop)
	lost := self.world.Ingress.AddFault(userVariantFault{Device: self.desktop.Name, Service: "evs", PathPrefix: self.repoPath(), Count: 1})
	export := self.gitIn(self.desktop, filepath.Join(t.TempDir(), "export.git"))
	words := self.desktop.Terminal(ctx, t, "evs", "export", self.repoId.String(), export.dir, "--ref="+string(sidecar.EvsMainRefName)).Finish()
	lost.Stop()
	if strings.Contains(words, "refused:") || !strings.Contains(words, self.commits[len(self.commits)-1]) {
		t.Errorf("ur evs export does not say it wrote the source's tip: %q", words)
	}
	before.check(t, "it exported the history", userStore3HistoryGrowthByteCount())
	objects := func(git *userStartReturnGit) []string {
		oids := strings.Fields(git.run(ctx, t, "rev-list", "--objects", "--no-object-names", "refs/heads/main"))
		slices.Sort(oids)
		return oids
	}
	const people = "--format=%H %an <%ae> %ad %cn <%ce> %cd %s"
	wantObjects, wantPeople := objects(self.source), self.source.run(ctx, t, "log", people, "refs/heads/main")
	for name, git := range map[string]*userStartReturnGit{"clone": clone, "export": export} {
		if got := objects(git); !slices.Equal(got, wantObjects) {
			t.Errorf("the %s has %d objects, not the source's %d", name, len(got), len(wantObjects))
		}
		if got := git.run(ctx, t, "log", people, "refs/heads/main"); got != wantPeople {
			t.Errorf("the %s changed who wrote and committed what, or when", name)
		}
		git.run(ctx, t, "fsck", "--strict", "--no-dangling")
	}
	t.Logf("STORE-3 the clone and the export hold the source's %d objects", len(wantObjects))
	return export.run(ctx, t, "log", "--format=%an <%ae> %s", "refs/heads/main")
}

// Dana sets how long a large file nothing needs any more is kept, and `ur evs rules` says that this release has none.
func (self *userStore3Drops) settle(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.world.Laptop
	if output, err := laptop.run(ctx, "evs", "lfs", self.repoId.String(), "window", "14"); err != nil || !strings.Contains(output, "git-lfs prune window 14 days") {
		t.Errorf("ur evs lfs does not set the window: %v\n%s", err, output)
	}
	if output, err := laptop.run(ctx, "evs", "rules", self.repoId.String(), "show"); err == nil || !strings.Contains(output, "a repo per prefix") {
		t.Errorf("ur evs rules does not say what stands in for them until they come: %v\n%s", err, output)
	}
	// each push is a version the phone opens, signed by the laptop, with the notes of the commit the push ends at
	for push := 1; push <= userStore3PushCount; push += 1 {
		notes := userFindRead(ctx, t, self.world.Phone.app.GetEvs(), self.repoId, userStore3Notes, int64(push))
		if string(notes.Data) != userStoreImportNote(push*userStore3CommitCount/userStore3PushCount-1) || notes.SignerSidecarId == nil ||
			notes.SignerSidecarId.String() != laptop.Binding.SidecarId.String() {
			t.Errorf("the phone opens %q as version %d of the imported notes", notes.Data, push)
		}
	}
}

// What the shared close reads: each push once, by the laptop, whatever dropped, the old commits' people on the desktop
// and on no server, and the large files' bytes in the ledger.
func (self *userStore3Drops) arrangeImportClose(ctx context.Context, t testing.TB, closing *caseClose, log string) {
	t.Helper()
	world, laptop, desktop := self.world, self.world.Laptop, self.desktop
	core := world.Phone.app.Core()
	repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	capture := world.World.T3().Net().Capture()
	last := strings.TrimSpace(userStoreImportNote(userStore3CommitCount - 1))
	for _, words := range []string{"Morgan Archive", "morgan@authors.example", "sam@authors.example", "kim@authors.example", last} {
		closing.Plant(capture, "imported history", words)
	}
	screens := closing.Screens()
	screens.Showed(desktop.Name, "exported log", log)
	screens.Says(desktop.Name, "exported log", "Morgan Archive", "morgan@authors.example", "sam@authors.example", "kim@authors.example", last)
	effects, notes := closing.Effects(), []*caseFileWrite{}
	for push := range userStore3PushCount {
		effects.Did("import push", fmt.Sprintf("version %d", push+1))
		notes = append(notes, &caseFileWrite{deviceName: laptop.Name})
	}
	effects.Read("import push", func(ctx context.Context) ([]string, error) {
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: userStore3Notes, Fresh: true})
		if err != nil {
			return nil, err
		}
		versions := []string{}
		for _, version := range history.Versions {
			if version.SignerSidecarId != laptop.Binding.SidecarId {
				return nil, fmt.Errorf("version %d is signed by another device", version.Version)
			}
			versions = append(versions, fmt.Sprintf("version %d", version.Version))
		}
		return versions, nil
	})
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(),
		deviceNames: map[sidecar.Id]string{
			laptop.Binding.SidecarId: laptop.Name, desktop.Binding.SidecarId: desktop.Name, core.Identity().SidecarId: "phone",
			world.Owner.Sidecar().Identity().SidecarId: userStore1Owner,
		},
		files: []*caseRepoFile{
			{repo: repo, path: userStore3Notes, versions: notes},
			{repo: repo, path: fmt.Sprintf(userStore3Large, 0), versions: []*caseFileWrite{{deviceName: laptop.Name, byteCount: 2 * userStore3LargeByteCount}}},
		},
		statements: []string{
			"sidecar_admit by " + userStore1Owner, "sidecar_admit by " + userStore1Owner, "sidecar_admit by " + userStore1Owner,
			"repo_create by phone", "repo_grant by phone", "repo_admin by phone",
		},
	})
}

// What a daemon keeps in memory from a moment on, as its collector's log says (userVariantSettings.CollectorTraced): what
// lived past each collection, the measure of DESIGN 11.15's working set. The most the process had from the kernel is
// logged beside it and judged by nobody, for the garbage between two collections is as large as what lives.
type userStore3Memory struct {
	native *userVariantNative
	pid    int
	// where the daemon's log stood, and what lived past the last collection before
	logByteCount int
	live         int64
	resident     int64
}

// One collection in Go's trace: the heap as it began, as it ended and what lived past it, in MiB.
var userStore3Collection = regexp.MustCompile(`(?m)^gc \d+ @.* (\d+)->(\d+)->(\d+) MB, `)

// Forgets the daemon's highest use so far, so that check sees only what comes after.
func startUserStore3Memory(t testing.TB, native *userVariantNative) *userStore3Memory {
	t.Helper()
	memory := &userStore3Memory{native: native, pid: native.process.Pid}
	if err := os.WriteFile(fmt.Sprintf("/proc/%d/clear_refs", memory.pid), []byte("5"), 0o200); err != nil {
		t.Fatalf("forget the highest memory use of the %s's daemon: %v", native.Name, err)
	}
	memory.resident = memory.residentPeak(t)
	lived, logByteCount := memory.lived(t)
	if len(lived) == 0 {
		t.Fatalf("the %s's daemon logs no collection of its memory", native.Name)
	}
	memory.live, memory.logByteCount = lived[len(lived)-1], logByteCount
	return memory
}

// What lived past each collection since startUserStore3Memory, in bytes, and how long the daemon's log is.
func (self *userStore3Memory) lived(t testing.TB) ([]int64, int) {
	t.Helper()
	kept, err := os.ReadFile(self.native.profile.log)
	if err != nil {
		t.Fatalf("read the %s's daemon's log: %v", self.native.Name, err)
	}
	lived := []int64{}
	for _, collection := range userStore3Collection.FindAllSubmatch(kept[self.logByteCount:], -1) {
		mib, err := strconv.ParseInt(string(collection[3]), 10, 64)
		if err != nil {
			t.Fatalf("a collection of the %s's daemon: %q", self.native.Name, collection[0])
		}
		lived = append(lived, mib<<20)
	}
	return lived, len(kept)
}

// The most the daemon has had from the kernel since startUserStore3Memory, in bytes.
func (self *userStore3Memory) residentPeak(t testing.TB) int64 {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", self.pid))
	if err != nil {
		t.Fatalf("read the memory use of the %s's daemon: %v", self.native.Name, err)
	}
	for line := range strings.Lines(string(status)) {
		if value, found := strings.CutPrefix(line, "VmHWM:"); found {
			kib, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "kB")), 10, 64)
			if err != nil {
				t.Fatalf("the memory use of the %s's daemon: %q", self.native.Name, line)
			}
			return kib << 10
		}
	}
	t.Fatalf("the %s's daemon has no memory use:\n%s", self.native.Name, status)
	return 0
}

// The same while the whole history is rebuilt, for which the daemon may also keep trees up to its setting.
func userStore3HistoryGrowthByteCount() int64 {
	return sidecar.DefaultEvsSettings().TreeCacheByteCount + userStore3GrowthByteCount
}

// Holds the daemon to at most mostByteCount more memory than it had, by what it kept after each collection.
func (self *userStore3Memory) check(t testing.TB, what string, mostByteCount int64) {
	t.Helper()
	lived, _ := self.lived(t)
	resident := self.residentPeak(t)
	if len(lived) == 0 {
		// A daemon that needed less than its heap's goal collected nothing meanwhile. Go collects by itself two minutes
		// after the last collection, and that one says what the daemon still keeps.
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
		defer cancel()
		if err := s5Wait(ctx, func() error {
			if lived, _ = self.lived(t); len(lived) == 0 {
				return errors.New("no collection yet")
			}
			return nil
		}); err != nil {
			t.Logf("STORE-3 wait for the %s's daemon to collect its memory: %v", self.native.Name, err)
		}
	}
	if len(lived) == 0 {
		t.Errorf("the %s's daemon collected no memory while %s, so nothing says what it kept", self.native.Name, what)
		return
	}
	grown := slices.Max(lived) - self.live
	if mostByteCount < grown {
		t.Errorf("the %s's daemon kept %d MiB more in memory while %s, past the %d MiB it may", self.native.Name, grown>>20, what, mostByteCount>>20)
	}
	t.Logf("STORE-3 the %s's daemon kept %d MiB, and at most %d MiB more in %d collections, while %s; it had %d MiB from the kernel, and then %d MiB more",
		self.native.Name, self.live>>20, grown>>20, len(lived), what, self.resident>>20, (resident-self.resident)>>20)
}
