//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-1's local Harness uses ordinary workspace and EVS tools on hosted storage.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	userBotFilePath = "rehearsal.txt"
	// One scripted turn, whose every step answers at once.
	userBotFileTurnTimeout = 45 * time.Second
	// The events a stopped turn's failure shows.
	userBotFileShownEvents = 6
)

// Dana's agent clones a repo, edits it, commits and pushes, from the phone and from the terminal, where the push meets
// her own newer commit. It is refused a shell and every host path. Each device reopens the other run's signed record.
func TestE2eUserBot1(t *testing.T) {
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant == userVariantStore || variant == userVariantIsland {
		runUserBot1Variant(t, newUserVariantRun(t, "BOT-1", userVariantStore, userVariantIsland))
		return
	}
	stock := readUserBotFileStockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserBotFiles(t, true, stock, newCaseClose(t, "BOT-1", nil))
}

// The same journey through the EVS tools alone, which need no clone.
func TestE2eUserBot1HostedFiles(t *testing.T) {
	stock := readUserBotFileStockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserBotFiles(t, false, stock, newCaseClose(t, "BOT-1", nil))
}

// Drives the phone and terminal turns and optionally checks the signed run journal.
func testUserBotFiles(t *testing.T, verifyRecord bool, stock *userBotFileStockRun, closing *caseClose) {
	t.Helper()
	requireUserSdkFixture(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		executable = buildUserGatewayUr(t)
	} else {
		if !filepath.IsAbs(executable) {
			t.Fatal("the supplied ur CLI path must be absolute")
		}
		link := filepath.Join(t.TempDir(), "ur")
		if err := os.Symlink(executable, link); err != nil {
			t.Fatal(err)
		}
		executable = link
	}
	binDir := filepath.Dir(executable)
	if err := os.Symlink(executable, filepath.Join(binDir, "git-remote-ur")); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		emptyModel, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, emptyModel.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		evsRuns, gkmRuns := 0, 0
		if stock != nil {
			evsRuns = world.Block(WorldBlockEvs).RunCount()
			gkmRuns = world.Block(WorldBlockGkm).RunCount()
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network := userStoreNetwork(ctx, t, world, 1)
		laptop := network.Owner()
		// a direct way between the two opens and closes sockets of its own at any time, and the case holds the process's own
		// against each other while the phone's agent works: the devices keep to the relay from before there are two
		if err := laptop.Sidecar().SetDirectLinks(ctx, false, sidecar.SidecarActConfirmed); err != nil {
			t.Fatalf("turn direct links off: %v", err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		phoneCore := phone.app.Core()
		laptopCore := laptop.Sidecar()
		boundRepoId := userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), "rehearsal")
		userStoreCatchUp(ctx, t, phone)
		repoId, err := sidecar.ParseId(boundRepoId.String())
		if err != nil {
			t.Fatal(err)
		}
		vaultId := awaitWorldMemberVault(ctx, t, laptop.Follower(), laptop.MemberId)
		awaitWorldRepoKeys(t, ctx, world, network, repoId, vaultId)
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("verify the repo and run vault on the phone: %v", err)
		}
		git := newUserStoreGitDevice(ctx, t, laptop, gitBinary, binDir)
		phoneEvs := phoneCore.EvsClient()
		if phoneEvs == nil {
			t.Fatal("open the phone's independent EVS client")
		}
		// a Harness opens no run whose session it cannot claim in the vault (DESIGN-COMPUTE QD-2094)
		phoneRecord, desktopRecord := prepareUserBotFileRecord(ctx, t, phoneCore), prepareUserBotFileRecord(ctx, t, laptopCore)
		const initial = "The rehersal is on Monday.\n"
		const phoneText = "The rehearsal is on Monday.\n"
		const desktopText = "The rehearsal is on Tuesday.\n"
		remote := "ur://" + git.label + "/id:" + boundRepoId.String()
		git.run("clone", "--quiet", remote, git.cloneDir)
		git.mount(repoId, "Dana")
		host := newUserBot1Host(t)
		if verifyRecord {
			if err := os.Symlink(host.path, filepath.Join(git.cloneDir, userBot1LinkPath)); err != nil {
				t.Fatal(err)
			}
			git.git("add", "--", userBot1LinkPath)
		}
		seed := git.commit(userBotFilePath, initial, "Add the rehearsal plan")
		git.git("push", "origin", "HEAD:refs/heads/main")
		firstVersion := userFindRead(ctx, t, phone.app.GetEvs(), boundRepoId, userBotFilePath, 0)
		if firstVersion.Version <= 0 || string(firstVersion.Data) != initial {
			t.Fatal("the approved Git repo did not contain the seeded plan")
		}
		if stock.selects(userBotFileSeeded) {
			stock.checkRecovery(ctx, t, world, phoneEvs.Repo(repoId), userBotFileWitness{
				checkpoint: "laptop seed commit", content: initial, tip: seed,
				version: uint64(firstVersion.Version), signer: laptopCore.Identity().SidecarId,
			})
		}

		const phonePrompt, phoneAnswer = "Fix the rehearsal spelling in my plan.", "I saved the spelling correction."
		const phoneCommit = "Fix the spelling in Dana's plan"
		phoneSteps := userBotFileSteps(repoId, firstVersion.Version, "rehersal is on Monday", phoneText, phoneCommit)
		phoneTurns := userBotFileTurns(t, phonePrompt, phoneAnswer, phoneSteps)
		phoneHostSteps := userBot1HostSteps("phone-host", host)
		if verifyRecord {
			phoneSteps = append(userBot1EditSteps("phone", "Correct the plan's spelling", remote, repoId, "rehersal", "rehearsal", phoneCommit),
				userBot1Git("phone-push", "main -> main", "push"))
			phoneTurns = append(userBotFileTurns(t, phonePrompt, phoneAnswer, phoneSteps),
				userBotFileTurns(t, userBot1HostPrompt, userBot1HostAnswer, phoneHostSteps)...)
		}
		phoneModel := newUserBotFileModel(t, phoneTurns)
		if err := phoneCore.SetInferLocalEngine(phoneModel); err != nil {
			t.Fatal(err)
		}
		phoneWorkspace := t.TempDir()
		phoneView, err := phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, phoneWorkspace))
		if err != nil {
			t.Fatal(err)
		}
		phoneWorkspace = userWorkspaceParent(t, phoneCore)
		modelName := computetest.ScriptedModelDefaultName
		checkUserBotFileWorkspace(t, phoneWorkspace, false)
		tools := userBot1Tools()
		toolJson, err := json.Marshal(tools)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{userBot1Shell, "computer_use"} {
			if agentId, err := phoneView.NewAgent(fmt.Sprintf(`{"name":"dana-files-refused","model":%q,"tools":["read",%q]}`, modelName, name)); err == nil ||
				agentId != "" || !strings.Contains(err.Error(), sidecar.ErrHarnessToolOutsideProfile.Error()) {
				t.Fatalf("the phone started an agent with the unserved tool %s: %v", name, err)
			}
		}
		checkUserBotFileWorkspace(t, phoneWorkspace, false)
		phoneAgentId, err := phoneView.NewAgent(fmt.Sprintf(`{"name":"dana-files-phone","model":%q,"tools":%s}`, modelName, toolJson))
		if err != nil {
			t.Fatal(err)
		}
		showUserBotView(t, closing, "phone", "the bot's run", phoneView, phoneAnswer, phoneCommit)
		phoneAgent := userBotFileAgent(t, phoneCore, phoneAgentId)
		defer phoneAgent.Close()
		phoneRunId := phoneAgent.Run().Id()
		phoneEvents, closePhoneView := watchUserBotFileEvents(ctx, phoneView)
		defer closePhoneView()
		sockets := userBot1Sockets(t)
		noProcess := holdUserBot1NoProcess(t)
		defer noProcess.release(t)
		if err := phoneView.Prompt(phoneAgentId, phonePrompt); err != nil {
			t.Fatal(err)
		}
		phoneTurn := checkUserBotFileEvents(ctx, t, phoneEvents, phoneSteps, phoneAnswer, verifyRecord)
		if err := phoneAgent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		phoneRecordTurns := []userBotFileTurn{{prompt: phonePrompt, answer: phoneAnswer, steps: phoneSteps, events: phoneTurn}}
		if verifyRecord {
			if err := phoneView.Prompt(phoneAgentId, userBot1HostPrompt); err != nil {
				t.Fatal(err)
			}
			hostTurn := checkUserBotFileEvents(ctx, t, phoneEvents, phoneHostSteps, userBot1HostAnswer, verifyRecord)
			if err := phoneAgent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			phoneRecordTurns = append(phoneRecordTurns, userBotFileTurn{prompt: userBot1HostPrompt, answer: userBot1HostAnswer, steps: phoneHostSteps, events: hostTurn})
		}
		if !noProcess.release(t) {
			t.Fatal("something started a process while the phone's agent worked")
		}
		if now := userBot1Sockets(t); !slices.Equal(now, sockets) {
			t.Fatalf("the listening sockets changed from %q to %q while the phone's agent worked", sockets, now)
		}
		host.checkUntouched(t)
		if phoneModel.Remaining() != 0 || phoneModel.Saw([]byte(userBot1HostCanary)) {
			t.Fatal("the phone did not complete the script without the host's bytes")
		}
		workspace := checkUserBotFileWorkspace(t, phoneWorkspace, true)
		if verifyRecord {
			workspace = filepath.Join(workspace, userBot1CloneDir)
		}
		userRestoreCheckFile(t, workspace, userBotFilePath, phoneText)
		phoneTip, phoneWrite := verifyUserBotFileCommit(ctx, t, git, git.evs.Repo(repoId), phoneCore.Identity().SidecarId,
			phoneAgent.Id(), seed, phoneCommit, phoneText)

		if err := phoneView.Close(phoneAgentId); err != nil {
			t.Fatal(err)
		}
		checkUserBotFileWorkspace(t, phoneWorkspace, false)
		t.Log("the phone wrote its signed Git change and removed its workspace")
		if stock.selects(userBotFilePhoneEdited) {
			stock.checkRecovery(ctx, t, world, git.evs.Repo(repoId), userBotFileWitness{
				checkpoint: "phone edit", content: phoneText, tip: phoneTip,
				version: phoneWrite.Version, signer: phoneCore.Identity().SidecarId, agent: phoneAgent.Id(),
			})
		}

		const desktopPrompt, desktopAnswer = "Change the rehearsal to Tuesday.", "I saved the Tuesday rehearsal."
		const stalePrompt, staleAnswer = "Apply my earlier Monday draft as it was.", "The old draft was refused."
		const desktopCommit = "Move Dana's rehearsal to Tuesday"
		desktopSteps := userBotFileSteps(repoId, int64(phoneWrite.Version), "rehearsal is on Monday", desktopText, desktopCommit)
		// each prompt's first write comes after its own plan (DESIGN-COMPUTE §33.6)
		staleSteps := []userBotFileStep{userBot1PlanStep("stale-plan", "Restore the older draft"), {id: "stale-write", name: sidecar.HarnessToolEvsWrite, failed: true,
			args: userBotFileWriteArgs(repoId, firstVersion.Version, initial, "Restore the older draft"), result: "the path moved past base_version"}}
		desktopTurns := userBotFileTurns(t, desktopPrompt, desktopAnswer, desktopSteps)
		desktopHostSteps := userBot1HostSteps("desktop-host", host)
		beforePush := computetest.NewScriptedStall(0)
		defer beforePush.Release()
		finalText := desktopText
		if verifyRecord {
			finalText = userBot1MergedText
			editSteps := userBot1EditSteps("desktop", "Move the rehearsal", remote, repoId, "Monday", "Tuesday", desktopCommit)
			desktopSteps = append(slices.Clone(editSteps), userBot1MergeSteps("desktop", userBot1MergedText, userBot1MergeCommit)...)
			desktopTurns = userBotFileTurns(t, desktopPrompt, desktopAnswer, desktopSteps)
			// the turn that pushes waits until Dana's own commit has moved the tip
			desktopTurns[len(editSteps)].Stall = beforePush
			desktopTurns = append(desktopTurns, userBotFileTurns(t, userBot1HostPrompt, userBot1HostAnswer, desktopHostSteps)...)
			// it looks at the repo as it stands before it writes the old draft
			staleSteps = slices.Insert(staleSteps, 1,
				userBotFileStep{id: "stale-list", name: sidecar.HarnessToolEvsList, args: map[string]any{"repo": repoId.String()}, result: userBotFilePath},
				userBotFileStep{id: "stale-read", name: sidecar.HarnessToolEvsRead, args: map[string]any{"repo": repoId.String(), "path": userBotFilePath},
					result: strings.TrimSpace(finalText)})
		}
		desktopModel := newUserBotFileModel(t, append(desktopTurns, userBotFileTurns(t, stalePrompt, staleAnswer, staleSteps)...))
		if err := laptopCore.SetInferLocalEngine(desktopModel); err != nil {
			t.Fatal(err)
		}
		desktopHarness, err := laptopCore.Harness()
		if err != nil {
			t.Fatal(err)
		}
		desktopWorkspace := t.TempDir()
		desktopHarness.SetHost(userBotFileWorkspace(desktopWorkspace))
		desktopWorkspace = userWorkspaceParent(t, laptopCore)
		if refused, err := desktopHarness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-files-refused", Model: modelName,
			Tools: []string{"read", userBot1Shell}}); !errors.Is(err, sidecar.ErrHarnessToolOutsideProfile) || refused != nil {
			t.Fatalf("the desktop started an agent with a shell: %v", err)
		}
		checkUserBotFileWorkspace(t, desktopWorkspace, false)
		desktopAgent, err := desktopHarness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-files-terminal", Model: modelName, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		defer desktopAgent.Close()
		desktopRunId := desktopAgent.Run().Id()
		// as ur daemon registers them: it tells the person's call from one a harness made
		for _, method := range git.daemon.HarnessMethods() {
			if err := git.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		home := filepath.Dir(git.cloneDir)
		t.Setenv("XDG_RUNTIME_DIR", home)
		terminal := &userGatewayCli{executable: executable, home: home, instance: "store",
			env: append(slices.Clone(git.environment), "HOME="+home, "TERM=dumb")}
		terminalSettings := sdk.DefaultSidecarSettings()
		terminalSettings.Instance = terminal.instance
		terminalApp, err := sdk.NewSidecarRemote(nil, terminalSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer terminalApp.Close()
		terminalView, err := terminalApp.NewHarness(`{}`)
		if err != nil {
			t.Fatal(err)
		}
		if agentId, err := terminalView.NewAgent(`{"name":"dana-files-terminal"}`); err != nil || agentId != desktopAgent.Id().String() {
			t.Fatalf("the remote SDK did not open the terminal's existing agent: %v", err)
		}
		showUserBotView(t, closing, "laptop", "the bot's run in the app", terminalView, desktopAnswer, staleAnswer)
		desktopEvents, closeTerminalView := watchUserBotFileEvents(ctx, terminalView)
		defer closeTerminalView()
		personTip, output := "", ""
		if verifyRecord {
			personTip, output = runUserBot1Conflict(ctx, t, terminal, desktopAgent.Name(), desktopPrompt, desktopAnswer, beforePush, func() string {
				git.git("pull", "--quiet", "--ff-only", "origin", "main")
				tip := git.commit(userBotFilePath, userBot1PersonText, userBot1PersonCommit)
				git.git("push", "origin", "HEAD:refs/heads/main")
				return tip
			})
		} else {
			output = runUserBotFileTerminal(ctx, t, terminal, desktopAgent.Name(), desktopPrompt, desktopAnswer)
		}
		desktopTurn := checkUserBotFileEvents(ctx, t, desktopEvents, desktopSteps, desktopAnswer, verifyRecord)
		checkUserBotFileRender(t, output, desktopSteps, desktopTurn.tools)
		showUserBotOutput(closing, "laptop", "ur harness", output, desktopAnswer, "$0.00 this run")
		workspace = checkUserBotFileWorkspace(t, desktopWorkspace, true)
		if verifyRecord {
			workspace = filepath.Join(workspace, userBot1CloneDir)
		}
		userRestoreCheckFile(t, workspace, userBotFilePath, finalText)
		verifyDesktop := func() (string, *sidecar.EvsFileInfo) {
			if verifyRecord {
				return verifyUserBot1Merge(ctx, t, git, phoneEvs.Repo(repoId), laptopCore.Identity().SidecarId, desktopAgent.Id(),
					phoneTip, personTip, desktopCommit)
			}
			return verifyUserBotFileCommit(ctx, t, git, phoneEvs.Repo(repoId), laptopCore.Identity().SidecarId,
				desktopAgent.Id(), phoneTip, desktopCommit, desktopText)
		}
		desktopTip, desktopWrite := verifyDesktop()
		desktopRecordTurns := []userBotFileTurn{{prompt: desktopPrompt, answer: desktopAnswer, steps: desktopSteps, events: desktopTurn}}
		if verifyRecord {
			if !strings.Contains(output, desktopTip[:7]) {
				t.Fatal("the terminal did not show the pushed merge's commit in its tool result")
			}
			checkUserBot1StockClone(ctx, t, git, remote, finalText,
				[]string{"Add the rehearsal plan", phoneCommit, userBot1PersonCommit, desktopCommit, userBot1MergeCommit})
			output = runUserBotFileTerminal(ctx, t, terminal, desktopAgent.Name(), userBot1HostPrompt, userBot1HostAnswer)
			desktopHost := checkUserBotFileEvents(ctx, t, desktopEvents, desktopHostSteps, userBot1HostAnswer, verifyRecord)
			checkUserBotFileRender(t, output, desktopHostSteps, desktopHost.tools)
			host.checkUntouched(t)
			desktopRecordTurns = append(desktopRecordTurns, userBotFileTurn{prompt: userBot1HostPrompt, answer: userBot1HostAnswer, steps: desktopHostSteps, events: desktopHost})
		}

		output = runUserBotFileTerminal(ctx, t, terminal, desktopAgent.Name(), stalePrompt, staleAnswer)
		desktopStale := checkUserBotFileEvents(ctx, t, desktopEvents, staleSteps, staleAnswer, verifyRecord)
		checkUserBotFileRender(t, output, staleSteps, desktopStale.tools)
		desktopRecordTurns = append(desktopRecordTurns, userBotFileTurn{prompt: stalePrompt, answer: staleAnswer, steps: staleSteps, events: desktopStale})
		standingTip, standingWrite := verifyDesktop()
		if standingTip != desktopTip || desktopModel.Remaining() != 0 || desktopModel.Saw([]byte(userBot1HostCanary)) || verifyRecord && standingWrite.PushId != desktopWrite.PushId {
			t.Fatal("the refused stale write moved the signed Git tip or left the script unfinished")
		}
		t.Log("the terminal and its SDK viewer showed the same tool outcomes, including the stale draft refusal")
		closeTerminalView()
		runUserBotFileTerminal(ctx, t, terminal, desktopAgent.Name(), "/close", "")
		checkUserBotFileWorkspace(t, desktopWorkspace, false)
		if stock.selects(userBotFileDesktopEdited) {
			stock.checkRecovery(ctx, t, world, phoneEvs.Repo(repoId), userBotFileWitness{
				checkpoint: "desktop edit after stale refusal", content: finalText, tip: desktopTip,
				version: desktopWrite.Version, signer: laptopCore.Identity().SidecarId, agent: desktopAgent.Id(),
			})
		}
		if verifyRecord {
			userBot4Flush(ctx, t, phoneRecord)
			userBot4Flush(ctx, t, desktopRecord)
			checkUserBotFileRecord(ctx, t, desktopRecord, vaultId, phoneRunId, phoneAgent.Id(), phoneCore.Identity().SidecarId,
				phoneModel, phoneWrite, phoneRecordTurns)
			checkUserBotFileRecord(ctx, t, phoneRecord, vaultId, desktopRunId, desktopAgent.Id(), laptopCore.Identity().SidecarId,
				desktopModel, desktopWrite, desktopRecordTurns)
			t.Log("both devices verified the other's signed tools, local usage, and exact EVS write")
		}
		t.Log("verified both local Harness clients, signed Git commits, stale-version handling, and workspace cleanup")
		if stock != nil {
			if world.Block(WorldBlockEvs).RunCount() != evsRuns+stock.cuts ||
				world.Block(WorldBlockGkm).RunCount() != gkmRuns {
				t.Fatal("the hosted block run counts did not match the verified EVS cuts")
			}
			stock.completed = true
		}

		plantUserBotWords(closing, map[string][]string{
			"a prompt": {phonePrompt, desktopPrompt, stalePrompt}, "an answer": {phoneAnswer, desktopAnswer, staleAnswer},
			"a commit message": {phoneCommit, desktopCommit}, "a file's text": {strings.TrimSpace(finalText)}, "a file's path": {userBotFilePath},
		})
		versions := []*caseFileWrite{{deviceName: "laptop", byteCount: len(initial)}, {deviceName: "phone", byteCount: len(phoneText)}}
		if verifyRecord {
			versions = append(versions, &caseFileWrite{deviceName: "laptop", byteCount: len(userBot1PersonText)})
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptopCore.Identity().SidecarId: "laptop", phoneCore.Identity().SidecarId: "phone"},
			files: []*caseRepoFile{{repo: phoneEvs.Repo(repoId), path: userBotFilePath,
				versions: append(versions, &caseFileWrite{deviceName: "laptop", byteCount: len(finalText)})}},
			// the phone and the repo, then each agent's own inbox
			statements: []string{"sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop",
				"repo_create(agents) by phone", "repo_create(agent) by phone", "repo_create(agent) by laptop"},
		})
		closing.finish(ctx, t)
	})
}

const (
	userBotFileSeeded = iota
	userBotFilePhoneEdited
	userBotFileDesktopEdited
	userBotFileCheckpointCount
)

// A scheduled hosted run of BOT-1: its seed and mode, and the outages it saw.
type userBotFileStockRun struct {
	seed        uint64
	chaos       bool
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

// The schedule the environment names, nil where it names none.
func readUserBotFileStockRun(t testing.TB) *userBotFileStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the BOT-1 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userBotFileStockRun{seed: seed, chaos: chaos == "1"}
}

// Whether the run has its outage at checkpoint.
func (self *userBotFileStockRun) selects(checkpoint uint64) bool {
	return self != nil && self.chaos && self.seed%userBotFileCheckpointCount == checkpoint
}

// Report after the signed journal checks and the journey's fixture cleanups.
func (self *userBotFileStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	storeFaults := self.storeFaults.Load()
	if !self.completed || self.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("BOT-1 completed=%t, verified %d EVS cuts (want %d), and observed %d store fault plans",
			self.completed, self.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"BOT-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// The version of the plan an outage must leave as it was.
type userBotFileWitness struct {
	checkpoint string
	content    string
	tip        string
	version    uint64
	signer     sidecar.Id
	agent      sidecar.Id
}

// At the chosen checkpoint, the other admitted device verifies the signed
// file before and after stopping the real hosted EVS block.
func (self *userBotFileStockRun) checkRecovery(ctx context.Context, t testing.TB, world *World,
	reader *sidecar.EvsRepo, want userBotFileWitness) {
	t.Helper()
	hasAgent := want.agent != (sidecar.Id{})
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := reader.ReadHead(window, &sidecar.EvsReadArgs{
			Path: userBotFilePath, Fresh: true, Provenance: hasAgent,
		}, &body)
		return info, body.String(), err
	}
	checkSigned := func() *sidecar.EvsFileInfo {
		t.Helper()
		info, body, err := read()
		if err != nil || info == nil || body != want.content || info.Path != userBotFilePath ||
			info.Version != want.version || info.SignerSidecarId != want.signer || info.PushId == (sidecar.Id{}) {
			t.Fatalf("the other device could not verify the signed file at the %s: %v", want.checkpoint, err)
		}
		if hasAgent && (info.Provenance == nil || info.Provenance.State != sidecar.EvsProvenanceVerified ||
			info.Provenance.Tainted || info.Provenance.AgentId == nil || *info.Provenance.AgentId != want.agent) {
			t.Fatalf("the signed file at the %s had different agent provenance", want.checkpoint)
		}
		return info
	}

	before := checkSigned()
	block := world.Block(WorldBlockEvs)
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop BOT-1's hosted EVS block: %v", err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || body != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the other device did not see a retryable EVS 503 with zero bytes at the %s: %v", want.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatal("the EVS block did not stay stopped through the other device's read")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart BOT-1's hosted EVS block: %v", err)
	}
	if block.RunCount() != run+1 {
		t.Fatal("the EVS block did not start exactly once")
	}
	after := checkSigned()
	if after.RefId != before.RefId || after.HeadVersion != before.HeadVersion ||
		after.CommitVersion != before.CommitVersion || after.PushId != before.PushId || after.GitOid != before.GitOid {
		t.Fatalf("the signed file or ref changed across the EVS outage at the %s", want.checkpoint)
	}
	_, tip := exportUserBotFileTip(ctx, t, reader)
	if tip != want.tip {
		t.Fatalf("the recovered Git tip at the %s was %s, want %s", want.checkpoint, tip, want.tip)
	}
	self.cuts++
	t.Logf("BOT-1 witnessed one hosted EVS 503 with zero bytes at the %s and recovered the same signed Git tip", want.checkpoint)
}

// The ordinary repo tools enumerate, read and commit the edited workspace file.
func userBotFileSteps(repoId sidecar.Id, version int64, oldText, content, message string) []userBotFileStep {
	return []userBotFileStep{
		userBot1PlanStep("plan", "Change Dana's plan"),
		{id: "repos", name: sidecar.HarnessToolEvsRepos, args: map[string]any{}, result: repoId.String()},
		{id: "list", name: sidecar.HarnessToolEvsList, args: map[string]any{"repo": repoId.String()}, result: userBotFilePath},
		{id: "repo-read", name: sidecar.HarnessToolEvsRead, args: map[string]any{"repo": repoId.String(), "path": userBotFilePath}, result: oldText},
		{id: "work-write", name: "write", args: map[string]any{"path": userBotFilePath, "content": content}, result: "Successfully wrote"},
		{id: "work-read", name: "read", args: map[string]any{"path": userBotFilePath}, result: strings.TrimSpace(content)},
		{id: "repo-write", name: sidecar.HarnessToolEvsWrite, args: userBotFileWriteArgs(repoId, version, content, message), result: "written"},
	}
}

// The commit names the exact file version the person asked the model to change.
func userBotFileWriteArgs(repoId sidecar.Id, version int64, content, message string) map[string]any {
	return map[string]any{"repo": repoId.String(), "path": userBotFilePath, "base_version": version, "content": content, "message": message}
}

// The app's Harness agent the sdk named.
func userBotFileAgent(t testing.TB, core *sidecar.Sidecar, agentId string) sidecar.HarnessAgent {
	t.Helper()
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(agentId)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := harness.Agent(id)
	if !ok {
		t.Fatal("the app's Harness agent did not open")
	}
	return agent
}

// The open run's own directory under parent, or, with open false, that no run left one, nor a lock file.
func checkUserBotFileWorkspace(t testing.TB, parent string, open bool) string {
	t.Helper()
	if open {
		workspace, err := userOneWorkspace(parent)
		if err != nil {
			t.Fatal(err)
		}
		return workspace
	}
	if entries, err := os.ReadDir(parent); err != nil && !errors.Is(err, fs.ErrNotExist) || len(entries) != 0 {
		t.Fatalf("the closed runs left %d entries: %v", len(entries), err)
	}
	return ""
}

// Carries the released SDK event payload to the test's reader.
type userBotFileListener func(string)

// Receives one SDK event.
func (self userBotFileListener) OnEvent(line string) { self(line) }

// Subscribes before the first prompt, with space for every event in a turn.
func watchUserBotFileEvents(ctx context.Context, view *sdk.SidecarHarness) (<-chan string, func()) {
	events := make(chan string, 256)
	subscription := view.AddListener(userBotFileListener(func(line string) {
		select {
		case events <- line:
		case <-ctx.Done():
		}
	}))
	return events, sync.OnceFunc(subscription.Close)
}

// The actual SDK result and call usage in one completed turn.
type userBotFileTurnEvents struct {
	tools  []userBotFileToolResult
	usage  []sidecar.InferUsage
	answer string
}

// A tool result delivered by the SDK.
type userBotFileToolResult struct {
	text    string
	details json.RawMessage
}

// The person's prompt, scripted response and actual displayed events.
type userBotFileTurn struct {
	prompt, answer string
	steps          []userBotFileStep
	events         userBotFileTurnEvents
}

// Reads each completed tool, displayed answer and zero local charge.
func checkUserBotFileEvents(ctx context.Context, t testing.TB, events <-chan string, steps []userBotFileStep, answer string,
	retain bool) userBotFileTurnEvents {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userBotFileTurnTimeout)
	defer cancel()
	var turn userBotFileTurnEvents
	toolCount, usageCount := 0, 0
	answered := false
	var latest []string
	// the question the run waits on, which nothing here answers
	question := ""
	for {
		select {
		case line := <-events:
			latest = append(latest[max(0, len(latest)-userBotFileShownEvents+1):], line)
			var event sidecar.HarnessEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventToolExecutionEnd:
				if toolCount >= len(steps) {
					t.Fatal("the client reported an unexpected tool result")
				}
				step := steps[toolCount]
				var name, id string
				var failed bool
				if !event.Decode("toolName", &name) || !event.Decode("toolCallId", &id) || !event.Decode("isError", &failed) ||
					name != step.name || id != step.id || failed != step.failed || !strings.Contains(line, step.result) {
					t.Fatalf("tool result %d did not show %s with %q (an error %t): %.2000s", toolCount+1, step.name, step.result, step.failed, line)
				}
				if retain {
					var shown struct {
						Content []*sidecar.HarnessPiBlock
						Details json.RawMessage
					}
					if !event.Decode("result", &shown) || len(shown.Content) != 1 || shown.Content[0] == nil || shown.Content[0].Type() != sidecar.HarnessPiBlockText ||
						!strings.Contains(shown.Content[0].Text(), step.result) {
						t.Fatalf("the SDK omitted the actual result text for %s", step.name)
					}
					turn.tools = append(turn.tools, userBotFileToolResult{text: shown.Content[0].Text(), details: shown.Details})
				}
				toolCount++
			case sidecar.HarnessEventUsage:
				var charge, total uint64
				if !event.Decode("chargeNanoUsd", &charge) || !event.Decode("runNanoUsd", &total) || charge != 0 || total != 0 {
					t.Fatal("the SDK did not report zero for the local model's call and run cost")
				}
				if retain {
					usage := sidecar.InferUsage{ChargeNanoUsd: charge}
					if !event.Decode("inputTokens", &usage.InputTokens) || !event.Decode("outputTokens", &usage.OutputTokens) {
						t.Fatal("the SDK omitted the local model's token usage")
					}
					turn.usage = append(turn.usage, usage)
				}
				usageCount++
			case sidecar.HarnessEventMessageEnd:
				message := event.Message()
				if message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(message.Text(), answer) {
					answered = true
					if retain {
						turn.answer = message.Text()
					}
				}
			case sidecar.HarnessEventUiRequest:
				question = line
			case sidecar.HarnessEventUiResponse:
				question = ""
			case sidecar.HarnessEventAgentSettled:
				if !answered || toolCount != len(steps) || usageCount != len(steps)+1 {
					t.Fatalf("the turn showed answer=%t, %d tools and %d usage events", answered, toolCount, usageCount)
				}
				return turn
			}
		case <-ctx.Done():
			t.Fatalf("the Harness turn stopped after %d of %d tools, %d usage events and answer=%t: %v; its open question: %.2000q; its latest events: %.6000s",
				toolCount, len(steps), usageCount, answered, ctx.Err(), question, strings.Join(latest, "\n"))
		}
	}
}

// How long a device that was just admitted waits for the keys of the logs it writes.
const userBotFileKeyTimeout = time.Minute

// Prepares each real device's owned stream and keeps its independent reader.
func prepareUserBotFileRecord(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *sidecar.SidecarRecord {
	t.Helper()
	record := userBot4Record(t, core)
	if err := record.BindMemberReplica(core.ConfigFollower().Client(), core.EvsClient()); err != nil {
		t.Fatalf("bind the device's signed Record replica: %v", err)
	}
	awaitUserBotRecordWriter(ctx, t, record)
	return record
}

// Prepares record's direct writes. A device admitted a moment ago gets its vault's key a moment later, and its own loop
// tries again until then.
func awaitUserBotRecordWriter(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userBotFileKeyTimeout)
	defer cancel()
	var refused error
	if err := s5Wait(wait, func() error {
		refused = record.PrepareDirectWrites(wait)
		if errors.Is(refused, sidecar.ErrGkmUnavailable) {
			return refused
		}
		return nil
	}); err != nil || refused != nil {
		t.Fatalf("prepare the device's Record writer: %v", errors.Join(err, refused))
	}
}

// Relates exact rebuilt requests, displayed tool results and costs to signed Record entries on the other device.
func checkUserBotFileRecord(ctx context.Context, t testing.TB, other *sidecar.SidecarRecord, vaultId, runId, agentId, writerId sidecar.Id,
	model *computetest.ScriptedModel, write *sidecar.EvsFileInfo, turns []userBotFileTurn) {
	t.Helper()
	wantCalls, wantTools := 0, 0
	for _, turn := range turns {
		wantCalls += len(turn.steps) + 1
		wantTools += len(turn.steps)
	}
	modelName := computetest.ScriptedModelDefaultName
	view, rebuilt := userBot4Rebuild(ctx, t, other, vaultId, runId, writerId, modelName, wantCalls)
	captured := model.Calls()
	if len(rebuilt) != wantCalls || len(captured) != wantCalls {
		t.Fatalf("the other device rebuilt %d calls and the model saw %d, wanted %d", len(rebuilt), len(captured), wantCalls)
	}
	entries := map[sidecar.Id]*sidecar.RecordReadEntry{}
	var tools, costs []*sidecar.RecordReadEntry
	for _, entry := range other.Reader().Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		switch entry.Kind() {
		case sidecar.RecordKindSessionEntry, sidecar.RecordKindSessionBlob, sidecar.RecordKindModelCall,
			sidecar.RecordKindToolCall, sidecar.RecordKindCost, sidecar.RecordKindCoverage:
		default:
			continue
		}
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 || len(entry.SignedBytes) == 0 ||
			len(entry.Copies) != 1 || entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) ||
			!bytes.Equal(header.GetAgentId(), agentId.Bytes()) || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceObserved {
			t.Fatalf("the other device did not open the run's verified native %s", entry.Kind())
		}
		entries[entry.EntryId] = entry
		switch entry.Kind() {
		case sidecar.RecordKindToolCall:
			tools = append(tools, entry)
		case sidecar.RecordKindCost:
			costs = append(costs, entry)
		}
	}
	if len(tools) != wantTools || len(costs) != len(turns) {
		t.Fatalf("the signed run has %d tool results and %d costs, wanted %d and %d", len(tools), len(costs), wantTools, len(turns))
	}
	var inputTokens, outputTokens uint64
	callIndex, toolIndex := 0, 0
	for turnIndex, turn := range turns {
		for i, usage := range turn.events.usage {
			call := view.Calls[callIndex]
			observed := captured[callIndex]
			if observed == nil || observed.Err != nil || observed.Request == nil || observed.Request.RunId == nil ||
				*observed.Request.RunId != runId || observed.Request.AgentId == nil || *observed.Request.AgentId != agentId {
				t.Fatalf("local call %d did not complete for the selected run and agent", callIndex+1)
			}
			digest, err := sidecar.SessionRequestSha256Of(observed.Request)
			if err != nil || digest != rebuilt[callIndex].RequestSha256 {
				t.Fatalf("signed call %d differed from the request delivered to the local model: %v", callIndex+1, err)
			}
			var prompt string
			for _, message := range rebuilt[callIndex].Request.Messages {
				if message.Role == sidecar.InferRoleUser {
					prompt = message.Text()
				}
			}
			if prompt != turn.prompt || call.Body.GetInputTokens() != usage.InputTokens || call.Body.GetOutputTokens() != usage.OutputTokens ||
				call.Body.GetReportedMicroUsd() != 0 || usage.ChargeNanoUsd != 0 {
				t.Fatalf("signed call %d lost the person's prompt or the local usage shown in the app", callIndex+1)
			}
			inputTokens += usage.InputTokens
			outputTokens += usage.OutputTokens
			callContext := call.Body.GetContext()
			outputs := callContext.GetOutputNodeIds()
			if len(outputs) != 1 {
				t.Fatalf("signed call %d did not link one assistant output", callIndex+1)
			}
			outputId, err := sidecar.IdFromBytes(outputs[0])
			if err != nil {
				t.Fatalf("read the signed output ID: %v", err)
			}
			output, found := view.Node(outputId)
			if !found || output.Body == nil || !bytes.Equal(output.Body.GetParentNodeId(), callContext.GetInputNodeId()) {
				t.Fatal("the signed assistant output did not follow the request's input node")
			}
			assistant := userBotFileSignedMessage(t, output)
			if assistant.Role() != sidecar.HarnessPiRoleAssistant {
				t.Fatal("the signed model response was not an assistant message")
			}
			if i < len(turn.steps) {
				step := turn.steps[i]
				wantedArgs, err := json.Marshal(step.args)
				toolCalls := assistant.ToolCalls()
				if err != nil || len(toolCalls) != 1 || toolCalls[0].Id != step.id || toolCalls[0].Name != step.name ||
					!equalUserBotFileJson(toolCalls[0].Arguments, wantedArgs) {
					t.Fatalf("the signed assistant response did not call %s with its exact arguments: %v", step.name, err)
				}
				next := view.Calls[callIndex+1].Body.GetContext()
				resultId, err := sidecar.IdFromBytes(next.GetInputNodeId())
				if err != nil {
					t.Fatalf("read the next signed request's input ID: %v", err)
				}
				result, found := view.Node(resultId)
				if !found || result.Body == nil || !bytes.Equal(result.Body.GetParentNodeId(), outputId.Bytes()) {
					t.Fatalf("the next model request did not follow %s's result node", step.name)
				}
				checkUserBotFileToolRecord(t, vaultId, runId, step, turn.events.tools[i], tools[toolIndex], entries[result.EntryId], result, write)
				toolIndex++
			} else if assistant.Text() != turn.answer || assistant.Text() != turn.events.answer || len(assistant.ToolCalls()) != 0 {
				t.Fatal("the signed final answer differed from the answer the app showed")
			}
			callIndex++
		}
		cost := &protocol.RunCostBody{}
		entry := costs[turnIndex]
		if err := proto.Unmarshal(entry.Body, cost); err != nil || len(cost.GetUsage()) != 1 || entry.Header.Header.GetSeq() <= view.Calls[callIndex-1].Seq {
			t.Fatalf("read the signed cost following turn %d: %v", turnIndex+1, err)
		}
		usage := cost.GetUsage()[0]
		if usage.GetModel() != modelName || usage.GetCalls() != uint64(callIndex) || usage.GetInputTokens() != inputTokens ||
			usage.GetOutputTokens() != outputTokens || usage.GetReportedMicroUsd() != 0 {
			t.Fatalf("the signed cumulative cost for turn %d disagreed with the displayed local usage", turnIndex+1)
		}
	}
}

// Opens the exact signed Pi message advertised by the journal reader.
func userBotFileSignedMessage(t testing.TB, node *sidecar.SessionReadNode) *sidecar.HarnessPiMessage {
	t.Helper()
	item := &sidecar.HarnessPiEntry{}
	if err := json.Unmarshal(node.Body.GetItem(), item); err != nil || node.State != sidecar.RecordEntryLive || node.Invalid != nil || item.Message() == nil {
		t.Fatalf("open a verified native message node: %v", err)
	}
	return item.Message()
}

// Compares two JSON values with the journal's canonical encoding.
func equalUserBotFileJson(first, second []byte) bool {
	if bytes.Equal(first, second) {
		return true
	}
	a, firstErr := sidecar.CanonicalJson(first)
	b, secondErr := sidecar.CanonicalJson(second)
	return firstErr == nil && secondErr == nil && bytes.Equal(a, b)
}

// Binds a native tool receipt to the exact displayed result and its signed session node.
func checkUserBotFileToolRecord(t testing.TB, vaultId, runId sidecar.Id, step userBotFileStep, shown userBotFileToolResult,
	tool, resultEntry *sidecar.RecordReadEntry, node *sidecar.SessionReadNode, write *sidecar.EvsFileInfo) {
	t.Helper()
	body := &protocol.ToolCallBody{}
	actionId, err := sidecar.RecordToolActionId(runId, step.id)
	if err != nil {
		t.Fatal(err)
	}
	header := tool.Header.Header
	refs := header.GetContent()
	if err := proto.Unmarshal(tool.Body, body); err != nil || resultEntry == nil || len(refs) != 1 || header.GetSeq() <= node.Seq ||
		body.GetToolUseId() != step.id || body.GetToolName() != step.name || !bytes.Equal(header.GetActionId(), actionId[:]) ||
		!bytes.Equal(refs[0].GetRepoId(), vaultId.Bytes()) || !bytes.Equal(refs[0].GetObjectId(), node.EntryId.Bytes()) ||
		!bytes.Equal(refs[0].GetCommitment(), resultEntry.Header.Header.GetBodyCommitment()) {
		t.Fatalf("the signed %s call did not link its exact result entry: %v", step.name, err)
	}
	result := userBotFileSignedMessage(t, node)
	if result.Role() != sidecar.HarnessPiRoleToolResult || result.ToolCallId() != step.id || result.ToolName() != step.name ||
		result.IsError() != step.failed || result.Text() != shown.text || !equalUserBotFileJson(result.Details(), shown.details) {
		t.Fatalf("the signed %s result differed from the app's result", step.name)
	}
	if step.name == sidecar.HarnessToolEvsWrite && !step.failed {
		var reply struct {
			Data struct {
				Status  string
				Version uint64
				PushId  string `json:"push_id"`
			}
		}
		if err := json.Unmarshal([]byte(result.Text()), &reply); err != nil || reply.Data.Status != "written" ||
			reply.Data.Version != write.Version || reply.Data.PushId != write.PushId.String() {
			t.Fatalf("the signed tool result did not name the exact verified EVS push: %v", err)
		}
	}
}

// Sends a real terminal prompt or closes the run with the terminal command.
func runUserBotFileTerminal(ctx context.Context, t testing.TB, cli *userGatewayCli, name, prompt, answer string) string {
	t.Helper()
	output, err := userBotFileTerminalTurn(ctx, cli, name, prompt, answer)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// The terminal turn itself, for a caller that acts while it runs.
func userBotFileTerminalTurn(ctx context.Context, cli *userGatewayCli, name, prompt, answer string) (string, error) {
	return userBotFileTerminalUntil(ctx, cli, name, prompt, func(output string) bool {
		_, rest, found := strings.Cut(output, answer)
		return found && strings.Contains(rest, "$0.00 this run")
	})
}

// A terminal turn whose person quits once the terminal has printed what done looks for.
func userBotFileTerminalUntil(ctx context.Context, cli *userGatewayCli, name, prompt string, done func(output string) bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := cli.command(ctx, cli.executable, "harness", "--agent="+name)
	terminal, err := pty.Start(cmd)
	if err != nil {
		return "", err
	}
	defer terminal.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	var output bytes.Buffer
	var sent, quit bool
	var buffer [4096]byte
	for {
		n, readErr := terminal.Read(buffer[:])
		output.Write(buffer[:n])
		if !sent && strings.Contains(output.String(), "Type to prompt") {
			if _, err := terminal.WriteString(prompt + "\n"); err != nil {
				return output.String(), err
			}
			sent = true
			quit = prompt == "/close"
		}
		if sent && !quit && done(output.String()) {
			if _, err := terminal.WriteString("/quit\n"); err != nil {
				return output.String(), err
			}
			quit = true
		}
		if readErr != nil {
			if !errors.Is(readErr, syscall.EIO) && !errors.Is(readErr, io.EOF) {
				return output.String(), readErr
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil || !sent || !quit {
		return output.String(), fmt.Errorf("the terminal Harness did not show its completed turn: %v (%s)", err, output.String())
	}
	return output.String(), nil
}

// Checks the person's terminal rendered each tool, the result the app received for it, and the local cost.
func checkUserBotFileRender(t testing.TB, output string, steps []userBotFileStep, tools []userBotFileToolResult) {
	t.Helper()
	if !strings.Contains(output, "$0.00 this call") || !strings.Contains(output, "$0.00 this run") {
		t.Fatal("the terminal omitted its zero local cost")
	}
	for i, step := range steps {
		lines := []string{step.name, step.result}
		if i < len(tools) {
			lines = append(userBotFileTerminalLines(tools[i]), step.name)
		}
		for _, line := range lines {
			if !strings.Contains(output, line) {
				t.Fatalf("the terminal omitted %q of %s: %.6000q", line, step.name, output[max(0, strings.Index(output, step.name)):])
			}
		}
	}
}

// What a terminal shows of a tool's result: its diff, else its last lines.
func userBotFileTerminalLines(result userBotFileToolResult) []string {
	settings := sidecar.DefaultHarnessSettings()
	var details struct {
		Diff string `json:"diff"`
	}
	if json.Unmarshal(result.details, &details) == nil && details.Diff != "" {
		lines := strings.Split(sidecar.HarnessSanitize(details.Diff), "\n")
		return lines[:min(len(lines), settings.TerminalDiffLineCount)]
	}
	lines := strings.Split(strings.TrimRight(sidecar.HarnessSanitize(result.text), "\n"), "\n")
	return lines[max(0, len(lines)-settings.TerminalToolOutputLineCount):]
}

// Reads signed EVS provenance on the other device and checks the verified Git
// export against its exact parent, message, and changed file using stock Git.
func verifyUserBotFileCommit(ctx context.Context, t testing.TB, git *userStoreGitDevice, repo *sidecar.EvsRepo, writerId, agentId sidecar.Id,
	parent, message, content string) (string, *sidecar.EvsFileInfo) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBotFilePath, Fresh: true, Provenance: true}, &body)
	if err != nil || info == nil || body.String() != content || info.SignerSidecarId != writerId || info.PushId == (sidecar.Id{}) ||
		info.Provenance == nil || info.Provenance.State != sidecar.EvsProvenanceVerified || info.Provenance.Tainted ||
		info.Provenance.AgentId == nil || *info.Provenance.AgentId != agentId {
		t.Fatalf("the separate reader did not verify the agent's signed file write: %v", err)
	}
	archive, tip := exportUserBotFileTip(ctx, t, repo)
	read := func(args ...string) string { return git.run(append([]string{"-C", archive}, args...)...) }
	if read("rev-parse", tip+"^") != parent || read("show", "-s", "--format=%s", tip) != message ||
		read("show", tip+":"+userBotFilePath) != strings.TrimSpace(content) || read("diff-tree", "--no-commit-id", "--name-only", "-r", tip) != userBotFilePath {
		t.Fatal("stock Git did not verify the expected commit and single-file change")
	}
	return tip, info
}

// Exports the repo's main branch as a bare Git repo, and names its tip.
func exportUserBotFileTip(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) (archive, tip string) {
	t.Helper()
	archive = filepath.Join(t.TempDir(), "verified.git")
	exported, err := repo.Export(ctx, &sidecar.EvsExportArgs{Dir: archive, RefNames: [][]byte{sidecar.EvsMainRefName}})
	if err != nil || exported == nil || len(exported.Refs) != 1 || len(exported.Refs[0].Refused) != 0 || exported.Refs[0].Rewritten != 0 {
		t.Fatalf("export the Git commit reconstructed from signed EVS: %v", err)
	}
	return archive, exported.Refs[0].Tip.String()
}
