//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-17: what ur uninstall takes and leaves of a person's data, on a laptop and on the desktop that holds their
// store.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The file the person pushes to the repo on their laptop.
const userOffFile = "plan.txt"

// ur's two questions before a purge, and the size it prints with each.
const (
	userOffLossQuestion    = "of the network's data, for good? [y/N] "
	userOffSignOutQuestion = "sign instance default out of every network, remove its clients and delete all of its state? [y/N] "
	// the lines of a daemon's log that a failure's report has
	userOffLogLineCount = 20
)

var (
	userOffLossSize = regexp.MustCompile(`Delete the 1 store\(s\) this device holds, ([0-9.]+ (?:bytes|[KMG]iB)) of the network's data, for good\?`)
	// The command ur offers to keep a store elsewhere before it deletes it.
	userOffOffer    = regexp.MustCompile(`To keep it, first run: (ur storage (?:migrate|export <dir>) --network=[0-9a-f-]{36})\n`)
	userOffExported = regexp.MustCompile(`exported ([0-9]+) objects, .+, into (\S+)`)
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

// Holds that a file the person pushed comes back from the store the computer holds, in a clone at a folder of its own.
func (self *userOffComputer) RequirePushed(ctx context.Context, t testing.TB, address string, folder string, text string) {
	t.Helper()
	clone := self.Home() + "/" + folder
	// git hears that the repo can't be read now, and only the daemon's log says why
	defer func() {
		if t.Failed() {
			t.Logf("the %s's daemon said of its repos and keys:\n%s", self.Name, self.DaemonLog("[storage]", "[evs]", "[gkm]"))
		}
	}()
	self.Do(ctx, t, 0, "git", "clone", "--quiet", address, clone)
	data, err := self.ReadFile(clone + "/" + userOffFile)
	if err != nil || string(data) != text+"\n" {
		t.Fatalf("%s: the store gives back another %s: %v\n%s", self.Name, userOffFile, err, data)
	}
	self.Showed(userOffFile, string(data), text)
}

// Waits until git here reads a repo again that a computer moved into the network's storage and that is out of the network
// now. What it moved in counts once another device that administers the repo signed for it, which those devices do by
// themselves, each in its turn, after such a sign-out (DESIGN.md §11.13.1's vouch row); ur says so before it signs out. Until
// then git hears that the repo can't be read now, and nothing else.
func (self *userOffComputer) AwaitVouched(ctx context.Context, t testing.TB, address string) {
	t.Helper()
	// the phone's turn comes after the computer's own, so the second one is over by then
	started, bound := time.Now(), 2*sidecar.DefaultEvsSettings().MovedAgainTurnWait
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		result, err := self.Run(ctx, &computer.Command{Argv: []string{"git", "ls-remote", "--quiet", address}, Env: self.Env})
		if err != nil {
			return err
		}
		if result.Exit != 0 && !strings.Contains(result.Stderr, "ur: the repo cannot be read from evs now") {
			t.Fatalf("%s: git reads what a removed computer moved in with exit %d\n%s\n%s", self.Name, result.Exit, result.Stdout, result.Stderr)
		}
		if result.Exit != 0 {
			return errors.New(strings.TrimSpace(result.Stderr))
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: nobody signed within %s for what the removed computer moved in: %v\nits daemon said:\n%s", self.Name, bound, err, self.DaemonLog("[storage]", "[evs]", "[gkm]"))
	}
	t.Logf("%s: git read what the removed computer moved in after %s", self.Name, time.Since(started).Round(time.Millisecond))
}

// The command on a screen that ur offers to keep the store with, as the person would type it.
func userOffOffered(t testing.TB, on *userOffComputer, screen string) []string {
	t.Helper()
	offer := userOffOffer.FindStringSubmatch(screen)
	if offer == nil {
		t.Fatalf("%s: ur offers no command to keep the store:\n%s", on.Name, screen)
	}
	return strings.Fields(offer[1])
}

// Keeps the store in a folder of the person's by the command ur offered, and has ur check the copy: it is whole, with
// every object, the network's config repo, the person's own repo, their vault and the network's list of open ports. Answers
// the copy's folder.
func (self *userOffComputer) Export(ctx context.Context, t testing.TB, offered []string, repoId sidecar.Id) string {
	t.Helper()
	at := slices.Index(offered, "<dir>")
	if at < 0 {
		t.Fatalf("%s: ur offers %q and no export", self.Name, offered)
	}
	folder := self.Home() + "/backup"
	said := self.Do(ctx, t, 0, slices.Replace(slices.Clone(offered), at, at+1, folder)...)
	exported := userOffExported.FindStringSubmatch(said)
	if exported == nil || !strings.HasPrefix(exported[2], folder+"/") {
		t.Fatalf("%s: ur does not say what it exported and where:\n%s", self.Name, said)
	}
	self.Showed("ur storage export", said, "exported ")
	kinds := map[sidecar.Id]protocol.RepoKind{}
	for name, file := range userOffFiles(t, self, exported[2], nil) {
		key, isRepo := strings.CutPrefix(name, exported[2]+"/"+sidecar.EvsRepoObjectKeyPrefix)
		if !isRepo || strings.HasPrefix(file, "d") {
			continue
		}
		raw, err := hex.DecodeString(key)
		if err != nil {
			t.Fatalf("%s: %s names no repo: %v", self.Name, name, err)
		}
		id, err := sidecar.IdFromBytes(raw)
		if err != nil {
			t.Fatalf("%s: %s names no repo: %v", self.Name, name, err)
		}
		data, err := self.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		repo, err := sidecar.ParseEvsRepoObject(id, data)
		if err != nil {
			t.Fatalf("%s: %s is no repo's object: %v", self.Name, name, err)
		}
		kinds[id] = repo.GetKind()
	}
	others := map[protocol.RepoKind]int{}
	for id, kind := range kinds {
		if id != repoId {
			others[kind] += 1
		}
	}
	// Sam's vault is there from the first of his requests or runs on, and the network's one listeners repo from when a device
	// that may write the network's config filed it (DESIGN-COMPUTE §26.6)
	vaults, listeners := others[protocol.RepoKind_REPO_KIND_VAULT], others[protocol.RepoKind_REPO_KIND_LISTENERS]
	if kinds[repoId] != protocol.RepoKind_REPO_KIND_GENERAL || others[protocol.RepoKind_REPO_KIND_CONFIG] != 1 || 1 < vaults || 1 < listeners ||
		len(kinds) != 2+vaults+listeners {
		t.Fatalf("%s: the export holds the repos %v, not the network's config repo, %s and at most Sam's vault and the network's listeners", self.Name, kinds, repoId)
	}
	terminal := self.Open(ctx, t, "ur", "storage", "import", folder)
	self.Expect(ctx, t, terminal, userOffNoQuestion)
	self.Type(t, terminal, "yes")
	// it is a copy of the store in use: ur reads it whole, lists what it has, and finds all of it there already
	result, err := terminal.Wait(ctx)
	if err != nil || result.Exit != 0 || !strings.Contains(result.Stdout, "Made on ") || !strings.Contains(result.Stdout, userHome6AllThere) {
		t.Fatalf("%s: ur does not find a copy of the store in use whole and all there: %v\n%+v", self.Name, err, result)
	}
	if count := strings.Count(result.Stdout, "  already in your storage"); count == 0 || len(kinds) < count {
		t.Fatalf("%s: ur finds %d of the export's %d repos in the storage it was made of:\n%s", self.Name, count, len(kinds), result.Stdout)
	}
	// nothing of it is left aside: a part that doesn't open, or that a newer version made, has a line of its own
	for _, line := range strings.Split(result.Stdout, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "   -  ") && !strings.HasSuffix(line, "  already in your storage") || strings.Contains(line, "made by a newer version") {
			t.Fatalf("%s: ur leaves out a part of a whole export, %q:\n%s\nthe daemon's log of its storage:\n%s", self.Name, line, result.Stdout, self.StorageLog())
		}
	}
	return exported[2]
}

// The newest of what the daemon's log says of storage, for a failure's report.
func (self *userOffComputer) StorageLog() string {
	return self.DaemonLog("[storage]")
}

// The newest lines of the daemon's log that have one of areas, for a failure's report.
func (self *userOffComputer) DaemonLog(areas ...string) string {
	said, err := self.ReadFile(self.State() + "/log/ur.log")
	if err != nil {
		return err.Error()
	}
	lines := slices.DeleteFunc(strings.Split(string(said), "\n"), func(line string) bool {
		return !slices.ContainsFunc(areas, func(area string) bool { return strings.Contains(line, area) })
	})
	return strings.Join(lines[max(0, len(lines)-userOffLogLineCount):], "\n")
}

// Joins the computer to the store holder holds, a terminal open on each. What its own island held comes along by the same
// yes (DESIGN 11.13.1, owner decision 1593). It answers what the join showed.
func (self *userOffComputer) Join(ctx context.Context, t testing.TB, holder *userOffComputer) string {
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
	screen = self.Finish(ctx, t, joining, 0)
	self.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	return screen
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

// Holds that the data is still there: the keychain, which its key still opens, the identity and the store.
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
// key store. args is uninstall.sh's, and answers the ones before ur's own questions. holds is "" for a computer that
// holds nothing which isn't in its network's storage: ur names no loss then, and asks about the sign-out alone.
func (self *userOffComputer) Purge(ctx context.Context, t testing.TB, args string, holds string, keep string, answers ...userOffAnswer) {
	t.Helper()
	execs := len(self.Execs())
	terminal := self.Open(ctx, t, "/bin/sh", "-c", userOffUninstall+args)
	for _, answer := range answers {
		self.Expect(ctx, t, terminal, answer.Asked)
		self.Type(t, terminal, answer.Typed)
	}
	asked := userOffLossQuestion
	if holds == "" {
		asked = userOffSignOutQuestion
	}
	self.Expect(ctx, t, terminal, asked)
	screen := terminal.Screen()
	size := userOffLossSize.FindStringSubmatch(screen)
	if holds == "" {
		requireUserOffNoLoss(t, self, screen)
	} else if size == nil || !strings.Contains(screen, holds+", "+size[1]) || !strings.Contains(screen, keep+" ") || !strings.Contains(screen, "--network="+self.World.NetworkId().String()) {
		t.Errorf("%s: ur does not name the store with its size and how to keep it:\n%s", self.Name, screen)
	}
	if !regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(self.Store()) + ` \([0-9.]+[KMG]\)$`).MatchString(screen) {
		t.Errorf("%s: the plan does not name the store apart with its size:\n%s", self.Name, screen)
	}
	if !self.Exists(self.Store()) {
		t.Fatalf("%s: the store went before the person confirmed it", self.Name)
	}
	if holds != "" {
		self.Type(t, terminal, "yes")
		self.Expect(ctx, t, terminal, userOffSignOutQuestion)
		if !self.Exists(self.Store()) {
			t.Fatalf("%s: the store went before the person confirmed the sign-out", self.Name)
		}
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
	says := []string{self.State() + ", after this device signed out"}
	if holds != "" {
		says = append(says, holds)
	}
	self.Showed("uninstall.sh --purge", screen, says...)
}

// Holds that a purge's screen names no store that would be lost: all the computer held is in its network's storage.
func requireUserOffNoLoss(t testing.TB, on *userOffComputer, screen string) {
	t.Helper()
	for _, words := range []string{"which has not moved whole", "with no other copy", "To keep it, first run: ", userOffLossQuestion} {
		if strings.Contains(screen, words) {
			t.Errorf("%s: all it held is in the network's storage, and ur says %q:\n%s", on.Name, words, screen)
		}
	}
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

// Accounts for what the phone may still have to send a computer that signs out next. No contract is signed for one that
// is out, so each of the two sequences the phone has for a peer, its replies and its session's own controls, gives up
// after its 30 seconds, by when a quick run has closed. Call it right before the sign-out: until then the computer is a
// member, which the phone must have reached.
func (self *userOffComputer) ExpectPhoneUnsent(t testing.TB, closing *caseClose) {
	t.Helper()
	unsent := `\[s\]` + self.World.Phone.app.Core().Identity().ClientId.String() + `->\[\]\.\.\.` + self.Binding.ClientId.String() +
		` s\([0-9a-f-]+\) exit could not create contract\.$`
	log, err := closing.readServiceLog()
	if err != nil {
		t.Fatalf("read what the phone logged: %v", err)
	}
	if lines := regexp.MustCompile(`(?m)^.*`+unsent).FindAllString(string(log), -1); len(lines) != 0 {
		t.Errorf("the phone could not reach the %s while it was a member: %q", self.Name, lines)
	}
	if err := closing.Surprises().Expect("the phone still had something to send the "+self.Name+" once it had signed out",
		sidecartest.CaseSurpriseError, unsent, 0, 2); err != nil {
		t.Fatal(err)
	}
}

// Sam takes ur off his laptop again and again, keeping its data until he says otherwise, and tries it on the desktop
// that holds the network's store. No flag deletes a store: the laptop's goes by two typed answers, and the desktop's not
// at all. What ur offers him to keep the laptop's is run as it stands there.
//
// store: the laptop had an island with a repo of Sam's and then joined the desktop's store, which brought the repo along
// (owner decision 1593). So nothing of it is on the laptop alone: ur names no loss, a no to the sign-out keeps all, and once
// the laptop is gone the repo is read from the desktop. The phone, which uses that store too, lists the laptop. island: the
// laptop's island is the store in use, whose export ur offers and Sam makes; each island keeps its own log, so the
// account's device list is where the phone sees the laptop go.
func TestE2eUserInst17(t *testing.T) {
	run := newUserVariantRun(t, "INST-17", userVariantStore, userVariantIsland)
	closing := newCaseClose(t, "INST-17", nil)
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
			on.RequireWordsOffered(tb, on.SignedIn)
			on.RequireKeys(tb, 1)
			on.AwaitStorage(ctx, tb, sidecar.StorageModeIsland)
			on.Do(ctx, tb, 0, "ur", "install", "--yes", "claude")
			return on
		}
		remove, keep := userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"}, userOffAnswer{Asked: userOffDataQuestion, Typed: ""}
		text := privacy.Canary("a file on the laptop")

		if run.Variant == userVariantStore {
			desktop := island("desktop")
			desktop.At(ctx, tb, 0, []string{"ur", "indexer", "add", "--store"}, userOffAnswer{Asked: userOffNoQuestion, Typed: "yes"})
			desktop.AwaitStorage(ctx, tb, sidecar.StorageModeNetwork)
			world.Signed(desktop, "indexer_set by desktop")
			phone := world.NewPhone(ctx, tb)
			enrollUserSdkPhone(ctx, tb, phone)
			joinUserVariantApp(ctx, tb, phone, desktop.Binding.SidecarId, func(sidecarId string) (string, func()) { return desktop.Approve(ctx, tb, sidecarId) })
			world.StandPhone(ctx, tb)
			world.statements = append(world.statements, "sidecar_admit by desktop")
			world.WriteNote(ctx, tb, privacy)
			laptop := island("laptop")
			address := laptop.PushRepo(ctx, tb, "notes", userOffFile, text+"\n")
			laptop.RequirePushed(ctx, tb, address, "again", text)
			if shown := laptop.Join(ctx, tb, desktop); !strings.Contains(shown, "Comes along: 1 repository, ") || !strings.Contains(shown, "Everything is in your network's storage.") {
				tb.Fatalf("%s: its join does not bring its repo along:\n%s", laptop.Name, shown)
			}
			world.Signed(laptop, "sidecar_admit by desktop")
			// the repo that comes along is filed in the network's log by the computer that brings it (DESIGN 11.13.1's create row)
			world.Signed(laptop, "repo_create by laptop")
			laptop.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)

			laptop.CutUninstall(ctx, tb, run, 0, 1)
			// Enter keeps the data, and so does a run with no terminal
			before := userOffFiles(tb, laptop, laptop.State(), nil)
			laptop.OffKept(ctx, tb, before, laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, remove, keep))
			laptop.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)
			laptop.Reinstall(ctx, tb, sidecar.StorageModeNetwork)
			laptop.OffKept(ctx, tb, before, laptop.Do(ctx, tb, 0, "/bin/sh", "-c", userOffUninstall+" -s -- --yes"))

			// a no keeps it whatever the flags, and ur names nothing there that would be lost
			laptop.Reinstall(ctx, tb, sidecar.StorageModeNetwork)
			screen := laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall + " -s -- --purge"}, remove, userOffAnswer{Asked: userOffSignOutQuestion, Typed: "n"})
			requireUserOffNoLoss(tb, laptop, screen)
			laptop.OffKept(ctx, tb, before, screen)
			laptop.Reinstall(ctx, tb, sidecar.StorageModeNetwork)
			laptop.RequirePushed(ctx, tb, address, "joined", text)

			// --purge: the sign-out alone is asked; then the phone lists it revoked, and Sam's file is on the desktop
			laptop.ExpectPhoneUnsent(tb, closing)
			laptop.Purge(ctx, tb, " -s -- --purge", "", "", remove)
			world.Signed(laptop, "sidecar_revoke by laptop")
			laptop.AwaitShown(ctx, tb, sdk.SidecarDeviceRevoked)
			laptop.AwaitUnlisted(ctx, tb)
			desktop.AwaitVouched(ctx, tb, address)
			desktop.RequirePushed(ctx, tb, address, "from-the-laptop", text)

			requireUserOffStoreAsks(ctx, tb, desktop)
			if _, err := world.Phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
				tb.Errorf("the phone's store is gone: %v", err)
			}
		} else {
			world.OpenPhone(ctx, tb)
			world.WriteNote(ctx, tb, privacy)
			laptop := island("laptop")
			address := laptop.PushRepo(ctx, tb, "notes", userOffFile, text+"\n")
			_, id, _ := strings.Cut(address, "/id:")
			repoId, err := sidecar.ParseId(id)
			if err != nil {
				tb.Fatal(err)
			}
			laptop.AwaitListed(ctx, tb, true)
			laptops := []sidecar.Id{laptop.Binding.SidecarId}
			laptop.CutUninstall(ctx, tb, run, 0, 1)
			before := userOffFiles(tb, laptop, laptop.State(), nil)
			laptop.OffKept(ctx, tb, before, laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, remove, keep))

			// with no terminal the data stays too
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			laptop.OffKept(ctx, tb, before, laptop.Do(ctx, tb, 0, "/bin/sh", "-c", userOffUninstall+" -s -- --yes"))

			// and --purge deletes nothing where nobody can confirm it: the instance stays whole
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			screen := laptop.Do(ctx, tb, 1, "/bin/sh", "-c", userOffUninstall+" -s -- --yes --purge")
			requireUserOffWhole(ctx, tb, laptop, screen)
			requireUserOffKept(tb, laptop, before)
			laptop.AwaitListed(ctx, tb, true)

			// a no to the loss keeps the data, whatever the flags, and Sam's file is in it
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			screen = laptop.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall + " -s -- --purge"}, remove, userOffAnswer{Asked: userOffLossQuestion, Typed: "n"})
			laptop.OffKept(ctx, tb, before, screen)
			laptop.Reinstall(ctx, tb, sidecar.StorageModeIsland)
			laptop.RequirePushed(ctx, tb, address, "again", text)

			// the copy he makes by the command ur offers outlives the store
			backup := laptop.Export(ctx, tb, userOffOffered(tb, laptop, screen), repoId)
			copied := userOffFiles(tb, laptop, backup, nil)
			laptop.Purge(ctx, tb, " -s -- --purge", "this device holds its island", "ur storage export <dir>", remove)
			laptop.AwaitUnlisted(ctx, tb)
			if changes := userOffChanges(copied, userOffFiles(tb, laptop, backup, nil)); len(copied) < 2 || len(changes) != 0 {
				tb.Errorf("%s: of the export's %d files and folders the purge changed %q", laptop.Name, len(copied), changes)
			}

			// a y to the data question is as --purge
			if result, err := laptop.Install(ctx, release); err != nil {
				tb.Fatalf("install ur again: %v\n%+v", err, result)
			}
			laptop.SignIn(ctx, tb)
			laptop.RequireWordsOffered(tb, laptop.SignedIn)
			laptops = append(laptops, laptop.Binding.SidecarId)
			laptop.AwaitStorage(ctx, tb, sidecar.StorageModeIsland)
			laptop.Purge(ctx, tb, "", "this device holds its island", "ur storage export <dir>", remove, userOffAnswer{Asked: userOffDataQuestion, Typed: "y"})
			laptop.AwaitUnlisted(ctx, tb)

			// the services hold nothing of the laptop's islands, as of the phone's
			closing.keepsItsOwnStore(world.Network, laptops, repoId)
		}
		if tb.Failed() {
			tb.FailNow()
		}
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}

// Holds how an uninstall that keeps the data ended, which said screen: the data is kept and named with its size, and
// nothing else of ur's is left.
func (self *userOffComputer) OffKept(ctx context.Context, t testing.TB, before map[string]string, screen string) {
	t.Helper()
	requireUserOffKept(t, self, before)
	requireUserOffKeptNamed(t, self, screen)
	requireUserOffGone(ctx, t, self)
	self.Showed("uninstall.sh", screen, "Kept:", self.State()+" (")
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
	desktop.AwaitShown(ctx, t, sdk.SidecarDeviceLive)
	desktop.Showed("uninstall.sh --purge", screen, "'s store indexer", "ur storage migrate", "Instance default, whole: ")
}
