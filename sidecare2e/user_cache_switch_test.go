//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-24: a run's prompt cache is worth money, so a change of model for price is taken only where it pays for the
// write of the context, Dana sees that cost before her own change applies, and a quick question leaves the context where
// it is.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache24Notes      = 9
	userCache24NoteLines  = 500
	userCache24Context    = 80_000
	userCache24Brief      = "Which weekday is the first of March 2027? Answer with the day."
	userCache24ModelBreak = "planned break (model_change)"
)

// Dana's run is 80,000 tokens in when a cheaper model is weighed: at an estimate of the input still to come under what
// pays for writing the context there the run keeps its model, and at one over it changes.
func TestE2eUserCache24(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-24")
	closing := newCache21DeskClose(t, "CACHE-24", cache21DeskSellerMoney)
	requireUserSdkFixture(t)
	executable := cache21DeskUr(t)
	costly := &cache21DeskModel{part: "cache-costly", api: sidecar.InferApiChatCompletions, efforts: []string{"off"},
		inputPrice: 3_000_000, readPrice: 300_000, outputPrice: 9_000_000}
	cheaper := &cache21DeskModel{part: "cache-cheaper", api: sidecar.InferApiChatCompletions, efforts: []string{"off"},
		inputPrice: 1_000_000, readPrice: 100_000, outputPrice: 3_000_000}
	quick := &cache21DeskModel{part: "cache-quick", api: sidecar.InferApiChatCompletions, efforts: []string{"off"},
		inputPrice: 200_000, readPrice: 20_000, outputPrice: 600_000}
	runCache21DeskSellerCase(t, []*cache21DeskModel{costly, cheaper, quick}, nil, func(ctx context.Context, world *cache21DeskSeller) {
		t := world.t
		desk, caller := world.desk(ctx, executable, "dana-switch")
		canary := world.T3().Net().Capture().CanaryText("CACHE-24 notes")
		agent := desk.agent(&sidecar.HarnessAgentSpec{Name: "dana-reader", Model: costly.name("off"),
			Tools: []string{"read", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}})
		shown := uint64(0)
		prompt := func(model *cache21DeskModel, text, answer string, misses []string, answers ...*cache21DeskAnswer) {
			t.Helper()
			world.script.add(append(answers, &cache21DeskAnswer{part: model.part, text: answer})...)
			before := len(world.provider.Calls())
			turn := desk.prompt(ctx, agent, text)
			if turn.answer(agent) != answer || world.script.remaining() != 0 {
				for _, refusal := range world.provider.Refusals() {
					t.Logf("the seller refused %s with %d: %s, %v", refusal.Target, refusal.Status, refusal.Reason, refusal.Err)
				}
				t.Fatalf("%q was answered %q with %d answers left after\n%s", text, turn.answer(agent), world.script.remaining(), turn.results())
			}
			if labels := turn.misses(agent); fmt.Sprint(labels) != fmt.Sprint(misses) {
				t.Fatalf("the calls after %q read as %v, wanted %v", text, labels, misses)
			}
			for _, call := range world.provider.Calls()[before:] {
				if call.DeclaredModel != model.part && call.DeclaredModel != quick.part && !userCacheIsReview(call.Body) {
					t.Fatalf("a call after %q went to %s, wanted %s", text, call.DeclaredModel, model.part)
				}
			}
			turn.worked(t, agent)
			shown += turn.charge(t)
		}

		// The run reads Dana's notes into its context.
		workspace := userAgentWorkspace(t, desk.device.Sidecar(), agent.Id())
		reads := []*computetest.ScriptedToolCall{}
		for i := range userCache24Notes {
			name := fmt.Sprintf("notes-%d.txt", i+1)
			if err := os.WriteFile(filepath.Join(workspace, name), userCache24Note(i+1, canary), 0o600); err != nil {
				t.Fatal(err)
			}
			reads = append(reads, cache21DeskCall(t, fmt.Sprintf("read-%d", i+1), "read", map[string]string{"path": name}))
		}
		prompt(costly, "Read my rehearsal notes.", "I have read the notes.", []string{},
			&cache21DeskAnswer{part: costly.part, last: "Read my rehearsal notes.", calls: reads})
		prompt(costly, "Which arrangement held?", "The second one.", []string{})

		// The cheaper model's saving, under then over what the write of the context costs there.
		cost, changed, err := agent.ChangeModelForPrice(ctx, cheaper.name("off"), 1)
		if err != nil || changed || cost.ContextTokens < userCache24Context {
			t.Fatalf("one token of input still to come changed the model of a run of %d tokens: %v", cost.ContextTokens, err)
		}
		if want := uint64(cost.ContextTokens) * uint64(cheaper.inputPrice) / 1000; cost.WriteNanoUsd != want {
			t.Fatalf("the write of %d tokens is shown as %d nano-USD, wanted %d", cost.ContextTokens, cost.WriteNanoUsd, want)
		}
		under := world.paysFrom(cost, costly, cheaper) * 9 / 10
		if _, changed, err := agent.ChangeModelForPrice(ctx, cheaper.name("off"), under); err != nil || changed {
			t.Fatalf("a saving over %d tokens, under the write, changed the model: %v", under, err)
		}
		// Unasked, the run goes on where it is: the cheaper model is offered, and nothing weighs it for the run.
		prompt(costly, "When did it hold?", "All week.", []string{})
		if row := desk.picker().Entry(cheaper.name("off")); row == nil || row.Disabled != "" || desk.model(agent) != costly.name("off") {
			t.Fatalf("the run left its model for %s unasked, or the cheaper model is not offered", desk.model(agent))
		}
		if cost, err = agent.ModelSwitchCost(ctx, cheaper.name("off")); err != nil {
			t.Fatal(err)
		}
		pays := world.paysFrom(cost, costly, cheaper)
		over := pays * 11 / 10
		if shown := desk.switchCost(agent, cheaper.name("off")); shown.PaysFromTokens < pays*99/100 || pays*101/100 < shown.PaysFromTokens {
			t.Fatalf("the app says the cheaper model pays from %d tokens of input still to come, the prices say %d", shown.PaysFromTokens, pays)
		}
		if _, changed, err := agent.ChangeModelForPrice(ctx, cheaper.name("off"), over); err != nil || !changed {
			t.Fatalf("a saving over %d tokens, past the write, kept the model: %v", over, err)
		}
		prompt(cheaper, "Who wrote the notes?", "Dana wrote them.", []string{userCache24ModelBreak})
		prompt(cheaper, "How many notes are there?", "Nine.", []string{})
		stock.at(ctx, desk, agent.Run().Id(), 0, 2)

		// Dana changes it back herself, to a model her app's picker offers: her terminal shows the cost and waits for her
		// to say it again.
		if row := desk.picker().Entry(costly.name("off")); row == nil || row.Worker == nil || row.Disabled != "" {
			t.Fatalf("the picker does not offer %s: %+v", costly.name("off"), row)
		}
		price := desk.switchCost(agent, costly.name("off"))
		if price.From != cheaper.name("off") || price.To != costly.name("off") || price.ContextTokens < userCache24Context ||
			price.WriteNanoUsd != uint64(price.ContextTokens)*uint64(costly.inputPrice)/1000 || price.WriteNanoUsd <= price.ReadNanoUsd || price.PaysFromTokens != 0 {
			t.Fatalf("the app shows the switch back as %+v", price)
		}
		screen := desk.terminal(ctx, "dana-reader", []*cache21DeskTerminalStep{
			{shows: "Type to prompt", types: "/model " + costly.name("off")},
			{shows: "again to switch.", types: "/model " + costly.name("off"), check: func() {
				if model := desk.model(agent); model != cheaper.name("off") {
					t.Errorf("the model changed to %s before Dana confirmed", model)
				}
			}},
			{shows: "The model changes to " + costly.name("off") + " at the next call.", types: "/quit"},
		})
		if !strings.Contains(screen, price.Text()) {
			t.Fatalf("the terminal did not show %q:\n%s", price.Text(), screen)
		}
		prompt(costly, "Read me the first line again.", "The second arrangement held.", []string{userCache24ModelBreak})

		// A quick question goes to a helper on the quick model with its brief, and the run's own prefix stays warm.
		before := len(world.provider.Calls())
		prompt(costly, "Ask the quick model which weekday the first of March 2027 is.", "It is a Monday.", []string{},
			&cache21DeskAnswer{part: costly.part, last: "Ask the quick model", calls: cache21DeskPlanned(t, "launch", "Ask the quick model",
				cache21DeskCall(t, "launch", sidecar.HarnessToolAgentLaunch, map[string]any{
					"name": "dana-calendar", "model": quick.name("off"), "instructions": userCache24Brief, "tools": []string{"read"},
				}))},
			&cache21DeskAnswer{part: costly.part, last: "launch", calls: []*computetest.ScriptedToolCall{
				cache21DeskCall(t, "wait", sidecar.HarnessToolAgentWait, map[string]string{"agent": "dana-calendar"})}},
			&cache21DeskAnswer{part: quick.part, last: userCache24Brief, text: "Monday."},
			cache21DeskReview())
		asked := 0
		for _, call := range world.provider.Calls()[before:] {
			if call.DeclaredModel != quick.part || userCacheIsReview(call.Body) {
				continue
			}
			asked += 1
			if !bytes.Contains(call.Body, []byte(userCache24Brief)) || bytes.Contains(call.Body, []byte(canary)) || bytes.Contains(call.Body, []byte("rehearsal notes")) ||
				10*call.Usage.InputTokens > userCache24Context {
				t.Fatalf("the quick model was sent %d tokens, more than its brief", call.Usage.InputTokens)
			}
		}
		if asked != 1 {
			t.Fatalf("the quick model was asked %d times", asked)
		}

		// Her other device holds the run's calls on both models and the helper's one, each as it was sent. The review's
		// call is in neither.
		own := 0
		for _, call := range world.provider.Calls() {
			if call.DeclaredModel != quick.part && !userCacheIsReview(call.Body) {
				own += 1
			}
		}
		desk.recordedRun(ctx, agent.Run().Id(), sidecar.RecordModelCallRouteDirect, own)
		helpers := desk.helperRuns(agent)
		if len(helpers) != 1 {
			t.Fatalf("the run launched %d helpers", len(helpers))
		}
		desk.recordedRun(ctx, helpers[0], sidecar.RecordModelCallRouteDirect, asked)

		world.checkCharges(ctx, caller, shown)
		stock.at(ctx, desk, agent.Run().Id(), 1, 2)
		desk.close(agent)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, "I have read the notes.", "Nine.", "It is a Monday.")
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// One of Dana's notes, about 40 KB in lines a read returns whole.
func userCache24Note(number int, canary string) []byte {
	note := bytes.Buffer{}
	for line := range userCache24NoteLines {
		fmt.Fprintf(&note, "Note %d, line %03d: the second arrangement held through the evening rehearsal.\n", number, line+1)
	}
	note.WriteString(canary + "\n")
	return note.Bytes()
}

// The input still to come from which changing to the cheaper model pays: its write of the context over the price gap,
// each model's input blended at the share of the run's input the provider's cache has served.
func (self *cache21DeskSeller) paysFrom(cost *sidecar.HarnessModelSwitchCost, from, to *cache21DeskModel) int64 {
	self.t.Helper()
	input, cached := uint64(0), uint64(0)
	for _, call := range self.provider.Calls() {
		input, cached = input+call.Usage.InputTokens, cached+call.Usage.CachedInputTokens
	}
	if input == 0 || cost.CachedPercent != cached*100/input {
		self.t.Fatalf("the switch's cost names %d%% cached, the provider served %d of %d tokens", cost.CachedPercent, cached, input)
	}
	hit := float64(cached) / float64(input)
	blend := func(model *cache21DeskModel) float64 {
		return float64(model.inputPrice)*(1-hit) + float64(model.readPrice)*hit
	}
	return int64(float64(cost.WriteNanoUsd) * 1000 / (blend(from) - blend(to)))
}

// What the app shows a switch to model would cost, which changes nothing.
func (self *cache21Desk) switchCost(agent sidecar.HarnessAgent, model string) *sidecar.HarnessModelSwitchCost {
	self.t.Helper()
	encoded, err := self.view.ModelSwitchCost(agent.Id().String(), model)
	if err != nil {
		self.t.Fatalf("the app's cost of a switch: %v", err)
	}
	cost := &sidecar.HarnessModelSwitchCost{}
	if err := json.Unmarshal([]byte(encoded), cost); err != nil {
		self.t.Fatal(err)
	}
	return cost
}

// The models the app's picker shows for a chat.
func (self *cache21Desk) picker() *sidecar.InferPicker {
	self.t.Helper()
	encoded, err := self.app.Models().Picker(string(sidecar.PickerChat), true)
	if err != nil {
		self.t.Fatalf("the app's picker: %v", err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		self.t.Fatal(err)
	}
	return picker
}

// The model the agent's next call takes.
func (self *cache21Desk) model(agent sidecar.HarnessAgent) string {
	return sidecar.HarnessAgentModel(agent)
}

// One step at Dana's terminal: once it shows what the step waits for, the check runs and she types the line.
type cache21DeskTerminalStep struct {
	shows string
	check func()
	types string
}

// Opens agent in ur harness on a terminal and takes the steps in order. Answers what the terminal showed.
func (self *cache21Desk) terminal(ctx context.Context, name string, steps []*cache21DeskTerminalStep) string {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := self.cli.command(ctx, self.cli.executable, "harness", "--plain", "--agent="+name)
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 400})
	if err != nil {
		self.t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	screen, seen := bytes.Buffer{}, 0
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		screen.Write(buffer[:n])
		for 0 < len(steps) {
			at := bytes.Index(screen.Bytes()[seen:], []byte(steps[0].shows))
			if at < 0 {
				break
			}
			seen += at + len(steps[0].shows)
			if steps[0].check != nil {
				steps[0].check()
			}
			if _, err := terminal.WriteString(steps[0].types + "\n"); err != nil {
				self.t.Fatal(err)
			}
			steps = steps[1:]
		}
		if readErr != nil {
			if !errors.Is(readErr, syscall.EIO) && !errors.Is(readErr, io.EOF) {
				self.t.Fatal(readErr)
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil || 0 < len(steps) {
		self.t.Fatalf("ur harness ended with %d steps left: %v\n%s", len(steps), err, screen.String())
	}
	return screen.String()
}
