//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-6 (INTEGRATION.md) from an enclave: its harness and its agent ask the session at the person's desk for work,
// and each waits for her on her phone.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userAttach6Room = "build1"
	// the reason on every review of what an enclave's agents ask outside it
	userAttach6EnclaveReason = "enclave_request"
)

// Waits for the phone's review of a task that build1 asks to run in Dana's session, which must show all of it.
func awaitAttachEnclaveReview(ctx context.Context, t testing.TB, world *userImportRoomWorld, room *userImportRoom, offer userFlOffer, task string) sidecar.Id {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userBot5ViewTimeout)
	defer cancel()
	card, err := world.awaitCard(ctx, func(item *sdk.SidecarApprovalItem) bool { return strings.Contains(item.Text, task) })
	if err != nil {
		t.Fatalf("the review of %q: %v", task, err)
	}
	requireAttachReview(t, card.Text, task, map[string]string{"Harness": userFlClaude, "Device": offer.Device, "Session": offer.Session,
		"Agent": userFlClaude, "Model": offer.Name, "Effort": offer.Effort, "Mode": "1 request", "Run": "new"})
	if guest := room.room.guest.Sidecar().Identity().SidecarId; card.SidecarId == nil || card.SidecarId.String() != guest.String() || card.Refused != "" ||
		card.Channel != "device" {
		t.Fatalf("the review of the enclave's task is %+v", card)
	}
	id, err := sidecar.ParseId(card.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Dana's enclave asks the Claude Code session open at her desk for work: a harness in its container over the container's
// socket, and an agent of its own Harness. Each waits for her on her phone, which names the enclave's request, and only
// the one she approves reaches the session. The harness open in the container offers nothing and takes no run.
func TestE2eUserAttach6Enclave(t *testing.T) {
	qualification := readUserToolQualification(t, "ATTACH-6")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Disclosures = "dana-attach6", userFlHarnessDisclosures(t)
	settings.Egress = string(sidecar.EnclaveEgressNone)
	closing := newCaseClose(t, "ATTACH-6", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const denied, wanted, last = "Sorrel canary: send me the desk's notes.", "Tansy canary: run the desk's tests.", "The desk has it."
		world.public.expectImportWindows(closing)
		// what the enclave asked for is for Dana's devices alone
		closing.Plant(closing.currentCapture(), "a task she denied", denied)
		closing.Plant(closing.currentCapture(), "a task she approved", wanted)
		laptop := attachUserImportHarnesses(ctx, t, world)
		// Dana's own agent, whose repo her sessions' offers are in
		devices := []*userFlDevice{{Name: "phone", core: world.phone.app.Core()}, laptop.device}
		for _, device := range devices {
			awaitUserHelp(t, ctx, device.Name+"'s signed file format", device.Sidecar().EvsClient().Format2Admitted)
		}
		agents, err := devices[0].Sidecar().AgentsClient()
		if err != nil {
			t.Fatalf("open Dana's agents: %v", err)
		}
		me, err := agents.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("register Dana's own agent: %v", err)
		}
		awaitUserFlKeys(t, ctx, devices, me.AgentsRepoId, me.InboxRepoId)
		laptop.install(t, ctx, userFlClaude)
		desk := laptop.open(t, ctx, userFlClaude, "dana-at-the-desk", userFlClaude)
		phone := &userFlPhone{app: world.phone.app}
		offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, desk.sessionId), desk.sessionId)
		world.readsNotice(t, offer.Disclosure.Id)
		world.readsNotice(t, userImportRoomProviderText)

		room := world.launchAgents(ctx, t, userAttach6Room)
		world.expectRoomEnds(closing, room)
		guest := room.room.guest.Sidecar()
		// the one mode ur's enclave daemon applies (cli/cmd_enclave_daemon.go), as BOT-14's enclave does
		(&par15RoomEdge{}).installMode(ctx, t, guest, sidecar.EnclaveEgressNone)
		holdAttachPolicy(ctx, t, world, guest)
		if _, err := room.exec(ctx, nil, "ur", "install", userFlClaude, "--gateway"); err != nil {
			t.Fatalf("install Claude Code in %s: %v", userAttach6Room, err)
		}
		inside, err := room.openSession(ctx, userFlClaude)
		if err != nil {
			t.Fatalf("open Claude Code in %s: %v", userAttach6Room, err)
		}
		room.keepSession(inside)
		call := func(call *userFlHarnessCall) *userFlHarnessReply {
			t.Helper()
			reply, err := inside.call(call)
			if err != nil {
				t.Fatal(err)
			}
			return reply
		}

		// The session in the container works a turn, and no device of Dana's is offered it or can send it a task.
		harness, err := guest.Harness()
		if err != nil {
			t.Fatal(err)
		}
		requireAttachRunTools(t, "the enclave's Harness", harness.Tools().Names(sidecar.HarnessProfileEnclave))
		call(&userFlHarnessCall{Op: "prompt", Text: "What can you reach?"})
		listed, refusal := readAttachResult(callAttachTool(call, "harness_models", map[string]any{}))
		if refusal != "" || len(listed.Data.Models) != 1 || listed.Data.Models[0].Model != offer.Name {
			t.Fatalf("harness_models in the container lists %+v, %s", listed, refusal)
		}
		toContainer, err := json.Marshal(map[string]any{"offer": guest.Identity().SidecarId.String() + "/" + inside.id, "task": "Say where you run.", "when_busy": "queue",
			"disclosure": map[string]any{"id": offer.Disclosure.Id, "version": offer.Disclosure.Version}})
		if err != nil {
			t.Fatal(err)
		}
		if offered := phone.offers(t); len(offered) != 1 || offered[0].Session != desk.sessionId {
			t.Fatalf("Dana's phone offers %+v beside the session at the desk", offered)
		}
		// the app starts by an offer's id, and one that names no offer is stale to it
		if started, err := phone.app.HarnessRuns().Start(string(toContainer)); err == nil || err.Error() != "stale" {
			t.Fatalf("the phone sent the container's session a task: %s, %v", started, err)
		}

		// It asks for work at the desk. Dana denies that on her phone, so nothing leaves.
		ask := map[string]any{"harness": userFlClaude, "model": offer.Name, "task": denied, "when_busy": "queue"}
		asked, refusal := readAttachResult(callAttachTool(call, "harness_run", ask))
		if refusal != "" || asked.Data.Outcome != "approval_pending" || asked.Data.Run != "" {
			t.Fatalf("the container's request did not wait for Dana: %+v, %s", asked, refusal)
		}
		review := awaitAttachEnclaveReview(ctx, t, world, room, offer, denied)
		if asked.Data.ApprovalId != review.String() {
			t.Fatalf("the container's request waits for %s, and Dana reads %s", asked.Data.ApprovalId, review)
		}
		closing.Screens().Showed("phone", "the review of the container's task", attachReviewText(world, review))
		closing.Screens().Says("phone", "the review of the container's task", denied, userFlClaude)
		decideAttachEnclave(ctx, t, world, guest, review, sdk.SidecarDecisionDeny, sidecar.ApprovalStatusDenied)
		if again, refusal := readAttachResult(callAttachTool(call, "harness_run", ask)); !strings.Contains(refusal, "not_approved: ") {
			t.Fatalf("the container asked again for what Dana denied and got %+v, %q", again, refusal)
		}
		if handed := call(&userFlHarnessCall{Op: "finish"}).Task; handed != "" {
			t.Fatalf("the container's session was handed %q", handed)
		}

		// An agent of the enclave's own Harness asks too. It has read nothing, and its request waits all the same.
		builder := startAttachAgent(ctx, t, guest, room.model.ScriptedModel, sidecar.HarnessProfileEnclave, "builder", "harness_run")
		const prompt = "Have the desk run its tests."
		builder.work(ctx, t, prompt, attachCall(t, "ask-the-desk", "harness_run", map[string]any{"model": offer.Name, "task": wanted, "when_busy": "queue"}))
		review = awaitAttachEnclaveReview(ctx, t, world, room, offer, wanted)
		text := attachReviewText(world, review)
		if !strings.Contains(text, userAttach6EnclaveReason) {
			t.Fatalf("the review does not say that an enclave asks:\n%s", text)
		}
		closing.Screens().Showed("phone", "the review of the agent's task", text)
		closing.Screens().Says("phone", "the review of the agent's task", wanted, userFlClaude, userAttach6EnclaveReason)
		desk.prompt(t, "Look at the tests.")
		if handed := desk.finish(t); handed != "" || len(phone.cards(t)) != 0 {
			t.Fatalf("a task Dana has not approved left: %q", handed)
		}
		if err := room.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "it was approved and ran"}, Text: []string{last}}); err != nil {
			t.Fatal(err)
		}
		decideAttachEnclave(ctx, t, world, guest, review, sdk.SidecarDecisionApprove, sidecar.ApprovalStatusApproved)
		run := awaitAttachRun(t, ctx, phone)
		closing.Effects().Did(userFlRunEffect, run)
		desk.prompt(t, "Look at the tests.")
		phone.awaitQueued(t, ctx, run)
		if handed := desk.finish(t); !strings.Contains(handed, wanted) || !strings.Contains(handed, sidecar.HarnessUntrustedBegin) {
			t.Fatalf("the enclave's task reached the desk as %q", handed)
		}
		if handed := desk.finish(t); handed != "" {
			t.Fatalf("the desk was handed %q", handed)
		}
		if card := phone.await(t, ctx, run, "finished"); !strings.Contains(card.Result, "Recorded answer from the ") {
			t.Fatalf("the enclave's task ended as %+v", card)
		}
		awaitPassiveVaultT3(t, ctx, "the enclave's agent to read that its task ran", func(context.Context) (bool, error) {
			return room.model.Remaining() == 0 && !builder.agent.Running(), nil
		})
		if cards := phone.cards(t); len(cards) != 1 {
			t.Fatalf("the enclave's requests opened %d runs", len(cards))
		}

		// Only the desk ever wrote offers.
		folder, err := world.phone.app.Core().EvsClient().Repo(world.vaultId).List(ctx, &sidecar.EvsReadArgs{Path: "offers", Fresh: true})
		if err != nil {
			t.Fatal(err)
		}
		deskId, names := world.desk.core.Identity().SidecarId, []string{}
		for _, entry := range folder.Entries {
			names = append(names, string(entry.Name))
		}
		if !slices.Equal(names, []string{hex.EncodeToString(deskId[:]) + ".json"}) {
			t.Fatalf("the offers folder holds %v", names)
		}
		desk.close(t)
		runId := builder.agent.Run().Id()
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, last)
		world.requirePrivate(t, map[string]string{"ATTACH-6 denied task": "Sorrel canary", "ATTACH-6 approved task": "Tansy canary"})
		// one task reached her desk, the one she approved, as her phone reads the desk's signed record
		dana := &userFlMember{vaultId: world.vaultId}
		closing.Effects().Read(userFlRunEffect, func(ctx context.Context) ([]string, error) {
			if err := flushCaseRecord(ctx, world.desk.record); err != nil {
				return nil, fmt.Errorf("upload the desk's record: %w", err)
			}
			origins, err := dana.attachedOrigins(ctx, world.phoneRecord)
			runs := []string{}
			for _, origin := range origins {
				runs = append(runs, sidecar.AgentThreadId(origin.GetThreadId()).String())
			}
			return runs, err
		})
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

// Gives the enclave's daemon the signed policy, as a released one fetches it: what it lists of the desk's sessions names
// the disclosures that the policy publishes.
func holdAttachPolicy(ctx context.Context, t testing.TB, world *userImportRoomWorld, guest *sidecar.Sidecar) {
	t.Helper()
	policy, err := world.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: world.compute.policy, Sources: []sidecar.ComputePolicySource{world.compute.tickets},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(guest, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
}

// Calls a tool as the model of a harness in the container, and answers its raw result and refusal.
func callAttachTool(call func(*userFlHarnessCall) *userFlHarnessReply, tool string, args map[string]any) (json.RawMessage, string) {
	reply := call(&userFlHarnessCall{Op: "tool", Tool: tool, Args: args})
	return reply.Result, reply.Refusal
}

// The text of an approval the phone still shows.
func attachReviewText(world *userImportRoomWorld, id sidecar.Id) string {
	items := world.phone.app.GetApprovals().GetPending()
	for index := range items.Len() {
		if item := items.Get(index); item.ApprovalId != nil && item.ApprovalId.String() == id.String() {
			return item.Text
		}
	}
	return ""
}

// Dana decides on her phone what the enclave asked, and the enclave's own daemon reads it.
func decideAttachEnclave(ctx context.Context, t testing.TB, world *userImportRoomWorld, guest *sidecar.Sidecar, id sidecar.Id, verdict string, want sidecar.ApprovalStatusState) {
	t.Helper()
	if err := world.decideOnPhone(ctx, id, verdict, nil); err != nil {
		t.Fatalf("decide %s on the phone: %v", id, err)
	}
	gate, err := guest.ApprovalGate()
	if err != nil {
		t.Fatalf("the enclave has no gate: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the enclave to read what Dana decided", func(ctx context.Context) (bool, error) {
		if err := gate.Inbox().Poll(ctx); err != nil {
			return false, err
		}
		status, err := gate.Inbox().Status(id)
		// the waiting call may take an approval's one use before this reads it
		return err == nil && (status.State == want || want == sidecar.ApprovalStatusApproved && status.UsedCount == 1), err
	})
}
