//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// ur's two questions before a purge, and the size it prints with each.
const (
	userOffLossQuestion    = "of the network's data, for good? [y/N] "
	userOffSignOutQuestion = "sign instance default out of every network, remove its clients and delete all of its state? [y/N] "
)

var (
	userOffLossSize = regexp.MustCompile(`Delete the 1 store\(s\) this device holds, ([0-9.]+ (?:bytes|[KMG]iB)) of the network's data, for good\?`)
	userOffPlanSize = regexp.MustCompile(`(?m)^Data: (\S+) \([0-9.]+[KMG]\), (kept unless deletion is approved|deleted after this device signs out)\.$`)
)

// `ur approve device` on the device that holds the network's store, up to its question: the number and the yes.
func (self *userOffComputer) Approve(ctx context.Context, t testing.TB, sidecarId string) (string, func()) {
	t.Helper()
	approving := self.Open(ctx, t, "ur", "approve", "device", sidecarId)
	self.Expect(ctx, t, approving, "[y/N] ")
	return userVariantNumber(t, approving.Screen()), func() {
		self.Type(t, approving, "yes")
		self.Finish(ctx, t, approving, 0)
	}
}

// Makes a repo of a folder of the person's, which then is in the store the computer holds and nowhere else.
func (self *userOffComputer) MakeRepo(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	folder := self.Home() + "/" + name
	self.Do(ctx, t, 0, "git", "init", "--quiet", "--initial-branch=main", folder)
	screen := self.At(ctx, t, 0, []string{"ur", "mount", "add", folder}, userOffAnswer{"[y/N] ", "yes"})
	if !strings.Contains(screen, " is mounted for "+folder) {
		t.Fatalf("%s: ur mount add made no repo of %s:\n%s", self.Name, folder, screen)
	}
}

// Joins the computer to the store holder holds, a terminal open on each. Its own island stays on it until it moves.
func (self *userOffComputer) Join(ctx context.Context, t testing.TB, holder *userOffComputer) {
	t.Helper()
	joining := self.Open(ctx, t, "ur", "storage", "join")
	self.Expect(ctx, t, joining, "[y/N] ")
	screen := joining.Screen()
	named := userVariantApproveLine.FindStringSubmatch(screen)
	if named == nil || named[1] != self.Binding.SidecarId.String() {
		t.Fatalf("the %s's join does not name the command for the store's device: %q", self.Name, screen)
	}
	number, approve := holder.Approve(ctx, t, named[1])
	if shown := userVariantNumber(t, screen); shown != number {
		t.Fatalf("the %s shows %s and the %s %s", self.Name, shown, holder.Name, number)
	}
	approve()
	self.Type(t, joining, "yes")
	self.Finish(ctx, t, joining, 0)
	self.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// Installs ur again after an uninstall that kept the data: the same device, with nothing to sign in to.
func (self *userOffComputer) Reinstall(ctx context.Context, t testing.TB, mode sidecar.StorageMode) {
	t.Helper()
	if result, err := self.Install(ctx, self.World.release); err != nil {
		t.Fatalf("install ur again on the %s: %v\n%+v", self.Name, err, result)
	}
	self.Do(ctx, t, 0, "ur", "install-daemon")
	self.AwaitStorage(ctx, t, mode)
	if networks, err := self.networks(ctx); err != nil || networks[0].SidecarId == nil || *networks[0].SidecarId != self.Binding.SidecarId {
		t.Fatalf("the %s is another device after installing ur again: %+v %v", self.Name, networks, err)
	}
}

// The folder of the store the computer holds for the network.
func (self *userOffComputer) Store() string {
	return self.State() + "/store/" + self.World.NetworkId().String()
}

// Holds that everything of the data is still there: no file of the store's or the keychain's went.
func requireUserOffKept(t testing.TB, on *userOffComputer, before map[string]string) {
	t.Helper()
	after := userOffFiles(t, on, on.State(), nil)
	if !on.Exists(on.State()+"/keychain.ur") && !on.Exists(on.State()+"/sidecar.json") {
		t.Fatalf("%s: the data is gone", on.Name)
	}
	for _, name := range []string{on.State() + "/sidecar.json", on.Store()} {
		if _, had := before[name]; had {
			if _, there := after[name]; !there {
				t.Errorf("%s: %s is gone", on.Name, name)
			}
		}
	}
	// the data opens with it
	on.RequireKeys(t, 1)
}

// Holds that a screen names the data kept, by its folder and its size.
func requireUserOffKeptNamed(t testing.TB, on *userOffComputer, screen string) {
	t.Helper()
	_, kept, _ := strings.Cut(screen, "\nKept:\n")
	if !regexp.MustCompile(regexp.QuoteMeta(on.State()) + ` \([0-9.]+[KMG]\)`).MatchString(kept) {
		t.Errorf("%s: the summary does not name the data kept with its size:\n%s", on.Name, screen)
	}
}

// Takes ur and its data off the computer at a terminal: the plan names the store apart with its size, ur says what it
// holds and how to keep it, and only a typed yes to its loss and one to the sign-out delete it, with ur's item in the
// key store. args is uninstall.sh's, and answers the ones before ur's own questions.
func (self *userOffComputer) Purge(ctx context.Context, t testing.TB, args string, holds string, keep string, answers ...userOffAnswer) {
	t.Helper()
	execs := len(self.Execs())
	terminal := self.Open(ctx, t, "/bin/sh", "-c", userOffUninstall+args)
	for _, answer := range answers {
		self.Expect(ctx, t, terminal, answer.Asked)
		self.Type(t, terminal, answer.Typed)
	}
	self.Expect(ctx, t, terminal, userOffLossQuestion)
	screen := terminal.Screen()
	size := userOffLossSize.FindStringSubmatch(screen)
	if size == nil || !strings.Contains(screen, holds+", "+size[1]) || !strings.Contains(screen, keep+" ") || !strings.Contains(screen, "--network="+self.World.NetworkId().String()) {
		t.Errorf("%s: ur does not name the store with its size and how to keep it:\n%s", self.Name, screen)
	}
	if !regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(self.Store()) + ` \([0-9.]+[KMG]\)$`).MatchString(screen) {
		t.Errorf("%s: the plan does not name the store apart with its size:\n%s", self.Name, screen)
	}
	if !self.Exists(self.Store()) {
		t.Fatalf("%s: the store went before the person confirmed it", self.Name)
	}
	self.Type(t, terminal, "yes")
	self.Expect(ctx, t, terminal, userOffSignOutQuestion)
	if !self.Exists(self.Store()) {
		t.Fatalf("%s: the store went before the person confirmed the sign-out", self.Name)
	}
	self.RequireKeys(t, 1)
	self.Type(t, terminal, "yes")
	screen = self.Finish(ctx, t, terminal, 0)
	t.Logf("%s:\n%s\nur ran as %q", self.Name, screen, self.UrRan(execs))
	if self.Exists(self.State()) {
		t.Errorf("%s: %s is still there after the purge: %q", self.Name, self.State(), userOffFiles(t, self, self.State(), nil))
	}
	self.RequireKeys(t, 0)
	if _, rest, _ := strings.Cut(screen, "\nRemoved:\n"); !strings.Contains(rest, self.State()+", after this device signed out") {
		t.Errorf("%s: the summary does not say the data went after the sign-out:\n%s", self.Name, screen)
	}
	requireUserOffGone(ctx, t, self)
}

// Waits until Dana's list of the account's devices has the computer no more.
func (self *userOffComputer) AwaitUnlisted(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		for _, device := range self.World.Devices(ctx, t) {
			if device.ClientId != nil && device.ClientId.String() == self.Binding.ClientId.String() {
				return fmt.Errorf("it is still listed")
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s in the account's device list: %v", self.Name, err)
	}
}

// Sam takes ur off his laptop twice, once keeping its data and once not, and tries it on the desktop that holds the
// network's store. No flag deletes a store: the laptop's goes by two typed answers, and the desktop's not at all.
//
// store: the laptop had an island with a repo of Sam's and then joined the desktop's store, so its own island is still on
// it alone and the phone, which uses that store too, lists it. island: the laptop's island is the store in use, whose
// export ur offers; each island keeps its own log, so the account's device list is where the phone sees the laptop go.
func TestE2eUserInst17(t *testing.T) {
	run := newUserVariantRun(t, "INST-17", userVariantStore, userVariantIsland)
	kit := newReleaseKit(t, 117)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(run.Variant))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		island := func(name string) *userOffComputer {
			on := world.NewComputer(ctx, tb, name, computetest.FakeInstallByScript, nil, "claude")
			on.StandKeyStore(tb)
			on.SignIn(ctx, tb)
			on.RequireKeys(tb, 1)
			on.AwaitStorage(ctx, tb, sidecar.StorageModeIsland)
			on.Do(ctx, tb, 0, "ur", "install", "--yes", "claude")
			return on
		}
		remove, keep := userOffAnswer{userOffRemoveQuestion, "y"}, userOffAnswer{userOffDataQuestion, ""}

		if run.Variant == userVariantStore {
			desktop := island("desktop")
			desktop.At(ctx, tb, 0, []string{"ur", "indexer", "add", "--store"}, userOffAnswer{"[y/N] ", "yes"})
			desktop.AwaitStorage(ctx, tb, sidecar.StorageModeNetwork)
			phone := world.NewPhone(ctx, tb)
			enrollUserSdkPhone(ctx, tb, phone)
			joinUserVariantApp(ctx, tb, phone, desktop.Binding.SidecarId, func(sidecarId string) (string, func()) { return desktop.Approve(ctx, tb, sidecarId) })
			world.StandPhone(ctx, tb)
			laptop := island("laptop")
			laptop.MakeRepo(ctx, tb, "notes")
			laptop.Join(ctx, tb, desktop)
			laptop.RequireLive(tb)

			// Enter keeps the data
			before := userOffFiles(tb, laptop, laptop.State(), nil)
			screen := laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, remove, keep)
			requireUserOffKept(tb, laptop, before)
			requireUserOffKeptNamed(tb, laptop, screen)
			requireUserOffGone(ctx, tb, laptop)
			laptop.RequireLive(tb)

			// --purge: the island it held before it joined is still on it alone, and is named; then the phone lists it revoked
			laptop.Reinstall(ctx, tb, sidecar.StorageModeNetwork)
			laptop.Purge(ctx, tb, " -s -- --purge", "this device still holds the store it used before", "ur storage migrate", remove)
			awaitUserOffRevoked(ctx, tb, world.Phone.app, laptop.Binding.SidecarId)
			laptop.AwaitUnlisted(ctx, tb)

			requireUserOffStoreAsks(ctx, tb, desktop)
			if _, err := world.Phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
				tb.Errorf("the phone's store is gone: %v", err)
			}
		} else {
			world.OpenPhone(ctx, tb)
			laptop := island("laptop")
			laptop.MakeRepo(ctx, tb, "notes")
			laptop.AwaitListed(ctx, tb, true)
			before := userOffFiles(tb, laptop, laptop.State(), nil)
			screen := laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, remove, keep)
			requireUserOffKept(tb, laptop, before)
			requireUserOffKeptNamed(tb, laptop, screen)
			requireUserOffGone(ctx, tb, laptop)

			// with no terminal the data stays too
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			screen = laptop.Do(ctx, tb, 0, "/bin/sh", "-c", userOffUninstall+" -s -- --yes")
			requireUserOffKept(tb, laptop, before)
			requireUserOffKeptNamed(tb, laptop, screen)
			requireUserOffGone(ctx, tb, laptop)

			// and --purge deletes nothing where nobody can confirm it: the instance stays whole
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			screen = laptop.Do(ctx, tb, 1, "/bin/sh", "-c", userOffUninstall+" -s -- --yes --purge")
			requireUserOffWhole(ctx, tb, laptop, screen)
			requireUserOffKept(tb, laptop, before)
			laptop.AwaitListed(ctx, tb, true)

			// a no to the loss keeps the data, whatever the flags
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			screen = laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall + " -s -- --purge"}, remove, userOffAnswer{userOffLossQuestion, "n"})
			requireUserOffKept(tb, laptop, before)
			requireUserOffKeptNamed(tb, laptop, screen)
			requireUserOffGone(ctx, tb, laptop)

			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			laptop.Purge(ctx, tb, " -s -- --purge", "this device holds its island", "ur storage export <dir>", remove)
			laptop.AwaitUnlisted(ctx, tb)

			// a y to the data question is as --purge
			if result, err := laptop.Install(ctx, release); err != nil {
				tb.Fatalf("install ur again: %v\n%+v", err, result)
			}
			laptop.SignIn(ctx, tb)
			laptop.AwaitStorage(ctx, tb, sidecar.StorageModeIsland)
			laptop.Purge(ctx, tb, "", "this device holds its island", "ur storage export <dir>", remove, userOffAnswer{userOffDataQuestion, "y"})
			laptop.AwaitUnlisted(ctx, tb)
		}
		if tb.Failed() {
			tb.FailNow()
		}
		privacy.Check(ctx, tb)
		run.Complete()
	})
}

// Holds that an instance ur refused to take away is as it was, its unit's daemon running, and that the summary names it
// whole; the program and its links went all the same.
func requireUserOffWhole(ctx context.Context, t testing.TB, on *userOffComputer, screen string) {
	t.Helper()
	unit := on.Home() + "/.config/systemd/user/ur@default.service"
	if !on.Exists(unit) {
		t.Errorf("%s: the unit of an instance that was refused is gone", on.Name)
	}
	if client, err := on.dial(ctx); err != nil {
		t.Errorf("%s: the daemon of an instance that was refused does not answer: %v", on.Name, err)
	} else {
		client.Close()
	}
	_, kept, _ := strings.Cut(screen, "\nKept:\n")
	if !regexp.MustCompile(`Instance default, whole: ur@default\.service and ` + regexp.QuoteMeta(on.State()) + ` \([0-9.]+[KMG]\)`).MatchString(kept) {
		t.Errorf("%s: the summary does not name the instance kept whole:\n%s", on.Name, screen)
	}
	for _, name := range []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur"} {
		if on.Exists(name) {
			t.Errorf("%s: %s is still there", on.Name, name)
		}
	}
}

// The desktop holds the network's store: --purge with no terminal is refused until the store moves.
func requireUserOffStoreAsks(ctx context.Context, t testing.TB, desktop *userOffComputer) {
	t.Helper()
	before := userOffFiles(t, desktop, desktop.State(), nil)
	screen := desktop.Do(ctx, t, 1, "/bin/sh", "-c", userOffUninstall+" -s -- --yes --purge")
	t.Logf("%s:\n%s", desktop.Name, screen)
	if !strings.Contains(screen, "uninstall stopped: this device is network "+desktop.World.NetworkId().String()+"'s store indexer") || !strings.Contains(screen, "ur storage migrate") {
		t.Errorf("%s: ur does not say the store must move first:\n%s", desktop.Name, screen)
	}
	requireUserOffWhole(ctx, t, desktop, screen)
	requireUserOffKept(t, desktop, before)
	desktop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	desktop.RequireLive(t)
}
