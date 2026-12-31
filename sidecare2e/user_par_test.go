//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR: a run that keeps working. What waits holds only itself, and the person sees each wait, its decision and its
// result once.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/harnesswaits"
)

// The shared close of a test of PAR-1 to PAR-5 at the desk (INTEGRATION.md 10.3), made before anything else of it. record
// and screen say where the test reads those two itself.
func newUserParCaseClose(t *testing.T, name, record, screen string) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, name, "default", &userParDeskReads{
		Once:   "the model's script holds each turn to one request, a turn left over fails the desk (withUserParDesk), and the case reads each file by its version",
		Money:  "the models run on the person's own machines and the world has no broker, so nothing can be charged",
		Record: record,
		Screen: screen,
	})
}

// Where a test of PAR-1 to PAR-5 reads the signed record.
const userParRunOpened = "another device of the person's opens the signed run and rebuilds each call of it (userParMachine.record)"

// Cleo's agent parks what needs her, goes on with the rest, and hears of each decision once.
func TestE2eUserPar1(t *testing.T) {
	const model = "parking"
	closing := newUserParCaseClose(t, "PAR-1", userParRunOpened,
		"each step reads what waits on Cleo on her phone and what came of it in the app")
	args := &userParDeskArgs{Close: closing, Who: "cleo", Roomy: true, Team: true, Calendar: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-1", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		site := &userParSite{ctx: ctx, desk: desk, pathTexts: map[string]string{
			"docs/setup.md": desk.canary("Setup: install the tools") + "\n",
			"docs/faq.md":   desk.canary("FAQ: ask Ben") + "\n",
			"AGENTS.md":     desk.canary("Keep the pages short") + "\n",
			".mcp.json":     `{"mcpServers":{}}` + "\n",
		}}
		site.repoId = desk.team.repo(ctx, t, desk, site.pathTexts)
		site.versions = desk.versions(ctx, t, site.repoId, "docs/setup.md", "docs/faq.md", "AGENTS.md", ".mcp.json")
		site.userParAgent = desk.laptop.open(ctx, t, "cleo-site", userParDeskModelName(model))
		site.testApproved(t)
		site.testDenied(t)
		site.testChanged(t)
		desk.outage(ctx, t, site.repoId, "docs/setup.md")
		site.checkRecord(t)
		site.testExpired(t)
	})
}

// Dana's agent asks her and goes on with what her answer won't change, and she answers from either of her devices.
func TestE2eUserPar2(t *testing.T) {
	const strong, patient, weak = "asking", "asking-patient", "asking-weak"
	closing := newUserParCaseClose(t, "PAR-2", userParRunOpened,
		"each step reads the question, its answer and what the agent decided on the phone, in the app and in the terminal")
	// the setting the bench would give a model that needs its answer in the call
	waits := userParDeskModel(patient, sidecar.HarnessStrengthStrong)
	waits.HarnessSettings = &sidecar.HarnessModelSettings{AskAndContinue: sidecar.HarnessSwitchOff, MeasuredOn: "2026-12-14"}
	args := &userParDeskArgs{Close: closing, Who: "dana", Roomy: true, Calendar: true, Models: []*sidecar.InferManifestModel{
		userParDeskModel(strong, sidecar.HarnessStrengthStrong), waits, userParDeskModel(weak, sidecar.HarnessStrengthWeak),
	}}
	withUserParDesk(t, "PAR-2", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		pathTexts := map[string]string{"CHANGELOG.md": desk.canary("2.4, 2.3 and 2.2 are out") + "\n\nSee [the changelog](CHANGELOG.md).\n"}
		for _, name := range []string{"2.2", "2.3", "2.4"} {
			pathTexts["notes/"+name+".md"] = desk.canary("Release "+name+" of the orchard") + "\n\nFixes. See [Install](old/install.md) and [the changelog](../CHANGELOG.md).\n"
		}
		phone := desk.openPhone(ctx, t)
		defer phone.close(t)
		notes := &userParNotes{userParAgent: desk.laptop.open(ctx, t, "dana-notes", userParDeskModelName(strong)), ctx: ctx, desk: desk, phone: phone,
			repoId: desk.laptop.source(ctx, t, pathTexts), pathTexts: pathTexts, idCalls: map[string]*sidecar.HarnessQuestionRequest{}}
		desk.laptop.clone(ctx, t, notes.repoId, notes.workspace)
		notes.phoneFeed = newUserParFeed(ctx, desk.settings, notes.id)
		defer phone.view.AddListener(notes.phoneFeed).Close()
		phone.follow(t)
		notes.console = desk.laptop.console(ctx, t, notes.userParAgent)
		notes.testWorkingOn(t)
		desk.outage(ctx, t, notes.repoId, "CHANGELOG.md")
		notes.testBothDevices(t)
		notes.console.close(t)
		notes.checkKept(t)
		testUserParAskAndWait(ctx, t, desk, phone, userParDeskModelName(patient))
		testUserParWeakAsks(ctx, t, desk, phone, userParDeskModelName(weak))
		phone.leave()
		testUserParUnattended(ctx, t, desk, userParDeskModelName(strong))
	})
}

// Dana's program gives a question 45 minutes, and then the recommended choice stands.
func TestE2eUserPar2Timeout(t *testing.T) {
	const model = "asking"
	closing := newUserParCaseClose(t, "PAR-2", userParRunOpened,
		"the case reads the question and the choice that stood for it in the app")
	args := &userParDeskArgs{Close: closing, Who: "dana", Roomy: true, Calendar: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-2", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserParQuestionTimeout(ctx, t, desk, userParDeskModelName(model))
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"notes.md": "2.4 is out\n"}), "notes.md")
	})
}

// Dana's agent runs a response's calls at once, but for the calls that touch the same thing.
func TestE2eUserPar3(t *testing.T) {
	const model = "keys"
	closing := newUserParCaseClose(t, "PAR-3", userParRunOpened,
		"the case reads the order the app shows each call begin and end in")
	container := newUserParContainer(t)
	args := &userParDeskArgs{Close: closing, Who: "dana", Roomy: true, Build: container, Models: []*sidecar.InferManifestModel{
		userParDeskModel(model, sidecar.HarnessStrengthStrong),
	}, Device: func(settings *sidecar.SidecarSettings) {
		// the release's switch for the support skill, whose tool names no keys
		settings.Support.ServiceEnabled = true
	}}
	withUserParDesk(t, "PAR-3", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserParKeysStore(ctx, t, desk, userParDeskModelName(model))
		testUserParKeysEnclave(ctx, t, desk, userParDeskModelName(model))
	})
}

// Sam's agent reads before its answer ends, in the harness each strength of model gets.
func TestE2eUserPar4(t *testing.T) {
	closing := newUserParCaseClose(t, "PAR-4", userParRunOpened,
		"the case reads the order the app shows each read, write and answer in")
	strengthNames := map[sidecar.HarnessStrength]string{
		sidecar.HarnessStrengthStrong: "notes-strong",
		sidecar.HarnessStrengthWeak:   "notes-weak",
	}
	args := &userParDeskArgs{Close: closing, Who: "sam", Roomy: true, Models: []*sidecar.InferManifestModel{
		userParDeskModel(strengthNames[sidecar.HarnessStrengthStrong], sidecar.HarnessStrengthStrong),
		userParDeskModel(strengthNames[sidecar.HarnessStrengthWeak], sidecar.HarnessStrengthWeak),
	}}
	closing.settings.Privacy.UnshownKindReasons["the seeds as first listed"] = "each agent writes over that file before it or anyone else reads it"
	withUserParDesk(t, "PAR-4", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		pathTexts := map[string]string{
			"a.md": desk.canary("Monday, the old plan for the garden") + "\n",
			"c.md": desk.canary("the seeds as first listed") + "\n",
			"d.md": desk.canary("tools to borrow") + "\n",
		}
		for index := 1; index <= 5; index++ {
			pathTexts[fmt.Sprintf("list-%d.md", index)] = desk.canary(fmt.Sprintf("list %d of the garden", index)) + "\n"
		}
		for _, strength := range []sidecar.HarnessStrength{sidecar.HarnessStrengthStrong, sidecar.HarnessStrengthWeak} {
			// each agent starts from the notes as Sam wrote them
			repoId := desk.laptop.source(ctx, t, pathTexts)
			testUserParEarlyReads(ctx, t, desk, repoId, pathTexts, strength, userParDeskModelName(strengthNames[strength]))
			desk.outage(ctx, t, repoId, "a.md")
		}
	})
}

// Dana's agent in build1 goes on while its slow commands run, and hears of each when it ends.
func TestE2eUserPar5(t *testing.T) {
	const model = "jobs"
	closing := newUserParCaseClose(t, "PAR-5", userParRunOpened,
		"each step reads the jobs, their output and their ends in the app")
	container := newUserParContainer(t)
	args := &userParDeskArgs{Close: closing, Who: "dana", Roomy: true, Build: container,
		Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) {
			settings.Harness.JobForegroundLimit = userParForegroundLimit
			settings.Harness.JobConcurrentCount = 8
		}}
	withUserParDesk(t, "PAR-5", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		readme := desk.canary("build1 checks the parser") + "\n"
		repoId := desk.build.source(ctx, t, map[string]string{
			"README.md": readme, "go.mod": "module example.com/build1\n\ngo 1.27\n", "main.go": "package main\n\nfunc main() {}\n",
			".gitignore": "*.log\n*.txt\n",
		})
		desk.build.clone(ctx, t, repoId, container.root)
		agent := desk.build.open(ctx, t, "dana-builder", userParDeskModelName(model))
		builder := &userParBuilder{userParAgent: agent, ctx: ctx, desk: desk, repoId: repoId, jobCallIds: map[string]bool{}}
		builder.testSlowTests(t)
		builder.testStopped(t)
		builder.testNine(t)
		builder.testEndedTurn(t)
		builder.testHardStop(t)
		builder.testWaits(t)
		builder.testBehind(t)
		desk.outage(ctx, t, repoId, "README.md")
		runId := agent.Run().Id()
		if !agent.Run().Tainted() {
			t.Fatal("the commands' output did not taint the run")
		}
		builder.checkMeter(t)
		agent.finish(t)
		builder.checkRecord(t, desk.build.record(ctx, t, runId, builder.model))
	})
}

// PAR-15, steps 1 to 4. Web search, Google and an enclave are out of reach. Only the calls that need them fail, each naming
// what is missing, and the run goes on to its end.
func TestE2eUserPar15(t *testing.T) {
	runParDeskCase(t, "PAR-15", runPar15Attended)
}

// PAR-15, step 5. A disclosure changed with no one there to give it, and the scheduled run goes on without what needs it.
func TestE2eUserPar15Scheduled(t *testing.T) {
	runParDeskCase(t, "PAR-15", runPar15Scheduled)
}

// PAR-15's remote Harness, whose link drops mid-run and comes back.
func TestE2eUserPar15Remote(t *testing.T) {
	runParDeskCase(t, "PAR-15", runPar15Remote)
}

// PAR-16. The bench times each model's work and waits on real runs, turns off for each what hurts it, and Dana's next run
// takes the settings from the signed policy.
func TestE2eUserPar16(t *testing.T) {
	runParDeskCase(t, "PAR-16", func(t *testing.T, stock *parDeskStock) {
		measured := measurePar16Models(t)
		runPar16Ship(t, stock, measured, measurePar16Second(t, measured[par16Single].report.Provenance.ModelVersion))
	})
}

// PAR-17. The mentor works beside the agent and only the delivery consult holds it; the checks of the finished work start
// at once.
func TestE2eUserPar17(t *testing.T) {
	runParDeskCase(t, "PAR-17", runPar17Notes)
}

// PAR-17 at a price: each consult is on the meter's mentor line.
func TestE2eUserPar17Charges(t *testing.T) {
	runParDeskCase(t, "PAR-17", runPar17Charges)
}

// A call of one of the evs tools on a repo.
func userParEvsCall(id, tool string, repoId sidecar.Id, path string, more string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: fmt.Sprintf(`{"repo":%q,"path":%q%s}`, repoId.String(), path, more)}
}

// Reads a file of a repo.
func userParEvsRead(id string, repoId sidecar.Id, path string) *computetest.ScriptedToolCall {
	return userParEvsCall(id, sidecar.HarnessToolEvsRead, repoId, path, "")
}

// Writes text over the version of a repo's file the agent read.
func userParEvsWrite(id string, repoId sidecar.Id, path, text string, base uint64) *computetest.ScriptedToolCall {
	return userParEvsCall(id, sidecar.HarnessToolEvsWrite, repoId, path, fmt.Sprintf(`,"content":%q,"base_version":%d`, text, base))
}

// Lists a directory of a repo.
func userParEvsList(id string, repoId sidecar.Id, path string) *computetest.ScriptedToolCall {
	return userParEvsCall(id, sidecar.HarnessToolEvsList, repoId, path, "")
}

// A call of bash, with the members of more beside the command.
func userParBash(id, command, more string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: "bash", Arguments: fmt.Sprintf(`{"command":%q%s}`, command, more)}
}

// PAR-6: Dana's release agent launches children and goes on; their answers, questions and notes each reach the one
// they are for, and a launch past the run's backstop waits for a free place.
func TestE2eUserPar6(t *testing.T) {
	run := parStockRunFor(t, "PAR-6", 2)
	closing := newParCaseClose(t, "PAR-6", parFreeModels)
	settings := parClosingSettings(closing)
	// forty children beside four other runs, which a busy host takes over seven minutes for, inside 10.3's ten
	settings.Timeout = 9*time.Minute + 30*time.Second
	clock := newParClock()
	harnessClock := parHarnessClock(clock)
	settings.Laptop = func(core *sidecar.SidecarSettings) {
		harnessClock(core)
		// a desktop has 200 of one run's agents at work (§53.7): the laptop is set to the 32 that other devices have
		core.Harness.AgentDesktopConcurrentCount = parBackstopCount
	}
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		parChildrenAnswer(ctx, t, stack, run)
		parBackstop(ctx, t, stack, run)
		parChildrenDepth(ctx, t, stack)
		parChildrenTrust(ctx, t, stack)
		// the ten minutes come last: past them the Harness's clock runs ahead of the laptop's
		parWaitSets(ctx, t, stack, clock)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		stack.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-6 on remote models: children launched together spread over their model's machines and the alternate Dana named.
func TestE2eUserPar6Spread(t *testing.T) {
	run := parStockRunFor(t, "PAR-6", 1)
	closing := newParCaseClose(t, "PAR-6", parOwnLedger)
	withParInstances(t, closing, 5*time.Minute, func(t testing.TB, ctx context.Context, instances *parInstances) {
		parChildrenSpread(ctx, t, instances, run)
		instances.checkServices(t)
		instances.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-7: Dana's release lead has writers work beside each other on branches of their own, and merges what they did
// with every merge checked.
func TestE2eUserPar7(t *testing.T) {
	schedule := parStockRunFor(t, "PAR-7", 2)
	closing := newParCaseClose(t, "PAR-7", parFreeModels)
	settings := parClosingSettings(closing)
	settings.Timeout = 8 * time.Minute
	settings.Laptop = func(core *sidecar.SidecarSettings) {
		core.Harness.WorkspaceDesktopByteCount = parWorkspaceByteCount
	}
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		repo := openParRepo(ctx, t, stack, "app", parAppFiles())
		parWritersMerge(ctx, t, stack, repo, schedule)
		parWritersBreak(ctx, t, stack, repo)
		parWritersConflict(ctx, t, stack, repo)
		parWritersTaint(ctx, t, stack, repo)
		parWritersShare(ctx, t, stack, repo)
		parWritersSparse(ctx, t, stack)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		stack.finishCase(ctx, t, closing, nil)
		if schedule != nil {
			schedule.completed = true
		}
	})
}

// PAR-8: a release's plan runs as a graph once Dana chooses Go, and its program keeps the graph for the next run.
func TestE2eUserPar8(t *testing.T) {
	run := parStockRunFor(t, "PAR-8", 2)
	closing := newParCaseClose(t, "PAR-8", parFreeModels)
	settings := parClosingSettings(closing)
	settings.Timeout = 6 * time.Minute
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		parPlanRuns(ctx, t, stack, run)
		parPlanWide(ctx, t, stack)
		parPlanChain(ctx, t, stack)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		stack.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-9: a refused call moves only to the provider Dana named, and a slow one in a run she attends is sent there once
// more; the figures it waits by, the charges and the record are each provider's own.
func TestE2eUserPar9(t *testing.T) {
	run := parStockRunFor(t, "PAR-9", 2)
	closing := newParCaseClose(t, "PAR-9", parOwnLedger)
	withParSellers(t, closing, 9*time.Minute, func(t testing.TB, ctx context.Context, sellers *parSellers) {
		parSellerNames(ctx, t, sellers)
		agent := sellers.open(t, "observatory", `,"tools":["read"]`)
		// the broker's answer to a call's charge is lost: the laptop asks again, and the call is charged once
		run.disturb(t, sellers.parStack, userLostBrokerAnswer(1, "/v1/infer/settle"), func() { parSellerMoves(ctx, t, sellers, agent) })
		parSellerRemoved(ctx, t, sellers, agent)
		parSellerHedges(ctx, t, sellers, agent)
		archive := sellers.open(t, "archive", "")
		// the broker refuses to let the long call go, and lets it at the next asking: it is made, and waited for, as any other
		run.disturb(t, sellers.parStack, userRefusedAuthorization(), func() { parSellerLongPrompt(ctx, t, sellers, archive) })
		unhedged := sellers.open(t, "readings", `,"tools":["read"],"hedge":"off"`)
		parSellerAlone(ctx, t, sellers, unhedged)
		parSellerMeasured(ctx, t, sellers, agent, unhedged)
		parSellerLedger(ctx, t, sellers)
		parSellerRecord(ctx, t, sellers, agent, []string{parSaygmModel, parEngyModel, parSaygmModel, parEngyModel, parSaygmModel, parSaygmModel, parSaygmModel})
		sellers.checkServices(t)
		const cut = "the other provider's answer came first, and this one was cut before its first token"
		sellers.finishCase(ctx, t, closing, map[string]string{"PAR-9 late answer": cut, "PAR-9 unread copy": cut, "PAR-9 measured late answer": cut})
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-9 on a model with several machines: a refused call moves to another of them before any alternate.
func TestE2eUserPar9Instance(t *testing.T) {
	run := parStockRunFor(t, "PAR-9", 1)
	closing := newParCaseClose(t, "PAR-9", parOwnLedger)
	withParInstances(t, closing, 5*time.Minute, func(t testing.TB, ctx context.Context, instances *parInstances) {
		parInstanceFirst(ctx, t, instances, run)
		instances.checkServices(t)
		instances.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-9 on a subscription, whose models have one provider and take no alternate.
func TestE2eUserPar9Plan(t *testing.T) {
	qualification := readUserPlanQualification(t, "PAR-9", 2, "default")
	closing := newParCaseClose(t, "PAR-9", parPlanLedger)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	withParSubscriptions(t, closing, func(ctx context.Context, plans *userPlanWorld) {
		parPlanAlone(ctx, plans, executable, qualification, closing)
	})
}

// PAR-10: a long task's summary is ready before its context needs it, on Sam's phone and in a weak harness.
func TestE2eUserPar10(t *testing.T) {
	run := parStockRunFor(t, "PAR-10", 2)
	closing := newParCaseClose(t, "PAR-10", parFreeModels)
	settings := parClosingSettings(closing)
	settings.Timeout = 8 * time.Minute
	settings.Models = parWindowModels()
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		if err := stack.phone.app.Core().SetInferLocalEngine(stack.engine); err != nil {
			t.Fatal(err)
		}
		parent := t.TempDir()
		view, err := stack.phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, parent))
		if err != nil {
			t.Fatal(err)
		}
		events := watchParEvents(t, view)
		long := func(name string, body func(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, directory string)) {
			task := parPhoneTask(t, stack, view, events, name)
			task.schedule = run
			body(ctx, t, stack, task, userAgentWorkspace(t, stack.phone.app.Core(), task.agent.Id()))
			if err := view.Close(task.agent.Id().String()); err != nil {
				t.Fatal(err)
			}
			checkUserBotFileWorkspace(t, userWorkspaceParent(t, stack.phone.app.Core()), false)
		}
		long("ahead", parSummaryAhead)
		long("held", parSummaryHeld)
		long("clear", parClearsAlone)
		parLeanTrims(ctx, t, stack)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		stack.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-11: A slow store never stalls a turn. Dana's laptop loses the store in the
// middle of a long task and works through twenty more turns; killed with its
// entries unsent and started again, it still delivers each of them once and in
// order, and her phone never sees a hole. A store that takes ten seconds over
// each answer holds up none of the second task's turns either.
func TestE2eUserPar11(t *testing.T) {
	requireUserSdkFixture(t)
	if os.Getenv(userPar11LaptopEnv) == strconv.Itoa(os.Getppid()) {
		runUserPar11Laptop(t)
		return
	}
	closing := openParWaitCase(t, "PAR-11", []string{"hosted", "store"}, parWaitOnceEntries, parFreeModels, parWaitSignedHistory,
		userPar11BeforeCut, userPar11AfterRestart, userPar11BeforeSlow)
	if closing.qualification.variant == "store" {
		runUserPar11Home(t, closing)
		return
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		privacy := sidecartest.NewPrivacyCapture()
		userFindCaptureEvs(t, world, privacy)
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-par-11", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("give Dana's network its hosted store: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		vaultKey, err := network.Owner().Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil || vaultKey == nil {
			t.Fatalf("read the vault's key: %v", err)
		}
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		laptop := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, laptop *userSdkPhone) *sdk.Sidecar {
			laptop.settings.HostClass = sdk.SidecarHostClassDesktop
			return openUserSdkApp(t, laptop)
		}, sdk.SidecarComponentEvs)
		defer laptop.close(t)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		for _, device := range []*userSdkPhone{laptop, phone} {
			userFindAdmitPhone(ctx, t, network.Owner(), device.app)
			core := device.app.Core()
			userBot4AwaitVaultGeneration(ctx, t, core, core.Identity().SidecarId, vaultId, vaultKey)
		}
		rig := newUserPar11Rig(ctx, t, world, laptop, phone, vaultId)
		rig.link = newUserPar11Link(t, world, rig.laptopId, privacy)
		rig.checkPrivate = func(t testing.TB, private []string) { checkUserParPrivacy(t, privacy, private) }
		runUserPar11(ctx, t, rig, closing)
	})
}

// PAR-11's call that does read the store: with the store away it waits on the
// store alone, becomes a job past the foreground limit, and the turn and the
// run's other calls go on without it.
func TestE2eUserPar11StoreRead(t *testing.T) {
	closing := openParWaitCase(t, "PAR-11", []string{"hosted"}, parWaitOnceWaits, parFreeModels, parWaitSignedHistory, userParBeforeRun)
	qualification := closing.qualification
	closing.run(t, "dana-par-11-read", func(t testing.TB, ctx context.Context, stack *userParStack) {
		lead := stack.agent(ctx, t, "par-reader", sidecar.HarnessToolEvsRead, sidecar.HarnessToolJobWait)
		qualification.at(t, stack.world, userParBeforeRun)
		stack.meetStoreAndJob(ctx, t, lead)
		stack.closeAgents()
		for _, record := range stack.waits.all() {
			if record.Cause == sidecar.HarnessWaitStore && (record.Row != "K-28" || record.Holds != sidecar.HarnessWaitHoldsCall || record.CallId == "") {
				t.Errorf("the store held more than the call that reads it: %+v", record)
			}
		}
		stack.waits.check(t)
	})
}

// PAR-12: The person is never blocked. While a run is held by an answer
// streaming, a tool, an approval, a compaction and a job, Sam's terminal echoes
// every key, takes his steer, answers him in another session and stops the held
// run; and his phone goes on beside a run that waits for him.
func TestE2eUserPar12(t *testing.T) {
	closing := openParWaitCase(t, "PAR-12", []string{"default"}, parWaitOnceActs, parFreeModels, parWaitSignedHistory, userPar12BeforeHolds, userPar12BetweenRuns, userPar12BeforePhone)
	qualification := closing.qualification
	closing.run(t, "sam-par-12", func(t testing.TB, ctx context.Context, stack *userParStack) {
		link := newUserPar11Link(t, stack.world, stack.core.Identity().SidecarId, stack.privacy)
		events := newUserPar12Events()
		defer stack.harness.Subscribe(events.take)()
		qualification.at(t, stack.world, userPar12BeforeHolds)
		for i, state := range stack.heldStates(ctx, t, link, events) {
			if i == 2 {
				qualification.at(t, stack.world, userPar12BetweenRuns)
			}
			stack.holdConsole(ctx, t, link, events, state)
			t.Logf("Sam went on while a run was held by: %s", state.name)
		}
		qualification.at(t, stack.world, userPar12BeforePhone)
		if err := stack.phone.app.Core().SetInferLocalEngine(stack.model); err != nil {
			t.Fatal(err)
		}
		stack.actBeside(ctx, t, userBot4PhoneView(t, stack.phone.app), "par12-phone")
		stack.closeAgents()
		stack.waits.check(t)
	}, userPar12Settings)
}

// PAR-12's same acts from the desktop app, over the SDK, while its first run is held.
func TestE2eUserPar12Sdk(t *testing.T) {
	closing := openParWaitCase(t, "PAR-12", []string{"default"}, parWaitOnceActs, parFreeModels, parWaitSignedHistory, userParBeforeRun)
	qualification := closing.qualification
	closing.run(t, "sam-par-12-sdk", func(t testing.TB, ctx context.Context, stack *userParStack) {
		view, err := stack.desk.NewHarness(`{}`)
		if err != nil {
			t.Fatal(err)
		}
		qualification.at(t, stack.world, userParBeforeRun)
		stack.actBeside(ctx, t, view, "par12-desk")
		stack.closeAgents()
		stack.waits.check(t)
	}, userPar12Settings)
}

// PAR-12's busy sessions as far as a run can wait for one: a run its sender
// queues waits its turn, one for a harness that starts no second session queues
// whatever is picked, the default of Settings › Agents is what an unpicked run
// goes by, and a queued run is withdrawn before it starts. The busy turn is
// never handed a run, and the idle session takes each once, in order.
func TestE2eUserPar12BusySession(t *testing.T) {
	closing := openParWaitCase(t, "PAR-12", []string{"default"}, parWaitOnceSessions, parWaitSessionPlan, parWaitSessionRecord, userPar12BeforeSessions)
	qualification := closing.qualification
	withUserPar12Desk(t, "sam-par-12-busy", func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		qualification.at(t, desk.world, userPar12BeforeSessions)
		claude, closeClaude := desk.open(ctx, t, 73, &userPar12Harness{binary: "claude", client: "claude-code", version: "2.1.334", project: "notes"})
		defer closeClaude()
		copilot, closeCopilot := desk.open(ctx, t, 74, userPar12Copilot)
		defer closeCopilot()

		// queued by choice, with nothing to start it in instead, since this harness starts no second session either
		const tidy = "Tidy the notes' index."
		chosen := desk.phone.start(ctx, t, map[string]any{"model": claude.model, "task": tidy, "when_busy": "queue"})
		if card := desk.phone.awaitQueued(ctx, t, claude, chosen, 1, userPar12Waits); card.SwitchTo != "" || card.Project != "notes" {
			t.Fatalf("the queued run's card offers a session that can't start: %+v", card)
		}

		// read-only work for the harness that starts no second session, whatever is picked
		const review = "Review the atlas for dead links."
		auto := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": review, "read_only": true})
		if card := desk.phone.awaitQueued(ctx, t, copilot, auto, 1, userPar12NoStart); card.SwitchTo != "" {
			t.Fatalf("the card offers a switch that could only lose its place: %+v", card)
		}
		const count = "Count the atlas's pages."
		terminal := startUserPar12Command(ctx, t, desk.cli, "--model="+copilot.model, "--when-busy=new", "--read-only", count)
		picked := terminal.run(ctx, t)
		copilot.look(ctx, t)
		if shown := terminal.await(ctx, t, userPar12NoStart); !strings.Contains(shown, "place 2") {
			t.Fatalf("ur run shows no place in the queue:\n%s", shown)
		}
		const outline = "Outline the atlas."
		queued := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": outline, "read_only": true, "when_busy": "queue"})
		desk.phone.awaitQueued(ctx, t, copilot, queued, 3, userPar12Waits)

		// Sam takes the first one back before it starts
		if err := desk.phone.runs.Stop(auto); err != nil {
			t.Fatalf("withdraw a queued run: %v", err)
		}
		if card := desk.phone.await(ctx, t, copilot, auto, "the withdrawn run", userPar12Over); card.Stopped != "withdrawn" || card.Result != "" {
			t.Fatalf("the withdrawn run's card reads %+v", card)
		}

		// the default changes from Auto in Settings › Agents, and the next run goes by it
		preferences := desk.app.HarnessPreferences()
		settings := userBot4Decode[sidecar.HarnessInstructions](t, preferences.Instructions)
		if settings.VaultId != desk.vaultId {
			t.Fatalf("Settings › Agents edits vault %s, want %s", settings.VaultId, desk.vaultId)
		}
		before := settings.Parallel
		if before == nil {
			before = &sidecar.HarnessParallelDefaults{Hedge: sidecar.HarnessHedgeAuto, WhenBusy: sidecar.HarnessWhenBusyAuto}
		}
		if before.WhenBusy != sidecar.HarnessWhenBusyAuto {
			t.Fatalf("the default was %q before Sam changed it", before.WhenBusy)
		}
		after := *before
		after.WhenBusy = sidecar.HarnessWhenBusyQueue
		if err := preferences.SetParallelDefaults(settings.VaultId.String(), string(userProgramJson(t, before)), string(userProgramJson(t, &after)), true); err != nil {
			t.Fatalf("change the default for busy sessions: %v", err)
		}
		const sort = "Sort the atlas's index."
		unpicked := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": sort, "read_only": true})
		desk.phone.awaitQueued(ctx, t, copilot, unpicked, 3, userPar12Waits)

		// nothing reached either turn while it went on; idle, each session takes its runs once, in order
		if runs := append(claude.started(), copilot.started()...); len(runs) != 0 {
			t.Fatalf("a busy session started %v", runs)
		}
		claude.work(ctx, t, chosen, tidy, "The index is tidy.")
		copilot.work(ctx, t, picked, count, "Forty pages.")
		copilot.work(ctx, t, queued, outline, "Three parts.")
		copilot.work(ctx, t, unpicked, sort, "Sorted.")
		terminal.await(ctx, t, "Forty pages.")
		terminal.wait(ctx, t)
		claude.rest(ctx, t)
		copilot.rest(ctx, t)
		for run, answer := range map[string]string{queued: "Three parts.", unpicked: "Sorted."} {
			if card := desk.phone.await(ctx, t, copilot, run, "the run's answer", userPar12Over); card.Result != answer {
				t.Fatalf("the finished run's card reads %+v, want %q", card, answer)
			}
		}
		if runs := copilot.started(); len(runs) != 3 {
			t.Fatalf("the session's record names the runs %v", runs)
		}
		closing.endDesk(ctx, t, desk, []*parWaitRun{
			{session: "claude", task: tidy, answer: "The index is tidy."},
			{session: "copilot", task: count, answer: "Forty pages."},
			{session: "copilot", task: outline, answer: "Three parts."},
			{session: "copilot", task: sort, answer: "Sorted."},
		})
	})
}

// PAR-12's runs that Auto or Sam starts beside a busy Claude Code session: read
// only in plan mode, in another folder, the third past two extra sessions, his
// pick over Auto's and the tap that starts a queued one. The busy session keeps
// its turn throughout, and takes what is left for it once it is idle.
func TestE2eUserPar12NewSession(t *testing.T) {
	closing := openParWaitCase(t, "PAR-12", []string{"default"}, parWaitOnceSessions, parWaitSessionPlan, parWaitSessionRecord, userPar12BeforeSessions)
	qualification := closing.qualification
	withUserPar12Beside(t, "sam-par-12-new", func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		qualification.at(t, desk.world, userPar12BeforeSessions)
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		notes, site := filepath.Join(root, "notes"), filepath.Join(root, "site")
		for _, folder := range []string{notes, site} {
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		starter := &userPar12Starter{}
		harness := *userPar12Claude
		harness.directory, harness.starter = notes, starter
		claude, closeClaude := desk.open(ctx, t, 73, &harness)
		defer closeClaude()
		phone := desk.phone

		// the session is busy with a run of the program weekly
		weekly := parIdHex(sidecar.NewId())
		const summary = "Write this week's summary."
		working := phone.start(ctx, t, map[string]any{"model": claude.model, "task": summary, "program": weekly})
		phone.awaitQueued(ctx, t, claude, working, 1, userPar12SameWrite)
		claude.take(ctx, t, working, summary)

		// with the choice left at Auto, each run's card says what became of it and why
		const follow = "Add last week's numbers to it."
		following := phone.start(ctx, t, map[string]any{"model": claude.model, "task": follow, "program": weekly})
		phone.awaitQueued(ctx, t, claude, following, 1, userPar12Continues)
		const review = "Find the notes nobody reads."
		reading := phone.start(ctx, t, map[string]any{"model": claude.model, "task": review, "read_only": true})
		phone.awaitNew(ctx, t, claude, reading, userPar12OnlyReads, true)
		const rename = "Rename the notes by date."
		writing := phone.start(ctx, t, map[string]any{"model": claude.model, "task": rename})
		phone.awaitQueued(ctx, t, claude, writing, 2, userPar12SameWrite)
		const publish = "Publish the new page."
		building := phone.start(ctx, t, map[string]any{"model": claude.model, "task": publish, "dir": site})
		phone.awaitNew(ctx, t, claude, building, userPar12Apart, true)
		readingSession, buildingSession := starter.await(ctx, t, reading), starter.await(ctx, t, building)
		readingSession.requireOwn(t, claude, reading, review, notes, true)
		buildingSession.requireOwn(t, claude, building, publish, site, false)

		// a third waits for one of the two to end
		const count = "Count the notes."
		counting := phone.start(ctx, t, map[string]any{"model": claude.model, "task": count, "read_only": true})
		phone.awaitQueued(ctx, t, claude, counting, 3, userPar12TwoExtra)

		// a prompt holds only the session that raised it, and the phone answers it
		buildingSession.happens(&sidecar.AttachedNewSessionEvent{Kind: "prompt", Prompt: "ask-1", Tool: "Bash", Text: "Run the site's build?"})
		asked := phone.await(ctx, t, claude, building, "the new session's prompt", func(card *sidecar.DaemonRunCard) bool { return card.State == "waiting" })
		if asked.Prompt == nil || asked.Prompt.Text != "Run the site's build?" || !asked.Prompt.Relayed || !asked.Prompt.Local {
			t.Fatalf("the waiting run's card reads %+v", asked)
		}
		readingSession.finish("Six of them.")
		phone.awaitAnswer(ctx, t, claude, reading, "Six of them.")
		phone.awaitNew(ctx, t, claude, counting, userPar12OnlyReads, true)
		countingSession := starter.await(ctx, t, counting)
		countingSession.requireOwn(t, claude, counting, count, notes, true)
		if err := phone.runs.Answer(string(userProgramJson(t, map[string]any{"run": building, "prompt": asked.Prompt.Id, "allow": true}))); err != nil {
			t.Fatalf("answer the new session's prompt: %v", err)
		}
		awaitPassiveVaultT3(t, ctx, "Sam's answer in the new session", func(context.Context) (bool, error) {
			_, _, answers, _ := buildingSession.seen()
			return slices.Equal(answers, []string{"ask-1 allow"}), nil
		})
		buildingSession.finish("It is live.")
		phone.awaitAnswer(ctx, t, claude, building, "It is live.")
		countingSession.finish("Ninety.")
		phone.awaitAnswer(ctx, t, claude, counting, "Ninety.")

		// Sam's pick stands over Auto: a new session for work that writes beside the turn, from his terminal
		const sort = "Sort the notes by topic."
		terminal := startUserPar12Command(ctx, t, desk.cli, "--model="+claude.model, "--when-busy=new", sort)
		sorting := terminal.run(ctx, t)
		phone.awaitNew(ctx, t, claude, sorting, userPar12Picked, false)
		terminal.await(ctx, t, userPar12Picked)
		sortingSession := starter.await(ctx, t, sorting)
		sortingSession.requireOwn(t, claude, sorting, sort, notes, false)
		// and the queue for work in another folder, until one tap starts it instead
		const links = "Fix the page's links."
		held := phone.start(ctx, t, map[string]any{"model": claude.model, "task": links, "dir": site, "when_busy": "queue"})
		card := phone.awaitQueued(ctx, t, claude, held, 3, userPar12Waits)
		if card.SwitchTo != string(sidecar.HarnessWhenBusyNew) {
			t.Fatalf("the queued run's card offers no start in a new session: %+v", card)
		}
		tapped := phone.tap(ctx, t, claude, card)
		phone.awaitNew(ctx, t, claude, tapped, userPar12Picked, true)
		tappedSession := starter.await(ctx, t, tapped)
		tappedSession.requireOwn(t, claude, tapped, links, site, false)
		// one more he stops, which ends its own session alone
		if err := phone.runs.Stop(tapped); err != nil {
			t.Fatalf("stop a run in its own session: %v", err)
		}
		if card := phone.await(ctx, t, claude, tapped, "the stopped run", userPar12Over); card.State != "stopped" || card.Stopped != "stopped" {
			t.Fatalf("the stopped run's card reads %+v", card)
		}
		sortingSession.finish("Sorted by topic.")
		terminal.await(ctx, t, "Sorted by topic.")
		terminal.wait(ctx, t)

		// the busy session went on with its own turn, and takes what waited for it, each once and in order
		if runs := claude.started(); !slices.Equal(runs, []string{working}) {
			t.Fatalf("the busy session's record names the runs %v", runs)
		}
		claude.finish(ctx, t, working, "The week went well.")
		claude.work(ctx, t, following, follow, "The numbers are in.")
		claude.work(ctx, t, writing, rename, "Renamed.")
		claude.rest(ctx, t)
		for run, answer := range map[string]string{working: "The week went well.", following: "The numbers are in.", writing: "Renamed."} {
			phone.awaitAnswer(ctx, t, claude, run, answer)
		}
		if runs := claude.started(); !slices.Equal(runs, []string{working, following, writing}) {
			t.Fatalf("the busy session's record names the runs %v", runs)
		}
		opened := starter.all()
		if len(opened) != 5 {
			t.Fatalf("the harness opened %d sessions, want one for each of 5 runs", len(opened))
		}
		awaitPassiveVaultT3(t, ctx, "the end of every session a run started", func(context.Context) (bool, error) {
			return !slices.ContainsFunc(opened, func(session *userPar12OwnSession) bool {
				_, _, _, closed := session.seen()
				return !closed
			}), nil
		})
		closing.endDesk(ctx, t, desk, []*parWaitRun{
			{session: "claude", task: summary, answer: "The week went well."},
			{session: "claude", task: follow, answer: "The numbers are in."},
			{session: "claude", task: rename, answer: "Renamed."},
			{session: "claude", task: review, answer: "Six of them."},
			{session: "claude", task: publish, answer: "It is live."},
			{session: "claude", task: count, answer: "Ninety."},
			{session: "claude", task: sort, answer: "Sorted by topic."},
		})
	})
}

// PAR-13: Every wait is seen, named and timed. Dana's program of two agents
// waits on her twice, once with the other agent at work and once with nothing
// else to do, and meets every other cause this stack has: each wait starts and
// ends once in the feed, the dot and the card say what it holds and for how
// long, the meter counts it once by cause, and only a long one is in the result.
func TestE2eUserPar13(t *testing.T) {
	register := readUserParRegister(t)
	closing := openParWaitCase(t, "PAR-13", []string{"default"}, parWaitOnceWaits, parFreeModels, parWaitSignedHistory, userParBeforeDecision, userParAfterDecision, userParAfterStore)
	qualification := closing.qualification
	closing.run(t, "dana-par-13", func(t testing.TB, ctx context.Context, stack *userParStack) {
		runs := &userParRunLog{}
		defer stack.harness.Subscribe(runs.take)()
		var lead sidecar.HarnessAgent
		var leadRunId sidecar.Id
		meter := func() *sidecar.HarnessParallelMeter {
			t.Helper()
			meter, err := stack.harness.ParallelMeter(lead.Id(), leadRunId)
			if err != nil || meter == nil {
				t.Fatalf("read the run's meter: %v", err)
			}
			return meter
		}

		person := stack.meetPerson(ctx, t, func(wait *userParPersonWait) {
			lead, leadRunId = wait.lead, wait.lead.Run().Id()
			// one agent waits on Dana and the other works
			program := stack.awaitDot(ctx, t, leadRunId, sidecar.AgentStateWorking, 1)
			line := stack.programLine(ctx, t, program)
			if !strings.Contains(line, "● Working") || !strings.Contains(line, "1 waiting on you") || strings.Contains(line, "Waiting") {
				t.Fatalf("the program's dot does not say it works while one thing waits on Dana: %q", line)
			}
			stack.awaitPhoneDot(ctx, t, program, leadRunId, sidecar.AgentStateWorking, 1)
			before := meter()
			stack.clock.Advance(time.Minute)
			after := meter()
			if work, wall := after.WorkMs-before.WorkMs, after.WallMs-before.WallMs; wall < time.Minute.Milliseconds() ||
				work < time.Minute.Milliseconds() || (time.Minute+userParSlack).Milliseconds() < work {
				t.Fatalf("a minute of one agent's answer counts %d ms of work in %d ms", work, wall)
			}
			stack.checkCard(t, lead, map[*sidecar.HarnessWaitRecord]time.Duration{wait.approval: time.Minute})
			if line := stack.programLine(ctx, t, program); !strings.Contains(line, "waiting on your approval of evs_write") || !strings.Contains(line, "· 1 min") {
				t.Fatalf("a minute in, the program does not name what it waits on: %q", line)
			}
		}, func(wait *userParPersonWait) {
			// both wait, and nothing works
			program := stack.awaitDot(ctx, t, leadRunId, sidecar.AgentStateWaiting, 2)
			line := stack.programLine(ctx, t, program)
			if !strings.Contains(line, "○ Waiting") || !strings.Contains(line, "needs you (2)") || strings.Contains(line, "Working") {
				t.Fatalf("the program's dot does not say it only waits: %q", line)
			}
			stack.awaitPhoneDot(ctx, t, program, leadRunId, sidecar.AgentStateWaiting, 2)
			before := meter()
			stack.clock.Advance(3 * time.Minute)
			after := meter()
			moved := (3 * time.Minute).Milliseconds()
			slack := userParSlack.Milliseconds()
			for what, grew := range map[string]int64{
				"wall time":     after.WallMs - before.WallMs,
				"approval time": after.Waits[sidecar.HarnessWaitApproval] - before.Waits[sidecar.HarnessWaitApproval],
				"question time": after.Waits[sidecar.HarnessWaitPerson] - before.Waits[sidecar.HarnessWaitPerson],
			} {
				// each cause counts its own three minutes, and the wall counts them once
				if grew < moved || moved+slack < grew {
					t.Errorf("three minutes of two waits add %d ms of %s", grew, what)
				}
			}
			if work := after.WorkMs - before.WorkMs; work != 0 {
				t.Errorf("%d ms of work was counted while the whole run waited on Dana", work)
			}
			stack.checkCard(t, lead, map[*sidecar.HarnessWaitRecord]time.Duration{wait.approval: 4 * time.Minute, wait.question: 3 * time.Minute})
			qualification.at(t, stack.world, userParBeforeDecision)
		})
		qualification.at(t, stack.world, userParAfterDecision)
		checkUserPar13Result(ctx, t, stack, runs, person)

		stack.meetProviderRefusals(ctx, t, lead)
		stack.meetKeys(ctx, t, lead)
		stack.meetStoreAndJob(ctx, t, lead)
		qualification.at(t, stack.world, userParAfterStore)
		stack.meetChild(ctx, t, lead)
		phone := stack.meetPhoneAway(ctx, t)

		checkUserPar13Meter(t, stack, runs, lead, meter)
		stack.closeAgents()
		stack.waits.check(t)
		phone.check(t)
		records := slices.Concat(stack.waits.all(), phone.all())
		register.checkRecords(t, records)
		for _, cause := range userParReachableCauses {
			if !slices.ContainsFunc(records, func(record *sidecar.HarnessWaitRecord) bool { return record.Cause == cause }) {
				t.Errorf("no wait event has the cause %s", cause)
			}
		}
	})
}

// PAR-13's run with no waits: nothing in it takes any time on the laptop's
// clock, and its meter shows how much ran at once and no waits.
func TestE2eUserPar13NoWaits(t *testing.T) {
	closing := openParWaitCase(t, "PAR-13", []string{"default"}, parWaitOnceWaits, parFreeModels, parWaitSignedHistory, userParBeforeRun)
	qualification := closing.qualification
	closing.run(t, "dana-par-13-no-waits", func(t testing.TB, ctx context.Context, stack *userParStack) {
		runs := &userParRunLog{}
		defer stack.harness.Subscribe(runs.take)()
		const first, second = "Say hello.", "Say it again."
		// each reads one file, since an agent is told its meter with a tool's result
		for prompt, answer := range map[string]string{first: "Hello.", second: "Hello again."} {
			callId := "read-for-" + answer
			stack.model.onText(prompt, userParCalls("", &computetest.ScriptedToolCall{Id: callId, Name: sidecar.HarnessToolEvsRead,
				Arguments: string(userProgramJson(t, map[string]any{"repo": stack.shared.RepoId().String(), "path": userParChecklistPath}))}))
			stack.model.onResult(callId, func(string) *computetest.ScriptedTurn { return userParText(answer) })
		}
		agent := stack.agent(ctx, t, "par-quick", sidecar.HarnessToolEvsRead)
		qualification.at(t, stack.world, userParBeforeRun)
		resume := stack.clock.Hold()
		defer resume()
		stack.prompt(ctx, t, agent, first)
		userProgramIdle(ctx, t, agent)
		stack.prompt(ctx, t, agent, second)
		userProgramIdle(ctx, t, agent)
		_, usages := runs.of(agent)
		if len(usages) != 4 {
			t.Fatalf("two quick answers of two turns each show %d meters", len(usages))
		}
		for _, usage := range usages {
			meter := usage.ParallelMeter()
			if meter == nil || len(meter.Waits) != 0 || meter.WorkMs != 0 || meter.Parallel != 0 {
				t.Fatalf("a run that waited for nothing shows %+v", meter)
			}
		}
		if line := userParMeterLine(stack.model); !strings.Contains(line, " | parallel 0.0") || strings.Contains(line, " | waits ") {
			t.Fatalf("a run that waited for nothing reads its meter as %q", line)
		}
		stack.closeAgents()
		stack.waits.check(t)
	})
}

// PAR-13's busy session, which no agent of the shared stack has: an agent sends
// a run to a harness whose turn goes on and waits for it. The wait is a row of
// the register, shows on the run's card while it lasts, ends with the session's
// answer and is counted by cause.
func TestE2eUserPar13BusySession(t *testing.T) {
	requireUserSdkFixture(t)
	closing := openParWaitCase(t, "PAR-13", []string{"default"}, parWaitOnceSessions, parWaitSessionPlan, parWaitSessionRecord, userParBeforeRun)
	qualification := closing.qualification
	register := readUserParRegister(t)
	model := newUserParModel(t, sidecar.RealClock{})
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	withUserPar12Desk(t, "dana-par-13-session", func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		copilot, closeCopilot := desk.open(ctx, t, 74, userPar12Copilot)
		defer closeCopilot()
		defer model.explain(t)
		if err := desk.laptop.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := desk.laptop.Harness()
		if err != nil {
			t.Fatal(err)
		}
		waits := newUserParWaits()
		defer harness.Subscribe(waits.take)()
		stack := &userParStack{core: desk.laptop, harness: harness, model: model, waits: waits}
		agent := stack.agent(ctx, t, "par-session", sidecar.AgentToolWorkPlan, "harness_run", "harness_run_wait")
		const prompt = "Have the atlas session count its pages."
		const task = "Count the atlas's pages."
		const answer = "Forty pages."
		sent := make(chan string, 1)
		model.onWork(t, "plan-run", prompt, userParCalls("", &computetest.ScriptedToolCall{Id: "send-run", Name: "harness_run",
			Arguments: string(userProgramJson(t, map[string]any{"model": copilot.model, "task": task, "read_only": true}))}))
		model.onResult("send-run", func(result string) *computetest.ScriptedTurn {
			// the turn's meter line follows the id
			first, _, _ := strings.Cut(result, "\n")
			run, ok := strings.CutPrefix(first, "run ")
			if !ok {
				return userParText("The run was not sent: " + result)
			}
			sent <- run
			return userParCalls("", &computetest.ScriptedToolCall{Id: "await-run", Name: "harness_run_wait", Arguments: fmt.Sprintf(`{"run":%q,"timeout":45}`, run)})
		})
		model.onResult("await-run", func(string) *computetest.ScriptedTurn { return userParText("The atlas is counted.") })
		qualification.at(t, desk.world, userParBeforeRun)
		stack.prompt(ctx, t, agent, prompt)
		wait := waits.start(ctx, t, "K-40", "await-run")
		if wait.Cause != sidecar.HarnessWaitSession || wait.Holds != sidecar.HarnessWaitHoldsAgent || wait.Deadline.IsZero() || wait.RunId != agent.Run().Id() {
			t.Fatalf("the wait on the busy session reads %+v", wait)
		}
		copilot.look(ctx, t)
		stack.checkCard(t, agent, map[*sidecar.HarnessWaitRecord]time.Duration{wait: 0})
		// the tool writes the run with dashes, and the delivery holds its 32 digits (CO-253)
		copilot.work(ctx, t, harnessRunDigits(t, <-sent), task, answer)
		copilot.rest(ctx, t)
		if end := waits.end(ctx, t, wait); end.Ended != sidecar.HarnessWaitDone {
			t.Fatalf("the session's answer ended its wait as %s", end.Ended)
		}
		userProgramIdle(ctx, t, agent)
		requests := model.answered()
		if last := requests[len(requests)-1].Request.Messages; !strings.Contains(last[len(last)-1].Text(), answer) {
			t.Fatalf("the session's answer did not reach the agent: %q", last[len(last)-1].Text())
		}
		meter, err := harness.ParallelMeter(agent.Id(), agent.Run().Id())
		if err != nil {
			t.Fatal(err)
		}
		waited, _ := waits.byCause(agent.Run().Id())
		if short := meter.Waits[sidecar.HarnessWaitSession] - waited[sidecar.HarnessWaitSession]; waited[sidecar.HarnessWaitSession] == 0 || short < 0 || 1 < short {
			t.Fatalf("the meter counts %d ms waiting on a session and its wait event %d ms", meter.Waits[sidecar.HarnessWaitSession], waited[sidecar.HarnessWaitSession])
		}
		stack.closeAgents()
		waits.check(t)
		register.checkRecords(t, waits.all())
		closing.endDesk(ctx, t, desk, []*parWaitRun{
			{session: "copilot", task: task, answer: answer},
		})
	})
}

// PAR-14: Every wait is in the register. The code's waits and Appendix K agree
// in both directions at the tested tip, a run through every wait this stack
// reaches names only its rows, and a wait outside the helper, a changed one, a
// dropped one and a row with no reason each fail by name.
func TestE2eUserPar14(t *testing.T) {
	register := readUserParRegister(t)
	for _, finding := range slices.Concat(harnesswaits.RowFindings(register.rows), harnesswaits.CallFindings(register.rows, register.code),
		harnesswaits.StaleFindings(register.rows, register.code, harnesswaits.RowsAwaitingCode), register.blocking(t, register.sources)) {
		t.Error(finding)
	}
	// every row of a run's work is named by a call, but the browser's own engine's, which nothing runs yet (CO-145)
	for _, row := range register.rows {
		if row.Cause == harnesswaits.CauseOutside || 0 < len(register.code.RowPlaces[row.Id]) {
			continue
		}
		if reason := harnesswaits.RowsAwaitingCode[row.Id]; reason == "" {
			t.Errorf("no wait of the code names %s, and nothing says where it waits its own way (%s)", row.Id, row.Wait)
		} else {
			t.Logf("PAR-14 no code names %s yet: %s", row.Id, reason)
		}
	}
	if len(register.code.Calls) == 0 || len(register.rows) < 100 {
		t.Fatalf("the tested build holds %d waits and %d rows", len(register.code.Calls), len(register.rows))
	}
	for operation, reason := range harnesswaits.Exceptions {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is allowed outside Wait with no reason", operation)
		}
	}
	checkUserPar14Planted(t, register)
	checkUserPar14Mismatches(t, register)
	if t.Failed() {
		return
	}

	closing := openParWaitCase(t, "PAR-14", []string{"default"}, parWaitOnceWaits, parFreeModels, parWaitSignedHistory, userParBeforeDecision, userParAfterDecision, userParAfterStore)
	qualification := closing.qualification
	closing.run(t, "dana-par-14", func(t testing.TB, ctx context.Context, stack *userParStack) {
		lead := stack.meetPerson(ctx, t, func(*userParPersonWait) {}, func(*userParPersonWait) {
			qualification.at(t, stack.world, userParBeforeDecision)
		}).lead
		qualification.at(t, stack.world, userParAfterDecision)
		stack.meetProviderRefusals(ctx, t, lead)
		stack.meetKeys(ctx, t, lead)
		stack.meetStoreAndJob(ctx, t, lead)
		qualification.at(t, stack.world, userParAfterStore)
		stack.meetChild(ctx, t, lead)
		phone := stack.meetPhoneAway(ctx, t)
		stack.closeAgents()

		records := slices.Concat(stack.waits.all(), phone.all())
		register.checkRecords(t, records)
		reached := map[string]bool{}
		causes := map[sidecar.HarnessWaitCause]bool{}
		for _, record := range records {
			reached[record.Row], causes[record.Cause] = true, true
			if len(register.code.RowPlaces[record.Row]) == 0 {
				t.Errorf("a run waited on %s, which no call of the code names", record.Row)
			}
		}
		for _, cause := range userParReachableCauses {
			if !causes[cause] {
				t.Errorf("the run never waited on a %s", cause)
			}
		}
		rows := slices.SortedFunc(maps.Keys(reached), userParCompareRows)
		t.Logf("PAR-14 ran %d wait events over the rows %v", len(records), rows)
	})
}
