//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4: Sam moves her data through the wizard. On Community her phone's island goes into the store her NAS holds and
// meets what is there already. On a compute plan the NAS's store goes up whole, driven from her other devices (FS-132,
// FS-133, FS-134, FS-141). The store's move to another computer and git repos of one name are in
// user_feat_store_move_test.go.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// how long a move may take to reach what the person waits for, the wait for a device that is off included
	home4MoveTimeout = 3 * time.Minute
	// a file big enough that a move of a few takes longer than the act that starts it
	home4FileByteCount = 960 * 1024
	// more of the laptop's files, a quarter of that each, than the capped NAS has room for
	home4FillerCount = 32
)

// The migrations app lists.
func home4Migrations(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarMigrationList {
	t.Helper()
	return homeAnswer(ctx, t, "the app's migrations", func(callback connect.ApiCallback[*sdk.SidecarMigrationList]) {
		app.Storage().Migrations().List(callback)
	})
}

// Waits until the NAS's `ur storage status` shows its move as stands wants it. A move that failed, or that never gets
// there, ends the case with the NAS's log and what its daemon was doing.
func awaitHome4NasMove(ctx context.Context, t testing.TB, nas *userVariantNative, limit time.Duration, what string, stands func(state *sidecar.DaemonStorageState) bool) {
	t.Helper()
	limits := time.Now().Add(limit)
	awaitPassiveVaultWithinT3(t, ctx, limit+30*time.Second, what, func(ctx context.Context) (bool, error) {
		state, words := userHome5NasStatus(ctx, t, nas)
		if stands(state) {
			return true, nil
		}
		if state.Migration == string(sidecar.SidecarMigrationFailed) || limits.Before(time.Now()) {
			t.Fatalf("waiting for %s, it is %q:\n%s\n%s\n%s", what, state.Migration, words, nas.recentLog(), home4MoveStacks(t, nas))
		}
		return false, nil
	})
}

// Ends the device's daemon and answers what each of its goroutines in a store or a move was doing.
func home4MoveStacks(t testing.TB, device *userVariantNative) string {
	t.Helper()
	return deviceStacks(t, device, "/storage_")
}

// Ends the device's daemon and answers what each of its goroutines was doing that stood in a file of named.
func deviceStacks(t testing.TB, device *userVariantNative, named string) string {
	t.Helper()
	if err := device.process.Signal(syscall.SIGQUIT); err != nil {
		return err.Error()
	}
	<-device.done
	kept, err := os.ReadFile(device.profile.log)
	if err != nil {
		return err.Error()
	}
	stacks := slices.DeleteFunc(strings.Split(string(kept), "\n\n"), func(stack string) bool {
		return !strings.HasPrefix(stack, "goroutine ") || !strings.Contains(stack, named)
	})
	return strings.Join(stacks, "\n\n")
}

// One move as Sam walks it in an app of hers, which may be killed and opened again under it.
type home4Walk struct {
	device string
	// the app as it is open now
	app         func() *sdk.Sidecar
	migrationId *sdk.Id
	last        *sdk.SidecarMigration
}

// The one move app offers.
func newHome4Walk(ctx context.Context, t testing.TB, device string, app func() *sdk.Sidecar) *home4Walk {
	t.Helper()
	migrations := home4Migrations(ctx, t, app())
	if migrations.Len() != 1 {
		t.Fatalf("the %s's wizard lists %d moves", device, migrations.Len())
	}
	last := migrations.Get(0)
	return &home4Walk{device: device, app: app, migrationId: last.MigrationId, last: last}
}

// The move as the app lists it now.
func (self *home4Walk) read(ctx context.Context, t testing.TB) *sdk.SidecarMigration {
	t.Helper()
	migrations := home4Migrations(ctx, t, self.app())
	for i := range migrations.Len() {
		if migration := migrations.Get(i); migration.MigrationId.String() == self.migrationId.String() {
			self.last = migration
			return migration
		}
	}
	t.Fatalf("the %s's wizard no longer lists the move among %d", self.device, migrations.Len())
	return nil
}

// Sam's act in the wizard, as the app answers it.
func (self *home4Walk) act(ctx context.Context, t testing.TB, what string, call func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback)) *sdk.SidecarResult {
	t.Helper()
	return userDecAnswer(ctx, t, what, func(callback sdk.SidecarResultCallback) {
		call(self.app().Storage().Migrations(), callback)
	})
}

// An act of Sam's that the app takes.
func (self *home4Walk) acts(ctx context.Context, t testing.TB, what string, call func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback)) {
	t.Helper()
	if answer := self.act(ctx, t, what, call); !answer.Ok || answer.Value == string(sidecar.SidecarMigrationFailed) {
		self.log(t)
		t.Fatalf("%s: %+v", what, answer)
	}
}

// The wizard's Move.
func (self *home4Walk) start(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	self.acts(ctx, t, what, func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
		acts.Start(self.migrationId, self.last.DestinationId, callback)
	})
}

// The wizard's Resume.
func (self *home4Walk) resume(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	self.acts(ctx, t, what, func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
		acts.Resume(self.migrationId, callback)
	})
}

// Sam's answer to one clash, or to one repo before the move starts.
func (self *home4Walk) resolve(ctx context.Context, t testing.TB, id *sdk.Id, choice sidecar.SidecarMigrationResolution) *sdk.SidecarResult {
	t.Helper()
	return self.act(ctx, t, "answer "+string(choice), func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
		acts.Resolve(id, string(choice), callback)
	})
}

// Answers for the phone's list of what listens on it, where the wizard asks: a device makes one by itself ten seconds in
// (DESIGN-COMPUTE 26.6), which on a slow machine is before it moves, and of what a network has one of the wizard asks
// (DESIGN 11.12). Sam merges it where that is offered, and else leaves it, which is all that is offered into a store with
// a log of its own: each device writes its own list again there. Where another device makes the store's list only once
// the move runs, the wizard asks then, beside what else waits (11.13.1's create row). It answers whether the wizard asked
// and Sam hadn't answered before.
func (self *home4Walk) mergesListeners(ctx context.Context, t testing.TB) bool {
	t.Helper()
	for i := range self.last.Clashes.Len() {
		clash := self.last.Clashes.Get(i)
		if clash.Kind != protocol.RepoKind_REPO_KIND_LISTENERS.String() || !clash.Detected || clash.Choice != "" {
			continue
		}
		choices := []string{}
		for j := range clash.Choices.Len() {
			choices = append(choices, clash.Choices.Get(j))
		}
		merge, skip := string(sidecar.SidecarMigrationMerge), string(sidecar.SidecarMigrationSkip)
		if !clash.Open || clash.Reason != sidecar.SidecarMigrationClashSingleton ||
			!slices.Equal(choices, []string{skip}) && !slices.Equal(choices, []string{merge, skip}) {
			self.log(t)
			t.Fatalf("the wizard asks about the lists of what listens %+v with %v", clash, choices)
		}
		if answer := self.resolve(ctx, t, clash.ClashId, sidecar.SidecarMigrationResolution(choices[0])); !answer.Ok {
			t.Fatalf("%s the lists of what listens: %+v", choices[0], answer)
		}
		return true
	}
	return false
}

// What the wizard shows, for a test that failed.
func (self *home4Walk) log(t testing.TB) {
	t.Helper()
	t.Logf("the move reads %+v", self.last)
	for i := range self.last.Repos.Len() {
		t.Logf("  %+v", self.last.Repos.Get(i))
	}
	for i := range self.last.Clashes.Len() {
		t.Logf("  %+v", self.last.Clashes.Get(i))
	}
}

// Waits until a computer reads files of the store's repo, each written out by `ur evs export` and read by git: a big one
// is more than an agent's tool returns in its answer.
func (self *home3Store) awaitExport(ctx context.Context, t testing.TB, native *userVariantNative, files map[string]string) {
	t.Helper()
	last := ""
	defer func() {
		if t.Failed() {
			t.Logf("the %s exports the repo as %s", native.Name, last)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the "+native.Name+" to read the repo's files", func(ctx context.Context) (bool, error) {
		dir := filepath.Join(t.TempDir(), "repo.git")
		words, err := native.run(ctx, "evs", "export", self.repoId.String(), dir)
		if last = words; err != nil {
			last = fmt.Sprintf("%s: %v", words, err)
			return false, nil
		}
		for path, text := range files {
			content, err := exec.CommandContext(ctx, "git", "-C", dir, "show", sidecar.EvsGitRefOfName(sidecar.EvsMainRefName)+":"+path).Output()
			if err != nil || string(content) != text {
				last = fmt.Sprintf("%s with %s of %d bytes: %v", words, path, len(content), err)
				return false, nil
			}
		}
		return true, nil
	})
}

// Waits until the move reads as want says, which a move that failed never does.
func (self *home4Walk) await(ctx context.Context, t testing.TB, what string, want func(migration *sdk.SidecarMigration) bool) *sdk.SidecarMigration {
	t.Helper()
	reached := false
	defer func() {
		if !reached {
			self.log(t)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home4MoveTimeout, what, func(ctx context.Context) (bool, error) {
		migration := self.read(ctx, t)
		if migration.State == string(sidecar.SidecarMigrationFailed) {
			t.Fatalf("the move failed: %s %s", migration.Code, migration.Message)
		}
		reached = want(migration)
		return reached, nil
	})
	return self.last
}

// Waits until the move rests in state with no act of it running.
func (self *home4Walk) settles(ctx context.Context, t testing.TB, what string, state sidecar.SidecarMigrationState) *sdk.SidecarMigration {
	t.Helper()
	return self.await(ctx, t, what, func(migration *sdk.SidecarMigration) bool {
		return !migration.Running && migration.State == string(state)
	})
}

// The move is not over: something is still in the source, and the bar says so.
func (self *home4Walk) unfinished(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	migration := self.read(ctx, t)
	left := 0
	for i := range migration.Repos.Len() {
		if !migration.Repos.Get(i).Finished {
			left += 1
		}
	}
	if migration.State == string(sidecar.SidecarMigrationDone) || left == 0 {
		self.log(t)
		t.Fatalf("%s the move was over already", when)
	}
	if bar := home3Bar(ctx, t, self.app()); bar.Kind != "waiting" && bar.Kind != "moving" {
		t.Errorf("%s the bar reads %+v with %d repos still to move", when, bar, left)
	}
}

// The repo of the move, which must be one of it.
func (self *home4Walk) repo(t testing.TB, repoId *sdk.Id) *sdk.SidecarMigrationRepo {
	t.Helper()
	for i := range self.last.Repos.Len() {
		if repo := self.last.Repos.Get(i); repo.RepoId.String() == repoId.String() {
			return repo
		}
	}
	self.log(t)
	t.Fatalf("the move does not list repo %s", repoId)
	return nil
}

// The clash of repoId, nil for none.
func (self *home4Walk) clash(repoId *sdk.Id) *sdk.SidecarMigrationClash {
	for i := range self.last.Clashes.Len() {
		if clash := self.last.Clashes.Get(i); clash.RepoId != nil && clash.RepoId.String() == repoId.String() {
			return clash
		}
	}
	return nil
}

// The repos the wizard says, before the move starts, that the store's holder joins the admins of: Sam made them on another
// device.
func home4HolderJoins(migration *sdk.SidecarMigration) []*sdk.SidecarMigrationRepo {
	joins := []*sdk.SidecarMigrationRepo{}
	for i := range migration.Repos.Len() {
		if repo := migration.Repos.Get(i); repo.JoinsAdmins {
			joins = append(joins, repo)
		}
	}
	return joins
}

// Requires the review of a move that asked nothing: the holder is an admin of every repo by then.
func (self *home4Walk) requireNoQuestion(t testing.TB, review *sdk.SidecarMigration) {
	t.Helper()
	for i := range review.Repos.Len() {
		if repo := review.Repos.Get(i); !repo.Admin || repo.JoinsAdmins || review.Clashes.Len() != 0 {
			self.log(t)
			t.Fatalf("the review lists %+v, with %d questions", repo, review.Clashes.Len())
		}
	}
}

// The phone's app is killed and opened again, and stands on the store its NAS holds.
func reopenHome4Phone(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	reopenHomePhone(ctx, t, world, sidecar.StorageModeNetwork)
}

// Kills the phone's app and opens it again, until it stands with its storage as mode says.
func reopenHomePhone(ctx context.Context, t testing.TB, world *userVariantWorld, mode sidecar.StorageMode) {
	t.Helper()
	phone := world.Phone
	if err := phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the app: %v", err)
	}
	phone.app = openUserSdkApp(t, phone)
	s12SdkResult(ctx, t, "unlock the app", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	core := phone.app.Core()
	awaitPassiveVaultT3(t, ctx, "the phone's app to read its storage as "+string(mode), func(context.Context) (bool, error) {
		return core.StorageMode() == mode, nil
	})
	awaitPassiveVaultT3(t, ctx, "the phone's app to stand again", func(ctx context.Context) (bool, error) {
		follower := core.ConfigFollower()
		if follower == nil {
			return false, nil
		}
		_, err := follower.WaitStanding(ctx)
		return err == nil, err
	})
}

// Letters nothing packs into much less than they are.
func home4Text(random *rand.Rand, byteCount int) string {
	text := make([]byte, byteCount)
	for i := range text {
		text[i] = byte('a' + random.IntN(26))
	}
	return string(text)
}

// A repo Sam makes and names on her phone, in the store the phone uses now, with files in it, each starting with words
// of its own.
func makeHome4Repo(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, privacy *userVariantPrivacy, name string, where string, fileCount int, byteCount int) (*home3Store, map[string]string) {
	t.Helper()
	evs := world.Phone.app.GetEvs()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo "+where, func(callback sdk.SidecarResultCallback) {
		evs.CreateRepo("general", name, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	userVariantResult(ctx, t, "name the repo "+where, func(callback sdk.SidecarResultCallback) { evs.SetRepoName(repoId, name, callback) })
	store := &home3Store{world: world, run: run, laptop: world.Laptop, repoId: repoId}
	// the run's seed, so that a failed run can be made again as it was
	random, files := rand.New(rand.NewPCG(run.Seed, uint64(byteCount))), map[string]string{}
	for i := range fileCount {
		text := privacy.Capture.CanaryText(fmt.Sprintf("file %d %s", i, where)) + "\n" + home4Text(random, byteCount)
		path := fmt.Sprintf("%s-%d.txt", strings.ReplaceAll(where, " ", "-"), i)
		store.save(ctx, t, path, text)
		files[path] = text
	}
	return store, files
}

// HOME-4, "Move everything between stores with clashes". Sam's phone keeps repos of its own while her NAS holds the
// network's store, which has three of the same names, and each network names its devices. The wizard asks about each
// clash and moves nothing before the last answer: she merges the settings and one repo, keeps both of another and
// leaves the third. The app is killed, the phone loses its network and the NAS restarts under the move, and she goes
// on each time. She signs the phone's name into the NAS's settings, and everything she moved opens on her laptop too,
// the kept-both repo under the phone's name. The bar stays for what she left, in quieter words.
//
// On a compute plan the NAS's own store goes up, started at the NAS and shown on the phone and the laptop (moveHome4IntoPlan).
func TestE2eUserHome4(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore, userVariantHosted)
	closing := newCaseClose(t, "HOME-4", nil)
	if run.Variant == userVariantHosted {
		moveHome4IntoPlan(t, run, closing)
		return
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 12*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		phoneId := world.Phone.app.Core().Identity().SidecarId
		world.NameDevice(ctx, t, phoneId, "pixel")
		notes, photos, drafts := privacy.Capture.CanaryText("the notes' name"), privacy.Capture.CanaryText("the photos' name"), privacy.Capture.CanaryText("the drafts' name")
		islandNotes, islandNotesFiles := makeHome4Repo(ctx, t, world, run, privacy, notes, "notes on the phone", 2, 0)
		islandPhotos, islandPhotosFiles := makeHome4Repo(ctx, t, world, run, privacy, photos, "photos on the phone", 4, home4FileByteCount)
		islandDrafts, _ := makeHome4Repo(ctx, t, world, run, privacy, drafts, "drafts on the phone", 1, 0)
		journal, journalFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the journal's name"), "journal on the phone", 8, home4FileByteCount)

		world.OpenNasIsland(ctx, t)
		world.DesignateNas(ctx, t)
		world.JoinNative(ctx, t, world.Laptop)
		joinHome3Phone(ctx, t, world)
		if err := closing.Surprises().Expect("the NAS or the laptop opens a session with the phone as its app is killed", sidecartest.CaseSurpriseError,
			`\[tls\]`+caseRedisId+` client c=false `+world.Phone.app.Core().Identity().ClientId.String()+caseHandshakeUnanswered, 0, 4); err != nil {
			t.Fatal(err)
		}
		world.Laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
		storeNotes, storeNotesFiles := makeHome4Repo(ctx, t, world, run, privacy, notes, "notes on the nas", 2, 0)
		storePhotos, storePhotosFiles := makeHome4Repo(ctx, t, world, run, privacy, photos, "photos on the nas", 1, 0)
		makeHome4Repo(ctx, t, world, run, privacy, drafts, "drafts on the nas", 1, 0)

		// the wizard's first step, in the app as on the bar, and nothing has moved
		bar := awaitHome3Waiting(ctx, t, world.Phone.app, "phone")
		walk := newHome4Walk(ctx, t, "phone", func() *sdk.Sidecar { return world.Phone.app })
		offered := walk.last
		if offered.Reason != string(sidecar.SidecarMigrationDesignated) || offered.Source != string(sidecar.StorageModeIsland) ||
			offered.Choices.Len() != 1 || offered.HeldElsewhere || !offered.Driver || offered.MovedByteCount != 0 {
			t.Fatalf("the phone's wizard offers %+v", offered)
		}
		// the one store there is, which she picks by starting the move there
		into := offered.Choices.Get(0)
		if into.SidecarId == nil || into.SidecarId.String() != world.Nas.Binding.SidecarId.String() || into.Name != "nas" {
			t.Errorf("the phone's wizard offers to move into %+v", into)
		}
		if bar.RepoCount != int64(offered.Repos.Len()) || bar.ByteCount != offered.ByteCount || bar.DestinationName != into.Name {
			t.Errorf("the phone's bar reads %+v and its wizard %+v", bar, offered)
		}
		if status := homeStorageStatus(ctx, t, world.Phone.app); !status.MigrationPending || status.MigrationCount != 1 || status.MigrationByteCount != offered.ByteCount || status.QueuedCount != 0 {
			t.Errorf("the phone's storage screen reads %+v", status)
		}

		// each clash is asked and none is answered ahead
		walk.start(ctx, t, "start the move")
		clashed := walk.settles(ctx, t, "the wizard's clashes", sidecar.SidecarMigrationClashed)
		answers := map[string]sidecar.SidecarMigrationResolution{
			islandNotes.repoId.String(): sidecar.SidecarMigrationMerge, islandPhotos.repoId.String(): sidecar.SidecarMigrationKeepBoth,
			islandDrafts.repoId.String(): sidecar.SidecarMigrationSkip,
		}
		twins := map[string]string{islandNotes.repoId.String(): notes, islandPhotos.repoId.String(): photos, islandDrafts.repoId.String(): drafts}
		var settingsId *sdk.Id
		for i := range clashed.Clashes.Len() {
			clash := clashed.Clashes.Get(i)
			if clash.Kind == protocol.RepoKind_REPO_KIND_LISTENERS.String() {
				continue
			}
			choices, want := []string{}, []string{"keep-both", "merge", "skip"}
			for j := range clash.Choices.Len() {
				choices = append(choices, clash.Choices.Get(j))
			}
			if clash.Kind == protocol.RepoKind_REPO_KIND_CONFIG.String() {
				settingsId, want = clash.ClashId, []string{"merge", "skip"}
				if clash.Order != 1 {
					t.Errorf("the settings are asked in place %d", clash.Order)
				}
			} else if name := twins[clash.RepoId.String()]; clash.Name != name || clash.Reason != sidecar.SidecarMigrationClashName || clash.KeepBothName != name+" (pixel)" || clash.KeepBothHeld {
				t.Errorf("the wizard asks about %+v, not %s and %s (pixel)", clash, name, name)
			}
			slices.Sort(choices)
			if !clash.Open || clash.Choice != "" || !clash.Detected || !slices.Equal(choices, want) {
				t.Errorf("the wizard asks %+v with %v, not %v", clash, choices, want)
			}
		}
		asked := len(answers) + 1
		if walk.mergesListeners(ctx, t) {
			asked += 1
		}
		if settingsId == nil || clashed.Clashes.Len() != asked || clashed.MovedByteCount != 0 {
			walk.log(t)
			t.Fatalf("the wizard asks %d questions, about the settings: %t", clashed.Clashes.Len(), settingsId != nil)
		}
		if early := walk.act(ctx, t, "start with a clash open", func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
			acts.Start(walk.migrationId, into.SidecarId, callback)
		}); early.Ok || early.Code != "STORAGE_CLASH_OPEN" {
			t.Errorf("a move with clashes open is answered %+v", early)
		}
		if odd := walk.resolve(ctx, t, settingsId, sidecar.SidecarMigrationKeepBoth); odd.Ok {
			t.Errorf("keeping both of the network's settings is answered %+v", odd)
		}
		if answer := walk.resolve(ctx, t, settingsId, sidecar.SidecarMigrationMerge); !answer.Ok {
			t.Fatalf("merge the settings: %+v", answer)
		}
		if run.Chaos {
			// an answer given outlives the app
			reopenHome4Phone(ctx, t, world)
			run.AddFaults(1)
		}
		for _, store := range []*home3Store{islandNotes, islandPhotos, islandDrafts} {
			if answer := walk.resolve(ctx, t, walk.clash(store.repoId).ClashId, answers[store.repoId.String()]); !answer.Ok {
				t.Fatalf("answer a clash: %+v", answer)
			}
		}

		// the app is killed as the move runs, then the phone's network goes, then the NAS restarts, and Sam goes on
		reopenHome4Phone(ctx, t, world)
		walk.unfinished(ctx, t, "after the app was killed")
		walk.resume(ctx, t, "go on after the app was killed")
		walk.await(ctx, t, "a repo to be moved", func(migration *sdk.SidecarMigration) bool { return 0 < migration.MovedByteCount })
		world.Ingress.SetOffline(userVariantPhone, true)
		walk.settles(ctx, t, "the move to stop without a network", sidecar.SidecarMigrationPaused)
		walk.unfinished(ctx, t, "without a network")
		world.Ingress.SetOffline(userVariantPhone, false)
		awaitUserSdkState(ctx, t, world.Phone.app, sidecar.SidecarStateOnline, "")
		world.Nas.Stop()
		walk.resume(ctx, t, "go on with the network back")
		walk.settles(ctx, t, "the move to stop without the NAS", sidecar.SidecarMigrationPaused)
		walk.unfinished(ctx, t, "without the NAS")
		world.Nas.Start(ctx, t)
		world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to reach the NAS again", func(ctx context.Context) (bool, error) {
			return homeStorageStatus(ctx, t, world.Phone.app).HolderReachable, nil
		})
		walk.resume(ctx, t, "go on with the NAS back")

		// what is left is the settings' review: the phone's name, which this device signs
		walk.settles(ctx, t, "the review of the settings", sidecar.SidecarMigrationClashed)
		review := walk.last
		for i := range review.Clashes.Len() {
			clash := review.Clashes.Get(i)
			if clash.ClashId.String() != settingsId.String() {
				if clash.Open {
					t.Errorf("the wizard asks again: %+v", clash)
				}
				continue
			}
			ids := sdk.NewStringList()
			for j := range clash.ReviewItems.Len() {
				item := clash.ReviewItems.Get(j)
				if item.Kind != "name" || !strings.Contains(item.Label, "pixel") {
					t.Errorf("the review lists %+v", item)
				}
				ids.Add(item.ItemId)
			}
			if !clash.Open || !clash.Review || ids.Len() != 1 {
				t.Fatalf("the settings' review reads %+v with %d items", clash, ids.Len())
			}
			if listed, err := world.Laptop.run(ctx, "devices"); err != nil || strings.Contains(listed, "pixel") {
				t.Errorf("before it is signed the laptop reads the phone's name: %q, %v", listed, err)
			}
			walk.acts(ctx, t, "sign the phone's name into the NAS's settings", func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
				acts.ApproveSettings(settingsId, ids, callback)
			})
		}
		done := walk.settles(ctx, t, "the move's end", sidecar.SidecarMigrationDone)

		// what moved is freed at the phone, and what she left stays with the bar
		for _, store := range []*home3Store{islandNotes, islandPhotos, journal} {
			if repo := walk.repo(t, store.repoId); !repo.Finished || repo.Step != string(sidecar.SidecarMigrationStepFreed) {
				t.Errorf("a repo that moved ends as %+v", repo)
			}
		}
		left := walk.repo(t, islandDrafts.repoId)
		if left.Step != string(sidecar.SidecarMigrationStepSkipped) || done.MovedByteCount <= 0 {
			t.Errorf("the repo she left ends as %+v in %+v", left, done)
		}
		app := world.Phone.app
		skipped := struct {
			home3BarLine
			SkippedRepoNames []string `json:"skipped_repos"`
		}{}
		readHome4Bar(ctx, t, app, &skipped)
		if skipped.Kind != "skipped" || skipped.RepoCount != 1 || skipped.ByteCount != left.ByteCount || !slices.Equal(skipped.SkippedRepoNames, []string{drafts}) {
			t.Errorf("with one repo left the bar reads %+v", skipped)
		}

		// both sides' files, on the phone and on the laptop
		opens := func(store *home3Store, files map[string]string) {
			t.Helper()
			for path, text := range files {
				store.awaitOpen(ctx, t, app, path, text)
			}
			store.awaitExport(ctx, t, world.Laptop, files)
		}
		opens(storeNotes, storeNotesFiles)
		opens(storeNotes, islandNotesFiles)
		opens(storePhotos, storePhotosFiles)
		opens(islandPhotos, islandPhotosFiles)
		opens(journal, journalFiles)
		var changedPath, changed string
		awaitPassiveVaultT3(t, ctx, "the laptop to read the names", func(ctx context.Context) (bool, error) {
			words, err := world.Laptop.run(ctx, "evs", "name")
			closing.Screens().Showed("laptop", "names", words)
			return strings.Contains(words, islandPhotos.repoId.String()+"  "+photos+" (pixel)\n") && strings.Contains(words, storePhotos.repoId.String()+"  "+photos+"\n") &&
				!strings.Contains(words, islandDrafts.repoId.String()) && !strings.Contains(words, islandNotes.repoId.String()), err
		})
		awaitPassiveVaultT3(t, ctx, "the laptop to read the phone's name", func(ctx context.Context) (bool, error) {
			listed, err := world.Laptop.run(ctx, "devices")
			return strings.Contains(listed, "pixel"), err
		})
		for path, text := range islandPhotosFiles {
			// she goes on where it is now
			next := text + "and more\n"
			islandPhotos.save(ctx, t, path, next)
			islandPhotos.awaitExport(ctx, t, world.Laptop, map[string]string{path: next})
			changedPath, changed = path, next
			break
		}
		if rows := journal.history(ctx, t, "journal-on-the-phone-0.txt"); len(rows) != 1 {
			t.Errorf("a file written once moved with %d versions", len(rows))
		}
		journal.shows(ctx, t, closing, "phone", world.Phone.app, "journal-on-the-phone-0.txt", journalFiles["journal-on-the-phone-0.txt"])
		journal.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		closing.Screens().Says("laptop", "names", photos+" (pixel)", photos)
		closing.Screens().Showed("phone", "the wizard's end", done.State)
		closing.Screens().Says("phone", "the wizard's end", "done")
		written := slices.Concat(storeNotes.caseFiles("phone", storeNotesFiles), storeNotes.caseFiles("phone", islandNotesFiles),
			storePhotos.caseFiles("phone", storePhotosFiles), islandPhotos.caseFiles("phone", islandPhotosFiles), journal.caseFiles("phone", journalFiles))
		for _, file := range written {
			if file.path == changedPath {
				file.versions = append(file.versions, &caseFileWrite{deviceName: "phone", byteCount: len(changed)})
			}
		}
		// a store of her own is the NAS's log, with one more of each for a repo that moved in as itself
		closing.expect(journal.caseNetwork(written, "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by phone", "repo_grant by phone", "repo_create by phone", "repo_grant by phone", "repo_create by phone", "repo_grant by phone",
			"repo_create by phone", "repo_grant by phone", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The whole of the app's bar, once it has read one.
func readHome4Bar(ctx context.Context, t testing.TB, app *sdk.Sidecar, line any) {
	t.Helper()
	home3Bar(ctx, t, app)
	if err := json.Unmarshal([]byte(app.Storage().Bar()), line); err != nil {
		t.Fatalf("the app's bar: %v", err)
	}
}

// HOME-4's "the destination runs out of room half-way". Sam caps what her NAS holds. The wizard says that all of it
// does not fit, takes no start until she leaves one repo out, and moves nothing meanwhile. Her laptop then fills the
// room the rest needed while a question still stands, and the NAS refuses half-way: the wizard names what does not fit,
// and with room made again she goes on, and nothing she moved is missing.
func TestE2eUserHome4RoomRunsOut(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		notes := privacy.Capture.CanaryText("the notes' name")
		islandNotes, islandNotesFiles := makeHome4Repo(ctx, t, world, run, privacy, notes, "notes on the phone", 1, 0)
		journal, journalFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the journal's name"), "journal on the phone", 3, home4FileByteCount)
		films, _ := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the films' name"), "films on the phone", 6, home4FileByteCount)
		world.OpenNasIsland(ctx, t)
		world.DesignateNas(ctx, t)
		world.JoinNative(ctx, t, world.Laptop)
		joinHome3Phone(ctx, t, world)
		world.Laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
		storeNotes, storeNotesFiles := makeHome4Repo(ctx, t, world, run, privacy, notes, "notes on the nas", 1, 0)
		awaitHome3Waiting(ctx, t, world.Phone.app, "phone")
		walk := newHome4Walk(ctx, t, "phone", func() *sdk.Sidecar { return world.Phone.app })

		// room for the notes and the journal, and for no films
		held := homeStorageStatus(ctx, t, openHomeDesktop(ctx, t, world.Nas)).StoreByteCount
		moving := walk.repo(t, islandNotes.repoId).ByteCount + walk.repo(t, journal.repoId).ByteCount
		room := moving + home4FileByteCount
		capUserHome5Nas(ctx, t, world.Nas, fmt.Sprintf("%dB", held+room), "capped at ")
		userRecoveryWait(ctx, t, "the phone to read the NAS's cap", func() (bool, error) {
			// the storage screen asks the holder again as the app comes to the front
			world.Phone.app.SetForeground(false)
			world.Phone.app.SetForeground(true)
			status := homeStorageStatus(ctx, t, world.Phone.app)
			return status.CapByteCount == held+room, fmt.Errorf("it reads %+v", status)
		})
		walk.start(ctx, t, "start the move")
		short := walk.settles(ctx, t, "the wizard's word on the room", sidecar.SidecarMigrationPaused)
		if !short.NeedsReview || short.Reviewed || short.RoomByteCount < 0 || short.ByteCount <= short.RoomByteCount || short.MovedByteCount != 0 {
			walk.log(t)
			t.Fatalf("a move that does not fit reads %+v", short)
		}
		if refused := walk.act(ctx, t, "go on with a move that does not fit", func(acts *sdk.SidecarMigrations, callback sdk.SidecarResultCallback) {
			acts.Start(walk.migrationId, short.DestinationId, callback)
		}); refused.Ok || refused.Code != sidecar.StorageRefusalNoRoom {
			t.Errorf("a move that does not fit is answered %+v", refused)
		}
		if answer := walk.resolve(ctx, t, films.repoId, sidecar.SidecarMigrationSkip); !answer.Ok {
			t.Fatalf("leave the films on the phone: %+v", answer)
		}
		if fits := walk.read(ctx, t); fits.RoomByteCount < fits.ByteCount || fits.ByteCount != short.ByteCount-walk.repo(t, films.repoId).ByteCount {
			t.Fatalf("without the films the move reads %+v", fits)
		}
		walk.start(ctx, t, "go on without the films")
		walk.settles(ctx, t, "the question about the notes", sidecar.SidecarMigrationClashed)
		walk.mergesListeners(ctx, t)

		// the laptop fills the room while the question stands, until the NAS takes no more of it
		filled, fillers := 0, map[string]string{}
		for ; ; filled++ {
			if filled == home4FillerCount {
				t.Fatalf("the NAS took %d files of the laptop past its cap", filled)
			}
			var wrote struct {
				Status string `json:"status"`
			}
			path := fmt.Sprintf("filler-%d.txt", filled)
			// the run's seed, so that a failed run can be made again as it was
			filler := privacy.Capture.CanaryText("the laptop's filler") + "\n" + home4Text(rand.New(rand.NewPCG(run.Seed, uint64(filled))), home4FileByteCount/4)
			refusal, err := callUserStartSelectionMcp(ctx, world.Laptop.s5NativeUr, world.Laptop.dir, "evs_write", map[string]any{
				"repo": storeNotes.repoId.String(), "path": path, "content": filler, "base_version": 0}, &wrote)
			if err != nil {
				t.Fatalf("write on the laptop: %v", err)
			}
			if refusal != nil {
				if !strings.Contains(refusal.Message, "EVS_QUOTA_LIMIT") {
					t.Fatalf("a full NAS answers the laptop %+v\n%s", refusal, world.Laptop.recentLog())
				}
				break
			}
			fillers[path] = filler
			if wrote.Status == "queued" {
				// the laptop had lost the NAS for a moment: the file goes once the NAS is there again, or waits on for room
				if !storeNotes.deliveredOrFull(ctx, t) {
					break
				}
				if _, err := storeNotes.repo(storeNotes.core()).History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}); err != nil {
					t.Fatalf("the laptop's file that waited: %v", err)
				}
			} else if wrote.Status != "written" {
				t.Fatalf("the laptop's file beside the move is %s", wrote.Status)
			}
		}
		if filled == 0 {
			t.Fatal("the NAS took nothing of the laptop, with room for some")
		}
		if answer := walk.resolve(ctx, t, walk.clash(islandNotes.repoId).ClashId, sidecar.SidecarMigrationMerge); !answer.Ok {
			t.Fatalf("merge the notes: %+v", answer)
		}
		noRoom := func(clash *sdk.SidecarMigrationClash) bool {
			return clash != nil && clash.Open && !clash.Detected && clash.Reason == sidecar.SidecarMigrationClashNoRoom && clash.Choices.Len() == 2
		}
		walk.settles(ctx, t, "the NAS to run out of room", sidecar.SidecarMigrationClashed)
		if clash := walk.clash(journal.repoId); !noRoom(clash) || walk.repo(t, journal.repoId).Finished {
			walk.log(t)
			t.Fatalf("a full NAS leaves the journal's clash as %+v", clash)
		} else {
			closing.Screens().Showed("phone", "the wizard with the NAS full", clash.Name+": "+clash.Reason)
			closing.Screens().Says("phone", "the wizard with the NAS full", clash.Name, sidecar.SidecarMigrationClashNoRoom)
		}
		walk.mergesListeners(ctx, t)
		walk.unfinished(ctx, t, "with the NAS full")
		if run.Chaos {
			// it waits over a restart of either, and the app opened again shows the same question before he answers it
			reopenHome4Phone(ctx, t, world)
			run.AddFaults(1)
			walk.settles(ctx, t, "the full NAS's question in the app opened again", sidecar.SidecarMigrationClashed)
			if clash := walk.clash(journal.repoId); !noRoom(clash) {
				walk.log(t)
				t.Fatalf("the app opened again shows the journal's clash as %+v", clash)
			}
		}
		// asked to try again with no room made, it says so again
		if answer := walk.resolve(ctx, t, journal.repoId, sidecar.SidecarMigrationRetry); !answer.Ok {
			t.Fatalf("try the journal again: %+v", answer)
		}
		walk.settles(ctx, t, "the full NAS to refuse again", sidecar.SidecarMigrationClashed)
		capUserHome5Nas(ctx, t, world.Nas, "none", "cap lifted")
		for walk.last.State == string(sidecar.SidecarMigrationClashed) {
			raised := -1
			for i := range walk.last.Clashes.Len() {
				if noRoom(walk.last.Clashes.Get(i)) {
					raised = i
				}
			}
			if 0 <= raised {
				if answer := walk.resolve(ctx, t, walk.last.Clashes.Get(raised).ClashId, sidecar.SidecarMigrationRetry); !answer.Ok {
					t.Fatalf("try again with room: %+v", answer)
				}
			} else if !walk.mergesListeners(ctx, t) {
				walk.log(t)
				t.Fatal("with room again the move waits for something else")
			}
			walk.await(ctx, t, "the move to go on with room again", func(migration *sdk.SidecarMigration) bool {
				return !migration.Running && migration.State != string(sidecar.SidecarMigrationRunning)
			})
		}
		walk.settles(ctx, t, "the move's end", sidecar.SidecarMigrationDone)
		// with room again nothing waits, a file the full NAS kept waiting included
		storeNotes.delivered(ctx, t)
		for path, text := range journalFiles {
			journal.awaitOpen(ctx, t, world.Phone.app, path, text)
		}
		journal.awaitExport(ctx, t, world.Laptop, journalFiles)
		storeNotes.awaitExport(ctx, t, world.Laptop, islandNotesFiles)
		storeNotes.awaitExport(ctx, t, world.Laptop, storeNotesFiles)
		if bar := home3Bar(ctx, t, world.Phone.app); bar.Kind != "skipped" || bar.RepoCount != 1 {
			t.Errorf("with the films left the bar reads %+v", bar)
		}
		journal.shows(ctx, t, closing, "phone", world.Phone.app, "journal-on-the-phone-0.txt", journalFiles["journal-on-the-phone-0.txt"])
		journal.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		closing.expect(journal.caseNetwork(slices.Concat(storeNotes.caseFiles("phone", storeNotesFiles), storeNotes.caseFiles("phone", islandNotesFiles),
			storeNotes.caseFiles("laptop", fillers), journal.caseFiles("phone", journalFiles)),
			"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-4 into the plan's storage. Sam's NAS holds her network's store, with a git repo of her laptop's and her phone's
// photos. On her compute plan nothing moves by itself: each device offers the move of what the NAS holds, and none shows a
// move. She starts it at the NAS's terminal and closes her phone's app, and the NAS goes off once the hosted service has
// its log: the laptop's app and the phone's, open again, each show the NAS's move, which neither of them may start. The NAS
// goes on by itself as it is back, and again after it lost its network. With chaos evs then leaves one repo's cut-over unconfirmed, which the NAS repeats. The laptop pushes
// meanwhile, and what it pushed is in the hosted store with the rest. No device's bar is left.
func moveHome4IntoPlan(t *testing.T, run *userVariantRun, closing *caseClose) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		asksHome7Plan(settings)
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 12*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone := journey.clone(ctx, t, laptop)
		text, notes := "", &caseRepoFile{path: "notes.txt"}
		write := func(line string) {
			t.Helper()
			text += privacy.Capture.CanaryText(line) + "\n"
			notes.versions = append(notes.versions, &caseFileWrite{deviceName: "laptop", byteCount: len(text)})
			clone.commit(ctx, t, "notes.txt", text, line)
			// a repo at its cut-over takes no push for a moment, and git is run again
			userRecoveryWait(ctx, t, "the laptop's push: "+line, func() (bool, error) {
				printed, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
				if err != nil {
					return false, fmt.Errorf("%w: %s", err, printed)
				}
				return true, nil
			})
		}
		write("Start the notes")
		photos, photosFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the photos' name"), "photos on the phone", 12, home4FileByteCount)
		if err := sidecart3.GrantComputePlan(ctx, server.Id(world.NetworkId()), settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		// a device hears of a new plan as it starts, and the NAS goes on holding the store
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}

		apps := map[string]*sdk.Sidecar{"phone": world.Phone.app, "laptop": openHomeDesktop(ctx, t, laptop), "nas": openHomeDesktop(ctx, t, nas)}
		bars := func() map[string]*home3BarLine {
			lines := map[string]*home3BarLine{}
			for device, app := range apps {
				if device == "phone" {
					// she takes the phone out to look: an app asks the store's holder again as it comes to the front
					app.SetForeground(false)
					app.SetForeground(true)
				}
				home4Migrations(ctx, t, app)
				lines[device] = home3Bar(ctx, t, app)
			}
			return lines
		}

		// the plan alone moves nothing: every device offers it (DESIGN-UI ST13), and none shows a move that nobody started
		awaitHome7Offer(ctx, t, world, apps)
		awaitFeatWords(ctx, t, nas, "Your storage can move to URnetwork.", "storage", "migrate")
		if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != "" {
			t.Fatalf("the NAS has a move that nobody started:\n%s", words)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d that nobody moved", tip)
		}

		// she starts it at the NAS and closes the phone's app, and the NAS goes off once the hosted service has its log
		moving := nas.Terminal(ctx, t, "storage", "migrate")
		moving.Await("[y/N] ")
		closeTime := time.Now()
		if err := world.Phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		moving.Answer("yes")
		if err := apps["nas"].CloseAndWait(ctx); err != nil {
			t.Fatalf("close the NAS's app: %v", err)
		}
		cutOff := cutsOffFeatMoveUp(ctx, t, world, moving)

		// the phone's app, open again, finds the network's log at the hosted service. Before it is there a phone that starts
		// has none to stand on: it keeps the tail of a log alone and reads the rest again from its store
		world.Phone.app = openUserSdkApp(t, world.Phone)
		s12SdkResult(ctx, t, "unlock the app", func(callback sdk.SidecarResultCallback) { world.Phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, world.Phone.app, sidecar.SidecarStateOnline, "")
		apps["phone"] = world.Phone.app

		// both of her other devices show the one move, by the NAS's name, and leave it to the NAS
		shown := map[string]*sdk.SidecarMigration{}
		for _, device := range []string{"laptop", "phone"} {
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the NAS's move on the "+device, func(ctx context.Context) (bool, error) {
				migrations := home4Migrations(ctx, t, apps[device])
				if migrations.Len() != 1 {
					return false, nil
				}
				shown[device] = migrations.Get(0)
				return true, nil
			})
			if move := shown[device]; move.DriverName != "nas" || move.Driver || move.State != string(sidecar.SidecarMigrationRunning) ||
				move.Source != sdk.SidecarStorageStoreNetwork || move.Destination != sdk.SidecarStorageStoreHosted {
				t.Errorf("the %s shows the NAS's move as %+v", device, move)
			}
		}
		if laptops, phones := shown["laptop"].MigrationId.String(), shown["phone"].MigrationId.String(); laptops != phones {
			t.Errorf("the laptop shows move %s and the phone %s", laptops, phones)
		}

		// back on, the NAS goes on by itself, and the laptop pushes meanwhile
		notOver := func(when string) {
			t.Helper()
			if state, words := userHome5NasStatus(ctx, t, nas); state.Migration == string(sidecar.SidecarMigrationDone) || state.Migration == "" {
				t.Fatalf("%s the move was over already:\n%s\nthe terminal ended with %s", when, words, cutOff)
			}
		}
		// evs answers no cut-over until the NAS has lost its network, so that the move is under way then
		held := world.Ingress.AddFault(userVariantFault{Device: userVariantNas, Service: "evs", Method: http.MethodPost,
			PathPrefix: "/evs/v1/repos/", PathSuffix: "/activate", Status: http.StatusServiceUnavailable})
		nas.Start(ctx, t)
		apps["nas"] = openHomeDesktop(ctx, t, nas)
		notOver("once the NAS had restarted")
		awaitPassiveVaultWithinT3(t, ctx, home4MoveTimeout, "the NAS to go on with its move by itself", func(ctx context.Context) (bool, error) {
			return 0 < held.Acted(), nil
		})

		// it loses its network, and goes on by itself with it back, while the laptop pushes
		world.Ingress.SetOffline(userVariantNas, true)
		held.Stop()
		notOver("without a network")
		// with chaos evs refuses the next repo's cut-over once, or makes it and its answer is lost: the NAS asks again by
		// itself, and the move does not stop
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{
			Device: userVariantNas, Service: "evs", Method: http.MethodPost, PathPrefix: "/evs/v1/repos/", PathSuffix: "/activate"})
		world.Ingress.SetOffline(userVariantNas, false)
		write("Go on while the store moves")
		awaitHome4NasMove(ctx, t, nas, home4MoveTimeout, "the NAS's store to be moved", func(state *sidecar.DaemonStorageState) bool {
			return state.Migration == string(sidecar.SidecarMigrationDone)
		})
		disturbed()
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		write("Go on from the laptop")

		// The NAS opens a session with the phone as its daemon starts again, and an app that is back within the handshake's
		// minute answers it.
		if time.Minute <= time.Since(closeTime) {
			if err := closing.Surprises().Expect("the phone's app was closed for the whole minute that the NAS, started again meanwhile, may have waited for it",
				sidecartest.CaseSurpriseError, `\[tls\]`+nas.Binding.ClientId.String()+` client c=false `+
					world.Phone.app.Core().Identity().ClientId.String()+caseHandshakeUnanswered, 0, 1); err != nil {
				t.Fatal(err)
			}
		}

		// it is all in the hosted store, for each device and with the NAS off
		if held := userHome7HostedByteCount(ctx, t, world); held < 12*home4FileByteCount {
			t.Errorf("the hosted store holds %d bytes of the moved store", held)
		}
		userRecoveryWait(ctx, t, "no line on any device", func() (bool, error) {
			lines := bars()
			return lines["nas"].Kind == "none" && lines["phone"].Kind == "none" && lines["laptop"].Kind == "none",
				fmt.Errorf("the bars read %+v on the NAS, %+v on the phone, %+v on the laptop", lines["nas"], lines["phone"], lines["laptop"])
		})
		awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
		nas.Stop()
		for path, content := range photosFiles {
			photos.awaitOpen(ctx, t, world.Phone.app, path, content)
		}
		photos.awaitExport(ctx, t, laptop, photosFiles)
		write("Go on in the hosted store")
		fresh := journey.clone(ctx, t, laptop)
		if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("a new clone from the hosted store is at %s, not %s", have, want)
		}
		if commits := strings.TrimSpace(fresh.run(ctx, t, "rev-list", "--count", "HEAD")); commits != "4" {
			t.Errorf("a new clone from the hosted store holds %s commits, not the 4 she made", commits)
		}
		privacy.Check(ctx, t)
		notes.repo = world.Phone.app.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		closing.Screens().Showed("laptop", "notes", fresh.run(ctx, t, "show", "HEAD:notes.txt"))
		closing.Screens().Says("laptop", "notes", strings.TrimSpace(text))
		for line := range strings.Lines(text) {
			closing.Plant(closing.currentCapture(), "a line of the notes", strings.TrimSpace(line))
		}
		// the hosted store goes on with the NAS's log, and the NAS makes the phone's photos the network's
		expected := photos.caseNetwork(append(photos.caseFiles("phone", photosFiles), notes), "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by laptop", "repo_create by phone", "repo_grant by phone",
			// her yes to the move made the NAS an admin of what her laptop and her phone made (owner decision 1619)
			"repo_admin by nas", "repo_admin by nas",
			// the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is deleted
			"indexer_set by nas")
		expected.community, expected.reached = false, true
		requireVaultAdmins(t, expected.client, world.Nas)
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}
