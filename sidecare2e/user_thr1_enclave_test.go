//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-1's Also: a question an agent in Dana's enclave ended its run with is in her review on each of her devices, and
// says which enclave it is from.

package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Also. The enclave's agent asks and its run ends. Her phone, her laptop and ur threads show the question with the
// enclave's name, and her answer over the enclave's link closes it.
func TestE2eUserThr1Enclave(t *testing.T) {
	qualification := readUserToolQualification(t, "THR-1")
	closing := newCaseClose(t, "THR-1", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld = func(world *WorldSettings) {
		// what evs has yet to purge as it stops, over a minute's wait, is nothing this case reads
		world.EvsPurgeDrainTimeout = time.Second
		closing.join(world)
	}
	settings.Name, settings.Measured = "dana-thr1", newUserTeeEnclaves(t)
	settings.Egress = string(sidecar.EnclaveEgressNone)
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const name, prompt, last = "harbor", "Quince-canary: tidy up the release notes.", "Medlar-canary: I tidy 2.3 then."
		world.public.expectImportWindows(closing)
		world.readsNotice(t, userImportRoomProviderText)
		// an enclave's agent files its card in her agents repo, which only an untagged device of hers can make
		world.registerAgents(ctx, t)
		room := world.launchAgents(ctx, t, name)
		settings.Measured.measure(ctx, t, world, room)
		core, model := room.room.guest.Sidecar(), room.model.ScriptedModel
		// the one mode ur's enclave daemon applies (cli/cmd_enclave_daemon.go), without which its Harness starts no agent
		(&par15RoomEdge{}).installMode(ctx, t, core, sidecar.EnclaveEgressNone)
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		app := world.phone.app
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: app.Core().Identity().SidecarId, enclave: core.Identity().SidecarId}
		app.Core().UseEnclaveSshDialForTest(t, relay.dial)
		// her laptop knows her enclaves too, as ur's daemon does (cli/bridge_device_ssh.go)
		desk := world.desk.core
		deskRelay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.Identity().SidecarId, enclave: core.Identity().SidecarId}
		desk.UseEnclaveSshDialForTest(t, deskRelay.dial)
		phone := newUserBot5Device(ctx, t, app, sidecar.Id{})
		phone.harness = "enclave:" + name
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("manage %s from the phone: %v, link states %v, relayed %s", phone.harness, err, phone.shown(), relay.told())
		}
		agentId, err := phone.view.Launch(phone.harness, userBot4Json(t, map[string]any{
			"name": "notes", "model": userImportRoomModelName, "instructions": "Tidy what you are asked to.",
		}))
		if err != nil {
			t.Fatalf("start an agent in %s from the phone: %v, relayed %s\nthe enclave logged:\n%s", phone.harness, err, relay.told(), userTeeHarnessLog(world, room))
		}
		phone.watch(ctx, t, agentId)
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		runId := userBot4Agent(t, harness, agentId).Run().Id()

		release := &userParQuestion{header: "Release", text: "Which release does the quince orchard ship?", choices: []string{"2.4", "2.3"}}
		if err := model.Script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: []*computetest.ScriptedToolCall{release.call(t, "ask-release")}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "ask-release"}, Text: []string{"I go on once you pick."}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: release.answered(1)}, Text: []string{last}}); err != nil {
			t.Fatal(err)
		}
		// the enclave hears no answer to a push of its run, the question or her answer to it, and pushes it again
		disturbed := qualification.disturb(t, world.World, userLostPush(qualification.nth(3), world.vaultId))
		if err := phone.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		var request *sidecar.HarnessQuestionRequest
		phone.await(ctx, t, "the enclave's question and its run's end", func(events []*sidecar.HarnessEvent, _ []string) bool {
			for _, event := range events {
				if question := event.Question(); question != nil {
					request = question
				}
			}
			return request != nil && slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
		})

		shown := func(where string, app *sdk.Sidecar, group string) *sidecar.ThreadReviewRow {
			t.Helper()
			review := awaitThrLeft(ctx, t, app, "the enclave's question on "+where, func(review *sidecar.ThreadReview) bool {
				return thrReviewRow(review, group, release.text) != nil
			})
			row := thrReviewRow(review, group, release.text)
			if row.Kind != "question" || !strings.HasSuffix(row.Source, " in the enclave "+name) {
				t.Errorf("%s shows the enclave's question as %+v", where, row)
			}
			if waits := map[string]int{"waiting": 1}[group]; review.Questions != waits {
				t.Errorf("%s counts %s with the question under %s", where, thrReviewCounts(review), group)
			}
			return row
		}
		onPhone, onLaptop := shown("the phone", app, "waiting"), shown("the laptop", world.desk.app, "waiting")
		if onPhone.Source != onLaptop.Source {
			t.Errorf("the phone says %q and the laptop %q", onPhone.Source, onLaptop.Source)
		}
		if printed := world.desk.mustRun(ctx, "threads"); strings.Count(printed, release.text) != 1 || !strings.Contains(printed, " in the enclave "+name) {
			t.Errorf("ur threads prints\n%s", printed)
		}

		if err := phone.view.RespondQuestion(agentId, runId.String(), userBot14Answer(t, request, sidecar.HarnessQuestionAnswer{Question: 0, Choices: []int{1}})); err != nil {
			t.Fatalf("answer the enclave's question on the phone: %v", err)
		}
		phone.await(ctx, t, "the agent's answer", func(events []*sidecar.HarnessEvent, _ []string) bool {
			return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool {
				return event.Type == sidecar.HarnessEventMessageEnd && event.Message() != nil && event.Message().Text() == last
			})
		})
		if closed := shown("the phone", app, "closed"); closed.State != "finished" {
			t.Errorf("her answer left the question %q", closed.State)
		}
		disturbed()
		if remaining := model.Remaining(); remaining != 0 {
			t.Errorf("the enclave's model was not asked for %d of its turns", remaining)
		}
		userBot4Idle(ctx, t, userBot4Agent(t, harness, agentId))
		world.requireHistory(ctx, t, runId, last)

		// what she typed, what the agent asked and what it answered are for her devices alone
		capture := closing.currentCapture()
		closing.Plant(capture, "a prompt", prompt)
		closing.Plant(capture, "a question", release.text)
		closing.Plant(capture, "an answer", last)
		closing.Screens().Showed("phone", "the agent's run", phone.messagesText(t))
		closing.Screens().Says("phone", "the agent's run", prompt, last)
		for device, deviceApp := range map[string]*sdk.Sidecar{"phone": app, "laptop": world.desk.app} {
			closing.Screens().Showed(device, thrCloseReview, thrReviewText(thrLeftOf(t, deviceApp)))
			closing.Screens().Says(device, thrCloseReview, release.text, " in the enclave "+name)
		}
		closing.Effects().Did(thrCloseQuestion, release.text)
		closing.Effects().Read(thrCloseQuestion, func(context.Context) ([]string, error) {
			asked := []string{}
			for _, group := range thrLeftOf(t, app).Groups {
				for _, row := range group.Rows {
					asked = append(asked, row.Title)
				}
			}
			return asked, nil
		})
		world.expectRoomEnds(closing, room)
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
