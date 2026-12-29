//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OVR-1 to OVR-10: a provider charges a direct call past the budget it was made under. The network pays the whole
// charge, the part past the budget is booked and shown on the call, open calls can pass a network's budgets by $5 at
// most, and its admins decide whether to keep using the provider.
package sidecare2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/monitort3"
	"github.com/urnetwork/server/sidecart3"
)

// The sentence OVR-1 pins, on the call and in ur compute charges.
const userOvrChargedText = "SayGM charged $2.00: $1.95 past build-helper's daily budget. It served deepseek-r2, not deepseek-v4.1-flash."

// Build-helper has $0.05 of its $5 day left when SayGM serves its call with a costlier model at $2.00. Dana's network is
// charged the $2.00, $1.95 of it past the budget, and the next call waits for her raise. Another agent with room calls
// on, and neither another model within its reservation nor an alias of the declared one asks her anything.
func TestE2eUserOvr1(t *testing.T) {
	runUserOvr(t, "OVR-1", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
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
		desk.checkPrints(ctx, []string{" (build-helper): $5.00 a day, $0.05 left"}, "compute", "budget")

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
		desk.checkPrints(ctx, []string{" (build-helper): $10.00 a day, $3.05 left"}, "compute", "budget")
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
		dana.came(ctx, []string{task, answer, next, nextAnswer, notes, notesAnswer, aliasAnswer}, &userOvrCame{saygm: "in use", engy: "in use", statements: userOvrDanaLog(2), alarms: map[string]int{userOvrAlarmMismatch: 2}, costs: []userOvrCost{
			{model: "engy-" + userOvrEarlier, amount: userOvrEarlierWorst, count: 5}, {model: "saygm-" + userOvrR2, amount: userOvrPastCharge, count: 1},
			// build-helper's next call and the three that read its balance, the notes and their alias, and the four of the raise
			{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 1 + 3 + 2 + 4}, {model: "saygm-" + userOvrR2, amount: 3 * userOvrCent, count: 1},
		}})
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
	self.desk.checkPrints(ctx, []string{" (release-notes): $10.00 a day, $9.97 left"}, "compute", "budget")
}

// Also, the day rolls over: a budget the broker charged past its cap refuses until midnight UTC, and the new day starts
// at zero.
func TestE2eUserOvr1Midnight(t *testing.T) {
	runUserOvr(t, "OVR-1", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana := world.openDana(ctx, "dana-overrun-midnight")
		desk, networkId := dana.desk, dana.networkId
		agent := desk.open("build-helper", userOvrSaygmFlash)
		agentId := desk.billed(ctx, agent)
		// Build-helper did today's earlier work on Dana's other computer, which her laptop does not count.
		dana.spend(ctx, agentId, 495*userOvrCent)
		const task, next, last = "Summarize the failing build.", "Try the build again.", "Try the build once more."
		world.saygm.Script(userOvrPast("The linker ran out of memory."))
		desk.prompt(agent, task)
		desk.dismiss(ctx, agent, desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
		desk.settled(ctx)
		world.checkCounted(ctx, "after the overrun", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 695*userOvrCent, 0)
		desk.close(agent)
		agent = desk.open("build-helper", userOvrSaygmFlash)
		desk.prompt(agent, next)
		desk.dismiss(ctx, agent, desk.failure(ctx, agent, userOvrSaygmFlash, sidecar.InferErrorInsufficientQuota, "the agent budget for the day ran out"))
		if calls := len(world.saygm.Calls()); calls != 1 {
			t.Fatalf("SayGM served %d calls past the spent day", calls)
		}

		world.advanceTo(world.computeLedgerWorld.clock.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1))
		world.checkCounted(ctx, "at midnight", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, 0, 0)
		const answer = "It links with more memory."
		world.saygm.Script(userOvrAnswer(answer))
		desk.prompt(agent, last)
		desk.answered(ctx, agent, answer, userOvrSaygmFlash)
		desk.settled(ctx)
		world.checkCounted(ctx, "in the new day", networkId, agentId, computemodel.ComputeBudgetAgent, computemodel.ComputeBudgetPeriodDay, userOvrSmallCharge, 0)
		desk.checkBalance(ctx, "in the new day", world.settings.FundingNanoUsd-695*userOvrCent-userOvrSmallCharge, 0)
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 0)
		dana.came(ctx, []string{task, next, last, answer}, &userOvrCame{saygm: "in use", engy: "in use", statements: userOvrDanaLog(1), alarms: map[string]int{userOvrAlarmMismatch: 1},
			costs: append(userOvrOverrunCosts(1), userOvrCost{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 1})})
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
	settings := userOvrClosedSettings()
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
		// an ask the lb held up for a second, as a chaos run has it, is refused for its old nonce and answered under a new one
		refusals := slices.DeleteFunc(world.refusedAuthorizations(), func(refusal string) bool { return strings.Contains(refusal, `"reason":"nonce"`) })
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
		dana.came(ctx, []string{ask, again, userOvrShelf, userOvrGuide}, &userOvrCame{saygm: "kept", engy: "in use", toppedUp: 1000 * userOvrCent, statements: userOvrDanaLog(len(hands) + 1), alarms: map[string]int{userOvrAlarmMismatch: len(hands)}, costs: []userOvrCost{
			{model: userOvrDayWork, amount: 450 * userOvrCent, count: len(hands)}, {model: "saygm-" + userOvrR2, amount: userOvrR2Worst, count: len(hands)},
		}})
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
	settings := userOvrClosedSettings()
	settings.Tee, settings.Search = true, true
	// On an odd seed the answer to the search's authorization is lost, on an even one that to a TEE call's preparation.
	// Each is asked again, and what it holds and costs stays the same.
	settings.Fault = func(stock *userVariantRun) sidecart3.T3ApiFault {
		if stock.Seed%2 == 1 {
			return userLostBrokerAnswer(1, "/v1/search/authorize")
		}
		return userLostBrokerAnswer(1+int(stock.Seed/2%2), "/v1/infer/prepare")
	}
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
		// no block has settled the payment, so the search is still held at all it may cost
		desk.checkBalance(ctx, "while the search is open", funding-hold, userPay7SearchPrice)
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
		corrected := world.correctRecord(ctx, 1_000, 250)
		desk.checkBalance(ctx, "after the record was put right", funding-hold-userPay7SearchPrice-corrected, 0)
		if err := world.closing.Surprises().Expect("the provider recorded far more tokens for the first call than Dana's laptop counted in the answer it opened, "+
			"told once by the laptop and once by its app (DESIGN-COMPUTE 6.7)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventChargeMismatch)+`\b`, 2, 2); err != nil {
			t.Fatal(err)
		}
		dana.came(ctx, []string{ask, answer, task, found}, &userOvrCame{saygm: "in use", engy: "in use", statements: userOvrDanaLog(2), costs: []userOvrCost{
			{model: userOvrTeeCharged, amount: hold, count: 1}, {model: userOvrTeeCharged, amount: corrected, count: 1},
			{kind: computemodel.ComputeChargeKindWebSearch, amount: userPay7SearchPrice, count: 1},
		}})
	})
}

// Build-helper's call at SayGM is charged $1.95 past its day. Acme's question wakes Cleo's devices and those of Ana, Ben
// and Dee alone, and each says what its person may read: the admins are asked, and Cleo reads that they were. No agent,
// tagged device, member or process under a harness sees or answers the question. A second overrun adds to it, and Ben's
// Keep using, in his console, closes it for everyone.
func TestE2eUserOvr3(t *testing.T) {
	runUserOvr(t, "OVR-3", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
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
		acme.came(ctx, []string{task, again, ask, said, "The linker ran out of memory."}, &userOvrCame{saygm: "kept", engy: "in use", costs: userOvrOverrunCosts(2), alarms: map[string]int{userOvrAlarmMismatch: 2},
			// Ana's phone and the directory of their tags, Cleo with a laptop and a phone, Ben and Dee whom she has administer
			// the team, Finn and the runner, then their vaults and agents
			statements: slices.Concat([]string{"sidecar_admit by Ana's laptop", "repo_create(directory) by Ana's laptop"}, userOvrAdmitLog(1), []string{"sidecar_admit by Cleo's laptop"},
				userOvrAdmitLog(2), []string{"admin_set by Ana's laptop"}, userOvrAdmitLog(1), []string{"sidecar_admit by Ana's laptop"},
				userOvrVaultLog("Ana", "Cleo", "Ben", "Dee", "Finn"), userOvrAgentsLog("Cleo", 1), userOvrAgentsLog("Ben", 1), []string{"repo_create(agent) by Cleo's laptop"})})
	})
}

// Also, in her own network Dana is asked, about a budget that is her own, and answers at her terminal. SayGM kept tells
// her of its overruns once a day and never asks or pauses again (D-OVR-7).
func TestE2eUserOvr3Personal(t *testing.T) {
	runUserOvr(t, "OVR-3", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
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

		told := 1
		for _, step := range []struct {
			agent string
			// midnight passes first
			later bool
			wakes int
			// how many her app has been told of by then, the first one's question among them
			told int
		}{{"test-runner", false, 3, 2}, {"lint-runner", false, 3, 2}, {"release-notes", true, 4, 3}} {
			if step.later {
				world.advanceTo(world.computeLedgerWorld.clock.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1))
			}
			overrun(step.agent)
			checkWakes(step.agent+"'s overrun", step.wakes)
			if _, saygm := desk.overruns(ctx, "saygm"); saygm.Open || saygm.State != "kept" {
				t.Errorf("%s's overrun after Keep using left the question %+v", step.agent, saygm)
			}
			if told < step.told {
				desk.hears(ctx, "saygm")
				told = step.told
			}
			if got := world.notices.of(dana.laptop.device); got != told {
				t.Errorf("after %s's overrun Dana's laptop has told her %d times, want %d", step.agent, got, told)
			}
		}
		dana.came(ctx, []string{task}, &userOvrCame{saygm: "kept", engy: "in use", costs: userOvrOverrunCosts(4), statements: userOvrDanaLog(4), alarms: map[string]int{userOvrAlarmMismatch: 4}})
	})
}

// Acme's question about SayGM is open when Ana taps Stop using on her phone, which signs the stop into the team's
// policy. Cleo's agents move to the alternate she named, or are refused by name, at her laptop and at the broker, while
// a call made before the stop settles and everything else goes on. Ana's Use again brings SayGM back, and its next
// overrun asks again.
func TestE2eUserOvr4(t *testing.T) {
	settings := userOvrClosedSettings()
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
		acme.came(ctx, []string{task, early, earlyAnswer, next, nextAnswer, plan, back, backAnswer, again}, &userOvrCame{saygm: "in use", engy: "in use",
			statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Cleo", 7)), alarms: map[string]int{userOvrAlarmMismatch: 2},
			costs: append(append(userOvrOverrunCosts(2), others.costs...),
				userOvrCost{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 2}, userOvrCost{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1})})
	})
}

// Nobody answers acme's question about SayGM. Its calls go on until a second overrun, eleven days on, pauses it alone,
// through a lost cache and a month and a half, until Ana's Keep using. A later pause ends with her Stop using.
func TestE2eUserOvr5(t *testing.T) {
	settings := userOvrClosedSettings()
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
		acme.came(ctx, []string{task, going, goingAnswer, lint, next, nextAnswer, plan, pack, back, backAnswer}, &userOvrCame{saygm: "stopped", engy: "kept",
			statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Cleo", 7), userOvrAgentsLog("Ana", 1), userOvrAgentsLog("Cleo", 3)[1:]), alarms: map[string]int{userOvrAlarmMismatch: 5},
			costs: append(append(userOvrOverrunCosts(4), others.costs...),
				userOvrCost{model: userOvrDayWork, amount: userOvrDayWorkCharge, count: 1}, userOvrCost{model: "engy-" + userOvrR2, amount: userOvrPastCharge, count: 1},
				userOvrCost{model: "saygm-" + userOvrR2, amount: 3 * userOvrCent, count: 1},
				userOvrCost{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 2}, userOvrCost{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1})})
	})
}

// Also, a second overrun on day 35, past the thirty days of the first, adds to the question and pauses nothing, and a
// mismatch within its reservation counts toward no pause. The third, five days on, does pause.
func TestE2eUserOvr5Window(t *testing.T) {
	runUserOvr(t, "OVR-5", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-window", &userOvrTeamSettings{})
		cleo := acme.cleo
		const task, lengthen = "Summarize the failing build.", "Lengthen the notes."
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
			cleo.overrun(ctx, agent, task)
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
			cleo.prompt(writer, lengthen)
			cleo.dismiss(ctx, writer, cleo.failure(ctx, writer, userOvrSaygmFlash, sidecar.InferErrorModelRefused, ""))
			cleo.settled(ctx)
			if question := acme.question(ctx, step.count, true); question.Paused {
				t.Errorf("on day %d a mismatch within its reservation paused SayGM", step.day)
			}
		}
		if served := userOvrMismatches(ctx, world, acme.networkId); served != 5 {
			t.Errorf("%d calls were counted as served by another model, want 5", served)
		}
		acme.came(ctx, []string{task, lengthen}, &userOvrCame{saygm: "paused", engy: "in use",
			statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Cleo", 5)), alarms: map[string]int{userOvrAlarmMismatch: 5},
			costs: append(userOvrOverrunCosts(3), userOvrCost{model: "saygm-" + userOvrR2, amount: 3 * userOvrCent, count: 2})})
	})
}

// Ana keeps SayGM. Three more overruns of Cleo's agents that afternoon wake and notify each of Ana's devices once, ask
// nothing and pause nothing, and the provider's line counts them. The next day's brings one more notice, whose Stop using
// stops SayGM for the network. In Model providers Ana changes her answer with no question open.
func TestE2eUserOvr6(t *testing.T) {
	runUserOvr(t, "OVR-6", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-kept", &userOvrTeamSettings{})
		ana, cleo := acme.ana, acme.cleo
		noticed := func(label string, count int) {
			t.Helper()
			for _, device := range ana.devices() {
				if got := world.notices.of(device); got != count {
					t.Errorf("%s: %s raised %d notices, want %d", label, device.Name, got, count)
				}
			}
			if got := world.notices.of(cleo.caller.device); count < got {
				t.Errorf("%s: Cleo's laptop raised %d notices, more than the %d of those who answer", label, got, count)
			}
		}
		hears := func() {
			t.Helper()
			for _, screen := range ana.screens() {
				screen.hears(ctx, "saygm")
			}
		}
		names := []string{}
		runsPast := func(name string) {
			t.Helper()
			agent, _ := cleo.runPast(ctx, name, userOvrSaygmFlash, world.saygm, userOvrPast(userOvrPastAnswer))
			names = append(names, name)
			if texts := cleo.charged(agent); !slices.Equal(texts, []string{userOvrPastNote(name + "'s")}) {
				t.Errorf("%s's call says %q", name, texts)
			}
		}

		// 1. Ana keeps SayGM, and three calls run past later that day. It is the devices' own day, since a device that
		// starts again asks its own clock which day it is.
		morning := world.computeLedgerWorld.clock.Now().UTC()
		later := min(5*time.Hour, morning.Truncate(24*time.Hour).AddDate(0, 0, 1).Sub(morning)/2)
		world.advanceTo(morning)
		runsPast("build-helper")
		hears()
		acme.checkQuestion(ctx, "in the morning", "saygm", "in_use", true, 1, userOvrPastBudget)
		ana.answer(ctx, "saygm", "keep")
		acme.checkQuestion(ctx, "after Ana's answer", "saygm", "kept", false, 1, userOvrPastBudget)
		noticed("after Ana's answer", 1)
		wakes := userOvrWakes(ctx, t, ana.devices()...)
		world.advanceTo(morning.Add(later))
		for index, name := range []string{"test-runner", "doc-writer", "lint-fixer"} {
			runsPast(name)
			if index == 0 {
				hears()
			}
			count := int64(index) + 1
			acme.checkQuestion(ctx, "after "+name, "saygm", "kept", false, count+1, (count+1)*userOvrPastBudget)
			acme.checkSince(ctx, count)
			noticed("after "+name, 2)
		}
		for _, watch := range wakes {
			watch.requireHints(ctx, t, 1)
		}
		// Her phone's app starts again that day. It reads the same overruns, and tells her of none a second time.
		world.startPhoneAgain(ctx, ana)
		acme.checkQuestion(ctx, "after her phone's app started again", "saygm", "kept", false, 4, 4*userOvrPastBudget)
		noticed("after her phone's app started again", 2)
		ana.checkPrints(ctx, []string{"SayGM (saygm)  kept  4 overruns in 30 days, $7.80 past budget", "answered by you at ", ", 3 overruns since"}, "compute", "providers")
		if shown := ana.checkPrints(ctx, nil, "status"); strings.Contains(shown, "SayGM") {
			t.Errorf("ur status asks Ana what she has answered:\n%s", shown)
		}
		if err := ana.phone.compute.AnswerOverrun("saygm", "keep"); err == nil {
			t.Error("Ana's phone took another Keep using with nothing asked")
		}
		if question := acme.question(ctx, 4, false); question.Paused || question.Answer != "keep" || question.SinceAnswer != 3 {
			t.Errorf("the question is kept as %+v, want kept with three since", question)
		}

		// 2. The next day's overrun brings one more.
		acme.advanceDay(ctx, userOvrTomorrow())
		runsPast("release-notes")
		hears()
		acme.checkQuestion(ctx, "the next day", "saygm", "kept", false, 5, 5*userOvrPastBudget)
		acme.checkSince(ctx, 4)
		noticed("the next day", 3)
		for _, watch := range wakes {
			watch.requireHints(ctx, t, 2)
		}

		// 3. Ana's phone offers Stop using on it, and SayGM stops for the network.
		notes := cleo.open("harbor-notes", userOvrSaygmFlash)
		if _, saygm := ana.phone.overruns(ctx, "saygm"); !saygm.StopPreview.Complete("saygm") {
			t.Errorf("Ana's phone can't offer Stop using: %+v", saygm.StopPreview)
		}
		ana.phone.answer(ctx, "saygm", "stop")
		acme.follow(ctx, ana.phone.caller)
		acme.checkQuestion(ctx, "after Stop using", "saygm", "stopped", false, 5, 5*userOvrPastBudget)
		cleo.refused(ctx, notes, userOvrSaygmFlash, userOvrPastPrompt, "your network stopped using SayGM")
		cleo.runServed(ctx, cleo.open("harbor-watch", userOvrEngyFlash), userOvrEngyFlash, world.provider, userOvrAnswer("The build is green."))
		noticed("after Stop using", 3)

		// Also, she changes her answers in Model providers with no question open.
		ana.answer(ctx, "saygm", "resume")
		acme.follow(ctx, ana.caller)
		acme.checkQuestion(ctx, "in use again", "saygm", "in_use", false, 5, 5*userOvrPastBudget)
		runsPast("index-builder")
		hears()
		acme.checkQuestion(ctx, "after the next overrun", "saygm", "in_use", true, 6, 6*userOvrPastBudget)
		ana.phone.answer(ctx, "saygm", "keep")
		acme.checkQuestion(ctx, "kept again", "saygm", "kept", false, 6, 6*userOvrPastBudget)
		ana.answer(ctx, "saygm", "stop")
		acme.follow(ctx, ana.caller)
		acme.checkQuestion(ctx, "stopped with nothing asked", "saygm", "stopped", false, 6, 6*userOvrPastBudget)
		cleo.refused(ctx, notes, userOvrSaygmFlash, userOvrPastPrompt, "your network stopped using SayGM")
		if question := acme.question(ctx, 6, false); question.Answer != "stop" || question.SidecarId == nil || *question.SidecarId != ana.core().Identity().SidecarId {
			t.Errorf("the question holds %+v, want the stop from Ana's laptop", question)
		}
		noticed("at the end", 4)

		// Each of Cleo's calls keeps its line, whatever Ana answered.
		world.bookNetworks(ctx, acme.networkId)
		lines, seen := []string{}, []string{}
		for _, name := range names {
			lines = append(lines, userOvrPastNote(name+"'s"))
			seen = append(seen, userOvrPastNote("agent of "+cleo.member.Email+"'s"))
		}
		cleo.checkPrints(ctx, lines, "compute", "charges")
		if shown := ana.checkPrints(ctx, seen[:1], "compute", "charges"); strings.Count(shown, seen[0]) != len(seen) {
			t.Errorf("Ana's ur compute charges has %d of %d overruns:\n%s", strings.Count(shown, seen[0]), len(seen), shown)
		}
		world.end(ctx, []string{userOvrPastPrompt, userOvrPastAnswer, "The build is green."}, &userOvrEnd{people: []*userOvrPerson{ana, cleo},
			saygm: "stopped", engy: "in use", charges: append(userOvrPastCharges(len(names)), userOvrCharge{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1}),
			// the six that ran past, harbor-notes and harbor-watch
			statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Cleo", 8)), alarms: map[string]int{userOvrAlarmMismatch: 6}})
	})
}

// Dana's, Sam's and Acme's calls at the two sellers over a recorded two and a half hours: honest ones, an alias, a
// mismatch inside its reservation, overruns, and one of a model outside the catalog. Dana keeps SayGM, Ana stops it and
// uses it again, and engy pauses for Sam. The five counters say what the rows do, by provider and model alone, and so do
// the dashboard's nine panels, across a restart of the broker.
func TestE2eUserOvr7(t *testing.T) {
	if monitort3.DefaultT3DashboardSettings().Promtool == "" {
		t.Skip("not run: step 3, the nine panels evaluated by promtool. " + monitort3.T3PromtoolVariable +
			" names no promtool 3.5.0 for the worker, which container/make-inputs.py --promtool hands over. TestE2eUserOvr7Counters runs all else of the case")
	}
	runUserOvr7(t)
}

// OVR-7 but for promtool's own reading of the panels: the calls, the rows, the counters and the files it would check.
func TestE2eUserOvr7Counters(t *testing.T) { runUserOvr7(t) }

// OVR-7's hour of calls past their budgets, as the broker's counters and operations' panels have it. See the file's
// comment.
func runUserOvr7(t *testing.T) {
	settings := userOvrClosedSettings()
	settings.OwnKeys = true
	var panels *userOvrPanels
	runUserOvr(t, "OVR-7", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		// the hour's sessions of three networks open within a few seconds of the store's own clock, which is more pushes than
		// evs is allotted with one drive (DESIGN 11.13)
		world.AllotWrites(t, worldWriteBudgetOf(16))
		dana, sam := world.openAlone(ctx, "dana-counted"), world.openAlone(ctx, "sam-counted")
		acme := world.openTeam(ctx, "acme-counted", &userOvrTeamSettings{})
		ana, cleo := acme.ana, acme.cleo
		networks := []sidecar.Id{dana.networkId(), sam.networkId(), acme.networkId}
		start := userOvrTomorrow()
		at := func(minute int) { world.advanceTo(start.Add(time.Duration(minute) * time.Minute)) }

		// 1. An honest call long before the hour, and the hour's calls and answers.
		world.advanceDay(ctx, start, dana.caller, sam.caller, ana.caller, ana.phone.caller, cleo.caller)
		world.readPrices(ctx)
		started := world.scrape()
		const answer = "The tide is low."
		harbor := dana.open("harbor", userOvrSaygmFlash)
		dana.runServed(ctx, harbor, userOvrSaygmFlash, world.saygm, userOvrAnswer(answer))
		long := world.scrape().Since(started)
		at(70)
		dana.runServed(ctx, harbor, userOvrSaygmFlash, world.saygm, userOvrAnswer(answer))
		lantern := dana.open("lantern", userOvrEngyFlash)
		dana.runServed(ctx, lantern, userOvrEngyFlash, world.provider, userOvrServed(answer, userOvrFlashAlias, 1_000, 250))
		sam.runEnded(ctx, sam.open("meadow", userOvrEngyFlash), userOvrEngyFlash, world.provider, userOvrServed(answer, userOvrR2, 1_000, 250))
		dana.runPast(ctx, "orchard", userOvrSaygmFlash, world.saygm, userOvrPast(answer))
		cleo.runPast(ctx, "quarry", userOvrSaygmFlash, world.saygm, userOvrPast(answer))
		sam.runPast(ctx, "thicket", userOvrEngyFlash, world.provider, userOvrUnlistedPast(answer))
		called := world.scrape()
		dana.hears(ctx, "saygm")
		dana.answer(ctx, "saygm", "keep")
		ana.hears(ctx, "saygm")
		ana.answer(ctx, "saygm", "stop")
		acme.follow(ctx, ana.caller)
		answered := world.scrape()

		// Also, the broker restarts, and what it counts starts again. Sam's second overrun pauses engy.
		at(119)
		world.restartBroker(ctx)
		for _, person := range []*userOvrPerson{dana, sam, ana, cleo} {
			for _, device := range person.devices() {
				world.awaitCaller(ctx, device)
			}
		}
		ana.answer(ctx, "saygm", "resume")
		acme.follow(ctx, ana.caller)
		resumed := world.scrape()
		sam.runPast(ctx, "willow", userOvrEngyFlash, world.provider, userOvrPast(answer))
		dana.runServed(ctx, lantern, userOvrEngyFlash, world.provider, userOvrAnswer(answer))
		cleo.runServed(ctx, cleo.open("reed", userOvrSaygmFlash), userOvrSaygmFlash, world.saygm, userOvrAnswer(answer))
		ended := world.scrape()

		// 2. The counters rose by what the rows hold, and carry no more than they may.
		rows := world.directRows(ctx, networks...)
		slices.SortStableFunc(rows, func(a, b *userOvrRow) int { return a.settleTime.Compare(b.settleTime) })
		if len(rows) != 10 {
			t.Fatalf("the three networks have %d direct charges, want 10", len(rows))
		}
		tallies := userOvrTallies(t, rows)
		if want := map[userOvrModel]*userOvrTally{
			{provider: "saygm", model: "saygm-" + userOvrFlash}: {settled: 3},
			{provider: "saygm", model: "saygm-" + userOvrR2}:    {settled: 2, mismatches: 2, overruns: 2, past: 2 * userOvrPastBudget},
			{provider: "engy", model: "engy-" + userOvrFlash}:   {settled: 2},
			{provider: "engy", model: "engy-" + userOvrR2}:      {settled: 2, mismatches: 2, overruns: 1, past: userOvrPastBudget},
			// the receipt's own charge with the markup
			{provider: "engy", model: "other"}: {settled: 1, mismatches: 1, overruns: 1, past: 126*userOvrCent - userOvrLeft},
		}; !reflect.DeepEqual(tallies, want) {
			for model, tally := range tallies {
				t.Errorf("the rows hold %+v of %+v, want %+v", tally, model, want[model])
			}
		}
		counters := userOvrCounters(tallies)
		for labels, count := range map[string]float64{`{answer="keep",provider="saygm"}`: 1, `{answer="stop",provider="saygm"}`: 1,
			`{answer="resume",provider="saygm"}`: 1, `{answer="pause",provider="engy"}`: 1} {
			counters[userOvrMetrics+"overrun_answers_total"+labels] = count
		}
		if rises := ended.Rise(started, userOvrMetrics); !reflect.DeepEqual(rises, counters) {
			t.Errorf("the counters rose by %v, and the rows hold %v", rises, counters)
		}
		labels := map[string][]string{userOvrMetrics + "overrun_answers_total": {"provider", "answer"}}
		for _, family := range []string{"settled_total", "mismatches_total", "overruns_total", "overrun_nano_usd_total"} {
			labels[userOvrMetrics+family] = []string{"provider", "model"}
		}
		if err := ended.CheckLabels(userOvrMetrics, labels); err != nil {
			t.Error(err)
		}
		for _, want := range []struct {
			person   *userOvrPerson
			provider int16
			answer   string
			count    int64
			past     int64
			paused   bool
		}{
			{person: dana, provider: 3, answer: "keep", count: 1, past: userOvrPastBudget},
			{person: ana, provider: 3, answer: "resume", count: 1, past: userOvrPastBudget},
			{person: sam, provider: 2, count: 2, past: 126*userOvrCent - userOvrLeft + userOvrPastBudget, paused: true},
		} {
			questions := world.questionsOf(ctx, want.person.networkId())
			if len(questions) != 1 || questions[0].Provider != want.provider || questions[0].Answer != want.answer || questions[0].OverrunCount != want.count ||
				questions[0].OverrunNanoUsd != want.past || questions[0].Paused != want.paused {
				t.Errorf("%s's network keeps the questions %+v, want %+v", want.person.name, questions, want)
			}
		}
		for _, person := range []*userOvrPerson{dana, sam, ana} {
			person.checkCharges(ctx, rows)
		}
		forbidden := append(userOvrIdForms(rows, dana, sam, ana, cleo), userOvrUnlisted, cleo.member.Email, ana.member.Email, "dana-counted", "sam-counted", "acme-counted")
		if err := ended.CheckNone(forbidden...); err != nil {
			t.Error(err)
		}

		// 3. The panels, as the hour of the restart ends and half an hour after it. The api's process counts the answers
		// and the broker's all else. Each broker is an instance of its own, and the first is last read a minute before the
		// second is first read.
		broker, api := sidecartest.NewMetricsHistory(), sidecartest.NewMetricsHistory()
		const minutes = 150
		first, second := called.Since(started), ended.Since(resumed)
		for minute := range minutes + 1 {
			when := start.Add(time.Duration(minute) * time.Minute)
			switch {
			case minute < 70:
				broker.Add(when, "broker-1", long)
			case minute < 119:
				broker.Add(when, "broker-1", first)
				api.Add(when, "api-1", answered.Since(called))
			default:
				broker.Add(when, "broker-2", second)
				api.Add(when, "api-1", resumed.Since(called))
			}
		}
		series := append(broker.PromtoolSeries(userOvrMetrics, map[string]string{"env": "synthetic", "service": "compute"}, start, time.Minute, minutes+1),
			api.PromtoolSeries(userOvrMetrics, map[string]string{"env": "synthetic", "service": "api"}, start, time.Minute, minutes+1)...)
		hour := func(minute int) (inside, before []*userOvrRow) {
			end := start.Add(time.Duration(minute) * time.Minute)
			for _, row := range rows {
				if row.settleTime.After(end.Add(-time.Hour)) {
					inside = append(inside, row)
				} else {
					before = append(before, row)
				}
			}
			return inside, before
		}
		early, earlier := hour(120)
		late, older := hour(minutes)
		if len(early) != 9 || len(late) != 3 {
			t.Fatalf("the hours hold %d and %d direct charges, want 9 and 3", len(early), len(late))
		}
		keep, stop, resume, pause := [2]string{"saygm", "keep"}, [2]string{"saygm", "stop"}, [2]string{"saygm", "resume"}, [2]string{"engy", "pause"}
		panels = &userOvrPanels{series: series, forbidden: forbidden, readings: []*userOvrReading{
			// harbor's second call is on a series older than the hour, sampled for 57 minutes of it: one to the hour's start
			// and half a sample past the last are added
			{at: 2 * time.Hour, rows: early, older: earlier, settled: 8 + 58.5/57, answers: map[[2]string]float64{keep: 1, stop: 1, resume: 1, pause: 1}},
			{at: minutes * time.Minute, rows: late, older: older, settled: 3, answers: map[[2]string]float64{keep: 0, stop: 0, resume: 1, pause: 1}},
		}}
		panels.check(t)
		small := func(model string, count int) userOvrCharge {
			return userOvrCharge{model: model, amount: userOvrSmallCharge, count: count}
		}
		world.end(ctx, []string{userOvrPastPrompt, answer},
			&userOvrEnd{people: []*userOvrPerson{dana}, saygm: "kept", engy: "in use",
				charges:    append(userOvrPastCharges(1), small("saygm-"+userOvrFlash, 2), small("engy-"+userOvrFlash, 2)),
				statements: slices.Concat(userOvrVaultLog("dana-counted"), userOvrAgentsLog("dana-counted", 3)), alarms: map[string]int{userOvrAlarmMismatch: 1}},
			&userOvrEnd{people: []*userOvrPerson{sam}, saygm: "in use", engy: "paused", charges: []userOvrCharge{
				{model: userOvrDayWork, amount: userOvrDayWorkCharge, count: 2}, {model: "engy-" + userOvrR2, amount: 3 * userOvrCent, count: 1},
				{model: "other", amount: 126 * userOvrCent, count: 1}, {model: "engy-" + userOvrR2, amount: userOvrPastCharge, count: 1},
			}, statements: slices.Concat(userOvrVaultLog("sam-counted"), userOvrAgentsLog("sam-counted", 3)), alarms: map[string]int{userOvrAlarmMismatch: 2, userOvrAlarmSubstitution: 1}},
			&userOvrEnd{people: []*userOvrPerson{ana, cleo}, saygm: "in use", engy: "in use", charges: append(userOvrPastCharges(1), small("saygm-"+userOvrFlash, 1)),
				statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Cleo", 2)), alarms: map[string]int{userOvrAlarmMismatch: 1}})
	})
	t.Run("Panels", func(t *testing.T) { panels.evaluate(t) })
}

// The monitor reads the last hour's charges as a role that only reads. It says nothing before the ledger's migration,
// warns of SayGM's four overruns from two networks, pages at a third network's, and warns of engy's $49 but pages at $51
// from one network. An hour without an overrun clears a provider's own alerts. When it cannot read, or reads what no
// ledger holds, it says that it cannot observe. Nothing it says names a network.
func TestE2eUserOvr8(t *testing.T) {
	if monitort3.DefaultT3MonitorSourceSettings().AdminUrl == "" {
		t.Skip("not run: " + monitort3.T3MonitorAdminUrlVariable + " names no administrator of this Postgres, who alone may make the monitor's read-only role")
	}
	userOvrMonitorDeployed(t)
	settings := userOvrClosedSettings()
	// three networks' receipts fail at each seller, which the broker counts by the seller's own key
	settings.OwnKeys = true
	runUserOvr(t, "OVR-8", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		dana, sam, lee, ida := world.openAlone(ctx, "dana-watched"), world.openAlone(ctx, "sam-watched"), world.openAlone(ctx, "lee-watched"), world.openAlone(ctx, "ida-watched")
		networks := []sidecar.Id{dana.networkId(), sam.networkId(), lee.networkId(), ida.networkId()}
		const raised, paged, cleared = "[WARN] raised (synthetic): ", "[PAGE] raised (synthetic): ", "[CLEARED] "
		const uncounted = "Networks were counted without naming them."
		served := func(model string, inputTokens, outputTokens uint64) *computetest.FakeInferenceTurn {
			return userOvrServed(userOvrPastAnswer, model, inputTokens, outputTokens)
		}

		// 1. Four SayGM overruns of two networks, $3.10 in all, are booked before the monitor knows the ledger's schema.
		watch, unmigrated := world.openWatch(ctx)
		defer watch.close(ctx)
		for _, person := range []*userOvrPerson{dana, sam} {
			person.runPast(ctx, "harbor", userOvrSaygmFlash, world.saygm, served(userOvrR2, 40_500, 1_000))
			person.runPast(ctx, "lantern", userOvrSaygmFlash, world.saygm, served(userOvrEarlier, 81_000, 3_100))
		}
		world.bookNetworks(ctx, networks...)
		watch.passes(ctx, 4)
		if messages := watch.slack.Messages(); len(messages) != 0 {
			t.Fatalf("before the ledger's migration the monitor said %q", messages[0].Text)
		}
		if asked := watch.asked("/* monitor-signal-2.33-inference-overruns */"); asked != 0 {
			t.Errorf("before the ledger's migration the monitor read the charges %d times", asked)
		}
		unmigrated.Clear()
		saygm := &monitor.Alert{Class: "inference-overrun", Target: "inference/saygm", Severity: monitor.SeverityWarn,
			Symptom:  "SayGM charged 4 direct calls past their budget reservations in the last hour, $3.10 in all",
			Evidence: uncounted + "\nsaygm-" + userOvrR2 + ", 2 calls, $1.60 over budget\nsaygm-" + userOvrEarlier + ", 2 calls, $1.50 over budget"}
		watch.says(ctx, 0, raised+saygm.Symptom, userOvrAlert("inference-overrun", "saygm"))
		watch.check(ctx, "after four overruns", saygm)
		watch.passes(ctx, 3)
		if surges := watch.slack.Matching("inference-overrun-surge"); len(surges) != 0 {
			t.Errorf("two networks' overruns raised %q", surges[0].Text)
		}

		// 2. A third network's pages. Engy's $49 of two networks warns alone.
		lee.runPast(ctx, "harbor", userOvrSaygmFlash, world.saygm, userOvrPast(userOvrPastAnswer))
		world.bookNetworks(ctx, networks...)
		watch.says(ctx, 0, paged+"SayGM charged past budgets in 3 networks in the last hour, $5.05 in all", userOvrAlert("inference-overrun-surge", "saygm"))
		for _, person := range []*userOvrPerson{dana, sam} {
			person.runPast(ctx, "meadow", userOvrEngyFlash, world.provider, served(userOvrR2, 1_225_500, 1_000))
		}
		world.bookNetworks(ctx, networks...)
		saygm.Symptom = "SayGM charged 5 direct calls past their budget reservations in the last hour, $5.05 in all"
		saygm.Evidence = uncounted + "\nsaygm-" + userOvrR2 + ", 3 calls, $3.55 over budget\nsaygm-" + userOvrEarlier + ", 2 calls, $1.50 over budget"
		surge := &monitor.Alert{Class: "inference-overrun-surge", Target: saygm.Target, Severity: monitor.SeverityPage,
			Symptom: "SayGM charged past budgets in 3 networks in the last hour, $5.05 in all", Evidence: saygm.Evidence}
		engy := &monitor.Alert{Class: "inference-overrun", Target: "inference/engy", Severity: monitor.SeverityWarn,
			Symptom:  "engy charged 2 direct calls past their budget reservations in the last hour, $49.00 in all",
			Evidence: uncounted + "\nengy-" + userOvrR2 + ", 2 calls, $49.00 over budget"}
		// the first of engy's two may be told alone
		watch.says(ctx, 0, raised+"engy charged ", userOvrAlert("inference-overrun", "engy"))
		watch.check(ctx, "with engy's $49", saygm, surge, engy)
		watch.passes(ctx, 3)
		if surges := watch.slack.Matching(userOvrAlert("inference-overrun-surge", "engy")); len(surges) != 0 {
			t.Errorf("$49 of two networks raised %q", surges[0].Text)
		}

		// 3. An hour with no SayGM overrun clears SayGM's alerts, and engy's stay.
		rows := world.directRows(ctx, networks...)
		world.hourPasses(ctx, 3)
		for _, class := range []string{"inference-overrun", "inference-overrun-surge"} {
			watch.says(ctx, 0, cleared, userOvrAlert(class, "saygm"))
		}
		watch.check(ctx, "an hour after SayGM's last", engy)
		if ended := watch.slack.Matching(cleared, "inference/engy"); len(ended) != 0 {
			t.Errorf("SayGM's quiet hour ended %q", ended[0].Text)
		}
		// Engy's own hour passes, and then $51 of one network pages.
		world.hourPasses(ctx, 2)
		watch.says(ctx, 0, cleared, userOvrAlert("inference-overrun", "engy"))
		ida.runPast(ctx, "harbor", userOvrEngyFlash, world.provider, served(userOvrR2, 2_550_500, 1_000))
		world.bookNetworks(ctx, networks...)
		rows = append(rows, world.directRows(ctx, ida.networkId())...)
		engy.Symptom = "engy charged 1 direct calls past their budget reservations in the last hour, $51.00 in all"
		engy.Evidence = uncounted + "\nengy-" + userOvrR2 + ", 1 calls, $51.00 over budget"
		surge = &monitor.Alert{Class: "inference-overrun-surge", Target: engy.Target, Severity: monitor.SeverityPage,
			Symptom: "engy charged past budgets in 1 networks in the last hour, $51.00 in all", Evidence: engy.Evidence}
		watch.says(ctx, 0, paged+surge.Symptom, userOvrAlert("inference-overrun-surge", "engy"))
		alerts := watch.check(ctx, "with engy's $51", engy, surge)

		// 4. The monitor may not read the charges for a while. Also, it reads a total below its one model's. It says each
		// time that it cannot observe, and neither ends engy's alerts nor raises any of SayGM.
		unseen := []string{"[WARN] raised (synthetic): ", "cannot-observe", "pg/inference-overruns"}
		seen := []string{cleared, "cannot-observe", "pg/inference-overruns"}
		told := len(watch.slack.Matching("inference/saygm"))
		if err := watch.source.SetReadable(ctx, "compute_charge", false); err != nil {
			t.Fatal(err)
		}
		watch.says(ctx, 0, unseen...)
		watch.passes(ctx, 4)
		if err := watch.source.SetReadable(ctx, "compute_charge", true); err != nil {
			t.Fatal(err)
		}
		watch.says(ctx, 0, seen...)
		malformed := watch.source.AddFault(monitort3.T3MonitorFaultArgs{Part: "monitor-signal-2.33-inference-overruns */", Change: func([]monitor.Row) []monitor.Row {
			return []monitor.Row{{"3", "saygm-" + userOvrR2, "4", "60000000000", "4", "0"}, {"3", "", "3", "60000000000", "3", "1"}}
		}})
		watch.says(ctx, 1, unseen...)
		watch.passes(ctx, 4)
		malformed.Clear()
		watch.says(ctx, 1, seen...)
		if more := watch.slack.Matching("inference/saygm"); len(more) != told {
			t.Errorf("what no ledger holds raised %q", more[len(more)-1].Text)
		}
		if ended := watch.slack.Matching(cleared, userOvrAlert("inference-overrun-surge", "engy")); len(ended) != 0 {
			t.Errorf("a monitor that could not observe ended %q", ended[0].Text)
		}
		watch.stop(ctx)
		if err := watch.slack.Party().Check(); err != nil {
			t.Error(err)
		}
		forbidden := append(userOvrIdForms(rows, dana, sam, lee, ida), "dana-watched", "sam-watched", "lee-watched", "ida-watched")
		watch.checkNames(ctx, alerts, forbidden)
		runs := func(count int, more ...userOvrCharge) []userOvrCharge {
			return append(more, userOvrCharge{model: userOvrDayWork, amount: userOvrDayWorkCharge, count: count})
		}
		ends := []*userOvrEnd{}
		for _, person := range []*userOvrPerson{dana, sam} {
			ends = append(ends, &userOvrEnd{people: []*userOvrPerson{person}, saygm: "paused", engy: "in use", charges: runs(3,
				userOvrCharge{model: "saygm-" + userOvrR2, amount: 85 * userOvrCent, count: 1}, userOvrCharge{model: "saygm-" + userOvrEarlier, amount: 80 * userOvrCent, count: 1},
				userOvrCharge{model: "engy-" + userOvrR2, amount: 2455 * userOvrCent, count: 1}),
				statements: slices.Concat(userOvrVaultLog(person.name), userOvrAgentsLog(person.name, 3)), alarms: map[string]int{userOvrAlarmMismatch: 3}})
		}
		world.end(ctx, []string{userOvrPastPrompt, userOvrPastAnswer}, append(ends,
			&userOvrEnd{people: []*userOvrPerson{lee}, saygm: "in use", engy: "in use", charges: userOvrPastCharges(1),
				statements: slices.Concat(userOvrVaultLog(lee.name), userOvrAgentsLog(lee.name, 1)), alarms: map[string]int{userOvrAlarmMismatch: 1, userOvrAlarmReceipts: 1}},
			&userOvrEnd{people: []*userOvrPerson{ida}, saygm: "in use", engy: "in use", charges: runs(1, userOvrCharge{model: "engy-" + userOvrR2, amount: 5105 * userOvrCent, count: 1}),
				statements: slices.Concat(userOvrVaultLog(ida.name), userOvrAgentsLog(ida.name, 1)), alarms: map[string]int{userOvrAlarmMismatch: 1, userOvrAlarmReceipts: 1}})...)
	})
}

// With a question open, Ana's terminal, her laptop's app and her phone show one state of her network's providers and
// write one answer: she stops SayGM on /dev/tty, reading what moves and what stops, and her phone uses it again. A script,
// a process under Claude Code and Cleo change nothing.
func TestE2eUserOvr9(t *testing.T) {
	runUserOvr(t, "OVR-9", userOvrClosedSettings(), func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-terminal", &userOvrTeamSettings{})
		ana, cleo := acme.ana, acme.cleo
		// SayGM's quick model has another to go to, and its costlier one has none
		ana.terminal.setModels(t, ctx, "--alternate="+userOvrSaygmFlash+"="+userOvrEngyFlash)
		ana.runPast(ctx, "build-helper", userOvrSaygmFlash, world.saygm, userOvrPast(userOvrPastAnswer))
		for _, screen := range ana.screens() {
			screen.hears(ctx, "saygm")
		}

		// 1. The question in ur status, and the providers with their last 30 days.
		const asks = "SayGM charged past a budget: ur compute providers"
		ana.checkPrints(ctx, []string{asks}, "status")
		shown := ana.checkPrints(ctx, []string{
			"SayGM (saygm)  in use  1 overruns in 30 days, $1.95 past budget",
			"$2.00 charged for build-helper, $1.95 past the reservation",
			"served saygm-" + userOvrR2 + ", declared saygm-" + userOvrFlash,
			"Keep using SayGM? Choose keep or stop.",
			"Engy (engy)  in use  0 overruns in 30 days, $0.00 past budget",
		}, "compute", "providers")
		if strings.Index(shown, "Engy (engy)") < strings.Index(shown, "SayGM (saygm)") {
			t.Errorf("ur lists Engy before SayGM:\n%s", shown)
		}
		ana.checkOneState(ctx, "with the question open")

		// Cleo's terminal lists the states alone, and refuses her stop.
		states := cleo.checkPrints(ctx, []string{"SayGM (saygm)  in use  0 overruns in 30 days, $0.00 past budget",
			"Your network's admins were asked whether to keep using SayGM.", "Engy (engy)  in use  0 overruns in 30 days, $0.00 past budget"}, "compute", "providers")
		for _, words := range []string{"$2.00", "$1.95", "build-helper", "agent of", "deepseek", "Choose keep or stop"} {
			if strings.Contains(states, words) {
				t.Errorf("Cleo's ur compute providers tells her %q:\n%s", words, states)
			}
		}
		if shown := cleo.checkPrints(ctx, nil, "status"); strings.Contains(shown, "SayGM") {
			t.Errorf("ur status asks Cleo for an answer:\n%s", shown)
		}
		cleo.refusedAtTerminal(ctx, "on an untagged administrator device", "compute", "providers", "stop", "saygm")

		// 3. Nor does a script stop it, or anything under Claude Code. A provider there isn't is told those there are.
		if output, err := ana.ur(ctx, "compute", "providers", "stop", "saygm"); err == nil || !strings.Contains(output, "this needs a terminal") {
			t.Errorf("with no terminal ur compute providers stop saygm printed %q, %v", output, err)
		}
		ana.refusedUnderClaudeCode(ctx, "compute", "providers", "stop", "saygm")
		ana.refusedAtTerminal(ctx, "choose a direct provider, engy or saygm", "compute", "providers", "stop", "saygym")
		if question := acme.question(ctx, 1, true); question.Revision != 1 || question.Paused {
			t.Errorf("a refused answer changed the question: %+v", question)
		}

		// 2. Ana's stop says what moves and what stops, and takes her answer from the terminal: first a no, then a yes.
		const stops = "Stop using SayGM for direct calls on this network?"
		readsImpact := func(shown string) {
			for _, line := range []string{userOvrSaygmFlash + " moves to engy", userOvrSaygmR2 + " stops"} {
				if !strings.Contains(shown, line) {
					t.Errorf("before it asks, ur compute providers stop saygm lacks %q:\n%s", line, shown)
				}
			}
			if moves := strings.Count(shown, " moves to "); moves != 1 {
				t.Errorf("ur compute providers stop saygm names %d moves, and Ana set one:\n%s", moves, shown)
			}
		}
		if _, err := ana.terminal.planConverse(t, ctx, userOvrConfirm(stops, "no", readsImpact), "compute", "providers", "stop", "saygm"); err == nil {
			t.Error("ur compute providers stop saygm took a no as done")
		}
		if _, saygm := ana.overruns(ctx, "saygm"); saygm.State != "in_use" || !saygm.Open || saygm.Revision != 1 {
			t.Errorf("after a no Ana's app shows %+v, want SayGM in use and the question open", saygm)
		}
		if output, err := ana.terminal.planConverse(t, ctx, userOvrConfirm(stops, "yes", readsImpact), "compute", "providers", "stop", "saygm"); err != nil {
			t.Fatalf("Ana stops SayGM at her terminal: %v: %s", err, output)
		}
		acme.follow(ctx, ana.caller)
		ana.checkOneState(ctx, "stopped at the terminal")
		if shown := ana.checkPrints(ctx, nil, "status"); strings.Contains(shown, "SayGM") {
			t.Errorf("ur status still asks Ana:\n%s", shown)
		}
		cleo.checkPrints(ctx, []string{"SayGM (saygm)  stopped"}, "compute", "providers")

		// 4. Her phone says who stopped it and when, and uses it again.
		answer, err := ana.phone.compute.Providers()
		providers := userOvrDecode[sidecar.ComputeOverrunsView](t, "Ana's phone's providers", answer, err).Providers
		index := slices.IndexFunc(providers, func(status *sidecar.ComputeProviderStatus) bool { return status.Provider == "saygm" })
		if index < 0 {
			t.Fatalf("Ana's phone lists no SayGM: %s", answer)
		}
		saygm := providers[index]
		laptop := ana.core().Identity().SidecarId
		at := time.UnixMilli(saygm.AnswerTimeMs).UTC()
		if since := at.Sub(world.computeLedgerWorld.clock.Now()).Abs(); saygm.State != "stopped" || saygm.AnsweredBy == nil || *saygm.AnsweredBy != laptop || time.Hour < since {
			t.Errorf("Ana's phone shows %+v, want stopped on her laptop %s just now", saygm, laptop)
		}
		ana.phone.checkAnsweredBy(ctx, "you")
		ana.checkPrints(ctx, []string{"SayGM (saygm)  stopped", "answered by you at " + at.Format(time.RFC3339) + ", 0 overruns since"}, "compute", "providers")
		cleo.runServed(ctx, cleo.open("harbor-watch", userOvrEngyFlash), userOvrEngyFlash, world.provider, userOvrAnswer("The build is green."))
		if err := ana.phone.compute.AnswerOverrun("saygm", "resume"); err != nil {
			t.Fatalf("Ana uses SayGM again on her phone: %v", err)
		}
		acme.follow(ctx, ana.phone.caller)
		ana.checkOneState(ctx, "in use again")
		ana.checkPrints(ctx, []string{"SayGM (saygm)  in use  1 overruns in 30 days, $1.95 past budget"}, "compute", "providers")
		cleo.runServed(ctx, cleo.open("harbor-notes", userOvrSaygmFlash), userOvrSaygmFlash, world.saygm, userOvrAnswer("The notes are sorted."))

		// 5. The overrun stays on its charge.
		world.bookNetworks(ctx, acme.networkId)
		ana.checkPrints(ctx, []string{userOvrPastNote("build-helper's")}, "compute", "charges")
		if shown := cleo.checkPrints(ctx, nil, "compute", "charges"); strings.Contains(shown, "SayGM charged") || strings.Contains(shown, "build-helper") {
			t.Errorf("Cleo's ur compute charges lists Ana's:\n%s", shown)
		}
		world.end(ctx, []string{userOvrPastPrompt, userOvrPastAnswer, "The build is green.", "The notes are sorted."}, &userOvrEnd{people: []*userOvrPerson{ana, cleo},
			saygm: "in use", engy: "in use", charges: append(userOvrPastCharges(1), userOvrCharge{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1},
				userOvrCharge{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 1}),
			statements: slices.Concat(userOvrTeamLog(), userOvrAgentsLog("Ana", 1), userOvrAgentsLog("Cleo", 2)), alarms: map[string]int{userOvrAlarmMismatch: 1}})
	})
}

// Build-helper's call at SayGM is charged $1.95 past its day. Ana, Ben, Fay, Gil, Ivy and Noa read whose it was, the
// budget, the amounts and both models on their own devices. Cleo reads the same of her own call, and Dee the question's
// state alone. A second overrun pauses SayGM, whose next request is never made. Cleo's agent reads what it spent, and
// never the question. SayGM is sent no more than before, and the broker's rows hold what §2.8 lists.
func TestE2eUserOvr10(t *testing.T) {
	settings := userOvrClosedSettings()
	// eight people enroll, each with a laptop, a vault and an app
	settings.Timeout = 9 * time.Minute
	runUserOvr(t, "OVR-10", settings, func(ctx context.Context, world *userOvrWorld) {
		t := world.t
		acme := world.openTeam(ctx, "acme-roles", &userOvrTeamSettings{})
		cleo := acme.cleo
		roles := acme.openRoles(ctx)
		helper, helperId := cleo.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, userOvrLeft)
		before := len(world.saygm.Calls())
		cleo.runEnded(ctx, helper, userOvrSaygmFlash, world.saygm, userOvrPast(userOvrPastAnswer))
		for _, person := range roles {
			if person.answers {
				person.hears(ctx, "saygm")
			}
		}

		// 1. Everyone reads the overrun and the charge on their own device.
		charged := world.directRows(ctx, acme.networkId)
		if len(charged) != 1 {
			t.Fatalf("acme has %d charges at its sellers, want build-helper's one", len(charged))
		}
		row := charged[0]
		if row.agentId == nil || *row.agentId != helperId || row.memberId == nil || *row.memberId != cleo.member.MemberId || row.sidecarId != cleo.core().Identity().SidecarId ||
			row.provider != 3 || row.catalogId != "saygm-"+userOvrR2 || row.declaredId != "saygm-"+userOvrFlash || row.bindingBudget != "agent_day" ||
			row.amount != userOvrPastCharge || row.overrun != userOvrPastBudget {
			t.Errorf("the broker keeps the charge as %+v", row)
		}
		past := &sidecar.ComputeOverrunItem{AgentId: &helperId, MemberId: &cleo.member.MemberId, Provider: 3, ProviderSlug: "saygm",
			CatalogId: row.catalogId, DeclaredId: row.declaredId, BindingBudget: row.bindingBudget, AmountNanoUsd: row.amount, OverrunNanoUsd: row.overrun}
		cleo.checkOverrun(ctx, past, "build-helper")
		cleo.checkPrints(ctx, []string{userOvrPastNote("build-helper's")}, "compute", "charges")
		acme.checkRoles(ctx, roles, past, "in_use", 1)

		// 2. A second overrun pauses SayGM, and build-helper's next call to it goes nowhere.
		doc := cleo.open("doc-writer", userOvrSaygmFlash)
		cleo.runPast(ctx, "test-runner", userOvrSaygmFlash, world.saygm, userOvrPast(userOvrPastAnswer))
		acme.checkStates(ctx, roles, "paused", 2)
		cleo.refused(ctx, doc, userOvrSaygmFlash, userOvrPastPrompt, "SayGM is paused for your network")
		request := directFixtureRequest()
		request.Model = userOvrSaygmFlash
		requireDirectInferError(t, callDirect(ctx, cleo.caller, request).err, sidecar.InferErrorModelRefused, "provider_paused")
		world.checkBrokerRefuses(ctx, cleo.caller, computeservice.ComputeDirectRefusedPaused)
		if calls := len(world.saygm.Calls()) - before; calls != 2 {
			t.Errorf("SayGM was sent %d calls, want the two that ran past", calls)
		}

		// Cleo's agent asks what it has spent, in its run and over MCP, and hears nothing of the question.
		keeper := cleo.open("book-keeper", userOvrEngyFlash, sidecar.HarnessToolComputeBalance, sidecar.AgentToolWorkPlan)
		if done := cleo.earlier(ctx, cleo.billed(ctx, keeper), userOvrEngyEarlier, world.provider, userOvrServed("Balanced.", "", 100_000, 5_000)); done.err != nil {
			t.Fatalf("book-keeper's earlier work: %v", done.err)
		}
		const ask, said = "How much may you still spend today?", "Four dollars and a cent."
		told := cleo.askTool(ctx, keeper, world.provider, ask, "balance", sidecar.HarnessToolComputeBalance, `{}`, said)
		cleo.answered(ctx, keeper, said, userOvrEngyFlash)
		cleo.settled(ctx)
		if !strings.Contains(told, "Your budget for the day: $5.00, $4.01 left.") {
			t.Errorf("compute_balance tells book-keeper %s", told)
		}
		for reader, told := range map[string]string{"book-keeper": told, "an agent over MCP": userOvrMcpBalance(ctx, t, cleo.openMcp(ctx))} {
			for _, words := range []string{"SayGM", "saygm", "overrun", "paused"} {
				if strings.Contains(told, words) {
					t.Errorf("compute_balance tells %s %q: %s", reader, words, told)
				}
			}
		}

		// Ben keeps SayGM. The question's row holds the provider, its counts and sums, his answer and his device's id.
		ben := roles[1]
		ben.answer(ctx, "saygm", "keep")
		question := acme.question(ctx, 2, false)
		if question.OverrunNanoUsd != 2*userOvrPastBudget || question.Answer != "keep" || question.AnswerTime == nil || question.SidecarId == nil ||
			*question.SidecarId != ben.core().Identity().SidecarId {
			t.Errorf("the broker keeps the question as %+v, want Ben's Keep using", question)
		}
		acme.checkStates(ctx, roles, "kept", 2)
		for _, person := range roles {
			switch _, saygm := person.overruns(ctx, "saygm"); {
			case person == ben:
				person.checkAnsweredBy(ctx, "you")
			case person.readsAll:
				// by his device's opaque id: a device names another member only where the network's policy does (§9.13)
				if saygm.AnsweredBy == nil || *saygm.AnsweredBy != ben.core().Identity().SidecarId || saygm.AnsweredByName == nil || saygm.AnsweredByName.Text == "you" {
					t.Errorf("%s, %s, reads that SayGM was answered by %v, %+v", person.name, person.role, saygm.AnsweredBy, saygm.AnsweredByName)
				}
			case saygm.AnsweredBy != nil || saygm.AnsweredByName != nil:
				t.Errorf("%s, %s, reads who decided: %+v", person.name, person.role, saygm)
			}
		}

		// SayGM's requests say the same as before its overrun, and name no one.
		cleo.runServed(ctx, cleo.open("harbor-notes", userOvrSaygmFlash), userOvrSaygmFlash, world.saygm, userOvrAnswer("The notes are sorted."))
		acme.checkRequests(ctx, before, roles)
		people := []*userOvrPerson{}
		for _, person := range roles {
			people = append(people, person.userOvrPerson)
		}
		world.end(ctx, []string{userOvrPastPrompt, userOvrPastAnswer, ask, said, "The notes are sorted."}, &userOvrEnd{people: append(people, cleo),
			saygm: "kept", engy: "in use", charges: append(userOvrPastCharges(2), userOvrCharge{model: "engy-" + userOvrEarlier, amount: userOvrEarlierWorst, count: 1},
				userOvrCharge{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 3}, userOvrCharge{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 1}),
			statements: slices.Concat(userOvrTeamLog(), userOvrAdmitLog(6), []string{"admin_set by Ana's laptop"}, userOvrVaultLog("Ben", "Fay", "Gil", "Dee", "Ivy", "Noa"),
				userOvrAgentsLog("Cleo", 5)), alarms: map[string]int{userOvrAlarmMismatch: 2}})
	})
}
