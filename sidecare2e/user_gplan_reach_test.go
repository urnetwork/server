//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GPLAN-6 to GPLAN-10: the rest of Dana's Google AI plan, run by the Antigravity on a computer of hers. No device can reach
// another's Antigravity in this build, so the cases themselves don't run, for the reason user_gplan_test.go gives. What a
// person meets today does: where Google's calls may leave from, the plan's model in a program and on its schedule, and the
// disclosure as it covers a person's devices and changes.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The enclave Dana could run Antigravity in.
	userGplanRoom = "dana-room"
	// Gemini 4 Carbon as a program names it on her plan.
	userGplanProgramModel = "google-gemini-4-carbon"
	userGplanProgramAbout = "A synthetic night run"
	userGplanProgramTask  = "Write the night's digest."
)

// GPLAN-6 refuses everyone but Dana's own devices on her laptop. An empty picker on Cleo's phone would prove nothing here,
// since Dana's own is empty too.
func TestE2eUserGplan6(t *testing.T) {
	t.Skip("GPLAN-6 " + userGplanLinkMissing + ". Its refusals also require the plan's machine to take a task")
}

// GPLAN-7 holds the plan to the computer it runs on. TestE2eUserGplan7Egress holds what its settings and the team's rule say.
func TestE2eUserGplan7(t *testing.T) {
	t.Skip("GPLAN-7 " + userGplanLinkMissing + ". Its refused models also require a machine's offer to list them, and the address " +
		"Google sees and the run refused on a laptop require a run")
}

// GPLAN-8 runs a nightly program on the plan. TestE2eUserGplan8Program holds its import, its card and a night without a machine.
func TestE2eUserGplan8(t *testing.T) {
	t.Skip("GPLAN-8 " + userGplanLinkMissing + ". Its nights also require Antigravity's prompts, limit and sign-out to reach the run")
}

// GPLAN-9 shows what the plan risks before the first connect. TestE2eUserGplan9Disclosure holds it up to the machine.
func TestE2eUserGplan9(t *testing.T) {
	t.Skip("GPLAN-9 " + userGplanLinkMissing + ". Its list of machines, its badges, harness_run's disclosure_required and the " +
		"administrator's line for a Workspace account also require a machine's offer")
}

// GPLAN-10 checks each release of Antigravity before it runs.
func TestE2eUserGplan10(t *testing.T) {
	t.Skip("GPLAN-10 " + userGplanLinkMissing + ". Its releases also require the codec that reads one")
}

// The shared close (README.md) of a case in which the plan takes no run, made before its world and its folders. record says
// where the case reads what was decided.
func closeUserGplan(t *testing.T, name, record string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("no model is called, which the case asks the engine or the broker itself", sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
	return closing
}

// GPLAN-7 as far as this build goes. Google's Leaves from takes the computer or the enclave Antigravity runs in and
// nothing else, whatever leaves for every other model, and the team's rule on exits refuses the computer by its reason.
func TestE2eUserGplan7Egress(t *testing.T) {
	stock := newUserVariantRun(t, "GPLAN-7", "default")
	closing := closeUserGplan(t, "GPLAN-7", "each of Ana's rules is read by what Dana's phone then says of it")
	closing.leaveOut("a choice is one setting, which the case reads on both devices after each change", sidecartest.CaseCheckOnce)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		team := plans.newTeam(t, ctx, "google-team")
		dana := plans.enroll(t, ctx, team, "dana-google", 3, nil)
		laptop, phone, server := dana.devices[0], dana.devices[1], dana.devices[2]
		ana := team.Owner.Devices()[0]
		plans.addEnclave(t, ctx, team, dana, userGplanRoom)
		save := func(egress sidecar.AclComputeModelEgress) error {
			_, err := team.SaveAclPolicy(ctx, ana, plans.exitPolicy(t, egress, server, laptop, phone))
			return err
		}
		limit := func(egress sidecar.AclComputeModelEgress) {
			t.Helper()
			if err := save(egress); err != nil {
				t.Fatalf("Ana's saved policy: %v", err)
			}
		}
		// a chaos run loses api's answer to Ana's first rule, or evs's to Dana's choice, each of which stands once
		ruled := stock.Disturb(t, world.World, 0, 2, userLostConfigBase())
		if stock.Picks(0, 2) {
			saved := len(sidecar.AclLog(ana.Follower().Client().State()))
			if err := save(sidecar.AclComputeModelEgressAny); err == nil {
				t.Fatal("Ana's save, whose answer was lost, was told as done")
			}
			// she is told that no answer came and saves again, which finds her rule in force
			limit(sidecar.AclComputeModelEgressAny)
			if entries := len(sidecar.AclLog(ana.Follower().Client().State())); entries != saved+1 {
				t.Fatalf("Ana's one rule is %d entries of the policy's log", entries-saved)
			}
		} else {
			limit(sidecar.AclComputeModelEgressAny)
		}
		ruled()
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		hearCaseApp(t, app)
		models := sdk.NewSidecarModelsForTest(t, phone.Sidecar())

		// Her enclave, set on the phone, is what her laptop reads.
		room := sidecar.ModelEgress("enclave:" + userGplanRoom)
		chose := stock.Disturb(t, world.World, 1, 2, userLostPush(1, dana.vault))
		setUserModel9OnPhone(t, models, sidecar.PlanIdGoogle, room)
		chose()
		chosen := map[string]sidecar.ModelEgress{sidecar.PlanIdGoogle: room}
		awaitUserModel9(t, ctx, chosen, laptop, phone)

		// URnetwork's exits, one of its countries and another of her devices are refused for Google, in the same words on
		// both screens, and the choice she made stays.
		why := sidecar.ErrGooglePlanMachineEgress.Error()
		for _, choice := range []sidecar.ModelEgress{"auto:ca", sidecar.ModelEgressAuto, "exit:" + userModel9Home} {
			change, err := json.Marshal(map[string]any{"egress": map[string]string{"provider": sidecar.PlanIdGoogle, "choice": string(choice)}})
			if err != nil {
				t.Fatal(err)
			}
			if err := models.SetSettings(string(change)); err == nil || !strings.Contains(err.Error(), why) {
				t.Errorf("the phone took %s for Google, or refused it without saying why: %v", choice, err)
			} else {
				sayUserReview(irevPhone, "the refused choice "+string(choice), err.Error(), why)
			}
			transcript, err := terminal.planConverse(t, ctx, nil, "models", "set", "--egress="+string(choice), "--provider="+sidecar.PlanIdGoogle)
			if err == nil || !strings.Contains(transcript, why) {
				t.Errorf("the terminal took %s for Google, or refused it without saying why: %v\n%s", choice, err, transcript)
			}
			sayUserReview(irevDesktop, "ur models set --egress="+string(choice), transcript, why)
		}
		requireUserModel9(t, ctx, chosen, laptop, phone)

		// A country for every other model leaves Google's choice alone.
		setUserModel9OnPhone(t, models, userModel9Default, "auto:ca")
		chosen[userModel9Default] = "auto:ca"
		awaitUserModel9(t, ctx, chosen, laptop, phone)
		sayUserReview(irevDesktop, "ur models settings", terminal.planRun(t, ctx, "models", "settings"), "egress google: "+string(room))

		// The team held to its exits refuses the computer and says so. Without that rule Dana picks the laptop again.
		awaitUserGplanDevice(t, ctx, app, "")
		limit(sidecar.AclComputeModelEgressExits)
		awaitUserGplanDevice(t, ctx, app, sidecar.ModelEgressRefusedPolicy)
		limit(sidecar.AclComputeModelEgressAny)
		awaitUserGplanDevice(t, ctx, app, "")
		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdGoogle, string(room), sidecar.ModelEgressDevice)
		chosen[sidecar.PlanIdGoogle] = sidecar.ModelEgressDevice
		awaitUserModel9(t, ctx, chosen, laptop, phone)

		requireUserDirectCalls(t, world, 0)
		closing.Plant(closing.currentCapture(), "where Google's calls leave from", string(room))
		closing.finish(ctx, t)
		stock.Complete()
	}, closing.join)
}

// Waits until the phone offers this device as a way out, refused by refusedBy or not at all. A refusal says why.
func awaitUserGplanDevice(t testing.TB, ctx context.Context, app *sdk.Sidecar, refusedBy sidecar.ModelEgressRefusal) {
	t.Helper()
	userRecoveryWait(ctx, t, "this device among the phone's ways out", func() (bool, error) {
		offered := struct {
			Choices []sidecar.ModelEgressChoice `json:"choices"`
		}{}
		raw := app.ModelEgresses()
		if err := json.Unmarshal([]byte(raw), &offered); err != nil {
			return false, err
		}
		index := slices.IndexFunc(offered.Choices, func(choice sidecar.ModelEgressChoice) bool {
			return choice.Egress == sidecar.ModelEgressDevice && choice.RefusedBy == refusedBy && (choice.Refusal == "") == (refusedBy == "")
		})
		if index < 0 {
			return false, fmt.Errorf("want it refused by %q: %s", refusedBy, raw)
		}
		if choice := offered.Choices[index]; refusedBy != "" {
			sayUserReview(irevPhone, "the refusal of this device as a way out", string(choice.Egress)+": "+choice.Refusal, choice.Refusal)
		}
		return true, nil
	})
}

// GPLAN-8 as far as this build goes. A program takes the plan's model only by its person's own pick for that agent. The
// pick does not travel with the program's file, whose import asks again. Its schedule's card says that nobody watches,
// and a run that finds no machine on the plan stops, with no other model asked.
func TestE2eUserGplan8Program(t *testing.T) {
	stock := newUserVariantRun(t, "GPLAN-8", "default")
	closing := closeUserGplan(t, "GPLAN-8", "the schedule's one approval is read on the phone in the step that signs it")
	policy, notice := newImp23Policy(t, sidecar.RealClock{}), readUserGplanDisclosure(t)
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		const name = "night-digest"
		terminal := world.terminal
		terminal.serve(t, sidecar.ProgramExportDaemonMethods(terminal.daemon), sidecar.ProgramImportDaemonMethods(terminal.daemon))
		store, err := world.core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: userGplanProgramAbout, Entry: name, Trusted: true,
			Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: userGplanProgramModel,
				Instructions: userGplanProgramTask, Tools: []string{"read"}, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}}}
		put := &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}
		if _, err := store.Put(ctx, put); !errors.Is(err, sidecar.ErrProgramPlanChoice) {
			t.Fatalf("a save that picks no plan's model for the agent: %v", err)
		}
		// a chaos run loses evs's answer to the push of the program with her pick, or of the one she imports
		disturbed := stock.Disturb(t, world.world, 0, 1, userLostPush(1+int(stock.Seed%2), world.vault))
		put.PlanModels = map[string]string{name: userGplanProgramModel}
		if _, err := store.Put(ctx, put); err != nil {
			t.Fatalf("save the program with Dana's pick: %v", err)
		}
		if err := world.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// No connected machine offers the plan: the run is refused for its model, and the paid one is not asked instead.
		programs := terminal.app.Programs()
		if answer, err := programs.Run(program.Id.String(), "{}"); err == nil || !strings.Contains(err.Error(), sidecar.ProgramRunRefusedModel) {
			t.Fatalf("run the program with no machine on the plan: %s, %v", answer, err)
		}
		if calls := world.model.Calls(); len(calls) != 0 {
			t.Fatalf("%d calls went to another model in the plan's place", len(calls))
		}

		// The file names the plan's model, and whoever imports it is asked for one.
		path := filepath.Join(t.TempDir(), "night-digest.agentx")
		tmpl18ExportFile(t, terminal, program.Id, path)
		raw, err := programs.ReviewImport(path)
		sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
		if len(sheet.Agents) != 1 || sheet.Agents[0].Model != userGplanProgramModel || !sheet.Agents[0].PlanChoice || !sheet.Agents[0].ModelRefused ||
			slices.Contains(sheet.Models, userGplanProgramModel) || !slices.Contains(sheet.Models, irevWorker) {
			t.Fatalf("the import sheet does not ask for the agent's model: %+v", sheet)
		}
		before := world.programs(ctx, t)
		planChoice, err := json.Marshal(&sidecar.ProgramImportChoices{Models: map[string]string{name: userGplanProgramModel}})
		if err != nil {
			t.Fatal(err)
		}
		for _, choices := range []string{"", string(planChoice)} {
			if answer, err := programs.Import(sheet.ReviewId, choices); err == nil || !strings.Contains(err.Error(), "import_model_choice") {
				t.Fatalf("the import went ahead with the choices %q: %s, %v", choices, answer, err)
			}
		}
		if after := world.programs(ctx, t); !slices.Equal(after, before) {
			t.Fatalf("the refused imports left %d programs, want %d", len(after), len(before))
		}
		transcript, err := terminal.terminal.planConverse(t, ctx, []userPlanStep{
			{prompt: "Model for " + name + ": ", answer: irevWorker, act: func(shown string) {
				if !strings.Contains(shown, userGplanProgramModel+" (choose this personal plan model or another model for this agent)") {
					t.Errorf("the terminal asked for a model before it said why:\n%s", shown)
				}
			}},
			{prompt: "Import this program?", answer: "y"},
		}, "program", "import", path)
		if err != nil {
			t.Fatalf("ur program import: %v\n%s", err, transcript)
		}
		sayUserReview(irevDesktop, "ur program import", transcript, name, userGplanProgramModel, irevWorker)
		imported := tmpl18Imported(t, transcript)
		if err := world.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		disturbed()
		version, err := store.Get(ctx, imported)
		if err != nil {
			t.Fatal(err)
		}
		if imported == program.Id || version.Program.Trusted || version.Program.Agents[0].Spec.Model != irevWorker {
			t.Fatalf("the imported program: %+v", version.Program)
		}

		installUserGplanPolicy(ctx, t, policy, notice, world.core, world.app.Core())
		runUserGplanSchedule(ctx, t, world, program, notice)

		// Her own program and the one import she finished are all her vault holds.
		const saved, task = "a program in the vault", "a program's instructions"
		for _, id := range []sidecar.Id{program.Id, imported} {
			closing.Effects().Did(saved, id.String())
		}
		closing.Effects().Read(saved, func(ctx context.Context) ([]string, error) {
			versions, err := store.List(ctx)
			ids := []string{}
			for _, version := range versions {
				ids = append(ids, version.Program.Id.String())
			}
			return ids, err
		})
		closing.settings.Privacy.UnshownKindReasons[task] = "a program's page shows its description and each agent's model, and the instructions stand in its signed definition"
		for kind, text := range map[string]string{"a program's name": name, "a program's description": userGplanProgramAbout, task: userGplanProgramTask} {
			closing.Plant(closing.currentCapture(), kind, text)
		}
		closing.finish(ctx, t)
	})
	stock.Complete()
}

// Gives each device a signed policy that carries the plan's text, as its own fetch from the policy's hosts does. The phone
// takes an approval that accepts a text only where its own policy holds that text.
func installUserGplanPolicy(ctx context.Context, t testing.TB, policy *imp23Policy, notice *sidecar.ComputePolicyDisclosure, cores ...*sidecar.Sidecar) {
	t.Helper()
	next := policy.fake.NewPolicy(2)
	next.Disclosures = append(next.Disclosures, notice)
	signed, err := policy.fake.Sign(next, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	policy.publish(signed)
	for _, core := range cores {
		device := policy.device()
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatal(err)
		}
	}
}

// Schedules program at the terminal, approves it on the phone and waits for its one run, which has no machine on the plan.
func runUserGplanSchedule(ctx context.Context, t testing.TB, world *programWorld, program *sidecar.Program, notice *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	requireCard := func(device, shown string, more ...string) {
		t.Helper()
		says := append(more, sidecar.ProgramPlanScheduleWarning, "model "+userGplanProgramModel,
			fmt.Sprintf("acknowledging disclosure %s version %d", sidecar.GooglePlanSession, notice.Version))
		for _, words := range says {
			if !strings.Contains(shown, words) {
				t.Errorf("the card on the %s does not say %q:\n%s", device, words, shown)
			}
		}
		sayUserReview(device, "the schedule's card", shown, says...)
	}
	due := world.calendar.Now().UTC().Add(150 * time.Second).Truncate(time.Minute)
	window, cancel := context.WithTimeout(ctx, programWorldStepLimit)
	defer cancel()
	transcript, err := world.terminal.terminal.planConverse(t, window, []userPlanStep{
		{prompt: "Submit this schedule for approval on your devices?", answer: "y", act: func(shown string) { requireCard(irevDesktop, shown) }},
		{prompt: " on your devices.\n", act: func(shown string) {
			filed := tmpl18Filed.FindStringSubmatch(shown)
			if filed == nil {
				t.Fatalf("the terminal filed no approval:\n%s", shown)
			}
			approvalId, err := sidecar.ParseId(filed[1])
			if err != nil {
				t.Fatal(err)
			}
			requireCard(irevPhone, world.decide(ctx, t, approvalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove).Text,
				notice.English().Summary)
		}},
	}, "program", "schedule", program.Id.String(), "once "+due.Format("2006-01-02 15:04"), "--zone=UTC", "--run-nano-usd=1000000", "--month-nano-usd=10000000")
	if err != nil || !strings.Contains(transcript, "Scheduled program "+program.Id.String()) {
		t.Fatalf("ur program schedule: %v\n%s", err, transcript)
	}
	if !world.calendar.Now().Before(due) {
		t.Fatal("the schedule was filed after its due time")
	}
	page := func() *sidecar.ProgramPage {
		t.Helper()
		shown := world.terminal.run(t, ctx, "program", "show", program.Id.String(), "--json")
		sayUserReview(irevDesktop, irevProgram, shown, program.Name, program.Description)
		return userReviewJson[sidecar.ProgramPage](t, shown, nil)
	}
	filed := page()
	if filed.Schedule == nil || filed.Schedule.ScheduleId == nil {
		t.Fatalf("ur program show has no schedule: %+v", filed)
	}
	// nothing to look for before the run is due, and each look reads the vault
	select {
	case <-world.calendar.After(due.Sub(world.calendar.Now())):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	world.outcome(ctx, t, *filed.Schedule.ScheduleId, sidecar.ProgramScheduleStoppedPlanEnded)
	if shown := page(); shown.Schedule == nil || shown.Schedule.LastOutcome != sidecar.ProgramScheduleStoppedPlanEnded {
		t.Fatalf("ur program show has another end: %+v", shown.Schedule)
	}
	// she reads the reason in the morning, when no notice of the night's run is left
	const stopped = "last run stopped, your plan's login or model was unavailable"
	listed := world.terminal.run(t, ctx, "program", "ls", "--scheduled")
	if !strings.Contains(listed, program.Name) || !strings.Contains(listed, stopped) {
		t.Fatalf("the list does not tell Dana why the night's run stopped:\n%s", listed)
	}
	sayUserReview(irevDesktop, "ur program ls", listed, program.Name, stopped)
	if calls := world.model.Calls(); len(calls) != 0 {
		t.Fatalf("%d calls went to another model in the plan's place", len(calls))
	}
}

// GPLAN-9 as far as this build goes. Dana reads what a Google AI plan risks whole before anything connects, in her own
// language, and accepts it on her phone for all her devices. A script cannot accept it. A changed text asks again once
// its grace is over.
func TestE2eUserGplan9Disclosure(t *testing.T) {
	stock := newUserVariantRun(t, "GPLAN-9", "default")
	closing := closeUserGplan(t, "GPLAN-9", "an acknowledgment is signed by its push to Dana's vault, whose writer the case reads after each")
	closing.leaveOut("an acknowledgment is one key of Dana's vault, which the case reads after each", sidecartest.CaseCheckOnce)
	requireUserSdkFixture(t)
	first, second := readSafetySettingsDisclosureFixture(t), readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		runUserGplan9(ctx, t, world, closing, executable, first, second, stock)
	})
	stock.Complete()
}

// The plan's own entry among a policy's disclosures.
func userGplanNotice(t testing.TB, disclosures []*sidecar.ComputePolicyDisclosure) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	index := slices.IndexFunc(disclosures, func(entry *sidecar.ComputePolicyDisclosure) bool { return entry.Id == sidecar.GooglePlanSession })
	if index < 0 {
		t.Fatalf("the authored disclosures hold no %s", sidecar.GooglePlanSession)
	}
	return disclosures[index]
}

// The reachable part of GPLAN-9. first and second are the authored disclosures, each a copy of its own.
func runUserGplan9(ctx context.Context, t testing.TB, world *directComputeWorld, closing *caseClose, executable string, first, second []*sidecar.ComputePolicyDisclosure, stock *userVariantRun) {
	t.Helper()
	const (
		prompt = `type "I understand" to acknowledge it, or anything else for Not now: `
		added  = "Google keeps each task for a day after it ends."
	)
	network, vault := addSafetyDisclosurePair(ctx, t, world, "dana-google-notice")
	laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
	policyClock := &directFixtureClock{}
	laptopPolicy, _ := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, policyClock)
	phonePolicy, _ := installUserModelRunnerPolicy(t, ctx, world, phone, world.apiClient(), nil, policyClock)
	publish := func(version uint64, disclosures []*sidecar.ComputePolicyDisclosure) {
		t.Helper()
		policy := world.fakePolicy.NewPolicy(version)
		policy.Disclosures = disclosures
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, phonePolicy)
	}

	german := &sidecar.ComputePolicyDisclosureText{
		Locale:  "de",
		Summary: "Erledigt Aufgaben mit deinem eigenen Google-Abo. Google liest alles in diesen Aufgaben.",
		Exposed: []string{"Jede Aufgabe geht im Klartext an Google, unter deinem Konto."},
		Private: []string{"Nur deine eigenen Geräte können eine Aufgabe schicken."},
	}
	notice := userGplanNotice(t, first)
	english := notice.English()
	notice.Locales = append(notice.Locales, german)
	publish(2, first)

	laptopApp := net6SdkApp(t, ctx, laptop, sidecar.DaemonComputeDisclosureMethods(nil))
	phoneApp := net6SdkApp(t, ctx, phone, sidecar.DaemonComputeDisclosureMethods(nil))
	hearCaseApp(t, laptopApp)
	hearCaseApp(t, phoneApp)
	phoneApp.SetDisclosureLocale("de-DE")
	// What one app shows, which is the signed text word for word, and whether the text is accepted.
	requireView := func(app *sdk.Sidecar, text *sidecar.ComputePolicyDisclosureText, version, acknowledged uint32, covered bool) *sidecar.ComputeDisclosureView {
		t.Helper()
		view := safetyRouteView(t, app, sidecar.GooglePlanSession)
		if view.Locale != text.Locale || view.Summary != text.Summary || !slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) {
			t.Fatalf("the app's text is not the signed %s one: %+v", text.Locale, view)
		}
		if view.Version != version || view.Acknowledged != acknowledged || view.Covered != covered || !view.Asks ||
			view.Label != sidecar.ComputeLabelNone || view.Scope != sidecar.ComputeDisclosureScopePerson || view.Network != nil {
			t.Fatalf("the app's notice, want version %d with %d accepted and covered %t: %+v", version, acknowledged, covered, view)
		}
		device := irevDesktop
		if app == phoneApp {
			device = irevPhone
		}
		sayUserReview(device, fmt.Sprintf("the text of version %d", version), view.TerminalText(), text.Summary)
		return view
	}
	// What connecting and each run check first, on both devices.
	requireAsked := func(version uint32) {
		t.Helper()
		for _, core := range []*sidecar.Sidecar{laptop, phone} {
			check, err := core.PlanDisclosureCheck()
			if err != nil {
				t.Fatal(err)
			}
			err = check.RequireConnect(ctx, sidecar.PlanIdGoogle, "en")
			required, asked := errors.AsType[*sidecar.DisclosureRequiredError](err)
			if !asked || required.Id != sidecar.GooglePlanSession || required.Version != version ||
				!strings.HasPrefix(required.Error(), sidecar.ComputeDisclosureCodeRequired+": "+sidecar.GooglePlanSession) ||
				!strings.Contains(required.Error(), "ur disclosures ack "+sidecar.GooglePlanSession) {
				t.Fatalf("the plan is not held for version %d of its text: %v", version, err)
			}
		}
	}
	requireHolds := func(when string) {
		t.Helper()
		for _, core := range []*sidecar.Sidecar{laptop, phone} {
			check, err := core.PlanDisclosureCheck()
			if err == nil {
				err = check.RequireConnect(ctx, sidecar.PlanIdGoogle, "en")
			}
			if err != nil {
				t.Fatalf("the accepted text does not hold %s: %v", when, err)
			}
		}
	}

	// Which version Dana's own vault says was accepted, and whose act it was. No service may hold what the file says.
	const settingsFile = "Dana's settings file"
	closing.settings.Privacy.UnshownKindReasons[settingsFile] = "a device shows what the file says, never its bytes"
	requireKept := func(version uint32, writer *sidecar.Sidecar) {
		t.Helper()
		config, err := laptop.MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		read, err := config.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var kept uint32
		if raw, held := read.Key("compute", "disclosures", sidecar.GooglePlanSession); !held || json.Unmarshal(raw, &kept) != nil || kept != version ||
			read.VaultId != vault || read.WriterSidecarId != writer.Identity().SidecarId {
			t.Fatalf("Dana's vault does not hold the acknowledgment of version %d by its device: %+v", version, read)
		}
		closing.Plant(closing.currentCapture(), settingsFile, string(read.Bytes()))
	}

	// Connecting at the terminal shows the whole text before it asks anything about a machine. Not now ends it there.
	whole := strings.TrimSpace(requireView(laptopApp, english, 1, 0, false).TerminalText())
	requireView(phoneApp, german, 1, 0, false)
	requireAsked(1)
	terminal := newUserModelPolicyCli(t, ctx, executable, laptop, userPlanMethods(ctx)...)
	installed := installUserGplanAntigravity(t, terminal)
	transcript, err := terminal.planConverse(t, ctx, []userPlanStep{{prompt: prompt, answer: sidecar.HarnessUiDisclosureDecline, act: func(shown string) {
		if !strings.Contains(shown, whole) {
			t.Errorf("the terminal asked before it showed the whole text:\n%s", shown)
		}
	}}}, "plan", "connect", sidecar.PlanIdGoogle)
	if err == nil || !strings.Contains(transcript, "not acknowledged: nothing was recorded") || strings.Contains(transcript, userGplanQuestion) {
		t.Fatalf("Not now did not end the connection: %v\n%s", err, transcript)
	}
	sayUserReview(irevDesktop, "connecting, then Not now", transcript, "not acknowledged: nothing was recorded")

	// A caller with no person at a terminal can neither connect nor accept.
	for _, args := range [][]string{{"plan", "connect", sidecar.PlanIdGoogle}, {"disclosures", "ack", sidecar.GooglePlanSession}} {
		if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, args...)); err == nil {
			t.Fatalf("ur %v went ahead with no terminal: %s", args, output)
		}
	}
	requireView(laptopApp, english, 1, 0, false)
	requireView(phoneApp, german, 1, 0, false)
	requireAsked(1)

	// Accepted on the phone, it holds on the laptop too, kept in Dana's own vault as the phone's act. A chaos run loses
	// evs's answer to the push that signs this acknowledgment, or the laptop's below.
	accepted := stock.Disturb(t, world.World, 0, 2, userLostPush(1, vault))
	if err := phoneApp.AckDisclosure(sidecar.GooglePlanSession); err != nil {
		t.Fatalf("accept the text on the phone: %v", err)
	}
	requireView(phoneApp, german, 1, 1, true)
	awaitUserHelp(t, ctx, "read the phone's acknowledgment on the laptop", func() bool {
		return safetyRouteView(t, laptopApp, sidecar.GooglePlanSession).Covered
	})
	requireView(laptopApp, english, 1, 1, true)
	requireHolds("once accepted")
	requireKept(1, phone)
	accepted()

	// A fact changes. The old acknowledgment holds through the day of grace, then the plan asks again.
	changed := userGplanNotice(t, second)
	changed.Version, changed.GraceDays, changed.SinceMs = 2, 1, policyClock.Now().UnixMilli()
	changedEnglish := changed.English()
	changedEnglish.Exposed = append(changedEnglish.Exposed, added)
	changed.Locales = append(changed.Locales, german)
	publish(3, second)
	requireView(laptopApp, changedEnglish, 2, 1, true)
	requireView(phoneApp, german, 2, 1, true)
	requireHolds("through its grace")
	policyClock.Advance(24 * time.Hour)
	requireView(laptopApp, changedEnglish, 2, 1, false)
	requireView(phoneApp, german, 2, 1, false)
	requireAsked(2)
	accepted = stock.Disturb(t, world.World, 1, 2, userLostPush(1, vault))
	transcript, err = terminal.planConverse(t, ctx, []userPlanStep{{prompt: prompt, answer: sidecar.HarnessDisclosureAcknowledgment, act: func(shown string) {
		if !strings.Contains(shown, added) {
			t.Errorf("the terminal asked again without the changed fact:\n%s", shown)
		}
	}}}, "disclosures", "ack", sidecar.GooglePlanSession)
	if err != nil {
		t.Fatalf("accept the changed text at the terminal: %v\n%s", err, transcript)
	}
	awaitUserHelp(t, ctx, "read the laptop's acknowledgment on the phone", func() bool {
		return safetyRouteView(t, phoneApp, sidecar.GooglePlanSession).Covered
	})
	requireView(laptopApp, changedEnglish, 2, 2, true)
	requireView(phoneApp, german, 2, 2, true)
	requireHolds("once accepted again")
	requireKept(2, laptop)
	accepted()

	// With the text accepted, connecting ends at the release gate: the terminal and the phone say so, and neither lists a
	// plan. Once the owner opens the gate, this case goes on from here.
	transcript, err = terminal.planConverse(t, ctx, []userPlanStep{
		{prompt: prompt, answer: sidecar.HarnessDisclosureAcknowledgment},
		{prompt: userGplanQuestion, answer: "y"},
	}, "plan", "connect", sidecar.PlanIdGoogle)
	if err == nil || !strings.Contains(transcript, sidecar.ErrPlanSigninDark.Error()) {
		t.Fatalf("the terminal connected a plan this build holds back: %v\n%s", err, transcript)
	}
	sayUserReview(irevDesktop, "connecting once the text is accepted", transcript, sidecar.ErrPlanSigninDark.Error())
	phonePlans := net6SdkApp(t, ctx, phone, userPlanMethods(ctx))
	hearCaseApp(t, phonePlans)
	if err := phonePlans.Plans().Connect(sidecar.PlanIdGoogle, laptop.Identity().SidecarId.String()); err == nil || !strings.Contains(err.Error(), sidecar.ErrPlanSigninDark.Error()) {
		t.Fatalf("the phone connected a plan this build holds back: %v", err)
	}
	if listed, shown := terminal.planList(t, ctx), userPlanViews(t, phonePlans); len(listed) != 0 || len(shown) != 0 {
		t.Fatalf("a plan is listed that never connected: %s, %s", userPlanText(listed), userPlanText(shown))
	}
	installed.checkUntouched(t)
	requireUserDirectCalls(t, world, 0)
	closing.finish(ctx, t)
}
