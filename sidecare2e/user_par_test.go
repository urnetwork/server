//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR: a run that keeps working. What waits holds only itself, and the person sees each wait, its decision and its
// result once.
package sidecare2e

import (
	"context"
	"fmt"
	"testing"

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
