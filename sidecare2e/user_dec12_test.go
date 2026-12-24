//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-12 (QD-1741, QD-1743, QD-1770): a plan's switch for another program stays on the computer where the person turned
// it on, and what a company's model reasoned in private goes back to that company alone.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userDec12GrokWarning = "Codex will use your Grok plan through URnetwork. xAI gives this login to one app, and may block your account for using it in another. URnetwork keeps a full, encrypted copy of these calls in your own vault."

// Dana turns her ChatGPT plan on for Codex on her laptop alone. Codex holds a sealed handle to what ChatGPT reasoned,
// which the gateway opens for ChatGPT and for no one else as Codex changes to Grok and back.
func TestE2eUserDec12(t *testing.T) {
	stock := newUserVariantRun(t, "DEC-12", "default")
	closing := newCaseClose(t, "DEC-12", nil)
	closing.leaveOut("the case counts every request each company took, one for each turn (sent)", sidecartest.CaseCheckOnce)
	closing.leaveOut("a plan's call is no charge, which the case reads at the provider, at the broker and in the ledger (checkLedger)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the phone reads each call whole in the signed record, with its context, its answer and its private item (requireRecorded)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		publishUserGateCatalog(t, ctx, world)
		callers := world.addCallersWithFunding(ctx, "dana-two-desks", 3, userGateFunding)
		laptop := openUserGateDesk(t, ctx, world, executable, callers[0], callers[2], nil)
		studio := openUserGateDesk(t, ctx, world, executable, callers[1], callers[2], nil)
		phone := callers[2].device.Sidecar()
		for name, core := range map[string]*sidecar.Sidecar{"the laptop": callers[0].device.Sidecar(), "the studio computer": callers[1].device.Sidecar(), "the phone": phone} {
			awaitPassiveVaultT3(t, ctx, name+"'s format-2 admission", func(context.Context) (bool, error) {
				return core.EvsClient().Format2Admitted(), nil
			})
		}
		companies.connect(t, ctx, laptop.router, callers[0].device.Sidecar())
		// Dana's second computer reaches the companies too: her own chats there may use the plan she signed in to
		if _, err := studio.router.ReviewPlansForTest(companies.browser, companies.name); err != nil {
			t.Fatal(err)
		}
		phoneApp := net6SdkApp(t, ctx, phone, userPlanMethods(ctx))

		codexes := map[*userGateDesk]*userGateHarness{}
		for _, desk := range []*userGateDesk{laptop, studio} {
			desk.setModels("codex", userGateLocalModel, "model")
			desk.cli.confirm(t, ctx, "write these changes", "install", "codex")
			desk.installGateway("codex")
			codexes[desk] = startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		}
		codex := codexes[laptop]
		session := &userDec12Session{t: t, codex: codex, closing: closing}
		sent := func(chat, grok int) {
			t.Helper()
			if gotChat, gotGrok := len(userPlanCalls(t, companies.chat)), len(userPlanCalls(t, companies.grok)); gotChat != chat || gotGrok != grok {
				t.Fatalf("OpenAI took %d calls and xAI %d, want %d and %d", gotChat, gotGrok, chat, grok)
			}
		}
		closed := func(harness *userGateHarness, model string) {
			t.Helper()
			if models := harness.models(); slices.Contains(models, model) {
				t.Fatalf("%s is offered %s with its switch off: %v", harness.name, model, models)
			}
			request := &userGateResponse{model: model, prompt: "With the switch off."}
			harness.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}).refused(t, http.StatusForbidden, string(sidecar.InferErrorModelRefused))
		}
		for _, harness := range codexes {
			closed(harness, userPlanChatGptModel)
			closed(harness, userPlanGrokModel)
		}

		// 1. The laptop's terminal shows the whole warning, then asks. The switch is the laptop's alone.
		confirmUserGatePlan(t, laptop, sidecar.PlanIdChatGpt, "on", "Turn on access on this device?", userGatePlanWarning)
		if plans := laptop.grant("codex").Grant.Plans; !slices.Equal(plans, []string{sidecar.PlanIdChatGpt}) {
			t.Fatalf("the laptop's grant holds the plans %v", plans)
		}
		if plans := studio.grant("codex").Grant.Plans; len(plans) != 0 {
			t.Fatalf("the studio computer's grant holds the plans %v", plans)
		}
		if models := codex.models(); !slices.Contains(models, userPlanChatGptModel) || slices.Contains(models, userPlanGrokModel) {
			t.Fatalf("the laptop's Codex is offered %v", models)
		}
		closed(codexes[studio], userPlanChatGptModel)
		sent(0, 0)
		laptopId := callers[0].device.Sidecar().Identity().SidecarId
		reported := []sidecar.PlanGatewayReport{{DeviceId: laptopId, Harnesses: []string{"codex"}}}
		for name, app := range map[string]*sdk.Sidecar{"the phone": phoneApp, "the studio computer": studio.app} {
			awaitUserDec12Reports(t, ctx, app, name, sidecar.PlanIdChatGpt, reported)
		}
		// the phone reads the switch and has none to turn, even with the warning read
		for _, on := range []bool{false, true} {
			warning := phoneApp.Plans().GatewayWarning(sidecar.PlanIdChatGpt, "codex")
			if warning != userGatePlanWarning {
				t.Fatalf("the phone's warning reads %q", warning)
			}
			sayUserReview("phone", "the switch's warning", warning, "encrypted copy of these calls in your own vault")
			if err := phoneApp.Plans().SetGateway(sidecar.PlanIdChatGpt, "codex", on); err == nil {
				t.Fatalf("the phone set the laptop's switch to %t", on)
			}
		}
		awaitUserDec12Reports(t, ctx, phoneApp, "the phone", sidecar.PlanIdChatGpt, reported)
		// the studio computer's switch is all that keeps its Codex out: Dana's own question there is answered
		if err := companies.chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"The studio answer."},
			Usage: computetest.FakeInferenceUsage{InputTokens: 12, OutputTokens: 3}}); err != nil {
			t.Fatal(err)
		}
		own := &userPlanDevice{Name: "the studio computer", core: callers[1].device.Sidecar()}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, own)
		if answer, err := own.ask(ctx, userPlanChatGptModel, "Dana's own question in the studio."); err != nil || answer != "The studio answer." {
			t.Fatalf("Dana's own chat on the studio computer: %q, %v", answer, err)
		}
		closed(codexes[studio], userPlanChatGptModel)
		sent(1, 0)

		// 2. Two calls to ChatGPT through the laptop's gateway. The second gives it back what it reasoned in the first.
		// a chaos run loses evs's answer to a push of what the laptop records of them
		disturbed := laptop.losePush(stock, 1+int(stock.Seed%2))
		first := session.turn(companies.chat, userPlanChatGptModel, "openai-one")
		second := session.turn(companies.chat, userPlanChatGptModel, "openai-two")
		sent(3, 0)
		chat := userPlanCalls(t, companies.chat)[1:]
		requireUserDec12Replay(t, "ChatGPT's first request", chat[0], []string{first.prompt}, nil, first, second)
		requireUserDec12Replay(t, "ChatGPT's second request", chat[1], []string{first.prompt, first.answer, second.prompt}, []*userDec12Turn{first}, first, second)

		// 3. xAI's plan needs its own switch. Then Codex changes to its model with the same history, and back.
		closed(codex, userPlanGrokModel)
		confirmUserGatePlan(t, laptop, sidecar.PlanIdGrok, "on", "Turn on access on this device?", userDec12GrokWarning)
		awaitUserDec12Reports(t, ctx, phoneApp, "the phone", sidecar.PlanIdGrok, reported)
		third := session.turn(companies.grok, userPlanGrokModel, "xai-one")
		fourth := session.turn(companies.chat, userPlanChatGptModel, "openai-three")
		sent(4, 1)
		turns := []*userDec12Turn{first, second, third, fourth}
		visible := []string{first.prompt, first.answer, second.prompt, second.answer, third.prompt}
		requireUserDec12Replay(t, "Grok's request", userPlanCalls(t, companies.grok)[0], visible, nil, turns...)
		visible = append(visible, third.answer, fourth.prompt)
		requireUserDec12Replay(t, "ChatGPT's third request", userPlanCalls(t, companies.chat)[3], visible, []*userDec12Turn{first, second}, turns...)

		// The phone reads each call whole from the sealed record, its private item and its company with it.
		runs := map[sidecar.Id]bool{}
		for i, turn := range turns {
			call := laptop.recordedCall(turn.responseId)
			runs[laptop.recordedRun(turn.responseId)] = true
			if call.body.GetRoute() != "plan" || call.body.GetModel() != turn.model || call.body.GetReportedMicroUsd() != 0 || !call.body.GetContext().GetExact() {
				t.Errorf("the plan's call %d is recorded as %v", i+1, call.body)
			}
			recorded := laptop.recordedContext(call)
			for _, earlier := range turns[:i] {
				if !strings.Contains(recorded, earlier.prompt) || !strings.Contains(recorded, earlier.answer) {
					t.Errorf("the recorded context of call %d lacks %q or its answer", i+1, earlier.prompt)
				}
			}
			if !strings.Contains(recorded, turn.prompt) {
				t.Errorf("the recorded context of call %d lacks %q", i+1, turn.prompt)
			}
			turn.requireRecorded(t, laptop.recordedAnswer(call))
		}
		disturbed()
		if len(runs) != 1 {
			t.Fatalf("Codex's one session is recorded as %d runs", len(runs))
		}

		// Dana's screens show the session without any of it.
		serveUserHarnessShow(t, laptop.daemon, callers[0].device.Sidecar())
		run := laptop.recordedRun(first.responseId).String()
		screens := map[string]string{"the run's tree": laptop.converse(nil, "harness", "show", run)}
		for call := range turns {
			screens[fmt.Sprintf("call %d as it was sent", call+1)] = laptop.converse(nil, "harness", "show", run, fmt.Sprintf("--call=%d", call+1))
		}
		for name, screen := range screens {
			requireUserDec12Hidden(t, name, screen, turns)
			closing.Screens().Showed("laptop", name, screen)
		}
		closing.Screens().Says("laptop", "the run's tree", first.prompt, fourth.answer)
		for _, turn := range turns {
			if tree := screens["the run's tree"]; !strings.Contains(tree, turn.prompt) || !strings.Contains(tree, turn.answer) {
				t.Errorf("the run's tree lacks %q or its answer:\n%s", turn.prompt, tree)
			}
		}
		if last := screens["call 4 as it was sent"]; !strings.Contains(last, third.answer) || !strings.Contains(last, fourth.prompt) {
			t.Errorf("the last call as sent lacks its history:\n%s", last)
		}

		// none of it is a charge, or in URnetwork's stores and logs
		if len(world.provider.Calls()) != 0 || world.authorizeCount.Load() != 0 {
			t.Fatal("a plan's call reached URnetwork's own provider or broker")
		}
		laptop.checkLedger(0, 0)
		secrets := [][]byte{}
		for _, turn := range turns {
			for _, text := range []string{turn.prompt, turn.answer, turn.opaque, turn.summary} {
				secrets = append(secrets, []byte(text))
			}
		}
		plans := &userPlanWorld{directComputeWorld: world, companies: companies}
		plans.checkSecrets(t, append(plans.tokens(), secrets...))
		closing.finish(ctx, t)
		stock.Complete()
	}, closing.join)
}

// One of Codex's turns: what was asked and answered, and what the company's model reasoned in private.
type userDec12Turn struct {
	model, prompt, answer string
	// The company's own sealed text and its summary, neither of them for a person or another model.
	opaque, summary string
	responseId      string
	// The handle Codex keeps in their place.
	handle string
}

// Codex's one session on the laptop, whose whole history each request carries, as its own does.
type userDec12Session struct {
	t       testing.TB
	codex   *userGateHarness
	closing *caseClose
	// the first prompt, then every item since
	prompt string
	items  []any
}

// Asks model the next question. api, the company's, answers with a private item beside its text. Codex is given a
// handle in the item's place.
func (self *userDec12Session) turn(api *computetest.FakePlanApi, model, name string) *userDec12Turn {
	self.t.Helper()
	turn := &userDec12Turn{model: model, prompt: "Question " + name + ": what do the fixture notes say?", answer: "Answer " + name + ": they name two boxes.",
		opaque: "opaque-" + name + "-" + sidecar.NewId().String(), summary: "Private summary " + name + "."}
	const reasoned = "what a company's model reasoned"
	self.closing.settings.Privacy.UnshownKindReasons[reasoned] = "it goes back to its own company alone, and the case holds every screen to showing none of it"
	for kind, texts := range map[string][]string{"a question": {turn.prompt}, "an answer": {turn.answer}, reasoned: {turn.opaque, turn.summary}} {
		for _, text := range texts {
			self.closing.Plant(self.closing.currentCapture(), kind, text)
		}
	}
	if err := api.Script(computetest.FakePlanTurn{Model: "judge", Reasoning: turn.summary, EncryptedReasoning: turn.opaque, TextDeltas: []string{turn.answer[:9], turn.answer[9:]},
		Usage: computetest.FakeInferenceUsage{InputTokens: 120, OutputTokens: 30, ReasoningTokens: 12}}); err != nil {
		self.t.Fatal(err)
	}
	if self.prompt == "" {
		self.prompt = turn.prompt
	} else {
		self.items = append(self.items, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": turn.prompt}}})
	}
	request := &userGateResponse{model: model, prompt: self.prompt, items: self.items}
	reply := self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(self.t)})
	response := reply.response(self.t)
	if response.text != turn.answer {
		self.t.Fatalf("the plan answered %q", response.text)
	}
	turn.responseId = response.id
	output := userDec12Output(self.t, reply)
	for _, raw := range output {
		var item struct {
			Type    string `json:"type"`
			Summary []any  `json:"summary"`
			Content string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			// a message's content is a list
			continue
		}
		if item.Type != "reasoning" {
			continue
		}
		if turn.handle != "" || len(item.Summary) != 0 || item.Content == "" {
			self.t.Fatalf("Codex was given the private item %s", raw)
		}
		turn.handle = item.Content
	}
	if turn.handle == "" {
		self.t.Fatalf("Codex was given no handle to what the model reasoned: %s", reply.Body)
	}
	requireUserDec12Hidden(self.t, "what Codex was sent", reply.Body, []*userDec12Turn{turn})
	for _, raw := range output {
		self.items = append(self.items, raw)
	}
	return turn
}

// The items of a stream's completed response, as its harness keeps them.
func userDec12Output(t testing.TB, reply *userGateHarnessReply) []json.RawMessage {
	t.Helper()
	for _, line := range strings.Split(reply.Body, "\n") {
		data, found := strings.CutPrefix(line, "data: ")
		if !found {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(data), &event) == nil && event.Type == "response.completed" {
			return event.Response.Output
		}
	}
	t.Fatalf("the stream did not complete: %s", reply.Body)
	return nil
}

// Holds a company's request to the visible texts, in order, and to the private items of replayed alone, each just before
// its own answer, whole. Nothing of any other turn's item is there, nor any handle.
func requireUserDec12Replay(t testing.TB, name string, request computetest.FakePlanRequest, visible []string, replayed []*userDec12Turn, turns ...*userDec12Turn) {
	t.Helper()
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatal(err)
	}
	text := string(request.Body)
	for _, turn := range turns {
		if strings.Contains(text, turn.handle) {
			t.Errorf("%s carries the handle of %q", name, turn.prompt)
		}
		if !slices.Contains(replayed, turn) {
			requireUserDec12Hidden(t, name, text, []*userDec12Turn{turn})
		}
	}
	held, shown := 0, 0
	for i, raw := range body.Input {
		var item struct {
			Type    string `json:"type"`
			Content string `json:"encrypted_content"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Type == "reasoning" {
			if len(replayed) <= held {
				t.Errorf("%s carries a private item more: %s", name, raw)
				continue
			}
			turn := replayed[held]
			held++
			if item.Content != turn.opaque || len(item.Summary) != 1 || item.Summary[0].Text != turn.summary {
				t.Errorf("%s changed the private item of %q: %s", name, turn.prompt, raw)
			}
			if i+1 == len(body.Input) || !strings.Contains(string(body.Input[i+1]), turn.answer) {
				t.Errorf("%s does not give the private item of %q with its own answer", name, turn.prompt)
			}
			continue
		}
		if shown < len(visible) && strings.Contains(string(raw), visible[shown]) {
			shown++
		}
	}
	if held != len(replayed) || shown != len(visible) {
		t.Errorf("%s carries %d of %d private items and %d of %d texts:\n%s", name, held, len(replayed), shown, len(visible), text)
	}
}

// Nothing of what the turns' models reasoned in private is in text, whole or encoded.
func requireUserDec12Hidden(t testing.TB, name, text string, turns []*userDec12Turn) {
	t.Helper()
	for _, turn := range turns {
		for _, secret := range []string{turn.opaque, turn.summary} {
			forms := []string{secret}
			// the text's bytes start at any of three places in a base64 group
			for skip := range 3 {
				forms = append(forms, base64.RawStdEncoding.EncodeToString([]byte(secret)[skip:][:(len(secret)-skip)/3*3]))
			}
			for _, form := range forms {
				if strings.Contains(text, form) {
					t.Errorf("%s holds what the model of %q reasoned in private:\n%s", name, turn.prompt, text)
					return
				}
			}
		}
	}
}

// The recorded answer holds the text and the company's private item, as the company sent it.
func (self *userDec12Turn) requireRecorded(t testing.TB, items []string) {
	t.Helper()
	provider, _, _ := strings.Cut(self.model, "-")
	kept := 0
	for _, raw := range items {
		var item struct {
			Carry *struct {
				Provider string   `json:"provider"`
				Items    [][]byte `json:"items"`
			} `json:"sidecar_plan_carry"`
		}
		if json.Unmarshal([]byte(raw), &item) != nil || item.Carry == nil {
			continue
		}
		var private struct {
			Type    string `json:"type"`
			Content string `json:"encrypted_content"`
		}
		if len(item.Carry.Items) != 1 || json.Unmarshal(item.Carry.Items[0], &private) != nil {
			t.Fatalf("the recorded private item of %q does not read: %s", self.prompt, raw)
		}
		if item.Carry.Provider != provider || private.Type != "reasoning" || private.Content != self.opaque || !strings.Contains(string(item.Carry.Items[0]), self.summary) {
			t.Errorf("the recorded private item of %q is %s from %s", self.prompt, item.Carry.Items[0], item.Carry.Provider)
		}
		kept++
	}
	if kept != 1 || !strings.Contains(strings.Join(items, "\n"), self.answer) {
		t.Errorf("the record of %q holds %d private items and its answer: %v", self.prompt, kept, items)
	}
}

// Waits until app shows want as the other devices' switches of planId, and none of its own.
func awaitUserDec12Reports(t testing.TB, ctx context.Context, app *sdk.Sidecar, name, planId string, want []sidecar.PlanGatewayReport) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		views := userPlanViews(t, app)
		index := slices.IndexFunc(views, func(view *sidecar.PlanView) bool { return view.Id == planId })
		if 0 <= index {
			view := views[index]
			if len(view.Harnesses) != 0 {
				t.Fatalf("%s shows a switch of its own for %s: %v", name, planId, view.Harnesses)
			}
			if slices.EqualFunc(view.Reports, want, func(a, b sidecar.PlanGatewayReport) bool {
				return a.DeviceId == b.DeviceId && slices.Equal(a.Harnesses, b.Harnesses)
			}) {
				return
			}
		}
		select {
		case <-wait.Done():
			t.Fatalf("%s never showed the laptop's %s switch: %s", name, planId, userPlanText(views))
		case <-tick.C:
		}
	}
}
