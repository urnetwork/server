//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What PAR-11 to PAR-14 share: Dana's laptop and phone in the private hosted
// world, a laptop clock the case can move, a model scripted by what a call asks
// rather than by the order agents happen to call in, and a record of every wait
// event the Harness emits.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userParChecklistPath   = "AGENTS.md"
	userParChecklistBefore = "# Release\n"
	userParChecklistAfter  = "# Release\nRun the staging checklist first.\n"
	// how long the laptop holds a run it has claimed, past any jump of its clock
	userParClaim = time.Hour
)

// The laptop's clock: the machine's own time plus what the case
// moved it by, so the platform's connections go on as usual while a person's
// four minutes pass at once. A move fires every timer it passes, as a laptop
// that slept through them does.
type userParClock struct {
	stateLock sync.Mutex
	offset    time.Duration
	// the time a held clock reads, zero while it runs
	held   time.Time
	timers map[*userParTimer]bool
}

// One timer still to fire: its time on the case's clock and the machine's timer
// set for it.
type userParTimer struct {
	at   time.Time
	call func()
	real *time.Timer
}

// A clock at the machine's time, with no timer.
func newUserParClock() *userParClock {
	return &userParClock{timers: map[*userParTimer]bool{}}
}

// The time it is held at, or the machine's moved by the offset. The caller holds the state lock.
func (self *userParClock) nowWithLock() time.Time {
	if !self.held.IsZero() {
		return self.held
	}
	return time.Now().Add(self.offset)
}

// See sidecar.Clock.
func (self *userParClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.nowWithLock()
}

// See sidecar.Clock.
func (self *userParClock) After(timeout time.Duration) <-chan time.Time {
	return self.AfterAt(self.Now().Add(timeout))
}

// See sidecar.Clock.
func (self *userParClock) AfterFunc(timeout time.Duration, call func()) func() bool {
	return self.AfterFuncAt(self.Now().Add(timeout), call)
}

// Fires once the clock reaches at.
func (self *userParClock) AfterAt(at time.Time) <-chan time.Time {
	fired := make(chan time.Time, 1)
	self.AfterFuncAt(at, func() { fired <- self.Now() })
	return fired
}

// Calls call once the clock reaches at, unless the func it answers stops it first.
func (self *userParClock) AfterFuncAt(at time.Time, call func()) func() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	timer := &userParTimer{at: at, call: call}
	self.timers[timer] = true
	timer.real = time.AfterFunc(max(0, at.Sub(self.nowWithLock())), func() { self.fire(timer) })
	return func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.timers[timer] {
			return false
		}
		delete(self.timers, timer)
		timer.real.Stop()
		return true
	}
}

// Runs a timer once, whichever of its own time and a move of the clock reached
// it first.
func (self *userParClock) fire(timer *userParTimer) {
	self.stateLock.Lock()
	armed := self.timers[timer]
	delete(self.timers, timer)
	self.stateLock.Unlock()
	if armed {
		timer.call()
	}
}

// Moves the clock on, firing each timer the move passes in the order of its time.
func (self *userParClock) Advance(duration time.Duration) {
	self.stateLock.Lock()
	self.offset += duration
	if !self.held.IsZero() {
		self.held = self.held.Add(duration)
	}
	now := self.nowWithLock()
	var due []*userParTimer
	for timer := range self.timers {
		if timer.at.After(now) {
			timer.real.Reset(timer.at.Sub(now))
			continue
		}
		timer.real.Stop()
		due = append(due, timer)
	}
	self.stateLock.Unlock()
	slices.SortFunc(due, func(a, b *userParTimer) int { return a.at.Compare(b.at) })
	for _, timer := range due {
		self.fire(timer)
	}
}

// Holds the time still until the answer is called: what runs meanwhile takes no
// time at all. Timers go on by the machine's.
func (self *userParClock) Hold() (resume func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.held = self.nowWithLock()
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.offset = time.Until(self.held)
		self.held = time.Time{}
	})
}

// One answer of the model: the calls it is for, by what they ask,
// and the turn it plays for one.
type userParRule struct {
	match func(call *sidecar.InferCall) bool
	turn  func(call *sidecar.InferCall) *computetest.ScriptedTurn
	// how many calls it still answers, negative for any number
	count int
}

// Answers each call by the first rule that takes it. Two agents of
// one run call in no fixed order, and a pushed result can resume either, so a
// script played in order would be a race.
type userParModel struct {
	*computetest.ScriptedModel
	clock sidecar.Clock

	stateLock sync.Mutex
	rules     []*userParRule
	calls     []*computetest.ScriptedCall
	// each message a rule answers, as the case wrote it
	texts []string
	// what each call asked as it came, for a case that fails
	asked []string
}

// The model every agent of a stack calls, with more models in its manifest where a case names them.
func newUserParModel(t testing.TB, clock sidecar.Clock, more ...*sidecar.InferManifestModel) *userParModel {
	t.Helper()
	models := append([]*sidecar.InferManifestModel{computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)}, more...)
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Clock: clock, Models: models})
	if err != nil {
		t.Fatal(err)
	}
	return &userParModel{ScriptedModel: model, clock: clock}
}

// Adds a rule before the ones a call falls through to.
func (self *userParModel) rule(count int, match func(*sidecar.InferCall) bool, turn func(*sidecar.InferCall) *computetest.ScriptedTurn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rules = append(self.rules, &userParRule{match: match, turn: turn, count: count})
}

// One answer to the person's or another run's message that holds text.
func (self *userParModel) onText(text string, turn *computetest.ScriptedTurn) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.texts = append(self.texts, text)
	}()
	self.rule(1, func(call *sidecar.InferCall) bool {
		return slices.ContainsFunc(userParAsked(call), func(message *sidecar.InferMessage) bool {
			return message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), text)
		})
	}, func(*sidecar.InferCall) *computetest.ScriptedTurn { return turn })
}

// One answer to the results of a batch that holds callId, made from that result.
func (self *userParModel) onResult(callId string, turn func(result string) *computetest.ScriptedTurn) {
	self.rule(1, func(call *sidecar.InferCall) bool {
		_, held := userParResult(call, callId)
		return held
	}, func(call *sidecar.InferCall) *computetest.ScriptedTurn {
		result, _ := userParResult(call, callId)
		return turn(result)
	})
}

// One answer to a prompt that writes: the agent notes what it understood, and
// then plays turn. A prompt's first write waits for that note (DESIGN-COMPUTE.md
// §33.6), so every model is told to make it first.
func (self *userParModel) onWork(t testing.TB, planId, text string, turn *computetest.ScriptedTurn) {
	t.Helper()
	self.onText(text, userParCalls("", userParPlan(t, planId, text)))
	self.onResult(planId, func(string) *computetest.ScriptedTurn { return turn })
}

// Says what a failed case's model was asked: a tool's refusal reaches only it.
func (self *userParModel) explain(t testing.TB) {
	if !t.Failed() {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	t.Logf("the model was asked:\n%s", strings.Join(self.asked, "\n"))
}

// What the call asks: its messages since the model last answered. The Harness
// may put its own guidance after a prompt or a result, so neither need be last.
func userParAsked(call *sidecar.InferCall) []*sidecar.InferMessage {
	asked := []*sidecar.InferMessage{}
	for _, message := range call.Request.Messages {
		switch {
		case message == nil:
		case message.Role == sidecar.InferRoleAssistant:
			asked = asked[:0]
		default:
			asked = append(asked, message)
		}
	}
	return asked
}

// What callId's tool answered, among what the call asks, without the line on the
// run's turns and waits that the Harness puts after a batch's last result.
func userParResult(call *sidecar.InferCall, callId string) (string, bool) {
	for _, message := range userParAsked(call) {
		if message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
			result, _, _ := strings.Cut(message.Text(), "\n[sidecar] turn ")
			return result, true
		}
	}
	return "", false
}

// What the model answers where the Harness has it judge a delivery, or a write that needs the person, before they are
// asked (DESIGN-COMPUTE.md §49.5): it passes, and the person decides.
const (
	userParReviewAsk  = "Independently judge the delivery."
	userParReviewPass = `{"pass":true,"severity":"none","reasons":[],"criteria":["The change is the one the task asked for."]}`
)

// Whether the call is that review, by its own system message alone.
func userParReviews(call *sidecar.InferCall) bool {
	return slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool {
		return message != nil && message.Role == sidecar.InferRoleSystem && strings.HasPrefix(message.Text(), userParReviewAsk)
	})
}

// Plays the first rule's turn, or a plain acknowledgment where a later result
// resumed an agent the case asks nothing more of.
func (self *userParModel) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	turn := func() *computetest.ScriptedTurn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if userParReviews(call) {
			return userParText(userParReviewPass)
		}
		for i, message := range userParAsked(call) {
			if message.Role != sidecar.InferRoleSystem {
				self.asked = append(self.asked, fmt.Sprintf("%d.%d %s %s: %.600q", len(self.calls)+1, i, message.Role, message.ToolCallId, message.Text()))
			}
		}
		for _, rule := range self.rules {
			if rule.count != 0 && rule.match(call) {
				rule.count--
				return rule.turn(call)
			}
		}
		return userParText("Noted.")
	}()
	player, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Clock: self.clock, Turns: []*computetest.ScriptedTurn{turn}})
	if err != nil {
		return err
	}
	err = player.Generate(ctx, call, emit)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls = append(self.calls, player.Calls()...)
	return err
}

// The calls answered so far, in the order they ended.
func (self *userParModel) answered() []*computetest.ScriptedCall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.calls)
}

// The first line of each message a person sent, once each, the ones long enough
// that only they could match.
func (self *userParModel) said() []string {
	texts := map[string]bool{}
	for _, call := range self.answered() {
		for _, message := range call.Request.Messages {
			line, _, _ := strings.Cut(strings.TrimSpace(message.Text()), "\n")
			if message.Role == sidecar.InferRoleUser && userParPrivateMinByteCount <= len(line) {
				texts[line] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(texts))
}

// A turn of text alone.
func userParText(text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Text: []string{text}, Usage: &sidecar.InferUsage{InputTokens: 11, OutputTokens: 5}}
}

// A turn that makes calls, with text before them where there is any.
func userParCalls(text string, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	turn := &computetest.ScriptedTurn{ToolCalls: calls, Usage: &sidecar.InferUsage{InputTokens: 13, OutputTokens: 7}}
	if text != "" {
		turn.Text = []string{text}
	}
	return turn
}

// The call that notes what the agent understood of one prompt: a plan of one step.
func userParPlan(t testing.TB, callId, goal string) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: callId, Name: sidecar.AgentToolWorkPlan, Arguments: string(userProgramJson(t, map[string]any{
		"goal": goal, "done": "It is written and saved.", "deadline": "in an hour", "first_pass": []string{"work"},
		"steps": []map[string]any{{"id": "work", "title": goal, "state": "doing"}},
	}))}
}

// Every wait event a Harness emitted, in order.
type userParWaits struct {
	stateLock sync.Mutex
	records   []*sidecar.HarnessWaitRecord
	changed   chan struct{}
	// how the runs heard here ended and settled, for a wait that never comes: a run that is over waits for nothing any more
	settled []string
}

// A log of waits that has heard none yet.
func newUserParWaits() *userParWaits {
	return &userParWaits{changed: make(chan struct{})}
}

// Keeps a wait event and wakes whoever awaits one.
func (self *userParWaits) take(event *sidecar.HarnessEvent) {
	if event.Type == sidecar.HarnessEventAgentEnd || event.Type == sidecar.HarnessEventAgentSettled {
		// the reason stands at the end of the event
		line, _ := json.Marshal(event)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.settled = append(self.settled, string(line[max(0, len(line)-600):]))
		return
	}
	record := event.Wait()
	if record == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.records = append(self.records, record)
	close(self.changed)
	self.changed = make(chan struct{})
}

// Every wait so far.
func (self *userParWaits) all() []*sidecar.HarnessWaitRecord {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.records)
}

// The first wait event that holds, waiting for it.
func (self *userParWaits) await(ctx context.Context, t testing.TB, what string, holds func(*sidecar.HarnessWaitRecord) bool) *sidecar.HarnessWaitRecord {
	t.Helper()
	for {
		self.stateLock.Lock()
		changed := self.changed
		for _, record := range self.records {
			if holds(record) {
				self.stateLock.Unlock()
				return record
			}
		}
		self.stateLock.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			seen := []string{}
			for _, record := range self.all() {
				seen = append(seen, record.Row+" "+record.Phase)
			}
			self.stateLock.Lock()
			settled := self.settled[max(0, len(self.settled)-3):]
			self.stateLock.Unlock()
			t.Fatalf("no wait event for %s: %v; seen %v\nthe last runs settled as\n%s\nthe agents at work stand at\n%s", what, ctx.Err(), seen,
				strings.Join(settled, "\n"), userParAgentStacks())
		}
	}
}

// Where each goroutine of an agent's run stands, by its innermost calls.
func userParAgentStacks() string {
	buffer := make([]byte, 16<<20)
	stands := []string{}
	for _, stack := range strings.Split(string(buffer[:runtime.Stack(buffer, true)]), "\n\n") {
		if !strings.Contains(stack, "sidecar.(*harnessAgent).runPrompt") {
			continue
		}
		calls := []string{}
		for _, line := range strings.Split(stack, "\n") {
			if !strings.HasPrefix(line, "\t") {
				calls = append(calls, "  "+line)
			}
		}
		stands = append(stands, strings.Join(calls[:min(len(calls), 24)], "\n"))
	}
	return strings.Join(stands, "\n\n")
}

// The start of a wait of row by the call callId, or by any where it is empty.
func (self *userParWaits) start(ctx context.Context, t testing.TB, row, callId string) *sidecar.HarnessWaitRecord {
	t.Helper()
	return self.await(ctx, t, row+"'s start", func(record *sidecar.HarnessWaitRecord) bool {
		return record.Phase == sidecar.HarnessWaitPhaseStart && record.Row == row && (callId == "" || record.CallId == callId)
	})
}

// The end of the wait start opened.
func (self *userParWaits) end(ctx context.Context, t testing.TB, start *sidecar.HarnessWaitRecord) *sidecar.HarnessWaitRecord {
	t.Helper()
	return self.await(ctx, t, start.Row+"'s end", func(record *sidecar.HarnessWaitRecord) bool {
		return record.Phase == sidecar.HarnessWaitPhaseEnd && record.Id == start.Id
	})
}

// Time waited by cause over the runs, as their ended wait events say, and how
// many of them there are.
func (self *userParWaits) byCause(runIds ...sidecar.Id) (map[sidecar.HarnessWaitCause]int64, map[sidecar.HarnessWaitCause]int64) {
	waitedMs, counts := map[sidecar.HarnessWaitCause]int64{}, map[sidecar.HarnessWaitCause]int64{}
	for _, record := range self.all() {
		if record.Phase == sidecar.HarnessWaitPhaseEnd && slices.Contains(runIds, record.RunId) {
			waitedMs[record.Cause] += record.DurationMs
			counts[record.Cause]++
		}
	}
	return waitedMs, counts
}

// Every wait that started ended, once, under the same row, cause and holds, and
// says how and after how long. The rows waited on are answered.
func (self *userParWaits) check(t testing.TB) []string {
	t.Helper()
	starts := map[uint64]*sidecar.HarnessWaitRecord{}
	ended := map[uint64]bool{}
	rows := map[string]bool{}
	for _, record := range self.all() {
		rows[record.Row] = true
		if record.Phase == sidecar.HarnessWaitPhaseStart {
			if starts[record.Id] != nil || record.Ended != "" || record.On == "" || record.Started.IsZero() || record.RunId == (sidecar.Id{}) {
				t.Errorf("a wait of %s started without naming itself: %+v", record.Row, record)
			}
			starts[record.Id] = record
			continue
		}
		start := starts[record.Id]
		if start == nil || ended[record.Id] {
			t.Errorf("a wait of %s ended without one start: %+v", record.Row, record)
			continue
		}
		ended[record.Id] = true
		if record.Row != start.Row || record.Cause != start.Cause || record.On != start.On || record.Holds != start.Holds ||
			record.RunId != start.RunId || record.CallId != start.CallId || !record.Started.Equal(start.Started) ||
			!record.Deadline.Equal(start.Deadline) || record.Default != start.Default || record.DurationMs < 0 {
			t.Errorf("a wait of %s ended as another: %+v after %+v", record.Row, record, start)
		}
		switch record.Ended {
		case sidecar.HarnessWaitDone, sidecar.HarnessWaitCanceled:
		case sidecar.HarnessWaitDeadline:
			if record.Default == "" {
				t.Errorf("%s reached its deadline with no default", record.Row)
			}
		default:
			t.Errorf("%s ended as %q", record.Row, record.Ended)
		}
	}
	for id, start := range starts {
		if !ended[id] {
			t.Errorf("%s on %q started and never ended", start.Row, start.On)
		}
	}
	return slices.Sorted(maps.Keys(rows))
}

// The shortest text the privacy check looks for.
const userParPrivateMinByteCount = 20

// Where an Also case's chaos run loses EVS.
const userParBeforeRun = "before the case's first prompt"

// A scheduled run of a case: its variant and seed, and
// the added fault of a chaos run, one EVS outage at a checkpoint the seed picks.
type userParQualification struct {
	caseName   string
	variant    string
	seed       string
	checkpoint string
	chaos      bool
	scheduled  bool
	faults     int
	reached    map[string]bool
	// loses the store for a moment and brings it back, nil for the EVS block
	outage func(t testing.TB)
}

// The schedule the runner gave, or an unscheduled run of the first variant.
func userParQualificationFor(t testing.TB, caseName string, variants []string, checkpoints ...string) *userParQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	qualification := &userParQualification{caseName: caseName, variant: variants[0], reached: map[string]bool{}}
	if !legSet && !variantSet && !chaosSet {
		return qualification
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || !slices.Contains(variants, variant) || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s scheduling requires the stack leg, one of its variants %v, an explicit chaos mode and a canonical decimal seed", caseName, variants)
	}
	qualification.scheduled, qualification.variant, qualification.seed, qualification.chaos = true, variant, seedText, chaos == "1"
	qualification.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	return qualification
}

// At its chosen checkpoint a chaos run stops the store on what it holds, has a device
// hear of it and starts it again; the case then goes on as if nothing had happened.
func (self *userParQualification) at(t testing.TB, world *World, checkpoint string) {
	t.Helper()
	self.reached[checkpoint] = true
	if !self.chaos || checkpoint != self.checkpoint {
		return
	}
	if self.outage != nil {
		self.outage(t)
		self.faults++
		t.Logf("%s lost its store and got it back at %s", self.caseName, checkpoint)
		return
	}
	userEvsOutage(t, world)
	self.faults++
	t.Logf("%s lost EVS and got it back at %s", self.caseName, checkpoint)
}

// Prints the case's qualification line once everything it owes has passed.
func (self *userParQualification) report(t testing.TB) {
	t.Helper()
	if !self.scheduled || t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.reached[self.checkpoint] || self.faults != wantFaults {
		t.Fatalf("%s reached %v with %d added faults, want %d at %s", self.caseName, slices.Sorted(maps.Keys(self.reached)),
			self.faults, wantFaults, self.checkpoint)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.caseName, self.variant, self.seed, self.chaos, self.faults)
}

// Dana at work: a laptop whose Harness runs her agents, a phone
// that approves for them, and the `ur` command over the laptop's own daemon.
type userParStack struct {
	world       *World
	space       *sdk.NetworkSpace
	team        *WorldTeam
	laptop      *sidecart3.T3Device
	core        *sidecar.Sidecar
	phone       *userSdkPhone
	phoneRecord *sidecar.SidecarRecord
	writer      *sidecar.SidecarRecord
	gate        *sidecar.ApprovalGate
	harness     *sidecar.Harness
	model       *userParModel
	// all the store's front takes and answers
	privacy *sidecartest.PrivacyCapture
	clock   *userParClock
	waits   *userParWaits
	vaultId sidecar.Id
	shared  *sidecar.EvsRepo
	// the shared checklist's version before any agent changed it
	checklistVersion uint64
	terminal         *userGatewayCli
	desk             *sdk.Sidecar
}

// Opens the stack, runs the case and closes it, the Harness's waits checked last.
// configure changes the laptop's settings before it opens.
func withUserParStack(t *testing.T, name string, run func(testing.TB, context.Context, *userParStack), configure ...func(*sidecar.SidecarSettings)) {
	t.Helper()
	withUserParStackModels(t, name, nil, run, configure...)
}

// The same with more models on the laptop beside the one every case has.
func withUserParStackModels(t *testing.T, name string, models []*sidecar.InferManifestModel, run func(testing.TB, context.Context, *userParStack),
	configure ...func(*sidecar.SidecarSettings)) {
	t.Helper()
	withUserParStackWorld(t, name, models, func(*WorldSettings) {}, run, configure...)
}

// The same with the world's own settings adjusted, past those every case has.
func withUserParStackWorld(t *testing.T, name string, models []*sidecar.InferManifestModel, adjust func(*WorldSettings),
	run func(testing.TB, context.Context, *userParStack), configure ...func(*sidecar.SidecarSettings)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		clock := newUserParClock()
		model := newUserParModel(t, clock, models...)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		// the world gives each device it opens its own clock, and the clock moves by minutes, so a device needs api's own
		// time for its next proof (QD-757)
		world, space := newUserSdkWorld(t, func(world *WorldSettings) {
			world.T3.Sidecar.DeviceClock = clock
			world.T3.Sidecar.DateAnswers = true
			adjust(world)
		})
		defer world.Close()
		defer space.Close()
		defer model.explain(t)
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = name
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) {
			if settings.Harness == nil {
				settings.Harness = sidecar.DefaultHarnessSettings()
			}
			// an awake laptop renews its claim on a run every half minute, which a jump of its clock leaves no time for
			settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = userParClaim, userParClaim
			// a renewal that finds the store away ends the session (QD-2094)
			settings.Harness.SessionClaimRenewAfter = userParClaim / 2
			skill := *settings.Skill
			skill.StatusMinInterval = time.Second
			settings.Skill = &skill
			for _, change := range configure {
				change(settings)
			}
		}
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		stack := &userParStack{world: world, space: space, team: team, laptop: team.Owner.Devices()[0], model: model,
			clock: clock, waits: newUserParWaits(), privacy: sidecartest.NewPrivacyCapture()}
		userFindCaptureEvs(t, world, stack.privacy)
		stack.core = stack.laptop.Sidecar()
		if _, err := team.SaveAclPolicy(ctx, stack.laptop, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		// before the phone is here, whose app makes the vault itself where none stands
		if stack.vaultId, err = createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
			t.Fatal(err)
		}
		stack.phone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer stack.phone.close(t)
		userFindAdmitPhone(ctx, t, stack.laptop, stack.phone.app)
		registration, err := userBotAgentsClient(t, stack.laptop).RegisterMe(ctx, nil)
		if err != nil || registration == nil {
			t.Fatalf("prepare the signed agents repo: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, team.WorldNetwork, registration.AgentsRepoId, stack.vaultId)
		// the approval replica below opens the vault by this file
		userProgramWrite(ctx, t, stack.core.EvsClient().Repo(stack.vaultId), userBot5VaultPath, []byte(userBot5VaultNote))
		stack.writer = userProgramWriter(ctx, t, stack.laptop)
		if stack.gate, err = world.InstallApprovalGate(ctx, stack.laptop); err != nil {
			t.Fatal(err)
		}
		stack.phoneRecord = userBot5ApprovalReplica(ctx, t, stack.phone.app, stack.laptop, stack.vaultId)
		if stack.shared, err = team.CreateRepo(ctx, stack.laptop, protocol.RepoKind_REPO_KIND_GENERAL); err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, stack.laptop, stack.shared.RepoId(), team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		stack.checklistVersion = userProgramWrite(ctx, t, stack.shared, userParChecklistPath, []byte(userParChecklistBefore)).PathVersion

		if err := stack.core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		if stack.harness, err = stack.core.Harness(); err != nil {
			t.Fatal(err)
		}
		stack.harness.SetHost(userBotFileWorkspace(t.TempDir()))
		defer stack.harness.Subscribe(stack.waits.take)()
		stack.openTerminal(ctx, t)
		defer stack.desk.Close()
		run(t, ctx, stack)
		checkUserParPrivacy(t, stack.privacy, append(model.said(), userBot5VaultNote))
	})
}

// Nothing a person or a model wrote passed the store's front in a form anyone
// could read.
func checkUserParPrivacy(t testing.TB, privacy *sidecartest.PrivacyCapture, private []string) {
	t.Helper()
	if privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 || len(private) == 0 {
		t.Fatalf("the privacy check looks for %d texts in %d parts of requests and answers", len(private), privacy.ItemCount(sidecartest.PrivacyClassHandler))
	}
	for _, text := range private {
		if label := fmt.Sprintf("%.40q", text); len(text) < sidecartest.DefaultPrivacyCaptureSettings().SecretMinByteCount {
			// as short as a file's name: looked for as it is written, since its encodings turn up by chance
			privacy.Forbid(label, []byte(text))
		} else {
			privacy.AddSecret(label, []byte(text))
		}
	}
	for _, finding := range privacy.Scan() {
		t.Errorf("the store's front carried %s as %s in %s", finding.Needle, finding.Form, finding.Class)
	}
}

// Opens the laptop's daemon socket over its enrolled Sidecar, the `ur` command
// and the desktop app's SDK on it.
func (self *userParStack) openTerminal(ctx context.Context, t testing.TB) {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must name the built ur command")
	}
	directory, err := os.MkdirTemp("", "ur-par-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "par"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(self.core.Identity().NetworkId, self.core); err != nil {
		t.Fatal(err)
	}
	// as ur daemon registers them
	for _, method := range slices.Concat(daemon.HarnessMethods(), sidecar.ProgramDaemonMethods(daemon), sidecar.DaemonFileEditorMethods(daemon.Sidecars),
		sidecar.DaemonApprovalsAppMethods()) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	self.terminal = &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + home,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	desktop := sdk.DefaultSidecarSettings()
	desktop.Instance = instance
	if self.desk, err = sdk.NewSidecarRemote(nil, desktop); err != nil {
		t.Fatal(err)
	}
}

// Runs `ur` with args and answers what it printed.
func (self *userParStack) ur(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, args...))
	if err != nil {
		t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// The arguments of an evs_write to the shared repo.
func (self *userParStack) write(t testing.TB, callId, path, content string, version uint64) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: callId, Name: sidecar.HarnessToolEvsWrite, Arguments: string(userProgramJson(t, map[string]any{
		"repo": self.shared.RepoId().String(), "path": path, "content": content, "base_version": version,
	}))}
}

// Decides the approval the parked call waits on, on Dana's phone, and lets the
// laptop read the decision.
func (self *userParStack) decide(ctx context.Context, t testing.TB, approvalId sidecar.Id, decision string) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.app.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	s12SdkResult(ctx, t, "decide the pending call on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, decision, callback)
	})
	if err := flushCaseRecord(ctx, self.phoneRecord); err != nil {
		t.Fatal(err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// The call the run has parked, waiting for it.
func (self *userParStack) parked(ctx context.Context, t testing.TB, runId sidecar.Id, callId string) *sidecar.HarnessParkedCall {
	t.Helper()
	var parked *sidecar.HarnessParkedCall
	awaitPassiveVaultT3(t, ctx, callId+" parked on its approval", func(context.Context) (bool, error) {
		for _, call := range self.harness.ParkedCalls(runId) {
			if call.CallId == callId && call.ApprovalId != (sidecar.Id{}) {
				parked = call
				return true, nil
			}
		}
		return false, nil
	})
	return parked
}

// Writes a file from the phone, so the laptop holds nothing of it.
func (self *userParStack) writeFromPhone(ctx context.Context, t testing.TB, path, content string) {
	t.Helper()
	repo := self.phone.app.Core().EvsClient().Repo(self.shared.RepoId())
	awaitPassiveVaultT3(t, ctx, "the phone's write to the shared repo", func(ctx context.Context) (bool, error) {
		_, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		return err == nil, err
	})
}

// The agent's name in the program list's row, or an error where no program names
// it yet.
func userParProgramOf(ctx context.Context, core *sidecar.Sidecar, runId sidecar.Id) (*sidecar.ProgramStatus, error) {
	list, err := core.ProgramList()
	if err != nil {
		return nil, err
	}
	view, err := list.Statuses(ctx)
	if err != nil {
		return nil, err
	}
	for _, status := range view.Programs {
		if status.Run != nil && *status.Run == runId {
			return status, nil
		}
	}
	return nil, fmt.Errorf("no program of %d shows run %s", len(view.Programs), runId)
}

// Orders Appendix K's row names by number.
func userParCompareRows(a, b string) int {
	number := func(row string) int {
		value, _ := strconv.Atoi(strings.TrimPrefix(row, "K-"))
		return value
	}
	return cmp.Compare(number(a), number(b))
}
