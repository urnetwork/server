//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-3's hosted companion: the native Harness's signed agent activity
// reaches Dana's phone as it was written.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A running turn and its settlement produce signed activity on a different
// device. The child has its own row while the original entry agent stays idle. With chaos evs takes one of the four statuses
// and its answer is lost.
func TestE2eUserProg3HostedAgentStatus(t *testing.T) {
	run := newUserVariantRun(t, "PROG-3", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "PROG-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const entryPrompt = "Inspect the synthetic repository inventory."
		const childPrompt = "Review the synthetic migration output."
		entryStall, childStall := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
		entryTurn := userProgramTurn(entryPrompt, "The inventory is ready for review.")
		const childAnswer = "The migration output matches the inventory."
		childTurn := userProgramTurn(childPrompt, childAnswer)
		// the Harness's own note of the child's time follows what it was asked
		childTurn.Match = &computetest.ScriptedMatch{AfterUserText: childPrompt}
		entryTurn.Stall, childTurn.Stall = entryStall, childStall
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{
			// the child's answer reaches the entry agent as a message, which it takes up in a turn of its own
			Turns: []*computetest.ScriptedTurn{entryTurn, childTurn, {
				Match: &computetest.ScriptedMatch{AfterUserText: "Child answer\n"}, Text: []string{"The review agrees with the inventory."}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana-program-status", 1, func(_ string, settings *sidecar.SidecarSettings) {
			skill := *settings.Skill
			skill.StatusMinInterval = time.Second
			settings.Skill = &skill
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)

		laptopAgents := userBotAgentsClient(t, laptop)
		registration, err := laptopAgents.RegisterMe(ctx, nil)
		if err != nil || registration == nil {
			t.Fatalf("prepare Dana's private agents repo: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, registration.AgentsRepoId, vaultId)
		writer := userProgramWriter(ctx, t, laptop)
		if _, err := laptop.Sidecar().AgentStatus(); err != nil {
			t.Fatalf("open the laptop's native status publisher: %v", err)
		}
		harness := userProgramHarness(t, laptop.Sidecar(), model)
		modelName := computetest.ScriptedModelDefaultName
		entry, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: "migration-entry", Model: modelName, Tools: []string{"read"},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer entry.Close()
		defer entryStall.Release()
		verifiedConfig := phone.app.Core().ConfigFollower().Client()
		if _, err := verifiedConfig.WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("the phone did not verify the signed agents repo registration: %v", err)
		}
		phoneEvs := phone.app.Core().EvsClient()
		phoneAgents, err := phone.app.Core().AgentsClient()
		if phoneEvs == nil || err != nil {
			t.Fatalf("open the phone's independent status and EVS readers: %v", err)
		}
		phoneRepo := phoneEvs.Repo(registration.AgentsRepoId)
		laptopRepo := laptop.Sidecar().EvsClient().Repo(registration.AgentsRepoId)
		changes := make(chan sidecar.EvsRepoChange, 16)
		lease, err := phoneRepo.Subscribe(ctx, &sidecar.EvsSubscribeArgs{
			Paths: []string{"status"},
			Changes: func(change *sidecar.EvsRepoChange) {
				select {
				case changes <- *change:
				default:
				}
			},
		})
		if err != nil || lease == nil {
			t.Fatalf("subscribe the phone to its verified status repo: %v", err)
		}
		defer lease.Close()

		laptopIdentity := laptop.Sidecar().Identity()
		checkStatus := func(agent sidecar.HarnessAgent, state sidecar.AgentState, activity, parent string, previousVersion uint64) uint64 {
			t.Helper()
			name := sidecar.AgentName(agent.Name())
			runId := agent.Run().Id()
			path := "status/" + agent.Name() + ".json"
			var published *sidecar.AgentStatusRead
			defer func() {
				if t.Failed() && published != nil {
					t.Logf("latest verified status for %s was version %d %s (%q)",
						agent.Name(), published.Version, published.State, published.Status.Activity)
				}
			}()
			awaitPassiveVaultT3(t, ctx, agent.Name()+"'s published "+string(state), func(ctx context.Context) (bool, error) {
				read, err := laptopAgents.Status(ctx, name)
				if err != nil || read == nil || read.Status == nil {
					return false, err
				}
				published = read
				return read.State == state && read.Version > previousVersion, nil
			})
			if published.Status.RunId != runId || published.Status.Activity != activity ||
				published.WriterSidecarId != laptopIdentity.SidecarId {
				t.Fatalf("the native Harness published a different %s status", state)
			}
			written, signed, err := userProgramRead(ctx, laptopRepo, path)
			if err != nil || signed == nil || signed.Version != published.Version || signed.RefId == (sidecar.Id{}) ||
				signed.PushId == (sidecar.Id{}) || signed.SignerSidecarId != laptopIdentity.SidecarId {
				t.Fatalf("verify the laptop's signed status file for %s: %v", state, err)
			}
			wait, stop := context.WithTimeout(ctx, 25*time.Second)
			defer stop()
			for found := false; !found; {
				select {
				case change := <-changes:
					found = !change.Gap && change.RepoId == registration.AgentsRepoId && change.RefId == signed.RefId &&
						change.Version == signed.CommitVersion && change.PushId == signed.PushId &&
						change.SignerSidecarId == signed.SignerSidecarId
				case <-wait.Done():
					t.Fatalf("the phone did not observe the signed %s status push: %v", state, wait.Err())
				}
			}
			body, observed, err := userProgramRead(ctx, phoneRepo, path)
			if err != nil || observed == nil || observed.RefId != signed.RefId || observed.Path != path ||
				observed.Version != signed.Version || observed.CommitVersion != signed.CommitVersion ||
				observed.PushId != signed.PushId || observed.SignerSidecarId != laptopIdentity.SidecarId ||
				observed.ClientId != laptopIdentity.ClientId || observed.GitOid != signed.GitOid || !bytes.Equal(written, body) {
				t.Fatalf("the phone did not independently read the same signed %s status bytes: %v", state, err)
			}
			read, err := phoneAgents.Status(ctx, name)
			if err != nil || read == nil || read.Status == nil || read.State != state || read.Version != signed.Version ||
				read.Status.RunId != runId || read.Status.Activity != activity || !read.Trusted ||
				read.WriterSidecarId != laptopIdentity.SidecarId {
				t.Fatalf("the phone's verified agent status did not describe the native %s event: %v", state, err)
			}
			checkUserProg3SdkStatus(t, phone.app.Agents(), agent, state, activity, parent)
			return signed.Version
		}

		entryEvents := make(chan *sidecar.HarnessEvent, 32)
		defer entry.Subscribe(func(event *sidecar.HarnessEvent) {
			if event.Type == sidecar.HarnessEventTurnStart || event.Type == sidecar.HarnessEventAgentSettled {
				select {
				case entryEvents <- event:
				default:
				}
			}
		})()
		loses := func(point uint64) (over func()) {
			t.Helper()
			return run.Disturb(t, world, point, 4, userLostPush(1, registration.AgentsRepoId))
		}
		over := loses(0)
		if err := entry.Prompt(ctx, entryPrompt, nil); err != nil {
			t.Fatal(err)
		}
		awaitUserDirectEvent(t, ctx, entryEvents, sidecar.HarnessEventTurnStart)
		select {
		case <-entryStall.Reached():
		case <-ctx.Done():
			t.Fatalf("the entry agent did not reach its scripted engine barrier: %v", ctx.Err())
		}
		entryWorking := checkStatus(entry, sidecar.AgentStateWorking, "working on a turn", "", 0)
		over()
		over = loses(1)
		entryStall.Release()
		settled := awaitUserDirectEvent(t, ctx, entryEvents, sidecar.HarnessEventAgentSettled)
		var aborted bool
		var stopReason string
		if !settled.Decode("aborted", &aborted) || aborted ||
			!settled.Decode("stopReason", &stopReason) || stopReason != sidecar.HarnessStopEnded {
			t.Fatal("the entry agent did not settle normally")
		}
		userProgramIdle(ctx, t, entry)
		checkStatus(entry, sidecar.AgentStateIdle, "idle", "", entryWorking)
		over()
		t.Log("the SDK phone opened the exact signed working and idle statuses emitted by the native entry agent")

		// an independent reviewer checks a child's answer before it goes to the agent that launched it
		prog1Reviews(t, model, 1)
		over = loses(2)
		child, err := harness.Launch(ctx, entry.Id(), &sidecar.HarnessLaunchSpec{
			Name: "migration-reviewer", Model: modelName, Instructions: childPrompt, Tools: []string{"read"},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer child.Close()
		defer childStall.Release()
		if child.Id() == entry.Id() || child.Run().Id() == entry.Run().Id() {
			t.Fatal("the review child did not receive its own agent and run")
		}
		select {
		case <-childStall.Reached():
		case <-ctx.Done():
			t.Fatalf("the review child did not reach its scripted engine barrier: %v\n%s", ctx.Err(), dueModelTrail(model))
		}
		childWorking := checkStatus(child, sidecar.AgentStateWorking, "working on a turn", entry.Name(), 0)
		over()
		over = loses(3)
		checkUserProg3SdkStatus(t, phone.app.Agents(), entry, sidecar.AgentStateIdle, "idle", "")
		childStall.Release()
		userProgramIdle(ctx, t, child)
		checkStatus(child, sidecar.AgentStateIdle, "idle", entry.Name(), childWorking)
		over()
		awaitUserDirectEvent(t, ctx, entryEvents, sidecar.HarnessEventAgentSettled)
		if model.Remaining() != 0 || len(model.Calls()) != 4 {
			t.Fatalf("the entry agent, its review child, that one's reviewer and the entry agent told of the answer did not make one call each:\n%s", dueModelTrail(model))
		}
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		_, entryLog := userProgramPi(ctx, t, writer, entry.Run().Id())
		_, childLog := userProgramPi(ctx, t, writer, child.Run().Id())
		userProgramRequireLink(t, entryLog, "child", child)
		userProgramRequireLink(t, childLog, "parent", entry)
		t.Log("the phone kept the review child's activity on its own signed row and the record retained both run links")

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "Dana's prompt", entryPrompt)
		closing.Plant(capture, "the child's prompt", childPrompt)
		closing.Plant(capture, "the child's answer", childAnswer)
		closing.Screens().Showed("laptop", "the runs", string(userProgramJson(t, entryLog))+string(userProgramJson(t, childLog)))
		closing.Screens().Says("laptop", "the runs", entryPrompt, childPrompt, childAnswer)
		listed, err := phone.app.Agents().List()
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed("phone", "agents", listed)
		closing.Screens().Says("phone", "agents", entry.Name(), child.Name(), string(sidecar.AgentStateIdle))
		for _, agent := range []sidecar.HarnessAgent{entry, child} {
			runId := agent.Run().Id()
			closing.Effects().Did("agent", agent.Name()+" in "+hex.EncodeToString(runId[:]))
		}
		closing.Effects().Read("agent", func(context.Context) ([]string, error) {
			agents := []string{}
			for _, row := range readUserBotAgentsJson[sidecar.AgentList](t, phone.app.Agents().List).Agents {
				if row.Run != "" {
					agents = append(agents, row.Name+" in "+row.Run)
				}
			}
			return agents, nil
		})
		deviceNames := map[sidecar.Id]string{laptopIdentity.SidecarId: "laptop", phone.app.Core().Identity().SidecarId: "phone"}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: deviceNames,
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: slices.Concat([]string{"sidecar_admit by laptop", "repo_create(agents) by laptop", "repo_create(agent) by laptop"},
				userRecordVaultSigned(ctx, t, laptop.Follower().Client(), deviceNames), []string{"repo_create(agent) by laptop"}),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The public SDK view must show one row for the exact agent and run.
func checkUserProg3SdkStatus(t testing.TB, agents *sdk.SidecarAgents, want sidecar.HarnessAgent, state sidecar.AgentState, activity, parent string) {
	t.Helper()
	listed := readUserBotAgentsJson[sidecar.AgentList](t, agents.List)
	runId := want.Run().Id()
	rows := 0
	for _, entry := range listed.Agents {
		if entry == nil || entry.Name != want.Name() {
			continue
		}
		rows++
		if entry.State != string(state) || entry.Activity != activity || entry.Parent != parent ||
			entry.Run != hex.EncodeToString(runId[:]) || entry.Updated == "" || entry.Stub != nil {
			t.Fatalf("the phone's SDK did not show the exact %s state for %s", state, want.Name())
		}
	}
	if rows != 1 {
		t.Fatalf("the phone listed %d SDK status rows for %s, want one", rows, want.Name())
	}
}
