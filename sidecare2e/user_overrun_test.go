//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OVR-1 to OVR-5: a provider charges a direct call past the budget it was made under. The network pays the whole
// charge, the part past the budget is booked and shown on the call, open calls can pass a network's budgets by $5 at
// most, and its admins decide whether to keep using the provider.
package sidecare2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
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
			period    computemodel.ComputeBudgetPeriod
		}{
			{agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay},
			{agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodMonth},
			// a device's ceiling is a day's alone
			{sidecarId, computemodel.ComputeBudgetCeiling, computemodel.ComputeBudgetPeriodDay},
		} {
			world.checkCounted(ctx, "after the overrun", networkId, line.subjectId, line.budget, line.period, spent, 0)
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
		desk.close(writer)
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
		self.desk.ended(ctx, hand.agent, hand.runs, "the broker refused the hold: "+sidecar.InferQuotaReasonHeld)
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
		// credits are on sale to a network something may charge
		computeledger.RegisterComputeSpendableService("ovr-2-"+networkId.String(), computeLedgerStripeBuyer{networkId: networkId})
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
	folders := desk.workspaces()
	keeper := desk.open("keeper", "local-par-off", "read", sidecar.WebFetchToolName, sidecar.WebSearchToolName)
	opened := slices.DeleteFunc(desk.workspaces(), func(folder string) bool { return slices.Contains(folders, folder) })
	if len(opened) != 1 {
		t.Fatalf("keeper opened the folders %q, want one", opened)
	}
	if err := os.WriteFile(filepath.Join(opened[0], "shelf.txt"), []byte(userOvrShelf+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
		// the broker charges what the provider records; an answer that said the same would have the agent sum its session up
		if err := world.tee.chutes.Script(&computetest.FakeTeeTurn{Text: answer, Stall: stall, Usage: &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 250},
			RecordedUsage: &computetest.FakeInferenceUsage{InputTokens: uint64(tee.ContextWindow), OutputTokens: uint64(tee.MaxOutput)}}); err != nil {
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

// Build-helper's call at SayGM is charged $1.95 past its day. Acme's question wakes Cleo's devices and those of Ana, Ben
// and Dee alone, and each says what its person may read: the admins are asked, and Cleo reads that they were. No agent,
// tagged device, member or process under a harness sees or answers the question. A second overrun adds to it, and Ben's
// Keep using, in his console, closes it for everyone.
func TestE2eUserOvr3(t *testing.T) {
	runUserOvr(t, "OVR-3", defaultUserOvrSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme", &userOvrTeamSettings{Admins: true, Bystander: true, MemberPhone: true, RunnerTag: "ci"})
		ana, ben, dee, cleo := acme.ana, acme.ben, acme.dee, acme.cleo
		agent, agentId := cleo.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, 5*userOvrCent)

		// 1. The wake reaches the devices of Cleo and of the three who may answer, and no other.
		woken := userOvrWakes(ctx, t, append(slices.Concat(ana.devices(), cleo.devices()), ben.caller.device, dee.caller.device)...)
		spared := userOvrWakes(ctx, t, acme.finn, acme.runner)
		checkWakes := func(count int) {
			t.Helper()
			for _, watch := range woken {
				watch.requireHints(ctx, t, count)
			}
			for _, watch := range spared {
				watch.requireHints(ctx, t, 0)
			}
		}
		const task = "Summarize the failing build."
		cleo.overrun(ctx, agent, task)
		checkWakes(1)
		for _, screen := range acme.screens() {
			screen.hears(ctx, "saygm")
		}
		acme.checkQuestion(ctx, "after the overrun", "saygm", "in_use", true, 1, 195*userOvrCent)

		// 2. What Ana's phone writes its notification and its card from: $2.00 for a call that had $0.05 left, the models,
		// and both answers.
		past := &sidecar.ComputeOverrunItem{AgentId: &agentId, MemberId: &cleo.member.MemberId, Provider: 3, ProviderSlug: "saygm",
			CatalogId: "saygm-" + userOvrR2, DeclaredId: "saygm-" + userOvrFlash, BindingBudget: "agent_day",
			AmountNanoUsd: userOvrPastCharge, OverrunNanoUsd: 195 * userOvrCent}
		for _, person := range []*userOvrPerson{ana, ben, dee} {
			for _, screen := range person.screens() {
				screen.checkOverrun(ctx, past, "agent of "+cleo.member.Email)
			}
		}
		if _, saygm := ana.phone.overruns(ctx, "saygm"); !saygm.StopPreview.Complete("saygm") {
			t.Errorf("Ana's phone can't offer Stop using: %+v", saygm.StopPreview)
		}
		shown := ana.checkPrints(ctx, []string{"SayGM (saygm)  in use", "$2.00 charged for agent of " + cleo.member.Email + ", $1.95 past the reservation",
			"served saygm-" + userOvrR2 + ", declared saygm-" + userOvrFlash, "Keep using SayGM? Choose keep or stop."}, "compute", "providers")
		if strings.Contains(shown, "ecommend") {
			t.Errorf("ur recommends an answer:\n%s", shown)
		}
		const line = "SayGM charged past a budget: ur compute providers"
		ana.checkPrints(ctx, []string{line}, "status")

		// 3. Cleo reads her own overrun, and that her network's admins were asked, with nothing to choose.
		for _, screen := range cleo.screens() {
			screen.checkOverrun(ctx, past, "build-helper")
			if err := screen.compute.AnswerOverrun("saygm", "keep"); err == nil {
				t.Errorf("%s answered the question", screen.name)
			}
		}
		shown = cleo.checkPrints(ctx, []string{"$2.00 charged for build-helper, $1.95 past the reservation",
			"Your network's admins were asked whether to keep using SayGM."}, "compute", "providers")
		if strings.Contains(shown, "Choose keep or stop") {
			t.Errorf("Cleo is offered a choice:\n%s", shown)
		}
		if shown := cleo.checkPrints(ctx, nil, "status"); strings.Contains(shown, "SayGM") {
			t.Errorf("ur status asks Cleo for an answer:\n%s", shown)
		}
		// Another member reads that the question stands, and nothing of whose call it was or what it cost.
		finn := &userOvrScreen{t: t, name: "Finn's laptop", compute: acme.app(acme.finn)}
		if view, saygm := finn.overruns(ctx, "saygm"); view.CanAnswer || len(view.Overruns) != 0 || !saygm.Open || saygm.Count != 0 || saygm.OverrunNanoUsd != 0 {
			t.Errorf("Finn reads %d overruns and %+v, answerable %t", len(view.Overruns), saygm, view.CanAnswer)
		}

		// 4. No agent, tagged device, member or process under a harness sees the question, or answers it.
		revision := acme.question(ctx, 1, true).Revision
		cleo.close(agent)
		helper := cleo.open("build-helper", "local-par-off", sidecar.HarnessToolComputeBalance, sidecar.AgentToolWorkPlan)
		const ask, said = "How much may you still spend today?", "Nothing until tomorrow."
		world.local.script(t, ask, parPlans(t, "Read the balance"), parCalls(parCall(t, "balance", sidecar.HarnessToolComputeBalance, map[string]any{})), parSays(said))
		cleo.prompt(helper, ask)
		cleo.answered(ctx, helper, said, "local-par-off")
		for reader, told := range map[string]string{
			"build-helper": cleo.told(ctx, helper, "balance"), "an agent over MCP on Ana's laptop": userOvrMcpBalance(ctx, t, ana.openMcp(ctx)),
		} {
			if strings.Contains(told, "SayGM") || strings.Contains(told, "saygm") {
				t.Errorf("compute_balance tells %s of the question: %s", reader, told)
			}
		}
		if answer, err := acme.app(acme.runner).Overruns(""); err == nil {
			t.Errorf("the runner's agent reads the question: %s", answer)
		}
		if status, body := acme.callOverruns(ctx, acme.runner, http.MethodGet, nil); status != http.StatusForbidden {
			t.Errorf("api answered the runner's read with %d %s", status, body)
		}
		for _, device := range []*sidecart3.T3Device{acme.runner, acme.finn, cleo.caller.device} {
			acme.checkAnswerRefused(ctx, device, revision)
		}
		cleo.refusedAtTerminal(ctx, "refresh model providers", "compute", "providers", "keep", "saygm")
		if output, err := ana.ur(ctx, "compute", "providers", "keep", "saygm"); err == nil {
			t.Errorf("ur answered for Ana with nobody at a terminal: %s", output)
		}
		ana.refusedUnderClaude(ctx)
		if question := acme.question(ctx, 1, true); question.Revision != revision || question.Paused {
			t.Errorf("a refused answer changed the question: %+v", question)
		}

		// 5. Ben's console asks him too. Cleo's other agent runs past its day, which adds to the same question.
		console := ben.console(ctx, "ben-notes")
		console.await(ctx, t, "what SayGM charged", func(screen *userPar12Screen) bool {
			return userOvrShows(screen, "SayGM charged past a budget: $2.00, $1.95 past agent of "+cleo.member.Email+"'s daily budget. Keep using SayGM?") &&
				userOvrShows(screen, "Stop using") && !userOvrShows(screen, "ecommend")
		})
		console.press(t, userPar12Escape)
		console.await(ctx, t, "the question still waiting", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Needs you 1]") })
		console.leave(ctx, t)
		tester, _ := cleo.openWithLeft(ctx, "test-runner", userOvrSaygmFlash, 5*userOvrCent)
		const again = "Run the failing test."
		cleo.overrun(ctx, tester, again)
		checkWakes(2)
		for _, screen := range acme.screens() {
			screen.hears(ctx, "saygm")
		}
		acme.question(ctx, 2, true)
		acme.checkQuestion(ctx, "after the second overrun", "saygm", "paused", true, 2, 390*userOvrCent)
		console = ben.console(ctx, "ben-notes")
		console.await(ctx, t, "the second overrun", func(screen *userPar12Screen) bool {
			return userOvrShows(screen, "SayGM is paused for your network. It charged past a budget again before anyone answered. Keep using SayGM?") &&
				screen.holds("› Keep using")
		})
		console.press(t, userPar12Enter)
		console.await(ctx, t, "the question gone", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && !screen.holds("[Needs you") })
		console.leave(ctx, t)
		// Ana's phone still shows the question Ben has answered, and her tap on it changes nothing.
		if err := ana.phone.compute.AnswerOverrun("saygm", "stop"); err == nil {
			t.Error("Ana's phone answered a question Ben had answered already")
		}
		acme.checkQuestion(ctx, "after Ben's answer", "saygm", "kept", false, 2, 390*userOvrCent)
		answered := acme.question(ctx, 2, false)
		if answered.Answer != "keep" || answered.SidecarId == nil || *answered.SidecarId != ben.core().Identity().SidecarId || answered.Revision != revision+2 {
			t.Errorf("the question holds the answer %+v, want Ben's Keep using", answered)
		}
		if shown := ana.checkPrints(ctx, nil, "status"); strings.Contains(shown, "SayGM") {
			t.Errorf("ur status still asks Ana:\n%s", shown)
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, task, again, ask, said, "The linker ran out of memory.")
	})
}

// Also, in her own network Dana is asked, about a budget that is her own, and answers at her terminal. SayGM kept tells
// her of its overruns once a day and never asks or pauses again (D-OVR-7).
func TestE2eUserOvr3Personal(t *testing.T) {
	runUserOvr(t, "OVR-3", defaultUserOvrSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-asked")
		desk, memberId := dana.desk, dana.laptop.device.MemberId
		woken := userOvrWakes(ctx, t, dana.laptop.device, dana.phone.device)
		checkWakes := func(label string, count int) {
			t.Helper()
			t.Log(label)
			for _, watch := range woken {
				watch.requireHints(ctx, t, count)
			}
		}
		const task = "Summarize the failing build."
		overrun := func(name string) sidecar.Id {
			t.Helper()
			agent, agentId := desk.openWithLeft(ctx, name, userOvrSaygmFlash, 5*userOvrCent)
			desk.overrun(ctx, agent, task)
			return agentId
		}
		agentId := overrun("build-helper")
		checkWakes("the first overrun", 1)
		desk.hears(ctx, "saygm")
		view, saygm := desk.overruns(ctx, "saygm")
		if !view.CanAnswer || !saygm.Open || saygm.State != "in_use" || saygm.Count != 1 {
			t.Errorf("Dana is asked %+v, answerable %t", saygm, view.CanAnswer)
		}
		// her own member and agent are what makes the card read "your budget"
		desk.checkOverrun(ctx, &sidecar.ComputeOverrunItem{AgentId: &agentId, MemberId: &memberId, Provider: 3, ProviderSlug: "saygm",
			CatalogId: "saygm-" + userOvrR2, DeclaredId: "saygm-" + userOvrFlash, BindingBudget: "agent_day",
			AmountNanoUsd: userOvrPastCharge, OverrunNanoUsd: 195 * userOvrCent}, "build-helper")
		desk.checkPrints(ctx, []string{"SayGM charged past a budget: ur compute providers"}, "status")
		desk.terminal.confirm(t, ctx, "Keep using SayGM for this network and allow direct calls?", "compute", "providers", "keep", "saygm")
		if _, saygm := desk.overruns(ctx, "saygm"); saygm.Open || saygm.State != "kept" {
			t.Errorf("Dana's Keep using left the question %+v", saygm)
		}
		checkWakes("her answer", 2)

		for _, step := range []struct {
			agent string
			// midnight passes first
			later bool
			wakes int
		}{{"test-runner", false, 3}, {"lint-runner", false, 3}, {"release-notes", true, 4}} {
			if step.later {
				world.advanceTo(world.computeLedgerWorld.clock.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1))
			}
			overrun(step.agent)
			checkWakes(step.agent+"'s overrun", step.wakes)
			if _, saygm := desk.overruns(ctx, "saygm"); saygm.Open || saygm.State != "kept" {
				t.Errorf("%s's overrun after Keep using left the question %+v", step.agent, saygm)
			}
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, task)
	})
}

// Acme's question about SayGM is open when Ana taps Stop using on her phone, which signs the stop into the team's
// policy. Cleo's agents move to the alternate she named, or are refused by name, at her laptop and at the broker, while
// a call made before the stop settles and everything else goes on. Ana's Use again brings SayGM back, and its next
// overrun asks again.
func TestE2eUserOvr4(t *testing.T) {
	settings := defaultUserOvrSettings()
	settings.Tee, settings.Search = true, true
	runUserOvr(t, "OVR-4", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-stop", &userOvrTeamSettings{})
		ana, cleo := acme.ana, acme.cleo
		others := acme.openOthers(ctx)
		cleo.nameAlternate(userOvrSaygmFlash, userOvrEngyFlash)
		tester, planner := cleo.open("test-runner", userOvrSaygmFlash), cleo.open("planner", userOvrSaygmR2)
		builder, _ := cleo.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, 5*userOvrCent)
		const task = "Summarize the failing build."
		cleo.overrun(ctx, builder, task)
		spent := int64(695 * userOvrCent)
		asked := acme.question(ctx, 1, true)

		// SayGM still answers a call the broker authorized when Ana taps.
		const early, earlyAnswer = "Run the tests.", "Twelve tests pass."
		open := userOvrAnswer(earlyAnswer)
		open.Stall = computetest.NewScriptedStall(0)
		defer open.Stall.Release()
		world.saygm.Script(open)
		cleo.prompt(tester, early)
		awaitParStall(ctx, t, open.Stall, "the call made before the stop")

		// 1. Ana's phone signs the stop, and the broker's projection takes it. Cleo can't.
		cleo.refusedAtTerminal(ctx, "refresh model providers", "compute", "providers", "stop", "saygm")
		acme.checkAnswerRefused(ctx, cleo.caller.device, asked.Revision)
		acme.checkStopped("before the stop")
		_, saygm := ana.phone.overruns(ctx, "saygm")
		if len(saygm.StopPreview.Models) != len(userOvrModels()) {
			t.Errorf("Ana's phone shows that the stop reaches %q, want SayGM's models", saygm.StopPreview.Models)
		}
		ana.phone.answer(ctx, "saygm", "stop")
		acme.follow(ctx, ana.phone.caller)
		acme.checkStopped("after the stop", "saygm")
		acme.checkQuestion(ctx, "after the stop", "saygm", "stopped", false, 1, 195*userOvrCent)
		if stopped := acme.question(ctx, 1, false); stopped.Answer != "stop" || stopped.Revision != asked.Revision+1 || stopped.SidecarId == nil ||
			*stopped.SidecarId != ana.phone.caller.device.Sidecar().Identity().SidecarId {
			t.Errorf("the question holds the answer %+v, want the stop of Ana's phone", stopped)
		}

		// 3. The call made before the stop settles as any does, and a changed client is refused at the broker.
		open.Stall.Release()
		cleo.answered(ctx, tester, earlyAnswer, userOvrSaygmFlash)
		cleo.settled(ctx)
		spent += userOvrSmallCharge
		ana.checkBalance(ctx, "after the call made before the stop", settings.FundingNanoUsd-spent, others.held)
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedStopped)

		// 2. Cleo's next call goes to her alternate, one without an alternate is refused by name, and T4 greys the models.
		const next, nextAnswer, plan = "Run the tests again.", "Thirteen tests pass.", "Plan the next release."
		cleo.moves(ctx, tester, next, nextAnswer, "engy answered: SayGM was stopped")
		spent += userOvrSmallCharge
		cleo.refused(ctx, planner, userOvrSaygmR2, plan, "your network stopped using SayGM")
		cleo.checkGreyed(ctx, "Your network stopped using SayGM")
		if told := userOvrMcpBalance(ctx, t, cleo.openMcp(ctx)); !strings.Contains(told, "can pay for remote models") || strings.Contains(told, "SayGM") {
			t.Errorf("compute_balance tells an agent over MCP: %s", told)
		}
		spent += others.goOn(ctx)
		ana.checkBalance(ctx, "after the stop", settings.FundingNanoUsd-spent, 0)

		// 4. Ana takes SayGM back at her terminal, which Cleo can't, and the next overrun asks anew.
		cleo.refusedAtTerminal(ctx, "refresh model providers", "compute", "providers", "resume", "saygm")
		ana.checkPrints(ctx, []string{"SayGM (saygm)  stopped"}, "compute", "providers")
		ana.terminal.confirm(t, ctx, "Use SayGM for direct calls again on this network?", "compute", "providers", "resume", "saygm")
		acme.follow(ctx, ana.caller)
		acme.checkStopped("after Use again")
		acme.checkQuestion(ctx, "after Use again", "saygm", "in_use", false, 1, 195*userOvrCent)
		const back, backAnswer = "Run the tests once more.", "Every test passes."
		cleo.serves(ctx, tester, userOvrSaygmFlash, back, backAnswer)
		spent += userOvrSmallCharge
		linter, _ := cleo.openWithLeft(ctx, "lint-runner", userOvrSaygmFlash, 5*userOvrCent)
		const again = "Lint the build files."
		cleo.overrun(ctx, linter, again)
		spent += 695 * userOvrCent
		if question := acme.question(ctx, 2, true); question.Revision != asked.Revision+3 || question.Paused || question.SinceAnswer != 1 {
			t.Errorf("the overrun after Use again left the question %+v, want a new one", question)
		}
		acme.checkQuestion(ctx, "after the next overrun", "saygm", "in_use", true, 2, 390*userOvrCent)

		// Neither answer refunded anything, in the balance or the booked charges: two agents' earlier work and overruns,
		// test-runner's three calls, and the enclave's time, TEE call, search and engy call beside them.
		ana.checkBalance(ctx, "at the end", settings.FundingNanoUsd-spent, 0)
		world.book(ctx, acme.networkId, 11)
		answer, err := ana.compute.Spend(`{"by":"agent"}`)
		if spend := userOvrDecode[sidecar.ComputeSpendView](t, "Acme's spend", answer, err); spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != spent || spend.AllTotal.RefundedNanoUsd != 0 {
			t.Errorf("Acme's spend totals %+v, want %d with nothing refunded", spend.AllTotal, spent)
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, task, early, earlyAnswer, next, nextAnswer, plan, back, backAnswer, again)
	})
}

// Nobody answers acme's question about SayGM. Its calls go on until a second overrun, eleven days on, pauses it alone,
// through a lost cache and a month and a half, until Ana's Keep using. A later pause ends with her Stop using.
func TestE2eUserOvr5(t *testing.T) {
	settings := defaultUserOvrSettings()
	settings.Tee, settings.Search = true, true
	runUserOvr(t, "OVR-5", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-pause", &userOvrTeamSettings{})
		ana, cleo := acme.ana, acme.cleo
		first := world.computeLedgerWorld.clock.Now().UTC().Truncate(24 * time.Hour).Add(33 * time.Hour)
		day := func(count int) time.Time { return first.AddDate(0, 0, count-1) }
		acme.advanceDay(ctx, day(1))
		cleo.nameAlternate(userOvrSaygmFlash, userOvrEngyFlash)
		tester, planner := cleo.open("test-runner", userOvrSaygmFlash), cleo.open("planner", userOvrSaygmR2)
		woken := userOvrWakes(ctx, t, append(ana.devices(), cleo.devices()...)...)
		checkWakes := func(count int) {
			t.Helper()
			for _, watch := range woken {
				watch.requireHints(ctx, t, count)
			}
		}

		// 1. Day 1: the question opens, and SayGM's calls go on, each charged whole.
		builder, _ := cleo.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, 5*userOvrCent)
		const task, going, goingAnswer = "Summarize the failing build.", "Run the tests.", "Twelve tests pass."
		cleo.overrun(ctx, builder, task)
		checkWakes(1)
		opened := acme.question(ctx, 1, true)
		cleo.serves(ctx, tester, userOvrSaygmFlash, going, goingAnswer)
		// SayGM charges its costlier model's price for planner's call of it: 1,000 tokens in and 250 out
		cleo.serves(ctx, planner, userOvrSaygmR2, "Plan the next release.", "Two weeks.")
		spent := int64(698*userOvrCent + userOvrSmallCharge)
		ana.checkBalance(ctx, "after the first day", settings.FundingNanoUsd-spent, 0)
		acme.checkQuestion(ctx, "after the first day", "saygm", "in_use", true, 1, 195*userOvrCent)

		// 2. Day 12: the second overrun pauses SayGM in the transaction that books it, and wakes everyone again.
		acme.advanceDay(ctx, day(12))
		others := acme.openOthers(ctx)
		linter, _ := cleo.openWithLeft(ctx, "lint-runner", userOvrSaygmFlash, 5*userOvrCent)
		const lint = "Lint the build files."
		cleo.overrun(ctx, linter, lint)
		spent += 695 * userOvrCent
		if question := acme.question(ctx, 2, true); !question.Paused || question.Revision != opened.Revision+1 {
			t.Errorf("the second unanswered overrun left the question %+v, want a pause", question)
		}
		checkWakes(2)
		acme.checkQuestion(ctx, "after the second overrun", "saygm", "paused", true, 2, 390*userOvrCent)
		ana.checkPrints(ctx, []string{"SayGM (saygm)  paused  2 overruns in 30 days, $3.90 past budget", "Keep using SayGM? Choose keep or stop."}, "compute", "providers")
		console := ana.console(ctx, "ana-notes")
		console.await(ctx, t, "the pause", func(screen *userPar12Screen) bool {
			return userOvrShows(screen, "SayGM is paused for your network. It charged past a budget again before anyone answered. Keep using SayGM?")
		})
		console.press(t, userPar12Escape)
		console.await(ctx, t, "the question still waiting", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Needs you 1]") })
		console.leave(ctx, t)

		// 3. Cleo's calls go to her alternate, or are refused by name.
		const next, nextAnswer, plan = "Run the tests again.", "Thirteen tests pass.", "Plan the release after it."
		cleo.moves(ctx, tester, next, nextAnswer, "engy answered: SayGM was paused")
		spent += userOvrSmallCharge
		cleo.refused(ctx, planner, userOvrSaygmR2, plan, "SayGM is paused for your network")
		cleo.checkGreyed(ctx, "SayGM is paused for your network")
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedPaused)

		// 4. A lost cache comes back from Postgres with the pause.
		if !acme.projectsPause(ctx) {
			t.Error("the team's projection holds no pause of SayGM")
		}
		acme.loseCache(ctx)
		if !acme.projectsPause(ctx) {
			t.Error("the rebuilt projection holds no pause of SayGM")
		}
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedPaused)

		// The pause is SayGM's direct calls' alone. Engy's own overrun opens engy's own question and pauses nothing.
		spent += others.goOn(ctx)
		packer, _ := cleo.openWithLeft(ctx, "packer", userOvrEngyFlash, 5*userOvrCent)
		const pack = "Weigh the crates."
		cleo.overrunAt(ctx, packer, userOvrEngyFlash, world.provider, pack)
		spent += 695 * userOvrCent
		checkWakes(3)
		acme.checkQuestion(ctx, "after engy's overrun", "engy", "in_use", true, 1, 195*userOvrCent)
		acme.checkQuestion(ctx, "after engy's overrun", "saygm", "paused", true, 2, 390*userOvrCent)
		ana.phone.answer(ctx, "engy", "keep")
		acme.checkQuestion(ctx, "after the answer about engy", "saygm", "paused", true, 2, 390*userOvrCent)
		ana.checkBalance(ctx, "while SayGM is paused", settings.FundingNanoUsd-spent, 0)

		// 5. Day 45: still paused, though no overrun of the last thirty days is left to show. Ana's Keep using lifts it.
		acme.advanceDay(ctx, day(45))
		acme.checkQuestion(ctx, "on day 45", "saygm", "paused", true, 0, 0)
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedPaused)
		cleo.refused(ctx, planner, userOvrSaygmR2, "Plan the summer.", "SayGM is paused for your network")
		ana.phone.answer(ctx, "saygm", "keep")
		acme.checkQuestion(ctx, "after Keep using", "saygm", "kept", false, 0, 0)
		if acme.projectsPause(ctx) {
			t.Error("the team's projection still pauses SayGM after Keep using")
		}
		const back, backAnswer = "Run the tests once more.", "Every test passes."
		cleo.serves(ctx, tester, userOvrSaygmFlash, back, backAnswer)
		spent += userOvrSmallCharge

		// SayGM is asked about again only once a stop was taken back (D-OVR-7). Two more overruns pause it, and the pause
		// becomes a stop.
		for _, answer := range []string{"stop", "resume"} {
			ana.phone.answer(ctx, "saygm", answer)
			acme.follow(ctx, ana.phone.caller)
		}
		for index, name := range []string{"doc-writer", "release-notes"} {
			writer, _ := cleo.openWithLeft(ctx, name, userOvrSaygmFlash, 5*userOvrCent)
			cleo.overrun(ctx, writer, "Write the notes.")
			spent += 695 * userOvrCent
			if question := acme.questionOf(ctx, computeservice.ComputeProviderCodeSaygm); !question.Open() || question.Paused != (index == 1) {
				t.Errorf("overrun %d after Use again left the question %+v", index+1, question)
			}
		}
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedPaused)
		ana.phone.answer(ctx, "saygm", "stop")
		acme.follow(ctx, ana.phone.caller)
		acme.checkStopped("after the last stop", "saygm")
		acme.checkQuestion(ctx, "after the last stop", "saygm", "stopped", false, 2, 390*userOvrCent)
		if question := acme.questionOf(ctx, computeservice.ComputeProviderCodeSaygm); question.Paused || question.Answer != "stop" {
			t.Errorf("the stop left the question %+v", question)
		}
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedStopped)
		ana.checkBalance(ctx, "at the end", settings.FundingNanoUsd-spent, 0)
		checkUserPayPrivacy(t, world.World, world.serviceLog, task, going, goingAnswer, lint, next, nextAnswer, plan, pack, back, backAnswer)
	})
}

// Also, a second overrun on day 35, past the thirty days of the first, adds to the question and pauses nothing, and a
// mismatch within its reservation counts toward no pause. The third, five days on, does pause.
func TestE2eUserOvr5Window(t *testing.T) {
	runUserOvr(t, "OVR-5", defaultUserOvrSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-window", &userOvrTeamSettings{})
		cleo := acme.cleo
		first := world.computeLedgerWorld.clock.Now().UTC().Truncate(24 * time.Hour).Add(33 * time.Hour)
		for _, step := range []struct {
			day    int
			agent  string
			count  int64
			recent int64
			paused bool
		}{{1, "build-helper", 1, 1, false}, {35, "test-runner", 2, 1, false}, {40, "lint-runner", 3, 2, true}} {
			acme.advanceDay(ctx, first.AddDate(0, 0, step.day-1))
			agent, _ := cleo.openWithLeft(ctx, step.agent, userOvrSaygmFlash, 5*userOvrCent)
			cleo.overrun(ctx, agent, "Summarize the failing build.")
			if question := acme.question(ctx, step.count, true); question.Paused != step.paused {
				t.Errorf("on day %d the question is %+v, want it paused: %t", step.day, question, step.paused)
			}
			state := "in_use"
			if step.paused {
				state = "paused"
			}
			acme.checkQuestion(ctx, "on day "+strconv.Itoa(step.day), "saygm", state, true, step.recent, step.recent*195*userOvrCent)
			if step.paused {
				break
			}
			// another model at $0.03 stays within what a new agent's call reserves, and closes SayGM's model to its run
			writer := cleo.open("release-notes-"+strconv.Itoa(step.day), userOvrSaygmFlash)
			world.saygm.Script(userOvrServed("Longer notes.", userOvrR2, 500, 500))
			cleo.prompt(writer, "Lengthen the notes.")
			cleo.dismiss(ctx, writer, cleo.failure(ctx, writer, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
			cleo.settled(ctx)
			if question := acme.question(ctx, step.count, true); question.Paused {
				t.Errorf("on day %d a mismatch within its reservation paused SayGM", step.day)
			}
		}
		if served := userOvrMismatches(ctx, world, acme.networkId); served != 5 {
			t.Errorf("%d calls were counted as served by another model, want 5", served)
		}
	})
}
