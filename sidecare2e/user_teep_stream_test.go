//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-4 on streamed answers (INTEGRATION.md 11.3.30), the form a release's policy pins (owner decision 1268). Each word of
// a passage here comes in a chunk of its own and names its place in the stream, so what her app shows says which chunks
// were opened.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// What a device says of a streamed answer that is not the one its instance sent, in the order the case meets them.
	userTeepStopped = "the answer stopped opening under the call's envelope"
	userTeepSwapped = "the answer's pieces came out of order"
	userTeepMissing = "a part of the answer is missing"
	userTeepCutOff  = "the provider's stream closed before its end"
	userTeepBroken  = "a tool call's arguments did not arrive whole"
	// The chunk of a passage that holds far more text than any other.
	userTeepLongWord = 12
	// The input the seller counts for a call here.
	userTeepStreamInput = 256
)

// A passage's word, by its place.
var userTeepWord = regexp.MustCompile(`seaswell(\d\d)`)

// A passage of count words, a chunk each, starting with opening's.
func userTeepPassage(opening string, count int) string {
	words := strings.Fields(opening)
	for len(words) < count {
		word := fmt.Sprintf("seaswell%02d", len(words)+1)
		if len(words)+1 == userTeepLongWord {
			word += strings.Repeat("~", 400)
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

// The usage of a passage at four bytes a token, as a model has it.
func userTeepPassageUsage(passage string) *computetest.FakeInferenceUsage {
	return &computetest.FakeInferenceUsage{InputTokens: userTeepStreamInput, OutputTokens: uint64(len(passage) / 4)}
}

// The places of the passage's words that text holds, in order.
func userTeepWords(text string) []int {
	places := []int{}
	for _, found := range userTeepWord.FindAllStringSubmatch(text, -1) {
		place, _ := strconv.Atoi(found[1])
		places = append(places, place)
	}
	return places
}

// The text events show arriving, up to the end of their first answer.
func userTeepArrived(events []*sidecar.HarnessEvent) string {
	arrived := &strings.Builder{}
	for _, event := range events {
		switch event.Type {
		case sidecar.HarnessEventMessageUpdate:
			if update := event.AssistantMessageEvent(); update != nil && update.Type == sidecar.HarnessAssistantEventTextDelta {
				arrived.WriteString(update.Delta)
			}
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
				return arrived.String()
			}
		}
	}
	return arrived.String()
}

// Waits until her app shows wanted arriving, of what followed the first after of the agent's events.
func (self *userTeeAgent) awaitArrived(ctx context.Context, after int, wanted string) string {
	events := self.person.events
	events.t.Helper()
	for {
		events.stateLock.Lock()
		arrived, changed := userTeepArrived(events.agents[self.id][after:]), events.changed
		events.stateLock.Unlock()
		if strings.Contains(arrived, wanted) {
			return arrived
		}
		select {
		case <-changed:
		case <-ctx.Done():
			events.t.Fatalf("her app never showed %q arriving, only %q: %v", wanted, arrived, ctx.Err())
		}
	}
}

// See INTEGRATION.md, TEEP-4: its step 2, its step 3 and its bound, on streamed answers.
func TestE2eUserTeep4Stream(t *testing.T) {
	runUserTeeCaseOf(t, "TEEP-4", &userTeeWorldArgs{Instances: userTeeMachines(2), FirstTokenP95: 2 * time.Second, Streams: true,
		Broker: func(settings *computeservice.ComputeEngineSettings) {
			settings.StreamCommentInterval = 50 * time.Millisecond
		},
		Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: at six.", string(sidecar.InferErrorTeeUnverified), userTeepStopped,
				userTeepSwapped, userTeepMissing, userTeepCutOff, userTeepBroken)
		}}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		started := world.seller.clock.Now()
		broker := world.openTeepFaults()
		dana := world.addPerson(ctx, "user-teep-4-stream-dana")

		// Step 2: 40 chunks, 34 of text, three of a tool call and three that end the answer. Halfway the machine takes its
		// time: her app shows what has arrived, the broker keeps the stream alive, and the tool waits for the whole answer.
		agent := dana.newAgent("tides", userTeeModel, sidecar.HarnessHedgeOff)
		agent.writeFile("tides.txt", "Cedar canary: high water at six.\n")
		passage := userTeepPassage("Maple canary:", 34)
		stall := computetest.NewScriptedStall(20)
		defer stall.Release()
		world.scriptTurn(&computetest.FakeTeeTurn{Text: passage, Usage: userTeepPassageUsage(passage), Stall: stall,
			ToolCalls: []*computetest.FakeTeeToolCall{{Id: "call-read", Name: "read", Arguments: `{"path":"tides.txt"}`}}})
		plantUserTee("answer", "Maple canary: at six.")
		world.script("Maple canary: at six.")
		after := agent.send("Juniper canary: when is high water?")
		arrived := agent.awaitArrived(ctx, after, "seaswell20")
		if places := userTeepWords(arrived); !strings.HasPrefix(passage, arrived) || places[len(places)-1] != 20 {
			t.Fatalf("after 20 chunks her app shows %q", arrived)
		}
		for before := broker.KeepAlives(); broker.KeepAlives() < before+2; {
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				t.Fatalf("the broker sent no comment while the machine took its time: %v", ctx.Err())
			}
		}
		if calls := len(service.Calls()); calls != 1 {
			t.Fatalf("the seller opened %d calls while the first was still answered", calls)
		}
		stall.Release()
		turn := agent.await(ctx, after)
		if arrived := userTeepArrived(turn.events); arrived != passage || turn.answer != "Maple canary: at six." || turn.failure != "" {
			t.Fatalf("the answer arrived as %q, then %q, %q", arrived, turn.answer, turn.failure)
		}
		if answers := turn.toolAnswers(); len(answers) != 1 || !strings.Contains(answers[0], "Cedar canary: high water at six.") {
			t.Fatalf("the tool call among the chunks did not run once: %q", answers)
		}
		for _, attestation := range turn.attestations {
			requireUserTeeAnonymousHolder(t, "the message's badge", attestation, userTeeRegion)
		}
		calls, relayed := service.Calls(), broker.Streams()
		if len(calls) != 2 || len(relayed) != 2 {
			t.Fatalf("the seller opened %d calls and the broker relayed %d streams, wanted two of each", len(calls), len(relayed))
		}
		for index, call := range calls {
			if !bytes.Equal(call.Sent, relayed[index]) {
				t.Fatalf("the broker changed the stream of call %d", index)
			}
		}
		if chunks := bytes.Count(relayed[0], []byte(`{"e2e":`)); chunks != 40 {
			t.Fatalf("the answer came in %d chunks, wanted 40", chunks)
		}
		world.cutAt(ctx, 0, 1, dana)

		// Step 3: a relay that changes, repeats, exchanges or leaves out chunks, or ends early. Each answer stops there: her
		// app and ur infer show the words before the fault and none after it, and the call is not made again.
		altered := userTeepPassage("Osprey canary:", 34)
		unopened := []sidecar.Id{}
		for _, test := range []struct {
			fault computetest.FakeBrokerFault
			chunk int
			code  sidecar.InferErrorCode
			why   string
			// the last of the passage's words to be shown, and one before it that never came
			last int
			lost int
		}{
			{fault: computetest.FakeBrokerFaultFlipChunk, chunk: 7, code: sidecar.InferErrorTeeUnverified, why: userTeepStopped, last: 6},
			{fault: computetest.FakeBrokerFaultReplayChunk, chunk: 3, code: sidecar.InferErrorTeeUnverified, why: userTeepStopped, last: 4},
			{fault: computetest.FakeBrokerFaultSwapChunk, chunk: 20, code: sidecar.InferErrorEngineFailed, why: userTeepSwapped, last: 21, lost: 20},
			{fault: computetest.FakeBrokerFaultDropChunk, chunk: userTeepLongWord, code: sidecar.InferErrorEngineFailed, why: userTeepMissing, last: userTeepLongWord - 1},
			{fault: computetest.FakeBrokerFaultCutChunks, chunk: 30, code: sidecar.InferErrorEngineFailed, why: userTeepCutOff, last: 29},
		} {
			if err := broker.SetChunk(test.fault, test.chunk); err != nil {
				t.Fatal(err)
			}
			before := len(service.Calls())
			for range 2 {
				world.scriptTurn(&computetest.FakeTeeTurn{Text: altered, Usage: userTeepPassageUsage(altered)})
			}
			requireShown := func(where string, text string) {
				places := userTeepWords(text)
				if len(places) == 0 || slices.Max(places) != test.last || test.lost != 0 && slices.Contains(places, test.lost) {
					t.Fatalf("%s: %s shows the words %v, wanted none after %d and not %d", test.fault, where, places, test.last, test.lost)
				}
			}
			asked := dana.newAgent(strings.ReplaceAll(string(test.fault), "_", "-"), userTeeModel, sidecar.HarnessHedgeOff)
			turn := asked.awaitRefusal(ctx, asked.send("Juniper canary: where is the buoy?"), test.code, test.why)
			requireShown("the answer arriving in her app", userTeepArrived(turn.events))
			for _, event := range turn.events {
				encoded, err := event.Json()
				if err != nil {
					t.Fatal(err)
				}
				if places := userTeepWords(string(encoded)); 0 < len(places) && test.last < slices.Max(places) {
					t.Fatalf("%s: her app was given words past the fault: %s", test.fault, encoded)
				}
			}
			output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "infer", "--model="+userTeeModel, "Juniper canary: where is the buoy?"))
			if err == nil || !strings.Contains(string(output), string(test.code)) || !strings.Contains(string(output), test.why) {
				t.Fatalf("%s: ur infer says %q, %v", test.fault, output, err)
			}
			requireShown("ur infer", string(output))
			if made := len(service.Calls()) - before; made != 2 || broker.Count(test.fault) != 2 {
				t.Fatalf("%s: the seller opened %d calls and the broker altered %d, wanted two of each", test.fault, made, broker.Count(test.fault))
			}
			if test.code == sidecar.InferErrorTeeUnverified {
				unopened = append(unopened, asked.runId)
			}
		}

		// A chunk missing from the middle of a tool call, four words before it: too few tokens to be missed, so what is left
		// of the arguments has to read whole, and the tool never runs.
		if err := broker.SetChunk(computetest.FakeBrokerFaultDropChunk, 6); err != nil {
			t.Fatal(err)
		}
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "Let me look first.",
			ToolCalls: []*computetest.FakeTeeToolCall{{Id: "call-read", Name: "read", Arguments: `{"path":"tides.txt"}`}}})
		broken := dana.newAgent("broken-call", userTeeModel, sidecar.HarnessHedgeOff)
		broken.writeFile("tides.txt", "Cedar canary: high water at six.\n")
		turn = broken.awaitRefusal(ctx, broken.send("Juniper canary: when is high water?"), sidecar.InferErrorEngineFailed, userTeepBroken)
		if answers := turn.toolAnswers(); len(answers) != 0 {
			t.Fatalf("a tool ran on arguments with a part missing: %q", answers)
		}
		world.lieTeep(broker)

		// Also: an answer that streams past the most the call was admitted for is cut there, and costs that much. Each of
		// its 40 words counts 128 tokens, so the 33rd is the first past the model's 4,096.
		long := &strings.Builder{}
		for place := range 40 {
			fmt.Fprintf(long, "seaswell%02d%s ", place+1, strings.Repeat("~", 149))
		}
		world.scriptTurn(&computetest.FakeTeeTurn{Text: long.String(), RecordNone: true,
			Usage: &computetest.FakeInferenceUsage{InputTokens: userTeepStreamInput, OutputTokens: 40 * 128}})
		endless := dana.newAgent("endless", userTeeModel, sidecar.HarnessHedgeOff)
		turn = endless.awaitRefusal(ctx, endless.send("Juniper canary: tell me all of it."), sidecar.InferErrorEngineFailed, userTeepCutOff)
		if places := userTeepWords(userTeepArrived(turn.events)); len(places) != userTeeMaxOutput/128 || slices.Max(places) != userTeeMaxOutput/128 {
			t.Fatalf("an answer past its hold showed the words %v, wanted the first %d", places, userTeeMaxOutput/128)
		}
		capped := world.authority.units(&computeservice.ComputeUsage{ModelId: userTeeModelId, InputTokens: userTeepStreamInput, OutputTokens: userTeeMaxOutput})
		agent.requireServed(ctx, "And low water?", "At noon.", userTeeRegion)
		world.requireScriptSpent(0)

		// Her record holds each answer that came whole with the machine that gave it, and of those that did not open that
		// they were refused.
		whole := 0
		for _, call := range dana.modelCalls(ctx) {
			if call.runId == agent.runId {
				world.requireTeepAttested(call.body, started)
				whole += 1
			}
		}
		if whole != 3 {
			t.Fatalf("the record holds %d of the three calls whose answers came whole: %s", whole, dana.recordState())
		}
		dana.requireTeepRefusalsRecorded(ctx, unopened...)

		// Holds: nothing of a request or an answer is outside her device and the machine, and she paid what the answers
		// said, whoever altered them after, and the hold of the one past it.
		texts := []string{"Juniper canary", "Maple canary", "Cedar canary", "Osprey canary", "seaswell"}
		world.requireTeepSealed(texts...)
		private := map[string]string{}
		for _, text := range texts {
			private["TEEP-4 "+text] = text
		}
		world.requireSpent(ctx, directFixtureFunding, world.recordedNanoUsd()+capped, dana)
		world.requirePrivate(private)
	})
}
