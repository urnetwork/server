//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IREV-7: the labels and floors that bind a run bind its reviewer. Dana
// picks a plan's model for an agent on a TEE worker, in the terminal and the
// app of one computer, then turns TEE only on. A member of a Team whose
// policy asks for TEE models meets the same refusal without a switch.
package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	irevPlan = "grok-judge-off"
	// the company's own line on its disclosure
	irevPlanText = "Grok receives the synthetic task, answer and evidence."
	irevTotal    = "The total is 4."
	// what the sheet says of a check by any of the TEE provider's models
	irevTeeCost = "Up to $0.15 a check. The run holds $0.30 at its start."
)

// The TEE provider's models of other makers than the worker's.
var irevTeeOthers = []string{"chutes-gemma-off", "chutes-kimi-off", "chutes-glm-off"}

// Prompts agent in the app and follows its turn. path holds the run its
// worker and a TEE reviewer must be called for.
func (self *userReviewTerminal) judged(t testing.TB, ctx context.Context, path *userReviewTeeChecks, agent sidecar.HarnessAgent, reviewer string) {
	t.Helper()
	path.run, path.actor, path.taint = agent.Run().Id(), agent.Id(), agent.Run().Tainted()
	if err := self.view.Prompt(agent.Id().String(), irevGoal); err != nil {
		t.Fatal(err)
	}
	turn := self.turn(t, ctx, agent)
	if turn.reason != sidecar.HarnessStopEnded || turn.checks != 1 {
		t.Fatalf("%s ended %q %s after %d checks", agent.Name(), turn.reason, turn.message, turn.checks)
	}
	var model string
	var verdict sidecar.HarnessReviewVerdict
	if card := turn.reviews[0]; !card.Decode("model", &model) || model != reviewer || !card.Decode("verdict", &verdict) || !verdict.Pass {
		t.Fatalf("%s's card names %q, want %q", agent.Name(), model, reviewer)
	}
	if agent.Run().Tainted() != path.taint {
		t.Fatalf("a verdict changed the taint of %s's run", agent.Name())
	}
}

// The plan model is refused in the app and in the terminal, each naming why,
// and nothing the person chose before changes.
func (self *userReviewTerminal) refusesPlan(t testing.TB, ctx context.Context, agent, why string) {
	t.Helper()
	raw, err := self.view.Reviewers()
	before := *userReviewJson[sidecar.HarnessReviewers](t, raw, err)
	if shown, err := self.view.ReviewerPreview(agent, "", irevPlan); err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("the app showed %q and refused the plan's model with %v, want %q", shown, err, why)
	}
	output, err := readUserReviewRefusal(t, self.terminal.command(ctx, self.terminal.executable, "harness", "reviewer", irevPlan, "--agent="+agent))
	if err == nil || !strings.Contains(output, why) {
		t.Fatalf("ur harness reviewer refused the plan's model with %v, want %q:\n%s", err, why, output)
	}
	raw, err = self.view.Reviewers()
	if after := userReviewJson[sidecar.HarnessReviewers](t, raw, err); after.Default != before.Default || after.Agents[agent] != before.Agents[agent] || len(after.Agents) != len(before.Agents) {
		t.Fatalf("a refused reviewer changed the setting: %s", raw)
	}
}

// Runs a command that must refuse before it asks, on a terminal somebody
// could answer on.
func readUserReviewRefusal(t testing.TB, command *exec.Cmd) (string, error) {
	t.Helper()
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open the terminal: %v", err)
	}
	defer terminal.Close()
	var shown strings.Builder
	buffer := make([]byte, 4096)
	for err == nil {
		var count int
		count, err = terminal.Read(buffer)
		shown.Write(buffer[:count])
		if strings.Contains(shown.String(), "[y/N] ") {
			command.Process.Kill()
			command.Wait()
			t.Fatalf("the command asked instead of refusing:\n%s", shown.String())
		}
	}
	return shown.String(), command.Wait()
}

// Waits for the app's picker to offer every model of offered and none of
// withheld, as a person sees it once the list has loaded.
func (self *userReviewTerminal) offers(t testing.TB, ctx context.Context, offered, withheld []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		raw, err := self.app.Models().Picker(string(sidecar.PickerChat), true)
		if err != nil {
			return err
		}
		picker := userReviewJson[sidecar.InferPicker](t, raw, nil)
		rows := map[string]string{}
		for _, row := range picker.Rows {
			if row != nil && row.Worker != nil && row.Mentor == nil {
				rows[row.Worker.Name] = cmp.Or(row.Worker.Unavailable, row.Disabled, "offered")
			}
		}
		wrong := func(want bool) func(string) bool {
			return func(name string) bool { return (rows[name] == "offered") != want }
		}
		if slices.ContainsFunc(offered, wrong(true)) || slices.ContainsFunc(withheld, wrong(false)) {
			return fmt.Errorf("the picker shows %q, want %q offered and %q not", rows, offered, withheld)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// See the file's comment.
func runUserReviewFloors(t *testing.T, closing *caseClose, directory string, qualification *userReviewQualification) {
	t.Helper()
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, true)
		first := installBotHiringTee(t, ctx, world)
		publishUserReviewBudget(t, ctx, world)
		world.awaitBroker(ctx)
		publishUserReviewFamilies(t, ctx, world)
		worker := func() *computetest.ScriptedTurn {
			turn := userBot4Turn(userPolicyTee, irevGoal, irevTotal)
			turn.Usage.ChargeNanoUsd = 150_000_000
			return turn
		}
		backend := func(path *userModelTeePath, turns ...*computetest.ScriptedTurn) *userBot8ScriptedTeePath {
			t.Helper()
			model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
			if err != nil {
				t.Fatal(err)
			}
			return &userBot8ScriptedTeePath{evidence: path, model: model, policy: world.policy}
		}
		dana := world.addCallersWithFunding(ctx, "review-floor", 1, 0)[0]
		core := dana.device.Sidecar()
		second := newUserModelTeePath(t, ctx, world.clock)
		second.names = irevTeeOthers
		path := &userReviewTeeChecks{core: core, first: backend(first, worker(), worker()), second: backend(second, worker())}
		userReviewDevice(t, ctx, world, core, companies, path)
		// a session's claim and journal are the device's own signed writes
		prepareUserBotFileRecord(ctx, t, core)
		desk := newUserReviewTerminal(t, ctx, directory, "dana", core)

		// the plan's model is one she can pick, and its company's line is in her disclosures
		tee := append([]string{userPolicyTee}, irevTeeOthers...)
		desk.offers(t, ctx, append([]string{irevPlan}, tee...), nil)
		if disclosures, err := desk.app.Disclosures(); err != nil || !strings.Contains(disclosures, `"`+sidecar.PlanDisclosureId(sidecar.PlanIdGrok)+`"`) || !strings.Contains(disclosures, irevPlanText) {
			t.Fatalf("Dana's disclosures do not name the plan's company: %s, %v", disclosures, err)
		}
		const inventory = "inventory"
		raw, err := desk.view.ReviewerPreview(inventory, "", irevPlan)
		sheet := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
		if d := sheet.Disclosure; d == nil || d.Id != sidecar.PlanDisclosureId(sidecar.PlanIdGrok) || d.Model != irevPlan || d.Label != string(sidecar.ComputeLabelNone) || strings.Count(sheet.Summary, irevPlanText) != 1 {
			t.Fatalf("the reviewer sheet does not name the company once: %s", raw)
		}
		if err := desk.view.SetReviewer(inventory, "", irevPlan, sheet.Quote, false); err == nil {
			t.Fatal("the plan's model became the reviewer without Dana's yes")
		}
		chosen := func() (sidecar.HarnessReviewer, bool) {
			t.Helper()
			raw, err := desk.view.Reviewers()
			if strings.Contains(raw, "plan_binding") {
				t.Fatal("the settings tell the app which login serves the plan")
			}
			choice, ok := userReviewJson[sidecar.HarnessReviewers](t, raw, err).Agents[inventory]
			return choice, ok
		}
		desk.confirm(t, ctx, irevPlanText, "n", "harness", "reviewer", irevPlan, "--agent="+inventory)
		if _, ok := chosen(); ok {
			t.Fatal("a declined reviewer was kept")
		}
		desk.confirm(t, ctx, irevPlanText, "y", "harness", "reviewer", irevPlan, "--agent="+inventory)
		if choice, ok := chosen(); !ok || !choice.On || choice.Model != irevPlan {
			t.Fatalf("Dana's reviewer is %+v", choice)
		}
		if userReviewRequests(t, companies.grok) != 0 || userReviewRequests(t, companies.chat) != 0 {
			t.Fatal("choosing a reviewer called it")
		}
		qualification.checkpoint(t, world.World)

		// asked once: two turns later nobody has asked her again
		pass := computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{irevPass}, Usage: computetest.FakeInferenceUsage{InputTokens: 120, OutputTokens: 30}}
		if err := companies.grok.Script(pass, pass); err != nil {
			t.Fatal(err)
		}
		agent := desk.open(t, inventory, userPolicyTee)
		defer agent.Close()
		if agent.Run().Tainted() {
			t.Fatal("Dana's run began tainted")
		}
		for count := 1; count <= 2; count++ {
			desk.judged(t, ctx, path, agent, irevPlan)
			if requests := userReviewRequests(t, companies.grok); requests != count || path.first.model.Remaining() != 2-count {
				t.Fatalf("turn %d sent the company %d checks with %d worker turns left", count, requests, path.first.model.Remaining())
			}
		}

		// TEE only binds the reviewer she already chose and the one she would pick
		if err := desk.app.Models().SetSettings(`{"tee_only":true}`); err != nil {
			t.Fatal(err)
		}
		desk.offers(t, ctx, tee, []string{irevPlan})
		desk.refusesPlan(t, ctx, inventory, userPolicyTeeOnlyText)
		if err := desk.view.Prompt(agent.Id().String(), irevGoal); err != nil {
			t.Fatal(err)
		}
		if turn := desk.turn(t, ctx, agent); turn.reason != sidecar.HarnessStopCheckFailed || !strings.Contains(turn.message, userPolicyTeeOnlyText) || turn.checks != 0 || userReviewRequests(t, companies.grok) != 2 {
			t.Fatalf("a run whose reviewer TEE only refuses ended %q %s with %d checks", turn.reason, turn.message, turn.checks)
		}
		// Auto takes a TEE model of another maker, and the sheet names it on both of her surfaces
		inbox := desk.open(t, "inbox", userPolicyTee)
		defer inbox.Close()
		raw, err = desk.view.ReviewerPreview("inbox", "", "auto")
		picked := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err).Auto
		if !slices.Contains(irevTeeOthers, picked) {
			t.Fatalf("under TEE only Auto picks %q, want one of %q", picked, irevTeeOthers)
		}
		desk.reviewer(t, ctx, "inbox", "auto", picked, "", irevTeeCost, "y")
		if err := path.second.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: picked}, Text: []string{irevPass},
			Usage: &sidecar.InferUsage{InputTokens: 120, OutputTokens: 30, ChargeNanoUsd: 40_000_000}}); err != nil {
			t.Fatal(err)
		}
		if err := inbox.Run().Taint(ctx, sidecar.RunTaintUntrustedData); err != nil {
			t.Fatal(err)
		}
		desk.judged(t, ctx, path, inbox, picked)
		history := path.second.model.Calls()
		if len(history) != 2 || path.second.model.Remaining() != 0 || history[1].Request.ToolChoice != "none" || len(history[1].Request.Tools) != 0 ||
			history[1].Request.RunId == nil || *history[1].Request.RunId != inbox.Run().Id() || !core.RunTainted(inbox.Run().Id()) {
			t.Fatal("the TEE reviewer of a tainted run lost its run, its taint or its limits")
		}
		qualification.checkpoint(t, world.World)

		team, ana, cleo := newUserModelPolicyTeam(t, ctx, world)
		world.ledger.allowNetwork(sidecar.Id(team.NetworkId))
		colleague := *companies
		colleague.name = "review-colleague"
		for _, issuer := range []*computetest.FakePlanIssuer{colleague.code, colleague.browser} {
			if err := issuer.AddPerson(colleague.name); err != nil {
				t.Fatal(err)
			}
		}
		userReviewDevice(t, ctx, world, cleo.Sidecar(), &colleague, newUserModelTeePath(t, ctx, world.clock))
		member := newUserReviewTerminal(t, ctx, directory, "cleo", cleo.Sidecar())
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelAp, userTeeProvider, sidecar.PlanIdGrok, sidecar.PlanIdChatGpt)
		member.refusesPlan(t, ctx, inventory, userPolicyFloorText)
		if userReviewRequests(t, companies.grok) != 2 || userReviewRequests(t, companies.chat) != 0 {
			t.Fatal("a run held to TEE models reached a plan")
		}
		requireUserDirectCalls(t, world, 0)
		finishUserReview(ctx, t, closing, "dana's laptop", desk.shown(), map[string]string{"a prompt": irevGoal, "an answer": irevTotal})
	}, closing.join)
}
