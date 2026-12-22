//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OVR-1 to OVR-5: a provider charges a direct call past the budget it was made under. The network pays the whole
// charge, the part past the budget is booked and shown on the call, open calls can pass a network's budgets by $5 at
// most, and its admins decide whether to keep using the provider.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The sentence OVR-1 pins, on the call and in ur compute charges.
const userOvrChargedText = "SayGM charged $2.00: $1.95 past build-helper's daily budget. It served deepseek-r2, not deepseek-v4.1-flash."

// Build-helper has $0.05 of its $5 day left when SayGM serves its call with a costlier model at $2.00. Dana's network is
// charged the $2.00, $1.95 of it past the budget, and the next call waits for her raise. Another agent with room calls
// on, and neither another model within its reservation nor an alias of the declared one asks her anything.
func TestE2eUserOvr1(t *testing.T) {
	runUserOvr(t, "OVR-1", defaultUserOvrSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-overrun")
		desk, networkId, funding := dana.desk, dana.networkId, world.settings.FundingNanoUsd
		sidecarId := desk.core().Identity().SidecarId
		agent := desk.open("build-helper", userOvrSaygmFlash)
		agentId := desk.billed(ctx, agent)

		// Today's earlier work at engy leaves $0.05.
		for range 5 {
			if done := desk.earlier(ctx, agentId, userOvrEngyEarlier, world.provider, userOvrServed("Built.", "", 100_000, 5_000)); done.err != nil {
				t.Fatalf("build-helper's earlier work: %v", done.err)
			}
		}
		spent := int64(5 * userOvrEarlierWorst)
		desk.checkBalance(ctx, "after the earlier work", funding-spent, 0)
		desk.checkPrints(ctx, []string{"$5.00 a day, $0.05 left  build-helper"}, "compute", "budget")

		// 1. The balance holds the declared model's worst case, and the day reserves its last $0.05.
		const task, answer = "Summarize the failing build.", "The linker ran out of memory."
		past := userOvrPast(answer)
		past.Stall = computetest.NewScriptedStall(0)
		defer past.Stall.Release()
		world.saygm.Script(past)
		desk.prompt(agent, task)
		awaitParStall(ctx, t, past.Stall, "build-helper's call")
		if hold := world.holdsOf(agentId, computeservice.ComputeProviderCodeSaygm, 1)[0]; hold.HoldNanoUsd != userOvrFlashWorst || hold.CostliestNanoUsd != userOvrR2Worst ||
			hold.CatalogId != "saygm-"+userOvrFlash {
			t.Errorf("the call holds %d of %s against %d, want the declared model's %d against %d", hold.HoldNanoUsd, hold.CatalogId, hold.CostliestNanoUsd, int64(userOvrFlashWorst), userOvrR2Worst)
		}
		desk.checkBalance(ctx, "while the call is open", funding-spent, userOvrFlashWorst)
		world.checkCounted(ctx, "while the call is open", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, spent, 5*userOvrCent)

		// 2. The receipt names the costlier model at $2.00: charged whole, $1.95 past the day.
		past.Stall.Release()
		desk.dismiss(ctx, agent, desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
		desk.settled(ctx)
		spent += userOvrPastCharge
		desk.checkBalance(ctx, "after the overrun", funding-spent, 0)
		for _, line := range []struct {
			subjectId sidecar.Id
			budget    string
		}{{agentId, computemodel.ComputeBudgetAgent}, {sidecarId, computemodel.ComputeBudgetCeiling}} {
			for _, period := range []computemodel.ComputeBudgetPeriod{computemodel.ComputeBudgetPeriodDay, computemodel.ComputeBudgetPeriodMonth} {
				world.checkCounted(ctx, "after the overrun", networkId, line.subjectId, line.budget, period, spent, 0)
			}
		}
		if texts := desk.charged(agent); !slices.Equal(texts, []string{userOvrChargedText}) {
			t.Errorf("the call's usage event reads %q, want %q", texts, userOvrChargedText)
		}
		desk.hears(ctx, "saygm")
		view, saygm := desk.overruns(ctx, "saygm")
		if len(view.Overruns) != 1 || !view.CanAnswer || !saygm.Open || saygm.State != "in_use" || saygm.Count != 1 || saygm.OverrunNanoUsd != 195*userOvrCent {
			t.Errorf("Dana's question about SayGM is %+v, answerable %t, over %d calls", saygm, view.CanAnswer, len(view.Overruns))
		}
		if served := userOvrMismatches(ctx, world, networkId); served != 1 {
			t.Errorf("%d calls were counted as served by another model, want the one", served)
		}

		// The charge is booked whole with what ran past and the model declared.
		world.book(ctx, networkId, 6)
		dana.checkBooked(ctx, agentId, spent)
		desk.checkPrints(ctx, []string{"inference  $2.00", "  " + userOvrChargedText, "agent build-helper"}, "compute", "charges")

		// 3. The next call is refused by the spent day, and the run offers the raise.
		desk.close(agent)
		agent = desk.open("build-helper", userOvrSaygmFlash, sidecar.HarnessToolComputeBalance, sidecar.AgentToolWorkPlan)
		if again := desk.billed(ctx, agent); again != agentId {
			t.Fatalf("build-helper's next session is billed to %s, not %s", again, agentId)
		}
		const next, nextAnswer = "Try the build again.", "It links with more memory."
		signed := world.signer.sign.Load()
		desk.prompt(agent, next)
		request := desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorInsufficientQuota, "the agent budget for the day ran out")
		if !slices.Contains(request.Options, sidecar.HarnessFailureRaiseBudget) {
			t.Fatalf("the run offers %q, and no raise", request.Options)
		}
		if world.signer.sign.Load() != signed || len(world.saygm.Calls()) != 1 {
			t.Error("a call past the spent day was signed or sent")
		}
		world.saygm.Script(userOvrAnswer(nextAnswer))
		desk.choose(request, sidecar.HarnessFailureRaiseBudget)
		requireUserPay4Raise(t, dana.answerOnPhone(ctx, desk.pendingApproval(ctx, agent, 1), agentId, "", sdk.SidecarDecisionApprove), agentId)
		desk.answered(ctx, agent, nextAnswer, userOvrSaygmFlash)
		desk.settled(ctx)
		spent += userOvrSmallCharge
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)
		world.checkCounted(ctx, "after the raise", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, spent, 0)
		desk.checkPrints(ctx, []string{"$10.00 a day, $3.05 left  build-helper"}, "compute", "budget")
		told := desk.askTool(ctx, agent, world.saygm, "How much may you still spend?", "balance", sidecar.HarnessToolComputeBalance, "{}", "Three dollars.")
		if !strings.Contains(told, "Your budget for the day: $10.00, $3.05 left.") || strings.Contains(told, "SayGM") {
			t.Errorf("compute_balance tells build-helper:\n%s", told)
		}
		desk.answered(ctx, agent, "Three dollars.", userOvrSaygmFlash)
		desk.settled(ctx)
		spent += 3 * userOvrSmallCharge
		if told := userOvrMcpBalance(ctx, t, desk.openMcp(ctx)); !strings.Contains(told, "can pay for remote models") || strings.Contains(told, "SayGM") {
			t.Errorf("compute_balance tells an agent over MCP: %s", told)
		}

		// 4. Another agent has room, and SayGM serves what was declared.
		const notes, notesAnswer = "Write the release notes.", "Two fixes and one feature."
		writer := desk.open("release-notes", userOvrSaygmFlash)
		writerId := desk.billed(ctx, writer)
		world.saygm.Script(userOvrAnswer(notesAnswer))
		desk.prompt(writer, notes)
		desk.answered(ctx, writer, notesAnswer, userOvrSaygmFlash)
		// Also, SayGM names another id of the declared model: the same model.
		const aliasAnswer = "The notes are short enough."
		alias := userOvrAnswer(aliasAnswer)
		alias.ServedModel = userOvrFlashAlias
		world.saygm.Script(alias)
		desk.prompt(writer, "Shorten the notes.")
		desk.answered(ctx, writer, aliasAnswer, userOvrSaygmFlash)
		desk.settled(ctx)
		spent += 2 * userOvrSmallCharge
		if texts := desk.charged(writer); len(texts) != 0 {
			t.Errorf("calls served as declared say %q", texts)
		}
		if served := userOvrMismatches(ctx, world, networkId); served != 1 {
			t.Errorf("an alias of the declared model counts as another model: %d in all", served)
		}

		// Also, another model at $0.03 stays within the reservation: shown and counted, with nothing asked.
		world.saygm.Script(userOvrServed("Longer notes.", userOvrR2, 500, 500))
		desk.prompt(writer, "Lengthen the notes.")
		desk.dismiss(ctx, writer, desk.failure(ctx, writer, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
		desk.settled(ctx)
		spent += 3 * userOvrCent
		const mismatchText = "SayGM charged $0.03. It served deepseek-r2, not deepseek-v4.1-flash."
		if texts := desk.charged(writer); !slices.Equal(texts, []string{mismatchText}) {
			t.Errorf("the other model's call says %q, want %q", texts, mismatchText)
		}
		if served := userOvrMismatches(ctx, world, networkId); served != 2 {
			t.Errorf("%d calls were counted as served by another model, want 2", served)
		}
		view, saygm = desk.overruns(ctx, "saygm")
		if len(view.Overruns) != 1 || saygm.Count != 1 || saygm.OverrunNanoUsd != 195*userOvrCent {
			t.Errorf("calls within their budgets changed Dana's question: %+v over %d calls", saygm, len(view.Overruns))
		}
		select {
		case provider := <-desk.heard:
			t.Errorf("a call within its budget woke Dana's laptop about %s", provider)
		default:
		}
		world.checkCounted(ctx, "after its calls", networkId, writerId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 2*userOvrSmallCharge+3*userOvrCent, 0)
		desk.checkBalance(ctx, "at the end", funding-spent, 0)
		world.book(ctx, networkId, 7)
		desk.checkPrints(ctx, []string{"  " + mismatchText, "  " + userOvrChargedText}, "compute", "charges")

		// Release-notes asks for more itself, and Dana answers it with ur approve on her phone.
		dana.raiseByTool(ctx, writerId)
		checkUserPayPrivacy(t, world.World, world.serviceLog, task, answer, next, nextAnswer, notes, notesAnswer, aliasAnswer)
	})
}

// The calls of the network the broker counted as served by another model than the one declared.
func userOvrMismatches(ctx context.Context, world *userOvrWorld, networkId sidecar.Id) int {
	world.t.Helper()
	rows, err := computemodel.ComputeDirectMismatchesOf(world.env, ctx, networkId)
	if err != nil {
		world.t.Fatal(err)
	}
	return len(rows)
}

// The charges, the spend view and the month's statement each count the overrun's $2.00 whole, of spent in all.
func (self *userOvrDana) checkBooked(ctx context.Context, agentId sidecar.Id, spent int64) {
	t := self.t
	t.Helper()
	compute := self.desk.app.Compute()
	answer, err := compute.Charges("")
	charges := userOvrDecode[sidecar.ComputeChargesView](t, "Dana's charges", answer, err)
	total, past := int64(0), []*sidecar.ComputeChargeRow{}
	for _, row := range charges.Charges {
		total += row.Charge.AmountNanoUsd
		if row.Charge.AbsorbedNanoUsd != 0 {
			t.Errorf("URnetwork absorbed %d of a charge", row.Charge.AbsorbedNanoUsd)
		}
		if row.Charge.OverrunNanoUsd != 0 {
			past = append(past, row.Charge)
		}
	}
	if total != spent || len(past) != 1 {
		t.Fatalf("Dana's charges add to %d with %d past a budget, want %d and one", total, len(past), spent)
	}
	if charge := past[0]; charge.AmountNanoUsd != userOvrPastCharge || charge.OverrunNanoUsd != 195*userOvrCent || charge.BindingBudget != "agent_day" ||
		charge.CatalogId != "saygm-"+userOvrR2 || charge.DeclaredId != "saygm-"+userOvrFlash || charge.AgentId == nil || *charge.AgentId != agentId {
		t.Errorf("the booked overrun is %+v", charge)
	}
	for _, by := range []sidecar.ComputeSpendBy{sidecar.ComputeSpendByModel, sidecar.ComputeSpendByAgent} {
		answer, err := compute.Spend(`{"by":"` + string(by) + `"}`)
		spend := userOvrDecode[sidecar.ComputeSpendView](t, "Dana's spend by "+string(by), answer, err)
		if spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != spent || spend.HeldNanoUsd != 0 {
			t.Errorf("Dana's spend by %s totals %+v, want %d", by, spend.AllTotal, spent)
		}
	}
	answer, err = compute.Statement(`{"month":"` + self.computeLedgerWorld.clock.Now().UTC().Format("2006-01") + `"}`)
	statement := userOvrDecode[sidecar.ComputeStatementView](t, "Dana's statement", answer, err)
	total, overrun := int64(0), int64(0)
	for _, row := range statement.Rows {
		total += row.Row.AmountNanoUsd
		if row.Row.CatalogId == "saygm-"+userOvrR2 {
			overrun += row.Row.AmountNanoUsd
		}
	}
	if total != spent || overrun != userOvrPastCharge {
		t.Errorf("Dana's statement adds to %d with %d of the served model, want %d and %d", total, overrun, spent, int64(userOvrPastCharge))
	}
}

// An agent asks for a raise with its own tool, and Dana approves it with ur approve at her phone's terminal.
func (self *userOvrDana) raiseByTool(ctx context.Context, agentId sidecar.Id) {
	t := self.t
	t.Helper()
	agent := self.desk.open("release-notes", userOvrSaygmFlash, sidecar.HarnessToolComputeBudgetRaise, sidecar.AgentToolWorkPlan)
	saygm := self.sellers[0].provider
	if told := self.desk.askTool(ctx, agent, saygm, "Ask me for a larger budget.", "raise", sidecar.HarnessToolComputeBudgetRaise,
		`{"period":"day","amount_usd":10,"reason":"Finish the release notes"}`, "I have asked."); !strings.Contains(told, programParkedAnswer) {
		t.Fatalf("release-notes' raise did not wait for Dana:\n%s", told)
	}
	self.desk.answered(ctx, agent, "I have asked.", userOvrSaygmFlash)
	approvalId := self.desk.pendingApproval(ctx, agent, 1)
	stored, _ := self.approval.review(ctx, approvalId)
	requireUserPay4Raise(t, stored.Action, agentId)
	terminal, _ := safeDeskDaemon(ctx, t, self.desk.world.executable, self.phone.device.Sidecar())
	if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "approve", approvalId.String())); err == nil {
		t.Fatalf("ur approve raised a budget with nobody at a terminal: %s", output)
	}
	saygm.Script(userOvrAnswer("Thank you."))
	terminal.confirm(t, ctx, "approve it?", "approve", approvalId.String())
	self.approval.deliver(ctx)
	self.desk.answered(ctx, agent, "Thank you.", userOvrSaygmFlash)
	self.desk.settled(ctx)
	requireComputeBudgetRaiseCount(ctx, t, self.env, self.networkId, 2)
	self.desk.checkPrints(ctx, []string{"$10.00 a day, $9.97 left  release-notes"}, "compute", "budget")
}

// Also, the day rolls over: a budget the broker charged past its cap refuses until midnight UTC, and the new day starts
// at zero.
func TestE2eUserOvr1Midnight(t *testing.T) {
	runUserOvr(t, "OVR-1", defaultUserOvrSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-overrun-midnight")
		desk, networkId := dana.desk, dana.networkId
		agent := desk.open("build-helper", userOvrSaygmFlash)
		agentId := desk.billed(ctx, agent)
		// Build-helper did today's earlier work on Dana's other computer, which her laptop does not count.
		dana.spend(ctx, agentId, 495*userOvrCent)
		world.saygm.Script(userOvrPast("The linker ran out of memory."))
		desk.prompt(agent, "Summarize the failing build.")
		desk.dismiss(ctx, agent, desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
		desk.settled(ctx)
		world.checkCounted(ctx, "after the overrun", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 695*userOvrCent, 0)
		desk.close(agent)
		agent = desk.open("build-helper", userOvrSaygmFlash)
		desk.prompt(agent, "Try the build again.")
		desk.dismiss(ctx, agent, desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorInsufficientQuota, "the agent budget for the day ran out"))
		if calls := len(world.saygm.Calls()); calls != 1 {
			t.Fatalf("SayGM served %d calls past the spent day", calls)
		}

		world.advanceTo(world.computeLedgerWorld.clock.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1))
		world.checkCounted(ctx, "at midnight", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 0, 0)
		const answer = "It links with more memory."
		world.saygm.Script(userOvrAnswer(answer))
		desk.prompt(agent, "Try the build once more.")
		desk.answered(ctx, agent, answer, userOvrSaygmFlash)
		desk.settled(ctx)
		world.checkCounted(ctx, "in the new day", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, userOvrSmallCharge, 0)
		desk.checkBalance(ctx, "in the new day", world.settings.FundingNanoUsd-695*userOvrCent-userOvrSmallCharge, 0)
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 0)
	})
}
