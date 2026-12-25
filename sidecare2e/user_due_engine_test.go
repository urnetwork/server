//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-30's fixture: an engine on Dana's own device that answers from a rule for
// each agent and paces every answer, slower for each call once more than two
// share it. The device's memory and load are the case's own numbers, so the
// order the calls reach the engine in is the scheduler's alone.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due30Model = "local-small-off"
	due30Ask   = "Get the login page ready by 3:40 pm."
	due30Done  = "The login page is ready."

	// How the engine runs one call, alone or beside one other.
	due30FirstToken = 2 * time.Second
	due30Token      = 100 * time.Millisecond
	// With three or more sharing it, each call runs this many times slower,
	// though together they still put out more than two would.
	due30Slowdown = 1.3
	// The tokens of an answer nothing holds open.
	due30TokenCount = 20
	// What the loaded model holds in memory.
	due30ModelBytes = int64(2 * 1024 * 1024 * 1024)
)

// One call the engine ran.
type due30Call struct {
	// The agent and what its answer does, as "main/launch".
	key string
	// The end of the conversation it was sent, for a failure's log.
	asked  string
	start  time.Time
	tokens []time.Time
	end    time.Time
	// The most calls the engine held while this one ran, itself included.
	sharing int
}

// How long each of the call's tokens took between the first and the last given.
func (self *due30Call) pace(from, to int) time.Duration {
	return self.tokens[to].Sub(self.tokens[from]) / time.Duration(to-from)
}

// A local engine with a rule for an answer to every call. Safe for concurrent use.
type due30Engine struct {
	*computetest.ScriptedModel
	// The agents that draft what the first pass doesn't need.
	later []string
	// Which of them the entry agent waits for before its next call.
	waitMode string

	stateLock sync.Mutex
	changed   chan struct{}
	calls     []*due30Call
	active    map[*due30Call]bool
	// Answers which stream on until the test ends them.
	held map[string]chan struct{}
}

// Serves the model the bench measured weak, so the agent orders and delegates
// its own work and the Harness only admits it. The bench found it better at
// typed tools than at ur commands, whose agents wait names a single agent.
func newDue30Engine(t testing.TB, later []string, waitMode string, held ...string) *due30Engine {
	t.Helper()
	models := due26Models()
	weak := models[1]
	weak.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: due29MeasuredOn, TypedTools: sidecar.HarnessSwitchOn}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	self := &due30Engine{ScriptedModel: model, later: later, waitMode: waitMode, changed: make(chan struct{}),
		active: map[*due30Call]bool{}, held: map[string]chan struct{}{}}
	for _, key := range held {
		self.held[key] = make(chan struct{})
	}
	return self
}

// Ends a held answer at its next token.
func (self *due30Engine) release(key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if held := self.held[key]; held != nil {
		close(held)
		delete(self.held, key)
	}
}

// Copies of the calls so far, in the order they reached the engine.
func (self *due30Engine) seen() ([]due30Call, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	calls := make([]due30Call, 0, len(self.calls))
	for _, call := range self.calls {
		copied := *call
		copied.tokens = slices.Clone(call.tokens)
		calls = append(calls, copied)
	}
	return calls, self.changed
}

// What the work Dana agreed asks of the engine, each once: a call a device
// repeats, or one it loses, costs her the engine's time.
func (self *due30Engine) agreed(closing *caseClose, device string) {
	keys := []string{"main/plan", "main/launch", "main/wait", "main/write", "main/save", "main/finish", "main/done"}
	for _, name := range self.later {
		keys = append(keys, name+"/draft", name+"/review")
	}
	for _, key := range keys {
		closing.Effects().Did(due30Answer, device+" "+key)
	}
}

// Every call the device's engine took.
func (self *due30Engine) answered(device string) []string {
	calls, _ := self.seen()
	keys := make([]string, 0, len(calls))
	for _, call := range calls {
		keys = append(keys, device+" "+call.key)
	}
	return keys
}

// Whether the model has been loaded.
func (self *due30Engine) loaded() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.calls) != 0
}

// Wakes the test for each change it could be waiting on.
func (self *due30Engine) changedWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// Waits until the calls so far satisfy the condition.
func (self *due30Engine) await(ctx context.Context, t testing.TB, what string, wanted func(calls []due30Call) bool) []due30Call {
	t.Helper()
	for {
		calls, changed := self.seen()
		if wanted(calls) {
			return calls
		}
		select {
		case <-changed:
		case <-ctx.Done():
			var keys []string
			for _, call := range calls {
				keys = append(keys, fmt.Sprintf("%s (%d tokens, ended %t)", call.key, len(call.tokens), !call.end.IsZero()))
			}
			t.Fatalf("the engine never saw %s: %v (%v)", what, ctx.Err(), keys)
		}
	}
}

// Runs one call at the engine's pace. The tokens keep to their own schedule, so
// a late timer doesn't add up over an answer.
func (self *due30Engine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	key, text, tools := self.answer(call.Request.Messages)
	running := &due30Call{key: key, start: time.Now()}
	if count := len(call.Request.Messages); count != 0 {
		last := call.Request.Messages[count-1]
		running.asked = fmt.Sprintf("%v %.600s", last.Role, last.Text())
	}
	held := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.calls = append(self.calls, running)
		self.active[running] = true
		for other := range self.active {
			other.sharing = max(other.sharing, len(self.active))
		}
		self.changedWithLock()
		return self.held[key]
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		running.end = time.Now()
		delete(self.active, running)
		self.changedWithLock()
	}()
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	next, step := running.start, due30FirstToken
	for count := 1; ; count++ {
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if len(self.active) > 2 {
				step = time.Duration(float64(step) * due30Slowdown)
			}
		}()
		next = next.Add(step)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		step = due30Token
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			running.tokens = append(running.tokens, time.Now())
			self.changedWithLock()
		}()
		if held != nil {
			select {
			case <-held:
				held = nil
			default:
			}
		}
		if held != nil || count < due30TokenCount {
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventReasoning, Text: fmt.Sprintf("thought %d. ", count)})
			continue
		}
		if text != "" {
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: text})
		}
		for _, tool := range tools {
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallStart, ToolCall: &sidecar.InferToolCall{Id: tool.Id, Name: tool.Name}})
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallArgs, ToolCall: &sidecar.InferToolCall{Id: tool.Id, Arguments: tool.Arguments}})
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallEnd, ToolCall: tool})
		}
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 100, OutputTokens: uint64(count)}})
		return nil
	}
}

// The plan Dana agreed: the login page first, and three drafts later which
// share no file with it.
func (self *due30Engine) plan(finished bool) string {
	state := "todo"
	if finished {
		state = "done"
	}
	steps := []map[string]any{{"id": "login", "title": "Login page", "state": map[bool]string{false: "doing", true: "done"}[finished],
		"makes": []string{"login.html"}, "estimate": 8}}
	for _, name := range self.later {
		steps = append(steps, map[string]any{"id": name, "title": "Draft " + name, "state": state, "pass": "later", "makes": []string{name + ".md"}, "estimate": 2})
	}
	data, _ := json.Marshal(map[string]any{"goal": "Prepare the login page", "done": "The login page opens", "first_pass": []string{"login"},
		"estimate": 8, "deadline": "3:40 pm", "steps": steps})
	return string(data)
}

// The next step of whichever agent is asking, from the conversation it sent.
func (self *due30Engine) answer(messages []*sidecar.InferMessage) (key, text string, tools []*sidecar.InferToolCall) {
	last, lastCall, review := "", "", false
	for _, message := range messages {
		// An agent another agent launched has its result reviewed (§49.10).
		review = review || message.Role == sidecar.InferRoleSystem && strings.HasPrefix(message.Text(), "Independently judge the delivery.")
		if message.Role == sidecar.InferRoleUser {
			last = message.Text()
			for _, name := range self.later {
				if strings.Contains(last, due30Draft(name)) {
					if review {
						return name + "/review", `{"pass":true,"severity":"none","reasons":[],"criteria":["The draft is written."]}`, nil
					}
					return name + "/draft", "The " + name + " draft is written.", nil
				}
			}
		}
		if len(message.ToolCalls) != 0 {
			lastCall = message.ToolCalls[len(message.ToolCalls)-1].Id
		}
	}
	call := func(id, name string, arguments any) *sidecar.InferToolCall {
		data, _ := json.Marshal(arguments)
		return &sidecar.InferToolCall{Id: id, Name: name, Arguments: string(data)}
	}
	switch {
	case strings.Contains(last, "Grade the result."):
		return "main/grade", `[{"criterion":"the login page opens","met":true,"evidence":"` + due30Done + `"}]`, nil
	case lastCall == "":
		return "main/plan", "", []*sidecar.InferToolCall{{Id: "plan", Name: sidecar.AgentToolWorkPlan, Arguments: self.plan(false)},
			call("load", "tools_load", map[string]any{"names": []string{sidecar.HarnessToolAgentWait}})}
	case lastCall == "load":
		for _, name := range self.later {
			tools = append(tools, call("launch-"+name, sidecar.HarnessToolAgentLaunch, map[string]any{"name": name, "model": due30Model,
				"instructions": due30Draft(name), "tools": []string{"read"}, "paths": []string{name + ".md"}}))
		}
		return "main/launch", "", tools
	case strings.HasPrefix(lastCall, "launch-"):
		return "main/wait", "", []*sidecar.InferToolCall{call("wait", sidecar.HarnessToolAgentWait,
			map[string]any{"agents": self.later, "mode": self.waitMode})}
	case lastCall == "wait":
		return "main/write", "", []*sidecar.InferToolCall{call("write", "write", map[string]any{"path": "login.html", "content": "<!doctype html><title>Log in</title>"})}
	case lastCall == "write":
		for _, name := range self.later {
			tools = append(tools, call("save-"+name, "write", map[string]any{"path": name + ".md", "content": "# Draft\n"}))
		}
		return "main/save", "", tools
	case strings.HasPrefix(lastCall, "save-"):
		return "main/finish", "", []*sidecar.InferToolCall{{Id: "finish", Name: sidecar.AgentToolWorkPlan, Arguments: self.plan(true)}}
	}
	return "main/done", due30Done, nil
}

// What a later agent is asked to do.
func due30Draft(name string) string {
	return "Draft the text of " + name + ".md and answer with it."
}

// The device under the engine: enough memory for every call, and a moment when
// another program takes it.
type due30Host struct {
	engine    *due30Engine
	total     int64
	stateLock sync.Mutex
	short     bool
}

// Another program takes the device's memory, or gives it back.
func (self *due30Host) set(short bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.short = short
}

// Nothing here warns of memory. The next reading says so.
func (self *due30Host) WatchPressure(func()) func() { return func() {} }

// One reading of the device.
func (self *due30Host) Measure(_ context.Context, sample *sidecar.HarnessHostSample) error {
	sample.Physical, sample.Logical, sample.Load = 8, 8, 0.1
	sample.Battery, sample.Thermal = 1, "nominal"
	sample.Total, sample.Available = self.total, self.total*3/4
	if self.engine.loaded() {
		sample.Available -= due30ModelBytes
	}
	sample.Volumes = []sidecar.HarnessHostVolume{{Name: "workspace", Total: 1024 * 1024 * 1024 * 1024, Free: 512 * 1024 * 1024 * 1024}}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sample.Pressure = self.short
	return nil
}
