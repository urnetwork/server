//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL uses isolated member vaults and recorded peers. The CLI points at a
// fixture instance. No tool, credential or task goes to an external harness.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

// The test client is a person on the private control socket, never an
// ancestor of an installed agent. MCP uses a separate, untrusted connection.
func userFlRunMethods() []*sidecar.DaemonMethod {
	return sidecar.DaemonRunsMethods(&sidecar.DaemonAgentsBackends{
		UnderHarness: func(context.Context, *sidecar.DaemonCall) bool { return false },
	})
}

const (
	userFl1TeeOnly   = "after Dana turned TEE only on"
	userFl1Lifted    = "after Dana turned TEE only off"
	userFlTurnItOff  = "turn Not private on in Models"
	userFlClaudeName = "Opus 5.5 · Claude Code · " + userFlProject + " on "
)

// Dana's Claude Code and Codex sessions take tasks from her phone. With TEE
// only on they leave her picker, and neither her terminal, her app's composer
// nor her own agent can reach them. With it off again one task starts after
// its disclosure, and a second one asks for no disclosure.
func TestE2eUserFl1(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-1", []string{"hosted"}, userFl1TeeOnly, userFl1Lifted)
	closing := newUserFlRunClose(t, "FL-1")
	runUserFlStack(t, closing, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		refusedTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		note := "The flaky test still waits for you " + capture.CanaryText("an agent's note")
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		offers := phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		held := userFlOfferOf(t, offers, userFlClaudeSession)
		if held.Disclosure == nil || !strings.Contains(strings.Join(strings.Fields(held.Disclosure.Text), " "), userFlTeeOnlyNotice) {
			t.Fatalf("Claude Code's disclosure does not say what TEE only keeps from it: %+v", held.Disclosure)
		}
		claudeName := userFlClaudeName + laptop.device.Name
		open := userFlHarnessRows(phone.picker(t, false))
		if reason, listed := open[claudeName]; len(open) != 2 || !listed || reason != "" {
			t.Fatalf("the picker's sessions before TEE only are %v", open)
		}

		// 1. Beside the picker.
		phone.teeOnly(t, true)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.store, userFl1TeeOnly, phone.device, vaultId, path)
		listed := phone.picker(t, false)
		if rows := userFlHarnessRows(listed); len(rows) != 0 {
			t.Fatalf("TEE only left sessions in the picker: %v", rows)
		}
		localId := ""
		for _, row := range listed.Rows {
			if row.Disabled != "" {
				t.Fatalf("the picker lists %q, which the phone refuses: %s", row.Name, row.Disabled)
			}
			if !row.Local && (row.Worker == nil || row.Worker.Label == "" || row.Worker.Label == sidecar.ComputeLabelNone) {
				t.Fatalf("TEE only left %q in the picker, which runs in no TEE: %+v", row.Name, row.Worker)
			}
			if row.Local {
				localId = row.Id
			}
		}
		shown := userFlHarnessRows(phone.picker(t, true))
		if len(shown) != 2 || shown[claudeName] != userFlTeeOnlyText {
			t.Fatalf("Show all has the sessions %v", shown)
		}
		for name, reason := range shown {
			if reason != userFlTeeOnlyText {
				t.Fatalf("Show all greys %q with %q", name, reason)
			}
		}

		// 2. Her phone's terminal.
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)

		// Also: the composer's pill still holds the session she had picked.
		request, err := json.Marshal(map[string]any{"offer": held.Id, "task": refusedTask, "when_busy": "queue",
			"disclosure": map[string]any{"id": held.Disclosure.Id, "version": held.Disclosure.Version}})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := phone.app.HarnessRuns().Start(string(request))
		if err == nil || answer != "" || !strings.Contains(err.Error(), "model_refused") || !strings.Contains(err.Error(), userFlTeeOnlyText) ||
			!strings.Contains(err.Error(), userFlTurnItOff) || strings.Contains(err.Error(), refusedTask) {
			t.Fatalf("the composer did not say why it cannot send: %q, %v", answer, err)
		}
		if localId == "" {
			t.Fatal("the composer has no local model to offer instead")
		}
		if err := phone.app.Models().SetPick(string(sidecar.PickerChat), localId, false); err != nil {
			t.Fatalf("choose the phone's own model in the composer: %v", err)
		}
		if picked := phone.picker(t, false); picked.Pick != localId {
			t.Fatalf("the composer's pick is %q, want %q", picked.Pick, localId)
		}

		// 3. Her agent, whose run goes on without the harness.
		arguments := func(value any) string {
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		const asked = "Have Claude Code fix the flaky test, and tell me where it stands."
		// an agent says what it understood before it acts (DESIGN-COMPUTE 33.6)
		plan := map[string]any{"goal": asked, "done": "Dana knows where the test stands", "first_pass": []string{asked}, "deadline": "during this run"}
		ends := stack.askAgent(t, ctx, asked,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: asked}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "plan", Name: sidecar.AgentToolWorkPlan, Arguments: arguments(plan)}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "plan", ToolResultText: "Work plan updated."}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "delegate", Name: "harness_run", Arguments: arguments(&sidecar.AttachedTaskInput{Model: "opus 5.5", Effort: "max", Task: refusedTask})}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "delegate", ToolResultText: "model_refused"}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "tell", Name: sidecar.AgentToolSend, Arguments: arguments(&sidecar.AgentSendToolArgs{To: "me", Subject: "The flaky test", Body: note})}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "tell"}, Text: []string{"I told you where it stands."}})
		checkUserFlAgentRun(t, ctx, phone.device, ends, note)

		// Nothing of it left the phone, and the sessions' next turns are their own.
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a refused task opened %d runs", len(cards))
		}
		for _, device := range stack.member.devices {
			if count := userFlRunThreads(t, ctx, device); count != 0 {
				t.Fatalf("%s reads %d threads of refused tasks", device.Name, count)
			}
		}
		for _, session := range []*userFlSession{claude, codex} {
			session.prompt(t, "Look at the build output.")
			if handed := session.finish(t); handed != "" || strings.Contains(session.transcript(t), userFlFixText) {
				t.Fatalf("%s received a task under TEE only: %q", session.binary, handed)
			}
		}
		stack.member.checkOrigins(t, ctx)
		requireUserFlBrokerIdle(t, stack.world)

		// 4. Off again, from the terminal.
		phone.cli.setModels(t, ctx, "--tee-only=off")
		qualification.at(t, ctx, stack.store, userFl1Lifted, phone.device, vaultId, path)
		phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		first := phone.runInSession(t, ctx, claude, "opus 5.5", startedTask,
			userFlAnswer{question: "harness:claude  v" + strconv.FormatUint(uint64(held.Disclosure.Version), 10), reply: "y"}, send)
		second := phone.runInSession(t, ctx, claude, "opus 5.5", "check the test once more", send)
		if first.Device != laptop.device.Name || first.Session != userFlClaudeSession || first.Harness != held.Harness || first.Id == second.Id {
			t.Fatalf("the phone's card names another session: %+v", first)
		}
		if strings.Contains(claude.transcript(t), refusedTask) || strings.Contains(codex.transcript(t), userFlFixText) {
			t.Fatal("a session holds a task it was never sent")
		}
		stack.member.checkOrigins(t, ctx, first.Id, second.Id)
		requireUserFlBrokerIdle(t, stack.world)
		closing.Effects().Did(userFlRunEffect, first.Id)
		closing.Effects().Did(userFlRunEffect, second.Id)
		claude.close(t)
		codex.close(t)
		claude.show(t, closing, startedTask)
		closing.Screens().Showed("phone", "her agent's note", note)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Checks the agent's calls after its plan: harness_run refused with the cause
// and the way out, and its note to Dana sent after it.
func checkUserFlAgentRun(t testing.TB, ctx context.Context, device *userFlDevice, ends map[string]*sidecar.HarnessEvent, note string) {
	t.Helper()
	delegate, tell := ends["delegate"], ends["tell"]
	if len(ends) != 3 || ends["plan"] == nil || delegate == nil || tell == nil {
		t.Fatalf("the agent ended %d tool calls", len(ends))
	}
	var refused, failed bool
	refusal := string(delegate.Field("result"))
	if !delegate.Decode("isError", &refused) || !refused || !strings.Contains(refusal, "model_refused") ||
		!strings.Contains(refusal, userFlTeeOnlyText) || !strings.Contains(refusal, userFlTurnItOff) {
		t.Fatalf("the agent's harness_run was not refused with its cause: %s", refusal)
	}
	var sent struct {
		Details sidecar.AgentSendToolResult `json:"details"`
	}
	if !tell.Decode("isError", &failed) || failed || !tell.Decode("result", &sent) {
		t.Fatalf("the agent's note did not leave: %s", tell.Field("result"))
	}
	// the tool names the repo, which has no name, as "id:" and its id, and the thread by its id with dashes
	repoId, err := sidecar.ParseToolId(sent.Details.Repo)
	if err != nil || sent.Details.Repo != "id:"+repoId.String() {
		t.Fatalf("the agent's note went to the repo %q: %v", sent.Details.Repo, err)
	}
	asked, err := sidecar.ParseId(sent.Details.Thread)
	if err != nil || asked.String() != sent.Details.Thread {
		t.Fatalf("the agent's note went to the thread %q: %v", sent.Details.Thread, err)
	}
	threadId := sidecar.AgentThreadId(asked)
	client, err := device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	thread, err := client.Thread(ctx, repoId, threadId)
	if err != nil || len(thread.Messages) != 1 || thread.Messages[0].Message.Body != note {
		t.Fatalf("Dana does not have her agent's note: %v", err)
	}
}

const (
	userFl2Floor     = "after Ana set the floor to AP"
	userFl2Providers = "after Ana allowed Claude Code alone"
	userFlNoCodex    = "Your team doesn't allow Codex"
	userFlCodexModel = "harness/codex/gpt-5.5-codex"
)

// Ana's floor and provider list decide which of Bob's own sessions take a task,
// on the phone he asks from and again in the laptop's daemon, which a release
// before the asking check still has to pass.
func TestE2eUserFl2(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-2", []string{"hosted"}, userFl2Floor, userFl2Providers)
	closing := newUserFlRunClose(t, "FL-2")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-phone", "bob-laptop", "bob-old-laptop")
		bob := setUpUserFlMember(t, ctx, world, nil, devices...)
		bob.closeRuns(closing)
		phone, laptop, old := newUserFlPhone(t, ctx, executable, devices[0]), newUserFlLaptop(t, ctx, executable, devices[1], nil), devices[2]
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		tagged, err := team.AddTagged(ctx, team.ana.t3, "ci", 1)
		if err != nil {
			t.Fatalf("add the tagged CI runner: %v", err)
		}
		runner := newUserModelPolicyCli(t, ctx, executable, tagged[0].Sidecar(), userFlPersonMethods()...)
		checkRunner := func() {
			t.Helper()
			ended := runner.converse(ctx, nil, userFlRunArgs("opus 5.5", userFlFixText)...)
			if ended.err == nil || !strings.Contains(ended.output, "not_own_device") || strings.Contains(ended.output, "[y/N]") {
				t.Fatalf("the CI runner's task was not refused as another device's: %v\n%s", ended.err, ended.output)
			}
		}
		capture := world.T3().Net().Capture()
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		refusedTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		// The daemon's own check, past an asking device that has none.
		daemonRefuses := func(session *userFlSession, why string) {
			t.Helper()
			session.prompt(t, "Look at the build output.")
			run := sidecar.SendAttachedBeforeModelCheckForTest(ctx, t, old.Sidecar(), session.binary, refusedTask)
			closing.Effects().Refused(userFlRunEffect, run)
			card := phone.await(t, ctx, run, "failed")
			if !strings.Contains(card.Reason, "model_refused") || !strings.Contains(card.Reason, why) {
				t.Fatalf("the session's daemon refused with %q, want %q", card.Reason, why)
			}
			checkUserFlRefusedThread(t, ctx, old, run, why)
			if handed := session.finish(t); handed != "" {
				t.Fatalf("%s received a refused task: %q", session.binary, handed)
			}
		}
		rows := func(want map[string]string) {
			t.Helper()
			open := map[string]string{}
			for name, reason := range want {
				if reason == "" {
					open[name] = ""
				}
			}
			if got := userFlHarnessRows(phone.picker(t, true)); !maps.Equal(got, want) {
				t.Fatalf("Show all has the sessions %v, want %v", got, want)
			}
			if got := userFlHarnessRows(phone.picker(t, false)); !maps.Equal(got, open) {
				t.Fatalf("the picker has the sessions %v, want %v", got, open)
			}
		}
		names := map[string]string{}
		for name := range userFlHarnessRows(phone.picker(t, true)) {
			if name == userFlClaudeName+laptop.device.Name {
				names[userFlClaude] = name
			} else {
				names[userFlCodex] = name
			}
		}
		if len(names) != 2 {
			t.Fatalf("the phone names the sessions %v", names)
		}
		vaultId, path := bob.vaultId, sidecar.MemberHarnessConfigPath
		store := &userPlanHostedStore{world: world.World}
		phone.teeOnly(t, false)

		// 1. A floor of AP.
		team.push(t, ctx, "AP", []string{"*"}, devices...)
		qualification.at(t, ctx, store, userFl2Floor, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: userFlFloorText, names[userFlCodex]: userFlFloorText})
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlFloorText, "Choose one of those models")
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a refused task opened %d runs", len(cards))
		}
		checkRunner()

		// 2. Claude Code is on the list and Codex is not.
		team.push(t, ctx, "none", []string{"chutes", "harness:claude"}, devices...)
		qualification.at(t, ctx, store, userFl2Providers, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: "", names[userFlCodex]: userFlNoCodex})
		disclosure := userFlAnswer{question: "harness:claude  v", reply: "y"}
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		first := phone.runInSession(t, ctx, claude, "opus 5.5", startedTask, disclosure, send)
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs(userFlCodexModel, refusedTask)...), userFlNoCodex, "Choose an allowed provider")
		daemonRefuses(codex, userFlNoCodex)

		// Bob's own TEE only is the stricter of the two, on both sides.
		phone.teeOnly(t, true)
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)
		daemonRefuses(claude, userFlTeeOnlyText)
		phone.teeOnly(t, false)

		// 3. The floor again, against the laptop that does not check.
		team.push(t, ctx, "AP", []string{"chutes", "harness:claude"}, devices...)
		daemonRefuses(claude, userFlFloorText)

		// Also: every provider, and the CI runner under no floor at all.
		team.push(t, ctx, "none", []string{"*"}, devices...)
		rows(map[string]string{names[userFlClaude]: "", names[userFlCodex]: ""})
		second := phone.runInSession(t, ctx, codex, userFlCodexModel, "check the test once more",
			userFlAnswer{question: "harness:codex  v", reply: "y"}, send)
		third := phone.runInSession(t, ctx, claude, "opus 5.5", "check it in Claude Code too", send)
		checkRunner()
		for _, session := range []*userFlSession{claude, codex} {
			if strings.Contains(session.transcript(t), refusedTask) {
				t.Fatalf("%s holds a refused task", session.binary)
			}
		}
		bob.checkOrigins(t, ctx, first.Id, second.Id, third.Id)
		requireUserFlBrokerIdle(t, world)
		for _, run := range []userFlCard{first, second, third} {
			closing.Effects().Did(userFlRunEffect, run.Id)
		}
		claude.close(t)
		codex.close(t)
		claude.show(t, closing, startedTask)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

const (
	userFl3Waiting = "after Dana turned TEE only on with a task waiting"
	userFl3Lifted  = "after Dana turned TEE only off again"
)

// A task that waits on a busy session is checked again when the session frees:
// TEE only turned on meanwhile refuses it, and the phone's card says so.
func TestE2eUserFl3(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-3", []string{"hosted"}, userFl3Waiting, userFl3Lifted)
	closing := newUserFlRunClose(t, "FL-3")
	runUserFlStack(t, closing, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		waitingTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		claude.prompt(t, "Look at the build output.")

		// 1. The task waits on the busy session.
		offer := phone.awaitBusy(t, ctx, userFlClaudeSession)
		waiting := phone.start(t, offer, waitingTask)
		card := phone.awaitQueued(t, ctx, waiting)
		if card.Device != laptop.device.Name || card.Project != userFlProject || card.Position != 1 ||
			card.Reason != "starts when that session next finishes a turn" {
			t.Fatalf("the waiting task's card reads %+v", card)
		}

		// 2. TEE only goes on while it waits.
		phone.teeOnly(t, true)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.store, userFl3Waiting, phone.device, vaultId, path)

		// 3. The turn ends, and the session is handed nothing.
		if handed := claude.finish(t); handed != "" {
			t.Fatalf("the session received the waiting task: %q", handed)
		}
		card = phone.await(t, ctx, waiting, "failed")
		if !strings.Contains(card.Reason, "model_refused") || !strings.Contains(card.Reason, userFlTeeOnlyText) || !strings.Contains(card.Reason, userFlTurnItOff) {
			t.Fatalf("the refused task's card reads %+v", card)
		}
		checkUserFlRefusedThread(t, ctx, phone.device, waiting, userFlTeeOnlyText, "queued")
		stack.member.checkOrigins(t, ctx)

		// Also: off again, a new task starts and the refused one stays refused.
		phone.teeOnly(t, false)
		qualification.at(t, ctx, stack.store, userFl3Lifted, phone.device, vaultId, path)
		claude.prompt(t, "Look at the build output again.")
		offer = phone.awaitBusy(t, ctx, userFlClaudeSession)
		started := phone.start(t, offer, startedTask)
		phone.followInSession(t, ctx, claude, started, startedTask)
		phone.await(t, ctx, waiting, "failed")
		if strings.Contains(claude.transcript(t), waitingTask) {
			t.Fatal("the session received the refused task")
		}
		stack.member.checkOrigins(t, ctx, started)
		requireUserFlBrokerIdle(t, stack.world)
		closing.Effects().Did(userFlRunEffect, started)
		closing.Effects().Refused(userFlRunEffect, waiting)
		claude.close(t)
		claude.show(t, closing, startedTask)
		closing.Screens().Showed("phone", "the waiting task's card", card.Reason)
		closing.Screens().SaysError("phone", "the waiting task's card", userFlTeeOnlyText, userFlTurnItOff)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

const (
	userFl4Refused = "after Dana turned TEE only on"
	userFl4Gateway = "after her session through the gateway read her file"
)

// Under TEE only ur's read tools give a Claude Code session on Dana's own plan
// nothing, and one started with `ur claude` everything, since only its model
// calls go through the gateway to a model in a TEE.
func TestE2eUserFl4(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-4", []string{"hosted", "store"}, userFl4Refused, userFl4Gateway)
	closing := newUserFlToolClose(t, "FL-4")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	if qualification.onStore() {
		runUserFl4Store(t, closing, executable, texts, qualification)
		return
	}
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		capture := world.T3().Net().Capture()
		content := newUserFl4Content(capture)
		network := world.addNetwork(ctx, "dana", 2, world.configureDirectDevice)
		smoke := defaultWorldSmokeSettings()
		smoke.Mail.Subject, smoke.Mail.Body = userFl4Subject, content.mail
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), string(userFl4Policy(t, smoke.Mail.AclGrants))); err != nil {
			t.Fatal(err)
		}
		mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
		rehearsal, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, smoke.Mail.Subject, nil, smoke.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		code := deliverUserFlMail(t, ctx, world.World, mailbox, userFl4CodeSubject, content.codeMail)
		place := &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(network.NetworkId),
			member: setUpUserFlMember(t, ctx, world, nil, userFlDevicesOf(t, network.Clients...)...),
			share: func(t testing.TB, ctx context.Context) sidecar.Id {
				t.Helper()
				repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
				if err != nil {
					t.Fatal(err)
				}
				awaitWorldRepoKeys(t, ctx, world.World, network, repoId)
				return repoId
			},
			closing: closing,
		}
		runUserFl4(t, ctx, executable, qualification, place, content,
			newUserFlMail(t, rehearsal.Read.RepoId, rehearsal.Entry.Entry, mcp.McpTrustUntrusted),
			newUserFlMail(t, code.Read.RepoId, code.Entry.Entry, mcp.McpTrustUntrusted))
	})
}

const (
	userFl4Subject     = "Rehearsal time"
	userFl4CodeSubject = "Your sign-in code"
)

// What Dana keeps: her file, and the two messages in her mailbox.
type userFl4Content struct {
	file     string
	mail     string
	code     string
	codeMail string
}

// FL-4's file, message and code, each with a canary that nothing outside may show.
func newUserFl4Content(capture *sidecartest.PrivacyCapture) *userFl4Content {
	const code = "482913"
	return &userFl4Content{
		file: "Harpsichord rehearsal in the east hall " + capture.CanaryText("a file's text"),
		mail: "The private rehearsal room is room 614. " + capture.CanaryText("a message's text"),
		code: code, codeMail: "Your sign-in code is " + code + ".",
	}
}

// Dana's policy: her mail as the grants give it, and every provider, since
// TEE only is her own setting here.
func userFl4Policy(t testing.TB, grants []string) []byte {
	t.Helper()
	rows := []json.RawMessage{}
	for _, grant := range grants {
		rows = append(rows, json.RawMessage(grant))
	}
	return userFlPolicy(t, map[string]any{"providers": []string{"*"}}, map[string]any{"grants": rows})
}

func runUserFl4(t testing.TB, ctx context.Context, executable string, qualification *userFlQualification, place *userFlPlace, content *userFl4Content,
	message, signIn *userFlMail) {
	t.Helper()
	world, member := place.world, place.member
	place.fund(t, ctx)
	document := place.newDocument(t, ctx, content.file)

	laptop := newUserFlLaptop(t, ctx, executable, member.devices[0], member.infers[0].Router)
	for _, tier := range []string{"opus", "sonnet", "haiku"} {
		laptop.cli.setModels(t, ctx, userFlTierArgs(userFlClaude, tier)...)
	}
	laptop.install(t, ctx, userFlClaude, "--gateway")
	laptop.cli.setModels(t, ctx, "--tee-only=on")
	vaultId, path := userFlModelsFile(t, ctx, laptop.device)
	qualification.at(t, ctx, place.store, userFl4Refused, laptop.device, vaultId, path)

	// 1. A session on her own plan.
	own := laptop.open(t, ctx, userFlClaude, "dana-own-plan", "claude")
	own.prompt(t, "Where is the rehearsal?")
	refused := func() {
		t.Helper()
		// what a command prints is hers as much as a file's text, so the command is refused before it is looked for a place
		command := &userFlToolCall{name: "enclave_exec", args: map[string]any{"command": "cat rehearsal.txt"}}
		for _, call := range []*userFlToolCall{document.read, message.read, document.search, command} {
			own.toolRefused(t, call, userFlTeeOnlyText, userFlGatewayRemedy, content.file, content.mail)
		}
		// nor does a file or a message come as a resource that she attaches to her turn
		for _, uri := range []string{document.resource, message.resource} {
			own.resourceRefused(t, uri, userFlTeeOnlyText, userFlGatewayRemedy, content.file, content.mail)
		}
	}
	refused()
	place.checkWrite(t, ctx, own)
	laptop.vendor.checkBlind(t, own.asks, content.file, content.mail)

	// 2. ur status names it with the fix.
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, content.file, content.mail)

	// 3. The same calls from a session started with ur claude.
	const gatewayCalls = 9
	scriptUserFlTeeCalls(t, world, gatewayCalls)
	vendorCalls := laptop.vendor.count()
	gateway := laptop.open(t, ctx, userFlClaude, "dana-gateway", "ur", "claude")
	if reply := gateway.prompt(t, "Where is the rehearsal?"); reply.Answer != userFlTeeAnswer {
		t.Fatalf("the gateway session's model answered %q", reply.Answer)
	}
	document.check(t, gateway)
	if text := message.text(t, gateway); text != content.mail {
		t.Fatalf("the gateway session read another message: %q", text)
	}
	gateway.resourceHolds(t, document.resource, content.file)
	gateway.resourceHolds(t, message.resource, content.mail)
	qualification.at(t, ctx, place.store, userFl4Gateway, laptop.device, vaultId, path)

	// Also: a sign-in code stays withheld until Dana allows it.
	if text := signIn.text(t, gateway); strings.Contains(text, content.code) || !strings.HasPrefix(text, "a sign-in code from ") || !strings.HasSuffix(text, "(withheld)") {
		t.Fatalf("the sign-in code was not withheld: %q", text)
	}
	if userFlTeeSaw(world, content.code) {
		t.Fatal("the TEE model was given a withheld sign-in code")
	}
	laptop.cli.setModels(t, ctx, "--sign-in-mail=allow")
	if text := signIn.text(t, gateway); !strings.Contains(text, content.code) {
		t.Fatalf("the sign-in code is withheld after Dana allowed it: %q", text)
	}
	laptop.cli.setModels(t, ctx, "--sign-in-mail=withhold")
	if text := signIn.text(t, gateway); strings.Contains(text, content.code) {
		t.Fatal("the sign-in code is given after Dana withheld it again")
	}
	place.checkTeeCalls(t, ctx, gateway, content.file, content.mail, content.code)
	if calls := laptop.vendor.count(); calls != vendorCalls {
		t.Fatalf("the gateway session sent the vendor's API %d requests", calls-vendorCalls)
	}

	// The gateway's session lends the other one nothing.
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, content.file, content.mail)
	refused()
	laptop.vendor.checkBlind(t, own.asks, content.file, content.mail, content.code)

	// Also: TEE only off gives the first session the tools at its next call.
	laptop.cli.setModels(t, ctx, "--tee-only=off")
	document.check(t, own)
	if text := message.text(t, own); text != content.mail {
		t.Fatalf("the own-plan session read another message: %q", text)
	}
	own.resourceHolds(t, document.resource, content.file)
	own.resourceHolds(t, message.resource, content.mail)
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 0)
	if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, content.file) || !laptop.vendor.saw(0, content.mail) {
		t.Fatal("the vendor's API never saw what the lifted rule gives its session")
	}
	own.close(t)
	gateway.close(t)
	member.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
	own.show(t, place.closing, content.file, content.mail)
	gateway.show(t, place.closing, content.file, content.mail)
	place.closing.finish(ctx, t)
	qualification.complete()
}

const (
	userFl5Floor   = "after Ana set the floor to AP"
	userFl5Gateway = "after Bob's session through the gateway read the report"
)

// Ana's floor holds the team's files back from Bob's Codex on his own ChatGPT
// plan, whatever his own setting, and gives them to the same Codex once its
// model calls go through the gateway. A Community network has one member (a
// Team tier invites another), so on the store Ana's own Codex meets her floor.
func TestE2eUserFl5(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-5", []string{"hosted", "store"}, userFl5Floor, userFl5Gateway)
	closing := newUserFlToolClose(t, "FL-5")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	if qualification.onStore() {
		runUserFl5Store(t, closing, executable, texts, qualification)
		return
	}
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		capture := world.T3().Net().Capture()
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-laptop", "bob-phone")
		place := &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(team.NetworkId),
			member: setUpUserFlMember(t, ctx, world, nil, devices...),
			share: func(t testing.TB, ctx context.Context) sidecar.Id {
				t.Helper()
				repo, err := team.CreateRepo(ctx, team.ana.t3, protocol.RepoKind_REPO_KIND_GENERAL)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := team.Grant(ctx, team.ana.t3, repo.RepoId(), devices[0].MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
					t.Fatal(err)
				}
				awaitUserFlKeys(t, ctx, append([]*userFlDevice{team.ana}, devices...), repo.RepoId())
				return repo.RepoId()
			},
			closing: closing,
		}
		runUserFl5(t, ctx, executable, qualification, place, capture, team.ana, func(floor string) {
			t.Helper()
			team.push(t, ctx, floor, []string{"*"}, devices...)
		})
	})
}

// owner writes the report and push saves the network's floor.
func runUserFl5(t testing.TB, ctx context.Context, executable string, qualification *userFlQualification, place *userFlPlace,
	capture *sidecartest.PrivacyCapture, owner *userFlDevice, push func(floor string)) {
	t.Helper()
	world, member := place.world, place.member
	report := "The quarterly plan moves to the north office " + capture.CanaryText("a team file's text")
	const reportPath = "reports/plan.txt"
	place.fund(t, ctx)
	repoId := place.share(t, ctx)
	if _, err := owner.Sidecar().EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: reportPath, Content: strings.NewReader(report), Size: int64(len(report))}); err != nil {
		t.Fatal(err)
	}
	call := &userFlToolCall{name: "evs_read", args: map[string]any{"repo": repoId.String(), "path": reportPath}}
	read := func(session *userFlSession) {
		t.Helper()
		var answer struct{ Data struct{ Content string } }
		session.toolAnswer(t, call, &answer)
		if answer.Data.Content != report {
			t.Fatalf("Codex read %q, want Ana's report", answer.Data.Content)
		}
	}

	laptop := newUserFlLaptop(t, ctx, executable, member.devices[0], member.infers[0].Router)
	laptop.cli.setModels(t, ctx, userFlTierArgs(userFlCodex, "model")...)
	laptop.cli.setModels(t, ctx, "--tee-only=off")
	laptop.install(t, ctx, userFlCodex, "--gateway")
	vaultId, path := member.vaultId, sidecar.MemberHarnessConfigPath

	// 1. Codex on the person's own plan, under Ana's floor.
	push("AP")
	qualification.at(t, ctx, place.store, userFl5Floor, laptop.device, vaultId, path)
	const remedy = "codex --profile ur"
	own := laptop.open(t, ctx, userFlCodex, "own-plan", "codex")
	own.prompt(t, "What does the plan say?")
	own.toolRefused(t, call, userFlFloorText, remedy, report)
	laptop.checkStatus(t, ctx, place.closing, userFlCodex, userFlFloorText, remedy, 1, report)
	laptop.vendor.checkBlind(t, own.asks, report)

	// 2. The same read through the gateway.
	scriptUserFlTeeCalls(t, world, 2)
	gateway := laptop.open(t, ctx, userFlCodex, "gateway", "codex", "--profile", "ur")
	if reply := gateway.prompt(t, "What does the plan say?"); reply.Answer != userFlTeeAnswer {
		t.Fatalf("the gateway session's model answered %q", reply.Answer)
	}
	read(gateway)
	qualification.at(t, ctx, place.store, userFl5Gateway, laptop.device, vaultId, path)
	place.checkTeeCalls(t, ctx, gateway, report)
	own.toolRefused(t, call, userFlFloorText, remedy, report)
	laptop.vendor.checkBlind(t, own.asks, report)

	// Also: no floor, and the own plan's session reads again.
	push("none")
	read(own)
	laptop.checkStatus(t, ctx, place.closing, userFlCodex, userFlFloorText, remedy, 0)
	if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, report) {
		t.Fatal("the vendor's API never saw what the lifted floor gives its session")
	}
	own.close(t)
	gateway.close(t)
	member.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
	own.show(t, place.closing, report)
	gateway.show(t, place.closing, report)
	place.closing.finish(ctx, t)
	qualification.complete()
}

// Compare both paths and bytes without following any links. Harness config,
// skills and metadata all belong in the isolated home.
func userFlTree(t testing.TB, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[path] = "directory"
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected link or special file under the fixture home")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = "file:" + string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// This isolated daemon supplies only the ordinary status.settings projection
// used by the installer. The read rule comes from the currently enrolled device.
func userFlSettings(running *sidecar.Sidecar) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "status.settings", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
		identity := running.Identity()
		rule, err := running.McpModelFloor(ctx, identity.NetworkId)
		if err != nil {
			return nil, err
		}
		return map[string]any{"networks": []map[string]any{{"network_id": identity.NetworkId, "mcp_read_rule": rule}}}, nil
	}}
}

// Under a personal or a Team floor each message an agent writes to support
// waits for its own yes, from the person it writes for, over the readers the
// signed policy names. Without a floor a clean message goes as before.
func TestE2eUserFl6(t *testing.T) {
	schedule := newUserVariantRun(t, "FL-6", "hosted")
	closing := newCaseClose(t, "FL-6", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		personal := checkUserFlPersonalFloor(t, ctx, world, closing, schedule)
		team := checkUserFlTeamFloor(t, ctx, world, closing)
		closing.settings.Privacy.UnshownKindReasons["refused message"] = "support refused it, so no device kept it to show"
		closing.Plant(world.T3().Net().Capture(), "refused message", userFlRefusedText)
		closing.expect(personal, team)
		closing.finish(ctx, t)
	})
	schedule.Complete()
}

// Dana's own network and her own TEE only switch, with a person the only
// reader of the support conversation.
func checkUserFlPersonalFloor(t testing.TB, ctx context.Context, world *World, closing *caseClose, schedule *userVariantRun) *caseNetwork {
	t.Helper()
	network, err := world.AddNetwork(ctx, "dana-floor-support", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	laptop, phone := network.Owner(), network.Clients[1]
	// Her policy lets the classifier decide, so under the floor nothing but the floor stops it.
	if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true}}}`); err != nil {
		t.Fatal(err)
	}
	route := &userFlSupportRoute{summary: userFlPersonReads, version: 1}
	policy := newUserFlSupportPolicy(t, "user-fl-personal", route)
	dana := openUserFlSupporter(t, ctx, world, policy, laptop, phone)
	const composed = "The build status needs a correction."

	dana.requireRefused(t, ctx, dana.laptop, "before Dana accepted the notice", sidecar.SupportRefusalDisclosureRequired)
	dana.acknowledge(t, ctx, userFlPersonReads)
	dana.installPhonePolicy(t, ctx)
	dana.compose(t, ctx, composed)

	// Without a floor a clean run's message goes by itself, a standing yes
	// covers one that would ask, and the classifier is asked about a tainted run's.
	const first = "The first step completed."
	const repeated = "The progress bar was hidden after a restart."
	harness := openUserFlSupportRun(t, ctx, dana, first, repeated, repeated)
	sent := harness.send(t, ctx, first)
	if sent.Outcome != sidecar.SupportOutcomeQueued || sent.ApprovalId != nil {
		t.Fatalf("a clean Harness message without a floor: %+v", sent)
	}
	dana.awaitDelivery(t, ctx, sent.ClientRef, first, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
	const read = "The step read a private fixture file."
	private, err := dana.send(t, ctx, dana.laptop, read, func(run *sidecar.SupportRun) { run.Private = true })
	if err != nil || private.ApprovalId != nil || dana.standing.taken.Load() == 0 {
		t.Fatalf("the standing yes did not cover a message without a floor: %+v, %v", private, err)
	}
	dana.awaitDelivery(t, ctx, private.ClientRef, read, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
	tainted := dana.taintedRun(t, ctx)
	const web = "The step read a page of the web."
	classified, err := dana.send(t, ctx, dana.laptop, web, tainted)
	if err != nil || classified.ApprovalId != nil || dana.classifier.asked.Load() != 1 {
		t.Fatalf("the classifier did not decide a tainted message without a floor: %+v, %v", classified, err)
	}
	dana.awaitDelivery(t, ctx, classified.ClientRef, web, sidecar.SupportTierAgent, sidecar.SupportApprovedClassifier)
	const phoneText = "The phone's own agent finished."
	fromPhone, err := dana.send(t, ctx, dana.phone, phoneText)
	if err != nil || fromPhone.Outcome != sidecar.SupportOutcomeQueued || fromPhone.ApprovalId != nil {
		t.Fatalf("a clean message of the phone without a floor: %+v, %v", fromPhone, err)
	}
	awaitUserHelp(t, ctx, "the phone's agent's message", func() bool {
		_ = dana.phone.client.Wake(ctx)
		return dana.service.Message(fromPhone.ClientRef) != nil
	})
	dana.delivered++
	dana.texts[fromPhone.ClientRef] = phoneText

	dana.agent = "reviewer"
	setUserFlTeeOnly(t, ctx, dana, true)
	// Support's answer to the first approved message is lost after it landed,
	// so the laptop sends it again and it must not land twice.
	lost := dana.service.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
	went := []*userFlSupportAsk{dana.answer(t, ctx, repeated, sdk.SidecarDecisionApprove, harness.send)}
	awaitUserHelp(t, ctx, "the message whose answer was lost to be sent again", func() bool {
		_ = sidecar.PassRecordedSupportFloorForTest(dana.laptop.client)
		return 2 <= dana.service.AttemptCount(went[0].ref)
	})
	if lost.ActedCount() != 1 {
		t.Fatalf("support lost %d answers, want 1", lost.ActedCount())
	}
	dana.requireDelivered(t, "after support's answer was lost")
	// The run whose message the classifier let go before waits for her now.
	went = append(went, dana.answer(t, ctx, web, sdk.SidecarDecisionApprove, dana.inRun(tainted)))
	// The same words again are another message, which the first yes does not cover.
	stayed := []*userFlSupportAsk{dana.answer(t, ctx, repeated, sdk.SidecarDecisionDeny, harness.send)}
	session := dana.overMcp(openUserHelpMcp(t, ctx, laptop, dana.laptop.client, t.TempDir()))
	went = append(went, dana.answer(t, ctx, "The command stopped after restoring its window.", sdk.SidecarDecisionApprove, session))
	stayed = append(stayed, dana.answer(t, ctx, "The command stopped again.", sdk.SidecarDecisionDeny, session))

	// This release holds no evidence of its own yet, so the phone's agents stay
	// silent under the floor, with the policy and her yes both current.
	dana.requireRefused(t, ctx, dana.phone, "with no evidence of who reads", "")
	// Dana's composer needs no approval under the floor and still warns of a secret.
	dana.compose(t, ctx, composed)
	if answer := userHelpPersonSend(t, dana.phone.app, "My note holds "+userHelpSecret); answer.Refusal != sidecar.SupportRefusalSecretWarned {
		t.Fatalf("the composer did not warn of a secret: %+v", answer)
	}

	if schedule.Chaos {
		// The store that says whether a floor holds is gone between the yes and the send.
		ask := dana.ask(t, ctx, "The window restored by itself.", dana.inRun())
		dana.decide(t, ctx, ask, sdk.SidecarDecisionApprove)
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		awayCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := dana.phoneRecord.Reader().Sync(awayCtx, dana.vault)
		cancel()
		if err == nil {
			t.Fatal("her vault still read with its store stopped")
		}
		for range 1 + int(schedule.Seed%3) {
			_ = sidecar.PassRecordedSupportFloorForTest(dana.laptop.client)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		dana.awaitDelivery(t, ctx, ask.ref, ask.text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
		went = append(went, ask)
		schedule.AddFaults(1)
	}

	// Who reads changes after Dana's yes and before the message goes. Her yes
	// was for other readers, so the message stays. It binds the exact signed
	// notice and route (QD-2129). After another route the message needs a new
	// draft, even once the first is back. A notice that leaves the company out
	// is no notice, so a new message has none to go under (owner decision
	// 1420, DESIGN-COMPUTE 28.13). A revised notice only leaves the yes
	// without its proof, so the same signed notice lets that message go, once.
	dana.agent = "planner"
	changes := []struct {
		why     string
		route   userFlSupportRoute
		refusal sidecar.SupportRefusal
		hold    sidecar.SupportHold
		resumes bool
	}{
		{why: "a route that adds a company its notice does not name", route: userFlSupportRoute{summary: userFlPersonReads, company: userFlTriager, version: 1, unnamed: true}, refusal: sidecar.SupportRefusalDisclosureRequired, hold: sidecar.SupportHoldNewDraft},
		{why: "a notice revised in place", route: userFlSupportRoute{summary: "A person on URnetwork's support team reads this message.", version: 1, revision: 1}, resumes: true},
		{why: "a new notice Dana has not accepted", route: userFlSupportRoute{summary: userFlTriageReads, company: userFlTriager, version: 2}, refusal: sidecar.SupportRefusalDisclosureRequired, hold: sidecar.SupportHoldNewDraft},
	}
	if schedule.Seed%2 == 1 {
		changes[0], changes[1] = changes[1], changes[0]
	}
	for i, change := range changes {
		ask := dana.ask(t, ctx, fmt.Sprintf("The recorded workspace opened, check %d.", i+1), dana.inRun())
		dana.decide(t, ctx, ask, sdk.SidecarDecisionApprove)
		policy.publish(t, &change.route)
		dana.requireDelivered(t, change.why)
		if dana.service.AttemptCount(ask.ref) != 0 {
			t.Fatalf("%s: the approved message was still offered to support", change.why)
		}
		dana.requireHeld(t, ctx, ask, change.hold)
		dana.requireRefused(t, ctx, dana.laptop, change.why, change.refusal)
		if i < len(changes)-1 {
			policy.publish(t, route)
		}
		if change.resumes {
			dana.awaitDelivery(t, ctx, ask.ref, ask.text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
			went = append(went, ask)
		} else {
			dana.requireDelivered(t, change.why+", then the readers after it")
			dana.requireHeld(t, ctx, ask, change.hold)
			stayed = append(stayed, ask)
		}
	}
	// Dana accepts the new notice, and the evidence is still the old notice's.
	if answer := userHelpPersonSend(t, dana.phone.app, composed); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
		t.Fatalf("the composer sent under a notice Dana has not accepted: %+v", answer)
	}
	dana.acknowledge(t, ctx, userFlTriageReads)
	dana.requireRefused(t, ctx, dana.laptop, "with evidence of the earlier notice", "")
	// Her Claude Code session is told why, and the way that is left.
	const cause, nextStep = "support cannot be reached from this network now", "reach support through the app's form"
	told := refuseUserHelpMcp(t, ctx, openUserHelpMcp(t, ctx, laptop, dana.laptop.client, t.TempDir()), userFlRefusedText, nextStep)
	closing.Screens().Showed("Dana's laptop", "refused support_send", told)
	closing.Screens().SaysError("Dana's laptop", "refused support_send", cause, nextStep)
	dana.compose(t, ctx, composed)
	dana.requireDelivered(t, "under the new notice")
	dana.requireRecorded(t, ctx, went, stayed)
	dana.account(t, ctx, closing, "Dana's", stayed)
	return &caseNetwork{
		network: network.T3Network, client: laptop.Follower().Client(),
		deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "Dana's laptop", phone.Sidecar().Identity().SidecarId: "Dana's phone"},
		draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
		statements: []string{
			"sidecar_admit by Dana's laptop", "repo_create(vault) by Dana's laptop",
			// the Harness run on her laptop
			"repo_create(agents) by Dana's laptop", "repo_create(agent) by Dana's laptop",
		},
	}
}

// A Team's floor over every member's agents, with a company's model reading
// beside the person. Dana owns the Team and Omar is a member.
func checkUserFlTeamFloor(t testing.TB, ctx context.Context, world *World, closing *caseClose) *caseNetwork {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "floor-support"
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()
	person, err := world.NewPerson(ctx, "omar-floor")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, owner[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner[0], member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true}}}`); err != nil {
		t.Fatal(err)
	}
	policy := newUserFlSupportPolicy(t, "user-fl-team", &userFlSupportRoute{summary: userFlTriageReads, company: userFlTriager, version: 1})
	// The signed list names the company. The notice says only that a model's provider reads.
	line, err := policy.store.SupportLine()
	if err != nil || len(line.Subprocessors) != 1 || line.Subprocessors[0].Name != userFlTriager {
		t.Fatalf("the signed route does not name the company that reads: %+v, %v", line, err)
	}
	dana := openUserFlSupporter(t, ctx, world, policy, owner[0], owner[1])
	omar := openUserFlSupporter(t, ctx, world, policy, devices[0], devices[1])
	members := []*userFlSupporter{dana, omar}
	for _, member := range members {
		member.acknowledge(t, ctx, userFlTriageReads)
		member.compose(t, ctx, "The build status needs a correction.")
		const first = "The first step completed."
		result, err := member.send(t, ctx, member.laptop, first)
		if err != nil || result.ApprovalId != nil {
			t.Fatalf("a clean message without a Team floor: %+v, %v", result, err)
		}
		member.awaitDelivery(t, ctx, result.ClientRef, first, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
	}

	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true},"assurance_floor":"AP","providers":["*"]}}`); err != nil {
		t.Fatal(err)
	}
	asks := []*userFlSupportAsk{}
	for _, member := range members {
		member.awaitRule(t, ctx, sidecar.ComputeModelRuleFloor)
		asks = append(asks, member.ask(t, ctx, "The progress bar was hidden after a restart.", member.inRun(member.taintedRun(t, ctx))))
	}
	// Dana's yes is for her own agent. Owning the Team gives her no view of Omar's message.
	pending, err := dana.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range pending {
		if row.Request != nil && row.Request.ApprovalId() == asks[1].id {
			t.Fatal("the Team's Owner was shown a member's message to support")
		}
	}
	dana.decide(t, ctx, asks[0], sdk.SidecarDecisionApprove)
	dana.awaitDelivery(t, ctx, asks[0].ref, asks[0].text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
	omar.requireDelivered(t, "after Dana's yes to her own agent")
	omar.decide(t, ctx, asks[1], sdk.SidecarDecisionDeny)
	omar.requireDelivered(t, "after Omar declined")
	next := omar.answer(t, ctx, "The progress bar is back.", sdk.SidecarDecisionApprove, omar.inRun())
	declined := dana.answer(t, ctx, "The progress bar is back.", sdk.SidecarDecisionDeny, dana.inRun())
	dana.requireRecorded(t, ctx, asks[:1], []*userFlSupportAsk{declined})
	omar.requireRecorded(t, ctx, []*userFlSupportAsk{next}, asks[1:])
	dana.account(t, ctx, closing, "the Owner's", []*userFlSupportAsk{declined})
	omar.account(t, ctx, closing, "Omar's", asks[1:])
	names := map[sidecar.Id]string{}
	for i, device := range []*sidecart3.T3Device{owner[0], owner[1], devices[0], devices[1]} {
		names[device.Sidecar().Identity().SidecarId] = []string{"the Owner's laptop", "the Owner's phone", "Omar's laptop", "Omar's phone"}[i]
	}
	return &caseNetwork{
		network: team.T3Network, client: owner[0].Follower().Client(), deviceNames: names, draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		statements: []string{
			"sidecar_admit by the Owner's laptop", "repo_create(directory) by the Owner's laptop", "member_admit by the Owner's laptop",
			"sidecar_admit by the Owner's laptop", "sidecar_admit by Omar's laptop", "repo_create(vault) by the Owner's laptop",
			"repo_create(vault) by Omar's laptop",
		},
	}
}

// The site's languages. Its LANGS is the list a release builds.
var userFlSiteLanguages = []string{"en", "es", "de", "zh", "ru", "ar"}

// What the apps call the switch that TEE only turns off, in each of the site's languages
// (localizations' model_tier_not_private).
var userFlNotPrivate = map[string]string{
	"en": "Not private", "es": "No privado", "de": "Nicht privat", "zh": "不私密", "ru": "Не конфиденциально", "ar": "غير خاص",
}

// What testdata/fl10/visit.mjs says the two pages showed. A browser also opens
// each language by its link; Node only reads what is served.
type userFlSiteVisit struct {
	Bot struct {
		Status int
		Rows   [][]string
	}
	Security struct {
		Status    int
		Languages map[string]*struct {
			Picked [][]string
			Linked [][]string
		}
		Next   string
		Button string
	}
}

// Where your words go, on ur.io's Bot page and on its security page as the
// release builds them (testdata/fl10/stage.sh): who reads what a person sends
// to their own plans and harnesses, and that turning Not private off, the apps'
// name for TEE only, stops it.
func TestE2eUserFl10(t *testing.T) {
	run := newUserVariantRun(t, "FL-10", "node", "headless")
	site := site1Input(t, "UR_FL10_SITE")
	requireLoopbackOnly(t, "FL-10")
	languages := []string{}
	if err := json.Unmarshal(site1Read(t, filepath.Join(site, "languages.json")), &languages); err != nil {
		t.Fatal(err)
	}
	slices.Sort(languages)
	if want := slices.Sorted(slices.Values(userFlSiteLanguages)); !slices.Equal(languages, want) {
		t.Fatalf("ur.io is written in %v, not %v", languages, want)
	}
	const address = "127.0.0.1:8080"
	serveInst20Site(t, site, address, nil)
	requireUserFlReaderTables(t, visitUserFlSite(t, site, run.Variant, address))
	run.Complete()
}

// Has a visitor of its kind read the built site's pages. Without node the test is skipped.
func visitUserFlSite(t *testing.T, site string, variant string, address string) *userFlSiteVisit {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("not run: node, the visitor, is not on this machine: %v", err)
	}
	argv := []string{filepath.Join("testdata", "fl10", "visit.mjs"), variant, address}
	if variant == "headless" {
		argv = append(argv, filepath.Join(site, "node_modules", "playwright", "index.mjs"), site1Input(t, "SIDECAR_CHROMIUM"))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, node, argv...)
	said := &bytes.Buffer{}
	command.Stderr = said
	output, err := command.Output()
	if err != nil {
		t.Fatalf("the visitor of %s: %v\n%s", address, err, said)
	}
	visit := &userFlSiteVisit{}
	if err := json.Unmarshal(output, visit); err != nil {
		t.Fatalf("the visitor of %s said %v: %.2000s", address, err, output)
	}
	return visit
}

// Holds the site's tables to their seven rows and to what each may claim, for a crawler and for a person alike.
func requireUserFlReaderTables(t *testing.T, visit *userFlSiteVisit) {
	t.Helper()
	names := []string{"On your device", "In a TEE", "Direct", "Your own plans", "Your own harnesses", "Web search", "URnetwork"}
	const plans, harnesses = 3, 4
	if visit.Bot.Status != http.StatusOK || visit.Security.Status != http.StatusOK || len(visit.Security.Languages) != len(userFlSiteLanguages) {
		t.Fatalf("the pages answered %d and %d, with the table in %d languages", visit.Bot.Status, visit.Security.Status, len(visit.Security.Languages))
	}
	if visit.Security.Next != "Create a team" || visit.Security.Button != "Create a team" {
		t.Fatalf("the security page's table is followed by %q with the button %q", visit.Security.Next, visit.Security.Button)
	}
	// a table with a row of three words for each of names, and what every language's must hold
	check := func(what string, language string, rows [][]string) {
		t.Helper()
		if len(rows) != len(names) {
			t.Fatalf("%s has %d rows, not %d: %q", what, len(rows), len(names), rows)
		}
		for index, row := range rows {
			if len(row) != 3 || slices.Contains(row, "") {
				t.Fatalf("%s's row %d is %q", what, index+1, row)
			}
			// no row but the first says no one else reads it, in the first's own words
			if 0 < index && (row[2] == rows[0][2] || row[1] == rows[0][1]) {
				t.Errorf("%s's row %q says what On your device says: %q", what, row[0], row)
			}
		}
		for index, readers := range map[int][]string{plans: {"OpenAI", "xAI"}, harnesses: {"Anthropic", "OpenAI", "SpaceXSI", "Google", "GitHub"}} {
			for _, reader := range readers {
				if !strings.Contains(rows[index][2], reader) {
					t.Errorf("%s's row %q does not name %s: %q", what, rows[index][0], reader, rows[index][2])
				}
			}
			if index == plans && strings.Contains(strings.Join(rows[index], " "), "Google") {
				t.Errorf("%s's row %q names Google, whose plan nobody connects (owner decision 1599): %q", what, rows[index][0], rows[index])
			}
			if !strings.Contains(rows[index][1], userFlNotPrivate[language]) {
				t.Errorf("%s's row %q does not say what turning %s off does to it: %q", what, rows[index][0], userFlNotPrivate[language], rows[index][1])
			}
		}
		// no Google AI plan can be connected (owner decision 1599); Google reads only what its own harness is sent
		if offered := userFlGooglePlan.FindString(strings.Join(rows[plans], " ")); offered != "" {
			t.Errorf("%s's row %q offers a plan of Google's, %q: %q", what, rows[plans][0], offered, rows[plans])
		}
	}
	english := func(what string, rows [][]string) {
		t.Helper()
		check(what, "en", rows)
		shown := []string{}
		for index, row := range rows {
			shown = append(shown, row[0])
			if 0 < index && userFlStaysHere.MatchString(strings.Join(row, " ")) {
				t.Errorf("%s's row %q says nothing leaves the device: %q", what, row[0], row)
			}
		}
		if !slices.Equal(shown, names) {
			t.Fatalf("%s lists %q, not %q", what, shown, names)
		}
		if !userFlStaysHere.MatchString(strings.Join(rows[0], " ")) {
			t.Errorf("%s does not say the prompt stays on the device: %q", what, rows[0])
		}
		if !strings.HasSuffix(rows[plans][1], "Turning Not private off stops it.") || !strings.HasSuffix(rows[harnesses][1], "Turning Not private off stops both.") {
			t.Errorf("%s's personal rows do not say that turning Not private off stops them: %q", what, rows[plans:harnesses+1])
		}
	}
	english("the Bot page", visit.Bot.Rows)
	first := map[string]bool{}
	for _, language := range userFlSiteLanguages {
		tables := visit.Security.Languages[language]
		if tables == nil {
			t.Fatalf("the security page has no table in %s", language)
		}
		what := "the security page in " + language
		if language == "en" {
			english(what, tables.Picked)
		} else {
			check(what, language, tables.Picked)
		}
		if tables.Linked != nil && !reflect.DeepEqual(tables.Linked, tables.Picked) {
			t.Errorf("%s shows %q by its link and %q when picked", what, tables.Linked, tables.Picked)
		}
		first[tables.Picked[0][0]] = true
	}
	if len(first) != len(userFlSiteLanguages) {
		t.Errorf("the languages share a table: %v", first)
	}
	if bot, security := visit.Bot.Rows[plans:harnesses+1], visit.Security.Languages["en"].Picked[plans:harnesses+1]; !reflect.DeepEqual(bot, security) {
		t.Errorf("the two pages' personal rows differ: %q, %q", bot, security)
	}
}

// A plan of Google's by its company, its models or its program, in the scripts of the site's languages.
var userFlGooglePlan = regexp.MustCompile(`(?i)google|gemini|antigravity|谷歌|гугл|جوجل|غوغل`)

// What only a model on the device may claim.
var userFlStaysHere = regexp.MustCompile(`(?i)(nothing|never) leaves|(stays|remains) on (your|the) device`)

// The labs' help pages as their own sites serve them, one fake for every host,
// and how the conformance run reads a page's visible text.
type userFlLabPages struct {
	server *httptest.Server
	client *http.Client

	stateLock sync.Mutex
	texts     map[string]string
	reads     map[string]int
}

// A web of the case's own pages, under the hosts' real names, reached over the stand-in's certificate.
func newUserFlLabPages(t testing.TB, texts map[string]string) *userFlLabPages {
	t.Helper()
	self := &userFlLabPages{texts: texts, reads: map[string]int{}}
	self.server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		text, found := func() (string, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			url := "https://" + request.Host + request.URL.Path
			text, found := self.texts[url]
			if found {
				self.reads[url]++
			}
			return text, found
		}()
		if !found {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(writer, "<!doctype html><title>Help</title><main><p>%s</p></main>", html.EscapeString(text))
	}))
	t.Cleanup(self.server.Close)
	self.client = self.server.Client()
	transport := self.client.Transport.(*http.Transport)
	// the server's certificate names example.com, whatever page it stands for
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, self.server.Listener.Addr().String())
	}
	return self
}

// Reads a page the way a tool's fetch does.
func (self *userFlLabPages) read(ctx context.Context, url string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	response, err := self.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s", url, response.Status)
	}
	return html.UnescapeString(userFlPageTag.ReplaceAllString(string(body), " ")), nil
}

var userFlPageTag = regexp.MustCompile(`<[^>]*>`)

// The conformance run reads every page from its lab's own address and passes.
// OpenAI renaming its setting must name both texts that rest on it, with the
// words no longer there, and no other text.
func checkUserFlTrainingPages(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(safetyDisclosureModule(t), "sidecartest", "conformance", "testdata", "training_pages.json"))
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	if err := json.Unmarshal(data, &texts); err != nil {
		t.Fatal(err)
	}
	const setting = "Improve the model for everyone"
	pages := conformance.DefaultTrainingPages()
	urls := map[string]bool{}
	shared := ""
	for _, page := range pages {
		if texts[page.Url] == "" || urls[page.Url] {
			t.Fatalf("absent or duplicate training source %s", page.Url)
		}
		urls[page.Url] = true
		if slices.Contains(page.Words, setting) && slices.Contains(page.TextIds, "harness:codex") && slices.Contains(page.TextIds, "plan:chatgpt") {
			shared = page.Url
		}
	}
	if shared == "" || len(urls) != len(texts) {
		t.Fatal("training sources are incomplete")
	}
	labs := newUserFlLabPages(t, texts)
	review, err := conformance.CheckTrainingPages(t.Context(), pages, labs.read)
	if err != nil {
		t.Fatalf("the labs' pages as last recorded: %v", err)
	}
	for _, id := range []string{"harness:grok", "harness:agy", "plan:chatgpt"} {
		if !slices.ContainsFunc(review, func(p conformance.TrainingPage) bool { return slices.Contains(p.TextIds, id) }) {
			t.Fatalf("%s lost its required manual review", id)
		}
	}
	func() {
		labs.stateLock.Lock()
		defer labs.stateLock.Unlock()
		labs.texts[shared] = strings.ReplaceAll(labs.texts[shared], setting, "renamed setting")
	}()
	_, err = conformance.CheckTrainingPages(t.Context(), pages, labs.read)
	if want := fmt.Sprintf("harness:codex, plan:chatgpt at %s: missing %q", shared, setting); err == nil || err.Error() != want {
		t.Fatalf("the renamed setting is reported as %v, want %s", err, want)
	}
	for url := range urls {
		if labs.reads[url] != 2 {
			t.Errorf("read %s %d times, want once in each run", url, labs.reads[url])
		}
	}
}

const (
	userFl9Accepted = "after Dana accepted Claude Code's text"
	userFl9Revised  = "after Dana accepted Codex's new text"
)

// What each text of a route whose reader is a lab says of the lab's training
// setting, where it is and how it starts, or that there is none (DESIGN-COMPUTE 47.8).
var userFlTrainingFacts = map[string][]string{
	"harness:claude":  {"while \"Help Improve our AI models\" is on, under Settings › Privacy, and keeps them up to 5 years"},
	"harness:codex":   {"while \"Improve the model for everyone\" is on, under ChatGPT's Settings › Data controls, as it is by default on Free, Plus and Pro"},
	"harness:grok":    {"\"Improve the model\", under Settings › Data Controls, its default not stated", "doesn't say where Grok Build's choice is"},
	"harness:agy":     {"Unless you turn off Enable Telemetry, under Antigravity's Settings › Account", "Google doesn't say whether it starts on"},
	"harness:gemini":  {"On Gemini Code Assist Standard or Enterprise, or a paid API key, Google doesn't train", "a free API key's are used to improve Google's products, and people may read them"},
	"harness:copilot": {"unless \"Allow GitHub to use my data for AI model training\" is set to Disabled, in your Copilot settings"},
	"plan:chatgpt":    {"while \"Improve the model for everyone\" is on, under Settings › Data controls, as it is by default", "doesn't say whether that covers apps that use your plan"},
	"plan:grok":       {"\"Improve the model\", under Settings › Data Controls", "doesn't say whether that starts on"},
	// no lab reads for our support: it runs its own models (owner decision 1420, DESIGN-COMPUTE 28.13)
	"support:urnetwork": {"The agent's models are ones that URnetwork runs itself, on its own machines, so what you send goes to no other company for it",
		"Before one ever reads it for us, you are told here and asked again"},
	"inference:saygm": {"may keep or train on what it is sent, as its terms allow"},
}

// The first task to a harness shows its lab's text whole, though the install
// named the company, and only Dana's own yes to that text covers it. Every
// text of a route whose reader is a lab says which setting keeps work out of
// the lab's training, or that the lab doesn't say.
func TestE2eUserFl9(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-9", []string{"hosted"}, userFl9Accepted, userFl9Revised)
	closing := newUserFlRunClose(t, "FL-9")
	requireUserSdkFixture(t)
	checkUserFlTrainingPages(t)
	readers := readUserFlReaders(t)
	// step 3
	settings := []*sidecar.ComputePolicyDisclosure{}
	checked := 0
	for _, entry := range readSafetySettingsDisclosureFixture(t) {
		listed := strings.HasPrefix(entry.Id, "harness:") || strings.HasPrefix(entry.Id, "plan:")
		if listed {
			settings = append(settings, entry)
		}
		words, known := userFlTrainingFacts[entry.Id]
		if listed && !known {
			t.Errorf("%s is read by a lab and no training fact of it is checked", entry.Id)
		}
		text := strings.Join(entry.English().Exposed, "\n")
		for _, word := range words {
			if !strings.Contains(text, word) {
				t.Errorf("%s omitted %s", entry.Id, word)
			}
		}
		if known {
			checked++
		}
	}
	if checked != len(userFlTrainingFacts) || t.Failed() {
		t.Fatalf("the static check read %d of %d texts", checked, len(userFlTrainingFacts))
	}

	runUserFlStackWith(t, closing, settings, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		refusedTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		models := map[string]string{userFlClaude: "opus 5.5", userFlCodex: userFlCodexModel}
		phone.app.SetDisclosureLocale("en")

		// Her phone's Settings and its terminal list one state of one text, and her laptop's terminal follows.
		listed := func(id string, state string) *sidecar.ComputeDisclosureView {
			t.Helper()
			view := safetyRouteView(t, phone.app, id)
			lists := func(cli *userGatewayCli) (bool, string) {
				t.Helper()
				stdout, stderr, err := runUserFlScript(ctx, cli, "disclosures")
				if err != nil {
					t.Fatalf("ur disclosures: %v\n%s", err, stderr)
				}
				lines := strings.Split(stdout, "\n")
				at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, id+"  ") })
				return 0 <= at && strings.HasPrefix(lines[at], fmt.Sprintf("%s  version %d  ", id, view.Version)) &&
					strings.HasSuffix(lines[at], "  "+state) && lines[at+1] == "    "+view.Summary, stdout
			}
			if held, stdout := lists(phone.cli); !held {
				t.Fatalf("the phone's ur disclosures does not list %s version %d as %q over its summary:\n%s", id, view.Version, state, stdout)
			}
			awaitUserHelp(t, ctx, "the laptop's ur disclosures lists "+id+" as "+state, func() bool {
				held, _ := lists(laptop.cli)
				return held
			})
			return view
		}

		// step 2: the installs named each company, and acknowledged nothing.
		for binary, shown := range stack.installs {
			if !strings.Contains(shown, readers[binary].line()+"\n") {
				t.Fatalf("ur install %s left out its reader line:\n%s", binary, shown)
			}
		}
		for _, entry := range settings {
			shown := listed(entry.Id, "not acknowledged")
			if !shown.Asks || shown.Covered || shown.Acknowledged != 0 || shown.Version != entry.Version || shown.Label != sidecar.ComputeLabelNone ||
				!slices.Equal(shown.Exposed, entry.English().Exposed) {
				t.Fatalf("Settings shows another text than the policy's %s, or one already acknowledged: %+v", entry.Id, shown)
			}
			if binary, harness := strings.CutPrefix(entry.Id, "harness:"); harness && !strings.Contains(strings.Join(shown.Exposed, "\n"),
				readers[binary].harness+" also reads your files, mail and history through ur's tools whenever it asks for them") {
				t.Errorf("%s lost what the harness reads through ur", entry.Id)
			}
		}

		// step 1: the first task asks under the whole text, and without her yes no session gets it.
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		offers := phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		const accept = "Accept this disclosure for your account? "
		question := func(view *sidecar.ComputeDisclosureView) string {
			return fmt.Sprintf("%s  v%d  ", view.Id, view.Version)
		}
		decline := func(binary string) {
			t.Helper()
			view := safetyRouteView(t, phone.app, "harness:"+binary)
			ended := phone.cli.converse(ctx, []userFlAnswer{{question: question(view), reply: "n"}}, userFlRunArgs(models[binary], refusedTask)...)
			if ended.err == nil || !strings.Contains(ended.output, view.TerminalText()) || strings.Count(ended.output, accept) != 1 ||
				!strings.Contains(ended.output, "disclosure_required") || strings.Contains(ended.output, "Send a task to") {
				t.Fatalf("the first task to %s did not stop at its whole text: %v\n%s", binary, ended.err, ended.output)
			}
			what := fmt.Sprintf("ur run to %s under version %d", binary, view.Version)
			closing.Screens().Showed("phone", what, ended.output)
			closing.Screens().Says("phone", what, view.TerminalText(), "disclosure_required")
			if after := safetyRouteView(t, phone.app, view.Id); after.Acknowledged != view.Acknowledged || after.Covered {
				t.Fatalf("%s was acknowledged without Dana's yes", view.Id)
			}
		}
		for _, binary := range []string{userFlClaude, userFlCodex} {
			decline(binary)
		}
		// A window closed at the question is no yes either.
		window := openUserFlCommand(t, ctx, phone.cli, userFlRunArgs(models[userFlCodex], refusedTask)...)
		window.await(t, accept)
		window.kill()
		// Nor does her app send a task whose text she has not accepted.
		held := userFlOfferOf(t, offers, userFlClaudeSession)
		if held.Disclosure == nil || held.Disclosure.Acknowledged {
			t.Fatalf("the app offers Claude Code as if its text were accepted: %+v", held)
		}
		request, err := json.Marshal(map[string]string{"offer": held.Id, "task": refusedTask, "when_busy": "queue"})
		if err != nil {
			t.Fatal(err)
		}
		if answer, err := phone.app.HarnessRuns().Start(string(request)); err == nil || !strings.Contains(err.Error(), "disclosure_required") {
			t.Fatalf("the app sent a task with Claude Code's text unread: %q, %v", answer, err)
		}
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a declined text opened %d runs", len(cards))
		}
		for _, id := range []string{"harness:claude", "harness:codex"} {
			listed(id, "not acknowledged")
		}

		// She accepts one text at the task and the other in the app, and each covers its own harness alone.
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		view := safetyRouteView(t, phone.app, "harness:claude")
		runs := []userFlCard{phone.runInSession(t, ctx, claude, models[userFlClaude], startedTask, userFlAnswer{question: question(view), reply: "y"}, send)}
		if shown := listed("harness:claude", "acknowledged"); shown.Acknowledged != shown.Version || !shown.Covered {
			t.Fatalf("Dana's yes to Claude Code's text was not kept: %+v", shown)
		}
		listed("harness:codex", "not acknowledged")
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.store, userFl9Accepted, phone.device, vaultId, path)
		if err := phone.app.AckDisclosure("harness:codex"); err != nil {
			t.Fatal(err)
		}
		listed("harness:codex", "acknowledged")
		runs = append(runs, phone.runInSession(t, ctx, codex, models[userFlCodex], "check the test in Codex", send))

		// Also: OpenAI's default changes, so a new version with no grace, and Dana's next task to Codex asks again.
		const now = "which starts off in this private fixture"
		codexView := safetyRouteView(t, phone.app, "harness:codex")
		republishUserFlPolicy(t, ctx, stack.world, func(policy *sidecar.ComputePolicy) {
			notice := policy.Disclosure("harness:codex")
			notice.Version, notice.GraceDays, notice.SinceMs = codexView.Version+1, 0, stack.world.clock.Now().UnixMilli()
			for i, fact := range notice.English().Exposed {
				notice.English().Exposed[i] = strings.ReplaceAll(fact, "as it is by default on Free, Plus and Pro", now)
			}
		}, phone.device, laptop.device)
		changed := listed("harness:codex", fmt.Sprintf("acknowledged at version %d only  changed", codexView.Version))
		if changed.Covered || changed.GraceDays != 0 || changed.Version != codexView.Version+1 || !strings.Contains(changed.TerminalText(), now) {
			t.Fatalf("the new default did not require immediate review: %+v", changed)
		}
		decline(userFlCodex)
		runs = append(runs, phone.runInSession(t, ctx, claude, models[userFlClaude], "check the test once more", send))

		// This time she accepts it by its name.
		terminal := openUserFlCommand(t, ctx, phone.cli, "disclosures", "ack", "harness:codex")
		if text := terminal.await(t, "or anything else for Not now: "); !strings.Contains(text, changed.TerminalText()) {
			t.Fatalf("ur disclosures ack did not show the whole text:\n%s", text)
		}
		terminal.answer(t, sidecar.HarnessDisclosureAcknowledgment)
		if text, err := terminal.finish(t); err != nil || !strings.Contains(text, fmt.Sprintf("acknowledged harness:codex version %d\n", changed.Version)) {
			t.Fatalf("ur disclosures ack harness:codex: %v\n%s", err, text)
		}
		listed("harness:codex", "acknowledged")
		qualification.at(t, ctx, stack.store, userFl9Revised, phone.device, vaultId, path)
		runs = append(runs, phone.runInSession(t, ctx, codex, models[userFlCodex], "check it in Codex once more", send))

		ids := []string{}
		for _, run := range runs {
			ids = append(ids, run.Id)
			closing.Effects().Did(userFlRunEffect, run.Id)
		}
		stack.member.checkOrigins(t, ctx, ids...)
		requireUserFlBrokerIdle(t, stack.world)
		for _, session := range []*userFlSession{claude, codex} {
			session.close(t)
			if strings.Contains(session.transcript(t), refusedTask) {
				t.Fatalf("%s holds a task whose text Dana declined", session.binary)
			}
		}
		claude.show(t, closing, startedTask)
		closing.finish(ctx, t)
	})
	qualification.complete()
}
