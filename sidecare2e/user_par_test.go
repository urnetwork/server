//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR: a run that keeps working. What waits holds only itself, and the person sees each wait, its decision and its
// result once.
package sidecare2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Cleo's agent parks what needs her, goes on with the rest, and hears of each decision once.
func TestE2eUserPar1(t *testing.T) {
	const model = "parking"
	args := &userParDeskArgs{Who: "cleo", Team: true, Calendar: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-1", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		site := &userParSite{ctx: ctx, desk: desk, pathTexts: map[string]string{
			"docs/setup.md": desk.canary("Setup: install the tools") + "\n",
			"docs/faq.md":   desk.canary("FAQ: ask Ben") + "\n",
			"AGENTS.md":     desk.canary("Keep the pages short") + "\n",
			".mcp.json":     `{"mcpServers":{}}` + "\n",
		}}
		site.repoId = desk.team.repo(ctx, t, desk, site.pathTexts)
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
	// the setting the bench would give a model that needs its answer in the call
	waits := userParDeskModel(patient, sidecar.HarnessStrengthStrong)
	waits.HarnessSettings = &sidecar.HarnessModelSettings{AskAndContinue: sidecar.HarnessSwitchOff, MeasuredOn: "2026-12-14"}
	args := &userParDeskArgs{Who: "dana", Calendar: true, Models: []*sidecar.InferManifestModel{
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
			repoId: desk.repo(ctx, t, pathTexts), pathTexts: pathTexts, idCalls: map[string]*sidecar.HarnessQuestionRequest{}}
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
	args := &userParDeskArgs{Who: "dana", Calendar: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) { settings.Harness.QuestionTimeout = userParQuestionTimeout }}
	withUserParDesk(t, "PAR-2", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserParQuestionTimeout(ctx, t, desk, userParDeskModelName(model))
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"notes.md": desk.canary("the notes") + "\n"}), "notes.md")
	})
}

// Dana's agent runs a response's calls at once, but for the calls that touch the same thing.
func TestE2eUserPar3(t *testing.T) {
	const model = "keys"
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Build: container, Models: []*sidecar.InferManifestModel{
		userParDeskModel(model, sidecar.HarnessStrengthStrong),
	}}
	withUserParDesk(t, "PAR-3", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserParKeysStore(ctx, t, desk, userParDeskModelName(model))
		testUserParKeysEnclave(ctx, t, desk, userParDeskModelName(model))
	})
}

// Sam's agent reads before its answer ends, in the harness each strength of model gets.
func TestE2eUserPar4(t *testing.T) {
	strengthNames := map[sidecar.HarnessStrength]string{
		sidecar.HarnessStrengthStrong: "notes-strong",
		sidecar.HarnessStrengthWeak:   "notes-weak",
	}
	args := &userParDeskArgs{Who: "sam", Models: []*sidecar.InferManifestModel{
		userParDeskModel(strengthNames[sidecar.HarnessStrengthStrong], sidecar.HarnessStrengthStrong),
		userParDeskModel(strengthNames[sidecar.HarnessStrengthWeak], sidecar.HarnessStrengthWeak),
	}}
	withUserParDesk(t, "PAR-4", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		pathTexts := map[string]string{
			"a.md": desk.canary("Monday, the old plan for the garden") + "\n",
			"c.md": desk.canary("the seeds as first listed") + "\n",
			"d.md": desk.canary("tools to borrow") + "\n",
		}
		for index := 1; index <= 5; index++ {
			pathTexts[fmt.Sprintf("list-%d.md", index)] = desk.canary(fmt.Sprintf("list %d of the garden", index)) + "\n"
		}
		repoId := desk.repo(ctx, t, pathTexts)
		for _, strength := range []sidecar.HarnessStrength{sidecar.HarnessStrengthStrong, sidecar.HarnessStrengthWeak} {
			testUserParEarlyReads(ctx, t, desk, repoId, pathTexts, strength, userParDeskModelName(strengthNames[strength]))
			desk.outage(ctx, t, repoId, "a.md")
		}
	})
}

// Dana's agent in build1 goes on while its slow commands run, and hears of each when it ends.
func TestE2eUserPar5(t *testing.T) {
	const model = "jobs"
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Build: container,
		Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) {
			settings.Harness.JobForegroundLimit = userParForegroundLimit
			settings.Harness.JobConcurrentCount = 8
		}}
	withUserParDesk(t, "PAR-5", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		readme := desk.canary("build1 checks the parser") + "\n"
		repoId := desk.repo(ctx, t, map[string]string{
			"README.md": readme, "go.mod": "module example.com/build1\n\ngo 1.27\n", "main.go": "package main\n\nfunc main() {}\n",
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
		agent.finish(t)
		builder.checkRecord(t, desk.build.record(ctx, t, runId, builder.model))
	})
}

// PAR-15. Web search, Google and an enclave are out of reach and a disclosure changed with no one there to give it. Only
// the calls that need them fail, each naming what is missing, and the runs go on to their ends.
func TestE2eUserPar15(t *testing.T) {
	stock := readParDeskStock(t, "PAR-15")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runPar15Attended(t, stock)
	runPar15Scheduled(t)
	runPar15Remote(t)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// PAR-15's working ssh_exec, and a command its enclave's image lacks.
func TestE2eUserPar15Enclave(t *testing.T) {
	t.Skip("PAR-15 step 4's ssh_exec and the missing command need a measured enclave guest that serves SSH to a laptop's Harness: " +
		"sidecare2e has no fixture that boots one, and sidecar's own (newTestSshCommand in ssh_command_test.go) attests an in-memory guest inside its package's tests")
}

// PAR-15 on Community while the store's holder is away: reads come from the cache and writes queue (R-HARN-13).
func TestE2eUserPar15StoreAway(t *testing.T) {
	t.Skip("PAR-15's store away needs the shared store-holder world (INTEGRATION.md 10.8 item 10), a Community network whose " +
		"store indexer the test can take away: sidecare2e's own holder (user_home_holder_test.go) serves sealed objects alone, not evs/store")
}

// PAR-16. The bench times each model's work and waits on real runs, turns off for each what hurts it, and Dana's next run
// takes the settings from the signed policy.
func TestE2eUserPar16(t *testing.T) {
	stock := readParDeskStock(t, "PAR-16")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	measured := measurePar16Models(t)
	runPar16Ship(t, stock, measured, measurePar16Second(t, measured[par16Single].report.Provenance.ModelVersion))
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// PAR-17. The mentor works beside the agent and only the delivery consult holds it; the checks of the finished work start
// at once, and each consult is on the meter's mentor line.
func TestE2eUserPar17(t *testing.T) {
	stock := readParDeskStock(t, "PAR-17")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runPar17Notes(t, stock)
	runPar17Charges(t)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}

// A call of one of the evs tools on a repo.
func userParEvsCall(id, tool string, repoId sidecar.Id, path string, more string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: fmt.Sprintf(`{"repo":%q,"path":%q%s}`, repoId.String(), path, more)}
}

func userParEvsRead(id string, repoId sidecar.Id, path string) *computetest.ScriptedToolCall {
	return userParEvsCall(id, sidecar.HarnessToolEvsRead, repoId, path, "")
}

func userParEvsWrite(id string, repoId sidecar.Id, path, text string, base uint64) *computetest.ScriptedToolCall {
	return userParEvsCall(id, sidecar.HarnessToolEvsWrite, repoId, path, fmt.Sprintf(`,"content":%q,"base_version":%d`, text, base))
}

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
	run := parStockRunFor(t, "PAR-6")
	settings := defaultParStackSettings()
	clock := newParClock()
	settings.Laptop = func(core *sidecar.SidecarSettings) { core.Clock = clock }
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		parChildrenAnswer(ctx, t, stack, run)
		run.checkpoint(ctx, t, stack, func() { parBackstop(ctx, t, stack) })
		parChildrenDepth(ctx, t, stack)
		parChildrenTrust(ctx, t, stack)
		// the ten minutes come last: past them the laptop's clock runs ahead of the services'
		parWaitSets(ctx, t, stack, clock)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-6 on remote models: children launched together spread over their model's machines and the alternate Dana named.
func TestE2eUserPar6Spread(t *testing.T) {
	withParInstances(t, 5*time.Minute, func(t testing.TB, ctx context.Context, instances *parInstances) {
		parChildrenSpread(ctx, t, instances)
		instances.checkServices(t)
	})
}

// PAR-7: Dana's release lead has writers work beside each other on branches of their own, and merges what they did
// with every merge checked.
func TestE2eUserPar7(t *testing.T) {
	schedule := parStockRunFor(t, "PAR-7")
	settings := defaultParStackSettings()
	settings.Timeout = 8 * time.Minute
	settings.Laptop = func(core *sidecar.SidecarSettings) {
		if core.Harness == nil {
			core.Harness = sidecar.DefaultHarnessSettings()
		}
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
		if schedule != nil {
			schedule.completed = true
		}
	})
}

// PAR-8: a release's plan runs as a graph once Dana chooses Go, and its program keeps the graph for the next run.
func TestE2eUserPar8(t *testing.T) {
	run := parStockRunFor(t, "PAR-8")
	settings := defaultParStackSettings()
	settings.Timeout = 6 * time.Minute
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		parPlanRuns(ctx, t, stack, run)
		run.checkpoint(ctx, t, stack, func() { parPlanWide(ctx, t, stack) })
		parPlanChain(ctx, t, stack)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-9: a refused call moves only to the provider Dana named, and a slow one in a run she attends is sent there once
// more; the figures it waits by, the charges and the record are each provider's own.
func TestE2eUserPar9(t *testing.T) {
	run := parStockRunFor(t, "PAR-9")
	withParSellers(t, 9*time.Minute, func(t testing.TB, ctx context.Context, sellers *parSellers) {
		parSellerNames(ctx, t, sellers)
		agent := sellers.open(t, "observatory", `,"tools":["read"]`)
		run.checkpoint(ctx, t, sellers.parStack, func() { parSellerMoves(ctx, t, sellers, agent) })
		parSellerRemoved(ctx, t, sellers, agent)
		parSellerHedges(ctx, t, sellers, agent)
		run.checkpoint(ctx, t, sellers.parStack, func() { parSellerLongPrompt(ctx, t, sellers) })
		unhedged := sellers.open(t, "readings", `,"tools":["read"],"hedge":"off"`)
		parSellerAlone(ctx, t, sellers, unhedged)
		parSellerMeasured(ctx, t, sellers, agent, unhedged)
		parSellerLedger(ctx, t, sellers)
		parSellerRecord(ctx, t, sellers, agent, []string{parSaygmModel, parEngyModel, parSaygmModel, parEngyModel, parSaygmModel, parSaygmModel, parSaygmModel})
		sellers.checkServices(t)
		if run != nil {
			run.completed = true
		}
	})
}

// PAR-9 on a model with several machines: a refused call moves to another of them before any alternate.
func TestE2eUserPar9Instance(t *testing.T) {
	withParInstances(t, 5*time.Minute, func(t testing.TB, ctx context.Context, instances *parInstances) {
		parInstanceFirst(ctx, t, instances)
		instances.checkServices(t)
	})
}

// PAR-9 on a subscription, whose models have one provider and take no alternate.
func TestE2eUserPar9Plan(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	withParSubscriptions(t, func(ctx context.Context, plans *userPlanWorld) { parPlanAlone(ctx, plans, executable) })
}

// PAR-10: a long task's summary is ready before its context needs it, on Sam's phone and in a weak harness.
func TestE2eUserPar10(t *testing.T) {
	run := parStockRunFor(t, "PAR-10")
	settings := defaultParStackSettings()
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
			body(ctx, t, stack, task, checkUserBotFileWorkspace(t, parent, true))
			if err := view.Close(task.agent.Id().String()); err != nil {
				t.Fatal(err)
			}
			checkUserBotFileWorkspace(t, parent, false)
		}
		run.checkpoint(ctx, t, stack, func() { long("ahead", parSummaryAhead) })
		run.checkpoint(ctx, t, stack, func() { long("held", parSummaryHeld) })
		long("clear", parClearsAlone)
		parLeanTrims(ctx, t, stack)
		stack.engine.check(t)
		stack.checkPrivacy(t)
		if run != nil {
			run.completed = true
		}
	})
}
