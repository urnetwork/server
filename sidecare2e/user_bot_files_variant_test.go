//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-1 on Community. On store Dana's phone and her desk's terminal work on a repo her own NAS holds, and stock git on
// her laptop seeds it, moves its tip and checks it. On island her phone is alone: one agent starts the repo, another
// moves its tip, and stock git reads what the phone exports.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot1InitialText   = "The rehersal is on Monday.\n"
	userBot1InitialCommit = "Add the rehearsal plan"
	userBot1SpellCommit   = "Fix the spelling in Dana's plan"
	userBot1MoveCommit    = "Move Dana's rehearsal to Tuesday"
)

// BOT-1 without a hosted store.
type userBot1VariantJourney struct {
	world   *userVariantWorld
	run     *userVariantRun
	vaultId sidecar.Id
	repoId  sidecar.Id
	remote  string
	git     string
	host    *userBot1Host
	closing *caseClose
	devices map[sidecar.Id]string
	// on store, the app beside the phone's, and stock git on the laptop
	desk   *userSdkPhone
	laptop *userStore1Clone
}

// One of Dana's runs in one app: its script, its agent and what the app shows.
type userBot1VariantAgent struct {
	journey   *userBot1VariantJourney
	core      *sidecar.Sidecar
	record    *sidecar.SidecarRecord
	model     *computetest.ScriptedModel
	agent     sidecar.HarnessAgent
	runId     sidecar.Id
	workspace string
	events    <-chan string
	prompt    func(ctx context.Context, t testing.TB, prompt, answer string) string
	close     func(ctx context.Context, t testing.TB)
	turns     []userBotFileTurn
	// its name, and the device its person sees it on
	name, device string
}

// Opens the agent in phone's app. With a terminal, Dana prompts and closes it in `ur harness` and the app watches.
func (self *userBot1VariantJourney) open(ctx context.Context, t testing.TB, phone *userSdkPhone, name, executable string) *userBot1VariantAgent {
	t.Helper()
	core := phone.app.Core()
	opened := &userBot1VariantAgent{journey: self, core: core, record: prepareUserBotFileRecord(ctx, t, core),
		model: newUserBotFileModel(t, nil), workspace: t.TempDir()}
	if err := core.SetInferLocalEngine(opened.model); err != nil {
		t.Fatal(err)
	}
	view, err := phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":%t}`, opened.workspace, executable == ""))
	if err != nil {
		t.Fatal(err)
	}
	if id, err := view.NewAgent(userBot4Json(t, map[string]any{"name": name + "-refused", "model": computetest.ScriptedModelDefaultName,
		"tools": []string{"read", userBot1Shell}})); err == nil || id != "" || !strings.Contains(err.Error(), sidecar.ErrHarnessToolOutsideProfile.Error()) {
		t.Fatalf("the app started an agent with a shell: %v", err)
	}
	// on an island Dana's other agent has its workspace on this device already
	held := userWorkspaces(t, userWorkspaceParent(t, core))
	id, err := view.NewAgent(userBot4Json(t, map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName, "tools": userBot1Tools()}))
	if err != nil {
		t.Fatal(err)
	}
	opened.agent = userBotFileAgent(t, core, id)
	opened.workspace = userAgentWorkspace(t, core, opened.agent.Id())
	if only, err := userOneWorkspace(userWorkspaceParent(t, core), held...); err != nil || only != opened.workspace {
		t.Fatalf("the app's agent didn't open one workspace of its own: %v", err)
	}
	opened.runId = opened.agent.Run().Id()
	t.Cleanup(opened.agent.Close)
	// this agent's events alone: on an island Dana's second agent works in the same app
	events := make(chan string, 256)
	subscription := view.AddListener(userBotFileListener(func(line string) {
		var event struct{ Agent string }
		if err := json.Unmarshal([]byte(line), &event); err == nil && event.Agent != id {
			return
		}
		select {
		case events <- line:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(subscription.Close)
	opened.events, opened.name, opened.device = events, name, self.devices[core.Identity().SidecarId]
	showUserBotView(t, self.closing, opened.device, name, view)
	if executable == "" {
		opened.prompt = func(_ context.Context, t testing.TB, prompt, _ string) string {
			t.Helper()
			if err := view.Prompt(id, prompt); err != nil {
				t.Fatal(err)
			}
			return ""
		}
		opened.close = func(_ context.Context, t testing.TB) {
			t.Helper()
			if err := view.Close(id); err != nil {
				t.Fatal(err)
			}
		}
		return opened
	}
	terminal := newUserBotAgentsCli(ctx, t, executable, core, sidecar.DefaultSidecarSettings().LocalSettings)
	opened.prompt = func(ctx context.Context, t testing.TB, prompt, answer string) string {
		t.Helper()
		return runUserBotFileTerminal(ctx, t, terminal, name, prompt, answer)
	}
	opened.close = func(ctx context.Context, t testing.TB) {
		t.Helper()
		runUserBotFileTerminal(ctx, t, terminal, name, "/close", "")
	}
	return opened
}

// One turn: every tool, its result and its cost show in the app, and in the terminal where Dana is at one.
func (self *userBot1VariantAgent) turn(ctx context.Context, t testing.TB, prompt, answer string, steps []userBotFileStep) {
	t.Helper()
	if err := self.model.Script(userBotFileTurns(t, prompt, answer, steps)...); err != nil {
		t.Fatal(err)
	}
	output := self.prompt(ctx, t, prompt, answer)
	shown := checkUserBotFileEvents(ctx, t, self.events, steps, answer, true)
	if output != "" {
		checkUserBotFileRender(t, output, steps, shown.tools)
		showUserBotOutput(self.journey.closing, self.device, "ur harness", output, answer)
	}
	self.journey.closing.Screens().Says(self.device, self.name, answer)
	plantUserBotWords(self.journey.closing, map[string][]string{"a prompt": {prompt}, "an answer": {answer}})
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	self.turns = append(self.turns, userBotFileTurn{prompt: prompt, answer: answer, steps: steps, events: shown})
}

// Dana asks for a shell and for paths outside the workspace.
func (self *userBot1VariantAgent) refuseHost(ctx context.Context, t testing.TB, prefix string) {
	t.Helper()
	steps := userBot1HostSteps(prefix, self.journey.host)
	if self.journey.world.Laptop == nil {
		// the repo an agent starts holds no link: no tool of its makes one
		steps = slices.DeleteFunc(steps, func(step userBotFileStep) bool { return step.id == prefix+"-link" })
	}
	self.turn(ctx, t, userBot1HostPrompt, userBot1HostAnswer, steps)
	self.journey.host.checkUntouched(t)
	if self.model.Saw([]byte(userBot1HostCanary)) {
		t.Fatal("the model saw the host's bytes")
	}
}

// Ends the run: its workspace goes, and reader's device opens every call and tool of it as the app showed them.
func (self *userBot1VariantAgent) end(ctx context.Context, t testing.TB, reader *sidecar.Sidecar, write *sidecar.EvsFileInfo) {
	t.Helper()
	if workspace := userAgentWorkspace(t, self.core, self.agent.Id()); workspace != self.workspace {
		t.Fatalf("the run moved from %s to %s", self.workspace, workspace)
	}
	self.close(ctx, t)
	userWorkspaceGone(t, self.workspace)
	if self.model.Remaining() != 0 {
		t.Fatalf("the agent left %d turns of its script", self.model.Remaining())
	}
	userBot4PublishHistory(ctx, t, self.core, self.record)
	checkUserBotFileRecord(ctx, t, prepareUserBotFileRecord(ctx, t, reader), self.journey.vaultId, self.runId, self.agent.Id(),
		self.core.Identity().SidecarId, self.model, write, self.turns)
}

// The plan at the repo's tip, its signature and its agent, read by reader's own device.
func (self *userBot1VariantJourney) read(ctx context.Context, t testing.TB, reader *sidecar.Sidecar, content string, agent *userBot1VariantAgent) *sidecar.EvsFileInfo {
	t.Helper()
	var info *sidecar.EvsFileInfo
	if err := s5Wait(ctx, func() error {
		var body bytes.Buffer
		read, err := reader.EvsClient().Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBotFilePath, Fresh: true, Provenance: true}, &body)
		if err != nil {
			return err
		}
		if body.String() != content {
			return fmt.Errorf("the plan reads %q, wanted %q", body.String(), content)
		}
		info = read
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if agent != nil && (info.SignerSidecarId != agent.core.Identity().SidecarId || info.Provenance == nil ||
		info.Provenance.State != sidecar.EvsProvenanceVerified || info.Provenance.Tainted ||
		info.Provenance.AgentId == nil || *info.Provenance.AgentId != agent.agent.Id()) {
		t.Fatalf("the plan does not name the agent that wrote it: %+v", info.Provenance)
	}
	return info
}

// With chaos the repo's holder goes away at the seed's checkpoint and comes back with the same signed file: the NAS on
// store, the phone's own app on island.
func (self *userBot1VariantJourney) checkpoint(ctx context.Context, t testing.TB, at uint64, content string) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%userBotFileCheckpointCount != at {
		return
	}
	phone := self.world.Phone
	before := self.read(ctx, t, phone.app.Core(), content, nil)
	if self.world.Nas != nil {
		held := strings.TrimSuffix(self.laptop.run(ctx, t, "ls-remote", "origin", "refs/heads/main"), "\trefs/heads/main")
		self.world.Nas.Stop()
		repo := phone.app.Core().EvsClient().Repo(self.repoId)
		// only the holder answers a fresh read, and one that did not ask not to wait would wait until the NAS is back
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to learn that the NAS is off", func(ctx context.Context) (bool, error) {
			info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBotFilePath, Fresh: true, NoWait: true}, io.Discard)
			if err == nil {
				return false, fmt.Errorf("a fresh read answered version %d while the NAS was off", info.Version)
			}
			return errors.Is(err, sidecar.ErrEvsHolderOffline), nil
		})
		// Meanwhile git on the laptop goes through on what the laptop holds and says nothing of it: that this may be old
		// is what `ur status` there says, by the NAS that is offline (DESIGN 11.11).
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to say that the NAS is off", func(ctx context.Context) (bool, error) {
			// a call may still go out on a stream the NAS left, and ends once that is given up
			if shown, err := self.laptop.try(ctx, "ls-remote", "origin", "refs/heads/main"); err == nil && strings.TrimSpace(shown) != held+"\trefs/heads/main" {
				return false, fmt.Errorf("with the NAS off git on the laptop is served main at %q, which held %s", shown, held)
			}
			// what the laptop itself wrote meanwhile may follow on that line, as waiting for the NAS
			words, err := self.world.Laptop.run(ctx, "status")
			return err == nil && strings.Contains(userBot1StorageLine(words), ", offline"), nil
		})
		self.laptop.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
		if head := self.laptop.head(ctx, t); head != held {
			t.Fatalf("a pull with the NAS off left the laptop at %s, which held main at %s", head, held)
		}
		self.world.Nas.Start(ctx, t)
		self.world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		// Until a device has reached the NAS again it reads what it holds, git on it is served that, and what needs the
		// NAS is refused (DESIGN 11.11). A fresh read waits for the NAS, so each app's shows it is back for that app.
		self.read(ctx, t, phone.app.Core(), content, nil)
		self.read(ctx, t, self.desk.app.Core(), content, nil)
		_, tip := exportUserBotFileTip(ctx, t, repo)
		// the versions of a file are read from the NAS alone; without it the laptop's next push would only be queued
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to reach the NAS again", func(ctx context.Context) (bool, error) {
			_, err := self.world.Laptop.run(ctx, "evs", "log", self.repoId.String(), userBotFilePath)
			return err == nil, nil
		})
		if shown := self.laptop.run(ctx, t, "ls-remote", "origin", "refs/heads/main"); strings.TrimSpace(shown) != tip+"\trefs/heads/main" {
			t.Fatalf("git on the laptop is served main at %q with the NAS back, which holds %s", shown, tip)
		}
		if words, err := self.world.Laptop.run(ctx, "status"); err != nil ||
			!strings.Contains(userBot1StorageLine(words), "network on ") || strings.Contains(userBot1StorageLine(words), "offline") {
			t.Fatalf("with the NAS back ur status on the laptop says, %v:\n%s", err, words)
		}
	} else {
		id := phone.app.Core().Identity().SidecarId
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		phone.app = openUserSdkApp(t, phone)
		userBot4AwaitReopened(ctx, t, phone.app, id)
	}
	after := self.read(ctx, t, phone.app.Core(), content, nil)
	if after.PushId != before.PushId || after.GitOid != before.GitOid || after.Version != before.Version || after.SignerSidecarId != before.SignerSidecarId {
		t.Fatalf("the plan changed while its holder was away: %+v, then %+v", before, after)
	}
	self.run.AddFaults(1)
}

// The line of `ur status` that says where a device's network keeps its content.
func userBot1StorageLine(words string) string {
	for line := range strings.Lines(words) {
		if strings.HasPrefix(line, "storage:") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// Stock git on what the phone exports from the signed repo: a sound history whose tip merges both changes.
func (self *userBot1VariantJourney) checkMerge(ctx context.Context, t testing.TB, person, own string, subjects []string) {
	t.Helper()
	archive, tip := exportUserBotFileTip(ctx, t, self.world.Phone.app.Core().EvsClient().Repo(self.repoId))
	git := &userStartReturnGit{binary: self.git, env: os.Environ(), dir: archive}
	git.run(ctx, t, "fsck", "--strict", "--no-dangling")
	history := strings.Split(git.run(ctx, t, "log", "--format=%s", tip), "\n")
	for _, subject := range subjects {
		if !slices.Contains(history, subject) {
			t.Fatalf("the history lacks %q: %q", subject, history)
		}
	}
	parents := git.run(ctx, t, "show", "-s", "--format=%s", tip+"^1") + ", " + git.run(ctx, t, "show", "-s", "--format=%s", tip+"^2")
	if parents != own+", "+person || git.run(ctx, t, "show", tip+":"+userBotFilePath) != strings.TrimSpace(userBot1MergedText) {
		t.Fatalf("the tip merges %q", parents)
	}
}

// BOT-1 on store, with the files on Dana's NAS, and on island, where her one device holds them.
func runUserBot1Variant(t *testing.T, run *userVariantRun) {
	t.Helper()
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "BOT-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		sidecar.UseInferReleaseManifestForTest(t, newUserBotFileModel(t, nil).Manifest())
		world := newUserVariantWorld(t, DefaultUserVariantSettings(run.Variant))
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		onStore := run.Variant == userVariantStore
		desk := world.Phone
		phoneCore := world.Phone.app.Core()
		memberId := world.Network.MemberId()
		// before another app of hers opens, which would make one of its own beside it
		vaultId := awaitWorldMemberVault(ctx, t, phoneCore.ConfigFollower(), memberId)
		if onStore {
			desk = world.AddPhone(ctx, t)
		}
		sdkRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		if onStore {
			world.Grant(ctx, t, sdkRepoId, memberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		}
		repoId := sidecar.Id(sdkRepoId.Bytes())
		journey := &userBot1VariantJourney{world: world, run: run, vaultId: vaultId, repoId: repoId, git: git,
			remote: "ur://" + world.NetworkId().String() + "/id:" + repoId.String(), host: newUserBot1Host(t),
			closing: closing, devices: map[sidecar.Id]string{phoneCore.Identity().SidecarId: "phone"}}
		statements := []string{"repo_create by phone"}
		if onStore {
			journey.devices[world.Nas.Binding.SidecarId], journey.devices[world.Laptop.Binding.SidecarId] = "nas", "laptop"
			journey.devices[desk.app.Core().Identity().SidecarId] = "desk"
			journey.desk = desk
			statements = slices.Concat([]string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "sidecar_admit by nas"},
				statements, []string{"repo_grant by phone"})
		}
		for _, core := range []*sidecar.Sidecar{phoneCore, desk.app.Core()} {
			for _, id := range []sidecar.Id{journey.vaultId, repoId} {
				if err := s5Wait(ctx, func() error {
					_, err := core.EvsClient().Repo(id).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
					return err
				}); err != nil {
					t.Fatalf("wait for the key of repo %s: %v", id, err)
				}
			}
		}

		var laptop *userStore1Clone
		if onStore {
			stock := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Dana",
				fileName: userBotFilePath, repoId: sdkRepoId, holder: world.Nas}
			// the phone signed the repo and its grant, which reach the laptop and the NAS a moment later
			stock.awaitRepo(ctx, t, world.Laptop)
			laptop = stock.clone(ctx, t, world.Laptop)
			journey.laptop = laptop
			if err := os.Symlink(journey.host.path, filepath.Join(laptop.dir, userBot1LinkPath)); err != nil {
				t.Fatal(err)
			}
			laptop.run(ctx, t, "add", "--", userBot1LinkPath)
			laptop.commit(ctx, t, userBotFilePath, userBot1InitialText, userBot1InitialCommit)
			laptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			journey.read(ctx, t, phoneCore, userBot1InitialText, nil)
		} else {
			// the agent starts the repo itself
			path := userBot1CloneDir + "/" + userBotFilePath
			starter := journey.open(ctx, t, world.Phone, "dana-files-start", "")
			starter.turn(ctx, t, "Start a repo for my rehearsal plan.", "Your plan is in its repo.", []userBotFileStep{
				userBot1PlanStep("start-plan", "Start the plan's repo"),
				{id: "start-write", name: "write", args: map[string]any{"path": path, "content": userBot1InitialText}, result: "Successfully wrote"},
				userBot1Git("start-init", "Initialized empty Git repository", "init", journey.remote),
				userBot1Git("start-add", "", "add", "--", userBotFilePath),
				userBot1Git("start-commit", "1 file changed", "commit", "-m", userBot1InitialCommit),
				userBot1Git("start-push", "main -> main", "push", "-u", "origin", "main"),
			})
			starter.end(ctx, t, phoneCore, journey.read(ctx, t, phoneCore, userBot1InitialText, starter))
		}
		journey.checkpoint(ctx, t, userBotFileSeeded, userBot1InitialText)

		// the phone's agent clones, corrects the spelling and pushes, and is refused the host
		const spelled = "The rehearsal is on Monday.\n"
		phoneAgent := journey.open(ctx, t, world.Phone, "dana-files-phone", "")
		var sockets []string
		if !onStore {
			// alone in its namespace, so every listening socket is this process's
			sockets = userBot1Sockets(t)
		}
		noProcess := holdUserBot1NoProcess(t)
		defer noProcess.release(t)
		phoneAgent.turn(ctx, t, "Fix the rehearsal spelling in my plan.", "I saved the spelling correction.",
			append(userBot1EditSteps("phone", "Correct the plan's spelling", journey.remote, repoId, "rehersal", "rehearsal", userBot1SpellCommit),
				userBot1Git("phone-push", "main -> main", "push")))
		phoneAgent.refuseHost(ctx, t, "phone-host")
		if !noProcess.release(t) {
			t.Fatal("something started a process while the phone's agent worked")
		}
		if !onStore {
			if now := userBot1Sockets(t); !slices.Equal(now, sockets) {
				t.Fatalf("the listening sockets changed from %q to %q while the phone's agent worked", sockets, now)
			}
		}
		phoneAgent.end(ctx, t, desk.app.Core(), journey.read(ctx, t, desk.app.Core(), spelled, phoneAgent))
		journey.checkpoint(ctx, t, userBotFilePhoneEdited, spelled)

		// another agent commits a change, the tip moves under it, and it merges the two before it pushes
		executable := ""
		if onStore {
			executable = filepath.Join(userStore1Tools(t, world.binary), "ur")
		}
		mover := journey.open(ctx, t, desk, "dana-files-desk", executable)
		mover.turn(ctx, t, "Change the rehearsal to Tuesday, and wait before you push.", "The change is committed.",
			userBot1EditSteps("desk", "Move the rehearsal", journey.remote, repoId, "Monday", "Tuesday", userBot1MoveCommit))
		if onStore {
			laptop.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
			laptop.commit(ctx, t, userBotFilePath, userBot1PersonText, userBot1PersonCommit)
			laptop.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		} else {
			journey.moveTip(ctx, t, mover)
		}
		// this prompt's first write, the merge, comes after a plan of its own (DESIGN-COMPUTE §33.6)
		mover.turn(ctx, t, "Push it now.", "I merged both changes and pushed them.", append([]userBotFileStep{userBot1PlanStep("push-plan", "Push the rehearsal's change")},
			userBot1MergeSteps("desk", userBot1MergedText, userBot1MergeCommit)...))
		mover.refuseHost(ctx, t, "desk-host")
		mover.end(ctx, t, world.Phone.app.Core(), journey.read(ctx, t, world.Phone.app.Core(), userBot1MergedText, mover))
		subjects := []string{userBot1InitialCommit, userBot1SpellCommit, userBot1PersonCommit, userBot1MoveCommit, userBot1MergeCommit}
		journey.checkMerge(ctx, t, userBot1PersonCommit, userBot1MoveCommit, subjects)
		journey.checkpoint(ctx, t, userBotFileDesktopEdited, userBot1MergedText)
		if onStore {
			laptop.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
			laptop.run(ctx, t, "fsck", "--strict", "--no-dangling")
			if got := laptop.run(ctx, t, "show", "HEAD:"+userBotFilePath); got != strings.TrimSpace(userBot1MergedText) {
				t.Fatalf("stock git on the laptop reads %q", got)
			}
		}

		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's repo went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		plantUserBotWords(closing, map[string][]string{
			"a commit message": {userBot1SpellCommit, userBot1MoveCommit, userBot1MergeCommit},
			"a file's text":    {strings.TrimSpace(userBot1MergedText)}, "a file's path": {userBotFilePath},
		})
		versions, writers := []*caseFileWrite{}, []string{"phone", "phone", "phone", "phone"}
		statements = append(statements, "repo_create(agents) by phone")
		if onStore {
			writers = []string{"laptop", "phone", "laptop", "desk"}
			statements = append(statements, "repo_create(agent) by phone", "repo_create(agent) by desk")
		} else {
			// the agents that start the repo, correct it, move its tip and merge
			statements = append(statements, slices.Repeat([]string{"repo_create(agent) by phone"}, 4)...)
		}
		for index, text := range []string{userBot1InitialText, spelled, userBot1PersonText, userBot1MergedText} {
			versions = append(versions, &caseFileWrite{deviceName: writers[index], byteCount: len(text)})
		}
		holder := world.Phone.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: holder.ConfigFollower().Client(), community: true, deviceNames: journey.devices,
			files:      []*caseRepoFile{{repo: holder.EvsClient().Repo(repoId), path: userBotFilePath, versions: versions}},
			statements: statements,
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// On an island Dana's second agent writes the newer commit, in the repo and with no clone. The first one stays open, and
// takes the phone's one engine back afterwards.
func (self *userBot1VariantJourney) moveTip(ctx context.Context, t testing.TB, mover *userBot1VariantAgent) {
	t.Helper()
	const prompt, answer = "Move my rehearsal to Wednesday.", "It is on Wednesday."
	harness, err := mover.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	tip := self.read(ctx, t, mover.core, "The rehearsal is on Monday.\n", nil)
	model := newUserBotFileModel(t, userBotFileTurns(t, prompt, answer, []userBotFileStep{
		userBot1PlanStep("move-plan", "Move the rehearsal"),
		{id: "move-write", name: sidecar.HarnessToolEvsWrite, result: "written",
			args: userBotFileWriteArgs(self.repoId, int64(tip.Version), userBot1PersonText, userBot1PersonCommit)},
	}))
	if err := mover.core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-files-move", Model: computetest.ScriptedModelDefaultName,
		Tools: []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite}})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	userBot4Prompt(ctx, t, agent, prompt)
	if model.Remaining() != 0 {
		t.Fatalf("the second agent left %d turns of its script", model.Remaining())
	}
	if err := mover.core.SetInferLocalEngine(mover.model); err != nil {
		t.Fatal(err)
	}
	self.read(ctx, t, mover.core, userBot1PersonText, nil)
}
