//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-7's TEE half: a run's other calls go where its prefix is warm. A retry, a fresh attempt and a child all go to
// the machine the run keeps, and the mentor's consults to one machine of the mentor's own.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache7Task   = "Count the boats in the fixture harbour notes, pier by pier, and tell me the total."
	userCache7Report = "I wrote report.md with the total."
	// What each child is told, and answers.
	userCache7Left  = "Count the boats at the left pier alone."
	userCache7Right = "Count the boats at the right pier alone."
	// What the run understood, which a run writes before it launches anyone.
	userCache7Plan = `{"goal":"Count both piers","done":"The total of both piers is told","first_pass":["piers"],"deadline":"in an hour","steps":[{"id":"piers","title":"Count each pier","state":"doing"}]}`
	// The consults of the run: one beside each of two failed checks, three the agent asks for, and one at delivery. A
	// release allows five.
	userCache7Consults = 6
	// The step the machines report a cached prefix in, in tokens.
	userCache7Step = 128
)

// The parts of a machine's opened request a prompt cache reads, as sent.
type userCache7Request struct {
	Messages []json.RawMessage
	Tools    []json.RawMessage
}

// Reads a request that a machine opened. One with a single message is no run's.
func readUserCache7Request(t testing.TB, body []byte) *userCache7Request {
	t.Helper()
	request := &userCache7Request{}
	if err := json.Unmarshal(body, request); err != nil || len(request.Messages) < 2 {
		t.Fatalf("a machine opened a request of %d messages: %v", len(request.Messages), err)
	}
	return request
}

// How many of the first parts two lists share.
func userCache7Shared(a []json.RawMessage, b []json.RawMessage) int {
	count := 0
	for count < min(len(a), len(b)) && bytes.Equal(a[count], b[count]) {
		count++
	}
	return count
}

// Requires call to have read at least prefix from its machine's cache.
func requireUserCache7Read(t testing.TB, name string, call *computetest.FakeTeeCall, prefix ...[]json.RawMessage) {
	t.Helper()
	count := 0
	for _, parts := range prefix {
		for _, part := range parts {
			count += len(part)
		}
	}
	want := uint64(count / userCacheFormsTokenBytes)
	if want < 1024+userCache7Step {
		t.Fatalf("%s shares %d tokens, too few for a cache to hold", name, want)
	}
	if call.Usage.CachedInputTokens+userCache7Step < want {
		t.Fatalf("%s read %d tokens of the %d it shares", name, call.Usage.CachedInputTokens, want)
	}
}

// The answer to the prompt whose events follow the first after of them is lost on its way: her app says that it may have
// been charged and asks her, and she has it asked for again.
func (self *userTeeAgent) retryLostAnswer(ctx context.Context, after int) {
	t := self.person.world.t
	t.Helper()
	events := self.person.events.until(ctx, self.id, after, sidecar.HarnessEventUiRequest, sidecar.HarnessEventAgentSettled)
	question := events[len(events)-1].UiRequest()
	if question == nil {
		t.Fatalf("%s settled with no question about its lost answer: %q", self.agent.Name(), self.await(ctx, after).failure)
	}
	if question.Method != sidecar.HarnessUiSelect || question.Facts == nil || !question.Facts.MaybeCharged ||
		!strings.HasSuffix(question.Message, sidecar.HarnessUiMaybeChargedText) || !slices.Contains(question.Options, sidecar.HarnessFailureRetry) {
		t.Fatalf("the app asked %q: %q with %q, not whether to pay for the lost answer again", question.Title, question.Message, question.Options)
	}
	if err := self.person.view.RespondUi(question.Id, fmt.Sprintf(`{"value":%q}`, sidecar.HarnessFailureRetry)); err != nil {
		t.Fatal(err)
	}
}

// Dana's agent on a TEE model, with a larger one as its mentor: a lost answer is asked for again on her word, two failed
// checks take a fresh attempt, and that attempt launches two children and asks its mentor three times.
func TestE2eUserCache7(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-7")
	closing := newUserCacheClose(t, stock)
	mentors := userTeeMachines(3)
	for index, machine := range mentors {
		machine.Id = fmt.Sprintf("mentor-%02d", index)
	}
	runUserCacheTeeCase(t, &userTeeWorldArgs{
		Instances: userTeeMachines(3), Mentor: mentors, CacheLifetime: 20 * time.Minute,
		Harness: func(settings *sidecar.HarnessSettings) { settings.MentorConsultCount = userCache7Consults },
	}, func(ctx context.Context, world *userCacheTeeWorld) {
		t := world.t
		dana := world.addPerson(ctx, "dana-cache-family")
		dana.cli.confirm(t, ctx, "for paid advice", "harness", "mentor", userTeeMentor, "--agent=dana-harbour")
		agent := dana.newAgent("dana-harbour", userTeeModel, sidecar.HarnessHedgeOff)
		agent.writeFile("notes.txt", "The fixture harbour: three boats at the left pier, two at the right.\n")

		var losing atomic.Bool
		world.ingress.setLose(func() bool { return losing.CompareAndSwap(true, false) })
		// the consult beside a failed check runs beside the worker's next turn, which is held until the consult came
		beside := make(chan struct{}, 2)
		awaitConsult := func([]byte) {
			select {
			case <-beside:
			case <-ctx.Done():
			}
		}
		// only the agent's own requests hold Dana's prompt, so a child and its parent, calling at once, take their own turns
		worker := func(turn *computetest.FakeTeeTurn) {
			turn.ModelId = userTeeModelId
			if turn.Match == "" {
				turn.Match = userCache7Task
			}
			world.answer(turn)
		}
		tools := func(calls ...*computetest.FakeTeeToolCall) *computetest.FakeTeeTurn {
			for index, call := range calls {
				call.Id = fmt.Sprintf("%s-%d", call.Name, index)
			}
			return &computetest.FakeTeeTurn{ToolCalls: calls}
		}
		launch := func(name string, brief string) *computetest.FakeTeeTurn {
			return tools(&computetest.FakeTeeToolCall{Name: sidecar.HarnessToolAgentLaunch, Arguments: fmt.Sprintf(`{"name":%q,"model":%q,"instructions":%q}`, name, userTeeModel, brief)})
		}
		wait := func(name string) *computetest.FakeTeeTurn {
			return tools(&computetest.FakeTeeToolCall{Name: sidecar.HarnessToolAgentWait, Arguments: fmt.Sprintf(`{"agent":%q}`, name)})
		}
		world.answerReview()
		world.answerReview()
		worker(tools(&computetest.FakeTeeToolCall{Name: "read", Arguments: `{"path":"notes.txt"}`}))
		worker(&computetest.FakeTeeTurn{Text: userCache7Report, OnOpen: func([]byte) { losing.Store(true) }})
		worker(&computetest.FakeTeeTurn{Text: userCache7Report})
		worker(&computetest.FakeTeeTurn{Text: userCache7Report, OnOpen: awaitConsult})
		plan := tools(&computetest.FakeTeeToolCall{Name: sidecar.AgentToolWorkPlan, Arguments: userCache7Plan})
		plan.OnOpen = awaitConsult
		worker(plan)
		worker(launch("left", userCache7Left))
		worker(wait("left"))
		worker(&computetest.FakeTeeTurn{Match: userCache7Left, Text: "Three boats at the left pier."})
		worker(launch("right", userCache7Right))
		worker(wait("right"))
		worker(&computetest.FakeTeeTurn{Match: userCache7Right, Text: "Two boats at the right pier."})
		questions := []string{}
		for ask := range 3 {
			questions = append(questions, fmt.Sprintf("Which pier should I check at step %d?", ask+1))
			worker(tools(&computetest.FakeTeeToolCall{Name: "mentor_ask", Arguments: fmt.Sprintf(`{"question":%q}`, questions[ask])}))
		}
		worker(&computetest.FakeTeeTurn{Text: "The two piers hold five boats."})
		for consult := range userCache7Consults {
			turn := &computetest.FakeTeeTurn{ModelId: userTeeMentorId, Text: "PASS"}
			switch {
			case consult < 2:
				turn.OnOpen = func([]byte) { beside <- struct{}{} }
			case consult < 2+len(questions):
				turn.Text = fmt.Sprintf("Look at pier %d again.", consult-1)
			}
			world.answer(turn)
		}

		stock.at(0, 2, func() { world.cut(ctx, dana) })
		after := agent.send(userCache7Task)
		agent.retryLostAnswer(ctx, after)
		turn := agent.await(ctx, after)
		if turn.failure != "" || turn.answer != "The two piers hold five boats." || world.seller.service.Remaining() != 0 {
			calls := world.seller.service.Calls()
			t.Fatalf("the run ended with %q, %q and %d answers unasked, its last call\n%s", turn.answer, turn.failure, world.seller.service.Remaining(), calls[len(calls)-1].Body)
		}
		asks := 0
		for _, event := range turn.events {
			switch event.Type {
			case sidecar.HarnessEventAutoRetryStart:
				t.Fatal("a call that may have been paid was made again by itself")
			case sidecar.HarnessEventUiRequest:
				asks++
			}
		}
		if asks != 1 || losing.Load() {
			t.Fatalf("the app asked Dana %d times about one lost answer", asks)
		}

		calls := map[string][]*computetest.FakeTeeCall{}
		for _, call := range world.callsBesideReviews(0, 2) {
			if call.Err != nil || call.Usage == nil {
				t.Fatalf("a call to %s failed: %v", call.InstanceId, call.Err)
			}
			calls[call.ModelId] = append(calls[call.ModelId], call)
		}
		workers, consults := calls[userTeeModelId], calls[userTeeMentorId]
		if len(workers) != 15 || len(consults) != userCache7Consults {
			t.Fatalf("%d calls reached the agent's model and %d its mentor", len(workers), len(consults))
		}
		for name, made := range calls {
			for index, call := range made {
				if call.InstanceId != made[0].InstanceId {
					t.Fatalf("call %d of %s went to %s, the run's prefix is on %s", index+1, name, call.InstanceId, made[0].InstanceId)
				}
			}
		}
		requests := make([]*userCache7Request, len(workers))
		for index, call := range workers {
			requests[index] = readUserCache7Request(t, call.Body)
		}
		first, lost, retry, attempt := requests[0], requests[1], requests[2], requests[4]

		if len(retry.Messages) != len(lost.Messages) || userCache7Shared(retry.Messages, lost.Messages) != len(lost.Messages) {
			t.Fatal("the retry asked another question than the call whose answer was lost")
		}
		requireUserCache7Read(t, "the retry", workers[2], lost.Tools, lost.Messages)

		// the head, where the run stands and Dana's prompt
		if len(first.Messages) != 3 || len(attempt.Messages) != 4 || userCache7Shared(attempt.Messages, first.Messages) != 3 ||
			!bytes.Contains(attempt.Messages[3], []byte("Attempt 2.")) || !bytes.Contains(attempt.Messages[3], []byte("no recorded write to report.md")) {
			t.Fatalf("the first request has %d messages and the fresh attempt's %d, not the same and why the last one failed", len(first.Messages), len(attempt.Messages))
		}
		requireUserCache7Read(t, "the fresh attempt", workers[4], first.Tools, first.Messages)

		for _, brief := range []string{userCache7Left, userCache7Right} {
			// a child is told its brief and nothing of its parent's conversation
			index := slices.IndexFunc(workers, func(call *computetest.FakeTeeCall) bool {
				return bytes.Contains(call.Body, []byte(brief)) && !bytes.Contains(call.Body, []byte(userCache7Task))
			})
			if index < 0 {
				t.Fatalf("no request is a child's with the brief %q", brief)
			}
			child := requests[index]
			if !bytes.Equal(child.Messages[0], first.Messages[0]) {
				t.Fatalf("the child's head is not its parent's from byte %d\nthe child's\n%s\nits parent's\n%s",
					userCacheAlike(child.Messages[0], first.Messages[0]), child.Messages[0], first.Messages[0])
			}
			// the child holds every tool of its parent's but the mentor
			shared := userCache7Shared(child.Tools, first.Tools)
			if len(child.Tools) != len(first.Tools)-1 || !bytes.Contains(first.Tools[shared], []byte(`"mentor_ask"`)) {
				t.Fatalf("a child lists %d tools, its parent %d, the first %d alike", len(child.Tools), len(first.Tools), shared)
			}
			requireUserCache7Read(t, "a child", workers[index], child.Messages[:1], child.Tools[:shared])
		}

		var before *userCache7Request
		for index, call := range consults {
			consult := readUserCache7Request(t, call.Body)
			if len(consult.Tools) != 0 {
				t.Fatalf("consult %d gives the mentor %d tools", index+1, len(consult.Tools))
			}
			asked := consult.Messages[len(consult.Messages)-1]
			if 0 < index {
				shared := userCache7Shared(consult.Messages, before.Messages)
				switch {
				case index-2 == 0 && shared < 2, index == userCache7Consults-1 && shared < 1:
					// the fresh attempt left the failed one's conversation, and the delivery's check reads none
					t.Fatalf("consult %d shares %d messages with the one before", index+1, shared)
				case index != 2 && index != userCache7Consults-1 && shared != len(before.Messages)-1:
					t.Fatalf("consult %d shares %d messages with the one before, which sent %d and its question", index+1, shared, len(before.Messages)-1)
				}
				requireUserCache7Read(t, fmt.Sprintf("consult %d", index+1), call, before.Messages[:shared])
			}
			if 2 <= index && index < 2+len(questions) && !bytes.Contains(asked, []byte(questions[index-2])) {
				t.Fatalf("consult %d does not end with the agent's question", index+1)
			}
			before = consult
		}

		pairs := dana.pairs()
		for conversation, machine := range map[string]string{"": workers[0].InstanceId, userTeeMentor: consults[0].InstanceId} {
			kept := slices.IndexFunc(pairs, func(pair *sidecar.InferTeePairForTest) bool { return pair.Conversation == conversation })
			if len(pairs) != 2 || kept < 0 || pairs[kept].RunId != agent.runId || pairs[kept].First.InstanceId != machine || pairs[kept].Second.InstanceId == machine {
				t.Fatalf("the device keeps %+v, not one pair for the run and one for its mentor", pairs)
			}
		}
		// what the calls held and paid stands on the broker's stores alone
		stock.at(1, 2, func() { world.cut(ctx, dana) })
		dana.events.settled(ctx, agent.agent.Id().String(), 0)
		closing.Screens().Says(userTeeLaptop, userTeeView, "The two piers hold five boats.", string(sidecar.HarnessEventUiRequest), sidecar.HarnessUiMaybeChargedText, "Two boats at the right pier.")
		// each answered turn of the agent's and its children's, and each consult; the lost answer is none of them, and the
		// reviewer's call is in its verdict
		world.finish(ctx, closing, dana, len(workers)-1+len(consults), map[string]string{"the task": userCache7Task,
			"a brief": userCache7Left, "a question": questions[0], "a file": "three boats at the left pier", "advice": "Look at pier 1 again."}, nil)
		stock.finish(t)
	})
}
