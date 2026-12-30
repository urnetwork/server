//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-1 on every variant, with a stock ur and stock git on both devices.

package sidecare2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userStore1Desktop = "desktop"
	// how many clones push at once
	userStore1CloneCount = 8
	// the file whose push loses its network half way
	userStore1CutFileByteCount = 6 * 1024 * 1024
	// how many answers the network cuts in their middle as the other device reads that file: more than the tries of a read
	// that keeps nothing of a cut answer (EvsSettings.ReadRetryCount)
	userStore1CutAnswerCount = 5
	// how long a push may take to reach the other device's app
	userStore1HintLimit = 2 * time.Second
	// how many pushes at least the hint is held to: the ones before the clones' and each clone's own
	userStore1HintLeast = 4 + userStore1CloneCount
	// the device of this process that signed the hosted network's genesis
	userStore1Owner = "first device"
)

// STORE-1's hosted journey with a stock `ur` and stock git on both devices, beside TestE2eUserStore1's daemons of this
// process: here the store goes away before a push and the network in the middle of one, Redis is lost with every lease
// in it, and eight clones push main at once.
func TestE2eUserStore1Native(t *testing.T) {
	runUserStore1Native(t, newUserVariantRun(t, "STORE-1", userVariantHosted))
}

// STORE-1, every device a stock `ur` with stock git: on hosted and on store Dana's laptop and desktop clone the repo her
// phone made, over evs or over her NAS; on island her laptop makes the repo itself and keeps two clones. With chaos the
// store goes away once more, at a point the seed picks.
func runUserStore1Native(t *testing.T, run *userVariantRun) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	laptopGit := userStoreLaptopGit(t, git)
	closing := newCaseClose(t, "STORE-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		onHosted, withPhone := run.Variant == userVariantHosted, run.Variant != userVariantIsland
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = withPhone, true
		settings.GitBinaries = map[string]string{userVariantLaptop: laptopGit}
		settings.Configure = append(settings.Configure, closing.join)
		if onHosted {
			settings.Configure = append(settings.Configure, userStoreSetUpInSeconds)
		}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary),
			author: privacy.Capture.CanaryText("commit author"), fileName: privacy.Capture.CanaryText("file name") + ".txt"}
		laptop, desktop, fileName, repoName := world.Laptop, world.Laptop, journey.fileName, privacy.Capture.CanaryText("repo name")
		var changes userStoreRepoChanges
		var hints *userStoreHintLog
		if withPhone {
			desktop = world.AddNative(ctx, t, userStore1Desktop)
			journey.repoId, err = sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
				world.Phone.app.GetEvs().CreateRepo("general", repoName, false, callback)
			}))
			if err != nil {
				t.Fatal(err)
			}
			world.Grant(ctx, t, journey.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
			world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
				RepoId: journey.repoId.Bytes(), SidecarId: desktop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
			})
			journey.desktop, journey.holder = desktop, world.Nas
			changes = make(userStoreRepoChanges, 256)
			if onHosted {
				origin := newUserStoreEvsOrigin(t, world.World)
				hints = newUserStoreHintLog(origin, sidecar.Id(journey.repoId.Bytes()))
				listenHints := world.Phone.app.GetEvs().AddRepoChangeListener(journey.repoId, hints)
				defer listenHints.Close()
				origin.awaitLease(ctx, t, userStoreLease{repoId: journey.repoId.String(), sidecarId: world.Phone.app.GetSidecarId().String()})
			}
			listen := world.Phone.app.GetEvs().AddRepoChangeListener(journey.repoId, changes)
			defer listen.Close()
		} else {
			journey.holder, journey.desktop = laptop, laptop
			journey.repoId = journey.makeRepo(ctx, t, laptop, repoName)
		}
		journey.awaitRepo(ctx, t, laptop)
		journey.awaitRepo(ctx, t, desktop)
		journey.nameRepo(ctx, t, closing, repoName)
		first, second := journey.clone(ctx, t, laptop), journey.clone(ctx, t, desktop)

		// the first push, and the notice that shows the phone's subscription stands
		first.commit(ctx, t, fileName, "original notes\n", "Start the notes")
		initial := first.head(ctx, t)
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		journey.awaitNotice(ctx, t, changes, nil)
		second.run(ctx, t, "pull", "--ff-only", "origin", "main")
		if head := second.head(ctx, t); head != initial {
			t.Fatalf("the other clone pulled %s, want %s", head, initial)
		}
		journey.checkpoint(ctx, t, 0)

		// both commit, and the second push waits for a merge
		body, message := privacy.Capture.CanaryText("committed file")+"\n", privacy.Capture.CanaryText("commit message")
		second.commit(ctx, t, "desktop.txt", "notes from the other clone\n", "Add notes")
		first.commit(ctx, t, fileName, body, message)
		if committer := first.run(ctx, t, "show", "-s", "--format=%ce"); committer != laptop.Binding.ClientId.String()+"@ur.invalid" {
			t.Fatalf("the laptop's commit has the committer %s", committer)
		}
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		pushed := time.Now()
		journey.awaitNotice(ctx, t, changes, &pushed)
		if withPhone {
			file := userFindRead(ctx, t, world.Phone.app.GetEvs(), journey.repoId, fileName, 0)
			if string(file.Data) != body || file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptop.Binding.SidecarId.String() {
				t.Fatal("the app does not open the file the laptop pushed")
			}
		}
		if output, err := second.try(ctx, "push", "origin", "HEAD:refs/heads/main"); err == nil || !(strings.Contains(output, "non-fast-forward") || strings.Contains(output, "fetch first")) {
			t.Fatalf("a push over the other clone's was not refused as no fast-forward: %v\n%s", err, output)
		} else {
			closing.Screens().Showed(desktop.Name, "divergent push", output)
			closing.Screens().SaysError(desktop.Name, "divergent push", "rejected", "git pull")
		}
		second.run(ctx, t, "fetch", "origin")
		second.run(ctx, t, "merge", "--no-ff", "--no-edit", "origin/main")
		merged := second.head(ctx, t)
		second.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		journey.checkpoint(ctx, t, 1)

		// a branch and a tag come and go
		second.run(ctx, t, "push", "origin", "HEAD:refs/heads/draft", "HEAD:refs/tags/snapshot")
		first.awaitRefs(ctx, t, "the pushed branch and tag", merged+"\trefs/heads/draft\n"+merged+"\trefs/tags/snapshot", "refs/heads/draft", "refs/tags/snapshot")
		second.run(ctx, t, "push", "origin", ":refs/heads/draft", ":refs/tags/snapshot")
		first.awaitRefs(ctx, t, "the branch and tag gone", "", "refs/heads/draft", "refs/tags/snapshot")

		// history by another committer goes in by import alone
		second.run(ctx, t, "switch", "--quiet", "-c", "unregistered")
		second.run(ctx, t, "-c", "committer.email=another@people.example", "commit", "--quiet", "--allow-empty", "-m", "Another committer")
		if output, err := second.try(ctx, "push", "origin", "HEAD:refs/heads/unregistered"); err == nil || !strings.Contains(output, "history by others goes in with ur evs import") {
			t.Fatalf("a push by another committer was not refused: %v\n%s", err, output)
		} else {
			closing.Screens().Showed(desktop.Name, "refused push", output)
			closing.Screens().SaysError(desktop.Name, "refused push", "history by others", "ur evs import")
		}
		closing.Effects().Refused("commit", "Another committer")
		if refs := first.run(ctx, t, "ls-remote", "origin", "refs/heads/unregistered"); refs != "" {
			t.Fatalf("the refused branch is on the remote: %s", refs)
		}
		second.run(ctx, t, "switch", "--quiet", "main")
		if withPhone {
			journey.pushWithoutTheRight(ctx, t, closing)
		}

		// the store's device restarts around a push, then the network goes away in the middle of another
		journey.pushAcrossRestart(ctx, t, second)
		if withPhone {
			var cut <-chan struct{}
			if onHosted {
				cut = world.Ingress.CutAnswers(laptop.Name, "evs", userStore1CutFileByteCount/8, userStore1CutAnswerCount)
			}
			journey.pushAcrossCut(ctx, t, second, userStore1Desktop)
			if onHosted {
				journey.pullAcrossCuts(ctx, t, first, second, cut)
			}
		} else {
			// one device that holds its own store needs no network at all
			world.Ingress.SetOffline(userVariantLaptop, true)
			second.commit(ctx, t, "offline.txt", "written with no network\n", "Write with no network")
			second.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			world.Ingress.SetOffline(userVariantLaptop, false)
		}
		first.run(ctx, t, "pull", "--ff-only", "origin", "main")

		// eight clones push at once, each merging what came before its own, and on hosted once more with no Redis key
		// and no connection to it left
		journey.pushTogether(ctx, t, "clone", laptop, desktop)
		if onHosted {
			hints.check(ctx, t, userStore1HintLeast, userStore1HintLimit)
			restart := sidecart3.NewRedisRestart()
			// a poll that meets several cut connections of its pool one after the other says so and is made again
			if err := closing.Surprises().Expect("the case cuts every connection to Redis: a listener's poll in that moment fails, and its next one reads again",
				sidecartest.CaseSurpriseError, `Unexpected error: \{"error":"[^"]*(EOF|connection reset by peer|broken pipe)".*server\.redisWithClient\.`, 0, 8); err != nil {
				t.Fatal(err)
			}
			if err := restart.Disrupt(ctx); err != nil || restart.KilledCount() == 0 {
				t.Fatalf("Redis was not lost: %v (%d connections cut)", err, restart.KilledCount())
			}
			journey.pushTogether(ctx, t, "after-redis", laptop, desktop)
		}
		journey.checkpoint(ctx, t, 2)
		fresh := journey.clone(ctx, t, laptop)
		for _, clone := range []*userStore1Clone{first, second} {
			clone.run(ctx, t, "pull", "--ff-only", "origin", "main")
		}
		for _, clone := range []*userStore1Clone{first, second, fresh} {
			if head := clone.head(ctx, t); head != fresh.head(ctx, t) {
				t.Fatalf("two clones end on %s and %s", head, fresh.head(ctx, t))
			}
			for _, commit := range append([]string{initial, merged}, journey.acknowledged...) {
				clone.run(ctx, t, "merge-base", "--is-ancestor", commit, "HEAD")
			}
			clone.run(ctx, t, "fsck", "--strict")
		}

		if !onHosted {
			if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
				t.Errorf("a Community network's repo went to the hosted services: %+v", calls)
			}
			if tip := world.HostedTip(ctx, t); tip != 0 {
				t.Errorf("api holds a log to %d", tip)
			}
		}
		privacy.Check(ctx, t)
		journey.arrangeClose(ctx, t, closing, fresh, second.head(ctx, t), body, message)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// What the shared close reads of the journey: every commit once, by its subject, in a clone made after all of them,
// where merges are the race's and not counted, main where the other clone has it at head, each file's versions by the
// device that signed them, nothing of Dana's network on a server, and her words on her devices.
func (self *userStore1Journey) arrangeClose(ctx context.Context, t testing.TB, closing *caseClose, fresh *userStore1Clone, head string, body string, message string) {
	t.Helper()
	world, laptop := self.world, self.world.Laptop
	capture := world.World.T3().Net().Capture()
	closing.Plant(capture, "committed file", body)
	closing.Plant(capture, "commit message", message)
	closing.Plant(capture, "commit author", self.author)
	effects := closing.Effects()
	across := "Add a large file"
	if world.Phone == nil {
		across = "Write with no network"
	}
	for _, subject := range []string{"Start the notes", "Add notes", message, "Save across a restart", across} {
		effects.Did("commit", subject)
	}
	for _, clone := range self.together {
		effects.Did("commit", clone.message)
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := fresh.try(ctx, "log", "--all", "--no-merges", "--format=%s")
		return strings.Split(strings.TrimSpace(output), "\n"), err
	})
	effects.Did("ref", "refs/heads/main at "+head)
	effects.Read("ref", func(ctx context.Context) ([]string, error) {
		output, err := fresh.try(ctx, "ls-remote", "--refs", "origin")
		refs := []string{}
		for line := range strings.Lines(output) {
			if commit, ref, found := strings.Cut(strings.TrimSpace(line), "\t"); found {
				refs = append(refs, ref+" at "+commit)
			}
		}
		return refs, err
	})
	screens := closing.Screens()
	screens.Showed(laptop.Name, "log", fresh.run(ctx, t, "log", "--format=%an%n%s", "HEAD"))
	screens.Says(laptop.Name, "log", message, self.author)
	screens.Reads(laptop.Name, "notes", func(ctx context.Context) (string, error) {
		return fresh.try(ctx, "show", "HEAD:"+self.fileName)
	})
	screens.Says(laptop.Name, "notes", body)
	repoId := sidecar.Id(self.repoId.Bytes())
	if world.Phone == nil {
		closing.leaveOut("the island's log is on the laptop's `ur` alone, which verified it, and STORE-1 on store reads one from a second device",
			sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptop.Binding.SidecarId}, repoId)
		closing.transferLedger(world.Network).MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		return
	}
	core := world.Phone.app.Core()
	repo := core.EvsClient().Repo(repoId)
	desktop := self.desktop
	files := []*caseRepoFile{
		{repo: repo, path: self.fileName, versions: []*caseFileWrite{{deviceName: laptop.Name}, {deviceName: laptop.Name, byteCount: len(body)}}},
	}
	for _, path := range []string{"desktop.txt", "restart.txt", "large.bin"} {
		files = append(files, &caseRepoFile{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: desktop.Name}}})
	}
	for _, clone := range self.together {
		files = append(files, &caseRepoFile{repo: repo, path: clone.path, versions: []*caseFileWrite{{deviceName: clone.deviceName}}})
	}
	screens.Reads("phone", "notes", func(ctx context.Context) (string, error) {
		var content strings.Builder
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.fileName, Fresh: true}, &content)
		return content.String(), err
	})
	screens.Says("phone", "notes", body)
	deviceNames := map[sidecar.Id]string{
		laptop.Binding.SidecarId: laptop.Name, desktop.Binding.SidecarId: desktop.Name, core.Identity().SidecarId: "phone",
	}
	// the device that admits the others: her NAS, or on hosted the one that signed her network's genesis
	statements, first := []string{}, userStore1Owner
	if world.Nas != nil {
		first = world.Nas.Name
		deviceNames[world.Nas.Binding.SidecarId] = first
		statements = append(statements, "indexer_set by "+first)
	} else {
		deviceNames[world.Owner.Sidecar().Identity().SidecarId] = first
	}
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: world.Nas != nil, deviceNames: deviceNames, files: files,
		statements: append(statements, "sidecar_admit by "+first, "sidecar_admit by "+first, "sidecar_admit by "+first,
			"repo_create by phone", "repo_grant by phone", "repo_admin by phone", "repo_create by phone", "repo_grant by phone"),
	})
}

// One repo and its devices as STORE-1 goes on with them.
type userStore1Journey struct {
	world  *userVariantWorld
	run    *userVariantRun
	git    string
	tools  string
	author string
	// the first pushed file
	fileName string
	repoId   *sdk.Id
	// the repo's name in the network's config, which its clones' addresses then have; empty for the repo's id
	repoName string
	// the device that holds the store, none on hosted, whose store is evs
	holder *userVariantNative
	// the other device with a clone, the laptop itself on an island
	desktop *userVariantNative
	// what the clones that pushed at once committed
	together []*userStore1Commit
	// commits whose push was acknowledged
	acknowledged []string
}

// One commit of a clone that pushed beside others.
type userStore1Commit struct {
	deviceName string
	path       string
	message    string
}

// A clone in a working folder of a device's.
type userStore1Clone struct {
	*userStartReturnGit
	journey *userStore1Journey
	native  *userVariantNative
}

// `ur` and git's remote helper as a package installs them.
func userStore1Tools(t testing.TB, binary string) string {
	t.Helper()
	tools := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur", "git-credential-ur"} {
		if err := os.Symlink(binary, filepath.Join(tools, name)); err != nil {
			t.Fatal(err)
		}
	}
	return tools
}

var userStore1Mounted = regexp.MustCompile(`repo ([0-9a-f-]{36}) is mounted for `)

// makeFolder's repo, for a case whose folders are its clones.
func (self *userStore1Journey) makeRepo(ctx context.Context, t testing.TB, native *userVariantNative, name string) *sdk.Id {
	t.Helper()
	_, repoId, _ := self.makeFolder(ctx, t, native, name)
	return repoId
}

// `ur mount add` in a new folder, which makes the repo after Dana's yes. Answers the folder, its repo and what `ur` said.
func (self *userStore1Journey) makeFolder(ctx context.Context, t testing.TB, native *userVariantNative, name string) (*userStore1Clone, *sdk.Id, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clone := &userStore1Clone{journey: self, native: native, userStartReturnGit: self.gitIn(native, dir)}
	clone.run(ctx, t, "init", "--quiet", "-b", "main")
	terminal := native.Terminal(ctx, t, "mount", "add", dir)
	if screen := terminal.Await("[y/N] "); !strings.Contains(screen, dir) {
		t.Fatalf("ur mount add asks about another folder: %q", screen)
	}
	terminal.Answer("yes")
	words := terminal.Finish()
	mounted := userStore1Mounted.FindStringSubmatch(words)
	if mounted == nil {
		t.Fatalf("ur mount add names no repo: %q", words)
	}
	repoId, err := sdk.ParseId(mounted[1])
	if err != nil {
		t.Fatal(err)
	}
	return clone, repoId, words
}

// Dana names the repo, in her phone's app or at her island's terminal, and each device that will clone it by that name
// says it back.
func (self *userStore1Journey) nameRepo(ctx context.Context, t testing.TB, closing *caseClose, name string) {
	t.Helper()
	laptop := self.world.Laptop
	if self.world.Phone != nil {
		evs := self.world.Phone.app.GetEvs()
		userVariantResult(ctx, t, "name the repo", func(callback sdk.SidecarResultCallback) {
			evs.SetRepoName(self.repoId, name, callback)
		})
		if shown := evs.RepoName(self.repoId); shown != name {
			t.Fatalf("the phone shows the repo as %q", shown)
		}
	} else {
		naming := laptop.Terminal(ctx, t, "evs", "name", self.repoId.String(), name)
		naming.Await("[y/N] ")
		naming.Answer("yes")
		naming.Finish()
	}
	for _, native := range []*userVariantNative{laptop, self.desktop} {
		listed := ""
		userRecoveryWait(ctx, t, "the repo's name on "+native.Name, func() (bool, error) {
			output, err := native.run(ctx, "evs", "name", self.repoId.String())
			listed = output
			return err == nil && strings.TrimSpace(output) == self.repoId.String()+"  "+name, fmt.Errorf("%w: %s", err, output)
		})
		closing.Screens().Showed(native.Name, "repo's name", listed)
		closing.Screens().Says(native.Name, "repo's name", name)
	}
	self.repoName = name
}

// Waits until a device knows of the repo made a moment ago on another, as it does by the time a person turns to it.
func (self *userStore1Journey) awaitRepo(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	userRecoveryWait(ctx, t, "Dana's repo on "+native.Name, func() (bool, error) {
		output, err := native.run(ctx, "evs", "ls", self.repoId.String())
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, output)
		}
		return err == nil, err
	})
}

// The machine's own Git in dir, with ur's helper on its path.
func (self *userStore1Journey) gitIn(native *userVariantNative, dir string) *userStartReturnGit {
	binary, path := self.git, os.Getenv("PATH")
	if own := native.world.Settings.GitBinaries[native.Name]; own != "" {
		binary, path = own, userStoreGitPath(own)
	}
	return &userStartReturnGit{binary: binary, dir: dir,
		env: append(append([]string(nil), native.env...), "PATH="+self.tools+string(os.PathListSeparator)+path)}
}

// `git clone ur://…` on a device, by the repo's name where it has one, then `ur mount add` for its committer.
func (self *userStore1Journey) clone(ctx context.Context, t testing.TB, native *userVariantNative) *userStore1Clone {
	t.Helper()
	parent := t.TempDir()
	url := "ur://" + self.world.NetworkId().String() + "/" + cmp.Or(self.repoName, "id:"+self.repoId.String())
	self.gitIn(native, parent).run(ctx, t, "clone", "--quiet", url, "notes")
	clone := &userStore1Clone{journey: self, native: native, userStartReturnGit: self.gitIn(native, filepath.Join(parent, "notes"))}
	if output, err := native.run(ctx, "mount", "add", clone.dir, "--repo="+self.repoId.String()); err != nil {
		t.Fatalf("ur mount add on the %s: %v\n%s", native.Name, err, output)
	}
	clone.run(ctx, t, "config", "user.name", self.author)
	clone.run(ctx, t, "config", "user.email", "dana@people.example")
	clone.run(ctx, t, "switch", "--quiet", "-C", "main")
	return clone
}

// The commit the clone stands at.
func (self *userStore1Clone) head(ctx context.Context, t testing.TB) string {
	t.Helper()
	return self.run(ctx, t, "rev-parse", "HEAD")
}

// A git command that must go through. Where it does not, the daemons' logs say why, which git's words to a person do not.
func (self *userStore1Clone) run(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	output, err := self.try(ctx, args...)
	if err != nil {
		t.Fatalf("git %s on the %s: %v (%s)\n%s", strings.Join(args, " "), self.native.Name, err, output, self.native.recentLogs())
	}
	return strings.TrimSpace(output)
}

// A git command a person sees fail.
func (self *userStore1Clone) try(ctx context.Context, args ...string) (string, error) {
	command := exec.CommandContext(ctx, self.binary, args...)
	command.Dir = self.dir
	command.Env = append(append([]string(nil), self.env...), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	output, err := caseTyped(command).CombinedOutput()
	casePrinted(command, string(output))
	return string(output), err
}

// Waits until the remote shows this clone want for refs. The device's daemon asks the store for its branches as git
// opens its session, so what another device pushed shows with no wait for the hourly look.
func (self *userStore1Clone) awaitRefs(ctx context.Context, t testing.TB, what string, want string, refs ...string) {
	t.Helper()
	userRecoveryWait(ctx, t, what+" on the other clone's remote", func() (bool, error) {
		shown := self.run(ctx, t, append([]string{"ls-remote", "origin"}, refs...)...)
		return shown == want, fmt.Errorf("it shows %q", shown)
	})
}

// The notice of a push in the phone's app, within the limit of pushed where it is given. None on an island, which has no
// phone.
func (self *userStore1Journey) awaitNotice(ctx context.Context, t testing.TB, changes userStoreRepoChanges, pushed *time.Time) {
	t.Helper()
	if changes == nil {
		return
	}
	for {
		select {
		case notice := <-changes:
			change := notice.change
			if change.RepoId == nil || change.RepoId.String() != self.repoId.String() || change.Gap || change.SignerSidecarId == nil {
				continue
			}
			if pushed != nil {
				if change.SignerSidecarId.String() != self.world.Laptop.Binding.SidecarId.String() {
					continue
				}
				if late := notice.at.Sub(*pushed); userStore1HintLimit < late {
					t.Fatalf("the app learned of the push after %v", late)
				}
			}
			return
		case <-ctx.Done():
			t.Fatalf("the app learned of no push: %v", ctx.Err())
		}
	}
}

// Takes the store away, evs or the device that holds it, and answers what brings it back.
func (self *userStore1Journey) stopHolder(ctx context.Context, t testing.TB) func() {
	t.Helper()
	if self.holder == nil {
		if err := self.world.World.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop evs: %v", err)
		}
		return func() {
			if err := self.world.World.Start(WorldBlockEvs); err != nil {
				t.Fatalf("start evs again: %v", err)
			}
		}
	}
	self.holder.Stop()
	return func() {
		self.holder.EndSpawned(ctx, t)
		self.holder.Start(ctx, t)
		self.holder.AwaitStorage(ctx, t, self.world.mode())
	}
}

// What a network without a policy allows, less what it gives Dana's devices on every repo of hers, which would let each
// of them write any: each repo is then for whom its grants name.
func userStore1PolicyByGrants(t testing.TB) string {
	t.Helper()
	const (
		everyRepo = `{ "src": ["autogroup:member"], "dst": ["evs:*"], "allow": ["write", "admin"] },`
		onRepos   = `"route", "read", "write", "admin", "deposit", "send"] }`
	)
	policy := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
	if strings.Count(policy, everyRepo) != 1 || strings.Count(policy, onRepos) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	return strings.Replace(strings.Replace(policy, everyRepo, "", 1), onRepos, `"route"] }`, 1)
}

// Dana's policy leaves each repo to its grants, and her phone lets her devices read another repo and not write it: the
// laptop clones it, and its push is refused.
func (self *userStore1Journey) pushWithoutTheRight(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	version := self.world.savePolicy(ctx, t, []byte(userStore1PolicyByGrants(t)))
	if _, err := self.world.Phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("the phone follows Dana's policy: %v", err)
	}
	for _, native := range []*userVariantNative{self.world.Laptop, self.desktop} {
		native.AwaitConfig(ctx, t, version)
	}
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a second repo", func(callback sdk.SidecarResultCallback) {
		self.world.Phone.app.GetEvs().CreateRepo("general", "reference", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.world.Grant(ctx, t, repoId, self.world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	reference := *self
	reference.repoId, reference.repoName = repoId, ""
	reference.awaitRepo(ctx, t, self.world.Laptop)
	clone := reference.clone(ctx, t, self.world.Laptop)
	clone.commit(ctx, t, "reference.txt", "written by a reader\n", "Write as a reader")
	output, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
	if err == nil {
		t.Errorf("a device that may only read the repo pushed to it:\n%s", output)
	}
	closing.Screens().Showed(self.world.Laptop.Name, "reader's push", output)
	t.Logf("what git says to a reader who pushes:\n%s", output)
	closing.Screens().Says(self.world.Laptop.Name, "reader's push", "rejected")
	if refs := clone.run(ctx, t, "ls-remote", "origin"); refs != "" {
		t.Errorf("a reader's push is on the remote: %s", refs)
	}
	closing.Effects().Refused("commit", "Write as a reader")
}

// A push while the store is away. On hosted git says it did not land, and once evs is back the same push lands. From
// another device than the one that holds the store git may take it, and then `ur storage status` says that it waits for
// the store (DESIGN 11.11), which has it once it is back. On an island the push is made on the store's own device, whose `ur` starts the
// daemon again by itself (§5.9), so it lands at once.
func (self *userStore1Journey) pushAcrossRestart(ctx context.Context, t testing.TB, clone *userStore1Clone) {
	t.Helper()
	clone.commit(ctx, t, "restart.txt", "saved across a restart\n", "Save across a restart")
	restore := self.stopHolder(ctx, t)
	output, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
	if self.world.Phone == nil {
		if err != nil {
			t.Fatalf("git did not land a push whose device holds the store: %v\n%s", err, output)
		}
		if !self.holder.EndSpawned(ctx, t) {
			t.Fatal("a push landed with no daemon on the device")
		}
	} else if err == nil {
		if self.holder == nil {
			t.Fatalf("git took a push with no evs to land in:\n%s", output)
		}
		// it names the store's device by its id, as nobody has named it here
		if words, err := clone.native.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, "1 change waiting for "+self.holder.Binding.SidecarId.String()) {
			t.Fatalf("git took a push with the store away, and the device does not say that it waits: %v\n%s\n%s", err, words, output)
		}
	}
	restore()
	self.landAgain(ctx, t, clone)
}

// A push of a large file whose device loses its network half way through it and gets it back.
func (self *userStore1Journey) pushAcrossCut(ctx context.Context, t testing.TB, clone *userStore1Clone, device string) {
	t.Helper()
	// bytes no compression shrinks, the same for one seed
	body := make([]byte, userStore1CutFileByteCount)
	if _, err := rand.NewChaCha8([32]byte{byte(self.run.Seed)}).Read(body); err != nil {
		t.Fatal(err)
	}
	clone.commit(ctx, t, "large.bin", string(body), "Add a large file")
	before, cut := self.world.Ingress.sentSoFar(), self.world.Ingress.CutAfter(device, userStore1CutFileByteCount/2)
	type pushEnd struct {
		output string
		err    error
	}
	pushed := make(chan pushEnd, 1)
	go func() {
		output, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
		pushed <- pushEnd{output: output, err: err}
	}()
	select {
	case <-cut:
	case end := <-pushed:
		t.Fatalf("the push ended before its network did: %v\n%s\nthe devices had sent %v and then %v\n%s", end.err, end.output, before, self.world.Ingress.sentSoFar(), self.desktop.recentLogs())
	case <-ctx.Done():
		t.Fatalf("the push sent less than half its file: %v", ctx.Err())
	}
	self.world.Ingress.SetOffline(device, false)
	// it resumes by itself, or git says it did not land
	<-pushed
	self.landAgain(ctx, t, clone)
}

// The pull of the large file by the other device, whose network cuts the store's answers in their middle: the one command
// brings the whole file, and Dana does nothing about the network.
func (self *userStore1Journey) pullAcrossCuts(ctx context.Context, t testing.TB, puller *userStore1Clone, pusher *userStore1Clone, cut <-chan struct{}) {
	t.Helper()
	puller.run(ctx, t, "pull", "--ff-only", "origin", "main")
	select {
	case <-cut:
	default:
		t.Fatalf("no %d answers were cut as the file came: %v", userStore1CutAnswerCount, self.world.recentCalls(puller.native.Name))
	}
	cutCount := 0
	for _, call := range self.world.Ingress.Calls(puller.native.Name, "evs", "") {
		if call.Fault == "cut" {
			cutCount += 1
			t.Logf("the network cut the answer to %s %s", call.Method, call.Path)
		}
	}
	if cutCount != userStore1CutAnswerCount {
		t.Errorf("%d answers were cut, want %d", cutCount, userStore1CutAnswerCount)
	}
	got, want := puller.run(ctx, t, "hash-object", "large.bin"), pusher.run(ctx, t, "rev-parse", "HEAD:large.bin")
	if got != want || puller.head(ctx, t) != pusher.head(ctx, t) {
		t.Errorf("the pulled file is %s, want %s", got, want)
	}
}

// What Dana does once her devices are back: the same push again, which lands or says nothing is left to push. Git takes
// a push while the store is away and the device queues it (DESIGN 11.11), and a later one waits behind it, so the push
// has landed once `ur storage status` says that nothing waits for the store.
func (self *userStore1Journey) landAgain(ctx context.Context, t testing.TB, clone *userStore1Clone) {
	t.Helper()
	userRecoveryWait(ctx, t, "the push after its store came back", func() (bool, error) {
		_, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
		return err == nil, nil
	})
	awaitUserQueueTaken(ctx, t, clone.native, 35*time.Second)
	self.acknowledged = append(self.acknowledged, clone.head(ctx, t))
}

// Waits until the store has taken all that native queued for it, for limit at most.
func awaitUserQueueTaken(ctx context.Context, t testing.TB, native *userVariantNative, limit time.Duration) {
	t.Helper()
	userRecoveryWaitWithin(ctx, t, limit, "the store takes what the "+native.Name+" queued", func() (bool, error) {
		words, err := native.run(ctx, "storage", "status")
		if err != nil || strings.Contains(words, "queued:") {
			return false, fmt.Errorf("ur storage status: %v\n%s", err, words)
		}
		return true, nil
	})
}

// Eight clones commit and push at the same moment. One whose push lost the race merges and pushes again, as git tells
// a person to, and every commit is in the end result.
func (self *userStore1Journey) pushTogether(ctx context.Context, t testing.TB, round string, natives ...*userVariantNative) {
	t.Helper()
	clones := []*userStore1Clone{}
	for i := range userStore1CloneCount {
		clone := self.clone(ctx, t, natives[i%len(natives)])
		commit := &userStore1Commit{deviceName: clone.native.Name, path: fmt.Sprintf("%s-%d.txt", round, i), message: fmt.Sprintf("Notes of %s %d", round, i)}
		clone.commit(ctx, t, commit.path, fmt.Sprintf("notes of %s %d\n", round, i), commit.message)
		self.together = append(self.together, commit)
		self.acknowledged = append(self.acknowledged, clone.head(ctx, t))
		clones = append(clones, clone)
	}
	start, results := make(chan struct{}), make(chan error, len(clones))
	for _, clone := range clones {
		go func() {
			<-start
			results <- clone.land(ctx)
		}()
	}
	close(start)
	for range clones {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

// Pushes main, merging what others landed first.
func (self *userStore1Clone) land(ctx context.Context) error {
	for {
		output, err := self.try(ctx, "push", "origin", "HEAD:refs/heads/main")
		if err == nil {
			return nil
		}
		// another refusal than the race's is a failure
		if !strings.Contains(output, "non-fast-forward") && !strings.Contains(output, "fetch first") && !strings.Contains(output, "pending") {
			return fmt.Errorf("a clone's push was refused: %w\n%s", err, output)
		}
		for _, arguments := range [][]string{{"fetch", "origin"}, {"merge", "--no-edit", "origin/main"}} {
			if output, err := self.try(ctx, arguments...); err != nil {
				return fmt.Errorf("git %s: %w\n%s", arguments[0], err, output)
			}
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.New("a clone's push never landed"))
		}
	}
}

// With chaos, at the point the seed picks: the holder goes away, nothing reads the store meanwhile, and it comes back
// with every acknowledged commit.
func (self *userStore1Journey) checkpoint(ctx context.Context, t testing.TB, at uint64) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%3 != at {
		return
	}
	self.loseStore(ctx, t)
	t.Logf("%s lost its store at point %d of seed %d and had it back", self.run.Case, at, self.run.Seed)
}

// The holder of the store goes away, nothing reads the store meanwhile, and it comes back. A fault of the run's.
func (self *userStore1Journey) loseStore(ctx context.Context, t testing.TB) {
	t.Helper()
	read := func() error {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if self.world.Phone == nil {
			_, err := self.holder.run(readCtx, "evs", "ls", self.repoId.String())
			return err
		}
		repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
		_, err := repo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: self.fileName, Fresh: true}, io.Discard)
		return err
	}
	if err := read(); err != nil {
		t.Fatalf("the repo does not read before its store goes away: %v", err)
	}
	restore := self.stopHolder(ctx, t)
	// an island's own `ur` starts its daemon again for the read (§5.9)
	if self.world.Phone == nil {
		userRecoveryWait(ctx, t, "the repo from the daemon its reader started", func() (bool, error) {
			err := read()
			return err == nil, err
		})
	} else if read() == nil {
		t.Fatal("the repo reads while its store is away")
	}
	restore()
	self.run.AddFaults(1)
}
