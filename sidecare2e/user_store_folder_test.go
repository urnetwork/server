//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-2: one folder kept in step on two machines by a stock ur and stock git.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the hosted world's format-2 line with the versionless purge on, which the shared world only observes
	userStore2Format = "  format2: {enabled: true, percent: 100, purge: on, drop: observe}"
	// the scratch file whose replaced versions go: past what a commit carries inline, so each version has objects
	userStore2ScratchPath      = "build/out.bin"
	userStore2ScratchByteCount = 128 * 1024
	// The purge's allowance for a reader that opened a version as it was replaced, and the latest a purged version may
	// still be there: "about a minute later", with what one purge takes on a busy test host.
	userStore2PurgeLeast = 60 * time.Second
	userStore2PurgeMost  = 3 * time.Minute
	// from the start of the minute that replaced a version, the latest its history may still call it kept
	userStore2CollectedMost = 2*time.Minute + 10*time.Second
	// the pushed file a full disk has no room for
	userStore2FullFileByteCount = 4 * 1024 * 1024
)

// STORE-2's folder on two machines with a stock `ur` and stock git, beside TestE2eUserStore2's two apps on hosted.
// The laptop is reached over the LAN too, which the container's second address stands for.
func TestE2eUserStore2Folder(t *testing.T) {
	lan, err := netip.ParseAddr(os.Getenv(userMail7LanAddressEnv))
	if err != nil || lan.IsLoopback() {
		t.Skipf("not run: the worker has no address beyond loopback. Its entry has to give lo one (`ip addr add 192.0.2.7/32 dev lo`) and name it in %s", userMail7LanAddressEnv)
	}
	runUserStore2FolderAt(t, newUserVariantRun(t, "STORE-2", userVariantHosted), lan)
}

// The case with the laptop on loopback alone, as `ur daemon --listen=127.0.0.1` keeps it.
func runUserStore2Folder(t *testing.T, run *userVariantRun) {
	t.Helper()
	runUserStore2FolderAt(t, run, netip.Addr{})
}

// Dana's laptop and desktop keep one folder in step. The folder is a repo that `ur mount add` made and `ur mount share`
// opened to her other devices; a second repo, the app's own, holds the scratch file with versioning off. The laptop
// listens on lan beside loopback, where it is an address.
func runUserStore2FolderAt(t *testing.T, run *userVariantRun, lan netip.Addr) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "STORE-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		disk := newUserStoreSmallDisk(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = true, true
		settings.NativeParents = map[string]string{userStore1Desktop: disk.dir}
		// both computers' git fronts are up at once, on the container's one loopback
		settings.FirstPorts = map[string]int{userStore1Desktop: 17100}
		settings.ClockGuarded = []string{userVariantNas}
		settings.Configure = append(settings.Configure, closing.join, func(settings *WorldSettings) {
			for i, line := range settings.SidecarYamlLines {
				if strings.HasPrefix(line, "  format2: ") {
					settings.SidecarYamlLines[i] = userStore2Format
				}
			}
			// the private MinIO names no build that passed the settle cases, which the purge waits for
			settings.EvsStore = func(store sidecar.BlobStore) sidecar.BlobStore { return userStoreRetentionBlobs{store} }
		})
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		if lan.IsValid() {
			// The phone begins a session with the laptop once it has settled, about now. What it sent for that can reach the
			// daemon that stops, which answers no more: the phone gives such an attempt its minute, while the daemon that
			// comes back opens a session of its own with it.
			if err := closing.Surprises().Expect("the phone was opening a session with the laptop as its daemon stopped to listen on the LAN too",
				sidecartest.CaseSurpriseError, `\[tls\]`+world.Phone.app.Core().Identity().ClientId.String()+` client c=false `+
					world.Laptop.Binding.ClientId.String()+caseHandshakeUnanswered, 0, 1); err != nil {
				t.Fatal(err)
			}
			stopTime := time.Now()
			world.Laptop.Stop()
			world.Laptop.listenOn(ctx, t, "127.0.0.1", lan.String())
			t.Logf("the laptop, client %s, stopped its daemon at %s and has it back since %s", world.Laptop.Binding.ClientId,
				stopTime.Format("15:04:05.000000"), time.Now().Format("15:04:05.000000"))
			world.Laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		}
		journey := &userStore2Folder{closing: closing, disk: disk, lan: lan, userStore1Journey: &userStore1Journey{world: world, run: run, git: git,
			tools: userStore1Tools(t, world.binary), holder: world.Nas, author: privacy.Capture.CanaryText("commit author"), fileName: "outline.txt"}}
		journey.desktop = world.AddNative(ctx, t, userStore1Desktop)

		journey.mountOnBoth(ctx, t, privacy.Capture.CanaryText("folder name"))
		journey.checkpoint(ctx, t, 0)
		journey.writeApart(ctx, t)
		journey.writeTheSameFile(ctx, t, privacy)
		journey.checkpoint(ctx, t, 1)
		journey.lookBack(ctx, t)
		journey.askThroughMcp(ctx, t, privacy)
		journey.serveOverHttp(ctx, t)
		journey.serveOverSsh(ctx, t)
		journey.serveOverLan(ctx, t)
		scratch := journey.startScratch(ctx, t)
		journey.fillTheDisk(ctx, t)
		journey.checkpoint(ctx, t, 2)
		scratch.awaitGone(ctx, t)
		// the last act, since the laptop's own words end with it
		journey.revokeBetween(ctx, t)

		if world.Nas != nil {
			if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
				t.Errorf("a Community network's folder went to the hosted services: %+v", calls)
			}
		}
		privacy.Check(ctx, t)
		journey.arrangeFolderClose(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The folder on both machines.
type userStore2Folder struct {
	*userStore1Journey
	closing *caseClose
	// the desktop's own disk
	disk *userStoreSmallDisk
	// the folder on each machine
	onLaptop  *userStore1Clone
	onDesktop *userStore1Clone
	// the laptop's address on the LAN, the zero one where it keeps to loopback
	lan netip.Addr
	// git's http address of the laptop's mount, and the pin of its certificate off loopback
	httpUrl string
	lanPin  string
	// the versions of the shared file, oldest first, and which machine each came from
	outlines []*userStore1Commit
	// the losing machine's kept copy
	kept *userStore1Commit
	// the app's own repo with the scratch file
	scratchId *sdk.Id
}

// `ur mount add ~/shared` on the laptop, where the folder is new, `ur mount share` for Dana's other devices, and the
// same folder cloned and mounted on the desktop.
func (self *userStore2Folder) mountOnBoth(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	laptop, words := self.world.Laptop, ""
	self.onLaptop, self.repoId, words = self.makeFolder(ctx, t, laptop, name)
	if address := userStore2HttpAddress.FindStringSubmatch(words); address != nil {
		self.httpUrl = address[1]
	} else {
		t.Errorf("ur mount add names no http address: %q", words)
	}
	self.onLaptop.run(ctx, t, "remote", "add", "origin", self.url())
	self.onLaptop.run(ctx, t, "config", "user.name", self.author)
	self.onLaptop.run(ctx, t, "config", "user.email", "dana@people.example")

	// until it is shared, the folder is the laptop's alone
	memberId := self.world.Network.MemberId()
	sharing := laptop.Terminal(ctx, t, "mount", "share", self.onLaptop.dir, memberId.String(), "--write")
	if screen := sharing.Await("[y/N] "); !strings.Contains(screen, "read and write") || !strings.Contains(screen, self.onLaptop.dir) {
		t.Errorf("ur mount share does not ask what it is about to give: %q", screen)
	}
	sharing.Answer("yes")
	shared := sharing.Finish()
	if !strings.Contains(shared, memberId.String()+" may read and write repo "+self.repoId.String()) {
		t.Errorf("ur mount share does not say what it gave: %q", shared)
	}
	if pin := userStore2LanPin.FindStringSubmatch(shared); pin != nil {
		self.lanPin = pin[1]
	}
	if self.lan.IsValid() && !strings.Contains(shared, "needs post-quantum TLS") {
		t.Errorf("ur mount share does not say which git its https takes: %q", shared)
	}
	if (self.lanPin != "") != self.lan.IsValid() {
		t.Errorf("the laptop listens on the LAN: %t. ur mount share says %q", self.lan.IsValid(), shared)
	}

	self.outlines = append(self.outlines, &userStore1Commit{deviceName: laptop.Name, path: "First outline\n", message: "Start the outline"})
	self.onLaptop.commit(ctx, t, self.fileName, self.outlines[0].path, self.outlines[0].message)
	self.onLaptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	self.onLaptop.run(ctx, t, "fetch", "origin")

	parent, err := os.MkdirTemp(self.disk.dir, "folder-")
	if err != nil {
		t.Fatal(err)
	}
	self.awaitRepo(ctx, t, self.desktop)
	self.gitIn(self.desktop, parent).run(ctx, t, "clone", "--quiet", self.url(), name)
	self.onDesktop = &userStore1Clone{journey: self.userStore1Journey, native: self.desktop, userStartReturnGit: self.gitIn(self.desktop, filepath.Join(parent, name))}
	mounted, err := self.desktop.run(ctx, "mount", "add", self.onDesktop.dir, "--repo="+self.repoId.String())
	if err != nil {
		t.Fatalf("ur mount add on the desktop: %v\n%s", err, mounted)
	}
	self.disk.keepHooksOff(ctx, t, self.gitIn(self.desktop, userStartReturnBareDir(t, mounted)))
	self.onDesktop.run(ctx, t, "config", "user.name", self.author)
	self.onDesktop.run(ctx, t, "config", "user.email", "dana@people.example")
	if content := self.onDesktop.run(ctx, t, "show", "HEAD:"+self.fileName); content+"\n" != self.outlines[0].path {
		t.Fatalf("the desktop's folder starts with %q", content)
	}
}

// git's http address as `ur mount add` prints it.
var userStore2HttpAddress = regexp.MustCompile(`over http on this computer it is (http://\S+), with`)

// The pin `ur mount share` gives for another computer on the LAN.
var userStore2LanPin = regexp.MustCompile(`another computer reaches it over https on this one's address and the same port and path; its certificate's pin is (sha256//\S+)`)

// The repo's address for Git.
func (self *userStore2Folder) url() string {
	return "ur://" + self.world.NetworkId().String() + "/id:" + self.repoId.String()
}

// Runs step on both machines at the same moment and answers what each said, the laptop's first.
func (self *userStore2Folder) atOnce(step func(clone *userStore1Clone) error) (error, error) {
	start, fromLaptop, fromDesktop := make(chan struct{}), make(chan error, 1), make(chan error, 1)
	for clone, answers := range map[*userStore1Clone]chan error{self.onLaptop: fromLaptop, self.onDesktop: fromDesktop} {
		go func() {
			<-start
			answers <- step(clone)
		}()
	}
	close(start)
	return <-fromLaptop, <-fromDesktop
}

// Each machine writes files of its own at once, and both have all of them.
func (self *userStore2Folder) writeApart(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		for i := range 2 {
			commit := &userStore1Commit{deviceName: clone.native.Name, path: fmt.Sprintf("%s-%d.txt", clone.native.Name, i), message: fmt.Sprintf("Note %d of the %s", i, clone.native.Name)}
			clone.commit(ctx, t, commit.path, "notes in "+commit.path+"\n", commit.message)
			self.together = append(self.together, commit)
		}
	}
	if fromLaptop, fromDesktop := self.atOnce(func(clone *userStore1Clone) error { return clone.land(ctx) }); fromLaptop != nil || fromDesktop != nil {
		t.Fatalf("writes to different files did not all land: %v, %v", fromLaptop, fromDesktop)
	}
	self.level(ctx, t)
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		for _, commit := range self.together {
			if content, err := os.ReadFile(filepath.Join(clone.dir, commit.path)); err != nil || string(content) != "notes in "+commit.path+"\n" {
				t.Errorf("the %s's folder has %q of %s: %v", clone.native.Name, content, commit.path, err)
			}
		}
	}
}

// Brings both folders to the store's newest version.
func (self *userStore2Folder) level(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		clone.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
	}
	if laptop, desktop := self.onLaptop.head(ctx, t), self.onDesktop.head(ctx, t); laptop != desktop {
		t.Fatalf("the folders stand at %s and %s", laptop, desktop)
	}
}

// Both machines write the outline at once: one version lands, and the machine that lost merges, which git leaves to the
// person, who takes the other's outline and keeps their own beside it.
func (self *userStore2Folder) writeTheSameFile(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	commits := map[*userStore1Clone]*userStore1Commit{}
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		commits[clone] = &userStore1Commit{deviceName: clone.native.Name, path: privacy.Canary("outline from the "+clone.native.Name) + "\n", message: "Rewrite the outline on the " + clone.native.Name}
		clone.commit(ctx, t, self.fileName, commits[clone].path, commits[clone].message)
	}
	fromLaptop, fromDesktop := self.atOnce(func(clone *userStore1Clone) error {
		if output, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main"); err != nil {
			return fmt.Errorf("%w: %s", err, output)
		}
		return nil
	})
	winner, loser, refusal := self.onLaptop, self.onDesktop, fromDesktop
	if fromLaptop != nil {
		winner, loser, refusal = self.onDesktop, self.onLaptop, fromLaptop
	}
	if (fromLaptop == nil) == (fromDesktop == nil) {
		t.Fatalf("the race for one file ended with the laptop %v and the desktop %v", fromLaptop, fromDesktop)
	}
	self.closing.Screens().Showed(loser.native.Name, "lost race", refusal.Error())
	self.closing.Screens().SaysError(loser.native.Name, "lost race", "rejected", "git pull")
	loser.run(ctx, t, "fetch", "origin")
	merging, err := loser.try(ctx, "merge", "--no-edit", "origin/main")
	if err == nil || !strings.Contains(merging, "CONFLICT (content)") {
		t.Fatalf("git merged two outlines by itself: %v\n%s", err, merging)
	}
	self.kept = &userStore1Commit{deviceName: loser.native.Name, path: "outline-conflict.txt", message: commits[loser].path}
	if err := os.WriteFile(filepath.Join(loser.dir, self.kept.path), []byte(commits[loser].path), 0o600); err != nil {
		t.Fatal(err)
	}
	loser.run(ctx, t, "checkout", "--theirs", "--", self.fileName)
	loser.run(ctx, t, "add", "--", self.fileName, self.kept.path)
	loser.run(ctx, t, "commit", "--quiet", "--no-edit")
	if err := loser.land(ctx); err != nil {
		t.Fatal(err)
	}
	self.level(ctx, t)
	self.outlines = append(self.outlines, commits[winner])
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		outline, err := os.ReadFile(filepath.Join(clone.dir, self.fileName))
		copied, copyErr := os.ReadFile(filepath.Join(clone.dir, self.kept.path))
		if err := errors.Join(err, copyErr); err != nil || string(outline) != commits[winner].path || string(copied) != commits[loser].path {
			t.Errorf("the %s's folder has not both outlines: %v", clone.native.Name, err)
		}
	}
	// the file, its history and nothing of the race lost: both commits are in main
	for _, commit := range commits {
		if log := self.onLaptop.run(ctx, t, "log", "--format=%s", "origin/main"); !slices.Contains(strings.Split(log, "\n"), commit.message) {
			t.Errorf("main has not %q", commit.message)
		}
	}
}

// The phone shows the outline's versions with their times and signers and opens the first, `ur evs log` lists the same
// ones on the laptop, and Dana brings the first back on the desktop.
func (self *userStore2Folder) lookBack(ctx context.Context, t testing.TB) {
	t.Helper()
	evs := self.world.Phone.app.GetEvs()
	oldest := self.requireHistory(ctx, t)
	first := userFindRead(ctx, t, evs, self.repoId, self.fileName, oldest)
	if string(first.Data) != self.outlines[0].path {
		t.Fatalf("the phone opens %q as the first outline", first.Data)
	}
	log, err := self.world.Laptop.run(ctx, "evs", "log", self.repoId.String(), self.fileName)
	if err != nil {
		t.Fatalf("ur evs log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) != len(self.outlines) {
		t.Fatalf("ur evs log lists %d versions, want %d:\n%s", len(lines), len(self.outlines), log)
	}
	for i, line := range lines {
		version := self.outlines[len(self.outlines)-1-i]
		if !strings.Contains(line, "by sidecar "+self.deviceId(version.deviceName).String()+", ") || !strings.HasSuffix(line, ", kept") {
			t.Errorf("ur evs log's line %d is not the %s's version: %q", i, version.deviceName, line)
		}
	}
	self.closing.Screens().Showed(self.world.Laptop.Name, "file history", log)
	self.closing.Screens().Says(self.world.Laptop.Name, "file history", self.deviceId(self.world.Laptop.Name).String(), "kept")

	restored := &userStore1Commit{deviceName: self.desktop.Name, path: string(first.Data), message: "Bring the first outline back"}
	self.onDesktop.commit(ctx, t, self.fileName, restored.path, restored.message)
	self.onDesktop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	self.outlines = append(self.outlines, restored)
	self.level(ctx, t)
	if content, err := os.ReadFile(filepath.Join(self.onLaptop.dir, self.fileName)); err != nil || string(content) != restored.path {
		t.Errorf("the laptop's folder has %q after the first outline came back: %v", content, err)
	}
	self.requireHistory(ctx, t)
}

// The phone's list of the outline's versions is exactly the ones written, each by its device at its time, and nothing was
// skipped on the way to them. Answers the oldest's number.
func (self *userStore2Folder) requireHistory(ctx context.Context, t testing.TB) int64 {
	t.Helper()
	evs := self.world.Phone.app.GetEvs()
	var history *sdk.SidecarHistory
	userRecoveryWait(ctx, t, "the outline's newest version on the phone", func() (bool, error) {
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarHistory](ctx)
		evs.History(self.repoId, self.fileName, callback)
		history = userStoreAwait(ctx, t, "read the outline's history", result)
		if history == nil || !history.Ok || history.Versions == nil {
			return false, fmt.Errorf("the phone shows no history: %+v", history)
		}
		return len(self.outlines) <= history.Versions.Len(), fmt.Errorf("it lists %d versions", history.Versions.Len())
	})
	if history.Versions.Len() != len(self.outlines) {
		t.Fatalf("the phone lists %d versions of the outline, want %d", history.Versions.Len(), len(self.outlines))
	}
	last := int64(0)
	for i, outline := range self.outlines {
		version := history.Versions.Get(len(self.outlines) - 1 - i)
		if version.SignerSidecarId == nil || version.SignerSidecarId.String() != self.deviceId(outline.deviceName).String() || version.TimeMillis == 0 ||
			version.TimeMillis < last || version.State != "kept" || version.Removed || version.Versioning != "on" {
			t.Errorf("the phone's version %d of the outline is not the %s's: %+v", i, outline.deviceName, version)
		}
		last = version.TimeMillis
	}
	mainId, err := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes())).RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	refId, err := sdk.ParseId(mainId.String())
	if err != nil {
		t.Fatal(err)
	}
	if since := evs.VerifiedSince(self.repoId, refId); since != 0 {
		t.Errorf("the phone skipped versions of the folder at %s", time.UnixMilli(since).UTC())
	}
	return history.Versions.Get(history.Versions.Len() - 1).Version
}

// The desktop's id, or the laptop's.
func (self *userStore2Folder) deviceId(name string) sidecar.Id {
	if name == self.desktop.Name {
		return self.desktop.Binding.SidecarId
	}
	return self.world.Laptop.Binding.SidecarId
}

// One version as `ur mcp`'s evs_history lists it.
type userStore2McpVersion struct {
	Version  uint64 `json:"version"`
	SignerId string `json:"signer_id"`
	Removed  bool   `json:"removed"`
	State    string `json:"state"`
}

// An agent on the laptop writes a file into the folder, reads its history and removes it again, each a commit the folder
// on the other machine pulls.
func (self *userStore2Folder) askThroughMcp(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	const path = "agent.txt"
	repo, body := self.repoId.String(), "written by an agent\n"
	call := func(tool string, arguments map[string]any, output any) {
		t.Helper()
		refusal, err := callUserStart2Mcp(ctx, privacy.Capture, self.world.Laptop, tool, arguments, output)
		if err != nil || refusal != nil {
			t.Fatalf("%s: %v %+v", tool, err, refusal)
		}
	}
	var outline struct {
		Versions []*userStore2McpVersion `json:"versions"`
	}
	call("evs_history", map[string]any{"repo": repo, "path": self.fileName}, &outline)
	if len(outline.Versions) != len(self.outlines) {
		t.Errorf("evs_history lists %d versions of the outline, want %d", len(outline.Versions), len(self.outlines))
	}
	var written, removed struct {
		Status  string `json:"status"`
		Version uint64 `json:"version"`
	}
	call("evs_write", map[string]any{"repo": repo, "path": path, "content": body, "base_version": 0, "message": "Leave a note from the agent"}, &written)
	if written.Status != "written" || written.Version == 0 {
		t.Fatalf("evs_write answered %+v", written)
	}
	self.level(ctx, t)
	if content, err := os.ReadFile(filepath.Join(self.onDesktop.dir, path)); err != nil || string(content) != body {
		t.Errorf("the desktop's folder has %q of the agent's file: %v", content, err)
	}
	// a write on a version that is no longer the newest is refused, and nothing is lost
	refusal, err := callUserStart2Mcp(ctx, privacy.Capture, self.world.Laptop, "evs_write",
		map[string]any{"repo": repo, "path": path, "content": "over it\n", "base_version": 0, "message": "Write over it"}, &struct{}{})
	if err != nil || refusal == nil {
		t.Errorf("evs_write over a version it never read was not refused: %v", err)
	} else {
		self.closing.Effects().Refused("commit", "Write over it")
	}
	call("evs_delete", map[string]any{"repo": repo, "path": path, "base_version": written.Version}, &removed)
	if removed.Status != "written" || removed.Version <= written.Version {
		t.Errorf("evs_delete answered %+v after version %d", removed, written.Version)
	}
	var history struct {
		Versions []*userStore2McpVersion `json:"versions"`
	}
	call("evs_history", map[string]any{"repo": repo, "path": path}, &history)
	if len(history.Versions) != 2 || !history.Versions[0].Removed || history.Versions[1].Removed ||
		slices.ContainsFunc(history.Versions, func(version *userStore2McpVersion) bool {
			return version.SignerId != self.world.Laptop.Binding.SidecarId.String()
		}) {
		t.Errorf("evs_history of the agent's file: %+v", history.Versions)
	}
	self.level(ctx, t)
	if _, err := os.Stat(filepath.Join(self.onDesktop.dir, path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent's removed file is still in the desktop's folder: %v", err)
	}
}

// git's http on the laptop is loopback's alone here: it serves the folder to a git whose credential helper is the
// laptop's `ur` and nobody else, the other machine's among them, which reaches the folder as ur://. The https half off
// loopback has no address in a test container, and TestLocalHttp's cases hold it.
func (self *userStore2Folder) serveOverHttp(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.httpUrl == "" {
		return
	}
	address, err := url.Parse(self.httpUrl)
	if err != nil || address.Hostname() != "127.0.0.1" {
		t.Fatalf("git's http is at %s: %v", self.httpUrl, err)
	}
	head := self.onLaptop.head(ctx, t)
	if served, err := self.onLaptop.try(ctx, "ls-remote", self.httpUrl, "refs/heads/main"); err != nil || !strings.HasPrefix(served, head) {
		t.Errorf("git over http with the laptop's credential: %v\n%s", err, served)
	}
	if served, err := self.onDesktop.try(ctx, "ls-remote", self.httpUrl, "refs/heads/main"); err == nil {
		t.Errorf("git over http served another machine that has no secret of the mount:\n%s", served)
	}
	for _, password := range []string{"", "a guess"} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.httpUrl+"/info/refs?service=git-upload-pack", nil)
		if err != nil {
			t.Fatal(err)
		}
		if password != "" {
			request.SetBasicAuth(sidecar.EvsGitHttpUser, password)
		}
		transport := &http.Transport{}
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatalf("git's http: %v", err)
		}
		response.Body.Close()
		transport.CloseIdleConnections()
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("git's http answered %d to the password %q", response.StatusCode, password)
		}
	}
}

// Where `ur mount add` says git's ssh serves the folder, and the host key it says to expect there.
var (
	userStore2SshAddress = regexp.MustCompile(`over ssh it is ssh://ur@(127\.0\.0\.1|<this computer's address>):(\d+)(/\S+), (on this computer alone|for the network's devices whose registered SSH key may use the repo)`)
	userStore2SshHostKey = regexp.MustCompile(`its ssh host key is (\S+ \S+)`)
)

// Another machine of Dana's with stock git and stock ssh and no `ur`. Until a device that may read the folder has
// registered an SSH key, git's ssh is closed. Then that key alone clones the folder, and its push lands as the laptop's,
// which signs it. On a NAS every other device is a `ur`, whose own SSH key no stock ssh can hold.
func (self *userStore2Folder) serveOverSsh(ctx context.Context, t testing.TB) {
	t.Helper()
	owner, laptop := self.world.Owner, self.world.Laptop
	if owner == nil {
		return
	}
	mount := func() string {
		t.Helper()
		words, err := laptop.run(ctx, "mount", "add", self.onLaptop.dir, "--repo="+self.repoId.String())
		if err != nil {
			t.Fatalf("ur mount add of a mounted folder: %v\n%s", err, words)
		}
		return words
	}
	if words := mount(); !strings.Contains(words, "over ssh nothing is served yet") {
		t.Errorf("git's ssh serves the folder and no device has registered a key:\n%s", words)
	}

	dir := t.TempDir()
	key := func(name string) (path string, public ed25519.PublicKey) {
		t.Helper()
		public, private, err := ed25519.GenerateKey(cryptorand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		return path, public
	}
	registeredPath, registered := key("registered")
	strangerPath, _ := key("stranger")
	if _, err := self.world.Network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_KEY_REGISTER, &protocol.KeyRegister{
		KeyId: sidecar.NewId().Bytes(), MemberId: self.world.Network.MemberId().Bytes(), Alg: bridge.KeyAlg_KEY_ALG_SSH_ED25519,
		PublicKey: registered, Purpose: bridge.KeyPurpose_KEY_PURPOSE_SSH, NotAfter: time.Now().Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("register the other machine's SSH key: %v", err)
	}
	address, hostKey := []string(nil), []string(nil)
	userRecoveryWait(ctx, t, "git's ssh on the laptop", func() (bool, error) {
		words := mount()
		address, hostKey = userStore2SshAddress.FindStringSubmatch(words), userStore2SshHostKey.FindStringSubmatch(words)
		return address != nil && hostKey != nil, errors.New(words)
	})
	host := "127.0.0.1"
	if self.lan.IsValid() {
		host = self.lan.String()
	}
	if exposed := address[1] != "127.0.0.1"; exposed != self.lan.IsValid() || exposed == (address[4] == "on this computer alone") {
		t.Errorf("the laptop listens on the LAN: %t. ur mount add says git's ssh is at %s, %s", self.lan.IsValid(), address[1], address[4])
	}
	knownHosts := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(knownHosts, []byte("["+host+"]:"+address[2]+" "+hostKey[1]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshUrl := "ssh://ur@" + host + ":" + address[2] + address[3]
	gitWith := func(keyPath string, dir string) *userStartReturnGit {
		return &userStartReturnGit{binary: self.git, dir: dir, env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir,
			"GIT_SSH_COMMAND=ssh -F /dev/null -i " + keyPath + " -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=" + knownHosts}}
	}
	refused := &userStore1Clone{journey: self.userStore1Journey, native: laptop, userStartReturnGit: gitWith(strangerPath, dir)}
	if served, err := refused.try(ctx, "ls-remote", sshUrl); err == nil || !strings.Contains(served, "Permission denied") {
		t.Errorf("git's ssh and a key nobody registered: %v\n%s", err, served)
	}

	gitWith(registeredPath, dir).run(ctx, t, "clone", "--quiet", sshUrl, "shared")
	self.pushFrom(ctx, t, gitWith(registeredPath, filepath.Join(dir, "shared")), "over-ssh.txt", "Write from a machine on the LAN")
}

// Another machine's clone stands where the laptop's folder does, and what it commits and pushes lands as the laptop's
// and reaches the desktop.
func (self *userStore2Folder) pushFrom(ctx context.Context, t testing.TB, clone *userStartReturnGit, path string, message string) {
	t.Helper()
	if head, want := clone.run(ctx, t, "rev-parse", "HEAD"), self.onLaptop.head(ctx, t); head != want {
		t.Fatalf("the other machine's clone stands at %s, the laptop's folder at %s", head, want)
	}
	clone.run(ctx, t, "config", "user.name", self.author)
	clone.run(ctx, t, "config", "user.email", "dana@people.example")
	// a commit into a mount names the sidecar that signs it as its committer
	for _, name := range []string{"committer.name", "committer.email"} {
		clone.run(ctx, t, "config", name, self.onLaptop.run(ctx, t, "config", name))
	}
	commit := &userStore1Commit{deviceName: self.world.Laptop.Name, path: path, message: message}
	clone.commit(ctx, t, commit.path, "notes in "+commit.path+"\n", commit.message)
	clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	self.together = append(self.together, commit)
	self.level(ctx, t)
	if head, want := self.onDesktop.head(ctx, t), clone.run(ctx, t, "rev-parse", "HEAD"); head != want {
		t.Errorf("the desktop stands at %s after the push of %s from another machine", head, want)
	}
}

// Another machine on the LAN with stock git and no `ur`, over https by the pin `ur mount share` printed and the secret
// the laptop's git-credential-ur gives Dana for that address. In plaintext the address serves nothing, even with the
// secret; over TLS it wants the secret, on post-quantum key exchange alone (D-TRUST-14). The worker's own git runs on a
// TLS library without ML-KEM, as a Mac's does: it is refused at the handshake, as `ur mount share` said, and goes over
// ssh (serveOverSsh). What a git that has ML-KEM does, it does here behind a relay that speaks that TLS for it.
func (self *userStore2Folder) serveOverLan(ctx context.Context, t testing.TB) {
	t.Helper()
	if !self.lan.IsValid() {
		return
	}
	served, err := url.Parse(self.httpUrl)
	if err != nil || served.Port() == "" {
		t.Fatalf("git's http is at %s: %v", self.httpUrl, err)
	}
	host := netip.AddrPortFrom(self.lan, netip.MustParseAddrPort(served.Host).Port()).String()
	asking := self.world.Laptop.command(ctx, "git-credential", "get")
	asking.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\npath=" + strings.TrimPrefix(served.Path, "/") + "\n\n")
	answer, err := asking.Output()
	secret := userStore2Secret.FindSubmatch(answer)
	if err != nil || secret == nil || !bytes.Contains(answer, []byte("username="+sidecar.EvsGitHttpUser+"\n")) {
		t.Fatalf("the laptop's git-credential-ur gave no secret for its address on the LAN: %v", err)
	}

	var leaf *x509.Certificate
	// the certificate is the laptop's own, which the pin stands for
	lanTls := func(groups ...tls.CurveID) *tls.Config {
		return &tls.Config{InsecureSkipVerify: true, CurvePreferences: groups, VerifyConnection: func(state tls.ConnectionState) error {
			leaf = state.PeerCertificates[0]
			return nil
		}}
	}
	ask := func(scheme string, password string, groups ...tls.CurveID) (int, string, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+host+served.Path+"/info/refs?service=git-upload-pack", nil)
		if err != nil {
			t.Fatal(err)
		}
		if password != "" {
			request.SetBasicAuth(sidecar.EvsGitHttpUser, password)
		}
		transport := &http.Transport{TLSClientConfig: lanTls(groups...)}
		defer transport.CloseIdleConnections()
		response, err := transport.RoundTrip(request)
		if err != nil {
			return 0, "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
		return response.StatusCode, string(body), err
	}
	head := self.onLaptop.head(ctx, t)
	if status, body, err := ask("http", string(secret[1])); err == nil && (status != http.StatusBadRequest || strings.Contains(body, head)) {
		t.Errorf("git's http answers in plaintext on the LAN with %d: %s", status, body)
	}
	for _, password := range []string{"", "a guess"} {
		if status, body, err := ask("https", password); err != nil || status != http.StatusUnauthorized || strings.Contains(body, head) {
			t.Errorf("git's https on the LAN answered %d to the password %q: %v", status, password, err)
		}
	}
	if status, body, err := ask("https", string(secret[1])); err != nil || status != http.StatusOK || !strings.Contains(body, head) {
		t.Fatalf("git's https on the LAN answered %d to the mount's secret: %v", status, err)
	}
	if status, _, err := ask("https", string(secret[1]), tls.X25519, tls.CurveP256, tls.CurveP384); err == nil {
		t.Errorf("git's https on the LAN answered %d to a client without post-quantum key exchange", status)
	}
	if pin, err := sidecar.TlsCertificateFingerprint(&tls.Certificate{Leaf: leaf}); err != nil || pin != self.lanPin {
		t.Errorf("the laptop's certificate has the pin %s, and ur mount share printed %s: %v", pin, self.lanPin, err)
	}
	if err := leaf.VerifyHostname(self.lan.String()); err != nil {
		t.Errorf("the laptop's certificate is not for its address: %v", err)
	}

	pinned := lanTls(tls.X25519MLKEM768)
	pinned.VerifyConnection = func(state tls.ConnectionState) error {
		pin, err := sidecar.TlsCertificateFingerprint(&tls.Certificate{Leaf: state.PeerCertificates[0]})
		if err == nil && pin != self.lanPin {
			err = fmt.Errorf("the key at %s has another pin", host)
		}
		return err
	}
	relayed := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "https", host, host
		},
		Transport: &http.Transport{TLSClientConfig: pinned},
	})
	defer relayed.Close()
	dir := t.TempDir()
	kept := filepath.Join(dir, "credentials")
	secretUrls := ""
	for _, address := range []url.URL{{Scheme: "https", Host: host}, {Scheme: "http", Host: relayed.Listener.Addr().String()}} {
		address.User = url.UserPassword(sidecar.EvsGitHttpUser, string(secret[1]))
		secretUrls += address.String() + "\n"
	}
	if err := os.WriteFile(kept, []byte(secretUrls), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn := func(dir string) *userStartReturnGit {
		return &userStartReturnGit{binary: self.git, dir: dir, env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=http.pinnedPubkey", "GIT_CONFIG_VALUE_0=" + self.lanPin,
			// git holds the pin still, where the certificate names no authority
			"GIT_CONFIG_KEY_1=http.sslVerify", "GIT_CONFIG_VALUE_1=false",
			"GIT_CONFIG_KEY_2=credential.helper", "GIT_CONFIG_VALUE_2=store --file=" + kept}}
	}
	older := &userStore1Clone{journey: self.userStore1Journey, native: self.world.Laptop, userStartReturnGit: gitIn(dir)}
	if said, err := older.try(ctx, "ls-remote", "https://"+host+served.Path); err == nil || !strings.Contains(said, "handshake") {
		t.Errorf("the worker's git, whose TLS has no ML-KEM: %v\n%s", err, said)
	}
	gitIn(dir).run(ctx, t, "clone", "--quiet", relayed.URL+served.Path, "shared")
	self.pushFrom(ctx, t, gitIn(filepath.Join(dir, "shared")), "over-https.txt", "Write over https from a machine on the LAN")
}

// The mount's secret as git-credential-ur answers git.
var userStore2Secret = regexp.MustCompile(`(?m)^password=(\S+)$`)

// The scratch file, its versioning off.
type userStore2Scratch struct {
	journey *userStore2Folder
	// what each written version put in the store, the oldest first
	written []*userStore2Stored
}

// One version of the scratch file as the store keeps it.
type userStore2Stored struct {
	version int64
	body    []byte
	keys    []string
	at      time.Time
}

// Dana's phone keeps a scratch file in a repo of its own, turns its history off on the laptop and writes it three times
// more. Until its reader's minute has passed, the version just replaced still opens. A store on the NAS refuses such a
// file until Dana turns its format 2 on there.
func (self *userStore2Folder) startScratch(ctx context.Context, t testing.TB) *userStore2Scratch {
	t.Helper()
	evs := self.world.Phone.app.GetEvs()
	scratchId, err := sdk.ParseId(userVariantResult(ctx, t, "create the scratch repo", func(callback sdk.SidecarResultCallback) {
		evs.CreateRepo("general", "scratch", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.scratchId = scratchId
	self.world.Grant(ctx, t, scratchId, self.world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	scratch := &userStore2Scratch{journey: self}
	scratch.write(ctx, t)
	arguments := []string{"evs", "versioning", scratchId.String(), "off", userStore2ScratchPath}
	if self.world.Nas != nil {
		output, err := self.world.Laptop.run(ctx, arguments...)
		if err == nil || !strings.Contains(err.Error()+output, "outside this network's gate") {
			t.Errorf("a store on the NAS took versioning off with its format 2 off, or did not say why not: %v\n%s", err, output)
		}
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		evs.Write(scratchId, "build/other.bin", []byte("scratch\n"), "off", callback)
		if refused := userStoreAwait(ctx, t, "write with versioning off", result); refused.Ok || refused.Code != "EVS_FORMAT_UNSUPPORTED" {
			t.Errorf("the app wrote a file with versioning off to a NAS with format 2 off: %+v", refused)
		}
		self.world.Nas.TurnOnFormat2(ctx, t, userFormat2Purge)
		awaitUserFormat2(ctx, t, "the phone", self.world.Phone.app.Core())
	}
	userRecoveryWait(ctx, t, "versioning off for the scratch file on the laptop", func() (bool, error) {
		output, err := self.world.Laptop.run(ctx, arguments...)
		return err == nil && strings.Contains(output, "versioning off  "+userStore2ScratchPath), fmt.Errorf("%w: %s", err, output)
	})
	for range 3 {
		scratch.write(ctx, t)
	}
	// the version the last write replaced a moment ago
	replaced := scratch.written[len(scratch.written)-2]
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
	evs.ReadVersion(scratchId, userStore2ScratchPath, replaced.version, callback)
	if file := userStoreAwait(ctx, t, "read the version just replaced", result); file == nil || !file.Ok || !bytes.Equal(file.Data, replaced.body) {
		if since := time.Since(replaced.at); since < userStore2PurgeLeast {
			t.Errorf("the version just replaced does not open after %s: %+v", since, file)
		}
	}
	return scratch
}

// One more version of the scratch file from the phone, and the objects it put in the store.
func (self *userStore2Scratch) write(ctx context.Context, t testing.TB) {
	t.Helper()
	body := make([]byte, userStore2ScratchByteCount)
	// seeded, so a run repeats byte for byte, and no compression shrinks it
	if _, err := rand.NewChaCha8([32]byte{byte(self.journey.run.Seed), byte(len(self.written))}).Read(body); err != nil {
		t.Fatal(err)
	}
	before := self.stored(ctx, t)
	stored := &userStore2Stored{body: body}
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	self.journey.world.Phone.app.GetEvs().Write(self.journey.scratchId, userStore2ScratchPath, body, "", callback)
	stored.version = userStoreWrittenVersion(t, userStore2ScratchPath, userStoreAwait(ctx, t, "write the scratch file", result))
	stored.at = time.Now()
	for _, key := range self.stored(ctx, t) {
		if !slices.Contains(before, key) {
			stored.keys = append(stored.keys, key)
		}
	}
	if len(stored.keys) == 0 {
		t.Fatalf("version %d of the scratch file is in no object of its own", stored.version)
	}
	self.written = append(self.written, stored)
}

// The scratch repo's content objects: in the hosted segment cluster, or in the NAS's own folder, where each is a file at
// its key.
func (self *userStore2Scratch) stored(ctx context.Context, t testing.TB) []string {
	t.Helper()
	if nas := self.journey.world.Nas; nas != nil {
		pattern := filepath.Join(nas.dir, "ur", "s5", "store", "*", "seg", sidecar.EvsKeyId(sidecar.Id(self.journey.scratchId.Bytes())), "*")
		keys, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	cluster, err := self.journey.world.World.T3().Host().Blobs.SegmentCluster()
	if err != nil {
		t.Fatal(err)
	}
	objects, more, err := cluster.List(ctx, "seg/"+sidecar.EvsKeyId(sidecar.Id(self.journey.scratchId.Bytes()))+"/", "", 256)
	if err != nil || more {
		t.Fatalf("list the scratch repo's objects: %v (more=%t)", err, more)
	}
	keys := []string{}
	for _, object := range objects {
		keys = append(keys, object.Key)
	}
	return keys
}

// Opens the holder's store again where the machine's clock stepped and what a purge counts from dueFrom still stands a
// minute past the purge's own time: the pass of the store's next open deletes what the step had the purge leave to the
// sweep, and no reader's minute is left for it to wait out. False where nothing was done.
func (self *userStore1Journey) reopenToPurge(ctx context.Context, t testing.TB, dueFrom time.Time) bool {
	t.Helper()
	return 2*userStore2PurgeLeast < time.Since(dueFrom) && self.holder.ReopenAfterClockStep(ctx, t, func() {
		self.world.awaitStoreAgain(ctx, t, self.repoId, self.world.Laptop, self.desktop)
	})
}

// The versions that later ones replaced leave the store about a minute after, never sooner. What was written before
// versioning went off stays, and so does the newest.
func (self *userStore2Scratch) awaitGone(ctx context.Context, t testing.TB) {
	t.Helper()
	first, replaced, newest := self.written[0], self.written[1:len(self.written)-1], self.written[len(self.written)-1]
	// the newest version's write replaced the last of them
	last := newest.at
	dueFrom := last
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for {
		stored, at, left := self.stored(ctx, t), time.Now(), 0
		for i, version := range replaced {
			if slices.ContainsFunc(version.keys, func(key string) bool { return slices.Contains(stored, key) }) {
				left++
			} else if since := at.Sub(self.written[i+2].at); since < userStore2PurgeLeast {
				t.Fatalf("version %d left the store %s after it was replaced", version.version, since)
			}
		}
		if left == 0 {
			break
		}
		if self.journey.reopenToPurge(ctx, t, dueFrom) {
			dueFrom = at
			continue
		}
		if userStore2PurgeMost < at.Sub(dueFrom) {
			t.Fatalf("%d replaced versions are in the store %s after the last was replaced", left, at.Sub(last))
		}
		select {
		case <-look.C:
		case <-ctx.Done():
			t.Fatalf("%d replaced versions are in the store: %v", left, ctx.Err())
		}
	}
	t.Logf("STORE-2 the replaced versions were gone %s after the last was replaced", time.Since(last).Round(time.Second))
	stored := self.stored(ctx, t)
	for _, version := range []*userStore2Stored{first, newest} {
		for _, key := range version.keys {
			if !slices.Contains(stored, key) {
				t.Errorf("version %d lost an object with the replaced ones", version.version)
			}
		}
	}
	evs := self.journey.world.Phone.app.GetEvs()
	want := map[int64]string{first.version: "kept", newest.version: "kept"}
	for _, version := range replaced {
		want[version.version] = "collected"
	}
	// the store calls a version collected from a minute after the end of the minute that replaced it (QD-219)
	collectedBy := last.Truncate(time.Minute).Add(userStore2CollectedMost)
	for {
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarHistory](ctx)
		evs.History(self.journey.scratchId, userStore2ScratchPath, callback)
		history := userStoreAwait(ctx, t, "read the scratch file's history", result)
		if history == nil || !history.Ok || history.Versions == nil {
			t.Fatalf("the phone shows no history of the scratch file: %+v", history)
		}
		states := map[int64]string{}
		for i := range history.Versions.Len() {
			if version := history.Versions.Get(i); want[version.Version] != "" {
				states[version.Version] = version.State
			}
		}
		if maps.Equal(states, want) {
			break
		}
		if collectedBy.Before(time.Now()) {
			t.Errorf("the phone shows the versions of the scratch file as %v, want %v", states, want)
			break
		}
		select {
		case <-look.C:
		case <-ctx.Done():
			t.Fatalf("the phone shows the versions of the scratch file as %v: %v", states, ctx.Err())
		}
	}
	if file := userStoreAwaitPathVersion(ctx, t, evs, self.journey.scratchId, userStore2ScratchPath, newest.version); !bytes.Equal(file.Data, newest.body) {
		t.Error("the newest scratch file does not open after the purge")
	}
}

// A device's own small disk: a folder of the container's small memory volume, which a case can fill.
type userStoreSmallDisk struct {
	dir string
}

// A folder on the container's own small memory volume, which the case can fill.
func newUserStoreSmallDisk(t testing.TB) *userStoreSmallDisk {
	t.Helper()
	const volume = "/dev/shm"
	const tmpfsMagic = 0x01021994
	var stat syscall.Statfs_t
	if err := syscall.Statfs(volume, &stat); err != nil || int64(stat.Type) != tmpfsMagic || int64(stat.Blocks)*stat.Bsize > 2*1024*1024*1024 {
		t.Fatalf("the case needs the container's own small %s: %+v, %v", volume, stat, err)
	}
	dir, err := os.MkdirTemp(volume, "ur-disk-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	return &userStoreSmallDisk{dir: dir}
}

// Moves the hooks git runs for a bare repository on the disk to the temp folder: the container's small volume runs no
// program, where a person's disk does.
func (self *userStoreSmallDisk) keepHooksOff(ctx context.Context, t testing.TB, bare *userStartReturnGit) {
	t.Helper()
	hooks, elsewhere := bare.run(ctx, t, "config", "core.hooksPath"), t.TempDir()
	if !strings.HasPrefix(hooks, self.dir) {
		t.Fatalf("the desktop's hooks are at %s, not on its disk %s", hooks, self.dir)
	}
	if err := os.CopyFS(elsewhere, os.DirFS(hooks)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(hooks); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, hooks); err != nil {
		t.Fatal(err)
	}
}

// Another program takes every byte left, until free.
func (self *userStoreSmallDisk) fill(t testing.TB) (free func()) {
	t.Helper()
	path := filepath.Join(self.dir, "another-program")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	taken := int64(0)
	for step := int64(64 * 1024 * 1024); 0 < step; {
		switch err := syscall.Fallocate(int(file.Fd()), 0, taken, step); {
		case err == nil:
			taken += step
		case errors.Is(err, syscall.ENOSPC):
			// down to one page
			if step /= 2; step < 4096 {
				step = 0
			}
		case !errors.Is(err, syscall.EINTR):
			t.Fatalf("fill the disk: %v", err)
		}
	}
	return func() {
		if err := os.Remove(path); err != nil {
			t.Errorf("free the disk: %v", err)
		}
	}
}

// The desktop's disk fills: it can neither take the laptop's new file nor send its own, git says so, and nothing in the
// folder is lost. With room again the same commands finish.
func (self *userStore2Folder) fillTheDisk(ctx context.Context, t testing.TB) {
	t.Helper()
	body := make([]byte, userStore2FullFileByteCount)
	// seeded, so a run repeats byte for byte, and no compression shrinks it
	if _, err := rand.NewChaCha8([32]byte{byte(self.run.Seed), 0xd1}).Read(body); err != nil {
		t.Fatal(err)
	}
	fromLaptop := &userStore1Commit{deviceName: self.world.Laptop.Name, path: "photo.bin", message: "Add a photo on the laptop"}
	fromDesktop := &userStore1Commit{deviceName: self.desktop.Name, path: "draft.txt", message: "Draft on the full desktop"}
	self.onDesktop.commit(ctx, t, fromDesktop.path, "notes in "+fromDesktop.path+"\n", fromDesktop.message)
	before := self.onDesktop.head(ctx, t)
	free := self.disk.fill(t)
	self.onLaptop.commit(ctx, t, fromLaptop.path, string(body), fromLaptop.message)
	self.onLaptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	pulled, pullErr := self.onDesktop.try(ctx, "pull", "--no-edit", "--no-rebase", "origin", "main")
	pushed, pushErr := self.onDesktop.try(ctx, "push", "origin", "HEAD:refs/heads/main")
	free()
	t.Logf("what git says on a full disk to a pull:\n%s\nand to a push:\n%s", pulled, pushed)
	if pullErr == nil || pushErr == nil {
		t.Errorf("a full disk took a file of %d bytes (%v) or sent a commit past the laptop's (%v)", len(body), pullErr, pushErr)
	}
	self.closing.Screens().Showed(self.desktop.Name, "full disk", pulled)
	self.closing.Screens().Says(self.desktop.Name, "full disk", "o space left on device")
	if head := self.onDesktop.head(ctx, t); head != before {
		t.Errorf("the desktop's folder moved to %s on a full disk", head)
	}

	// the person's own commands again; the daemon may need a moment to stand after its disk was full
	userRecoveryWait(ctx, t, "the desktop's folder after its disk had room again", func() (bool, error) {
		if output, err := self.onDesktop.try(ctx, "pull", "--no-edit", "--no-rebase", "origin", "main"); err != nil {
			return false, fmt.Errorf("git pull: %w\n%s", err, output)
		}
		return true, nil
	})
	if err := self.onDesktop.land(ctx); err != nil {
		t.Fatalf("the desktop's draft after its disk had room again: %v", err)
	}
	self.level(ctx, t)
	if content, err := os.ReadFile(filepath.Join(self.onDesktop.dir, fromLaptop.path)); err != nil || !bytes.Equal(content, body) {
		t.Errorf("the desktop's folder has %d bytes of the laptop's photo: %v", len(content), err)
	}
	if content, err := os.ReadFile(filepath.Join(self.onLaptop.dir, fromDesktop.path)); err != nil || string(content) != "notes in "+fromDesktop.path+"\n" {
		t.Errorf("the laptop's folder has %q of the desktop's draft: %v", content, err)
	}
	for _, clone := range []*userStore1Clone{self.onLaptop, self.onDesktop} {
		clone.run(ctx, t, "fsck", "--strict")
	}
	self.together = append(self.together, fromLaptop, fromDesktop)
}

// The laptop is lost after its last write and before the desktop read it: the write was the laptop's to make, so the
// desktop takes it with the laptop's name on it, and the laptop writes nothing more.
func (self *userStore2Folder) revokeBetween(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.world.Laptop
	last := &userStore1Commit{deviceName: laptop.Name, path: "last.txt", message: "The laptop's last note"}
	self.onLaptop.commit(ctx, t, last.path, "notes in "+last.path+"\n", last.message)
	self.onLaptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	wrote := self.onLaptop.head(ctx, t)
	self.together = append(self.together, last)

	revoking := self.desktop.Terminal(ctx, t, "devices", "revoke", laptop.Binding.SidecarId.String())
	if screen := revoking.Await("Revoke it? [y/N] "); !strings.Contains(screen, laptop.Binding.SidecarId.String()) {
		t.Fatalf("the desktop asks about another device: %q", screen)
	}
	revoking.Answer("yes")
	revoking.Finish()

	self.onDesktop.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
	if head := self.onDesktop.head(ctx, t); head != wrote {
		t.Errorf("the desktop stands at %s after the laptop's last write %s", head, wrote)
	}
	var file *sdk.SidecarBytes
	userRecoveryWait(ctx, t, "the laptop's last note on the phone", func() (bool, error) {
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		self.world.Phone.app.GetEvs().ReadHead(self.repoId, last.path, callback)
		file = userStoreAwait(ctx, t, "read the laptop's last note", result)
		return file != nil && file.Ok, fmt.Errorf("the phone answers %+v", file)
	})
	if string(file.Data) != "notes in "+last.path+"\n" ||
		file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptop.Binding.SidecarId.String() {
		t.Error("the phone does not open the laptop's last note as the laptop's")
	}

	const late = "Write after the laptop was lost"
	self.onLaptop.commit(ctx, t, "late.txt", "written by a lost laptop\n", late)
	output, err := self.onLaptop.try(ctx, "push", "origin", "HEAD:refs/heads/main")
	t.Logf("what git says to a revoked laptop that pushes: %v\n%s", err, output)
	if err == nil {
		t.Error("a revoked laptop pushed to the folder")
	}
	self.closing.Effects().Refused("commit", late)
	self.onDesktop.run(ctx, t, "fetch", "origin")
	if head := self.onDesktop.run(ctx, t, "rev-parse", "origin/main"); head != wrote {
		t.Errorf("the folder moved to %s after the laptop was lost", head)
	}
}

// Hands the close both machines' files and commits, and the phone's reading of them.
func (self *userStore2Folder) arrangeFolderClose(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, world := self.closing, self.world
	core := world.Phone.app.Core()
	effects := closing.Effects()
	outlineMessages := []string{}
	for _, outline := range self.outlines {
		outlineMessages = append(outlineMessages, outline.message)
	}
	// the losing machine's outline is in main's history too, beside the winner's
	for _, message := range append(outlineMessages, "Rewrite the outline on the "+self.kept.deviceName, "Leave a note from the agent", "evs_delete") {
		effects.Did("commit", message)
	}
	for _, commit := range self.together {
		effects.Did("commit", commit.message)
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := self.onDesktop.try(ctx, "log", "origin/main", "--no-merges", "--format=%s")
		return strings.Split(strings.TrimSpace(output), "\n"), err
	})
	repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	screens := closing.Screens()
	screens.Reads("phone", "outlines", func(ctx context.Context) (string, error) {
		var content strings.Builder
		for _, path := range []string{self.fileName, self.kept.path} {
			if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content); err != nil {
				return content.String(), err
			}
		}
		return content.String(), nil
	})
	screens.Says("phone", "outlines", self.outlines[0].path, self.kept.message)
	screens.Reads(self.desktop.Name, "older outline", func(ctx context.Context) (string, error) {
		return self.onDesktop.try(ctx, "log", "-p", "--format=%s", "--", self.fileName)
	})
	screens.Says(self.desktop.Name, "older outline", strings.TrimSpace(self.outlines[1].path))

	files := []*caseRepoFile{{repo: repo, path: self.fileName}, {repo: repo, path: self.kept.path, versions: []*caseFileWrite{{deviceName: self.kept.deviceName, byteCount: len(self.kept.message)}}}}
	for _, outline := range self.outlines {
		files[0].versions = append(files[0].versions, &caseFileWrite{deviceName: outline.deviceName, byteCount: len(outline.path)})
	}
	for _, commit := range self.together {
		files = append(files, &caseRepoFile{repo: repo, path: commit.path, versions: []*caseFileWrite{{deviceName: commit.deviceName}}})
	}
	laptop, desktop := world.Laptop, self.desktop
	deviceNames := map[sidecar.Id]string{
		laptop.Binding.SidecarId: laptop.Name, desktop.Binding.SidecarId: desktop.Name, core.Identity().SidecarId: "phone",
	}
	statements, first := []string{}, userStore1Owner
	shares := []string{"repo_create by " + laptop.Name, "repo_grant by " + laptop.Name}
	if world.Nas != nil {
		first = world.Nas.Name
		deviceNames[world.Nas.Binding.SidecarId] = first
		statements = append(statements, "indexer_set by "+first)
	} else {
		deviceNames[world.Owner.Sidecar().Identity().SidecarId] = first
		// the SSH key of serveOverSsh's other machine
		shares = append(shares, "key_register by "+first)
	}
	statements = append(statements, "sidecar_admit by "+first, "sidecar_admit by "+first, "sidecar_admit by "+first)
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: world.Nas != nil, deviceNames: deviceNames, files: files,
		statements: append(append(statements, shares...), "repo_create by phone", "repo_grant by phone", "sidecar_revoke by "+desktop.Name),
	})
	closing.Surprises().Expect("a full disk is an error of the desktop's own daemon", sidecartest.CaseSurpriseAlarm, "no space left on device", 0, 64)
}
