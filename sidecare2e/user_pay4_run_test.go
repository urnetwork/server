//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-4's agents: a run that reaches its $5 a day offers the raise and goes on after the phone's yes, parallel calls
// meet the agent's, the device's and the member's caps at once, and a raise approved after midnight lifts the new day.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The costlier direct model with a window an agent's prompt fits: 65,536 input and 4,096 output tokens at $2 per
	// million are one call's reservation.
	userPay4AgentModel   = "engy-" + directFixtureOther + "-off"
	userPay4AgentReserve = (65_536 + 4_096) * 2_000
	// What the broker charges directFixtureTurn's 70 input and 20 output tokens at that price.
	userPay4AgentCharge = (70 + 20) * 2_000
	userPay4Day         = computemodel.ComputeBudgetPeriodDay
)

// Dana's laptop and phone over the private direct provider, and the phone's side of an approval.
type userPay4Devices struct {
	*directComputeWorld
	laptop, phone *directComputeCaller
	networkId     sidecar.Id
	approval      *computeBudgetApproval
}

// Restarts the broker and waits until it knows the laptop again: a direct call asks a broker that has not read the
// network's config yet only three times in as many seconds.
func (self *userPay4Devices) restartBroker(ctx context.Context) {
	self.t.Helper()
	self.directComputeWorld.restartBroker(ctx)
	self.awaitCaller(ctx, self.laptop.device)
}

// Runs PAY-4 on the person's devices, with 200 credits.
func runUserPay4Devices(t *testing.T, checkpoints int, prepare func(t testing.TB), body func(ctx context.Context, run *userPayRun, devices *userPay4Devices)) {
	t.Helper()
	runUserPayDevices(t, "PAY-4", checkpoints, 200*computeLedgerCredit, prepare, body)
}

// Runs body in a child process, which trusts the private broker's certificate, on a ledger at that certificate's host.
// The device's own broker client reaches no other.
func runUserPayLedger(t *testing.T, name string, checkpoints int, prepare func(t testing.TB), body func(ctx context.Context, run *userPayRun, ledger *computeLedgerWorld)) {
	t.Helper()
	run := readUserPayRun(t, name, checkpoints)
	if os.Getenv(computeBudgetChildEnv) != strconv.Itoa(os.Getppid()) {
		timeout := defaultE2eHostsSettings().CaseTimeout
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String())
		command.SysProcAttr = daemonSession()
		command.Env = append(os.Environ(), computeBudgetChildEnv+"="+strconv.Itoa(os.Getpid()),
			"BY_LOG_LOGTOSTDERR=false", "BY_LOG_STDERRTHRESHOLD=FATAL")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated %s test: %v\n%s", name, err, output)
		}
		reportCaseCloseChild(t, output)
		run.qualify(t, output, true)
		return
	}
	tlsConfig := computeBudgetTLS(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		if prepare != nil {
			prepare(t)
		}
		listener, port := listenForComputeBudget(t)
		defer listener.Close()
		ledger := newComputeLedgerWorldOnDomain(t, net.JoinHostPort(computeBudgetDomain, port))
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		brokerTls := startComputeBudgetTLS(listener, tlsConfig, &worldLb{block: ledger.Block(worldBlockComputeLedger)})
		defer brokerTls.Close()
		body(ctx, run, ledger)
	})
	run.qualify(t, nil, false)
}

// Runs body on two of Dana's devices over the private direct provider, with fundingNanoUsd of paid credit.
func runUserPayDevices(t *testing.T, name string, checkpoints int, fundingNanoUsd int64, prepare func(t testing.TB), body func(ctx context.Context, run *userPayRun, devices *userPay4Devices)) {
	t.Helper()
	runUserPayLedger(t, name, checkpoints, prepare, func(ctx context.Context, run *userPayRun, ledger *computeLedgerWorld) {
		t := ledger.t
		world := newDirectComputeWorld(t, ctx, ledger)
		world.publishUserPay4Catalog(ctx)
		world.provider.SetBalance(world.signer.key.Hotkey(), 100_000_000)
		callers := world.addCallersWithFunding(ctx, "dana-agents", 2, fundingNanoUsd)
		devices := &userPay4Devices{directComputeWorld: world, laptop: callers[0], phone: callers[1],
			networkId: callers[0].device.Sidecar().Identity().NetworkId}
		world.confirmDirect(ctx, devices.laptop)
		if err := devices.laptop.InstallOnDevice(); err != nil {
			t.Fatalf("install the laptop's direct route: %v", err)
		}
		devices.approval = userPayBudgetApprovals(ctx, ledger, devices.laptop.device, devices.phone.device)
		body(ctx, run, devices)
	})
}

// Gives the costlier fixture model a window an agent's prompt fits, at its own price.
func (self *directComputeWorld) publishUserPay4Catalog(ctx context.Context) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture catalog: %v", err)
	}
	version := versions[0]
	index := slices.IndexFunc(version.Answer.Models, func(model *protocol.InferCatalogModel) bool {
		return model.Model == directFixtureOther
	})
	if index < 0 || len(version.Exposures) != 1 || version.Exposures[0].ModelId != directFixtureOther {
		t.Fatal("the fixture catalog has no costlier direct model")
	}
	model := version.Answer.Models[index]
	model.ContextWindow, model.MaxOutput, model.Tools = 65_536, 4_096, true
	version.Exposures[0].WorstCaseNanoUsd = userPay4AgentReserve
	version.Version++
	version.PublishedTime = self.clock.Now()
	version.ExposureTime = version.PublishedTime
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatalf("publish the agents' catalog: %v", err)
	}
	self.restartBroker(ctx)
}

// Deploys the broker again on the same stores.
func (self *directComputeWorld) restartBroker(ctx context.Context) {
	self.t.Helper()
	self.restartBlock(worldBlockComputeLedger)
	self.awaitBroker(ctx)
}

// Holds amount in the ledger as agentId's TEE call from Dana's laptop, against lines.
func (self *userPay4Devices) hold(ctx context.Context, agentId sidecar.Id, amount int64) *computeledger.ComputeHoldAnswer {
	self.t.Helper()
	return self.holdAgent(ctx, self.laptop.device.Sidecar().Identity(), self.laptop.device.MemberId, agentId, amount)
}

// Asks the ledger for amount, for an agent on a member's device.
func (self *directComputeWorld) holdAgent(ctx context.Context, identity *sidecar.SidecarIdentity, memberId, agentId sidecar.Id, amount int64) *computeledger.ComputeHoldAnswer {
	t := self.t
	t.Helper()
	subjects := &computeledger.ComputeBudgetSubjects{NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference,
		SidecarId: identity.SidecarId, AgentId: &agentId, MemberId: &memberId}
	lines, err := self.ledger.budgets(ctx, subjects)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := computeledger.ComputeHold(self.env, ctx, self.computeLedgerWorld.settings, &computeledger.ComputeHoldRequest{
		NetworkId: identity.NetworkId, SidecarId: identity.SidecarId, MemberId: &memberId, AgentId: &agentId,
		SubjectRef: sidecar.NewId(), Provider: 1, HoldNanoUsd: amount, ReserveNanoUsd: amount,
		Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee, Lines: lines, Budgets: self.ledger.budgets,
	})
	if err != nil {
		t.Fatalf("hold %s for the agent: %v", sidecar.ComputeMoneyText(amount), err)
	}
	return answer
}

// Charges agentId's earlier work of the day.
func (self *userPay4Devices) spend(ctx context.Context, agentId sidecar.Id, amount int64) {
	self.t.Helper()
	self.spendAgent(ctx, self.laptop.device.Sidecar().Identity(), self.laptop.device.MemberId, agentId, amount)
}

// Charges the earlier work of the day of an agent on a member's device.
func (self *directComputeWorld) spendAgent(ctx context.Context, identity *sidecar.SidecarIdentity, memberId, agentId sidecar.Id, amount int64) {
	t := self.t
	t.Helper()
	hold := self.holdAgent(ctx, identity, memberId, agentId, amount)
	if !hold.Admitted {
		t.Fatalf("the agent's earlier work was refused: %+v", hold.Refusal)
	}
	if err := self.reportInference(ctx, &computeledger.ComputeSettleRequest{
		NetworkId: identity.NetworkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: self.ledger.budgets,
		Outcome: &computeledger.ComputeOutcome{
			Units:         computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20},
			AmountNanoUsd: amount, CostNanoUsd: amount / 2, EndTime: hold.StartTime, SettleTime: hold.StartTime,
		},
	}, true); err != nil {
		t.Fatalf("charge the agent's earlier work: %v", err)
	}
}

// Checks the ledger refuses agentId amount and names budget's line for the day.
func (self *userPay4Devices) requireRefusedBy(ctx context.Context, agentId sidecar.Id, amount int64, budget string) {
	self.t.Helper()
	answer := self.hold(ctx, agentId, amount)
	if answer.Admitted || answer.Refusal == nil || answer.Refusal.Reason != computeledger.ComputeRefusalBudget ||
		answer.Refusal.Line == nil || answer.Refusal.Line.Budget != budget || answer.Refusal.Line.Period != userPay4Day {
		self.t.Fatalf("%s more was not refused by the %s's day: %+v", sidecar.ComputeMoneyText(amount), budget, answer)
	}
}

// The cap a raise wrote for subjectId's day, whether one did.
func (self *userPay4Devices) raisedDay(ctx context.Context, subjectId sidecar.Id, at time.Time) (int64, bool) {
	t := self.t
	t.Helper()
	redis, err := self.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	field, err := computemodel.ComputeBudgetRaiseField(userPay4Day, at)
	if err != nil {
		t.Fatal(err)
	}
	value, found, err := redis.HashGet(ctx, computemodel.ComputeBudgetKey(self.networkId, subjectId), field)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return 0, false
	}
	amount, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		t.Fatalf("the raised cap reads %q", value)
	}
	return amount, true
}

// The registered agent a run is billed to, as the phone verifies its card.
func (self *userPay4Devices) billingAgent(ctx context.Context, agent sidecar.HarnessAgent) sidecar.Id {
	self.t.Helper()
	return userPay4AgentId(ctx, self.t, self.laptop.device.Sidecar(), agent)
}

// The id an agent of core's Harness is registered under.
func userPay4AgentId(ctx context.Context, t testing.TB, core *sidecar.Sidecar, agent sidecar.HarnessAgent) sidecar.Id {
	t.Helper()
	client, err := core.AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	card, err := client.Card(ctx, sidecar.AgentName(agent.Name()))
	if err != nil || card == nil || card.Card == nil || card.Card.AgentId == (sidecar.Id{}) {
		t.Fatalf("read %s's registered card: %v", agent.Name(), err)
	}
	return card.Card.AgentId
}

// The direct calls the laptop kept, each settled by the test before the run reads on.
type userPay4Settlement struct {
	kept    chan *sidecar.InferDirectCall
	settled chan struct{}
}

// Holds each served call at its hand-off until the test settles it, so the agent's next call meets a charge and not
// a reservation.
func (self *userPay4Devices) settleInOrder() *userPay4Settlement {
	settlement := &userPay4Settlement{kept: make(chan *sidecar.InferDirectCall), settled: make(chan struct{})}
	self.laptop.keeps.onKeep(func(ctx context.Context, call *sidecar.InferDirectCall) {
		select {
		case settlement.kept <- call:
		case <-ctx.Done():
			return
		}
		select {
		case <-settlement.settled:
		case <-ctx.Done():
		}
	})
	return settlement
}

// Settles the next served call at charge, after before.
func (self *userPay4Devices) settleNext(ctx context.Context, settlement *userPay4Settlement, charge int64, before func()) {
	t := self.t
	t.Helper()
	select {
	case call := <-settlement.kept:
		if before != nil {
			before()
		}
		if got := self.settleReceipt(ctx, call); got == nil || got.State != computeledger.ComputeSettleSettled || !got.Projected ||
			got.Outcome == nil || got.Outcome.AmountNanoUsd != charge || got.Outcome.AbsorbedNanoUsd != 0 {
			t.Fatalf("the ledger did not settle %s: %+v", sidecar.ComputeMoneyText(charge), got)
		}
	case <-ctx.Done():
		t.Fatalf("the agent's call was never served: %v", ctx.Err())
	}
	select {
	case settlement.settled <- struct{}{}:
	case <-ctx.Done():
		t.Fatalf("the run did not read on after its settlement: %v", ctx.Err())
	}
}

// One answer whose receipt charges the whole reservation, with nothing past it.
func userPay4AgentTurn(text string) *computetest.FakeInferenceTurn {
	turn := directFixtureTurn()
	turn.Deltas = []string{text}
	turn.ReceiptChargeMicro = userPay4AgentReserve / 1_000
	return turn
}

// Dana's answer on her phone's app, which shows whose budget is raised, from what and to what, and summary among the
// agent's own words.
func (self *userPay4Devices) answerOnPhone(ctx context.Context, approvalId, agentId sidecar.Id, summary, decision string) *sidecar.StoredCanonicalAction {
	t := self.t
	t.Helper()
	stored, _ := self.approval.review(ctx, approvalId)
	approvals := sdk.NewSidecarApprovalsForTest(t, self.phone.device.Sidecar())
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	raise := fmt.Sprintf("Raise agent %x's budget to $10.00 a day, from $5.00", agentId.Bytes())
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Refused != "" || shown.Uses != 1 || !shown.Decisions.Contains(decision) ||
		!strings.Contains(shown.Text, raise) || !strings.Contains(shown.Text, summary) {
		t.Fatalf("Dana's phone does not show %q for her answer: %+v", raise, shown)
	}
	s12SdkResult(ctx, t, "answer the raise on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, decision, callback)
	})
	self.approval.deliver(ctx)
	return stored.Action
}

// Checks one day raise from $5 to $10 of agentId's in stored.
func requireUserPay4Raise(t testing.TB, stored *sidecar.StoredCanonicalAction, agentId sidecar.Id) {
	t.Helper()
	budget := stored.Action.GetBudget()
	if budget == nil || !bytes.Equal(budget.GetAgentId(), agentId.Bytes()) || budget.GetPeriod() != uint32(userPay4Day) ||
		budget.GetAmount() != uint64(10*computeLedgerCredit) {
		t.Fatalf("the approval asks %+v, want the agent's day at $10", budget)
	}
}

// Dana's agent spends its $5 in the middle of a task. Its run says which budget ran out and offers the raise, Dana's
// yes on the phone stores it once, and the same run goes on.
func TestE2eUserPay4Run(t *testing.T) {
	closing := newPayBudgetClose(t, "PAY-4")
	runUserPay4Devices(t, 2, nil, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		core := devices.laptop.device.Sidecar()
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: "dana-inventory", Model: userPay4AgentModel, Tools: []string{"read"},
			Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), DayNanoUsd: uint64(5 * computeLedgerCredit)},
		})
		if err != nil {
			t.Fatalf("start Dana's agent: %v", err)
		}
		defer agent.Close()
		detach := harness.UiBroker().AttachPerson(agent.Run().Id())
		defer detach()
		events := make(chan *sidecar.HarnessEvent, 256)
		unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
			select {
			case events <- event:
			case <-ctx.Done():
			}
		})
		defer unsubscribe()
		agentId := devices.billingAgent(ctx, agent)

		// Today's earlier work leaves room for one more reservation.
		const earlier = 5*computeLedgerCredit - userPay4AgentReserve - userPay4AgentReserve/2
		devices.spend(ctx, agentId, earlier)
		const firstAnswer, secondAnswer = "The first shelf holds nine boxes.", "The second shelf holds four boxes."
		first := userPay4AgentTurn(firstAnswer)
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		first.Stall = stall
		devices.provider.Script(first, userPay4AgentTurn(secondAnswer))
		settlement := devices.settleInOrder()
		if err := agent.Prompt(ctx, "Count the first shelf.", nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("the agent's first call never reached the provider: %v", ctx.Err())
		}
		agent.FollowUp("Count the second shelf.")
		stall.Release()
		devices.settleNext(ctx, settlement, userPay4AgentReserve, nil)

		// Mid-task the second call is refused, and the run asks Dana.
		request := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
		if request == nil || request.Method != sidecar.HarnessUiSelect || !slices.Contains(request.Options, sidecar.HarnessFailureRaiseBudget) ||
			!strings.Contains(request.Message, "the agent budget for the day ran out") {
			t.Fatalf("the run did not name the agent's day and offer its raise: %+v", request)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
		if calls := len(devices.provider.Calls()); calls != 1 {
			t.Fatalf("the provider served %d calls past the agent's $5 a day", calls)
		}
		choice := sidecar.HarnessFailureRaiseBudget
		if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: request.Id, Value: &choice}); err != nil {
			t.Fatalf("choose the raise: %v", err)
		}
		var approvalText string
		if !awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventApprovalPending).Decode("approvalId", &approvalText) {
			t.Fatal("the run's raise names no approval")
		}
		approvalId, err := sidecar.ParseId(approvalText)
		if err != nil {
			t.Fatal(err)
		}
		// Choosing it in the run is not the approval.
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
		run.at(0, func() { devices.restartBroker(ctx) })
		requireUserPay4Raise(t, devices.answerOnPhone(ctx, approvalId, agentId, "", sdk.SidecarDecisionApprove), agentId)
		devices.settleNext(ctx, settlement, userPay4AgentReserve, func() {
			run.at(1, func() { devices.restartBroker(ctx) })
		})
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		if answer, stop, _ := awaitUserPay4End(t, ctx, events); stop != sidecar.HarnessStopEnded || answer != secondAnswer {
			t.Fatalf("the raised run ended with %s and %q", stop, answer)
		}
		if calls := len(devices.provider.Calls()); calls != 2 || devices.provider.Remaining() != 0 {
			t.Fatalf("the provider served %d calls, want the refused one once more", calls)
		}

		// One raise, of that agent's day alone.
		now := devices.computeLedgerWorld.clock.Now()
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		if raised, found := devices.raisedDay(ctx, agentId, now); !found || raised != 10*computeLedgerCredit {
			t.Fatalf("the agent's day is %s, want $10", sidecar.ComputeMoneyText(raised))
		}
		if _, found := devices.raisedDay(ctx, core.Identity().SidecarId, now); found {
			t.Fatal("the agent's raise lifted its device")
		}
		other := sidecar.NewId()
		devices.requireRefusedBy(ctx, other, 5*computeLedgerCredit+10_000_000, computemodel.ComputeBudgetAgent)
		spent := int64(earlier + 2*userPay4AgentReserve)
		devices.requireRefusedBy(ctx, agentId, 10*computeLedgerCredit-spent+10_000_000, computemodel.ComputeBudgetAgent)
		if items, err := devices.approval.approvals.Pending(ctx); err != nil || len(items) != 0 {
			t.Fatalf("Dana's phone still shows %d requests: %v", len(items), err)
		}
		balance, err := devices.client(devices.laptop.device).Balance(ctx)
		if err != nil || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != 200*computeLedgerCredit-spent {
			t.Fatalf("the balance after the run: %+v, %v", balance, err)
		}
		checkUserPayPrivacy(t, devices.World, devices.serviceLog, "Count the first shelf.", firstAnswer, "Count the second shelf.", secondAnswer)
		// the worker books what the settled calls cost
		devices.computeLedgerWorld.book(ctx, devices.networkId, 3)
		closing.plantPayWords("Count the first shelf.", firstAnswer, "Count the second shelf.", secondAnswer)
		closing.finishPayWallet(ctx, t, devices.laptop.network, 200*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spent}, "repo_create(agents)", "repo_create(agent)")
	})
}

// The agent's last words before its run settles, with why it stopped.
func awaitUserPay4End(t testing.TB, ctx context.Context, events <-chan *sidecar.HarnessEvent) (answer, stop, message string) {
	t.Helper()
	for {
		select {
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventMessageEnd:
				if said := event.Message(); said != nil && said.Role() == sidecar.HarnessPiRoleAssistant {
					answer = said.Text()
				}
			case sidecar.HarnessEventAgentSettled:
				if !event.Decode("stopReason", &stop) {
					t.Fatal("the settled run names no stop reason")
				}
				event.Decode("errorMessage", &message)
				return answer, stop, message
			}
		case <-ctx.Done():
			t.Fatalf("the run never settled: %v", ctx.Err())
		}
	}
}

// Twelve calls at once from three agents: no cap is passed, each refusal is the right one, and what is refused after
// the charges names the member's day.
func TestE2eUserPay4Parallel(t *testing.T) {
	closing := newPayBudgetClose(t, "PAY-4")
	runUserPay4Devices(t, 2, nil, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		identity := devices.laptop.device.Sidecar().Identity()
		runs, err := devices.laptop.device.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		// Two calls an agent, four for the device and four for its member.
		const agents, callsEach, agentRoom, memberRoom = 3, 4, 2, 4
		agentIds := make([]sidecar.Id, agents)
		requests := []*sidecar.InferRequest{}
		lines := func(agentId *sidecar.Id) []*computemodel.ComputeBudgetLine {
			lines := []*computemodel.ComputeBudgetLine{
				{SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetCeiling, Period: userPay4Day, CapNanoUsd: memberRoom * userPay4AgentReserve},
				{SubjectId: devices.laptop.device.MemberId, Budget: "member", Period: userPay4Day, CapNanoUsd: memberRoom * userPay4AgentReserve},
			}
			if agentId != nil {
				lines = append(lines, &computemodel.ComputeBudgetLine{SubjectId: *agentId, Budget: computemodel.ComputeBudgetAgent,
					Period: userPay4Day, CapNanoUsd: agentRoom * userPay4AgentReserve})
			}
			return lines
		}
		devices.ledger.setLines(func(subjects *computeledger.ComputeBudgetSubjects) []*computemodel.ComputeBudgetLine {
			return lines(subjects.AgentId)
		})
		for index := range agentIds {
			agentIds[index] = sidecar.NewId()
			runId := sidecar.NewId()
			if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "pay-parallel"}); err != nil {
				t.Fatal(err)
			}
			for range callsEach {
				request := directFixtureRequest()
				request.Model, request.RunId, request.AgentId = userPay4AgentModel, &runId, &agentIds[index]
				requests = append(requests, request)
			}
		}
		stalls := []*computetest.ScriptedStall{}
		for range requests {
			turn, stall := userPay4AgentTurn(directFixtureAnswer), computetest.NewScriptedStall(1)
			defer stall.Release()
			turn.Stall = stall
			stalls = append(stalls, stall)
			devices.provider.Script(turn)
		}

		type result struct {
			agentId sidecar.Id
			answer  directFixtureResult
		}
		results := make(chan result, len(requests))
		start := make(chan struct{})
		var calls sync.WaitGroup
		for _, request := range requests {
			calls.Go(func() {
				<-start
				results <- result{agentId: *request.AgentId, answer: callDirect(ctx, devices.laptop, request)}
			})
		}
		close(start)
		// Every refused call answers while the admitted ones still stream.
		for range len(requests) - memberRoom {
			select {
			case got := <-results:
				requireDirectInferError(t, got.answer.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
			case <-ctx.Done():
				t.Fatalf("the refused calls did not answer: %v", ctx.Err())
			}
		}
		devices.heldDirect(ctx, devices.laptop, memberRoom*userPay4AgentReserve)
		run.at(0, func() { devices.restartBroker(ctx) })
		for _, stall := range stalls {
			stall.Release()
		}
		calls.Wait()
		admitted := map[sidecar.Id]int{}
		for range memberRoom {
			got := <-results
			if got.answer.err != nil || got.answer.text != directFixtureAnswer {
				t.Fatalf("an admitted call did not finish: %+v", got.answer)
			}
			admitted[got.agentId]++
		}
		for agentId, count := range admitted {
			if agentRoom < count {
				t.Fatalf("agent %s passed its cap with %d calls", agentId, count)
			}
		}
		if served := len(devices.provider.Calls()); served != memberRoom {
			t.Fatalf("the provider served %d calls, want %d", served, memberRoom)
		}

		kept, _ := devices.laptop.keeps.snapshot()
		if len(kept) != memberRoom {
			t.Fatalf("the laptop kept %d calls, want %d", len(kept), memberRoom)
		}
		for _, call := range kept {
			if got := devices.settleReceipt(ctx, call); got == nil || got.State != computeledger.ComputeSettleSettled ||
				got.Outcome.AmountNanoUsd != userPay4AgentReserve || got.Outcome.AbsorbedNanoUsd != 0 {
				t.Fatalf("a parallel call did not settle in full: %+v", got)
			}
		}
		run.at(1, func() { devices.restartBroker(ctx) })
		devices.heldDirect(ctx, devices.laptop, 0)
		for agentId, count := range admitted {
			requireUserPay4Charged(ctx, devices, agentId, computemodel.ComputeBudgetAgent, int64(count)*userPay4AgentReserve)
		}
		requireUserPay4Charged(ctx, devices, identity.SidecarId, computemodel.ComputeBudgetCeiling, memberRoom*userPay4AgentReserve)
		requireUserPay4Charged(ctx, devices, devices.laptop.device.MemberId, "member", memberRoom*userPay4AgentReserve)

		// The device's day and the member's are charged to their caps, and a refusal names one that is.
		for _, request := range requests {
			refused := requireDirectInferError(t, callDirect(ctx, devices.laptop, request).err,
				sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
			spent := map[string]bool{"member": true, computemodel.ComputeBudgetCeiling: true,
				computemodel.ComputeBudgetAgent: admitted[*request.AgentId] == agentRoom}
			if !spent[refused.Budget] || refused.Period != userPay4Day.String() {
				t.Fatalf("the refusal names the %s budget for the %s, which has room", refused.Budget, refused.Period)
			}
		}
		if served := len(devices.provider.Calls()); served != memberRoom {
			t.Fatal("a call passed the member's and the device's spent day")
		}
		// the worker books what the settled calls cost
		devices.computeLedgerWorld.book(ctx, devices.networkId, 4)
		closing.finishPayWallet(ctx, t, devices.laptop.network, 200*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: memberRoom * userPay4AgentReserve})
	})
}

// Checks subjectId's line counts amount today and holds nothing.
func requireUserPay4Charged(ctx context.Context, devices *userPay4Devices, subjectId sidecar.Id, budget string, amount int64) {
	t := devices.t
	t.Helper()
	redis, err := devices.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	period, err := computemodel.ComputeBudgetPeriodField(userPay4Day, devices.computeLedgerWorld.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	key := computemodel.ComputeBudgetKey(devices.networkId, subjectId)
	if charged, _, err := redis.HashGet(ctx, key, "c:"+budget+":"+period); err != nil || string(charged) != strconv.FormatInt(amount, 10) {
		t.Fatalf("the %s line counted %q, want %d: %v", budget, charged, amount, err)
	}
	if _, found, err := redis.HashGet(ctx, key, "r:"+budget+":"+period); err != nil || found {
		t.Fatalf("the %s line kept a reservation: %v", budget, err)
	}
}

// Dana's agent asks before midnight UTC and she says yes after it: the raise lifts the day it is taken in, the day
// before keeps its cap, and asking again adds nothing.
func TestE2eUserPay4Midnight(t *testing.T) {
	closing := newPayBudgetClose(t, "PAY-4")
	runUserPay4Devices(t, 2, nil, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		devices.computeLedgerWorld.redis.followsClock.Store(true)
		agentId := sidecar.NewId()
		asked := devices.computeLedgerWorld.clock.Now().UTC()
		devices.spend(ctx, agentId, 5*computeLedgerCredit)
		devices.requireRefusedBy(ctx, agentId, computeLedgerCredit, computemodel.ComputeBudgetAgent)
		approvalId := devices.approval.file(ctx, &sidecar.ComputeBudgetRaiseArgs{
			AgentId: &agentId, Period: "day", CurrentNanoUsd: 5 * computeLedgerCredit, AmountNanoUsd: 10 * computeLedgerCredit,
			Summary: "Finish tonight's inventory",
		}, 0)
		run.at(0, func() { devices.restartBroker(ctx) })
		midnight := asked.Truncate(24*time.Hour).AddDate(0, 0, 1)
		devices.computeLedgerWorld.clock.AdvanceTo(midnight)
		stored := devices.answerOnPhone(ctx, approvalId, agentId, "Finish tonight's inventory", sdk.SidecarDecisionApprove)
		requireUserPay4Raise(t, stored, agentId)
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
		outcome, err := devices.approval.run(ctx, stored)
		if err != nil || outcome.State != sidecar.ApprovalOutcomeDone || outcome.Err != nil {
			t.Fatalf("the raise after midnight: %+v, %v", outcome, err)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		run.at(1, func() { devices.restartBroker(ctx) })
		if _, found := devices.raisedDay(ctx, agentId, asked); found {
			t.Fatal("the raise lifted the day before its approval")
		}
		if raised, found := devices.raisedDay(ctx, agentId, midnight); !found || raised != 10*computeLedgerCredit {
			t.Fatalf("the new day's cap is %s, want $10", sidecar.ComputeMoneyText(raised))
		}
		// The approval was used once.
		again, err := devices.approval.run(ctx, stored)
		if err == nil && (again.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(again.EffectRef, outcome.EffectRef)) {
			t.Fatalf("the spent approval answered another raise: %+v", again)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)

		// The new day starts empty and holds $10 for this agent alone.
		devices.spend(ctx, agentId, 5*computeLedgerCredit)
		devices.spend(ctx, agentId, 5*computeLedgerCredit)
		devices.requireRefusedBy(ctx, agentId, computeLedgerCredit, computemodel.ComputeBudgetAgent)
		devices.requireRefusedBy(ctx, sidecar.NewId(), 6*computeLedgerCredit, computemodel.ComputeBudgetAgent)

		// It ends with that day.
		devices.computeLedgerWorld.clock.AdvanceTo(midnight.AddDate(0, 0, 1))
		devices.requireRefusedBy(ctx, agentId, 6*computeLedgerCredit, computemodel.ComputeBudgetAgent)
		devices.spend(ctx, agentId, 5*computeLedgerCredit)
		checkUserPayPrivacy(t, devices.World, nil, "Finish tonight")
		// the worker books what the settled calls cost
		devices.computeLedgerWorld.book(ctx, devices.networkId, 4)
		closing.plantPayWords("Finish tonight's inventory")
		closing.finishPayWallet(ctx, t, devices.laptop.network, 200*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: 20 * computeLedgerCredit})
	})
}

// Dana's Bot reads its budget, asks for more and waits for her. What she refuses changes nothing, no agent can say yes
// for her, and a child it launches spends the Bot's own run.
func TestE2eUserPay4Bot(t *testing.T) {
	closing := newPayBudgetClose(t, "PAY-4")
	var model *computetest.ScriptedModel
	prepare := func(t testing.TB) {
		var err error
		if model, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{}); err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	}
	runUserPay4Devices(t, 2, prepare, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		core := devices.laptop.device.Sidecar()
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		// Room for one call's worst case, and not for a second once the first is charged.
		const runCap = userPay4AgentReserve + userPay4AgentCharge/2
		lead, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: "dana-lead", Model: computetest.ScriptedModelDefaultName,
			Tools: []string{sidecar.HarnessToolComputeBalance, sidecar.HarnessToolComputeBudgetRaise, sidecar.AgentToolWorkPlan,
				sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentPrompt, sidecar.HarnessToolAgentWait},
			Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), DayNanoUsd: uint64(5 * computeLedgerCredit), RunNanoUsd: runCap},
		})
		if err != nil {
			t.Fatalf("start Dana's Bot: %v", err)
		}
		defer lead.Close()
		pending := make(chan sidecar.Id, 8)
		unsubscribe := lead.Subscribe(func(event *sidecar.HarnessEvent) {
			var text string
			if event.Type != sidecar.HarnessEventApprovalPending || !event.Decode("approvalId", &text) {
				return
			}
			if id, err := sidecar.ParseId(text); err == nil {
				pending <- id
			}
		})
		defer unsubscribe()
		leadEvents, unsubscribeLead := userPay4Events(ctx, lead)
		defer unsubscribeLead()
		bot := &userPay4Bot{t: t, model: model, lead: lead, events: leadEvents}
		agentId := devices.billingAgent(ctx, lead)

		if text := bot.askPlanned(ctx, "How much may you spend?", "balance-before", sidecar.HarnessToolComputeBalance, "{}"); !strings.Contains(text, "Your budget for the day: $5.00, $5.00 left.") ||
			strings.Contains(text, "$200") {
			t.Fatalf("the Bot reads its budget as:\n%s", text)
		}

		// Dana says no, then yes.
		raise := func(callId string, decision string) string {
			t.Helper()
			if text := bot.ask(ctx, "Ask me for more "+callId+".", callId, sidecar.HarnessToolComputeBudgetRaise,
				`{"period":"day","amount_usd":10,"reason":"Finish the inventory"}`); !strings.Contains(text, programParkedAnswer) {
				t.Fatalf("the Bot's raise did not wait for Dana:\n%s", text)
			}
			requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
			if decision == sidecar.SidecarDecisionApprove {
				run.at(0, func() { devices.restartBroker(ctx) })
			}
			return bot.told(ctx, "[sidecar] Your call "+callId, func() {
				select {
				case approvalId := <-pending:
					requireUserPay4Raise(t, devices.answerOnPhone(ctx, approvalId, agentId, "Finish the inventory", decision), agentId)
				case <-ctx.Done():
					t.Fatalf("the Bot's raise never asked Dana: %v", ctx.Err())
				}
			})
		}
		if text := raise("raise-refused", sidecar.SidecarDecisionDeny); !strings.Contains(text, "so it did not run") || strings.Contains(text, "Your person approved") {
			t.Fatalf("the refused raise told the Bot:\n%s", text)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
		devices.requireRefusedBy(ctx, agentId, 6*computeLedgerCredit, computemodel.ComputeBudgetAgent)
		if text := raise("raise-approved", sidecar.SidecarDecisionApprove); !strings.Contains(text, "Your person approved: your budget for the day is now $10.00.") {
			t.Fatalf("the approved raise told the Bot:\n%s", text)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		if text := bot.ask(ctx, "And now?", "balance-after", sidecar.HarnessToolComputeBalance, "{}"); !strings.Contains(text, "Your budget for the day: $10.00, $10.00 left.") {
			t.Fatalf("after Dana's yes the Bot reads its budget as:\n%s", text)
		}

		// A child on the paid model spends the lead's run. A launched child is unattended, so Dana turns its review off.
		turnOffUserBotReview(ctx, t, core)
		settlement := devices.laptop.settleOnDevice(t, ctx, devices.directComputeWorld)
		counted := directFixtureTurn()
		counted.Deltas = []string{"Nine boxes."}
		counted.Stall = computetest.NewScriptedStall(1)
		devices.provider.Script(counted)
		launch := func(name, budget string) string {
			return `{"name":"` + name + `","model":"` + userPay4AgentModel + `","instructions":"Count the first shelf.","tools":["` +
				sidecar.HarnessToolAgentWait + `"]` + budget + `}`
		}
		if text := bot.askPlanned(ctx, "Hire a counter.", "launch", sidecar.HarnessToolAgentLaunch, launch("dana-counter", "")); !strings.Contains(text, "launched") {
			t.Fatalf("the Bot's child did not start:\n%s", text)
		}
		if text := bot.told(ctx, "Child answer", func() {
			select {
			case <-counted.Stall.Reached():
			case <-ctx.Done():
				t.Fatalf("the child's call was never served: %v", ctx.Err())
			}
			run.at(1, func() { devices.restartBroker(ctx) })
			counted.Stall.Release()
		}); !strings.Contains(text, "Nine boxes.") {
			t.Fatalf("the child did not finish:\n%s", text)
		}
		if err := settlement.AwaitKept(ctx, 0); err != nil {
			t.Fatalf("the laptop did not settle the child's call: %v", err)
		}
		children := harness.Agents()
		index := slices.IndexFunc(children, func(agent sidecar.HarnessAgent) bool { return agent.Name() == "dana-counter" })
		if index < 0 {
			t.Fatal("the Bot's child is not open")
		}
		child := children[index]
		events, unsubscribeChild := userPay4Events(ctx, child)
		defer unsubscribeChild()
		// A child that stopped has no answer to bring, so the Bot asks after it.
		if err := child.Prompt(ctx, "Count the second shelf.", nil); err != nil {
			t.Fatalf("ask the child for another count: %v", err)
		}
		if text := bot.ask(ctx, "How did the second shelf go?", "second-shelf", sidecar.HarnessToolAgentWait, `{"agent":"dana-counter"}`); !strings.Contains(text, `"stop_reason":"`+sidecar.HarnessStopError+`"`) {
			t.Fatalf("the child spent past its parent's run:\n%s", text)
		}
		if _, stop, message := awaitUserPay4End(t, ctx, events); stop != sidecar.HarnessStopError ||
			!strings.Contains(message, string(sidecar.InferErrorInsufficientQuota)) || !strings.Contains(message, "the run's budget has") {
			t.Fatalf("the child stopped with %s and %q, not its parent's run budget", stop, message)
		}
		// $0.139264 is within the Bot's own cap, and more than its first child left of it.
		if text := bot.askPlanned(ctx, "Hire another.", "launch-over", sidecar.HarnessToolAgentLaunch, launch("dana-second", `,"budget":{"run":0.139264}`)); !strings.Contains(text, sidecar.HarnessLaunchBudgetLimit) {
			t.Fatalf("a second child took more than its parent has left:\n%s", text)
		}
		if calls := len(devices.provider.Calls()); calls != 1 || model.Remaining() != 0 {
			t.Fatalf("the provider served the Bot's children %d calls, want 1", calls)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		balance, err := devices.client(devices.laptop.device).Balance(ctx)
		if err != nil || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != 200*computeLedgerCredit-userPay4AgentCharge {
			t.Fatalf("the balance after the child's one call: %+v, %v", balance, err)
		}
		checkUserPayPrivacy(t, devices.World, devices.serviceLog, "How much may you spend?", "Finish the inventory", "Hire a counter.",
			"Count the first shelf.", "Count the second shelf.", "Nine boxes.")
		// the worker books what the settled calls cost
		devices.computeLedgerWorld.book(ctx, devices.networkId, 1)
		closing.plantPayWords("How much may you spend?", "Finish the inventory", "Hire a counter.", "Count the first shelf.",
			"Count the second shelf.", "Nine boxes.")
		closing.finishPayWallet(ctx, t, devices.laptop.network, 200*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: userPay4AgentCharge}, "repo_create(agents)", "repo_create(agent)")
	})
}

// Dana's Bot on a scripted local model.
type userPay4Bot struct {
	t      testing.TB
	model  *computetest.ScriptedModel
	lead   sidecar.HarnessAgent
	events <-chan *sidecar.HarnessEvent
}

// agent's own events, in order, until ctx ends. A subscriber to an agent hears those of its children too.
func userPay4Events(ctx context.Context, agent sidecar.HarnessAgent) (events <-chan *sidecar.HarnessEvent, unsubscribe func()) {
	kept := make(chan *sidecar.HarnessEvent, 1024)
	return kept, agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Agent != agent.Id().String() {
			return
		}
		select {
		case kept <- event:
		case <-ctx.Done():
		}
	})
}

// Asks the Bot prompt, which it answers by one call of tool. Returns what the tool told the model.
func (self *userPay4Bot) ask(ctx context.Context, prompt, callId, tool, arguments string) string {
	t := self.t
	t.Helper()
	self.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: callId, Name: tool, Arguments: arguments}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: callId}, Text: []string{"Done."}},
	)
	return self.answered(ctx, prompt, callId)
}

// Asks the Bot prompt, for which it writes its plan and then calls tool. Returns what the tool told the model.
func (self *userPay4Bot) askPlanned(ctx context.Context, prompt, callId, tool, arguments string) string {
	self.t.Helper()
	const plan = `{"goal":"Count the shelves","done":"The count is in","deadline":"in an hour","first_pass":["count"],` +
		`"steps":[{"id":"count","title":"Count the shelves","state":"doing"}]}`
	self.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: "plan-" + callId, Name: sidecar.AgentToolWorkPlan, Arguments: plan}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "plan-" + callId},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: callId, Name: tool, Arguments: arguments}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: callId}, Text: []string{"Done."}},
	)
	return self.answered(ctx, prompt, callId)
}

// Sends the scripted prompt, and returns what its call callId told the model.
func (self *userPay4Bot) answered(ctx context.Context, prompt, callId string) string {
	self.t.Helper()
	if err := self.lead.Prompt(ctx, prompt, nil); err != nil {
		self.t.Fatalf("ask the Bot %q: %v", prompt, err)
	}
	return self.read(ctx, func(message *sidecar.InferMessage) bool { return message.ToolCallId == callId })
}

// Returns the message holding words that wakes the idle Bot once act is done.
func (self *userPay4Bot) told(ctx context.Context, words string, act func()) string {
	self.t.Helper()
	self.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: words}, Text: []string{"Noted."}})
	act()
	return self.read(ctx, func(message *sidecar.InferMessage) bool {
		return message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), words)
	})
}

// Has the bot's model answer with these turns.
func (self *userPay4Bot) script(turns ...*computetest.ScriptedTurn) {
	self.t.Helper()
	if err := self.model.Script(turns...); err != nil {
		self.t.Fatal(err)
	}
}

// Waits for the Bot's run to end, and returns the newest message of its last call that match takes.
func (self *userPay4Bot) read(ctx context.Context, match func(message *sidecar.InferMessage) bool) string {
	t := self.t
	t.Helper()
	if _, stop, message := awaitUserPay4End(t, ctx, self.events); stop != sidecar.HarnessStopEnded {
		read := []string{}
		if calls := self.model.Calls(); 0 < len(calls) && calls[len(calls)-1].Request != nil {
			messages := calls[len(calls)-1].Request.Messages
			for _, message := range messages[max(0, len(messages)-4):] {
				read = append(read, fmt.Sprintf("%s: %q", message.Role, message.Text()))
			}
		}
		t.Fatalf("the Bot stopped with %s and %q, having read last:\n%s", stop, message, strings.Join(read, "\n"))
	}
	if err := self.lead.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	calls := self.model.Calls()
	if last := calls[len(calls)-1]; last.Request != nil {
		for _, message := range slices.Backward(last.Request.Messages) {
			if match(message) {
				return message.Text()
			}
		}
	}
	t.Fatal("the Bot's model never read what it was told")
	return ""
}
