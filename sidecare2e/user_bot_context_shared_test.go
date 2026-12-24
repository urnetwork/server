//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-4's two harnesses on one session: Dana's desktop holds the conversation, and her phone joins it there instead of
// taking a second copy. The way between them is BOT-5's (user_bot_remote_link_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	bot4SharedPhonePrompt = "Add the lighting check to it."
	bot4SharedPhoneReply  = "The lighting check is on the list."
	bot4SharedDeskPrompt  = "And the sound check."
	bot4SharedDeskReply   = "The sound check is on the list too."
)

// Dana's phone lists the conversation her desktop holds, cannot take it over while it is held, and joins it. Each
// device's words run on the desktop, in the one session, and both devices show both turns in the same order. The joined
// phone prompts and nothing more, and its view ends with the desktop's hold.
func TestE2eUserBot4Shared(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", "hosted")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBot4Model(t, false,
			userBot4Turn(bot4DeskModel, bot4FirstPrompt, bot4FirstAnswer),
			userBot4Turn(bot4DeskModel, bot4SharedPhonePrompt, bot4SharedPhoneReply),
			userBot4Turn(bot4DeskModel, bot4SharedDeskPrompt, bot4SharedDeskReply),
		)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-shared", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's desktop", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted vault storage: %v", err)
		}
		desktop := network.Owner()
		core := desktop.Sidecar()
		desktopId := core.Identity().SidecarId
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		vaultId := awaitWorldMemberVault(ctx, t, desktop.Follower(), desktop.MemberId)
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		record := prepareUserBotFileRecord(ctx, t, core)

		phoneCore := phone.app.Core()
		phoneId := phoneCore.Identity().SidecarId
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		vaultKey, err := desktop.Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil {
			t.Fatal(err)
		}
		userBot4AwaitVaultGeneration(ctx, t, phoneCore, phoneId, vaultId, vaultKey)
		prepareUserBotFileRecord(ctx, t, phoneCore)
		// the phone could run the conversation itself, and its model hears nothing of it
		phoneModel := newUserBot4Model(t, true)
		userBot4Harness(t, phoneCore, phoneModel)

		harness := userBot4Harness(t, core, model)
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-at-desk", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, bot4FirstPrompt)
		userBot4Flush(ctx, t, record)
		runId, agentId := agent.Run().Id(), agent.Id().String()

		registerUserBot5DaemonKey(ctx, t, core)
		link := newUserBot5Link(ctx, t, core)
		device := newUserBot5Device(ctx, t, phone.app, desktopId)
		phoneCore.UseDeviceSshDialForTest(t, link.dial(phoneId))
		syncUserBot5(ctx, t, core, phoneCore)

		userBot4HeldByDesktop(ctx, t, device.view, &sidecar.SessionContinueSpec{RunId: runId, Name: "dana-on-the-train", Model: bot4PhoneModel}, desktopId)
		if joined, err := device.view.Join(device.harness, sidecar.NewId().String()); err == nil {
			t.Fatalf("the phone joined a session the desktop does not hold: %q", joined)
		}
		joined, err := device.view.Join(device.harness, runId.String())
		if err != nil || joined != agentId {
			t.Fatalf("join the desktop's conversation from the phone: %q, %v", joined, err)
		}
		// the conversation went on before this view, and its earlier turns are in the vault: it watches from the next event
		if err := device.view.Watch(device.harness, "{}"); err != nil {
			t.Fatalf("watch the desktop's conversation: %v", err)
		}
		device.awaitState(ctx, t, sidecar.HarnessAttachAttached)

		// a chaos run loses evs's answer to a push of what the two devices' turns leave in the vault
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, vaultId))
		if err := device.view.Prompt(agentId, bot4SharedPhonePrompt); err != nil {
			t.Fatalf("prompt the shared conversation from the phone: %v", err)
		}
		awaitUserBot4Shown(ctx, t, device, bot4SharedPhoneReply)
		userBot4Idle(ctx, t, agent)
		userBot4Prompt(ctx, t, agent, bot4SharedDeskPrompt)
		shown := awaitUserBot4Shown(ctx, t, device, bot4SharedDeskReply)
		if first := slices.IndexFunc(shown, func(line string) bool { return strings.Contains(line, bot4SharedPhoneReply) }); first < 0 ||
			slices.IndexFunc(shown, func(line string) bool { return strings.Contains(line, bot4SharedDeskReply) }) < first {
			t.Fatal("the phone does not show the two devices' turns in the session's order")
		}
		calls := userBot4ModelCalls(t, "the shared conversation", model, 3)
		userBot4Flush(ctx, t, record)
		disturbed()
		if len(calls) != 3 || agent.Run().Tainted() {
			t.Fatalf("the desktop ran %d turns, tainted %t: Dana's own phone is no outside source", len(calls), agent.Run().Tainted())
		}
		view, rebuilt := userBot4Rebuild(ctx, t, userBot4Record(t, phoneCore), vaultId, runId, desktopId, bot4DeskModel, 3)
		userBot4AnswerNode(t, view, bot4SharedDeskReply)
		userBot4CallContains(t, rebuilt[2], []string{bot4FirstAnswer, bot4SharedPhonePrompt, bot4SharedPhoneReply, bot4SharedDeskPrompt}, nil)

		// a joined view adds words, and none of the desktop's controls
		for name, control := range map[string]func() error{
			"steer":     func() error { return device.view.Steer(agentId, "Stop there.") },
			"follow up": func() error { return device.view.FollowUp(agentId, "Then print it.") },
			"set model": func() error { return device.view.SetModel(agentId, bot4PhoneModel) },
			"close":     func() error { return device.view.Close(agentId) },
			"attach":    func() error { _, err := device.view.Attach(device.harness, runId.String()); return err },
		} {
			if err := control(); err == nil {
				t.Fatalf("the joined phone could %s", name)
			}
		}
		if held, ok := harness.Agent(agent.Id()); !ok || held.Run().Id() != runId || agent.Running() {
			t.Fatal("the joined phone changed the desktop's conversation")
		}
		// still one conversation, held by the one device
		if run := userBot4OnlyRun(t, device.view, runId); run.Open || !run.ClaimKnown || !slices.Equal(run.ClaimedBy, []string{device.harness}) {
			t.Fatalf("the phone's list of the shared conversation: %+v", run)
		}

		agent.Close()
		awaitPassiveVaultT3(t, ctx, "the desktop's release in the phone's list", func(context.Context) (bool, error) {
			run := userBot4OnlyRun(t, device.view, runId)
			return run.ClaimKnown && len(run.ClaimedBy) == 0, nil
		})
		if err := device.view.Prompt(agentId, "Are you there?"); err == nil {
			t.Fatal("the joined view outlived the desktop's hold")
		}
		userBot4ModelCalls(t, "the closed conversation", model, 3)
		userBot4ModelCalls(t, "the phone's own model", phoneModel, 0)
		const said = "turn of the shared conversation"
		effects := closing.Effects()
		for _, answer := range []string{bot4FirstAnswer, bot4SharedPhoneReply, bot4SharedDeskReply} {
			effects.Did(said, answer)
		}
		for _, refused := range []string{"Stop there.", "Then print it.", "Are you there?"} {
			effects.Refused(said, refused)
		}
		effects.Read(said, func(context.Context) ([]string, error) {
			turns := []string{}
			for _, call := range model.Calls() {
				last := userBot4LastModelMessage(call).Text()
				switch {
				case strings.Contains(last, bot4FirstPrompt):
					turns = append(turns, bot4FirstAnswer)
				case strings.Contains(last, bot4SharedPhonePrompt):
					turns = append(turns, bot4SharedPhoneReply)
				case strings.Contains(last, bot4SharedDeskPrompt):
					turns = append(turns, bot4SharedDeskReply)
				default:
					turns = append(turns, last)
				}
			}
			return turns, nil
		})
		showUserBotOutput(closing, "phone", "the shared conversation", strings.Join(shown, "\n"), bot4SharedPhoneReply, bot4SharedDeskReply)
		plantUserBotWords(closing, map[string][]string{
			"a prompt": {bot4SharedPhonePrompt, bot4SharedDeskPrompt}, "an answer": {bot4SharedPhoneReply, bot4SharedDeskReply},
		})
		expectUserBotNetwork(closing, network, []string{bot4SharedPhonePrompt, bot4SharedDeskPrompt, bot4SharedPhoneReply, bot4SharedDeskReply},
			map[sidecar.Id]string{desktopId: "desktop", phoneId: "phone"}, "sidecar_admit by desktop",
			"repo_create(agents) by desktop", "repo_create(agent) by desktop", "key_register by desktop", "key_register by phone")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The one conversation the phone lists.
func userBot4OnlyRun(t testing.TB, view *sdk.SidecarHarness, runId sidecar.Id) *sidecar.SessionRunSize {
	t.Helper()
	sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return view.Runs("{}") })
	if len(sizes.Runs) != 1 || sizes.Runs[0].RunId != runId {
		t.Fatalf("the phone lists %d conversations, not the one shared", len(sizes.Runs))
	}
	return sizes.Runs[0]
}

// Waits until device has shown text in the end of one of the agent's messages, and returns every message it has shown.
func awaitUserBot4Shown(ctx context.Context, t testing.TB, device *userBot5Device, text string) []string {
	t.Helper()
	var shown []string
	device.await(ctx, t, "the phone to show "+text, func(events []*sidecar.HarnessEvent, _ []string) bool {
		shown = shown[:0]
		for _, event := range events {
			if event.Type != sidecar.HarnessEventMessageEnd {
				continue
			}
			line, err := json.Marshal(event)
			if err != nil {
				return false
			}
			shown = append(shown, string(line))
		}
		return slices.ContainsFunc(shown, func(line string) bool { return strings.Contains(line, text) })
	})
	return slices.Clone(shown)
}
