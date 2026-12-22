//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE: a run keeps to the person's time (INTEGRATION.md's DUE family).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// DUE-6. Sam's 30-minute run shows its time and its checked first pass after
// every turn, and never what the agent says about either.
func TestE2eUserDue6(t *testing.T) {
	qualification := readDue6Qualification(t, "DUE-6")
	weak := func(settings *sidecar.HarnessModelSettings) *sidecar.HarnessModelSettings {
		// a weak harness counts no single step before delivery unless the bench turned its checks on (§42.9)
		settings.StepChecks = sidecar.HarnessSwitchOn
		return settings
	}
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, weak(&sidecar.HarnessModelSettings{})),
		due6Model("due-weak-steered", sidecar.HarnessStrengthWeak, weak(&sidecar.HarnessModelSettings{PhaseSteers: sidecar.HarnessSwitchOn})),
		due6Model("due-phase", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineClock: "phase"}))
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Plan the garden party for " + desk.privacy.word("the guest of honor") + " in 30 minutes."
		for _, view := range []*due6PartyView{
			{model: "due-strong", clocks: due6PartyClocks(), steers: true},
			{model: "due-weak", clocks: due6PartyClocks()},
			{model: "due-weak-steered", clocks: due6PartyClocks(), steers: true},
			{model: "due-phase", clocks: due6PartyPhases(), steers: true},
		} {
			run := desk.agent(t, view.model, due6ModelName(view.model))
			news := run.play(ctx, t, prompt, view.turns(t))
			if view.model == "due-weak" && slices.ContainsFunc(news, func(text string) bool { return strings.Contains(text, due6WrapReminder) }) {
				t.Fatalf("the weak harness read a reminder\n%s", run.trace())
			}
			record := run.recorded(ctx, t)
			record.wantBounds(t, view.model, due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson})
			if stages := record.stages(); !slices.Equal(stages, []string{"delivered", "kept", "kept", "kept"}) {
				t.Fatalf("%s's record holds the deliveries %v", view.model, stages)
			}
			if deliveries := run.seen(sidecar.HarnessEventFirstPass); len(deliveries) != 1 {
				t.Fatalf("the app showed %d first passes of %s", len(deliveries), view.model)
			}
			if first := run.clock(t).FirstReady.Sub(run.requested); first < 14*time.Minute || 15*time.Minute < first {
				t.Fatalf("%s's first pass was ready after %s", view.model, first)
			}
			run.close(t)
		}
	})
	qualification.report(t)
}

// DUE-6, its Also. A run behind its target says by how much, one past its
// deadline says how long it is overdue, and one with no deadline says only the
// time it used.
func TestE2eUserDue6Behind(t *testing.T) {
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		run := desk.agent(t, "behind", due6ModelName("due-strong"))
		plan := &due6Plan{Goal: "Plan the garden party", Done: "Every part of the party plan parses", Deadline: "30 minutes"}
		for _, part := range []string{"rooms", "menu", "music", "seating", "lights"} {
			plan.first(part, "Plan the "+part, 2)
		}
		run.play(ctx, t, "Plan the garden party in 30 minutes.", []*due6Turn{
			{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "rooms=doing"))},
			{at: 12 * time.Minute, clock: "0 of 30 min · first pass", calls: due6Calls(
				due6Write(t, "rooms", "rooms.json", `{"rooms":1}`),
				due6Write(t, "menu", "menu.json", `{"menu":1}`),
				due6Write(t, "music", "music.json", `{"music":1}`))},
			{at: 13 * time.Minute, calls: due6Calls(plan.call(t, "three", "rooms=done", "menu=done", "music=done", "seating=doing"))},
			{at: 15*time.Minute + 35*time.Second, calls: due6Calls(due6Read("rooms-read", "rooms.json"))},
			{at: 33*time.Minute + 5*time.Second, clock: "15 of 30 min · first pass 3 of 5 · about 4 min for it · 6 min behind", calls: due6Calls(due6Read("menu-read", "menu.json"))},
			{at: 34*time.Minute + 5*time.Second, sees: []string{due6OverdueSteer}, act: func() {
				if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, "Overdue 4 min") {
					t.Fatalf("ur harness deadline showed %q", shown)
				}
				if shown := desk.ur(ctx, t, "y", "harness", "deadline", run.agentId, "remove"); !strings.Contains(shown, "No deadline") {
					t.Fatalf("ur harness deadline remove showed %q", shown)
				}
			}, calls: due6Calls(
				due6Write(t, "seating", "seating.json", `{"tables":1}`),
				due6Write(t, "lights", "lights.json", `{"lights":1}`))},
			{at: 35*time.Minute + 5*time.Second, clock: "34 min", calls: due6Calls(plan.call(t, "five", "seating=done", "lights=done"))},
			{clock: "35 min", text: "The party is planned."},
		})
		record := run.recorded(ctx, t)
		record.wantBounds(t, "behind", due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Source: sidecar.HarnessDeadlineNone})
		if stages := record.stages(); !slices.Equal(stages, []string{"partial", "delivered"}) {
			t.Fatalf("the record holds the deliveries %v", stages)
		}
		run.close(t)
	})
}

// DUE-7. A strong harness steers an agent back from work outside its open
// first pass after three such turns, once per drift, and a weak one shows it
// the clock alone.
func TestE2eUserDue7(t *testing.T) {
	qualification := readDue6Qualification(t, "DUE-7")
	drifts := func(turns int) *sidecar.HarnessModelSettings {
		return &sidecar.HarnessModelSettings{DeadlineDriftTurns: turns}
	}
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, drifts(3)),
		due6Model("due-patient", sidecar.HarnessStrengthStrong, drifts(5)),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, drifts(3)))
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Fix the footer and the header for " + desk.privacy.word("the site's name") + " in 30 minutes."
		for _, site := range []struct {
			model string
			turns []*due6Turn
		}{
			{model: "due-strong", turns: due7DocsTurns(t, true)},
			{model: "due-weak", turns: due7DocsTurns(t, false)},
			{model: "due-patient", turns: due7PatientTurns(t)},
		} {
			run := desk.agent(t, site.model, due6ModelName(site.model))
			run.seedSite(t)
			news := run.play(ctx, t, prompt, site.turns)
			due7ReadsClock(t, site.model, news, site.turns)
			record := run.recorded(ctx, t)
			reminders := 0
			for _, steer := range record.steers {
				if strings.Contains(steer, due6DriftReminder) {
					reminders++
				}
				if strings.Contains(strings.ToLower(steer), "think less") {
					t.Fatalf("%s was told to think less: %q", site.model, steer)
				}
			}
			if want := map[string]int{"due-strong": 1, "due-weak": 0, "due-patient": 2}[site.model]; reminders != want {
				t.Fatalf("%s's record holds %d drift reminders, not %d", site.model, reminders, want)
			}
			if !slices.Contains(record.stages(), "delivered") || run.file(t, "footer.json") != `{"footer":"new"}` {
				t.Fatalf("%s delivered %v with the footer %s", site.model, record.stages(), run.file(t, "footer.json"))
			}
			if site.model != "due-patient" {
				noted := slices.ContainsFunc(run.card(t).Later, func(item sidecar.HarnessCardLater) bool { return item.Text == "Restyle the docs" })
				if !noted || !slices.Equal(record.stages(), []string{"delivered", "kept"}) {
					t.Fatalf("%s noted the docs under later %t and delivered %v", site.model, noted, record.stages())
				}
			}
			run.close(t)
		}
		enclave := desk.enclave(t)
		for _, checks := range []struct {
			name  string
			turns []*due6Turn
		}{
			{name: "checks", turns: due7ChecksTurns(t)},
			{name: "lint", turns: due7LintTurns(t, false)},
			{name: "lint-asked", turns: due7LintTurns(t, true)},
		} {
			run := enclave.agent(ctx, t, checks.name, due6ModelName("due-strong"))
			run.play(ctx, t, "Fix the footer in 30 minutes.", checks.turns)
			run.agent.Close()
		}
	})
	qualification.report(t)
}

// DUE-8. Dana's first pass falls behind before the half of its time. The
// reminder names the cuts, the ask waits on nobody, and only Dana's tap moves
// the deadline.
func TestE2eUserDue8(t *testing.T) {
	qualification := readDue6Qualification(t, "DUE-8")
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, nil),
		// the bench found this one half again as slow as it says
		due6Model("due-optimist", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineEstimatePercent: 150}))
	settings.Minute, settings.Phone = 20, true
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Lay out the program for " + desk.privacy.word("the name of the play") + " in 30 minutes."
		due8AsksDana(ctx, t, desk, prompt)
		due8CutsInstead(ctx, t, desk, prompt)
		due8WeakReadsClock(ctx, t, desk, prompt)
		due8CorrectsEstimates(ctx, t, desk)
	})
	qualification.report(t)
}

// DUE-9. Dana's hour ends at 4:00. No later step starts that wouldn't finish by
// the finalize phase, none starts in it, and at the deadline the job, the child
// and the held call end while the checked delivery stays.
func TestE2eUserDue9(t *testing.T) {
	qualification := readDue6Qualification(t, "DUE-9")
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-child", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-mentor", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals = true, true
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		due9StopsAtDeadline(ctx, t, desk, "Plan the market day for "+desk.privacy.word("the market's name")+" in 60 minutes.")
	})
	qualification.report(t)
}

// DUE-9, its Also. The wrap-up window has a floor, a ceiling and the bench's
// own size, the strong harness says to wrap up at 80% with the first pass open,
// and an item cut by the deadline is tried and not kept.
func TestE2eUserDue9Windows(t *testing.T) {
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, nil),
		due6Model("due-share", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineWrapPercent: 20}),
		// final checks the bench measured at 12 minutes
		due6Model("due-checks", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineDeliveryMs: (12 * time.Minute).Milliseconds()}))
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		due9Windows(ctx, t, desk)
		due9Reminds(ctx, t, desk)
		due9DropsUnfinished(ctx, t, desk)
	})
}

// DUE-10. At 3:40 the first pass isn't done. Known work that fits goes on for
// 10 minutes, marked Overdue, and an investigation or too much work stops.
func TestE2eUserDue10(t *testing.T) {
	qualification := readDue6Qualification(t, "DUE-10")
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals = true, true
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Plan the house party for " + desk.privacy.word("the host's name") + " in 40 minutes."
		due10GoesOn(ctx, t, desk, prompt)
		due10Stops(ctx, t, desk, prompt)
		due10RunsUnattended(ctx, t, desk)
	})
	qualification.report(t)
}

// DUE-10, its Also. Dana's Stop ends the run with what works, and a first-pass
// call held for her runs on her yes after the grace, alone.
func TestE2eUserDue10Person(t *testing.T) {
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals = true, true
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Plan the house party for " + desk.privacy.word("the host's name") + " in 40 minutes."
		due10StopsOnTap(ctx, t, desk, prompt)
		due10RunsHeldCall(ctx, t, desk, prompt)
	})
}

// What the runner asked for, and what the test did about it.
type dueCapacityQualification struct {
	name      string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// Read the scheduled leg. Nil outside the scheduler.
func readDueCapacityQualification(t *testing.T, name string) *dueCapacityQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &dueCapacityQualification{name: name}
	}
	text := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(text, 10, 64)
	if leg != "stack" || variant != "default" || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != text {
		t.Fatalf("%s needs the default stack variant, a chaos mode and a canonical decimal seed", name)
	}
	self := &dueCapacityQualification{name: name, seed: seed, chaos: chaos == "1"}
	t.Cleanup(func() { self.report(t) })
	return self
}

// Report only a journey that reached its end, with the faults it verified.
func (self *dueCapacityQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	faults := 0
	if self.chaos {
		faults = 1
	}
	if !self.completed || self.faults != faults {
		t.Fatalf("%s completed=%t with %d verified faults, want %d", self.name, self.completed, self.faults, faults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.name, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// In a chaos run, break every connection to host once, and count the fault. The
// person opens what she had open there again.
func (self *dueCapacityQualification) dropLinks(t testing.TB, world *dueHostWorld, host *dueHostDevice, reopen func()) {
	t.Helper()
	if !self.chaos {
		return
	}
	if world.links.sleep(host.id(), true) == 0 {
		t.Fatalf("there was no connection to the %s to break", host.name)
	}
	world.links.sleep(host.id(), false)
	self.faults++
	reopen()
}

// One step of a scripted plan the test changes as the run goes on.
type dueCapacityStep struct {
	Id       string   `json:"id"`
	Title    string   `json:"title"`
	State    string   `json:"state"`
	Pass     string   `json:"pass,omitempty"`
	Note     string   `json:"note,omitempty"`
	Skeleton bool     `json:"skeleton,omitempty"`
	Estimate int      `json:"estimate"`
	After    []string `json:"after,omitempty"`
	Makes    []string `json:"makes"`
	// The helper the Harness starts for the step, nil where the agent does it.
	Agent *sidecar.AgentWorkLaunch `json:"agent,omitempty"`
}

// The agent's whole work_plan call, kept so each report repeats the rest.
type dueCapacityPlan struct {
	Goal      string            `json:"goal"`
	Done      string            `json:"done"`
	FirstPass []string          `json:"first_pass"`
	Deadline  string            `json:"deadline"`
	Steps     []dueCapacityStep `json:"steps"`
}

// The arguments as they stand, a copy the script keeps.
func (self *dueCapacityPlan) json(t testing.TB) string {
	t.Helper()
	data, err := json.Marshal(self)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Move steps to a state, by id.
func (self *dueCapacityPlan) state(state string, ids ...string) {
	for i := range self.Steps {
		if slices.Contains(ids, self.Steps[i].Id) {
			self.Steps[i].State = state
		}
	}
}

// Move one step to later, saying why.
func (self *dueCapacityPlan) cut(id, why string) {
	self.FirstPass = slices.DeleteFunc(slices.Clone(self.FirstPass), func(name string) bool { return name == id })
	for i := range self.Steps {
		if self.Steps[i].Id == id {
			self.Steps[i].Pass, self.Steps[i].Note = "later", why
		}
	}
}

// One answer of the agent, given at a minute of the run. The model holds its
// stream while the clock moves there, as a long step does.
type dueCapacityTurn struct {
	minute int
	name   string
	args   string
	text   string
	// Runs with the clock at minute, before the agent goes on.
	during func()
	// Writes args once the turn is due, from what the agent was shown.
	late  func() string
	stall *computetest.ScriptedStall
	calls []*computetest.ScriptedToolCall
}

// Play turns in order, each after the result of the one before.
func scriptDueCapacityTurns(t testing.TB, model *computetest.ScriptedModel, prefix, prompt string, turns []*dueCapacityTurn) {
	t.Helper()
	match := &computetest.ScriptedMatch{UserText: prompt}
	for i, turn := range turns {
		turn.stall = computetest.NewScriptedStall(0)
		scripted := &computetest.ScriptedTurn{Match: match, Stall: turn.stall, Usage: &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}}
		if turn.name != "" {
			turn.calls = []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("%s-%02d", prefix, i), Name: turn.name, Arguments: turn.args}}
		}
		if turn.late != nil {
			// The stream holds before its first words, so the call after
			// them is read only once the turn is due.
			turn.text = "Next."
		}
		if turn.text != "" {
			scripted.Text = []string{turn.text}
		}
		if len(turn.calls) > 0 {
			scripted.ToolCalls = turn.calls
			match = &computetest.ScriptedMatch{ToolCallId: turn.calls[len(turn.calls)-1].Id}
		}
		if err := model.Script(scripted); err != nil {
			t.Fatal(err)
		}
	}
}

// Hold each turn until the clock reaches its minute, then let it answer.
func (self *dueHostWorld) playDueCapacityTurns(ctx context.Context, t testing.TB, started time.Time, turns []*dueCapacityTurn) {
	t.Helper()
	for i, turn := range turns {
		select {
		case <-turn.stall.Reached():
		case <-ctx.Done():
			t.Fatalf("the agent never asked the model for turn %d at minute %d: %v", i, turn.minute, ctx.Err())
		}
		self.minute(started, turn.minute)
		if turn.during != nil {
			turn.during()
		}
		turn.release()
	}
}

// Let the agent have its answer.
func (self *dueCapacityTurn) release() {
	if self.late != nil {
		self.calls[0].Arguments = self.late()
	}
	self.stall.Release()
}

// Wait until the agent asks the model for this turn.
func (self *dueCapacityTurn) await(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	select {
	case <-self.stall.Reached():
	case <-ctx.Done():
		t.Fatalf("the agent never came to %s: %v", what, ctx.Err())
	}
}

// Everything the model was shown since its previous answer.
func dueCapacityRequest(t testing.TB, call *computetest.ScriptedCall) string {
	t.Helper()
	messages := call.Request.Messages
	last := len(messages)
	for last > 0 && messages[last-1].Role != sidecar.InferRoleAssistant {
		last--
	}
	data, err := json.Marshal(messages[last:])
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const dueCutRequest = "Cut the first pass to what fits"

// The lines a surface shows for the cuts it was told of.
func dueCutLines(t testing.TB, events []*sidecar.HarnessEvent) []string {
	t.Helper()
	var lines []string
	for _, event := range events {
		var cut sidecar.HarnessPlanCut
		if !event.Decode("cut", &cut) {
			t.Fatal("a plan_cut event carried no cut")
		}
		lines = append(lines, cut.Line())
	}
	return lines
}

// The private words may be on Dana's devices only.
func (self *dueHostWorld) checkPrivacy(t testing.TB, authorization *sidecartest.PrivacyCapture) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.privacy, authorization} {
		for _, finding := range capture.Scan() {
			t.Errorf("Dana's private %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatalf("the privacy captures were empty: %d objects, %d Redis keys, %d PostgreSQL rows, errors %v", objects, keys, rows, stores.Errors())
	}
}

// DUE-16. Dana gives an agent ten hours and six steps, one of which overruns.
// The Harness checks the fit at each overrun by half and each quarter, has the
// agent cut only where the forecast misses, shows her each cut on her laptop
// and her phone, and never moves the deadline. She does, by two hours.
func TestE2eUserDue16(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-16")
	runDueHostWorld(t, defaultDueHostWorldSettings("dana-due16"), func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		private := func(name string) string {
			text := world.privacy.CanaryText(name)
			authorization.Forbid(name, []byte(text))
			return text
		}
		laptop := world.hosts["laptop"]
		desk := laptop.openDesk(ctx, t, "due16")
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)
		world.links.join(t, laptop.device.Sidecar())
		_, phone := world.openPhone(ctx, t)

		const agentName = "dana-sign-in"
		agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, agentName, computetest.ScriptedModelDefaultName))
		if err != nil {
			t.Fatal(err)
		}
		agent := laptop.agent(t, agentId)
		defer func() {
			if err := app.view.Close(agentId); err != nil {
				t.Errorf("close Dana's agent: %v", err)
			}
		}()
		plan := &dueCapacityPlan{Goal: "Ship sign-in " + private("DUE-16 plan goal"), Done: "Every page of the sign-in parses", Deadline: "10 hours",
			FirstPass: []string{"base", "form", "session", "signout", "account", "oauth"},
			Steps: []dueCapacityStep{
				{Id: "base", Title: "Page skeleton", Skeleton: true, Estimate: 30},
				{Id: "form", Title: "Login form", Estimate: 60},
				{Id: "session", Title: "Sessions", Estimate: 60},
				{Id: "signout", Title: "Sign-out", Estimate: 48},
				{Id: "account", Title: "Account page", Estimate: 47},
				{Id: "oauth", Title: "OAuth login", Estimate: 60},
			}}
		for i := range plan.Steps {
			plan.Steps[i].State, plan.Steps[i].Makes = "todo", []string{plan.Steps[i].Id + ".json"}
			if i > 0 {
				plan.Steps[i].After = []string{plan.Steps[i-1].Id}
			}
		}
		source := private("DUE-16 source")
		write := func(minute int, id string) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: "write", args: fmt.Sprintf(`{"path":"%s.json","content":"{\"page\":\"%s\"}\n"}`, id, source)}
		}
		// A turn inside a step that is not done, where the fit may be checked.
		carryOn := func(minute int) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: "read", args: `{"path":"base.json"}`}
		}
		report := func(minute int) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
		}
		const oauthWhy, accountWhy = "Passwords are enough to sign in", "The profile can wait"
		var turns []*dueCapacityTurn
		add := func(added ...*dueCapacityTurn) int {
			turns = append(turns, added...)
			return len(turns) - 1
		}
		plan.state("doing", "base")
		add(report(0), write(29, "base"))
		plan.state("done", "base")
		plan.state("doing", "form")
		firstReport := add(report(30))
		overrun := add(carryOn(121))
		plan.cut("oauth", oauthWhy)
		add(report(121), write(130, "form"))
		plan.state("done", "form")
		plan.state("doing", "session")
		formReport := add(report(130))
		quarter := add(carryOn(150))
		// The phone loses its link while the agent is at work, and she opens it again.
		sessionOverrun := add(&dueCapacityTurn{minute: 222, name: "read", args: `{"path":"base.json"}`, during: func() {
			qualification.dropLinks(t, world, laptop, func() { phone.attach(ctx, t, laptop, agent) })
		}})
		half := add(carryOn(300))
		plan.cut("account", accountWhy)
		add(report(300), write(310, "session"))
		plan.state("done", "session")
		plan.state("doing", "signout")
		sessionReport := add(report(310))
		threeQuarters := add(carryOn(450))
		var extended string
		extension := add(&dueCapacityTurn{minute: 460, name: "read", args: `{"path":"base.json"}`, during: func() {
			extended = desk.terminal(ctx, t, "Extend by 2h0m0s", "harness", "deadline", agentName, "extend", "2h")
		}})
		movedQuarter := add(carryOn(540))
		add(write(550, "signout"))
		plan.state("done", "signout")
		add(report(550), &dueCapacityTurn{minute: 551, text: "The sign-in works with passwords."})

		prompt := "Build the sign-in in 10 hours. " + private("DUE-16 prompt")
		scriptDueCapacityTurns(t, laptop.model, "due16", prompt, turns)
		phone.attach(ctx, t, laptop, agent)
		if err := app.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		started := app.await(ctx, t, sidecar.HarnessEventDeadline, 1)[0]
		var clock sidecar.HarnessDeadline
		if !started.Decode("deadline", &clock) || clock.Source != sidecar.HarnessDeadlinePerson || clock.Due.Sub(clock.Requested) != 10*time.Hour {
			t.Fatalf("Dana's ten hours became %+v", clock)
		}
		world.playDueCapacityTurns(ctx, t, clock.Requested, turns)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// Step 1 and step 3: two cuts, each with its line and why, on both devices.
		want := []string{
			"Cut: OAuth login → later; 40 min behind · " + oauthWhy,
			"Cut: Account page → later; 19 min behind · " + accountWhy,
		}
		app.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		phone.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		for _, view := range []*dueHostView{app, phone} {
			if lines := dueCutLines(t, view.eventsOf(sidecar.HarnessEventPlanCut)); !slices.Equal(lines, want) {
				t.Fatalf("the %s showed the cuts %q, want %q", view.name, lines, want)
			}
		}
		terminal := desk.terminal(ctx, t, "", "harness", "deadline", agentName)
		for _, line := range want {
			if strings.Count(terminal, line) != 1 {
				t.Fatalf("the terminal's card does not show %q once:\n%s", line, terminal)
			}
		}

		// The agent is asked to cut at minute 121 and at half time, and never else.
		calls := laptop.model.Calls()
		if len(calls) != len(turns) || laptop.model.Remaining() != 0 {
			t.Fatalf("the model answered %d calls with %d turns left, want %d", len(calls), laptop.model.Remaining(), len(turns))
		}
		asked := map[int]string{overrun + 1: "The forecast is 40 min behind.", half + 1: "The forecast is 19 min behind."}
		for i, call := range calls {
			if call.Err != nil {
				t.Fatalf("model call %d failed: %v", i, call.Err)
			}
			shown := dueCapacityRequest(t, call)
			behind, cut := asked[i]
			if strings.Contains(shown, dueCutRequest) != cut || cut && !strings.Contains(shown, behind) {
				t.Fatalf("the request after turn %d at minute %d asked to cut: %t, want %t %q\n%s", i-1, turns[max(0, i-1)].minute, !cut, cut, behind, shown)
			}
		}

		// Step 2: as each step ends, what is left for the rest is measured again.
		for turn, meter := range map[int]string{
			firstReport:    "30 of 600 min · first pass 1 of 6 · about 275 min for it",
			formReport:     "130 of 600 min · first pass 2 of 5 · about 155 min for it",
			quarter:        "150 of 600 min · first pass 2 of 5 · about 155 min for it",
			sessionOverrun: "222 of 600 min · first pass 2 of 5 · about 155 min for it",
			sessionReport:  "310 of 600 min · first pass 3 of 4 · about 48 min for it",
			threeQuarters:  "450 of 600 min",
			extension:      "460 of 720 min",
			movedQuarter:   "540 of 720 min",
		} {
			if shown := dueCapacityRequest(t, calls[turn+1]); !strings.Contains(shown, meter) {
				t.Errorf("the meter after turn %d at minute %d does not say %q\n%s", turn, turns[turn].minute, meter, shown)
			}
		}

		// Step 4 and the hold: the deadline moved once, by Dana's own act.
		if !strings.Contains(extended, "Extend by 2h0m0s for run "+agent.Run().Id().String()) {
			t.Fatalf("Dana's terminal confirmed another change:\n%s", extended)
		}
		due := clock.Due
		moves := 0
		for _, event := range app.eventsOf(sidecar.HarnessEventDeadline) {
			var reading sidecar.HarnessDeadline
			if !event.Decode("deadline", &reading) {
				t.Fatal("a deadline event carried no reading")
			}
			if !reading.Due.Equal(due) {
				moves++
				due = reading.Due
			}
			if reading.Source != sidecar.HarnessDeadlinePerson {
				t.Fatalf("the %s set the deadline", reading.Source)
			}
		}
		if moves != 1 || due.Sub(clock.Requested) != 12*time.Hour {
			t.Fatalf("the deadline moved %d times, to %s after the request", moves, due.Sub(clock.Requested))
		}
		card := app.card(t, agentId)
		if card.Clock.FirstReady.IsZero() || card.Clock.FirstCount != 4 || !card.Fit.Fits || len(card.Fit.Cuts) != 2 {
			t.Fatalf("the finished card is %+v", card)
		}
		world.checkRecord(ctx, t, phone.record, laptop, agent, calls, oauthWhy, accountWhy, "The forecast is 40 min behind.")
		checkDue16OffCriticalPath(ctx, t, world, app)
		world.checkPrivacy(t, authorization)
		qualification.completed = true
	})
}

// Dana's phone opens the laptop's signed run from the hosted vault: every
// request the model saw, the reminders and each cut's plan with why, exactly.
func (self *dueHostWorld) checkRecord(ctx context.Context, t testing.TB, reader *sidecar.SidecarRecord, host *dueHostDevice,
	agent sidecar.HarnessAgent, calls []*computetest.ScriptedCall, words ...string) {
	t.Helper()
	if err := host.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	view, rebuilt := userBot4Rebuild(ctx, t, reader, self.vaultId, agent.Run().Id(), host.id(), computetest.ScriptedModelDefaultName, len(calls))
	if len(rebuilt) != len(calls) {
		t.Fatalf("the signed run holds %d model calls, want %d", len(rebuilt), len(calls))
	}
	var text strings.Builder
	for i, call := range calls {
		digest, err := sidecar.SessionRequestSha256Of(call.Request)
		if err != nil || digest != rebuilt[i].RequestSha256 {
			t.Fatalf("signed call %d is not the request the model was sent: %v", i+1, err)
		}
		if view.Calls[i].Body.GetReportedMicroUsd() != 0 {
			t.Fatalf("local call %d was charged", i+1)
		}
	}
	for _, node := range view.Nodes {
		if node.Body != nil {
			text.Write(node.Body.GetItem())
		}
	}
	for _, word := range words {
		if !strings.Contains(text.String(), word) {
			t.Fatalf("the signed run never says %q", word)
		}
	}
}

// An overrun away from the critical path: the fit holds, so nothing is cut
// and nothing is asked of the agent.
func checkDue16OffCriticalPath(ctx context.Context, t testing.TB, world *dueHostWorld, app *dueHostView) {
	t.Helper()
	laptop := world.hosts["laptop"]
	agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":"dana-notes","model":%q}`, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	agent := laptop.agent(t, agentId)
	defer func() {
		if err := app.view.Close(agentId); err != nil {
			t.Errorf("close the second agent: %v", err)
		}
	}()
	plan := &dueCapacityPlan{Goal: "Ship the export", Done: "The export parses", Deadline: "10 hours", FirstPass: []string{"notes", "export", "import"},
		Steps: []dueCapacityStep{
			{Id: "notes", Title: "Release notes", State: "doing", Estimate: 20, Makes: []string{"notes.json"}},
			{Id: "export", Title: "Export", State: "doing", Skeleton: true, Estimate: 90, Makes: []string{"export.json"}},
			{Id: "import", Title: "Import", State: "todo", Estimate: 90, After: []string{"export"}, Makes: []string{"import.json"}},
		}}
	turns := []*dueCapacityTurn{
		{minute: 0, name: sidecar.AgentToolWorkPlan, args: plan.json(t)},
		{minute: 31, name: "ls", args: `{}`},
		{minute: 32, text: "The notes take longer, the export is on time."},
	}
	const prompt = "Ship the export in 10 hours."
	seen := len(laptop.model.Calls())
	scriptDueCapacityTurns(t, laptop.model, "due16-notes", prompt, turns)
	cuts := len(app.eventsOf(sidecar.HarnessEventPlanCut))
	if err := app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-turns[0].stall.Reached():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	card := app.card(t, agentId)
	world.playDueCapacityTurns(ctx, t, card.Clock.Requested, turns)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	calls := laptop.model.Calls()[seen:]
	if len(calls) != len(turns) {
		t.Fatalf("the second agent made %d model calls, want %d", len(calls), len(turns))
	}
	for i, call := range calls {
		if strings.Contains(dueCapacityRequest(t, call), dueCutRequest) {
			t.Fatalf("an overrun off the critical path asked for a cut at call %d", i)
		}
	}
	card = app.card(t, agentId)
	if !card.Fit.Fits || len(card.Fit.Cuts) != 0 || len(app.eventsOf(sidecar.HarnessEventPlanCut)) != cuts {
		t.Fatalf("an overrun off the critical path cut %+v", card.Fit)
	}
}

// The host reports of one run, newest last.
func (self *dueHostView) hostReports(run sidecar.Id) [][]sidecar.HarnessHostSample {
	var reports [][]sidecar.HarnessHostSample
	for _, event := range self.eventsOf(sidecar.HarnessEventHosts) {
		var id sidecar.Id
		if event.Decode("run", &id) && id == run {
			reports = append(reports, event.Hosts())
		}
	}
	return reports
}

// Wait until the run reported exactly hosts, with measured true of each one's
// sample, and return that report.
func (self *dueHostView) awaitHosts(ctx context.Context, t testing.TB, run sidecar.Id, what string,
	measured func(*dueHostDevice, *sidecar.HarnessHostSample) bool, hosts ...*dueHostDevice) []sidecar.HarnessHostSample {
	t.Helper()
	event := self.awaitWhere(ctx, t, what, func(event *sidecar.HarnessEvent) bool {
		var id sidecar.Id
		samples := event.Hosts()
		if event.Type != sidecar.HarnessEventHosts || !event.Decode("run", &id) || id != run || len(samples) != len(hosts) {
			return false
		}
		for _, host := range hosts {
			sample := dueHostSample(samples, host)
			if sample == nil || !measured(host, sample) {
				return false
			}
		}
		return true
	}, 1)[0]
	return event.Hosts()
}

// One host's part of a report, nil where it has none.
func dueHostSample(samples []sidecar.HarnessHostSample, host *dueHostDevice) *sidecar.HarnessHostSample {
	for i := range samples {
		if samples[i].SidecarId == host.id() {
			return &samples[i]
		}
	}
	return nil
}

// The sample a host's daemon keeps in Dana's vault, once it is not older than
// since, as reader's own replica of the vault shows it.
func (self *dueHostWorld) awaitHostStatus(ctx context.Context, t testing.TB, reader, host *dueHostDevice, since time.Time) *sidecar.HarnessHostSample {
	t.Helper()
	var status *sidecar.HarnessHostSample
	awaitPassiveVaultT3(t, ctx, "the "+host.name+"'s status in the vault", func(ctx context.Context) (bool, error) {
		read, err := reader.device.Sidecar().HarnessHostStatus(ctx, host.id())
		if err != nil || read.At.Before(since) {
			// Not written yet, or not yet here.
			return false, nil
		}
		status = read
		return true, nil
	})
	return status
}

// Dana's vault holds one status for each host and nothing else beside them.
// The agents repo, which a sponsored cloud agent also reads, holds none, and
// the agent's own status there says nothing of the machines.
func (self *dueHostWorld) checkHostStatusPlace(ctx context.Context, t testing.TB, reader *dueHostDevice, agent string, hosts ...*dueHostDevice) {
	t.Helper()
	client := reader.device.Sidecar().EvsClient()
	names := func(repoId sidecar.Id, path string) []string {
		t.Helper()
		listing, err := client.Repo(repoId).List(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if err != nil {
			t.Fatalf("list %q of repo %s: %v", path, repoId, err)
		}
		var names []string
		for _, entry := range listing.Entries {
			names = append(names, string(entry.Name))
		}
		slices.Sort(names)
		return names
	}
	var want []string
	for _, host := range hosts {
		want = append(want, host.id().String()+".json")
	}
	slices.Sort(want)
	if got := names(self.vaultId, "hosts"); !slices.Equal(got, want) {
		t.Fatalf("the vault's hosts/ holds %q, want %q", got, want)
	}
	if got := names(self.agentsRepoId, ""); slices.Contains(got, "hosts") {
		t.Fatalf("the agents repo holds host status among %q", got)
	}
	status, _, err := userProgramRead(ctx, client.Repo(self.agentsRepoId), "status/"+agent+".json")
	if err != nil {
		t.Fatalf("read the agent's status: %v", err)
	}
	for _, host := range hosts {
		if strings.Contains(string(status), host.host.reading().Model) {
			t.Fatalf("the agent's status describes the %s", host.name)
		}
	}
}

// DUE-17. Dana's agent on her laptop has helpers at work on her desktop and on
// build1. The run reports all three machines every five seconds over her own
// links, her apps show them, each keeps its latest sample in her vault, and
// no server is told a figure.
func TestE2eUserDue17(t *testing.T) {
	const gib = int64(1) << 30
	qualification := readDueCapacityQualification(t, "DUE-17")
	settings := defaultDueHostWorldSettings("dana-due17")
	settings.Agents = true
	desktop, build := defaultDueHostSettings("desktop"), defaultDueHostSettings("build1")
	desktop.Physical, desktop.Logical = 8, 8
	desktop.Memory, desktop.Available = 64*gib, 40*gib
	desktop.Accelerators = []sidecar.HarnessHostAccelerator{{Kind: "gpu", Model: "Synthetic GPU", Memory: 24 * gib}}
	build.Physical, build.Logical = 32, 64
	build.Memory, build.Available = 256*gib, 240*gib
	laptop := settings.Hosts[0]
	laptop.OnBattery, laptop.Battery, laptop.Thermal = true, .625, "fair"
	settings.Hosts = append(settings.Hosts, desktop, build)
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		interval := sidecar.DefaultHarnessSettings().Hosts.SampleInterval
		// A report is due within the interval. The clock moves in ticks, and a
		// read over a link takes a moment of real time.
		const late = time.Second
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		private := func(name string) string {
			text := world.privacy.CanaryText(name)
			authorization.Forbid(name, []byte(text))
			return text
		}
		// Each machine's model and free memory are words and figures no other
		// value repeats, so a capture that holds one of them holds a report.
		laptop, desktop, build1 := world.hosts["laptop"], world.hosts["desktop"], world.hosts["build1"]
		all := []*dueHostDevice{laptop, desktop, build1}
		loads := map[*dueHostDevice]float64{laptop: .5, desktop: .2, build1: .1}
		startLoads := maps.Clone(loads)
		for i, host := range all {
			model, available := private("DUE-17 "+host.name+" CPU"), 20*gib+int64(987_654_321+i*1_010_101)
			for _, capture := range []*sidecartest.PrivacyCapture{world.privacy, authorization} {
				capture.Forbid("DUE-17 "+host.name+" free memory", []byte(strconv.FormatInt(available, 10)))
			}
			host.host.set(func(sample *sidecar.HarnessHostSample) {
				sample.Model, sample.Available, sample.Load = model, available, loads[host]
			})
			world.links.join(t, host.device.Sidecar())
		}
		desk := laptop.openDesk(ctx, t, "due17")
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)

		// Dana's list names both machines, and the agent is told to use them.
		listed, err := desk.app.RemoteHarnesses().ListForMember(world.network.Owner().MemberId.String())
		if err != nil {
			t.Fatalf("list Dana's harnesses: %v", err)
		}
		where := map[*dueHostDevice]string{}
		for _, host := range []*dueHostDevice{desktop, build1} {
			where[host] = "device:" + host.id().String()
			if !strings.Contains(listed, `"`+where[host]+`"`) {
				t.Fatalf("Dana's harnesses do not list the %s:\n%s", host.name, listed)
			}
		}

		launch := func(id, name string, host *dueHostDevice) *computetest.ScriptedToolCall {
			return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolAgentLaunch, Arguments: fmt.Sprintf(
				`{"name":%q,"model":%q,"instructions":"Read the notes for %s.","tools":["read"],"where":%q}`,
				name, computetest.ScriptedModelDefaultName, name, where[host])}
		}
		// A helper holds its host at work until the test lets it answer.
		helper := func(name string, host *dueHostDevice) *computetest.ScriptedStall {
			stall := computetest.NewScriptedStall(0)
			if err := host.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Read the notes for " + name + "."},
				Text: []string{"The notes for " + name + " are read."}, Stall: stall}); err != nil {
				t.Fatal(err)
			}
			return stall
		}
		reach := func(stall *computetest.ScriptedStall, name string) {
			t.Helper()
			select {
			case <-stall.Reached():
			case <-ctx.Done():
				t.Fatalf("%s never started: %v\n%s", name, ctx.Err(), dueLastRequest(t, laptop.model))
			}
		}
		open := func(name string) (string, sidecar.HarnessAgent) {
			t.Helper()
			agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
			if err != nil {
				t.Fatal(err)
			}
			return agentId, laptop.agent(t, agentId)
		}

		const agentName = "dana-survey"
		agentId, agent := open(agentName)
		defer app.view.Close(agentId)
		run := agent.Run().Id()
		deskNotes, buildNotes := helper("desk-notes", desktop), helper("build-notes", build1)
		launches := &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{launch("due17-desk", "desk-notes", desktop), launch("due17-build", "build-notes", build1)}}
		again := &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{launch("due17-again", "desk-more", desktop)}}
		wait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: fmt.Sprintf(`{"agents":[%q]}`, where[build1]+"/build-notes")}
		end := &dueCapacityTurn{text: "Every note is read."}
		turns := []*dueCapacityTurn{launches, again, wait, end}
		prompt := "Survey the notes on all three machines. " + private("DUE-17 prompt")
		scriptDueCapacityTurns(t, laptop.model, "due17", prompt, turns)

		// Step 1: with work on all three, the run holds each one's whole report.
		if err := app.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		launches.await(ctx, t, "its first words")
		launches.release()
		reach(deskNotes, "the desktop's helper")
		reach(buildNotes, "build1's helper")
		working := world.clock.Now()
		asSet := func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool { return sample.Load == loads[host] }
		first := app.awaitHosts(ctx, t, run, "a report of all three hosts", asSet, all...)
		for _, host := range all {
			got := dueHostSample(first, host)
			want := host.host.reading()
			want.SidecarId, want.At, want.Foreground = got.SidecarId, got.At, got.Foreground
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("the %s was reported as %+v, want %+v", host.name, *got, want)
			}
			if since := got.At.Sub(working); since > interval+late {
				t.Errorf("the %s was first reported %s after its work began", host.name, since)
			}
		}
		// Also: only the desktop has a GPU, and the others report none.
		if len(dueHostSample(first, desktop).Accelerators) != 1 || dueHostSample(first, laptop).Accelerators != nil || dueHostSample(first, build1).Accelerators != nil {
			t.Fatalf("the hosts reported the accelerators of %+v", first)
		}

		// Step 2: build1's new load is in its next report and on both screens.
		loads[build1] = .8
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = loads[build1] })
		changed := world.clock.Now()
		loaded := app.awaitHosts(ctx, t, run, "build1 at 80%", asSet, all...)
		if since := dueHostSample(loaded, build1).At.Sub(changed); since > interval+late {
			t.Fatalf("build1's load was reported %s after it changed", since)
		}
		// 36.1 of 53 cores: 4 physical and 4 threads, 8, and 32 physical and 32
		// threads, a thread counting as a quarter of a core.
		lines := []string{"CPU 68% on 3 hosts"}
		for _, host := range all {
			sample := host.host.reading()
			lines = append(lines, fmt.Sprintf("Host %s · CPU %.0f%% · memory %d of %d MiB", host.id(), sample.Load*100,
				(sample.Total-sample.Available)>>20, sample.Total>>20))
		}
		lines = append(lines, fmt.Sprintf("Storage workspace · %d of %d MiB", (512*gib-384*gib)>>20, 512*gib>>20))
		card := strings.Join(app.card(t, agentId).Lines(), "\n")
		terminal := desk.terminal(ctx, t, "", "harness", "deadline", agentName)
		for _, line := range lines {
			if !strings.Contains(card, line) || !strings.Contains(terminal, line) {
				t.Errorf("the run's page or terminal does not show %q:\n%s\n\n%s", line, card, terminal)
			}
		}

		if qualification.chaos {
			// One read of the desktop fails, and the next one is back.
			select {
			case <-world.links.refuse(desktop.id()):
				qualification.faults++
			case <-ctx.Done():
				t.Fatalf("no link to the desktop was tried again: %v", ctx.Err())
			}
			failed := world.clock.Now()
			app.awaitHosts(ctx, t, run, "the desktop again after a failed read", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
				return asSet(host, sample) && sample.At.After(failed)
			}, all...)
		}

		// Step 3: each daemon kept its host's sample at its run's start and,
		// though it was read every five seconds since, not again before five
		// minutes have passed.
		kept := map[*dueHostDevice]time.Time{}
		for _, host := range all {
			status := world.awaitHostStatus(ctx, t, laptop, host, world.started)
			kept[host] = status.At
			if status.Load != startLoads[host] || status.Model != host.host.reading().Model {
				t.Errorf("the vault holds %+v for the %s at its run's start", status, host.name)
			}
			if reads := host.host.callsOf(dueHostCallMeasure); !reads[len(reads)-1].At.After(status.At) {
				t.Errorf("the %s was not read again after its first status", host.name)
			}
		}
		world.clock.Advance(sidecar.DefaultHarnessSettings().Hosts.WriteInterval)
		for _, host := range all {
			status := world.awaitHostStatus(ctx, t, laptop, host, kept[host].Add(time.Nanosecond))
			if since := status.At.Sub(kept[host]); since < sidecar.DefaultHarnessSettings().Hosts.WriteInterval || status.Load != loads[host] {
				t.Errorf("the %s's status followed after %s at load %v", host.name, since, status.Load)
			}
		}
		world.checkHostStatusPlace(ctx, t, laptop, agentName, all...)

		// Also: the desktop sleeps. The others report on, and nothing more is
		// placed on it.
		desktop.host.sleep(true)
		world.links.sleep(desktop.id(), true)
		asleep := world.clock.Now()
		app.awaitHosts(ctx, t, run, "a report without the desktop", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
			return asSet(host, sample) && sample.At.After(asleep.Add(interval))
		}, laptop, build1)
		again.await(ctx, t, "its answer after the launches")
		again.release()
		wait.await(ctx, t, "the refused launch's answer")
		if shown := dueLastRequest(t, laptop.model); strings.Contains(shown, "launched") || !strings.Contains(shown, "due17-again") {
			t.Fatalf("a launch on the sleeping desktop answered:\n%s", shown)
		}
		if calls := len(desktop.model.Calls()); calls != 1 {
			t.Fatalf("the sleeping desktop's model was called %d times", calls-1)
		}
		for _, samples := range app.hostReports(run) {
			if sample := dueHostSample(samples, desktop); sample != nil && sample.At.After(asleep.Add(late)) {
				t.Fatalf("the desktop was reported at %s, asleep since %s", sample.At, asleep)
			}
		}

		// Step 4: the run ends, and with it the reports of every host.
		buildNotes.Release()
		wait.release()
		end.await(ctx, t, "build1's answer")
		if shown := dueLastRequest(t, laptop.model); !strings.Contains(shown, "The notes for build-notes are read.") {
			t.Fatalf("the agent was not given build1's answer:\n%s", shown)
		}
		end.release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		app.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		ended := world.clock.Now()
		for _, host := range []*dueHostDevice{laptop, build1} {
			if status := world.awaitHostStatus(ctx, t, laptop, host, ended.Add(-interval)); status.Load != loads[host] {
				t.Errorf("the vault holds load %v for the %s at its run's end", status.Load, host.name)
			}
		}
		world.clock.Advance(time.Minute)

		// The next run reports again, from its own start.
		const nextName = "dana-recheck"
		nextId, next := open(nextName)
		defer app.view.Close(nextId)
		nextNotes := helper("build-again", build1)
		nextTurns := []*dueCapacityTurn{
			{calls: []*computetest.ScriptedToolCall{launch("due17-next", "build-again", build1)}},
			{name: sidecar.HarnessToolAgentWait, args: fmt.Sprintf(`{"agents":[%q]}`, where[build1]+"/build-again")},
			{text: "Read again."},
		}
		nextPrompt := "Read build1's notes again."
		scriptDueCapacityTurns(t, laptop.model, "due17-next", nextPrompt, nextTurns)
		restarted := world.clock.Now()
		if err := app.view.Prompt(nextId, nextPrompt); err != nil {
			t.Fatal(err)
		}
		nextTurns[0].await(ctx, t, "its second run")
		nextTurns[0].release()
		reach(nextNotes, "build1's second helper")
		app.awaitHosts(ctx, t, next.Run().Id(), "the next run's report of both hosts", asSet, laptop, build1)
		for _, host := range []*dueHostDevice{laptop, build1} {
			for _, read := range host.host.callsOf(dueHostCallMeasure) {
				if read.At.After(ended.Add(interval)) && read.At.Before(restarted) {
					t.Errorf("the %s was read at %s, between the runs", host.name, read.At)
				}
			}
		}
		if reports := app.hostReports(run); dueHostSample(reports[len(reports)-1], laptop).At.After(ended) {
			t.Errorf("the ended run reported at %s", dueHostSample(reports[len(reports)-1], laptop).At)
		}
		nextNotes.Release()
		for _, turn := range nextTurns[1:] {
			turn.await(ctx, t, "its second run's next words")
			turn.release()
		}
		if err := next.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		calls := slices.DeleteFunc(laptop.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != run })
		for _, host := range all {
			if left := host.model.Remaining(); left != 0 {
				t.Errorf("%d of the %s's scripted answers were never asked for", left, host.name)
			}
		}
		if len(calls) != len(turns) {
			t.Fatalf("Dana's agent made %d model calls, want %d", len(calls), len(turns))
		}
		// No request to the model carries a figure, only the person's screens do.
		for i, call := range calls {
			data, err := json.Marshal(call.Request)
			if err != nil {
				t.Fatal(err)
			}
			for _, host := range all {
				if strings.Contains(string(data), host.host.reading().Model) {
					t.Errorf("model call %d was told the %s's CPU", i, host.name)
				}
			}
		}
		world.checkRecord(ctx, t, build1.record, laptop, agent, calls, "Every note is read.")
		world.checkPrivacy(t, authorization)
		qualification.completed = true
	})
}

// What the model was last asked.
func dueLastRequest(t testing.TB, model *computetest.ScriptedModel) string {
	t.Helper()
	calls := model.Calls()
	if len(calls) == 0 {
		return "nothing"
	}
	return dueCapacityRequest(t, calls[len(calls)-1])
}

// The jobs the agent was just told of, one id for each background call.
func dueJobIds(t testing.TB, model *computetest.ScriptedModel, count int) []string {
	t.Helper()
	calls := model.Calls()
	var ids []string
	messages := calls[len(calls)-1].Request.Messages
	for i := len(messages) - 1; i >= 0 && messages[i].Role == sidecar.InferRoleTool; i-- {
		var view struct {
			Job    string `json:"job"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal([]byte(messages[i].Text()), &view); err != nil || view.Job == "" || view.Status != "queued" && view.Status != "running" {
			t.Fatalf("a background command answered %s, %v", messages[i].Text(), err)
		}
		ids = append(ids, view.Job)
	}
	if len(ids) != count {
		t.Fatalf("the agent was told of %d jobs, want %d", len(ids), count)
	}
	slices.Reverse(ids)
	return ids
}

// A turn that waits for every job of the turn before.
func dueJobWaitTurn(t testing.TB, model *computetest.ScriptedModel, count int) *dueCapacityTurn {
	return &dueCapacityTurn{name: sidecar.HarnessToolJobWait, args: "{}", late: func() string {
		args, err := json.Marshal(map[string]any{"ids": dueJobIds(t, model, count), "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
		if err != nil {
			t.Fatal(err)
		}
		return string(args)
	}}
}

// A turn of background commands, all in one answer.
func dueShellTurn(t testing.TB, prefix string, commands ...string) *dueCapacityTurn {
	t.Helper()
	turn := &dueCapacityTurn{}
	for i, command := range commands {
		args, err := json.Marshal(map[string]any{"command": command, "background": true, "timeout_s": 3600})
		if err != nil {
			t.Fatal(err)
		}
		turn.calls = append(turn.calls, &computetest.ScriptedToolCall{Id: fmt.Sprintf("%s-%03d", prefix, i), Name: "bash", Arguments: string(args)})
	}
	return turn
}

// DUE-18. Dana gives an agent on build1, her 32-core enclave, 200 test shards,
// a build and 500 helpers. The host's own load, memory and storage decide what
// starts, each wait says what it is for, and the fixed counts only cap it.
func TestE2eUserDue18(t *testing.T) {
	const gib = int64(1) << 30
	const cores, shardCount, targetCount, helperCount = 32, 200, 64, 500
	qualification := readDueCapacityQualification(t, "DUE-18")
	shell := newDueHostShell(t, "link", "tests", "build", "suite", "tools")
	build := defaultDueHostSettings("build1")
	build.Physical, build.Logical = cores, cores
	build.Memory, build.Available = 256*gib, 240*gib
	settings := defaultDueHostWorldSettings("dana-due18")
	settings.Hosts = append(settings.Hosts, build)
	settings.ContextWindow = 1 << 20
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == build.Name {
			if err := settings.Harness.SetContainerForTest(shell); err != nil {
				t.Fatal(err)
			}
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		private := func(name string) string {
			text := world.privacy.CanaryText(name)
			authorization.Forbid(name, []byte(text))
			return text
		}
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		shard := func(i int) string { return fmt.Sprintf("shard-%03d", i) }
		output := private("DUE-18 test output")
		shell.file(t, "link/Makefile", "link:\n\t@../bin/work link link\n", 0o644)
		for i := range shardCount + 5 {
			shell.file(t, fmt.Sprintf("shards/%03d/Makefile", i), fmt.Sprintf("test:\n\t@../../bin/work tests %s\n\t@echo '%s ok'\n", shard(i), output), 0o644)
		}
		targets := func(directory, gate, goal string) {
			names := make([]string, targetCount)
			for i := range names {
				names[i] = fmt.Sprintf("%s-%02d", gate, i)
			}
			list := strings.Join(names, " ")
			shell.file(t, directory+"/Makefile", fmt.Sprintf("%s: %s\n%s:\n\t@../bin/work %s $@\n.PHONY: %s %s\n", goal, list, list, gate, goal, list), 0o644)
		}
		targets("app", "build", "build")
		targets("suite", "suite", "check")
		shell.file(t, "tools/plain", "#!/bin/bash\necho \"threads $GOMAXPROCS $OMP_NUM_THREADS $CARGO_BUILD_JOBS $CMAKE_BUILD_PARALLEL_LEVEL\"\nexec ../bin/work tools plain\n", 0o755)
		shell.measuredBy(build1.host, func(line string) dueShellUse {
			switch {
			case strings.Contains(line, "make link"):
				return dueShellUse{Memory: 40 * gib, Cores: 1}
			case strings.Contains(line, "cd shards/"):
				// A shard mostly waits.
				return dueShellUse{Memory: gib, Cores: .25}
			}
			return dueShellUse{Memory: 2 * gib, Cores: 1}
		})

		desk := laptop.openDesk(ctx, t, "due18")
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)
		world.links.join(t, laptop.device.Sidecar())
		world.links.join(t, build1.device.Sidecar())
		name := app.manage(t, build1)

		shardCommand := func(i int) string { return fmt.Sprintf("cd shards/%03d && make test", i) }
		var first, all []string
		for i := range 4 {
			first = append(first, shardCommand(shardCount+1+i))
		}
		for i := range shardCount {
			all = append(all, shardCommand(i))
		}
		const link = "cd link && make link"
		launches := &dueCapacityTurn{}
		helpers := make([]string, helperCount)
		for i := range helpers {
			helpers[i] = fmt.Sprintf("helper-%03d", i)
			launches.calls = append(launches.calls, &computetest.ScriptedToolCall{Id: "launch-" + helpers[i], Name: sidecar.HarnessToolAgentLaunch,
				Arguments: fmt.Sprintf(`{"name":%q,"model":%q,"instructions":"Answer as %s."}`, helpers[i], computetest.ScriptedModelDefaultName, helpers[i])})
		}
		waitArgs, err := json.Marshal(map[string]any{"agents": helpers, "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
		if err != nil {
			t.Fatal(err)
		}
		measured, measuredWait := dueShellTurn(t, "measure", link, shardCommand(shardCount)), dueJobWaitTurn(t, build1.model, 2)
		tight, tightWait := dueShellTurn(t, "tight", append([]string{link}, first...)...), dueJobWaitTurn(t, build1.model, 1+len(first))
		shards, shardsWait := dueShellTurn(t, "shard", all...), dueJobWaitTurn(t, build1.model, shardCount)
		builds, buildsWait := dueShellTurn(t, "build", "cd app && make build", "cd suite && make check", "cd tools && ./plain"), dueJobWaitTurn(t, build1.model, 3)
		helpersWait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: string(waitArgs)}
		end := &dueCapacityTurn{text: "Every shard passed."}
		turns := []*dueCapacityTurn{measured, measuredWait, tight, tightWait, shards, shardsWait, builds, buildsWait, launches, helpersWait, end}
		prompt := "Run the checkout suite. " + private("DUE-18 prompt")
		scriptDueCapacityTurns(t, build1.model, "due18", prompt, turns)
		var held []*computetest.ScriptedStall
		for _, helper := range helpers {
			stall := computetest.NewScriptedStall(0)
			held = append(held, stall)
			if err := build1.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Answer as " + helper + "."},
				Text: []string{helper + " is done."}, Stall: stall}); err != nil {
				t.Fatal(err)
			}
		}
		spec, err := json.Marshal(map[string]any{"name": "dana-checkout", "model": computetest.ScriptedModelDefaultName, "instructions": prompt,
			"tools": []string{"bash", sidecar.HarnessToolJobWait, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}})
		if err != nil {
			t.Fatal(err)
		}
		agentId, err := app.view.Launch(name, string(spec))
		if err != nil {
			t.Fatalf("launch Dana's agent on build1: %v", err)
		}
		agent := build1.agent(t, agentId)

		// A link never measured runs alone until its first sample. The shard is
		// then admitted by the largest peak of like work, and measured itself.
		began := func(names ...string) func(*dueShellState) bool {
			return func(state *dueShellState) bool {
				return !slices.ContainsFunc(names, func(name string) bool { return state.Begun[name] == 0 })
			}
		}
		measured.await(ctx, t, "its first commands")
		measured.release()
		shell.await(ctx, t, "a first command", func(state *dueShellState) bool { return len(state.Threads) == 1 })
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "the link and a shard", began("link", shard(shardCount)))
		world.sample(ctx, t, build1)
		shell.release(t, "link", 1)
		shell.release(t, "tests", 1)
		measuredWait.await(ctx, t, "the wait for its first commands")
		measuredWait.release()

		// The laptop loses its link to build1, whose agent works on regardless.
		tight.await(ctx, t, "the link and four shards")
		qualification.dropLinks(t, world, build1, func() { app.manage(t, build1) })

		// Also: each kind counts by its measured peak. With 44 GiB of room the
		// 40 GiB link waits for memory, and the shards behind it go first.
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Available = 70 * gib })
		world.sample(ctx, t, build1)
		tight.release()
		shell.await(ctx, t, "four shards past the link", began(shard(shardCount+1), shard(shardCount+2), shard(shardCount+3), shard(shardCount+4)))
		app.awaitWhere(ctx, t, "the link waiting for build1's memory", func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+build1.id().String()+": memory") && event.Wait().CallId == tight.calls[0].Id
		}, 1)
		if state, _, _ := shell.state(); state.Begun["link"] != 1 {
			t.Fatal("the link started without room for its measured peak")
		}
		shell.release(t, "tests", len(first))
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Available = 240 * gib })
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "the link once there is room", func(state *dueShellState) bool { return state.Begun["link"] == 2 })
		shell.release(t, "link", 1)
		tightWait.await(ctx, t, "the wait for the link")
		tightWait.release()

		// Step 1: shards start until one runs on each of the 32 cores.
		shards.await(ctx, t, "the 200 shards")
		world.sample(ctx, t, build1)
		shell.resetPeak()
		shards.release()
		full := func(state *dueShellState) bool { return len(state.Threads) == cores }
		shell.await(ctx, t, "32 shards", full)
		shardsWait.await(ctx, t, "the wait for the shards")
		shardsWait.release()
		passed := 0
		// Let some shards end while the host can't take more, and see that none starts.
		hold := func(resource string, count int, set func(*sidecar.HarnessHostSample)) {
			t.Helper()
			before, _, _ := shell.state()
			waits := app.hostWaits(build1, resource)
			var normal sidecar.HarnessHostSample
			build1.host.set(func(sample *sidecar.HarnessHostSample) {
				normal = *sample
				normal.Volumes = slices.Clone(sample.Volumes)
				set(sample)
			})
			world.sample(ctx, t, build1)
			if resource != "CPU" {
				app.awaitHostWaits(ctx, t, build1, resource, waits, shardCount-cores-passed)
			} else if waits < shardCount-cores {
				t.Fatalf("%d of %d queued shards wait for build1's CPU", waits, shardCount-cores)
			}
			shell.release(t, "tests", count)
			shell.await(ctx, t, "shards that go on and end", func(state *dueShellState) bool { return len(state.running()) == cores-count })
			world.sample(ctx, t, build1)
			state, _, _ := shell.state()
			if len(state.Commands) != len(before.Commands) || len(state.running()) != cores-count {
				t.Fatalf("with no %s to spare build1 started %d more shards", resource, len(state.Commands)-len(before.Commands))
			}
			build1.host.set(func(sample *sidecar.HarnessHostSample) { *sample = normal })
			world.sample(ctx, t, build1)
			shell.await(ctx, t, "32 shards again", full)
			passed += count
		}
		app.awaitHostWaits(ctx, t, build1, "CPU", 0, shardCount-cores)
		// Step 2, and the memory and storage holds.
		hold("CPU", 4, func(sample *sidecar.HarnessHostSample) { sample.Load = .95 })
		hold("memory", 2, func(sample *sidecar.HarnessHostSample) { sample.Available = 25 * gib })
		hold("storage", 2, func(sample *sidecar.HarnessHostSample) { sample.Volumes[0].Free = sample.Volumes[0].Total / 11 })

		// Step 4: a memory warning stops the youngest shard at once and starts none.
		shell.release(t, "tests", 1)
		passed++
		before := shell.await(ctx, t, "one more shard", func(state *dueShellState) bool {
			return full(state) && len(state.Ended) == len(first)+1+passed+1
		})
		youngest := before.running()[cores-1]
		if warned := build1.host.pressure(true); warned != 1 {
			t.Fatalf("%d watches took build1's memory warning", warned)
		}
		stopped := shell.await(ctx, t, "a stopped shard", func(state *dueShellState) bool { return state.Commands[youngest.Started].Ended })
		if !stopped.Commands[youngest.Started].Killed || len(stopped.Commands) != len(before.Commands) {
			t.Fatalf("the warning stopped %+v and started %d", stopped.Commands[youngest.Started], len(stopped.Commands)-len(before.Commands))
		}
		app.awaitWhere(ctx, t, "the stopped shard queued again", func(event *sidecar.HarnessEvent) bool {
			var call, status string
			var revision int
			return event.Type == sidecar.HarnessEventJobUpdate && event.Decode("status", &status) && status == "queued" && event.Decode("call", &call) &&
				event.Decode("revision", &revision) && revision > 1 && strings.HasPrefix(call, "shard-")
		}, 1)
		build1.host.pressure(false)
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "32 shards after the warning", full)
		shell.release(t, "tests", 2*shardCount)
		builds.await(ctx, t, "the build")
		state, _, _ := shell.state()
		killed := map[string]int{}
		for _, command := range state.Commands {
			if command.Killed {
				killed[command.Line]++
			}
		}
		if state.Peak > cores || len(killed) == 0 || killed[youngest.Line] == 0 {
			t.Fatalf("%d shards ran at once on %d cores, and the warning stopped %v", state.Peak, cores, killed)
		}
		for i := range shardCount {
			if state.Ended[shard(i)] != 1 || state.Begun[shard(i)] != 1+killed[shardCommand(i)] {
				t.Fatalf("%s began %d times and ended %d times, stopped %d times", shard(i), state.Begun[shard(i)], state.Ended[shard(i)], killed[shardCommand(i)])
			}
		}

		// Step 3: the build and the test runner share the host's 32 tokens, and
		// a tool that can't share gets the one thread it holds.
		shell.resetPeak()
		builds.release()
		shell.await(ctx, t, "32 threads of three tools", full)
		shell.release(t, "build", targetCount/2)
		shell.release(t, "suite", targetCount/2)
		shell.await(ctx, t, "both tools at work", func(state *dueShellState) bool {
			return full(state) && slices.ContainsFunc(state.Threads, func(thread dueShellThread) bool { return thread.gate == "build" || thread.gate == "suite" })
		})
		shell.release(t, "build", targetCount/2)
		shell.release(t, "suite", targetCount/2)
		shell.release(t, "tools", 1)
		buildsWait.await(ctx, t, "the wait for the build")
		buildsWait.release()
		launches.await(ctx, t, "its 500 helpers")
		if state, _, _ := shell.state(); state.Peak != cores {
			t.Fatalf("the build, the test runner and the tool ran %d threads at once, want all %d", state.Peak, cores)
		}
		if shown := dueCapacityRequest(t, build1.model.Calls()[8]); !strings.Contains(shown, "threads 1 1 1 1") {
			t.Fatalf("the tool that can't share tokens did not get one thread:\n%s", shown)
		}

		// Step 5: 32 helpers work at once, and the others wait for a free agent.
		reached := make(chan int, helperCount)
		for i, stall := range held {
			go func() {
				select {
				case <-stall.Reached():
					reached <- i
				case <-ctx.Done():
				}
			}()
		}
		launches.release()
		helpersWait.await(ctx, t, "the wait for its helpers")
		helpersWait.release()
		working := func(count int) []int {
			t.Helper()
			var got []int
			for range count {
				select {
				case i := <-reached:
					got = append(got, i)
				case <-ctx.Done():
					t.Fatalf("%d helpers started, want %d: %v", len(got), count, ctx.Err())
				}
			}
			return got
		}
		atWork := working(cores)
		app.awaitWhere(ctx, t, "the other helpers waiting for an agent slot", func(event *sidecar.HarnessEvent) bool {
			record := event.Wait()
			return record != nil && record.Phase == sidecar.HarnessWaitPhaseStart && record.Row == "K-33" && record.Cause == sidecar.HarnessWaitAgent
		}, helperCount-cores)
		if len(reached) != 0 {
			t.Fatalf("%d helpers more than the backstop's %d started", len(reached), cores)
		}
		for _, i := range atWork[:4] {
			held[i].Release()
		}
		working(4)
		for _, stall := range held {
			stall.Release()
		}
		end.await(ctx, t, "its last words")
		end.release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		calls := slices.DeleteFunc(build1.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != agent.Run().Id() })
		if len(calls) != len(turns) {
			t.Fatalf("Dana's agent made %d model calls, want %d", len(calls), len(turns))
		}
		world.checkRecord(ctx, t, laptop.record, build1, agent, calls, "Every shard passed.")
		checkDue18Shells(ctx, t, laptop, build1, app)
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		world.checkPrivacy(t, authorization)
		qualification.completed = true
	})
}

// Builds and test shards need a shell, and only the enclave offers one. An
// agent on Dana's laptop has no command to run them with.
func checkDue18Shells(ctx context.Context, t testing.TB, laptop, build1 *dueHostDevice, app *dueHostView) {
	t.Helper()
	agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":"dana-laptop","model":%q}`, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.view.Close(agentId); err != nil {
			t.Errorf("close the laptop's agent: %v", err)
		}
	}()
	turns := []*dueCapacityTurn{{text: "There is no shell here."}}
	const prompt = "Run the suite on this laptop."
	scriptDueCapacityTurns(t, laptop.model, "due18-laptop", prompt, turns)
	if err := app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	turns[0].await(ctx, t, "the laptop's model")
	turns[0].release()
	if err := laptop.agent(t, agentId).WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	offers := func(host *dueHostDevice) bool {
		return slices.ContainsFunc(host.model.Calls()[0].Request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == "bash" })
	}
	if offers(laptop) || !offers(build1) {
		t.Fatalf("a shell is offered on the laptop: %t, on build1: %t", offers(laptop), offers(build1))
	}
}

// A step the agent hands to a helper. It reads and answers yes or no, so the
// Harness may start it on any of Dana's hosts she has a session with.
func dueScoutStep(id string, estimate int) dueCapacityStep {
	return dueCapacityStep{Id: id, Title: "Read page " + id, State: "todo", Estimate: estimate, Agent: &sidecar.AgentWorkLaunch{
		Model: computetest.ScriptedModelDefaultName, Instructions: dueScoutPrompt(id), Tools: []string{"read"},
		AnswerSchema: json.RawMessage(`{"type":"boolean"}`)}}
}

// What the helper of a scout step is asked.
func dueScoutPrompt(id string) string { return "Say whether page " + id + " is complete." }

// One agent of Dana's whose plan is all scout steps, and the helper answers
// each of its hosts holds for it.
type dueScouts struct {
	id    string
	agent sidecar.HarnessAgent
	plan  *dueCapacityTurn
	// The turn after the plan, once every step has a host.
	started *dueCapacityTurn
	end     *dueCapacityTurn
	steps   []string
	helpers map[*dueHostDevice]map[string]*computetest.ScriptedStall
}

// Open the agent on host and ask it for its plan. Every one of hosts can
// answer any step, so the test sees which one was given it.
func (self *dueHostView) openScouts(ctx context.Context, t testing.TB, host *dueHostDevice, name string, hosts []*dueHostDevice, steps ...dueCapacityStep) *dueScouts {
	t.Helper()
	agentId, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	plan := &dueCapacityPlan{Goal: "Every page is complete", Done: "Each page was read", FirstPass: []string{"The pages are read"}, Deadline: "2 hours", Steps: steps}
	scouts := &dueScouts{id: agentId, agent: host.agent(t, agentId), helpers: map[*dueHostDevice]map[string]*computetest.ScriptedStall{}}
	scouts.plan = &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
	scouts.started = &dueCapacityTurn{name: "write", args: `{"path":"pages.json","content":"{}\n"}`}
	scouts.end = &dueCapacityTurn{text: "Every page is complete."}
	prompt := "Read the pages with " + name + "."
	scriptDueCapacityTurns(t, host.model, name, prompt, []*dueCapacityTurn{scouts.plan, scouts.started})
	// The answers come back as messages of the run, after the write's result.
	scouts.end.stall = computetest.NewScriptedStall(0)
	if err := host.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Child answer"}, Text: []string{scouts.end.text},
		Stall: scouts.end.stall, Usage: &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		scouts.steps = append(scouts.steps, step.Id)
	}
	for _, one := range hosts {
		scouts.helpers[one] = map[string]*computetest.ScriptedStall{}
		for _, id := range scouts.steps {
			stall := computetest.NewScriptedStall(0)
			scouts.helpers[one][id] = stall
			if err := one.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: dueScoutPrompt(id)}, Text: []string{"true"},
				Stall: stall, Usage: &sidecar.InferUsage{InputTokens: 20, OutputTokens: 1}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := self.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	scouts.plan.await(ctx, t, "its plan")
	return scouts
}

// Wait until some host's model has the step, and return that host.
func (self *dueScouts) host(ctx context.Context, t testing.TB, step string) *dueHostDevice {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	got := make(chan *dueHostDevice, len(self.helpers))
	for host, helpers := range self.helpers {
		go func() {
			select {
			case <-helpers[step].Reached():
				got <- host
			case <-ctx.Done():
			}
		}()
	}
	select {
	case host := <-got:
		return host
	case <-ctx.Done():
		t.Fatalf("no host was given step %s: %v", step, ctx.Err())
		return nil
	}
}

// Let every helper answer, take the answers back and end the run.
func (self *dueScouts) finish(ctx context.Context, t testing.TB, app *dueHostView, host *dueHostDevice) {
	t.Helper()
	self.started.await(ctx, t, "the turn after its plan")
	for _, helpers := range self.helpers {
		for _, stall := range helpers {
			stall.Release()
		}
	}
	app.awaitWhere(ctx, t, "the helpers' answers in the agent's queue", func(event *sidecar.HarnessEvent) bool {
		var queued []string
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == self.id && event.Decode("steering", &queued) && len(queued) == len(self.steps)
	}, 1)
	self.started.release()
	self.end.await(ctx, t, "the helpers' answers")
	shown := dueLastRequest(t, host.model)
	if answers := strings.Count(shown, `Child answer`); answers != len(self.steps) {
		t.Fatalf("the agent was given %d answers of %d helpers:\n%s", answers, len(self.steps), shown)
	}
	self.end.release()
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	work := app.card(t, self.id)
	for _, step := range work.Steps {
		if step.State != sidecar.AgentWorkDone {
			t.Fatalf("step %s ended %s", step.Id, step.State)
		}
	}
}

// Dana has a session open on each of hosts from where app runs, which is what
// lets the Harness there place its own work on them.
func (self *dueHostView) openSessions(ctx context.Context, t testing.TB, hosts ...*dueHostDevice) {
	t.Helper()
	for _, host := range hosts {
		prompt := "Stand by on " + host.name + "."
		turn := &dueCapacityTurn{text: "Standing by."}
		scriptDueCapacityTurns(t, host.model, "stand-by-"+host.name, prompt, []*dueCapacityTurn{turn})
		spec, err := json.Marshal(map[string]any{"name": "stand-by-" + host.name, "model": computetest.ScriptedModelDefaultName, "instructions": prompt})
		if err != nil {
			t.Fatal(err)
		}
		agentId, err := self.view.Launch(self.manage(t, host), string(spec))
		if err != nil {
			t.Fatalf("launch an agent on the %s: %v", host.name, err)
		}
		turn.await(ctx, t, "its first words on the "+host.name)
		turn.release()
		agent := host.agent(t, agentId)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		self.attach(ctx, t, host, agent)
	}
}

// DUE-19. An agent on build1 has steps its Harness may start elsewhere. They
// stay with their data while build1 has room, and go to build2 once build1 has
// been full for five seconds. The first pass's serial step goes to the
// fastest cores, and nothing goes to a host asleep or out of Dana's reach.
//
// Commands are not placed on another enclave, and no agent in an enclave can
// propose one more, so the case is not complete. See the skip at its end.
func TestE2eUserDue19(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-19")
	settings := defaultDueHostWorldSettings("dana-due19")
	settings.Agents = true
	build1, build2 := defaultDueHostSettings("build1"), defaultDueHostSettings("build2")
	for _, host := range []*dueHostSettings{build1, build2} {
		host.Physical, host.Logical, host.Speed = 16, 16, 1
	}
	build2.Speed = 2
	settings.Hosts = []*dueHostSettings{build1, build2, defaultDueHostSettings("laptop"), defaultDueHostSettings("desktop")}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		build1, build2 := world.hosts["build1"], world.hosts["build2"]
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
		}
		app := newDueHostView(t, "build1", build1.openDesk(ctx, t, "due19").app)
		app.registerKey(t)
		app.openSessions(ctx, t, build2)
		both := []*dueHostDevice{build1, build2}
		load := func(host *dueHostDevice, load float64) {
			t.Helper()
			host.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, host)
		}
		at := func(scouts *dueScouts, step string, want *dueHostDevice) {
			t.Helper()
			if host := scouts.host(ctx, t, step); host != want {
				t.Fatalf("step %s went to %s, want %s", step, host.name, want.name)
			}
		}

		// Both have room. The step that decides how long the first pass takes
		// goes to build2's faster cores, and the other stays with its data.
		first := app.openScouts(ctx, t, build1, "first-pages", both, dueScoutStep("one", 30), dueScoutStep("two", 10))
		first.plan.release()
		at(first, "one", build2)
		at(first, "two", build1)
		first.finish(ctx, t, app, build1)

		// Step 1: build1 is full. The step waits five seconds for it, then
		// goes to build2, and its answer comes back.
		second := app.openScouts(ctx, t, build1, "second-pages", both, dueScoutStep("three", 10))
		load(build1, .95)
		second.plan.release()
		at(second, "three", build2)
		run := second.agent.Run().Id()
		waited := app.awaitWhere(ctx, t, "the end of the wait for build1", func(event *sidecar.HarnessEvent) bool {
			record := event.Wait()
			return record != nil && record.RunId == run && record.Row == "K-98" && record.Phase == sidecar.HarnessWaitPhaseEnd
		}, 1)[0].Wait()
		hold := sidecar.DefaultHarnessSettings().Hosts.LocalityWait
		if waited.Cause != sidecar.HarnessWaitHost || waited.On != "host "+build1.id().String()+": CPU" || !waited.Deadline.Equal(waited.Started.Add(hold)) {
			t.Fatalf("the step waited for %+v", waited)
		}
		load(build1, .1)
		second.finish(ctx, t, app, build1)

		// Also: build2 sleeps. With build1 full again the step waits for it,
		// and nothing reaches build2.
		third := app.openScouts(ctx, t, build1, "third-pages", both, dueScoutStep("four", 10))
		before := len(build2.model.Calls())
		build2.host.sleep(true)
		world.links.sleep(build2.id(), true)
		load(build1, .95)
		third.plan.release()
		app.awaitWhere(ctx, t, "work that waits for build1", func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+build1.id().String()+": CPU")
		}, 1)
		load(build1, .1)
		at(third, "four", build1)
		third.finish(ctx, t, app, build1)
		if calls := len(build2.model.Calls()); calls != before {
			t.Fatalf("the sleeping build2 was given %d calls", calls-before)
		}

		// Dana has no session with her laptop or her desktop from here, and
		// neither was given anything.
		for _, name := range []string{"laptop", "desktop"} {
			if calls := world.hosts[name].model.Calls(); len(calls) != 0 {
				t.Errorf("the %s was given %d calls", name, len(calls))
			}
		}
		world.checkPrivacy(t, authorization)
	})
	if !t.Failed() && !t.Skipped() {
		_ = qualification
		t.Skip("DUE-19 is not complete: the Harness has no way to run a bash, build or test-shard call on another enclave " +
			"(harness_host_step.go places only read-only plan children, and a shell call's one target is its own host), " +
			"and enclave_create is registered for the local profile only, so an agent on build1 can't propose build3 with its cost and the time it saves. " +
			"The placement of steps, the five-second wait, the fastest cores and the sleeping host passed above.")
	}
}

// Graham's bounds of a schedule: at least the critical path and the work each
// core gets, and at most their sum.
func dueScheduleBounds(critical, work, cores int) (int, int) {
	share := (work + cores - 1) / cores
	return max(critical, share), critical + share
}

// DUE-20. The same plan and deadline on one 16-core host, then on three. One
// host's schedule can't fit the first pass, so it is cut before anything is
// built. Three hosts' schedule is shorter and fits all of it. At run time a
// step goes to whichever host falls idle first.
//
// A step's width is not part of a plan, so the schedule can't tell a build that
// fills a host from a shard on one core. See the skip at the end.
func TestE2eUserDue20(t *testing.T) {
	const cores, shardCount, shardMinutes, modelMinutes = 16, 48, 20, 30
	qualification := readDueCapacityQualification(t, "DUE-20")
	settings := defaultDueHostWorldSettings("dana-due20")
	settings.Agents = true
	settings.Hosts = nil
	for _, name := range []string{"build1", "build2", "build3"} {
		host := defaultDueHostSettings(name)
		host.Physical, host.Logical = cores, cores
		settings.Hosts = append(settings.Hosts, host)
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		build1, build2, build3 := world.hosts["build1"], world.hosts["build2"], world.hosts["build3"]
		all := []*dueHostDevice{build1, build2, build3}
		for _, host := range all {
			world.links.join(t, host.device.Sidecar())
		}
		app := newDueHostView(t, "build1", build1.openDesk(ctx, t, "due20").app)
		app.registerKey(t)

		design := func() *dueCapacityPlan {
			plan := &dueCapacityPlan{Goal: "A working crawl", Done: "Every shard is written", FirstPass: []string{"The crawl runs"}, Deadline: "100 minutes",
				Steps: []dueCapacityStep{{Id: "model", Title: "Data model", State: "todo", Skeleton: true, Estimate: modelMinutes, Makes: []string{"model.json"}}}}
			for i := range shardCount {
				id := fmt.Sprintf("shard-%02d", i)
				plan.Steps = append(plan.Steps, dueCapacityStep{Id: id, Title: "Crawl shard " + strconv.Itoa(i), State: "todo", Estimate: shardMinutes,
					After: []string{"model"}, Makes: []string{id + ".json"}})
			}
			return plan
		}
		const work = modelMinutes + shardCount*shardMinutes
		firstPass := func(card *sidecar.HarnessRunCard) int {
			count := 0
			for _, step := range card.Steps {
				if !step.Later {
					count++
				}
				if step.State != sidecar.AgentWorkTodo {
					t.Errorf("step %s is %s while the first pass is still planned", step.Id, step.State)
				}
			}
			return count
		}
		// Ask a new agent for plan, then for each revision of it in turn, and
		// return its card after each. The run ends there: only the plan matters.
		planned := func(name string, hosts int, plans ...*dueCapacityPlan) ([]*sidecar.HarnessRunCard, []string) {
			t.Helper()
			agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
			if err != nil {
				t.Fatal(err)
			}
			agent := build1.agent(t, agentId)
			var turns []*dueCapacityTurn
			for _, plan := range plans {
				turns = append(turns, &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)})
			}
			turns = append(turns, &dueCapacityTurn{text: "The plan stands."})
			prompt := "Plan the crawl with " + name + " in 100 minutes."
			scriptDueCapacityTurns(t, build1.model, name, prompt, turns)
			if err := app.view.Prompt(agentId, prompt); err != nil {
				t.Fatal(err)
			}
			turns[0].await(ctx, t, "its plan")
			app.awaitHosts(ctx, t, agent.Run().Id(), fmt.Sprintf("a report of %d hosts", hosts),
				func(*dueHostDevice, *sidecar.HarnessHostSample) bool { return true }, all[:hosts]...)
			var cards []*sidecar.HarnessRunCard
			var shown []string
			for i := range plans {
				turns[i].release()
				turns[i+1].await(ctx, t, "the turn after its plan")
				cards = append(cards, app.card(t, agentId))
				shown = append(shown, dueLastRequest(t, build1.model))
			}
			app.view.Abort(agentId)
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			return cards, shown
		}
		within := func(card *sidecar.HarnessRunCard, critical, work, hosts int) {
			t.Helper()
			floor, ceiling := dueScheduleBounds(critical, work, hosts*cores)
			if got := card.Fit.EstimateMinutes; got < floor || ceiling < got {
				t.Errorf("the schedule on %d hosts takes %d minutes, outside %d to %d", hosts, got, floor, ceiling)
			}
		}

		// Step 1: 48 shards of 20 minutes take 16 cores an hour after the half
		// hour before them. With the buffer that misses the deadline, and even
		// the shortest schedule would, so the agent cuts before it builds.
		cut := design()
		for i := range cut.Steps {
			if i > cores {
				cut.Steps[i].Pass, cut.Steps[i].Note = "later", "One host has 16 cores"
			}
		}
		one, shown := planned("one-host", 1, design(), cut)
		if one[0].Fit.EstimateMinutes != 90 || one[0].Fit.Fits || firstPass(one[0]) != 1+shardCount ||
			!strings.Contains(shown[0], dueCutRequest) || !strings.Contains(shown[0], "The forecast is 60 min behind.") {
			t.Fatalf("one host planned %+v and asked:\n%s", one[0].Fit, shown[0])
		}
		if one[1].Fit.EstimateMinutes != 50 || !one[1].Fit.Fits || firstPass(one[1]) != 1+cores || len(one[1].Fit.Cuts) != shardCount-cores ||
			strings.Contains(shown[1], dueCutRequest) {
			t.Fatalf("one host's cut plan is %+v and asked:\n%s", one[1].Fit, shown[1])
		}
		within(one[0], 50, work, 1)

		// Step 2: with her other two hosts the same plan and deadline fit whole.
		app.openSessions(ctx, t, build2, build3)
		three, shown := planned("three-hosts", 3, design())
		if three[0].Fit.EstimateMinutes != 50 || !three[0].Fit.Fits || firstPass(three[0]) != 1+shardCount || len(three[0].Fit.Cuts) != 0 ||
			strings.Contains(shown[0], dueCutRequest) {
			t.Fatalf("three hosts planned %+v and asked:\n%s", three[0].Fit, shown[0])
		}
		within(three[0], 50, work, 3)
		// A plan with nothing to do at once is no shorter for more hosts, and
		// no longer either.
		serial := design()
		serial.Steps = serial.Steps[:4]
		for i := range serial.Steps[1:] {
			serial.Steps[i+1].After = []string{serial.Steps[i].Id}
		}
		line, _ := planned("one-line", 3, serial)
		if line[0].Fit.EstimateMinutes != modelMinutes+3*shardMinutes {
			t.Fatalf("a serial plan takes %d minutes on three hosts", line[0].Fit.EstimateMinutes)
		}

		// Step 3: build1 is busy. Each step goes to the host that is idle when
		// its turn comes, and with none idle it waits for the first to be.
		load := func(host *dueHostDevice, load float64) {
			t.Helper()
			host.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, host)
		}
		load(build3, .3)
		scouts := app.openScouts(ctx, t, build1, "pull-pages", all, dueScoutStep("one", 10), dueScoutStep("two", 10), dueScoutStep("three", 10))
		load(build1, .95)
		scouts.plan.release()
		for _, step := range []struct {
			id   string
			want *dueHostDevice
		}{{id: "one", want: build2}, {id: "two", want: build3}} {
			if host := scouts.host(ctx, t, step.id); host != step.want {
				t.Fatalf("step %s went to %s, want the idle %s", step.id, host.name, step.want.name)
			}
			load(step.want, .95)
		}
		app.awaitHostWaits(ctx, t, build1, "CPU", 0, 1)
		for host, helpers := range scouts.helpers {
			select {
			case <-helpers["three"].Reached():
				t.Fatalf("the full %s was given the third step", host.name)
			default:
			}
		}
		load(build2, .1)
		if host := scouts.host(ctx, t, "three"); host != build2 {
			t.Fatalf("the third step went to %s, want build2, idle again", host.name)
		}
		load(build1, .1)
		scouts.finish(ctx, t, app, build1)
		world.checkPrivacy(t, authorization)
	})
	if !t.Failed() && !t.Skipped() {
		_ = qualification
		t.Skip("DUE-20 is not complete: a plan's step has no width, so the simulated schedule can't run one host's builds one after another " +
			"and three hosts' in parallel, and test shards and builds are shell calls the Harness can't run on another enclave (see DUE-19). " +
			"The one-host and three-host fits, the early cut, the bounds and the pull by idle hosts passed above.")
	}
}
