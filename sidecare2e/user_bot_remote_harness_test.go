//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5 uses the desktop's native daemon, Harness and signed EVS approval
// channel, and the app's own management views over the desktop's SSH endpoint
// (user_bot_remote_link_test.go). A second enrolled app stands in for ur.io's
// page Worker. Each device has its own signed admission and approval view in
// the private hosted world.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot5AgentName = "dana-rehearsal"
	// a session that Dana never shows to her team
	userBot5UnshownName = "dana-unshown"
	userBot5Path        = "AGENTS.md"
	userBot5Before      = "# Rehearsal\n"
	userBot5After       = "# Rehearsal\nUse the blue rehearsal checklist.\n"
	userBot5Prompt      = "Read the rehearsal plan."
	userBot5Steer       = "Save the blue rehearsal checklist note."
	userBot5Follow      = "Confirm the rehearsal note."
	userBot5Cap         = "Run the bounded rehearsal checklist."
	userBot5ToolId      = "write-rehearsal-note"
	// how the desktop tells the run what its approved write did (DESIGN-COMPUTE §34.6)
	userBot5ToolResult = "Your call " + userBot5ToolId + " (evs_write, which waited on "
	userBot5TurnLimit  = 4
	userBot5VaultPath  = "fixtures/rehearsal.txt"
	userBot5VaultNote  = "Dana's private fixture rehearsal note."
)

// Dana's phone and the browser representative control one open desktop run.
// The approval uses the SDK's signed vault channel while the phone link drops,
// the desktop sleeps mid-run, and a device that is not hers gets no answer.
func TestE2eUserBot5(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserBotSchedule(t, "BOT-5", []string{"node"}, []string{"before the devices attach", "after the approved write"})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana-bot5", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		desktop := network.Owner()
		core := desktop.Sidecar()
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		phone := openUserBot5Phone(ctx, t, space, root)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		page := openUserBot5Phone(ctx, t, space, root)
		defer page.close(t)
		if page.app.Core().Identity().SidecarId == phone.app.Core().Identity().SidecarId {
			t.Fatal("the phone and browser representative share an identity")
		}
		admitUserBot5Page(ctx, t, phone.app, page.app, network.MemberId())
		if err := desktop.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}

		vaultId := awaitWorldMemberVault(ctx, t, desktop.Follower(), desktop.MemberId)
		if _, err := core.EvsClient().Repo(vaultId).Write(ctx, &sidecar.EvsWriteArgs{
			Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote)),
		}); err != nil {
			t.Fatalf("write the signed private vault witness: %v", err)
		}
		repo, err := network.CreateRepo(ctx, desktop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := network.Grant(ctx, desktop, repo.RepoId(), network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		seed, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: userBot5Path, Content: strings.NewReader(userBot5Before), Size: int64(len(userBot5Before)),
		})
		if err != nil || seed == nil {
			t.Fatalf("seed the shared rehearsal file: %v", err)
		}
		writer, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(desktop.Follower().Client(), core.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, desktop)
		if err != nil {
			t.Fatal(err)
		}
		phoneRecord := userBot5ApprovalReplica(ctx, t, phone.app, desktop, vaultId)
		pageRecord := userBot5ApprovalReplica(ctx, t, page.app, desktop, vaultId)

		firstStall, followStall := scriptUserBot5Turns(t, model, repo.RepoId(), seed.PathVersion)
		defer firstStall.Release()
		defer followStall.Release()
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		workspace := t.TempDir()
		harness.SetHost(userBotFileWorkspace(workspace))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: userBot5AgentName, Model: computetest.ScriptedModelDefaultName,
			Tools: []string{"read", sidecar.HarnessToolEvsWrite}, MaxTurnCount: userBot5TurnLimit,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		writeUserBot5WorkspaceNote(t, workspace)
		daemon := startUserBot5Daemon(ctx, t, desktop, agent)
		witness, err := daemon.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer witness.Close()
		readUserBot5OwnDesktop(ctx, t, phone.app, desktop, agent.Name())

		// Each device registers its own SSH key, and the desktop answers through its endpoint alone.
		registerUserBot5DaemonKey(ctx, t, core)
		link := newUserBot5Link(ctx, t, core)
		phoneView := newUserBot5Device(ctx, t, phone.app, link.desktopId)
		pageView := newUserBot5Device(ctx, t, page.app, link.desktopId)
		for _, device := range []*sidecar.Sidecar{phone.app.Core(), page.app.Core()} {
			// an app has bound its own roster by now, whose overlay window needs the platform's VPN component
			device.UseDeviceSshDialForTest(t, link.dial(device.Identity().SidecarId))
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), page.app.Core())

		// Both devices list the desktop and its one agent. The phone attaches to its run while the browser manages the
		// whole desktop.
		runId, agentId := agent.Run().Id().String(), agent.Id().String()
		for _, device := range []*userBot5Device{phoneView, pageView} {
			listed := device.agents(t)
			if len(listed) != 1 || listed[0].Name != agent.Name() || listed[0].Id != agent.Id() || listed[0].Run != agent.Run().Id() {
				t.Fatalf("the device did not discover the existing desktop run: %+v", listed)
			}
		}
		phoneReads := func(ctx context.Context) (string, error) {
			var data bytes.Buffer
			info, err := phone.app.Core().EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5VaultPath, Fresh: true}, &data)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%d %s %s", info.Version, info.SignerSidecarId, data.String()), nil
		}
		schedule.at(ctx, t, world, "before the devices attach", phoneReads)
		phoneView.attach(ctx, t, runId, agentId)
		pageView.manage(ctx, t, agentId)
		refuseUserBot5Stream(ctx, t, link, phoneView, sidecar.NewId(), runId)

		if err := phoneView.view.Prompt(agentId, userBot5Prompt); err != nil {
			t.Fatalf("prompt the desktop's run from the phone: %v", err)
		}
		waitUserBot5Stall(ctx, t, firstStall, "the first desktop model turn")
		if err := phoneView.view.Steer(agentId, userBot5Steer); err != nil {
			t.Fatalf("steer the desktop's run from the phone: %v", err)
		}
		if err := pageView.view.FollowUp(agentId, userBot5Follow); err != nil {
			t.Fatalf("follow up on the desktop's run from the browser: %v", err)
		}
		droppedAt := userBot5LastShown(t, readUserBot5DesktopEvents(ctx, t, daemon, witness))
		for _, device := range []*userBot5Device{phoneView, pageView} {
			device.through(ctx, t, droppedAt)
		}
		link.cut(phoneView.id)
		phoneView.awaitState(ctx, t, sidecar.HarnessAttachReconnecting)
		firstStall.Release()

		approvalId := awaitUserBot5DesktopApproval(ctx, t, daemon, witness, writer)
		rehearsal := readUserBot5File(ctx, t, repo)
		if rehearsal.info.Version != seed.PathVersion || rehearsal.body != userBot5Before {
			t.Fatal("the native tool changed the shared work before an approval")
		}
		// the write waits for Dana while the run goes on with the browser's follow-up (DESIGN-COMPUTE §34.6)
		waitUserBot5Stall(ctx, t, followStall, "the browser's queued follow-up")
		// The live viewer sees normal run events while the private approval
		// comes from an independently bound signed record.
		for _, record := range []*sidecar.SidecarRecord{phoneRecord, pageRecord} {
			if err := record.Reader().Sync(ctx, vaultId); err != nil {
				t.Fatalf("read the pending signed approval on an independent device: %v", err)
			}
		}
		approveUserBot5Change(ctx, t, phone.app, page.app, phoneRecord, pageRecord, writer, gate,
			agent, approvalId, repo.RepoId(), seed.PathVersion)
		awaitUserBot5DesktopEvent(ctx, t, daemon, witness, "the approved write's result", func(event *sidecar.HarnessEvent) bool {
			var steering []string
			return event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &steering) &&
				slices.ContainsFunc(steering, func(text string) bool {
					return strings.Contains(text, userBot5ToolResult) && strings.Contains(text, `"status":"written"`)
				})
		})
		rehearsal = readUserBot5File(ctx, t, repo)
		if rehearsal.info.Version != seed.PathVersion+1 || rehearsal.body != userBot5After ||
			rehearsal.info.SignerSidecarId != core.Identity().SidecarId {
			t.Fatal("the approved effect was not one signed desktop write")
		}
		schedule.at(ctx, t, world, "after the approved write", phoneReads)

		// The phone's link returns, and its view dials again by itself and reads on from the last event it had shown.
		link.restore(phoneView.id)
		phoneView.awaitState(ctx, t, sidecar.HarnessAttachAttached)
		resumedAt := userBot5LastShown(t, readUserBot5DesktopEvents(ctx, t, daemon, witness))
		if resumedAt <= droppedAt || !agent.Running() {
			t.Fatal("the desktop's run did not go on while the phone was away")
		}
		phoneView.through(ctx, t, resumedAt)

		// The desktop sleeps mid-run and wakes: neither device lost the run.
		link.cut(phoneView.id, pageView.id)
		for _, device := range []*userBot5Device{phoneView, pageView} {
			device.awaitState(ctx, t, sidecar.HarnessAttachReconnecting)
			if err := device.view.Steer(agentId, "Is anyone there?"); err == nil {
				t.Fatal("a sleeping desktop took an instruction")
			}
		}
		// Dana closes the phone's view meanwhile, and attaches again once the desktop is awake.
		phoneView.view.Unmanage(phoneView.harness)
		phoneView.awaitState(ctx, t, sidecar.HarnessAttachDetached)
		link.restore(phoneView.id, pageView.id)
		phoneView.attach(ctx, t, runId, agentId)
		// the browser's management view dials again by itself
		pageView.awaitState(ctx, t, sidecar.HarnessAttachAttached)
		if !agent.Running() {
			t.Fatal("the desktop's sleep ended its run")
		}
		phoneView.view.Abort(agentId)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		total := readUserBot5DesktopEvents(ctx, t, daemon, witness)
		phoneRead, pageRead := phoneView.through(ctx, t, userBot5LastShown(t, total)), pageView.through(ctx, t, userBot5LastShown(t, total))
		assertUserBot5Replay(t, total.Events, phoneRead, pageRead)
		requireUserBot5Settlement(t, phoneRead, true, "")

		// The model keeps asking for a harmless read until the desktop's
		// configured turn cap stops it. Neither viewer selects its tools.
		if err := pageView.view.Prompt(agentId, userBot5Cap); err != nil {
			t.Fatalf("prompt the desktop's run from the browser: %v", err)
		}
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		final := readUserBot5DesktopEvents(ctx, t, daemon, witness)
		before := len(pageRead)
		requireUserBot5Settlement(t, pageView.through(ctx, t, userBot5LastShown(t, final))[before:], false, sidecar.HarnessStopMaxTurns)
		assertUserBot5Replay(t, final.Events, phoneView.through(ctx, t, userBot5LastShown(t, final)), pageView.through(ctx, t, userBot5LastShown(t, final)))
		assertUserBot5Model(t, model, agent)

		// Closing the views leaves the desktop's agent open.
		phoneView.view.Unmanage(phoneView.harness)
		pageView.view.Unmanage(pageView.harness)
		if err := phoneView.view.Prompt(agentId, "Too late."); err == nil {
			t.Fatal("a closed view still directs the desktop's run")
		}
		if held, ok := harness.Agent(agent.Id()); !ok || held.Run().Id() != agent.Run().Id() {
			t.Fatal("closing the views closed the desktop's agent")
		}
		const instructed = "instruction the desktop's model read"
		effects := closing.Effects()
		for _, text := range []string{userBot5Prompt, userBot5Steer, userBot5Follow, userBot5Cap} {
			effects.Did(instructed, text)
		}
		for _, text := range []string{"Is anyone there?", "Too late."} {
			effects.Refused(instructed, text)
		}
		effects.Read(instructed, func(context.Context) ([]string, error) {
			read := []string{}
			for _, call := range model.Calls() {
				last := userBot4LastModelMessage(call)
				if last.Role != sidecar.InferRoleUser {
					continue
				}
				for _, text := range []string{userBot5Prompt, userBot5Steer, userBot5Follow, userBot5Cap, "Is anyone there?", "Too late."} {
					if strings.Contains(last.Text(), text) {
						read = append(read, text)
					}
				}
			}
			return read, nil
		})
		for name, device := range map[string]*userBot5Device{"phone": phoneView, "page": pageView} {
			lines := []string{}
			for _, event := range device.through(ctx, t, userBot5LastShown(t, final)) {
				line, err := event.Json()
				if err != nil {
					t.Fatal(err)
				}
				lines = append(lines, string(line))
			}
			showUserBotOutput(closing, name, "the desktop's run", strings.Join(lines, "\n"), "Checking the note.", "Reviewing the saved note.")
		}
		saved := readUserBot5File(ctx, t, phone.app.Core().EvsClient().Repo(repo.RepoId()))
		showUserBotOutput(closing, "phone", "the saved note", saved.body, strings.TrimSpace(userBot5After))
		plantUserBotWords(closing, map[string][]string{
			"a prompt": {userBot5Prompt, userBot5Steer, userBot5Follow}, "a file's text": {strings.TrimSpace(userBot5After)}, "an answer": {"Reviewing the saved note."},
		})
		desktopId, phoneId, pageId := core.Identity().SidecarId, phone.app.Core().Identity().SidecarId, page.app.Core().Identity().SidecarId
		closing.expect(&caseNetwork{
			network: network.T3Network, client: desktop.Follower().Client(), deviceNames: map[sidecar.Id]string{desktopId: "desktop", phoneId: "phone", pageId: "page"},
			files: []*caseRepoFile{
				{repo: repo, path: userBot5Path, versions: []*caseFileWrite{
					{deviceName: "desktop", byteCount: len(userBot5Before)}, {deviceName: "desktop", byteCount: len(userBot5After)}}},
				{repo: core.EvsClient().Repo(vaultId), path: userBot5VaultPath, versions: []*caseFileWrite{{deviceName: "desktop", byteCount: len(userBot5VaultNote)}}},
			},
			statements: []string{"sidecar_admit by desktop", "sidecar_admit by phone", "repo_create by desktop", "repo_grant by desktop",
				"repo_create(agents) by desktop", "repo_create(agent) by desktop", "key_register by desktop", "key_register by phone", "key_register by page"},
		})
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// The phone signs the approval for the browser representative's new device.
func admitUserBot5Page(ctx context.Context, t testing.TB, phone, page *sdk.Sidecar, memberId sidecar.Id) {
	t.Helper()
	core := page.Core()
	identity := core.Identity()
	if identity == nil {
		t.Fatal("the browser representative did not enroll an identity")
	}
	// The SDK can report Online before its follower has verified and stored
	// the first-use genesis. The phone needs that anchor's safety number.
	var number string
	awaitPassiveVaultT3(t, ctx, "the browser representative's anchored safety number", func(context.Context) (bool, error) {
		got, err := core.SafetyNumber()
		if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
			if follower := core.ConfigFollower(); follower != nil {
				status := follower.Status()
				if status.State == sidecar.SidecarConfigFollowerRefused || status.State == sidecar.SidecarConfigFollowerClosed {
					return false, fmt.Errorf("the browser representative's config follower is %s (%s)", status.State, status.Reason)
				}
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		current := core.Identity()
		if got == "" || current == nil || current.SidecarId != identity.SidecarId || current.NetworkId != identity.NetworkId ||
			!bytes.Equal(current.IdentityPublicKey, identity.IdentityPublicKey) {
			return false, errors.New("the browser representative did not produce a safety number for its enrolled identity")
		}
		number = got
		return true, nil
	})
	id, err := phone.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: memberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	approvals := phone.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if item.Kind != sdk.SidecarApprovalKindAdmission || item.SidecarId == nil || item.SidecarId.String() != identity.SidecarId.String() ||
		item.SafetyNumber != number || core.Admitted() {
		t.Fatal("the phone did not show the pending device and its matching safety number")
	}
	s12SdkResult(ctx, t, "approve Dana's compared second device on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	if _, err := core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone-approved device did not follow Dana's signed Team: %v", err)
	}
}

// Binds an enrolled device to the same signed vault and waits through its genuine generation delivery.
func userBot5ApprovalReplica(ctx context.Context, t testing.TB, app *sdk.Sidecar, desktop *sidecart3.T3Device, vaultId sidecar.Id) *sidecar.SidecarRecord {
	t.Helper()
	core := app.Core()
	client := core.ConfigFollower().Client()
	if _, err := client.WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	evs := core.EvsClient()
	if evs == nil {
		t.Fatal("the enrolled SDK device has no verified EVS replica")
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(client, evs); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the hosted approval vault's signed generation", func(ctx context.Context) (bool, error) {
		var data bytes.Buffer
		info, err := evs.Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5VaultPath, Fresh: true}, &data)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info == nil || info.SignerSidecarId != desktop.Sidecar().Identity().SidecarId || data.String() != userBot5VaultNote {
			return false, errors.New("the SDK device did not open the desktop's signed private vault witness")
		}
		return true, nil
	})
	return record
}

// A signed device listing and signed agent card identify the live desktop.
func readUserBot5OwnDesktop(ctx context.Context, t testing.TB, app *sdk.Sidecar, desktop *sidecart3.T3Device, agentName string) {
	t.Helper()
	core := desktop.Sidecar()
	desktopId := core.Identity().SidecarId
	registered, err := core.ResolveAgentId(agentName)
	if err != nil {
		t.Fatal(err)
	}
	// First registration may have just created the member-wide agents repo.
	// Wait for the desktop's signed position before opening any card.
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	desktopConfig := desktop.Follower().Client()
	if err := desktopConfig.CatchUp(waitCtx); err != nil {
		t.Fatalf("read the desktop's configuration after registering its agent: %v", err)
	}
	pin := desktopConfig.Pin()
	state, err := app.Core().ConfigFollower().Client().WaitFor(waitCtx, pin.GetVersion())
	if err != nil || state == nil || !state.OnChain(pin) {
		t.Fatalf("the phone did not verify the desktop's signed agent registration position %d: %v", pin.GetVersion(), err)
	}
	devices := app.GetApprovals().GetDevices()
	if devices == nil {
		t.Fatal("the phone did not open its signed device listing")
	}
	found := false
	for index := range devices.Len() {
		device := devices.Get(index)
		if device.SidecarId != nil && device.SidecarId.String() == desktopId.String() && device.State == sdk.SidecarDeviceLive {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("Dana's phone did not discover the admitted desktop")
	}
	client, err := app.Core().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the desktop's signed agent card", func(ctx context.Context) (bool, error) {
		view, err := client.Card(ctx, sidecar.AgentName(agentName))
		if errors.Is(err, sidecar.ErrAgentCardAbsent) || errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if view == nil || view.Card == nil || string(view.Name) != agentName || view.WriterSidecarId != desktopId ||
			view.Card.SidecarId != desktopId || view.Card.AgentId != registered {
			return false, errors.New("the agent card belongs to a different desktop")
		}
		return true, nil
	})
}

// A local script pauses two turns so the fixture can steer, disconnect and abort them deterministically.
func scriptUserBot5Turns(t testing.TB, model *computetest.ScriptedModel, repoId sidecar.Id, version uint64) (*computetest.ScriptedStall, *computetest.ScriptedStall) {
	t.Helper()
	first, follow := computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)
	payload, err := json.Marshal(map[string]any{"repo": repoId.String(), "path": userBot5Path, "content": userBot5After, "base_version": version})
	if err != nil {
		t.Fatal(err)
	}
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{UserText: userBot5Prompt}, Text: []string{"Checking the note."}, Stall: first},
		{Match: &computetest.ScriptedMatch{UserText: userBot5Steer}, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: userBot5ToolId, Name: sidecar.HarnessToolEvsWrite, Arguments: string(payload),
		}}},
		{Match: &computetest.ScriptedMatch{ToolCallId: userBot5ToolId, ToolResultText: "This hasn't happened yet."}, Text: []string{"The note waits for Dana."}},
		{Match: &computetest.ScriptedMatch{UserText: userBot5Follow}, Text: []string{"Reviewing the saved note."}, Stall: follow},
	}
	for index := range userBot5TurnLimit {
		match := &computetest.ScriptedMatch{UserText: userBot5Cap}
		switch index {
		case 0:
		case 1:
			// the approved write's result waited out the stop, for this run's first gap between turns
			match = &computetest.ScriptedMatch{UserText: userBot5ToolResult}
		default:
			match = &computetest.ScriptedMatch{ToolCallId: fmt.Sprintf("cap-read-%d", index-1), ToolResultText: "fixture checklist"}
		}
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: fmt.Sprintf("cap-read-%d", index), Name: "read", Arguments: `{"path":"checklist.txt"}`,
		}}})
	}
	if err := model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	return first, follow
}

// Seeds one harmless local file for the desktop's ordinary read tool.
func writeUserBot5WorkspaceNote(t testing.TB, directory string) {
	t.Helper()
	workspace, err := userOneWorkspace(directory)
	if err != nil || workspace == "" {
		t.Fatalf("find the desktop's allocated agent workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "checklist.txt"), []byte("fixture checklist\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Waits for a particular scripted desktop turn to reach its pause.
func waitUserBot5Stall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, label string) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	select {
	case <-stall.Reached():
	case <-waitCtx.Done():
		t.Fatalf("%s did not reach its fixture pause: %v", label, waitCtx.Err())
	}
}

// One ordinary fresh EVS read of the fixture's shared file.
type userBot5File struct {
	info *sidecar.EvsFileInfo
	body string
}

// Reads the file from its store.
func readUserBot5File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) userBot5File {
	t.Helper()
	var data bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5Path, Fresh: true}, &data)
	if err != nil || info == nil {
		t.Fatalf("read the actual shared rehearsal file: %v", err)
	}
	return userBot5File{info: info, body: data.String()}
}

// The native daemon's Unix listener and enrolled desktop.
type userBot5Daemon struct {
	path    string
	desktop *sidecart3.T3Device
	agent   sidecar.HarnessAgent
	network string
}

// Installs the shipped Harness methods on the ordinary local daemon.
func startUserBot5Daemon(ctx context.Context, t testing.TB, desktop *sidecart3.T3Device, agent sidecar.HarnessAgent) *userBot5Daemon {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "ur-bot5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(home, "d.sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "bot5", Home: home, StateDirectory: home, Version: sidecar.Version, SocketPath: path,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(desktop.Sidecar().Identity().NetworkId, desktop.Sidecar()); err != nil {
		daemon.Close()
		t.Fatal(err)
	}
	for _, method := range daemon.HarnessMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			daemon.Close()
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-finished; err != nil {
			t.Errorf("close the desktop Harness daemon: %v", err)
		}
	})
	return &userBot5Daemon{path: path, desktop: desktop, agent: agent, network: desktop.Sidecar().Identity().NetworkId.String()}
}

// Connects with the ordinary local daemon protocol over the private Unix socket.
func (self *userBot5Daemon) dial(ctx context.Context) (*sidecar.DaemonClient, error) {
	return sidecar.DialDaemon(ctx, self.path, &sidecar.DaemonHello{
		Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()),
	})
}

// The existing daemon event window is the authoritative source for both views.
func (self *userBot5Daemon) events(ctx context.Context, client *sidecar.DaemonClient, after uint64, wait time.Duration) (*sidecar.HarnessEventsReply, error) {
	var reply sidecar.HarnessEventsReply
	err := client.Call(ctx, sidecar.HarnessDaemonMethodEvents,
		&sidecar.HarnessEventsParams{Network: self.network, Agent: self.agent.Id().String(), After: after, WaitMs: wait.Milliseconds()}, true, &reply)
	return &reply, err
}

// Approval cards and outcomes use the independent signed channel.
func userBot5ApprovalEvent(event *sidecar.HarnessEvent) bool {
	return event.Type == sidecar.HarnessEventApprovalPending || event.Type == sidecar.HarnessEventApprovalResolved
}

// Whether a link carries the desktop's event to a view: the approvals, dialogs and their answers, and attestations stay
// on the desktop.
func userBot5CarriedEvent(event *sidecar.HarnessEvent) bool {
	return !userBot5ApprovalEvent(event) && event.UiRequest() == nil && event.Type != sidecar.HarnessEventUiResponse &&
		event.Type != sidecar.HarnessEventAttestation
}

// Uses the actual local daemon view to collect the whole available event window.
func readUserBot5DesktopEvents(ctx context.Context, t testing.TB, daemon *userBot5Daemon, client *sidecar.DaemonClient) *sidecar.HarnessEventsReply {
	t.Helper()
	all := &sidecar.HarnessEventsReply{}
	for {
		next, err := daemon.events(ctx, client, all.Next, 0)
		if err != nil || next.Gap {
			t.Fatalf("read the desktop's native event window after %d: %v", all.Next, err)
		}
		if len(next.Events) == 0 {
			return all
		}
		if next.Next <= all.Next {
			t.Fatalf("desktop event window did not move past %d", all.Next)
		}
		all.Next = next.Next
		all.Events = append(all.Events, next.Events...)
	}
}

// The newest event the link carries: approvals and their dialogs stay on the desktop's own signed channel.
func userBot5LastShown(t testing.TB, native *sidecar.HarnessEventsReply) uint64 {
	t.Helper()
	for index := len(native.Events) - 1; 0 <= index; index -= 1 {
		var event sidecar.HarnessEvent
		if err := json.Unmarshal(native.Events[index], &event); err != nil {
			t.Fatal(err)
		}
		if userBot5CarriedEvent(&event) {
			return event.Seq
		}
	}
	t.Fatal("the desktop's run has no event to show")
	return 0
}

// Verifies that each device showed the desktop's own events byte for byte and in order. A work snapshot which a later
// one of its run replaced may be missing: a view coalesces them. Any other missing event fails.
func assertUserBot5Replay(t testing.TB, native []json.RawMessage, views ...[]*sidecar.HarnessEvent) {
	t.Helper()
	type carried struct {
		event     *sidecar.HarnessEvent
		canonical []byte
		replaced  bool
	}
	want := []*carried{}
	approvals := 0
	for _, raw := range native {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal(raw, event); err != nil {
			t.Fatal(err)
		}
		if userBot5ApprovalEvent(event) {
			approvals += 1
		}
		if !userBot5CarriedEvent(event) {
			continue
		}
		canonical, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		if update := event.WorkUpdate(); update != nil {
			for _, earlier := range want {
				if before := earlier.event.WorkUpdate(); before != nil && before.RunId == update.RunId {
					earlier.replaced = true
				}
			}
		}
		want = append(want, &carried{event: event, canonical: canonical})
	}
	if len(want) == 0 || approvals == 0 {
		t.Fatal("the desktop lacked either visible events or its separate approval records")
	}
	for index, events := range views {
		missing := []string{}
		n := 0
		for _, one := range want {
			if n == len(events) || events[n].Seq != one.event.Seq {
				if !one.replaced {
					missing = append(missing, fmt.Sprintf("%d %s", one.event.Seq, one.event.Type))
				}
				continue
			}
			canonical, err := events[n].Json()
			if err != nil || !bytes.Equal(canonical, one.canonical) {
				t.Fatalf("view %d differed at native sequence %d: %v\nthe view: %.1500s\nthe desktop: %.1500s", index, events[n].Seq, err, canonical, one.canonical)
			}
			n += 1
		}
		if len(missing) != 0 || n != len(events) {
			t.Fatalf("view %d showed %d of its %d events in the desktop's order of %d, and lacks %q", index, n, len(events), len(want), missing)
		}
	}
}

// Reads the desktop's own events from the start until match takes one.
func awaitUserBot5DesktopEvent(ctx context.Context, t testing.TB, daemon *userBot5Daemon, client *sidecar.DaemonClient, what string,
	match func(*sidecar.HarnessEvent) bool) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var after uint64
	for waitCtx.Err() == nil {
		batch, err := daemon.events(waitCtx, client, after, 250*time.Millisecond)
		if err != nil || batch.Gap {
			t.Fatalf("read the desktop's events for %s: %v", what, err)
		}
		after = batch.Next
		for _, raw := range batch.Events {
			var event sidecar.HarnessEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			if match(&event) {
				return
			}
		}
	}
	t.Fatalf("the run did not reach %s: %v", what, waitCtx.Err())
}

// Finds the real Harness event on the local daemon, then flushes the signed gate request.
func awaitUserBot5DesktopApproval(ctx context.Context, t testing.TB, daemon *userBot5Daemon, client *sidecar.DaemonClient,
	record *sidecar.SidecarRecord) sidecar.Id {
	t.Helper()
	var approvalId sidecar.Id
	awaitUserBot5DesktopEvent(ctx, t, daemon, client, "the approval of the shared file's write", func(event *sidecar.HarnessEvent) bool {
		if event.Type != sidecar.HarnessEventApprovalPending {
			return false
		}
		var text string
		if !event.Decode("approvalId", &text) {
			t.Fatal("the desktop reported an approval without an identifier")
		}
		id, err := sidecar.ParseId(text)
		if err != nil {
			t.Fatal(err)
		}
		approvalId = id
		return true
	})
	if err := record.Flush(ctx); err != nil {
		t.Fatalf("publish the desktop's signed approval request: %v", err)
	}
	return approvalId
}

// Both SDK replicas verify the same device-only request. The browser
// representative decides with its ordinary SDK approval path.
func approveUserBot5Change(ctx context.Context, t testing.TB, phone, page *sdk.Sidecar,
	phoneRecord, pageRecord, writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate,
	agent sidecar.HarnessAgent, approvalId, repoId sidecar.Id, baseVersion uint64) {
	t.Helper()
	phoneItem := awaitUserRecordApprovalItem(ctx, t, phone.GetApprovals(), approvalId)
	pageItem := awaitUserRecordApprovalItem(ctx, t, page.GetApprovals(), approvalId)
	if phoneItem.Kind != sdk.SidecarApprovalKindRequest || phoneItem.Uses != 1 ||
		!strings.Contains(phoneItem.Text, userBot5Path) || pageItem.Kind != phoneItem.Kind || pageItem.Channel != phoneItem.Channel ||
		pageItem.Text != phoneItem.Text || pageItem.Uses != phoneItem.Uses {
		t.Fatal("the two authorized devices did not show the same exact one-use approval")
	}
	expected := sha256.Sum256([]byte(userBot5After))
	var pending []*sidecar.StoredApprovalRequest
	for _, record := range []*sidecar.SidecarRecord{phoneRecord, pageRecord} {
		items, err := record.Approvals().Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Request == nil || item.Request.ApprovalId() != approvalId {
				continue
			}
			action := item.Request.Action.Action
			if item.Refused != nil || action.GetKind() != uint32(sidecar.SidecarActionAgentConfigWrite) ||
				!bytes.Equal(action.GetRepoId(), repoId.Bytes()) || action.GetPath() != userBot5Path ||
				action.GetBaseVersion() != baseVersion || !bytes.Equal(action.GetContentSha256(), expected[:]) ||
				!bytes.Equal(item.Request.Request.GetRunId(), agent.Run().Id().Bytes()) {
				t.Fatal("the independent SDK reader found a request for a different effect or run")
			}
			pending = append(pending, item.Request)
		}
	}
	if len(pending) != 2 || !bytes.Equal(pending[0].Bytes, pending[1].Bytes) {
		t.Fatal("the two devices read different signed approvals")
	}
	s12SdkResult(ctx, t, "sign the shared rehearsal note approval in the browser representative", func(callback sdk.SidecarResultCallback) {
		userDecideShown(page.GetApprovals(), pageItem, sdk.SidecarDecisionApprove, callback)
	})
	if err := pageRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	decision, err := writer.Approvals().Decision(ctx, approvalId)
	pageId := page.Core().Identity().SidecarId
	if err != nil || decision == nil || !decision.Binds(pending[0]) || !bytes.Equal(decision.Signed.GetSignerId(), pageId.Bytes()) ||
		decision.Decision.GetUses() != 1 || decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) {
		t.Fatalf("the native requester could not verify the browser representative's signed device decision: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// The latest native settlement confirms either the requested abort or the desktop turn cap.
func requireUserBot5Settlement(t testing.TB, events []*sidecar.HarnessEvent, wantAbort bool, wantReason string) {
	t.Helper()
	for index := len(events) - 1; index >= 0; index-- {
		event := events[index]
		if event.Type != sidecar.HarnessEventAgentSettled {
			continue
		}
		var aborted bool
		var reason string
		event.Decode("stopReason", &reason)
		if !event.Decode("aborted", &aborted) || aborted != wantAbort || (wantReason != "" && reason != wantReason) {
			t.Fatalf("the desktop settled with aborted=%t and reason %q", aborted, reason)
		}
		return
	}
	t.Fatal("the attached view missed the desktop's settlement")
}

// Verifies the actual requests sent to the desktop's script used its
// existing run, tool list, and turn limit throughout.
func assertUserBot5Model(t testing.TB, model *computetest.ScriptedModel, agent sidecar.HarnessAgent) {
	t.Helper()
	calls := model.Calls()
	if len(calls) != 4+userBot5TurnLimit || model.Remaining() != 0 {
		t.Fatalf("the desktop took %d turns, leaving %d scripted turns", len(calls), model.Remaining())
	}
	for index, call := range calls {
		request := call.Request
		if call.Turn != index || request == nil || request.RunId == nil || *request.RunId != agent.Run().Id() ||
			request.AgentId == nil || *request.AgentId != agent.Id() || len(request.Tools) != 2 {
			t.Fatalf("model turn %d changed the desktop's run or tool set", index)
		}
		names := []string{request.Tools[0].Name, request.Tools[1].Name}
		slices.Sort(names)
		if !slices.Equal(names, []string{sidecar.HarnessToolEvsWrite, "read"}) {
			t.Fatalf("model turn %d was given tools outside the desktop's list", index)
		}
	}
}

// One more of Dana's devices, whose dropped management view dials again promptly.
func openUserBot5Phone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) *userSdkPhone {
	t.Helper()
	return openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings, func(settings *sidecar.SidecarSettings) {
			settings.Ssh.RemoteHarnessProbeInterval = 200 * time.Millisecond
		})
		if err != nil {
			t.Fatal(err)
		}
		return app
	}, sdk.SidecarComponentEvs)
}

// Ben, another member of Dana's team, with one admitted device.
func addUserBot5Member(ctx context.Context, t testing.TB, world *World, team *WorldTeam, desktop *sidecart3.T3Device) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, "ben-bot5")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, desktop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	ben, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, desktop, ben); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, ben, invite, 1)
	if err != nil {
		t.Fatal(err)
	}
	return ben, devices[0]
}

// Every device reads the log through the newest registration any of them filed.
func syncUserBot5(ctx context.Context, t testing.TB, cores ...*sidecar.Sidecar) {
	t.Helper()
	version := uint64(0)
	for _, core := range cores {
		client := core.ConfigFollower().Client()
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		version = max(version, client.Pin().GetVersion())
	}
	for _, core := range cores {
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatal(err)
		}
	}
}

// The desktop refuses a stream the bridge attributes to otherId, though the device, its key and the run are those of an
// attachment that stands.
func refuseUserBot5Stream(ctx context.Context, t testing.TB, link *userBot5Link, phone *userBot5Device, otherId sidecar.Id, runId string) {
	t.Helper()
	link.attribute(phone.id, otherId)
	defer link.attribute(phone.id, phone.id)
	run, err := sidecar.ParseId(runId)
	if err != nil {
		t.Fatal(err)
	}
	if session, err := phone.core.AttachRemoteHarness(ctx, phone.harness, run); err == nil {
		session.Close()
		t.Fatal("the desktop answered a stream of a device that is not Dana's")
	}
}

// On his computer, which runs ur daemon with no app's replica, another member gets nothing of Dana's desktop the way that her
// yes opens there (owner decision 1718): ur harness ls lists nothing of hers, and by the daemon's own methods each of refs,
// her sessions, tells him nothing, takes no task and is not stopped.
func refuseUserBot5Daemon(ctx context.Context, t testing.TB, member *sidecar.Sidecar, methods []*sidecar.DaemonMethod, refs []sidecar.TeamAgentRef, when string) {
	t.Helper()
	if member.MemberReplica() != nil {
		t.Fatalf("%s another member's computer has an app's replica", when)
	}
	list, err := member.DaemonHarnessSnapshot(ctx, "", false)
	if err != nil || len(list.Harnesses) != 0 {
		t.Fatalf("%s another member's computer lists Dana's desktop: %+v, %v", when, list, err)
	}
	call := func(name string, params any) (any, error) {
		t.Helper()
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range methods {
			if method.Name == name {
				return method.Handler(ctx, &sidecar.DaemonCall{Hello: &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, PeerPid: int64(os.Getpid())},
					NetworkId: member.Identity().NetworkId, Sidecar: member, Params: encoded, Confirmed: true})
			}
		}
		t.Fatalf("the daemon has no %s", name)
		return nil, nil
	}
	for _, ref := range refs {
		answer, err := call(sidecar.DaemonMethodTeamAgentUse, &sidecar.DaemonTeamAgentParams{Ref: &ref})
		if use, ok := answer.(*sidecar.TeamAgentUse); err != nil || !ok || use.Work != sidecar.TeamAgentOver || use.CanSend || use.CanStop || use.Answer != nil {
			t.Fatalf("%s another member's computer reads Dana's session %s as %+v, %v", when, ref, answer, err)
		}
		if _, err := call(sidecar.DaemonMethodTeamAgentTask, &sidecar.DaemonTeamAgentTaskParams{Ref: ref, TaskId: sidecar.NewId(), Text: "Write a note."}); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("%s another member's computer gave Dana's session %s a task: %v", when, ref, err)
		}
		if _, err := call(sidecar.DaemonMethodTeamAgentStop, &sidecar.DaemonTeamAgentParams{Ref: &ref}); !errors.Is(err, sidecar.ErrTeamAgentGone) {
			t.Fatalf("%s another member's computer stopped Dana's session %s: %v", when, ref, err)
		}
	}
}

// The desktop answers nothing of another member's app: its harness is in none of the member's lists, and the member neither
// manages it nor attaches to its run, by their exact ids. A device with no replica of an app is refused both before it
// asks anybody, so what Dana allows is proven with one alone.
func refuseUserBot5Member(ctx context.Context, t testing.TB, member *sidecar.Sidecar, harness string, runId sidecar.Id, when string) {
	t.Helper()
	if member.MemberReplica() == nil {
		t.Fatalf("%s another member's device has no app's replica, so its refusals prove nothing", when)
	}
	list, err := member.DaemonHarnessSnapshot(ctx, "", false)
	if err != nil || len(list.Harnesses) != 0 {
		t.Fatalf("%s another member's device lists Dana's desktop: %+v, %v", when, list, err)
	}
	if view, err := member.OpenHarnessManagement(ctx, harness); err == nil {
		view.Close()
		t.Fatalf("%s another member's device manages Dana's desktop", when)
	}
	if session, err := member.AttachRemoteHarness(ctx, harness, runId); err == nil {
		session.Close()
		t.Fatalf("%s another member's device attaches to the run on Dana's desktop", when)
	}
}

// Ben runs ur at his terminal and says yes where it asks him. What he reads there comes back.
func typeUserBot5Ur(ctx context.Context, t testing.TB, ur *userGatewayCli, args ...string) (string, error) {
	t.Helper()
	command := ur.command(ctx, ur.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	shown, buffer, answered := &strings.Builder{}, make([]byte, 4096), false
	for {
		n, err := terminal.Read(buffer)
		shown.Write(buffer[:n])
		if err != nil {
			break // the terminal ends with ur
		}
		if !answered && strings.HasSuffix(shown.String(), "[y/N] ") {
			answered = true
			if _, err := io.WriteString(terminal, "y\n"); err != nil {
				t.Fatal(err)
			}
		}
	}
	return strings.ReplaceAll(shown.String(), "\r\n", "\n"), command.Wait()
}

// Dana shows one of her desktop's sessions to her team. device learns of it from the Team's directory, and of no other
// session of hers.
func awaitUserBot5Shown(ctx context.Context, t testing.TB, device *sidecar.Sidecar, directory *sidecar.DirectoryClient, ref sidecar.TeamAgentRef) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the session that Dana shows", func(ctx context.Context) (bool, error) {
		if err := directory.Sync(ctx); err != nil {
			return false, err
		}
		team, err := device.TeamAgents(ctx)
		if err != nil || len(team.Agents) == 0 {
			return false, err
		}
		if len(team.Agents) != 1 || team.Agents[0].TeamAgentRef != ref || team.Agents[0].Name != userBot5AgentName || team.Agents[0].Given != nil {
			return false, fmt.Errorf("the team's sessions read %+v", team.Agents)
		}
		return true, nil
	})
}

// Dana's phone reads Ben's signed request from the Team's record, the one request of his that waits, shows whose device
// asks for which session, and approves it.
func approveUserBot5Session(ctx context.Context, t testing.TB, phone *sdk.Sidecar, record *sidecar.SidecarRecord,
	approvalId, teamRecordId, requesterId sidecar.Id, ref sidecar.TeamAgentRef) (*sidecar.StoredApprovalRequest, string) {
	t.Helper()
	var request *sidecar.StoredApprovalRequest
	awaitPassiveVaultT3(t, ctx, "Ben's request, and no other of his, on Dana's phone", func(ctx context.Context) (bool, error) {
		items, err := record.Approvals().Pending(ctx)
		if err != nil {
			return false, err
		}
		request = nil
		// one that he took back waits until the phone has read that he did
		othersCount := 0
		for _, item := range items {
			if item.Refused != nil {
				return false, fmt.Errorf("a request of %s's was refused: %w", item.WriterSidecarId, item.Refused)
			}
			if item.Request.ApprovalId() != approvalId {
				if item.WriterSidecarId == requesterId {
					othersCount += 1
				}
				continue
			}
			if item.LogId != teamRecordId || item.WriterSidecarId != requesterId {
				return false, fmt.Errorf("the request stands in %s, by %s", item.LogId, item.WriterSidecarId)
			}
			if request != nil {
				return false, fmt.Errorf("the request %s waits twice", approvalId)
			}
			request = item.Request
		}
		return request != nil && othersCount == 0, nil
	})
	shown := awaitUserRecordApprovalItem(ctx, t, phone.GetApprovals(), approvalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Uses != 1 || shown.Agent == nil || shown.Agent.AgentName != userBot5AgentName ||
		shown.Agent.LevelId != string(sidecar.TeamAgentLevelLook) || !strings.Contains(shown.Text, "to see whether agent "+ref.AgentId.String()) ||
		!strings.Contains(shown.Text, "They see nothing of what it works on.") {
		t.Fatalf("Dana's phone did not show what Ben asks for: %+v, session %+v", shown, shown.Agent)
	}
	s12SdkResult(ctx, t, "let Ben see whether the session works", func(callback sdk.SidecarResultCallback) {
		userDecideShown(phone.GetApprovals(), shown, sdk.SidecarDecisionApprove, callback)
	})
	if err := record.Flush(ctx); err != nil {
		t.Fatalf("publish Dana's decision: %v", err)
	}
	return request, shown.Text
}

// In a Team another member tries. The Team's document leaves Dana's own devices to one another until it turns that off
// (DESIGN-COMPUTE 7.10, QD-2006): her desktop answers her phone, and Ben's laptop never. Once a rule lets members ask, nobody
// asks for all of her desktop: ur harness request says so and files nothing. Ben asks with ur agents ask for the one
// session that Dana shows her team, which opens nothing until Dana, whose desktop it is, approves it on her phone. Then
// Ben sees that session's id and state, of her other session nothing, and may launch nothing, give no task and attach to
// nothing (QD-2083), until Dana takes it back.
func TestE2eUserBot5OtherMember(t *testing.T) {
	run := newUserVariantRun(t, "BOT-5", "node")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-5", nil)
	executable := buildUserGatewayUr(t)
	closing.leaveOut("two members' devices write the Team's log, each statement of which the case waits for on every device (syncUserBot5)", sidecartest.CaseCheckRecord)
	closing.leaveOut("no agent of the case is prompted and no file of it is metered", sidecartest.CaseCheckMoney)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-bot5-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		desktop := team.Owner.Devices()[0]
		core := desktop.Sidecar()
		phone := openUserBot5Phone(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "))
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		if _, err := createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
			t.Fatal(err)
		}
		member, laptop := addUserBot5Member(ctx, t, world, team, desktop)
		ben := laptop.Sidecar()

		// a request to another member waits in the Team's record: Dana's devices take it in and answer there, and Ben
		// reads the answer
		teamRecordId := team.RecordId()
		for _, grant := range []struct {
			memberId sidecar.Id
			role     protocol.RepoGrantRole
		}{
			{memberId: team.Owner.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER},
			{memberId: member.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_READER},
		} {
			if _, err := team.Grant(ctx, desktop, teamRecordId, grant.memberId, grant.role); err != nil {
				t.Fatalf("grant the Team's record as %s: %v", grant.role, err)
			}
		}
		makeUserDayTeamVault(ctx, t, laptop, member.MemberId)
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		recordKey, err := worldKeysAwaitGeneration(ctx, desktop, teamRecordId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, teamRecordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		userBot4AwaitVaultGeneration(ctx, t, phone.app.Core(), phone.app.Core().Identity().SidecarId, teamRecordId, recordKey)
		desktopRecord, _ := userDayTeamRecord(ctx, t, desktop)
		phoneRecord := prepareUserBotFileRecord(ctx, t, phone.app.Core())
		benRecord, benDirectory := userDayTeamRecord(ctx, t, laptop)

		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: userBot5AgentName, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		runId := agent.Run().Id()
		unshown, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: userBot5UnshownName, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		defer unshown.Close()

		registerUserBot5DaemonKey(ctx, t, core)
		link := newUserBot5Link(ctx, t, core)
		phoneView := newUserBot5Device(ctx, t, phone.app, link.desktopId)
		registerUserBot5DaemonKey(ctx, t, ben)
		for _, device := range []*sidecar.Sidecar{phone.app.Core(), ben} {
			device.UseDeviceSshDialForTest(t, link.dial(device.Identity().SidecarId))
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)

		// the Team's document stands from its first device on, and leaves Dana's own devices to one another (QD-2006)
		acl, err := core.ConfigFollower().Client().State().Acl()
		if err != nil || !acl.HasDocument() {
			t.Fatalf("the Team has no document of its own: %v", err)
		}
		hosted := func() []sidecar.DaemonNetwork {
			return []sidecar.DaemonNetwork{{NetworkId: ben.Identity().NetworkId, Sidecar: ben}}
		}
		methods := append(userCacheRunHarnessMethods(ben), sidecar.DaemonTeamAgentsMethods(hosted)...)
		ref := sidecar.TeamAgentRef{DeviceId: link.desktopId, AgentId: agent.Id()}
		refs := []sidecar.TeamAgentRef{ref, {DeviceId: link.desktopId, AgentId: unshown.Id()}}
		refuseUserBot5Daemon(ctx, t, ben, methods, refs, "under the Team's first document")
		session, err := phoneView.core.AttachRemoteHarness(ctx, phoneView.harness, runId)
		if err != nil {
			t.Fatalf("a Team's document that says nothing of attaching took Dana's phone from her desktop: %v", err)
		}
		session.Close()

		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		defer sidecar.NewAclGrantFiler(ben, laptop.Follower().AclEngine()).Register()()

		// the Team lets a member ask the owner of a device, and no longer lets Dana's own devices in unasked
		policy := userBot4Json(t, map[string]any{"requests": []map[string]any{{
			"src": []string{"autogroup:member"}, "dst": []string{"sidecar:" + link.desktopId.String()}, "allow": []string{"ssh"},
			"approver": []string{"autogroup:dst-owner"}, "evidence": []string{"device"}, "maxExpiry": "1h",
		}}, "compute": map[string]any{"harness": map[string]any{"own_devices": false}}})
		if _, err := team.SaveAclPolicy(ctx, desktop, policy); err != nil {
			t.Fatalf("save the Team's rule for managing a device's agents: %v", err)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		refuseUserBot5Daemon(ctx, t, ben, methods, refs, "before Ben asks")
		if session, err := phoneView.core.AttachRemoteHarness(ctx, phoneView.harness, runId); err == nil {
			session.Close()
			t.Fatal("Dana's phone attached to her desktop under a policy that turns it off")
		}
		// nobody asks for all of a person's device, at the terminal or in the app, and nothing is filed for it
		ur := newUserModelPolicyCli(t, ctx, executable, ben, methods...)
		whole := []string{"harness", "request", "--device=" + link.desktopId.String()}
		if output, err := runUserCliWithoutTty(ur.command(ctx, ur.executable, whole...)); err == nil {
			t.Fatalf("a script asked for Ben: %s", output)
		}
		if said, err := typeUserBot5Ur(ctx, t, ur, append(whole, "--for=30m")...); err == nil || strings.Contains(said, "[y/N]") ||
			!strings.Contains(said, "nothing was asked") || !strings.Contains(said, "you ask for one session at a time") {
			t.Fatalf("Ben asked for all of Dana's desktop: %v\n%s", err, said)
		}
		app, err := net6SdkApp(t, ctx, ben, userCacheRunHarnessMethods(ben)).NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		for _, untilMillis := range []int64{0, time.Now().Add(30 * time.Minute).UnixMilli()} {
			answer, err := app.RequestManagement(link.desktopId.String(), untilMillis)
			stands := &sidecar.HarnessManagementRequest{}
			if err != nil || json.Unmarshal([]byte(answer), stands) != nil || *stands != (sidecar.HarnessManagementRequest{
				Device: link.desktopId.String(), State: sidecar.HarnessManagementBySession}) {
				t.Fatalf("Ben's app asks for all of Dana's desktop: %s, %v", answer, err)
			}
		}

		// Dana shows her team one of her two sessions, which gives nobody anything
		if list, err := typeUserBot5Ur(ctx, t, ur, "agents", "team"); err != nil || !strings.Contains(list, "nobody shares a session yet") {
			t.Fatalf("Ben's terminal shows sessions that Dana did not: %v\n%s", err, list)
		}
		if err := core.ShowTeamAgent(ctx, &sidecar.TeamAgentShowArgs{AgentId: agent.Id(), Shown: true, Confirmed: true}); err != nil {
			t.Fatalf("show the team one of Dana's sessions: %v", err)
		}
		if err := desktopRecord.Flush(ctx); err != nil {
			t.Fatalf("publish the session that Dana shows: %v", err)
		}
		phoneDirectory, _ := openUserTeam6Phone(ctx, t, phone.app)
		awaitUserBot5Shown(ctx, t, phone.app.Core(), phoneDirectory, ref)
		awaitUserBot5Shown(ctx, t, ben, benDirectory, ref)
		refuseUserBot5Daemon(ctx, t, ben, methods, refs, "once Dana shows a session")

		// Ben asks from his own terminal, and only there
		if output, err := runUserCliWithoutTty(ur.command(ctx, ur.executable, "agents", "ask", ref.String())); err == nil {
			t.Fatalf("a script asked for Ben: %s", output)
		}
		if said, err := typeUserBot5Ur(ctx, t, ur, "agents", "use", ref.String()); err == nil || !strings.Contains(said, "you have no access to "+userBot5AgentName) {
			t.Fatalf("Ben uses a session that he was not given: %v\n%s", err, said)
		}
		ask := func(duration string) sidecar.Id {
			t.Helper()
			said, err := typeUserBot5Ur(ctx, t, ur, "agents", "ask", ref.String(), "--for="+duration)
			asked := regexp.MustCompile(`asked: request ([0-9a-f-]+)\. .+ decides on it`).FindStringSubmatch(said)
			if err != nil || asked == nil || !strings.Contains(said, "You could see whether it's working, until ") {
				t.Fatalf("Ben's request did not wait for Dana: %v\n%s", err, said)
			}
			approvalId, err := sidecar.ParseId(asked[1])
			if err != nil {
				t.Fatal(err)
			}
			if err := benRecord.Flush(ctx); err != nil {
				t.Fatalf("send Ben's request: %v", err)
			}
			return approvalId
		}
		take := func() {
			t.Helper()
			if err := desktopRecord.Ingester().Ingest(ctx, teamRecordId); err != nil {
				t.Fatalf("take Ben's request into the Team's record: %v", err)
			}
			if err := desktopRecord.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			refuseUserBot5Daemon(ctx, t, ben, methods, refs, "before Dana answers")
			if said, err := typeUserBot5Ur(ctx, t, ur, "agents", "team"); err != nil ||
				!strings.Contains(said, "you asked to see whether it's working: waiting for an answer until ") || strings.Contains(said, "you may ") {
				t.Fatalf("Ben's terminal shows his request as: %v\n%s", err, said)
			}
		}
		first := ask("20m")
		take()
		// asked again, the request that waited is taken back for the new one: Dana is asked one thing. A chaos run loses
		// evs's answer to it in the Team's record, where she must find it once
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, teamRecordId))
		approvalId := ask("30m")
		disturbed()
		if approvalId == first {
			t.Fatal("Ben's second request has the first one's id")
		}
		take()
		request, card := approveUserBot5Session(ctx, t, phone.app, phoneRecord, approvalId, teamRecordId, ben.Identity().SidecarId, ref)
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		// Ben's device files the grant that Dana's yes allows once it has read it, and no other
		grantId := sidecar.AclGrantId(approvalId, request.Action.PayloadSha256())
		var given *sidecar.TeamAgentGiven
		awaitPassiveVaultT3(t, ctx, "what Dana gave Ben", func(ctx context.Context) (bool, error) {
			if err := ben.ConfigFollower().Client().CatchUp(ctx); err != nil {
				return false, err
			}
			team, err := ben.TeamAgents(ctx)
			if err != nil {
				return false, err
			}
			if len(team.Agents) != 1 || team.Agents[0].TeamAgentRef != ref {
				return false, fmt.Errorf("the team's sessions read %+v", team.Agents)
			}
			given = team.Agents[0].Given
			return given != nil, nil
		})
		if given.GrantKey != hex.EncodeToString(grantId[:]) || given.Level != sidecar.TeamAgentLevelLook || given.LimitNanoUsd != 0 ||
			given.UntilMillis != request.Action.Action.GetExpiresMillis() {
			t.Fatalf("Ben was given %+v by Dana's yes to %s", given, approvalId)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)

		// Ben sees whether that session works, and nothing more: at his terminal, on a computer that runs ur daemon alone,
		// which asks for no unlock (owner decision 1718)
		if said, err := typeUserBot5Ur(ctx, t, ur, "agents", "team"); err != nil || !strings.Contains(said, userBot5AgentName) ||
			!strings.Contains(said, ref.String()) || !strings.Contains(said, "you may see whether it's working, until ") ||
			!strings.Contains(said, "; it waits for a task") || strings.Contains(said, userBot5UnshownName) || strings.Contains(said, unshown.Id().String()) {
			t.Fatalf("Ben's terminal shows Dana's approval as: %v\n%s", err, said)
		}
		if said, err := typeUserBot5Ur(ctx, t, ur, "agents", "use", ref.String(), "Write a note."); err == nil || strings.Contains(said, "[y/N]") ||
			!strings.Contains(said, "you can only see whether it's working") {
			t.Fatalf("Ben gave a session a task that he may only look at: %v\n%s", err, said)
		}
		refuseUserBot5Daemon(ctx, t, ben, methods, refs[1:], "with Dana's approval for the other session")

		// from here on Ben's computer holds what an app with its own core does. Not earlier: his terminal's way must not need it
		leaveApp := ben.UseMemberReplicaForTest(t)
		view, err := ben.OpenHarnessManagement(ctx, phoneView.harness)
		if err != nil {
			t.Fatalf("look at Dana's session with her approval: %v", err)
		}
		defer view.Close()
		agents, err := view.Agents(ctx)
		if err != nil || len(agents) != 1 || agents[0] != (sidecar.HarnessManageAgent{Id: agent.Id(), Status: agents[0].Status}) {
			t.Fatalf("Ben sees more than the id and state of the session that Dana gave him: %+v, %v", agents, err)
		}
		// nor does the link that her yes opened carry a task or a stop, for this session or for the one he knows nothing of
		for _, id := range []sidecar.Id{agent.Id(), unshown.Id()} {
			for operation, text := range map[string]string{
				sidecar.HarnessRpcPrompt: "Write a note.", sidecar.HarnessRpcSteer: "Write a note.", sidecar.HarnessRpcAbort: "",
			} {
				if err := view.Command(ctx, id, operation, text); err == nil {
					t.Fatalf("a %s of Ben's reached session %s on Dana's desktop", operation, id)
				}
			}
		}
		if calls := model.Calls(); len(calls) != 0 {
			t.Fatalf("Dana's model was sent %d calls for Ben", len(calls))
		}
		if id, err := view.Launch(ctx, &sidecar.HarnessAgentSpec{Name: "ben-visitor", Model: computetest.ScriptedModelDefaultName}); err == nil {
			t.Fatalf("Ben launched %s on Dana's desktop", id)
		}
		if session, err := ben.AttachRemoteHarness(ctx, phoneView.harness, runId); err == nil {
			session.Close()
			t.Fatal("Dana's approval let Ben attach to the run")
		}
		if list, err := ben.DaemonHarnessSnapshot(ctx, "", false); err != nil || len(list.Harnesses) != 0 {
			t.Fatalf("Dana's approval listed her devices to Ben: %+v, %v", list, err)
		}

		if agents, err := view.Agents(ctx); err != nil || len(agents) != 1 {
			t.Fatalf("what was refused ended the view that Dana's approval opened: %+v, %v", agents, err)
		}

		// Dana takes it back: the open view ends too
		if err := core.EndTeamAgentAccess(ctx, &sidecar.TeamAgentEndArgs{GrantKey: given.GrantKey, Confirmed: true}); err != nil {
			t.Fatalf("take back what Ben was given: %v", err)
		}
		syncUserBot5(ctx, t, core, phone.app.Core(), ben)
		if agents, err := view.Agents(ctx); err == nil {
			t.Fatalf("the view Ben had open still answers: %+v", agents)
		}
		view.Close()
		// the Team's rule lets Ben ask, as it did before Dana's yes, and nothing else tells his app from the one that got in
		refuseUserBot5Member(ctx, t, ben, phoneView.harness, runId, "after Dana took it back")
		leaveApp()
		refuseUserBot5Daemon(ctx, t, ben, methods, refs, "after Dana took it back")
		if said, err := typeUserBot5Ur(ctx, t, ur, "agents", "use", ref.String()); err == nil || !strings.Contains(said, "you have no access to "+userBot5AgentName) {
			t.Fatalf("Ben's terminal shows what Dana took back as: %v\n%s", err, said)
		}
		const opened = "run opened on the desktop"
		closing.Effects().Did(opened, userBot5AgentName)
		closing.Effects().Did(opened, userBot5UnshownName)
		closing.Effects().Refused(opened, "ben-visitor")
		closing.Effects().Read(opened, func(context.Context) ([]string, error) {
			names := []string{}
			for _, agent := range harness.Agents() {
				names = append(names, agent.Name())
			}
			return names, nil
		})
		plantUserBotWords(closing, map[string][]string{"an agent's name": {userBot5AgentName, userBot5UnshownName}})
		showUserBotAgents(closing, "desktop", "Dana's own agents", []string{agent.Name(), unshown.Name()}, userBot5AgentName, userBot5UnshownName)
		showUserBotOutput(closing, "phone", "what Ben asks for", card, "to see whether agent "+agent.Id().String(), "They see nothing of what it works on.", strings.ReplaceAll(link.desktopId.String(), "-", ""))
		closing.finish(ctx, t)
		run.Complete()
	})
}
