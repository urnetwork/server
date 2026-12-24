//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	// a large file of the case, past what a commit carries inline, so each one has objects of its own in the store
	userStore3PruneByteCount = 256 << 10
	// The prune's window, 30 days in place of which the case has to wait out: the machine that prunes takes it, and every
	// other device of hers is a stock `ur` with the shipped one.
	userStore3PruneWindow = 2 * time.Minute
	// the latest a due prune may take to run and say so
	userStore3PruneMost = 90 * time.Second
	// the latest a daemon just started may take to know its mounts and what the platform says
	userStore3StatusMost = 3 * time.Minute
)

// STORE-3's large files after the import: the ones no commit needs any more give their room back, by themselves. Dana
// pushes large files from her laptop and her desktop with stock git and Git LFS, and stops using some. Past the window
// the daily prune removes the one file nothing needs. What a branch's tip needs stays, as does what a stash that her
// desktop pushed as a branch needs, its staged and untracked files among it, and what a commit pushed within the window
// needs, though no branch holds it any more. The file's bytes leave the store, a second start the same day prunes
// nothing, a clone made afterwards is whole, and `ur status` on her laptop tells of the prune.
//
// `ur` keeps the shipped window and hour, which no case can wait for, so the prune under test runs on Dana's app, by the
// same host `ur daemon` binds (sidecar.BindLfsPrunes) with a shorter window.
func TestE2eUserStore3LfsPrune(t *testing.T) {
	run := newUserVariantRun(t, "STORE-3", userVariantHosted, userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	closing := newCaseClose(t, "STORE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = true, true
		settings.ClockGuarded = []string{userVariantNas}
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(core *sidecar.SidecarSettings) {
				core.Evs.LfsPruneWindow, core.Evs.LfsPruneWindowFloor = userStore3PruneWindow, userStore3PruneWindow
				// due from the day's second second, so at its first round
				prunes := sidecar.DefaultEvsLfsPruneHostSettings()
				prunes.DeviceStart, prunes.StartSpan, prunes.PlanInterval = time.Second, time.Second, time.Second
				prunes.RetryMinWait, prunes.RetryMaxWait = time.Second, 5*time.Second
				core.EvsLfsPrunes = prunes
			})
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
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
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		journey := &userStore3Prune{closing: closing, files: map[string]*userStore3PruneFile{}, userStore1Journey: &userStore1Journey{
			world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), holder: world.Nas, author: "Dana Fieldrecordist", fileName: "takes.raw",
		}}
		journey.desktop = world.AddNative(ctx, t, userStore1Desktop)
		if world.Nas != nil {
			world.Nas.TurnOnFormat2(ctx, t, userFormat2Purge)
		}
		awaitUserFormat2(ctx, t, "the phone", world.Phone.app.Core())

		journey.record(ctx, t)
		journey.stashOnDesktop(ctx, t)
		journey.waitOutTheWindow(ctx, t)
		journey.pushWithinTheWindow(ctx, t)
		journey.prune(ctx, t)
		journey.cloneAfterwards(ctx, t)
		journey.readTheStatus(ctx, t)
		if journey.outage != nil {
			run.AddFaults(journey.outage.Stop())
		}
		journey.arrangePruneClose(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The repo of large files and what became of them.
type userStore3Prune struct {
	*userStore1Journey
	closing *caseClose
	// the laptop's folder
	onLaptop *userStore1Clone
	// the large files' contents by their part in the case
	files map[string]*userStore3PruneFile
	// the laptop's first commit, which holds every file it recorded
	first string
	// the stash the desktop pushed
	stash string
	// when the last file whose age counts was stored
	storedAt time.Time
	// what Dana's app said of the prune, last
	said string
	// evs away for a moment, nil without chaos
	outage *userVariantFaultRun
}

// One large file's content.
type userStore3PruneFile struct {
	body   []byte
	digest string
}

// The content of a file by its part in the case, made on first use.
func (self *userStore3Prune) file(t testing.TB, part string) *userStore3PruneFile {
	t.Helper()
	if file := self.files[part]; file != nil {
		return file
	}
	body := make([]byte, userStore3PruneByteCount)
	if _, err := rand.NewChaCha8([32]byte{38, byte(self.run.Seed), byte(len(self.files))}).Read(body); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	self.files[part] = &userStore3PruneFile{body: body, digest: hex.EncodeToString(digest[:])}
	return self.files[part]
}

// Writes the content of part at path in dir.
func (self *userStore3Prune) write(t testing.TB, dir string, path string, part string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, path), self.file(t, part).body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Holds the file at path in dir to the content of part.
func (self *userStore3Prune) requireFile(t testing.TB, what string, dir string, path string, part string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if digest := sha256.Sum256(body); hex.EncodeToString(digest[:]) != self.file(t, part).digest {
		t.Errorf("%s: %s has %d bytes that are not the recording: %.80q", what, path, len(body), body)
	}
}

func (self *userStore3Prune) url() string {
	return "ur://" + self.world.NetworkId().String() + "/id:" + self.repoId.String()
}

// The laptop records four files, then stops using three of them.
func (self *userStore3Prune) record(ctx context.Context, t testing.TB) {
	t.Helper()
	world, laptop := self.world, self.world.Laptop
	var err error
	if self.repoId, err = sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		world.Phone.app.GetEvs().CreateRepo("general", "Recordings", false, callback)
	})); err != nil {
		t.Fatal(err)
	}
	world.Grant(ctx, t, self.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	// who may delete a shared branch
	laptop.AwaitConfig(ctx, t, world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: self.repoId.Bytes(), SidecarId: laptop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	}))
	self.awaitRepo(ctx, t, laptop)
	dir := t.TempDir()
	self.onLaptop = &userStore1Clone{journey: self.userStore1Journey, native: laptop, userStartReturnGit: self.gitIn(laptop, dir)}
	self.onLaptop.run(ctx, t, "init", "--quiet", "--object-format=sha1", "--initial-branch=main")
	if output, err := laptop.run(ctx, "mount", "add", dir, "--repo="+self.repoId.String()); err != nil {
		t.Fatalf("ur mount add on the laptop: %v\n%s", err, output)
	}
	for _, arguments := range [][]string{
		{"remote", "add", "origin", self.url()}, {"config", "user.name", self.author}, {"config", "user.email", "dana@people.example"},
		{"lfs", "install", "--local"}, {"lfs", "track", "*.raw"},
	} {
		self.onLaptop.run(ctx, t, arguments...)
	}
	for path, part := range map[string]string{"unneeded.raw": "unneeded", self.fileName: "tip", "again.raw": "again", "late.raw": "late"} {
		self.write(t, dir, path, part)
	}
	self.onLaptop.run(ctx, t, "add", "--", ".")
	self.onLaptop.run(ctx, t, "commit", "--quiet", "-m", "Add the recordings")
	self.first = self.onLaptop.head(ctx, t)
	// a store takes large files once this device has heard that format 2 is on
	userRecoveryWait(ctx, t, "the laptop's first push of large files", func() (bool, error) {
		output, err := self.onLaptop.try(ctx, "push", "origin", "HEAD:refs/heads/main")
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, output)
		}
		return err == nil, err
	})
	self.onLaptop.run(ctx, t, "rm", "--quiet", "unneeded.raw", "again.raw", "late.raw")
	self.onLaptop.run(ctx, t, "commit", "--quiet", "-m", "Keep one recording")
	self.onLaptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
}

// The desktop stashes a staged change, a later one beside it and a file it never added, and pushes the stash as a branch
// for the laptop to pick up.
func (self *userStore3Prune) stashOnDesktop(ctx context.Context, t testing.TB) {
	t.Helper()
	self.awaitRepo(ctx, t, self.desktop)
	clone := self.clone(ctx, t, self.desktop)
	clone.run(ctx, t, "lfs", "install", "--local")
	clone.run(ctx, t, "lfs", "pull")
	self.requireFile(t, "the desktop's clone", clone.dir, self.fileName, "tip")
	self.write(t, clone.dir, self.fileName, "staged")
	clone.run(ctx, t, "add", "--", self.fileName)
	self.write(t, clone.dir, self.fileName, "stashed")
	self.write(t, clone.dir, "sketch.raw", "untracked")
	clone.run(ctx, t, "stash", "push", "--quiet", "--include-untracked", "-m", "Half a mix")
	self.stash = clone.run(ctx, t, "rev-parse", "stash@{0}")
	clone.run(ctx, t, "push", "origin", self.stash+":refs/heads/stash/desktop")
	self.storedAt = time.Now()
}

// Everything stored so far grows older than the window.
func (self *userStore3Prune) waitOutTheWindow(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-time.After(time.Until(self.storedAt.Add(userStore3PruneWindow + time.Second))):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// Two commits of the window that no branch keeps: one the laptop makes and takes back, and one it made days ago on a
// branch that it pushes now and deletes. Each needs a file stored long before, and no push stores or touches it again.
func (self *userStore3Prune) pushWithinTheWindow(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.onLaptop
	if self.run.Chaos {
		self.outage = self.world.Ingress.AddFault(userVariantFault{Device: self.world.Laptop.Name, Service: "evs", Status: http.StatusServiceUnavailable, Count: 3})
	}
	before := laptop.head(ctx, t)
	self.write(t, laptop.dir, "again.raw", "again")
	laptop.run(ctx, t, "add", "--", "again.raw")
	laptop.run(ctx, t, "commit", "--quiet", "-m", "Use a recording again")
	// without Git LFS's own hook, which would send the file again
	laptop.run(ctx, t, "push", "--no-verify", "origin", "HEAD:refs/heads/main")
	laptop.run(ctx, t, "rm", "--quiet", "again.raw")
	laptop.run(ctx, t, "commit", "--quiet", "-m", "Take the recording out again")
	laptop.run(ctx, t, "push", "--no-verify", "origin", "HEAD:refs/heads/main")

	laptop.run(ctx, t, "switch", "--quiet", "--detach", before)
	self.write(t, laptop.dir, "late.raw", "late")
	laptop.run(ctx, t, "add", "--", "late.raw")
	dated := *laptop.userStartReturnGit
	at := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	dated.env = append(append([]string(nil), dated.env...), "GIT_COMMITTER_DATE="+at, "GIT_AUTHOR_DATE="+at)
	dated.run(ctx, t, "commit", "--quiet", "-m", "An idea from the train")
	laptop.run(ctx, t, "push", "--no-verify", "origin", "HEAD:refs/heads/late")
	laptop.run(ctx, t, "push", "--no-verify", "origin", ":refs/heads/late")
	laptop.run(ctx, t, "switch", "--quiet", "main")
}

// The repo's content objects in the store and their bytes: in the hosted segment cluster, or in the NAS's own folder.
func (self *userStore3Prune) stored(ctx context.Context, t testing.TB) map[string]int64 {
	t.Helper()
	stored := map[string]int64{}
	repoKey := sidecar.EvsKeyId(sidecar.Id(self.repoId.Bytes()))
	if nas := self.world.Nas; nas != nil {
		paths, err := filepath.Glob(filepath.Join(nas.dir, "ur", "s5", "store", "*", "seg", repoKey, "*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			// one the purge took since the listing is gone
			if info, err := os.Stat(path); err == nil {
				stored[path] = info.Size()
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		return stored
	}
	cluster, err := self.world.World.T3().Host().Blobs.SegmentCluster()
	if err != nil {
		t.Fatal(err)
	}
	objects, more, err := cluster.List(ctx, "seg/"+repoKey+"/", "", 256)
	if err != nil || more {
		t.Fatalf("list the repo's objects: %v (more=%t)", err, more)
	}
	for _, object := range objects {
		stored[object.Key] = object.ByteCount
	}
	return stored
}

// What a prune's status line says of the case's repo.
var userStore3PruneLine = regexp.MustCompile(`removed (\d+) of (\d+) objects \(([^)]+)\), (\d+) needed, (\d+) newer than`)

// The day's prune on Dana's app, whose mount holds every branch: one file goes, six stay, and its bytes leave the store.
// Bound again, as after a restart, it runs no second time that day.
func (self *userStore3Prune) prune(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.world.Phone.app.Core()
	state := t.TempDir()
	runner, err := sidecar.NewEvsGitRunner(ctx, self.git, state, sidecar.DefaultEvsSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := sidecar.NewEvsMounts(core.EvsClient(), state, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mounts.Add(ctx, sidecar.Id(self.repoId.Bytes()), &sidecar.EvsMountArgs{AgentLabel: "Dana"}); err != nil {
		t.Fatal(err)
	}
	before := self.stored(ctx, t)
	bind := func() context.CancelFunc {
		bound, end := context.WithCancel(ctx)
		if err := core.BindLfsPrunes(bound, func() (*sidecar.EvsClient, error) { return core.EvsClient(), nil }); err != nil {
			t.Fatal(err)
		}
		return end
	}
	line := func() string {
		lines, err := core.LfsPruneStatusLines()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	look := time.NewTicker(200 * time.Millisecond)
	defer look.Stop()
	end, startedAt := bind(), time.Now()
	said := ""
	for !userStore3PruneLine.MatchString(said) {
		if said = line(); userStore3PruneMost < time.Since(startedAt) {
			t.Fatalf("the day's prune has not run: %q", said)
		}
		select {
		case <-look.C:
		case <-ctx.Done():
			t.Fatalf("the day's prune: %v, %q", ctx.Err(), said)
		}
	}
	prunedBy := time.Now()
	self.said = said
	t.Logf("STORE-3 %s", said)
	if counts := userStore3PruneLine.FindStringSubmatch(said); counts[1] != "1" || counts[2] != "7" || counts[4] != "6" || counts[5] != "0" ||
		!strings.Contains(said, self.repoId.String()) || strings.Contains(said, ".raw") || strings.Contains(said, "refused") {
		t.Errorf("the prune of one file in seven says %q", said)
	}

	end()
	end = bind()
	defer end()
	for again := time.Now().Add(5 * time.Second); time.Now().Before(again); {
		if now := line(); now != "" && now != said {
			t.Fatalf("the same day after a restart: %q, before it %q", now, said)
		}
		<-look.C
	}
	if now := line(); now != said {
		t.Errorf("a restart forgot the day's prune: %q, want %q", now, said)
	}

	for {
		gone, goneByteCount := 0, int64(0)
		after := self.stored(ctx, t)
		for key, byteCount := range before {
			if _, stands := after[key]; !stands {
				gone += 1
				goneByteCount += byteCount
			}
		}
		if userStore3PruneByteCount <= goneByteCount {
			since := time.Since(prunedBy)
			t.Logf("STORE-3 %d objects of %d bytes left the store within %s of the prune", gone, goneByteCount, since.Round(time.Second))
			if 2*userStore3PruneByteCount <= goneByteCount {
				t.Errorf("the prune of one file of %d bytes took %d bytes out of the store", userStore3PruneByteCount, goneByteCount)
			}
			return
		}
		if userStore2PurgeMost < time.Since(prunedBy) {
			t.Fatalf("%d bytes of the pruned file's %d left the store in %s", goneByteCount, userStore3PruneByteCount, time.Since(prunedBy))
		}
		select {
		case <-look.C:
		case <-ctx.Done():
			t.Fatalf("the pruned file's bytes: %v", ctx.Err())
		}
	}
}

// A clone the desktop makes now is whole: its tip, the desktop's stash with its staged and untracked files, and the first
// commit's recordings, of which the unneeded one alone is left as Git LFS's pointer.
func (self *userStore3Prune) cloneAfterwards(ctx context.Context, t testing.TB) {
	t.Helper()
	parent := t.TempDir()
	self.gitIn(self.desktop, parent).run(ctx, t, "clone", "--quiet", self.url(), "afterwards")
	clone := &userStore1Clone{journey: self.userStore1Journey, native: self.desktop, userStartReturnGit: self.gitIn(self.desktop, filepath.Join(parent, "afterwards"))}
	clone.run(ctx, t, "config", "user.name", self.author)
	clone.run(ctx, t, "config", "user.email", "dana@people.example")
	clone.run(ctx, t, "lfs", "install", "--local")
	clone.run(ctx, t, "lfs", "pull")
	clone.run(ctx, t, "fsck", "--full", "--strict")
	clone.run(ctx, t, "lfs", "fsck")
	self.requireFile(t, "the new clone's tip", clone.dir, self.fileName, "tip")

	clone.run(ctx, t, "stash", "apply", "--quiet", "--index", self.stash)
	self.requireFile(t, "the stash", clone.dir, self.fileName, "stashed")
	self.requireFile(t, "the stash's untracked file", clone.dir, "sketch.raw", "untracked")
	clone.run(ctx, t, "checkout-index", "--prefix=staged/", "--", self.fileName)
	self.requireFile(t, "the stash's staged file", filepath.Join(clone.dir, "staged"), self.fileName, "staged")
	clone.run(ctx, t, "reset", "--quiet", "--hard")
	clone.run(ctx, t, "clean", "--quiet", "--force", "-d")

	clone.run(ctx, t, "-c", "lfs.skipdownloaderrors=true", "checkout", "--quiet", "--detach", self.first)
	for path, part := range map[string]string{self.fileName: "tip", "again.raw": "again", "late.raw": "late"} {
		self.requireFile(t, "the first commit", clone.dir, path, part)
	}
	if pointer, err := os.ReadFile(filepath.Join(clone.dir, "unneeded.raw")); err != nil || !strings.Contains(string(pointer), "oid sha256:"+self.file(t, "unneeded").digest) {
		t.Errorf("the pruned recording is %d bytes and not Git LFS's pointer to it: %v", len(pointer), err)
	}
}

// `ur status` on the laptop, whose own daemon prunes at the shipped hour: the repo's prune with when it runs next, or
// what it did where that hour is past, and no file's name.
func (self *userStore3Prune) readTheStatus(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.world.Laptop
	laptop.Stop()
	laptop.Start(ctx, t)
	laptop.AwaitStorage(ctx, t, self.world.mode())
	head := "git-lfs prune: repo " + self.repoId.String() + ": "
	said, output := "", ""
	var err error
	// the daemon looks at its mounts once a minute, and a run it began before the platform answered it is tried again
	for lookUntil := time.Now().Add(userStore3StatusMost); said == "" || strings.Contains(said, "refused"); {
		if lookUntil.Before(time.Now()) {
			t.Fatalf("ur status tells of no git-lfs prune that waits or ran: %v\n%s\n%s", err, output, laptop.recentLogs())
		}
		output, err = laptop.run(ctx, "status")
		for line := range strings.Lines(output) {
			// the last of the repo's lines is the newest word
			if strings.HasPrefix(line, head) {
				said = strings.TrimSpace(line)
			}
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			t.Fatalf("ur status: %v\n%s", ctx.Err(), output)
		}
	}
	t.Logf("STORE-3 %s", said)
	ran := userStore3PruneLine.FindStringSubmatch(said)
	if waits := strings.HasPrefix(said, head+"not run yet; next "); !waits && (ran == nil || ran[1] != "0") || strings.Contains(output, ".raw") {
		t.Errorf("ur status says %q of the laptop's prune", said)
	}
}

// What the shared close reads: each push once and by the device that made it, and the recordings' bytes in the ledger.
func (self *userStore3Prune) arrangePruneClose(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, world, laptop, desktop := self.closing, self.world, self.world.Laptop, self.desktop
	core := world.Phone.app.Core()
	repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	effects := closing.Effects()
	for _, message := range []string{"Add the recordings", "Keep one recording", "Use a recording again", "Take the recording out again"} {
		effects.Did("commit", message)
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := self.onLaptop.try(ctx, "log", "origin/main", "--format=%s")
		return strings.Split(strings.TrimSpace(output), "\n"), err
	})
	// the commits' words and their author are the person's, on her own computers and on no server
	capture := world.World.T3().Net().Capture()
	words := []string{self.author, "Use a recording again", "Take the recording out again"}
	for _, word := range words {
		closing.Plant(capture, "commit", word)
	}
	screens := closing.Screens()
	screens.Showed(laptop.Name, "log", self.onLaptop.run(ctx, t, "log", "--format=%an%n%s", "origin/main"))
	screens.Says(laptop.Name, "log", words...)
	screens.Showed("phone", "git-lfs prune", self.said)
	screens.Says("phone", "git-lfs prune", "removed 1 of 7 objects")
	deviceNames := map[sidecar.Id]string{
		laptop.Binding.SidecarId: laptop.Name, desktop.Binding.SidecarId: desktop.Name, core.Identity().SidecarId: "phone",
	}
	statements, first := []string{}, userStore1Owner
	if world.Nas != nil {
		first = world.Nas.Name
		deviceNames[world.Nas.Binding.SidecarId] = first
		statements = append(statements, "indexer_set by "+first)
	} else {
		deviceNames[world.Owner.Sidecar().Identity().SidecarId] = first
	}
	statements = append(statements, "sidecar_admit by "+first, "sidecar_admit by "+first, "sidecar_admit by "+first,
		"repo_create by phone", "repo_grant by phone", "repo_admin by phone")
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: world.Nas != nil, deviceNames: deviceNames,
		files: []*caseRepoFile{
			{repo: repo, path: self.fileName, versions: []*caseFileWrite{{deviceName: laptop.Name, byteCount: 7 * userStore3PruneByteCount}}},
			{repo: repo, path: ".gitattributes", versions: []*caseFileWrite{{deviceName: laptop.Name}}},
		},
		statements: statements,
	})
}
