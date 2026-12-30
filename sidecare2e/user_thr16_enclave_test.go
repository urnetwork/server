//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-16's step 3 for work no agent filed, and what Dana does with it: the end check of a run in her enclave reads her
// agents' own repository in their container, and from her laptop she finishes the branch, drops the loose file and puts
// it back.
//
// The enclave's daemon, its Harness, its SSH endpoint and its container are the product's, over the room of
// user_import_room_container_test.go. The worker the image's ur runs in the agents' namespaces is this binary here, over
// the folder that stands for the container's root: its own check of those namespaces is not run.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr16Room       = "harbor"
	thr16Garden     = "/workspace/garden"
	thr16GardenWalk = "plum-walk"
	thr16GardenPlan = "Plums along the walk.\n"
	thr16GardenKeys = "keys.env"
)

// The enclave's end check, Finish, Drop and Restore.
func TestE2eUserThr16EnclaveScan(t *testing.T) {
	qualification := readUserToolQualification(t, "THR-16")
	closing := newCaseClose(t, "THR-16", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld = func(world *WorldSettings) {
		// what evs has yet to purge as it stops, over a minute's wait, is nothing this case reads
		world.EvsPurgeDrainTimeout = time.Second
		closing.join(world)
	}
	settings.Name, settings.Measured, settings.Timeout = "dana-thr16", newUserTeeEnclaves(t), 8*time.Minute
	settings.Egress, settings.Workers = string(sidecar.EnclaveEgressNone), true
	sidecar.UseEnclaveGitToolForTest(t)
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		world.readsNotice(t, userImportRoomProviderText)
		// an enclave's agent files its card in her agents repo, which only an untagged device of hers can make
		world.registerAgents(ctx, t)
		work := openThr16Enclave(ctx, t, world)
		work.leave(ctx, t)
		work.wantFiled(ctx, t)
		work.dropAndRestore(ctx, t)
		work.finish(ctx, t)
		work.wantSettled(ctx, t)

		userBot4Idle(ctx, t, work.agent)
		runId := work.agent.Run().Id()
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, work.last)
		work.closes(closing)
		world.expectRoomEnds(closing, work.room)
		world.finishClose(ctx, t, closing, work.room)
		qualification.hold()
	})
}

// Dana's garden, a repository of hers in EVS, and the agent in her enclave that works on it.
type thr16Enclave struct {
	world *userImportRoomWorld
	room  *userImportRoom
	model *computetest.ScriptedModel
	core  *sidecar.Sidecar
	// her phone's link to the enclave, and her laptop's
	phone     *userBot5Device
	deskRelay *userTeeRelay
	agentId   string
	agent     sidecar.HarnessAgent
	// her own clone of the garden, on the laptop, and the address both clone
	stock   *userStoreGitDevice
	address string
	started string
	secret  string
	// what the agent said last
	last string
	// the threads of the branch and of the loose file
	branchId, looseId string
}

// Opens Dana's garden in EVS, her enclave and an agent there with a shell and git and no thread_file, whose loose ends the
// Harness files itself.
func openThr16Enclave(ctx context.Context, t testing.TB, world *userImportRoomWorld) *thr16Enclave {
	t.Helper()
	self := &thr16Enclave{world: world, secret: "medlar-" + sidecar.NewId().String()}
	bound := userStoreCreateRepo(ctx, t, world.network, world.phone.app.GetEvs(), "garden")
	userStoreCatchUp(ctx, t, world.phone)
	repoId, err := sidecar.ParseId(bound.String())
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, world.network, repoId)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	programs := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(world.desk.cli.executable, filepath.Join(programs, name)); err != nil {
			t.Fatal(err)
		}
	}
	// a Unix socket's path is short, so the daemon's state cannot live under the test's own directory
	state, err := os.MkdirTemp("", "ur-thr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	// this world gives her network no label, so every address names it by id, as an enclave's git always does
	self.address = "ur://" + world.desk.core.Identity().NetworkId.String() + "/id:" + repoId.String()
	self.stock = openUserStoreGitDeviceNamed(ctx, t, world.desk.device, gitBinary, programs, state, "")
	self.stock.run("clone", "--quiet", self.address, self.stock.cloneDir)
	self.stock.mount(repoId, "Dana")
	self.started = self.stock.commit("beds.md", "Two beds.\n", "Start the garden")
	self.stock.git("push", "--quiet", "origin", "HEAD:refs/heads/main")

	self.room = world.launchAgents(ctx, t, thr16Room)
	world.settings.Measured.measure(ctx, t, world, self.room)
	self.core, self.model = self.room.room.guest.Sidecar(), self.room.model.ScriptedModel
	// the one mode ur's enclave daemon applies (cli/cmd_enclave_daemon.go), without which its Harness starts no agent
	(&par15RoomEdge{}).installMode(ctx, t, self.core, sidecar.EnclaveEgressNone)
	if err := self.core.SetInferLocalEngine(self.model); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the enclave to hold the garden's key", func(context.Context) (bool, error) { return self.core.GkmRepoKeyHeld(repoId), nil })

	app, desk, enclaveId := world.phone.app, world.desk.core, self.core.Identity().SidecarId
	relay := &userTeeRelay{ctx: ctx, binding: self.room.binding, phoneId: app.Core().Identity().SidecarId, enclave: enclaveId}
	app.Core().UseEnclaveSshDialForTest(t, relay.dial)
	// her laptop knows her enclaves too, as ur's daemon does (cli/bridge_device_ssh.go)
	self.deskRelay = &userTeeRelay{ctx: ctx, binding: self.room.binding, phoneId: desk.Identity().SidecarId, enclave: enclaveId}
	desk.UseEnclaveSshDialForTest(t, self.deskRelay.dial)
	registerUserBot5DaemonKey(ctx, t, desk)
	self.phone = newUserBot5Device(ctx, t, app, sidecar.Id{})
	self.phone.harness = "enclave:" + thr16Room
	if err := self.phone.view.Manage(self.phone.harness); err != nil {
		t.Fatalf("manage %s from the phone: %v, link states %v, relayed %s", self.phone.harness, err, self.phone.shown(), relay.told())
	}
	self.agentId, err = self.phone.view.Launch(self.phone.harness, userBot4Json(t, map[string]any{
		"name": "gardener", "model": userImportRoomModelName, "instructions": "Look after the garden's repository.", "tools": []string{"bash", sidecar.HarnessToolGit, sidecar.AgentToolWorkPlan},
	}))
	if err != nil {
		t.Fatalf("start an agent in %s from the phone: %v, relayed %s\nthe enclave logged:\n%s", self.phone.harness, err, relay.told(), userTeeHarnessLog(world, self.room))
	}
	self.phone.watch(ctx, t, self.agentId)
	harness, err := self.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	self.agent = userBot4Agent(t, harness, self.agentId)
	return self
}

// Where a folder of the container is on this runner.
func (self *thr16Enclave) path(name string) string {
	return self.room.path(strings.TrimPrefix(name, "/"))
}

// Runs the runner's own git over the agents' repository. That one borrows its history from the container's store
// (DESIGN-COMPUTE §52.2) by its path in there, so git is told where the store is on this runner, and what it says of the
// other path is kept out of the answer.
func (self *thr16Enclave) git(t testing.TB, args ...string) string {
	t.Helper()
	stores, err := filepath.Glob(filepath.Join(self.path("/var/lib/ur/git"), "*.git", "objects"))
	if err != nil || len(stores) == 0 {
		t.Fatalf("the enclave keeps no store of a repository: %v", err)
	}
	said := &strings.Builder{}
	command := exec.Command("git", append([]string{"-C", self.path(thr16Garden)}, args...)...)
	command.Env, command.Stderr = append(os.Environ(), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(stores, string(os.PathListSeparator))), said
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s in the enclave: %v\n%s%s", strings.Join(args, " "), err, output, said)
	}
	return strings.TrimSpace(string(output))
}

// One prompt from Dana's phone, whose agent makes the calls one after another and then says last, to the end of its run. An
// agent files its plan before its first write (DESIGN-COMPUTE §35.6), so one that makes calls does that first.
func (self *thr16Enclave) ask(ctx context.Context, t testing.TB, prompt string, last string, calls ...*computetest.ScriptedToolCall) {
	t.Helper()
	turns := []*computetest.ScriptedTurn{}
	match := &computetest.ScriptedMatch{AfterUserText: prompt}
	if 0 < len(calls) {
		calls = append([]*computetest.ScriptedToolCall{userParPlan(t, "plan-"+calls[0].Id, prompt)}, calls...)
	}
	for _, call := range calls {
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{call}})
		match = &computetest.ScriptedMatch{AfterToolCallId: call.Id}
	}
	if err := self.model.Script(append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{last}})...); err != nil {
		t.Fatal(err)
	}
	// the app shows a run's end a moment before its agent takes the next prompt
	userBot4Idle(ctx, t, self.agent)
	from := self.phone.last()
	if err := self.phone.view.Prompt(self.agentId, prompt); err != nil {
		t.Fatalf("prompt the enclave's agent: %v", err)
	}
	self.phone.await(ctx, t, "the end of the agent's run", func(events []*sidecar.HarnessEvent, _ []string) bool {
		return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool {
			return from < event.Seq && event.Type == sidecar.HarnessEventAgentSettled
		})
	})
	self.last = last
	if remaining := self.model.Remaining(); remaining != 0 {
		t.Fatalf("the enclave's model was not asked for %d of its turns\n%s\nthe enclave logged:\n%s", remaining, self.phone.messagesText(t), userTeeHarnessLog(self.world, self.room))
	}
}

// The agent clones the garden and leaves a branch with one commit nobody else has. A file with a secret in it, which no
// one committed, lies beside it on main.
func (self *thr16Enclave) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	git := func(id string, args ...string) *computetest.ScriptedToolCall {
		return userToolScriptedCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": args})
	}
	folder := strings.TrimPrefix(thr16Garden, "/")
	self.ask(ctx, t, "Quince-canary: get the garden's repository.", "The garden is here.", git("clone", "clone", self.address, folder))
	if text, err := os.ReadFile(self.path(thr16Garden + "/beds.md")); err != nil || string(text) != "Two beds.\n" {
		t.Fatalf("the agent's clone holds %q: %v\n%s\nthe enclave logged:\n%s", text, err, self.phone.messagesText(t), userTeeHarnessLog(self.world, self.room))
	}
	if err := os.WriteFile(self.path(thr16Garden+"/"+thr16GardenKeys), []byte("GARDEN_PASSWORD="+self.secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self.ask(ctx, t, "Quince-canary: plan the plum walk on a branch of its own.", "The plum walk is planned.",
		git("switch", "-C", folder, "switch", "-c", thr16GardenWalk),
		userToolScriptedCall(t, "write", "bash", map[string]any{"command": "printf 'Plums along the walk.\\n' > " + folder + "/walk.md"}),
		git("add", "-C", folder, "add", "walk.md"),
		git("commit", "-C", folder, "commit", "-m", "Plan the plum walk"),
		git("back", "-C", folder, "switch", "main"))
	if made := self.git(t, "log", "--format=%s", "main.."+thr16GardenWalk); made != "Plan the plum walk" {
		t.Fatalf("the agent's branch holds the commits %q\n%s\nthe enclave logged:\n%s", made, self.phone.messagesText(t), userTeeHarnessLog(self.world, self.room))
	}
}

// The words of the garden's work, which no file at evs may show.
func (self *thr16Enclave) words() []string {
	return []string{self.secret, thr16Garden, thr16GardenWalk, thr16GardenKeys, strings.TrimSpace(thr16GardenPlan)}
}

// The Harness filed the branch and the loose file, neither with a line of what they hold, sealed on the enclave into Dana's
// vault. Her phone, her laptop and ur threads list both with the enclave's name.
func (self *thr16Enclave) wantFiled(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	for where, app := range map[string]*sdk.Sidecar{"the phone": world.phone.app, "the laptop": world.desk.app} {
		review := awaitThrLeft(ctx, t, app, "the enclave's work on "+where, func(review *sidecar.ThreadReview) bool {
			return thrFinishRow(review, thr16Garden, thr16GardenWalk) != nil && thrFinishRow(review, thr16Garden, "main") != nil
		})
		branch, loose := thrFinishRow(review, thr16Garden, thr16GardenWalk), thrFinishRow(review, thr16Garden, "main")
		for _, row := range []*sidecar.ThreadReviewRow{branch, loose} {
			if row.Kind != "work" || !strings.HasSuffix(row.Source, " in the enclave "+thr16Room) {
				t.Errorf("%s shows the enclave's work as %+v", where, row)
			}
		}
		if review.Work != 2 {
			t.Errorf("%s counts %s", where, thrReviewCounts(review))
		}
		if self.branchId == "" {
			self.branchId, self.looseId = branch.Id, loose.Id
		}
		if branch.Id != self.branchId || loose.Id != self.looseId {
			t.Errorf("%s shows other threads: %s and %s, not %s and %s", where, branch.Id, loose.Id, self.branchId, self.looseId)
		}
	}
	if printed := world.desk.mustRun(ctx, "threads"); strings.Count(printed, " in the enclave "+thr16Room) != 2 || strings.Contains(printed, self.secret) {
		t.Errorf("ur threads prints\n%s", printed)
	}

	vault, enclaveId := world.desk.core.EvsClient().Repo(world.vaultId), self.core.Identity().SidecarId
	filed := thr16Entries(ctx, t, world.phoneRecord, world.vaultId, self.agent.Run().Id(), self.secret)
	if len(filed) != 2 {
		t.Errorf("the enclave's run filed %d threads", len(filed))
	}
	for _, thread := range filed {
		thr16WantSealed(ctx, t, vault, self.words(), "the thread "+thread.body.GetTitle(), thread.entry, enclaveId)
		where := thread.body.GetWhere()
		if !thread.body.GetFound() || where.GetRepository() != thr16Garden {
			t.Errorf("the enclave's scan filed %+v", thread.body)
		}
		if what := sidecar.ThreadWhat(thread.body.GetWhat()); what == sidecar.ThreadWhatUncommitted {
			if where.GetBranch() != "main" || !slices.Equal(where.GetPaths(), []string{thr16GardenKeys}) || where.GetCount() != 1 {
				t.Errorf("the thread of the loose file is at %+v", where)
			}
		} else if where.GetBranch() != thr16GardenWalk {
			t.Errorf("the thread of the branch is at %+v", where)
		}
	}
}

// Dana drops the loose file from her laptop: the sheet names it and its size, the archive is in her vault before it goes, and
// Restore puts it back as it was. The branch beside it is as it was throughout.
func (self *thr16Enclave) dropAndRestore(ctx context.Context, t testing.TB) {
	t.Helper()
	app, file := self.world.desk.app, self.path(thr16Garden+"/"+thr16GardenKeys)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	refs := self.git(t, "for-each-ref")
	// work on main has no branch to merge
	blocked := thrFinishSheet(t, app, &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: self.looseId, Practice: sidecar.ThreadFinishMerge})
	if want := "Commit this on a branch of its own in " + thr16Room + ", then finish that branch"; blocked.Blocked != want || blocked.Digest != "" {
		t.Errorf("Finish on the loose file shows %+v", blocked)
	}

	choice, sheet, err := thrWorkSheet(app, self.looseId, sidecar.ThreadDrop)
	if err != nil || sheet.Loss == nil || sheet.Digest == "" {
		t.Fatalf("the sheet to drop the loose file: %+v, %v\nthe enclave logged:\n%s", sheet, err, userTeeHarnessLog(self.world, self.room))
	}
	// its state has a name beside its words, which an app writes in its own language
	if want := []sidecar.ThreadDropFile{{Name: thr16GardenKeys, Size: int64(len(before)), State: "Untracked", Change: "untracked"}}; !slices.Equal(sheet.Loss.Files, want) {
		t.Errorf("the sheet to drop the loose file lists %+v, not %+v", sheet.Loss.Files, want)
	}
	if err := app.Threads().Drop(choice, sheet.Digest); err != nil {
		t.Fatalf("drop the loose file: %v\nthe enclave logged:\n%s", err, userTeeHarnessLog(self.world, self.room))
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the loose file stands after its drop: %v", err)
	}
	dropped := thrWorkRow(t, thrWorkReview(t, app), "the loose file", func(row *sidecar.ThreadReviewRow) bool { return row.Id == self.looseId })
	if dropped.State != "dropped" || dropped.RestoreUntilMillis-dropped.ClosedMillis != (30*24*time.Hour).Milliseconds() {
		t.Errorf("after its drop the loose file reads %+v", dropped)
	}

	choice, sheet, err = thrWorkSheet(app, self.looseId, sidecar.ThreadRestore)
	if err != nil || sheet.Digest == "" {
		t.Fatalf("the sheet to restore the loose file: %+v, %v\nthe enclave logged:\n%s", sheet, err, userTeeHarnessLog(self.world, self.room))
	}
	if err := app.Threads().Restore(choice, sheet.Digest); err != nil {
		t.Fatalf("restore the loose file: %v\nthe enclave logged:\n%s", err, userTeeHarnessLog(self.world, self.room))
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Errorf("the restored file holds %d bytes of its %d: %v", len(after), len(before), err)
	}
	if now := self.git(t, "for-each-ref"); now != refs {
		t.Errorf("a drop and its restore moved the enclave's refs from\n%s\nto\n%s", refs, now)
	}
	awaitThrLeft(ctx, t, app, "the restored file", func(review *sidecar.ThreadReview) bool { return thrFinishRow(review, thr16Garden, "main") != nil })
}

// Dana finishes the branch from her laptop and allows it on her phone: the enclave pushes the branch and nothing else, under
// its own name, her laptop merges it, and the thread closes on that merge.
func (self *thr16Enclave) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	app := world.desk.app
	tip := self.git(t, "rev-parse", thr16GardenWalk)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: self.branchId}
	if sheet := thrFinishSheet(t, app, choice); sheet.Need != "practice" || sheet.Blocked != thr10Practice {
		t.Fatalf("Finish on the enclave's branch shows %+v\nthe enclave logged:\n%s", sheet, userTeeHarnessLog(world, self.room))
	}
	choice.Practice = sidecar.ThreadFinishMerge
	self.deskRelay.leave()
	if sheet := thrFinishSheet(t, app, choice); sheet.Blocked != thr16Room+" can't be reached. Start it, then finish this" || sheet.Digest != "" {
		t.Errorf("Finish on a branch of an enclave out of reach shows %+v", sheet)
	}
	self.deskRelay.comeBack()

	sheet := thrFinishSheet(t, app, choice)
	if sheet.Plan == nil || len(sheet.Plan.Items) != 1 || !strings.Contains(strings.Join(sheet.Lines, "\n"), "the agents' container of "+thr16Room) {
		t.Fatalf("Finish on the enclave's branch by a merge shows %+v\nthe enclave logged:\n%s", sheet, userTeeHarnessLog(world, self.room))
	}
	thrFinishAsked(t, app, choice, sheet)
	self.stock.git("fetch", "--quiet", "origin")
	if held := self.stock.git("for-each-ref", "--format=%(objectname) %(refname)", "refs/remotes/origin/main", "refs/remotes/origin/"+thr16GardenWalk); held != self.started+" refs/remotes/origin/main" {
		t.Errorf("before Dana's yes EVS holds\n%s", held)
	}
	(&thrDesk{userToolWorld: world.userToolWorld, t: t}).approveFinish(ctx, sheet.Plan.Items)
	review := awaitThrFinish(ctx, t, app, "the enclave's branch finished", func(review *sidecar.ThreadReview) bool {
		_, finished := thrFinished(review, self.branchId)
		return finished
	})
	self.stock.git("fetch", "--quiet", "origin")
	merged := self.stock.git("rev-parse", "origin/main")
	if closed, _ := thrFinished(review, self.branchId); !strings.Contains(closed, merged) {
		t.Errorf("the enclave's branch closed as %q, and main on EVS is %s", closed, merged)
	}
	for name, want := range map[string]string{"origin/main^1": self.started, "origin/main^2": tip, "origin/" + thr16GardenWalk: tip} {
		if held := self.stock.git("rev-parse", name); held != want {
			t.Errorf("%s on EVS is %s, not %s", name, held, want)
		}
	}
	// EVS takes a commit from its own committer's client alone
	for name, client := range map[string]*sidecar.Sidecar{"origin/main": world.desk.core, "origin/" + thr16GardenWalk: self.core} {
		if email := self.stock.git("show", "--no-patch", "--format=%ce", name); email != sidecar.SidecarCommitterEmail(client.Identity().ClientId) {
			t.Errorf("%s on EVS was committed by %s", name, email)
		}
	}
	if plan := self.stock.git("show", "origin/main:walk.md"); plan != strings.TrimSpace(thr16GardenPlan) {
		t.Errorf("main on EVS holds the plan %q", plan)
	}
	if names := self.stock.git("ls-tree", "--name-only", "origin/main"); names != "beds.md\nwalk.md" {
		t.Errorf("main on EVS holds\n%s", names)
	}
}

// The next run in the enclave ends beside the finished branch and the file that still lies there: the one stays closed, the
// other stays the one thread it was.
func (self *thr16Enclave) wantSettled(ctx context.Context, t testing.TB) {
	t.Helper()
	self.ask(ctx, t, "Quince-canary: what grows by the wall?", "Medlar-canary: nothing yet.")
	userBot4Idle(ctx, t, self.agent)
	record, err := self.core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatalf("land the enclave's record: %v", err)
	}
	thr16Entries(ctx, t, self.world.phoneRecord, self.world.vaultId, self.agent.Run().Id(), self.secret)
	for where, app := range map[string]*sdk.Sidecar{"the phone": self.world.phone.app, "the laptop": self.world.desk.app} {
		review := awaitThrLeft(ctx, t, app, "the finished branch on "+where, func(review *sidecar.ThreadReview) bool {
			_, finished := thrFinished(review, self.branchId)
			return finished
		})
		rows := thrWorkRows(review, true)
		if len(rows) != 2 || rows[self.looseId] == nil || review.Work != 1 {
			t.Errorf("after the enclave's next run %s shows\n%s", where, thrLeftText(review))
		}
	}
}

// What the close holds the case to.
func (self *thr16Enclave) closes(closing *caseClose) {
	t := self.world.t
	t.Helper()
	capture := closing.currentCapture()
	// no app shows the secret, which stands in the restored file of the enclave's container alone
	keys, err := os.ReadFile(self.path(thr16Garden + "/" + thr16GardenKeys))
	if err != nil {
		t.Fatal(err)
	}
	closing.Plant(capture, "a file's secret", self.secret)
	closing.Screens().Showed("the enclave", "the restored file", string(keys))
	closing.Screens().Says("the enclave", "the restored file", self.secret)
	closing.Plant(capture, "a branch", thr16GardenWalk)
	closing.Plant(capture, "an answer", self.last)
	closing.Screens().Showed("phone", "the agent's run", self.phone.messagesText(t))
	closing.Screens().Says("phone", "the agent's run", self.last)
	apps := map[string]*sdk.Sidecar{"phone": self.world.phone.app, "laptop": self.world.desk.app}
	for device, app := range apps {
		closing.Screens().Showed(device, thrCloseReview, thrReviewText(thrLeftOf(t, app)))
		closing.Screens().Says(device, thrCloseReview, thr16GardenWalk, " in the enclave "+thr16Room)
	}
	closing.Effects().Did("branch finished", self.branchId)
	closing.Effects().Read("branch finished", func(context.Context) ([]string, error) {
		finished := []string{}
		for _, row := range thrWorkRows(thrLeftOf(t, self.world.phone.app), true) {
			if row.State == "finished" {
				finished = append(finished, row.Id)
			}
		}
		return finished, nil
	})
}
