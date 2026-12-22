//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OVR-1 to OVR-5: a provider charges a direct call past the budget it was made under. The network pays the whole
// charge, the part past the budget is booked and shown on the call, open calls can pass a network's budgets by $5 at
// most, and its admins decide whether to keep using the provider.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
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

// One of the five agents of OVR-2, with the runs it has had.
type userOvrHand struct {
	agent sidecar.HarnessAgent
	id    sidecar.Id
	runs  int
}

// Prompts hands at once, and waits until the broker has admitted two of them, whose answers SayGM holds, and refused
// the rest. Gives the two and the rest. The release lets SayGM serve both with the costlier model at $3.00.
func (self *userOvrDana) atOnce(ctx context.Context, hands []*userOvrHand, prompt string) (admitted, refused []*userOvrHand, release func()) {
	t, world := self.t, self.desk.world
	t.Helper()
	stalls := []*computetest.ScriptedStall{}
	for range 2 {
		turn := userOvrServed("Served.", userOvrR2, 100_000, 25_000)
		turn.Stall = computetest.NewScriptedStall(0)
		stalls = append(stalls, turn.Stall)
		world.saygm.Script(turn)
	}
	held := func(hand *userOvrHand) int {
		world.ledger.stateLock.Lock()
		defer world.ledger.stateLock.Unlock()
		count := 0
		for _, hold := range world.ledger.holds {
			if hold.AgentId != nil && *hold.AgentId == hand.id && hold.Provider == computeservice.ComputeProviderCodeSaygm {
				count++
			}
		}
		return count
	}
	before := make([]int, len(hands))
	for index, hand := range hands {
		before[index] = held(hand)
	}
	signed, called := world.signer.sign.Load(), len(world.saygm.Calls())
	for _, hand := range hands {
		self.desk.prompt(hand.agent, prompt)
		hand.runs++
	}
	for _, stall := range stalls {
		awaitParStall(ctx, t, stall, "one of the two admitted calls")
	}
	for index, hand := range hands {
		if held(hand) == before[index] {
			refused = append(refused, hand)
		} else {
			admitted = append(admitted, hand)
		}
	}
	if len(admitted) != 2 {
		t.Fatalf("the broker admitted %d of %d calls made at once, want 2", len(admitted), len(hands))
	}
	for _, hand := range refused {
		self.desk.ended(ctx, hand.agent, hand.runs, "open holds stand in the way")
	}
	if more, sent := world.signer.sign.Load()-signed, len(world.saygm.Calls())-called; more != 2 || sent != 2 {
		t.Errorf("%d calls were signed and %d sent of %d made at once, want 2", more, sent, len(hands))
	}
	for _, hand := range admitted {
		world.checkCounted(ctx, "while its call is open", self.networkId, hand.id, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 450*userOvrCent, 50*userOvrCent)
	}
	self.checkOpen(ctx, "while two calls are open", 2)
	return admitted, refused, func() {
		for _, stall := range stalls {
			stall.Release()
		}
	}
}

// The network's open direct calls are count, each with $2.50 its provider could charge past its budget's room.
func (self *userOvrDana) checkOpen(ctx context.Context, label string, count int64) {
	t := self.t
	t.Helper()
	open, err := computemodel.ComputeDirectExposureRead(self.env, ctx, self.networkId)
	if err != nil {
		t.Fatal(err)
	}
	if open.ShortfallNanoUsd != count*250*userOvrCent || open.ExposureNanoUsd != count*(userOvrR2Worst-userOvrFlashWorst) {
		t.Errorf("%s: the open calls may pass the budgets by %d and their holds by %d, want %d calls'", label, open.ShortfallNanoUsd, open.ExposureNanoUsd, count)
	}
}

// Five agents with $0.50 left each call at once. The two whose shortfalls fit in $5 are signed and charged $3.00 each,
// so $5 passes the network's budgets and its balance falls to -$1. Local work, a file and a page go on, remote calls and
// searches wait for the top-up, and then the other agents go on two at a time.
func TestE2eUserOvr2(t *testing.T) {
	settings := defaultUserOvrSettings()
	// what the agents' earlier work leaves of it is the $5 the case starts with
	settings.FundingNanoUsd, settings.Search = 2750*userOvrCent, true
	runUserOvr(t, "OVR-2", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-exposure")
		desk, networkId := dana.desk, dana.networkId
		hands := []*userOvrHand{}
		for _, name := range []string{"harbor", "lantern", "meadow", "orchard", "quarry"} {
			agent := desk.open(name, userOvrSaygmFlash)
			hand := &userOvrHand{agent: agent, id: desk.billed(ctx, agent)}
			// the agent's work of the day on Dana's other computer
			dana.spend(ctx, hand.id, 450*userOvrCent)
			hands = append(hands, hand)
		}
		desk.checkBalance(ctx, "before the calls", 500*userOvrCent, 0)

		// 1. Two reservations of $0.50 fit, and the other three calls are refused before they are signed.
		const ask = "Check the tide table."
		admitted, waiting, release := dana.atOnce(ctx, hands, ask)
		defer release()
		desk.checkBalance(ctx, "while two calls are open", 500*userOvrCent, 2*userOvrFlashWorst)
		refusals := world.refusedAuthorizations()
		if len(refusals) == 0 || slices.ContainsFunc(refusals, func(refusal string) bool { return !strings.Contains(refusal, sidecar.InferQuotaReasonHeld) }) {
			t.Errorf("the broker refused the other calls with %q, want held alone", refusals)
		}

		// Also, the broker restarts between the holds and the settlements.
		world.restartBroker(ctx)
		world.awaitCaller(ctx, dana.laptop.device)
		dana.checkOpen(ctx, "after the restart", 2)

		// 2. Both settle at $3.00.
		release()
		dana.failed(ctx, admitted)
		dana.checkOpen(ctx, "after the charges", 0)
		desk.checkBalance(ctx, "after the charges", -computeLedgerCredit, 0)
		for _, hand := range admitted {
			world.checkCounted(ctx, "after its charge", networkId, hand.id, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 750*userOvrCent, 0)
			if texts := desk.charged(hand.agent); !slices.Equal(texts, []string{"SayGM charged $3.00: $2.50 past " + hand.agent.Name() + "'s daily budget. It served deepseek-r2, not deepseek-v4.1-flash."}) {
				t.Errorf("%s's call says %q", hand.agent.Name(), texts)
			}
		}
		for _, hand := range waiting {
			world.checkCounted(ctx, "after the others' charges", networkId, hand.id, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 450*userOvrCent, 0)
		}
		// Two overruns unanswered pause SayGM, so Dana answers before she goes on.
		if _, saygm := desk.overruns(ctx, "saygm"); saygm.State != "paused" || saygm.Count != 2 || saygm.OverrunNanoUsd != 500*userOvrCent {
			t.Errorf("Dana's question about SayGM is %+v, want two overruns of $5.00 together", saygm)
		}
		desk.answer(ctx, "saygm", "keep")

		// 3. The balance stands $1 below zero: what costs nothing goes on, and the rest is refused by name.
		dana.checkPastZero(ctx, waiting[0])

		// 4. The top-up repays the $1 first, and the other agents go on two at a time.
		if credited, err := computeledger.ComputeCreditLot(world.env, ctx, world.computeLedgerWorld.settings, &computeledger.ComputeCreditRequest{
			NetworkId: networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketStripe,
			MarketRef: "pi_overrun_" + networkId.String(), AmountNanoUsd: 1000 * userOvrCent,
		}); err != nil || !credited.Credited || !credited.Projected {
			t.Fatalf("Dana's top-up: %+v, %v", credited, err)
		}
		desk.checkBalance(ctx, "after the top-up", 900*userOvrCent, 0)
		const again = "Check the tide table again."
		admitted, last, release := dana.atOnce(ctx, waiting, again)
		defer release()
		release()
		dana.failed(ctx, admitted)
		desk.checkBalance(ctx, "after two more", 300*userOvrCent, 0)
		world.saygm.Script(userOvrServed("Served.", userOvrR2, 100_000, 25_000))
		for _, hand := range last {
			desk.prompt(hand.agent, again)
			hand.runs++
		}
		dana.failed(ctx, last)
		desk.checkBalance(ctx, "at the end", 0, 0)
		dana.checkOpen(ctx, "at the end", 0)

		// Every charge is the network's, whole.
		world.book(ctx, networkId, 10)
		dana.checkOwed(ctx, len(hands))
		checkUserPayPrivacy(t, world.World, world.serviceLog, ask, again, userOvrShelf, userOvrGuide)
	})
}

// Each hand's call was served by another model, which ends its run.
func (self *userOvrDana) failed(ctx context.Context, hands []*userOvrHand) {
	self.t.Helper()
	for _, hand := range hands {
		self.desk.dismiss(ctx, hand.agent, self.desk.failure(ctx, hand.agent, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
	}
	self.desk.settled(ctx)
}

const (
	// What Dana's file and the page say, which only her own local model reads.
	userOvrShelf = "The lantern oil stands on the lowest shelf."
	userOvrGuide = "The harbor walk starts at the old crane."
)

// With the balance below zero, hand's remote call is refused, and an agent on a local model reads a file and a page and
// is refused a search.
func (self *userOvrDana) checkPastZero(ctx context.Context, hand *userOvrHand) {
	t, desk, world := self.t, self.desk, self.desk.world
	t.Helper()
	signed, called := world.signer.sign.Load(), len(world.saygm.Calls())
	desk.prompt(hand.agent, "Check the tide table now.")
	hand.runs++
	request := desk.failure(ctx, hand.agent, userOvrSaygmFlash, sidecar.InferErrorInsufficientQuota, "the broker refused the hold: "+sidecar.InferQuotaReasonBalance)
	if !slices.Contains(request.Options, sidecar.HarnessFailureAddCredit) || !slices.Contains(request.Options, sidecar.HarnessFailureLocal) {
		t.Errorf("past zero the run offers %q", request.Options)
	}
	desk.dismiss(ctx, hand.agent, request)
	if world.signer.sign.Load() != signed || len(world.saygm.Calls()) != called {
		t.Error("a call past zero was signed or sent")
	}
	world.reviewSuspensions(ctx)
	desk.checkPrints(ctx, []string{"balance    -$1.00", "state      " + string(sidecar.ComputeAccountStateSuspended)}, "compute", "status")
	if told := userOvrMcpBalance(ctx, t, desk.openMcp(ctx)); !strings.Contains(told, "cannot pay for remote models or web searches") || strings.Contains(told, "SayGM") {
		t.Errorf("compute_balance tells an agent over MCP: %s", told)
	}

	web, err := computetest.NewFakeWeb(nil, "harbor-guide")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(web.Close)
	if !web.SetPage(userHumanSiteHost, "/guide", &computetest.FakeWebPage{ContentType: "text/html; charset=utf-8",
		Body: []byte("<!doctype html><title>Harbor</title><p>" + userOvrGuide + "</p>")}) {
		t.Fatal("the stand-in web took no page")
	}
	if err := sidecar.InstallWebFetchOutsideForTest(desk.core(), web.RootCAs(), func(context.Context) (sidecar.FetchSession, error) {
		return &userHumanWebSession{web: web}, nil
	}); err != nil {
		t.Fatal(err)
	}
	const task, answer = "Read my shelf notes and the harbor guide, then search for the lighting hour.", "The notes and the guide are read. Search is out of credit."
	if err := os.WriteFile(filepath.Join(checkUserBotFileWorkspace(t, desk.folders, true), "shelf.txt"), []byte(userOvrShelf+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keeper := desk.open("keeper", "local-par-off", "read", sidecar.WebFetchToolName, sidecar.WebSearchToolName)
	world.local.script(t, task,
		parCalls(parCall(t, "shelf", "read", map[string]any{"path": "shelf.txt"})),
		parCalls(parCall(t, "guide", sidecar.WebFetchToolName, map[string]any{"url": "https://" + userHumanSiteHost + "/guide"})),
		parCalls(parCall(t, "search", sidecar.WebSearchToolName, map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}})),
		parSays(answer))
	desk.prompt(keeper, task)
	desk.answered(ctx, keeper, answer, "local-par-off")
	for id, words := range map[string]string{"shelf": userOvrShelf, "guide": userOvrGuide, "search": userPay3RanOut} {
		if told := desk.told(ctx, keeper, id); !strings.Contains(told, words) {
			t.Errorf("past zero %s told the local model %s, want %q", id, told, words)
		}
	}
	if paid := len(world.payer.parallel.Settlements()); paid != 0 {
		t.Errorf("a refused search was paid %d times", paid)
	}
	desk.checkBalance(ctx, "after the local work", -computeLedgerCredit, 0)
}

// The network's charges are its agents' earlier work and one call of each at $3.00, $2.50 of it past a budget, with
// nothing absorbed. The spend view and ur compute charges say the same.
func (self *userOvrDana) checkOwed(ctx context.Context, agents int) {
	t := self.t
	t.Helper()
	compute := self.desk.app.Compute()
	answer, err := compute.Charges("")
	charges := userOvrDecode[sidecar.ComputeChargesView](t, "Dana's charges", answer, err)
	total, past := int64(0), int64(0)
	for _, row := range charges.Charges {
		total += row.Charge.AmountNanoUsd
		past += row.Charge.OverrunNanoUsd
		if row.Charge.AbsorbedNanoUsd != 0 {
			t.Errorf("URnetwork absorbed %d of a charge", row.Charge.AbsorbedNanoUsd)
		}
	}
	if want := int64(agents) * 750 * userOvrCent; total != want || past != int64(agents)*250*userOvrCent || len(charges.Charges) != 2*agents {
		t.Errorf("Dana's %d charges add to %d with %d past her budgets, want %d", len(charges.Charges), total, past, want)
	}
	answer, err = compute.Spend(`{"by":"agent"}`)
	if spend := userOvrDecode[sidecar.ComputeSpendView](t, "Dana's spend", answer, err); spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != total || spend.HeldNanoUsd != 0 {
		t.Errorf("Dana's spend totals %+v, want %d", spend.AllTotal, total)
	}
	self.desk.checkPrints(ctx, []string{"SayGM charged $3.00: $2.50 past harbor's daily budget. It served deepseek-r2, not deepseek-v4.1-flash."}, "compute", "charges")
}

// Also, a TEE call and a search are never charged past their holds: each is held at the most it may cost, and a TEE
// provider's record of more tokens than its model takes is no charge.
func TestE2eUserOvr2Holds(t *testing.T) {
	settings := defaultUserOvrSettings()
	settings.Tee, settings.Search = true, true
	runUserOvr(t, "OVR-2", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-holds")
		desk, funding := dana.desk, world.settings.FundingNanoUsd
		sealed := desk.open("sealed", teeWorldModel)
		sealedId := desk.billed(ctx, sealed)
		const ask, answer = "Which wick burns longest?", "The braided one."
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		// the whole window in and the longest answer out, which is all the hold covers
		tee := world.tee.teeSettings
		hold := tee.ContextWindow*tee.InputMicroUsdPerMillion/1_000 + tee.MaxOutput*tee.OutputMicroUsdPerMillion/1_000
		if err := world.tee.chutes.Script(&computetest.FakeTeeTurn{Text: answer, Stall: stall,
			Usage: &computetest.FakeInferenceUsage{InputTokens: uint64(tee.ContextWindow), OutputTokens: uint64(tee.MaxOutput)}}); err != nil {
			t.Fatal(err)
		}
		desk.prompt(sealed, ask)
		awaitParStall(ctx, t, stall, "the sealed call")
		desk.checkBalance(ctx, "while the TEE call is open", funding, hold)
		stall.Release()
		desk.answered(ctx, sealed, answer, teeWorldModel)
		world.tee.recoverCharges(ctx)
		desk.checkBalance(ctx, "after the TEE call", funding-hold, 0)
		world.checkCounted(ctx, "after its call", dana.networkId, sealedId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, hold, 0)

		finder := desk.open("finder", "local-par-off", sidecar.WebSearchToolName)
		const task, found = "Find the lighting hour.", "At a quarter past nine."
		world.local.script(t, task,
			parCalls(parCall(t, "hour", sidecar.WebSearchToolName, map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}})),
			parSays(found))
		world.payer.parallel.Script(userTool1Results())
		desk.prompt(finder, task)
		desk.answered(ctx, finder, found, "local-par-off")
		if told := desk.told(ctx, finder, "hour"); !strings.Contains(told, userTool1Excerpt) {
			t.Errorf("the search told the local model %s", told)
		}
		world.payer.requirePaid(ctx, 1)
		world.payer.settle(ctx, 1)
		userRecoveryWait(ctx, t, "the search's charge", func() (bool, error) {
			balance, err := world.client(dana.laptop.device).Balance(ctx)
			return err == nil && balance.HeldNanoUsd == 0, err
		})
		desk.checkBalance(ctx, "after the search", funding-hold-userPay7SearchPrice, 0)

		world.book(ctx, dana.networkId, 2)
		listed, err := desk.app.Compute().Charges("")
		charges := userOvrDecode[sidecar.ComputeChargesView](t, "Dana's charges", listed, err)
		for _, row := range charges.Charges {
			if row.Charge.OverrunNanoUsd != 0 || row.Charge.AbsorbedNanoUsd != 0 {
				t.Errorf("a %s charge ran past its hold: %+v", row.Charge.Kind, row.Charge)
			}
		}
		if view, _ := desk.overruns(ctx, "saygm"); len(charges.Charges) != 2 || len(view.Overruns) != 0 {
			t.Errorf("Dana has %d charges and %d overruns, want 2 and none", len(charges.Charges), len(view.Overruns))
		}

		// A provider that records more than the model's bounds is not believed: nothing is charged, and the hold stands
		// until its record is put right.
		if err := world.tee.chutes.Script(&computetest.FakeTeeTurn{Text: answer, Usage: &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 250},
			RecordedUsage: &computetest.FakeInferenceUsage{InputTokens: 10 * uint64(tee.ContextWindow), OutputTokens: 10 * uint64(tee.MaxOutput)}}); err != nil {
			t.Fatal(err)
		}
		callDirect(ctx, dana.laptop, teeWorldRequest(ask))
		if calls := len(world.tee.chutes.Calls()); calls != 2 {
			t.Fatalf("Chutes served %d calls, want 2", calls)
		}
		bound := world.tee.authority.Bound()
		if err := world.engine.RecoverTeeCharge(ctx, bound[len(bound)-1].OpKey); err == nil {
			t.Error("the broker settled a record of more tokens than the model takes")
		}
		desk.checkBalance(ctx, "after the record past the model's bounds", funding-hold-userPay7SearchPrice, hold)
	})
}
