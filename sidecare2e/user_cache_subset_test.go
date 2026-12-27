//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-7's Messages half: an API that caches a request's tools first, where a child of fewer tools still lists its
// parent's, and the Harness refuses the ones it doesn't hold.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's second agent, on a model that speaks Messages, whose child holds half its tools and calls one it doesn't.
func TestE2eUserCache7Messages(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-7")
	closing := newUserCacheClose(t, stock)
	const (
		task  = "Have a helper read the fixture tide log, then tell me its total."
		brief = "Read tide.txt and give its total."
	)
	model := &userCacheFormsModel{id: "fixture-messages", family: "synthetic-m", api: sidecar.InferApiMessages,
		cache: userCacheFormsMarked(map[time.Duration]int64{5 * time.Minute: 125, time.Hour: 200})}
	parentTools := []string{"read", "ls", "grep", "find", "write", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}
	childTools := []string{"find", "grep", "ls", "read"}
	held, err := json.Marshal(childTools)
	if err != nil {
		t.Fatal(err)
	}
	var parentTurns, childTurns atomic.Int64
	respond := func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		answer := &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 16}}
		if userCacheIsReview(call.Body) {
			answer.Deltas = []string{irevPass}
			return answer
		}
		// a child is told its brief and nothing of its parent's conversation
		isParent, step := bytes.Contains(call.Body, []byte(task)), int64(0)
		if isParent {
			step = parentTurns.Add(1)
		} else {
			step = childTurns.Add(1)
		}
		switch {
		case isParent && step == 1:
			// a run writes what it understood before it launches anyone
			answer.ToolCalls = []*computetest.ScriptedToolCall{{Id: "plan-1", Name: sidecar.AgentToolWorkPlan, Arguments: userCache7Plan}}
		case isParent && step == 2:
			answer.ToolCalls = []*computetest.ScriptedToolCall{{Id: "launch-1", Name: sidecar.HarnessToolAgentLaunch,
				Arguments: fmt.Sprintf(`{"name":"helper","model":%q,"instructions":%q,"tools":%s}`, model.name(), brief, held)}}
		case isParent && step == 3:
			answer.ToolCalls = []*computetest.ScriptedToolCall{{Id: "wait-1", Name: sidecar.HarnessToolAgentWait, Arguments: `{"agent":"helper"}`}}
		case !isParent && step == 1:
			answer.ToolCalls = []*computetest.ScriptedToolCall{{Id: "write-1", Name: "write", Arguments: `{"path":"outside.txt","content":"not the helper's to write"}`}}
		default:
			answer.Deltas = []string{"The tide log adds up to 42."}
		}
		return answer
	}
	runUserCacheFormsCase(t, newUserCacheFormsSeller([]*userCacheFormsModel{model}, respond), time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		dana := newUserCacheFormsDevice(t, ctx, world, "dana-cache-messages")
		agent := dana.newAgent(t, "dana-tides", model, parentTools, map[string]string{"tide.txt": "The fixture tide log: 20 and 22.\n"})
		stock.at(0, 2, func() { world.cut(ctx, "Dana's prompt", dana) })
		if reason, _ := dana.deliver(t, ctx, agent, task); reason != sidecar.HarnessStopEnded {
			t.Fatalf("the run ended as %q", reason)
		}
		made := world.provider.Calls()
		calls := slices.DeleteFunc(slices.Clone(made), func(call *computetest.FakeInferenceCall) bool { return userCacheIsReview(call.Body) })
		if len(calls) != 6 || len(made) != len(calls)+1 || len(world.provider.Refusals()) != 0 {
			t.Fatalf("%d calls and %d reviews reached the seller and it refused %d, the last call\n%s", len(calls), len(made)-len(calls), len(world.provider.Refusals()), made[len(made)-1].Body)
		}
		requests, helper := make([]*userCacheFormsRequest, len(calls)), []int{}
		for index, call := range calls {
			requests[index] = readUserCacheFormsRequest(t, model.api, call.Body)
			if !bytes.Equal(requests[index].members["tools"], requests[0].members["tools"]) {
				t.Fatalf("call %d lists other tools than the parent's first", index+1)
			}
			if !bytes.Contains(call.Body, []byte(task)) {
				helper = append(helper, index)
			}
		}
		listed := []struct{ Name string }{}
		if err := json.Unmarshal(requests[0].members["tools"], &listed); err != nil || len(listed) != len(parentTools) {
			t.Fatalf("the parent lists %v, %v", listed, err)
		}

		// the parent plans, launches, waits and answers, and its child asks twice meanwhile
		if len(helper) != 2 || helper[0] == 0 {
			t.Fatalf("the child made the calls %v of %d", helper, len(calls))
		}
		parent, child, refused := requests[0], requests[helper[0]], requests[helper[1]]
		heads := [][]byte{[]byte(strings.Join(child.blocks[:child.head+1], "\n")), []byte(strings.Join(parent.blocks[:parent.head+1], "\n"))}
		if !bytes.Equal(heads[0], heads[1]) {
			t.Fatalf("the child's head is not its parent's from byte %d\nthe child's\n%s\nits parent's\n%s", userCacheAlike(heads[0], heads[1]), heads[0], heads[1])
		}
		if !bytes.Contains(calls[helper[0]].Body, []byte(brief)) {
			t.Fatalf("the child's request does not hold its brief\n%s", calls[helper[0]].Body)
		}
		shared := len(parent.members["tools"])
		for _, block := range parent.blocks[:parent.head+1] {
			shared += len(block)
		}
		if read, want := calls[helper[0]].Usage.CachedInputTokens, uint64(shared/userCacheFormsTokenBytes); read < want*95/100 || want < 1024 {
			t.Fatalf("the child read %d tokens of the %d in its parent's head", read, want)
		}
		if answer := refused.blocks[len(refused.blocks)-1]; !strings.Contains(answer, "That tool is unavailable") || strings.Contains(answer, `\"write\"`) {
			t.Fatalf("the child's call outside its tools was answered %s", answer)
		}
		if _, err := os.Stat(filepath.Join(dana.workspace, "outside.txt")); !os.IsNotExist(err) {
			t.Fatalf("the child's refused call wrote its file: %v", err)
		}
		stock.at(1, 2, func() { world.cut(ctx, "the bill", dana) })
		world.checkCharges(ctx, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{dana: made})
		// the reviewer's call is in its verdict
		dana.requireRecord(t, ctx, len(calls))
		agent.Close()
		closing.Screens().Says(userTeeLaptop, userTeeView, "The tide log adds up to 42.", "That tool is unavailable")
		world.requirePrivate(closing, map[string]string{"the task": task, "a brief": brief, "the answer": "The tide log adds up to 42."}, nil)
		closing.finish(ctx, t)
		stock.finish(t)
	})
}
