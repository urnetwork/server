//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-3: what stops a prune between its reading and its first removal, and that it comes to it again.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// a window as short as the pushes before it allow: what refuses a prune has nothing to do with it
	userStore3RefuseWindow = 20 * time.Second
	// how far the app's clock is set ahead, past the 5 minutes a prune allows
	userStore3RefuseClockAhead = 6 * time.Minute
	// the latest a held or refused prune may take to say so, each try at most 5 seconds after the last
	userStore3RefuseMost = 60 * time.Second
	// the most times the app's device is suspended for its status to be read in time
	userStore3SuspendMost = 3
)

// STORE-3's prune where something changes after it has read everything and before it removes the first file: Dana locks
// the repo's versions, her first device suspends the one that prunes, and that one's clock jumps ahead. Each time nothing
// is removed, the status says why, and the day stays open: with the reason gone the prune comes to its removal again,
// and with the clock set right and the app started again the same day's prune runs.
func TestE2eUserStore3LfsPruneRefuses(t *testing.T) {
	run := newUserVariantRun(t, "STORE-3", userVariantHosted)
	runUserStore3Prune(t, run, userStore3RefuseWindow, func(ctx context.Context, t testing.TB, journey *userStore3Prune) {
		// the laptop's first push of the recordings is refused, or its answer lost
		disturbed := run.DisturbDevice(t, journey.world, 0, 1, userVariantPushOf(journey.world.Laptop.Name))
		journey.record(ctx, t)
		disturbed()
		journey.waitOutTheWindow(ctx, t)
		journey.refuseEachReason(ctx, t)
		journey.arrangeRefuseClose(ctx, t)
	})
}

// The four files the laptop recorded, three of which nothing needs, and the prune that each reason stops.
func (self *userStore3Prune) refuseEachReason(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	self.mountOnPhone(ctx, t)
	before := slices.Sorted(maps.Keys(self.stored(ctx, t)))
	barriers := world.World.T3().Net().Barriers()
	site := sidecartest.BarrierSite("evs.lfs.prune.remove", sidecar.EvsKeyId(sidecar.Id(self.repoId.Bytes())))
	hold := func() {
		t.Helper()
		if err := barriers.Arm(site, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	// the prune has read what it goes by and is about to remove three files
	awaitHeld := func(what string) {
		t.Helper()
		held, cancel := context.WithTimeout(ctx, userStore3RefuseMost)
		defer cancel()
		if err := barriers.AwaitHeld(held, site, ""); err != nil {
			t.Fatalf("%s: no prune came to its removal: %v, %q", what, err, self.line(ctx, t))
		}
	}
	look := time.NewTicker(200 * time.Millisecond)
	defer look.Stop()
	awaitLine := func(what string, says func(line string) bool) string {
		t.Helper()
		for lookUntil := time.Now().Add(userStore3RefuseMost); ; {
			line := self.line(ctx, t)
			if says(line) {
				t.Logf("STORE-3 %s: %s", what, line)
				return line
			}
			if lookUntil.Before(time.Now()) {
				t.Fatalf("%s: the status says %q", what, line)
			}
			select {
			case <-look.C:
			case <-ctx.Done():
				t.Fatalf("%s: %v, %q", what, ctx.Err(), line)
			}
		}
	}
	says := func(line string, reason error) bool {
		return strings.Contains(line, "refused") && strings.Contains(line, "nothing removed: "+reason.Error())
	}
	keepsAll := func(what string) {
		t.Helper()
		if after := slices.Sorted(maps.Keys(self.stored(ctx, t))); !slices.Equal(after, before) {
			t.Fatalf("%s: the store holds %d objects, and held %d", what, len(after), len(before))
		}
	}
	// lets the held prune go on to its removal
	release := func() {
		t.Helper()
		if err := barriers.Release(site); err != nil {
			t.Fatal(err)
		}
	}
	// lets it go on, and reason stops it
	refused := func(what string, reason error) {
		t.Helper()
		release()
		awaitLine(what, func(line string) bool { return says(line, reason) })
		keepsAll(what)
	}
	hold()
	end := self.bind(ctx, t)
	awaitHeld("nothing in the way")
	lock := func(lock protocol.RepoVersioningLock) {
		t.Helper()
		world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_VERSIONING, &protocol.RepoVersioning{RepoId: self.repoId.Bytes(), Lock: lock})
	}
	lock(protocol.RepoVersioningLock_REPO_VERSIONING_LOCK_LOCKED)
	refused("the repo locked", sidecar.ErrEvsLfsPruneLocked)

	hold()
	lock(protocol.RepoVersioningLock_REPO_VERSIONING_LOCK_UNLOCKED)
	awaitHeld("the repo unlocked")
	// The refusal's line stands until the device's next round, a few seconds later, which names no repo the device may not
	// write. The reason is kept with the repo's prunes and is told again with the suspension lifted, until another prune
	// ends. On a host that stands still for seconds a look can miss both, and the device is suspended once more.
	for told, tries := false, 0; !told; tries++ {
		if tries == userStore3SuspendMost {
			t.Fatalf("the device was suspended %d times, and its status never said why it pruned nothing: %q", tries, self.line(ctx, t))
		}
		lift := self.suspendPhone(ctx, t)
		release()
		line := awaitLine("the device suspended", func(line string) bool { return line == "" || says(line, sidecar.ErrEvsLfsPruneNoWriter) })
		keepsAll("the device suspended")
		hold()
		lift()
		awaitHeld("the suspension lifted")
		told = line != "" || says(self.line(ctx, t), sidecar.ErrEvsLfsPruneNoWriter)
	}
	self.clock.offset.Store(int64(userStore3RefuseClockAhead))
	// a statement the platform answers, which tells the app the platform's time
	world.Grant(ctx, t, self.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	refused("the clock 6 minutes ahead", sidecar.ErrEvsLfsPruneClock)

	end()
	self.clock.offset.Store(0)
	self.reopenPhone(ctx, t)
	self.mountOnPhone(ctx, t)
	defer self.bind(ctx, t)()
	self.said = awaitLine("the clock set right", func(line string) bool {
		return userStore3PruneLine.MatchString(line) && !strings.Contains(line, "refused")
	})
	if counts := userStore3PruneLine.FindStringSubmatch(self.said); counts[1] != "3" || counts[2] != "4" || counts[4] != "1" {
		t.Errorf("the prune of three files in four says %q", self.said)
	}
}

// Dana's first device suspends the app's, which has heard of it by then. The answer lifts the suspension.
func (self *userStore3Prune) suspendPhone(ctx context.Context, t testing.TB) func() {
	t.Helper()
	world, core := self.world, self.world.Phone.app.Core()
	phoneId, suspendId := core.Identity().SidecarId, make([]byte, 16)
	if _, err := rand.Read(suspendId); err != nil {
		t.Fatal(err)
	}
	suspended, err := world.Network.FileStatement(ctx, world.Owner, bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{Subject: phoneId.Bytes(), SuspendId: suspendId})
	if err != nil {
		t.Fatalf("suspend the device that prunes: %v", err)
	}
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.WaitFor(ctx, suspended.GetVersion()); err != nil {
		t.Fatalf("the suspended device hears of it: %v", err)
	}
	return func() {
		t.Helper()
		if _, err := world.Network.FileStatement(ctx, world.Owner, bridge.SignedType_SIGNED_UNSUSPEND, &bridge.Unsuspend{Subject: phoneId.Bytes(), SuspendId: suspendId}); err != nil {
			t.Fatalf("lift the suspension: %v", err)
		}
	}
}

// Dana quits the app and opens it again.
func (self *userStore3Prune) reopenPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	phone := self.world.Phone
	if err := phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("quit the app: %v", err)
	}
	phone.app = nil
	phone.app = self.world.Settings.OpenApp(t, phone)
	userVariantResult(ctx, t, "unlock the app opened again", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	self.world.StandPhone(ctx, t)
	awaitUserFormat2(ctx, t, "the reopened app", phone.app.Core())
}

// What the shared close reads of the case: the laptop's two pushes, and what each device signed.
func (self *userStore3Prune) arrangeRefuseClose(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, world, laptop := self.closing, self.world, self.world.Laptop
	core := world.Phone.app.Core()
	repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	effects := closing.Effects()
	for _, message := range []string{"Add the recordings", "Keep one recording"} {
		effects.Did("commit", message)
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := self.onLaptop.try(ctx, "log", "origin/main", "--format=%s")
		return strings.Split(strings.TrimSpace(output), "\n"), err
	})
	capture := world.World.T3().Net().Capture()
	closing.Plant(capture, "commit", self.author)
	screens := closing.Screens()
	screens.Showed(laptop.Name, "log", self.onLaptop.run(ctx, t, "log", "--format=%an%n%s", "origin/main"))
	screens.Says(laptop.Name, "log", self.author, "Keep one recording")
	screens.Showed("phone", "git-lfs prune", self.said)
	screens.Says("phone", "git-lfs prune", "removed 3 of 4 objects")
	first := userStore1Owner
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(),
		deviceNames: map[sidecar.Id]string{
			laptop.Binding.SidecarId: laptop.Name, self.desktop.Binding.SidecarId: self.desktop.Name, core.Identity().SidecarId: "phone",
			world.Owner.Sidecar().Identity().SidecarId: first,
		},
		files: []*caseRepoFile{
			{repo: repo, path: self.fileName, versions: []*caseFileWrite{{deviceName: laptop.Name, byteCount: 4 * userStore3PruneByteCount}}},
			{repo: repo, path: ".gitattributes", versions: []*caseFileWrite{{deviceName: laptop.Name}}},
		},
		statements: []string{
			"sidecar_admit by " + first, "sidecar_admit by " + first, "sidecar_admit by " + first,
			"repo_create by phone", "repo_grant by phone", "repo_admin by phone", "repo_versioning by phone", "repo_versioning by phone",
			"suspend by " + first, "unsuspend by " + first, "repo_grant by phone",
		},
	})
}
