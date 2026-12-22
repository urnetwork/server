//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE: a run keeps to the person's time (INTEGRATION.md's DUE family).
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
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
