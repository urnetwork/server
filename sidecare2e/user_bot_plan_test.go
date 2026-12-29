//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-7's plan: the same weak harness on a model of Dana's own ChatGPT plan, which spends no credit, so each turn's
// meter reads "on your plan" and 1,000 turns a prompt is the cap. The signed policy marks the plan's flagship
// frontier-class and says nothing of its mid tier, which runs in a strong harness.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot7PlanFlagship = "flagship"
	userBot7PlanMidTier  = "midtier"
	userBot7PlanCap      = 1000
	// more turns than a strong run's cap of 100
	userBot7PlanLoop      = 120
	userBot7PlanNote      = "place.txt"
	userBot7PlanNoteText  = "The north door.\n"
	userBot7PlanPrompt    = "Note where the workshop meets."
	userBot7PlanAnswer    = "The place is noted."
	userBot7AfterPlanNote = "after the plan's first run"
)

// How Dana's agents name one of the plan's models, whose private room is off as a plan's always is.
func userBot7PlanName(model string) string { return sidecar.PlanIdChatGpt + "-" + model + "-off" }

// Dana's plan, her laptop's app and what the company answers.
type userBot7Plan struct {
	app    *sdk.Sidecar
	laptop *userPlanDevice
	api    *computetest.FakePlanApi
	// what the last run to end says of its check
	check string
}

// Opens an agent in the app as Dana does, with the tools its model's harness gives it.
func (self *userBot7Plan) open(t testing.TB, ctx context.Context, name, model string) (*userPlanChat, sidecar.HarnessAgent) {
	t.Helper()
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	harness.SetHost(userBotFileWorkspace(parent))
	parent = harness.WorkspaceParentForTest()
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, userBot7PlanName(model)))
	if err != nil {
		t.Fatalf("open %s on the plan: %v", name, err)
	}
	return &userPlanChat{name: name, parent: parent, view: view, id: id, events: events}, userBotFileAgent(t, self.laptop.Sidecar(), id)
}

// Sends text and reads the app until the run settles with stop, answering the meters it showed.
func (self *userBot7Plan) prompt(t testing.TB, ctx context.Context, chat *userPlanChat, text, stop string) []*sidecar.HarnessTurnMeter {
	t.Helper()
	if err := chat.view.Prompt(chat.id, text); err != nil {
		t.Fatalf("prompt %s: %v", chat.name, err)
	}
	meters := []*sidecar.HarnessTurnMeter{}
	for {
		event, err := chat.next(ctx)
		if err != nil {
			t.Fatalf("%s showed %d meters and did not settle: %v", chat.name, len(meters), err)
		}
		if meter := event.TurnMeter(); meter != nil {
			meters = append(meters, meter)
		}
		switch event.Type {
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			t.Fatalf("%s asked something with %s: %s", chat.name, event.Type, userPlanQuestion(event))
		case sidecar.HarnessEventAgentEnd:
			self.check = ""
			event.Decode("check", &self.check)
		case sidecar.HarnessEventAgentSettled:
			reason, message := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			if reason != stop {
				t.Fatalf("%s ended %q (%s) after %d meters, want %q", chat.name, reason, message, len(meters), stop)
			}
			if err := chat.idle(ctx); err != nil {
				t.Fatal(err)
			}
			return meters
		}
	}
}

// Holds the meters of one prompt's turns to the plan: their place under the prompt's cap, and no money.
func checkUserBot7PlanMeters(t testing.TB, name string, meters []*sidecar.HarnessTurnMeter, turnCount, turnCap int, capText string) {
	t.Helper()
	if len(meters) != turnCount {
		t.Errorf("the app showed %d meters of %s's %d turns that called tools", len(meters), name, turnCount)
	}
	for index, meter := range meters {
		text := meter.Text()
		if meter.PromptTurn != index+1 || meter.TurnCap != turnCap || meter.RunNanoUsd != 0 || meter.BudgetLeft != nil ||
			!strings.HasPrefix(text, fmt.Sprintf("[sidecar] turn %d of %s | ", index+1, capText)) || !strings.Contains(text, " | on your plan | ") ||
			strings.Contains(text, "$") || strings.Contains(text, "budget left") || userBot8MeterByteCount < len(text) {
			t.Fatalf("turn %d of %s ends with %q", index+1, name, text)
		}
	}
}

// Holds the company to a run's requestCount requests, each once: one it is asked twice spends Dana's plan for nothing.
// Each sends the run's history, so its last item tells it from the others.
func requireUserBot7PlanOnce(t testing.TB, name string, calls []computetest.FakePlanRequest, requestCount int) {
	t.Helper()
	asked := map[string]int{}
	for index, call := range calls {
		body := struct {
			Input []json.RawMessage `json:"input"`
		}{}
		if err := json.Unmarshal(call.Body, &body); err != nil || len(body.Input) == 0 {
			t.Fatalf("read request %d of %s: %v", index+1, name, err)
		}
		last := string(body.Input[len(body.Input)-1])
		if first, again := asked[last]; again || requestCount <= index {
			t.Errorf("the company took request %d of %s's %d, %s after the one before it, on connection %d after %d: request %d ended with the same item %t, and it holds %d items and ends with %.400s",
				index+1, name, requestCount, call.At.Sub(calls[max(0, index-1)].At), call.ConnectionId, calls[max(0, index-1)].ConnectionId, first+1, again, len(body.Input), last)
		} else {
			asked[last] = index
		}
	}
	if len(calls) < requestCount {
		t.Errorf("the company took %d of %s's %d requests", len(calls), name, requestCount)
	}
}

// What the company was sent of a request: the names of its tools, which OpenAI takes in one namespace, and whether it opens
// as a weak harness does.
func readUserBot7PlanRequest(t testing.TB, request computetest.FakePlanRequest) (tools []string, weak bool) {
	t.Helper()
	body := struct {
		Tools []struct {
			Type  string `json:"type"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"tools"`
	}{}
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatalf("read the request the company took: %v", err)
	}
	if len(body.Tools) != 1 || body.Tools[0].Type != "namespace" {
		t.Fatalf("the company took its tools as %+v, not in one namespace", body.Tools)
	}
	for _, tool := range body.Tools[0].Tools {
		tools = append(tools, tool.Name)
	}
	slices.Sort(tools)
	return tools, strings.Contains(string(request.Body), userBot7WeakLead)
}

// Dana runs the plan's two models in her app: the flagship in a weak harness, up to 1,000 turns of one prompt, and the
// mid tier in a strong one. Her phone reads the same from the record, and no run costs her credit.
func TestE2eUserBot7OnPlan(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserBotSchedule(t, "BOT-7", []string{"scripted-model"}, []string{userBot7AfterPlanNote})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-7", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("the case reads each run's signed session on Dana's phone, and the strength it names", sidecartest.CaseCheckRecord)
	executable := buildUserGatewayUr(t)
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		capture := closing.currentCapture()
		for kind, text := range map[string]string{"a prompt": userBot7PlanPrompt, "an answer": userBot7PlanAnswer} {
			closing.Plant(capture, kind, text)
		}
		companies := newUserPlanCompanies(t, world, func(computetest.FakePlanKind) []computetest.FakePlanModel {
			return []computetest.FakePlanModel{
				// a thousand turns do not fill it
				{Id: userBot7PlanFlagship, Visible: true, ContextWindow: 512 * 1024},
				{Id: userBot7PlanMidTier, Visible: true, ContextWindow: 128 * 1024},
			}
		})
		companies.install(t, world, false)
		plans := openUserPlanWorld(t, ctx, world, companies)
		plans.localDefaults = []*sidecar.InferLocalDefault{{Name: userPolicyLocal, DeviceClasses: []sidecar.InferDeviceClass{sidecar.InferDeviceClassDesktop}}}
		plans.publishPlans(t, ctx, func(line map[string]any) {
			if line["id"] == sidecar.PlanIdChatGpt {
				line["model_strengths"] = []sidecar.PlanModelStrength{{ModelId: userBot7PlanFlagship, Frontier: true}}
			}
		})
		team := plans.newTeam(t, ctx, "orbit-team")
		dana := plans.enroll(t, ctx, team, "dana-plan", 2, local)
		laptop, phone := dana.devices[0], dana.devices[1]
		world.paidLot(ctx, sidecar.Id(team.NetworkId), directFixtureFunding)
		account := world.client(laptop.T3Device)
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		terminal := laptop.terminal(t, ctx, executable)
		connectUserPlanChatGpt(t, ctx, plans, terminal, companies.name, "connect")
		plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, laptop, phone)
		desk := &userBot7Plan{app: laptop.app(t, ctx), laptop: laptop, api: companies.chat}

		// The terminal and the app show the mark the policy signs, and none for the model it says nothing of.
		raw, err := desk.app.Models().Catalog()
		if err != nil {
			t.Fatal(err)
		}
		listing := &sidecar.InferModelsListing{}
		if err := json.Unmarshal([]byte(raw), listing); err != nil {
			t.Fatal(err)
		}
		for model, want := range map[string]sidecar.HarnessStrength{userBot7PlanFlagship: sidecar.HarnessStrengthWeak, userBot7PlanMidTier: sidecar.HarnessStrengthStrong} {
			name, marked := userBot7PlanName(model), want == sidecar.HarnessStrengthWeak
			index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name })
			if index < 0 {
				t.Fatalf("the app does not list %s: %s", name, raw)
			}
			if entry := listing.Entries[index]; entry.HarnessStrength != want || entry.Frontier != marked || entry.Measured {
				t.Errorf("the app lists %s as %s, frontier-class %t, measured %t", name, entry.HarnessStrength, entry.Frontier, entry.Measured)
			}
			if shown := terminal.planRun(t, ctx, "models", "show", name); strings.Contains(shown, "harness: weak (frontier-class, not yet measured)") != marked {
				t.Errorf("ur models show %s prints:\n%s", name, shown)
			}
		}

		// One short task on each: the harness its model's mark gives it, the plan on its meter, and the strength in the record.
		for _, test := range []struct {
			model   string
			call    computetest.FakePlanToolCall
			result  string
			turnCap int
			capText string
		}{
			{model: userBot7PlanFlagship, turnCap: userBot7PlanCap, capText: "1,000", result: "Successfully wrote to " + userBot7PlanNote,
				call: computetest.FakePlanToolCall{Id: "note", Name: "write", Arguments: fmt.Sprintf(`{"path":%q,"content":%q}`, userBot7PlanNote, userBot7PlanNoteText)}},
			{model: userBot7PlanMidTier, turnCap: 100, capText: "100", result: strings.TrimSpace(userBot7PlanNoteText),
				call: computetest.FakePlanToolCall{Id: "note", Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, userBot7PlanNote)}},
		} {
			chat, agent := desk.open(t, ctx, "dana-"+test.model, test.model)
			note := filepath.Join(chat.workspace(t), userBot7PlanNote)
			weak := test.model == userBot7PlanFlagship
			if !weak {
				if err := os.WriteFile(note, []byte(userBot7PlanNoteText), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := len(userPlanCalls(t, desk.api))
			if err := desk.api.Script(
				computetest.FakePlanTurn{Model: test.model, ToolCalls: []computetest.FakePlanToolCall{test.call}, Usage: computetest.FakeInferenceUsage{InputTokens: 6000, OutputTokens: 40}},
				computetest.FakePlanTurn{Model: test.model, LastItem: " | on your plan | ", TextDeltas: []string{userBot7PlanAnswer}, Usage: computetest.FakeInferenceUsage{InputTokens: 6100, OutputTokens: 10}},
			); err != nil {
				t.Fatal(err)
			}
			checkUserBot7PlanMeters(t, chat.name, desk.prompt(t, ctx, chat, userBot7PlanPrompt, sidecar.HarnessStopEnded), 1, test.turnCap, test.capText)
			calls := userPlanCalls(t, desk.api)[before:]
			if len(calls) != 2 || desk.api.Remaining() != 0 {
				t.Fatalf("the company took %d requests of %s and holds %d answers", len(calls), chat.name, desk.api.Remaining())
			}
			tools, opensWeak := readUserBot7PlanRequest(t, calls[0])
			if opensWeak != weak || slices.Equal(tools, userBot7FirstTools) != weak || slices.Contains(tools, "ls") == weak {
				t.Errorf("%s's first request opens as a weak harness %t, with the tools %v", chat.name, opensWeak, tools)
			}
			if !strings.Contains(string(calls[1].Body), test.result) {
				t.Errorf("%s did not read what its call answered, %q", chat.name, test.result)
			}
			if body, err := os.ReadFile(note); err != nil || string(body) != userBot7PlanNoteText {
				t.Errorf("%s holds %q: %v", note, body, err)
			}

			record, err := laptop.Sidecar().Record()
			if err != nil {
				t.Fatal(err)
			}
			if err := record.Flush(ctx); err != nil {
				t.Fatalf("publish the session: %v", err)
			}
			witness, err := phone.Sidecar().Record()
			if err != nil {
				t.Fatal(err)
			}
			signed := []*userBot7Entry{}
			reread := func(ctx context.Context) (string, error) {
				entries, err := readUserBot7Session(ctx, witness.SessionReader(), dana.vault, agent.Run().Id())
				if err != nil || len(entries) == 0 {
					return "", errors.Join(err, errors.New("the phone has not read the session"))
				}
				if strengths := userBot7Strengths(entries); len(strengths) != 1 || (strengths[0] == string(sidecar.HarnessStrengthWeak)) != weak {
					return "", fmt.Errorf("the record says the run started %v", strengths)
				}
				signed = entries
				return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
			}
			var unread error
			t.Cleanup(func() {
				if t.Failed() && unread != nil {
					t.Logf("the phone last read of %s: %v", chat.name, unread)
				}
			})
			awaitPassiveVaultT3(t, ctx, "the phone to read "+chat.name+"'s run", func(ctx context.Context) (bool, error) {
				_, unread = reread(ctx)
				return unread == nil, nil
			})
			closing.Screens().Showed(phone.Name, "the record of "+chat.name, userBot7Transcript(signed))
			closing.Screens().Says(phone.Name, "the record of "+chat.name, userBot7PlanPrompt, userBot7PlanAnswer, " | on your plan | ", "turn 1 of "+test.capText)
			if weak {
				schedule.at(ctx, t, world.World, userBot7AfterPlanNote, reread)
			}
		}
		plans.checkUnnamed(t)

		// A longer run goes on past a strong run's cap of 100 turns under the one of 1,000, which its meter counts to, and
		// does each turn's work once. BOT-7's looping run stops at it (TestE2eUserBot7Backstops): a thousand turns that ask
		// a plan's company, each under every check of the plan, would take longer than a case may.
		loop, _ := desk.open(t, ctx, "dana-plan-loop", userBot7PlanFlagship)
		folder, before := loop.workspace(t), len(userPlanCalls(t, desk.api))
		name := func(index int) string { return fmt.Sprintf("n%d", index) }
		turns := []computetest.FakePlanTurn{}
		for index := range userBot7PlanLoop {
			turns = append(turns, computetest.FakePlanTurn{Model: userBot7PlanFlagship, Usage: computetest.FakeInferenceUsage{InputTokens: 6000, OutputTokens: 10},
				ToolCalls: []computetest.FakePlanToolCall{{Id: name(index), Name: "write", Arguments: fmt.Sprintf(`{"path":%q,"content":"."}`, name(index))}}})
		}
		// her request asks for files, so once it answers its model grades them, on her plan too (31.11's rubric judge)
		turns = append(turns, computetest.FakePlanTurn{Model: userBot7PlanFlagship, TextDeltas: []string{userBot7PlanAnswer}, Usage: computetest.FakeInferenceUsage{InputTokens: 6000, OutputTokens: 10}},
			computetest.FakePlanTurn{Model: userBot7PlanFlagship, LastItem: dueGrading, TextDeltas: []string{scrubGradeText(t, userBot7PlanAnswer, name(0))},
				Usage: computetest.FakeInferenceUsage{InputTokens: 2000, OutputTokens: 200}})
		if err := desk.api.Script(turns...); err != nil {
			t.Fatal(err)
		}
		checkUserBot7PlanMeters(t, loop.name, desk.prompt(t, ctx, loop, "Write one more file each turn.", sidecar.HarnessStopEnded), userBot7PlanLoop, userBot7PlanCap, "1,000")
		if remaining := desk.api.Remaining(); remaining != 0 || desk.check != "passed" {
			t.Errorf("the run stopped with %d of the company's answers left, and its check says %q", remaining, desk.check)
		}
		for index := range userBot7PlanLoop {
			if body, err := os.ReadFile(filepath.Join(folder, name(index))); err != nil || string(body) != "." {
				t.Fatalf("turn %d left %q: %v", index+1, body, err)
			}
		}

		// The company billed Dana's subscription: her credit stands as it was, and the spend view counts calls and tokens alone.
		requireUserPlanSpend(t, ctx, terminal, dana.vault, laptop)
		if balance, err := account.Balance(ctx); err != nil || balance.BalanceNanoUsd != opening.BalanceNanoUsd || balance.HeldNanoUsd != 0 {
			t.Errorf("the plan's runs moved Dana's credit from %+v to %+v: %v", opening, balance, err)
		}
		plans.checkTokens(t)
		requireUserBot7PlanOnce(t, loop.name, userPlanCalls(t, desk.api)[before:], userBot7PlanLoop+2)
		// two short tasks of two calls each, and the longer run's turns, its answer and its grade
		closing.expectPlans(t, plans, map[string]int{sidecar.PlanIdChatGpt: 2*2 + userBot7PlanLoop + 2}, sidecar.PlanIdChatGpt, sidecar.PlanIdChatGpt)
		closing.finish(ctx, t)
		schedule.finish(t)
	}, closing.join)
}
