//go:build sidecar_pending

package computet3

// Direct calls in the ledger on the private stack's PostgreSQL and Redis, running the real Lua (BAL-M12-21; DESIGN-COMPUTE
// §9.7's direct row and Budgets as caps, §9.11, D-BAL-5, D-BAL-15; R2-10's acceptance as the owner's answer to Q-BAL-16
// leaves it, QD-1678, which replaced QD-1260's (b)): parallel calls spending no budget's room twice at admission, and a
// fake adapter's costlier receipt charged whole to the network past its agent's, device's and member's room, every
// budget counting the overrun and refusing the calls after it, nothing absorbed, booked and shown; the open shortfalls,
// the network's exposure, held within $5; CO-42's ordinary call on a small balance; a price read while a call is open
// applying only to calls after it; a second mismatch refusing direct calls only; an alias no mismatch; a bound the
// provider enforces absorbing nothing; and an unanswered hold released at no charge after a day.
//
// Beside the plan's tests, for the owner's answer (QD-1678): nothing absorbed on any path, the settlement, a repeat, a
// lost projection's rebuild and a booking that releases a hold its settlement's script never reached among them; the
// exposure bound still holding admissions from the balance an overrun left; an overrun under the floor refusing the
// network's calls and suspending it, as any charge would; and the spend view counting the overrun.
//
// The mismatch record, compute_direct_mismatch, is in the registered groups (QD-1476, bal-direct-mismatch-register), so
// every test's database holds it: beside the plan's tests, the record in a database built from the groups, the
// shortfall bound D-BAL-15's now that the record is kept, a lying device bounded as §9.7 says, a review of the network's
// refusing at once, and the record's purge at 400 days and with its network.

import (
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// One network's direct calls under test: the ledger's network with a member, and the provider's ids as the broker read
// them at the calls' admissions.
type computeT3Direct struct {
	*computeT3Ledger
	memberId server.Id
}

func newComputeT3Direct(t3 *computeT3) *computeT3Direct {
	ledger := newComputeT3Ledger(t3)
	ledger.catalogId = "engy-glm-5.2"
	ledger.providerId = 2
	return &computeT3Direct{computeT3Ledger: ledger, memberId: server.NewId()}
}

// Credits amount as a purchase and writes the projection to match the committed account, with counters.
func (self *computeT3Direct) fund(amount int64, counters ...*model.ComputeProjectionCounter) {
	self.t3.t.Helper()
	self.credit(model.ComputeLotKindPurchase, amount, time.Now().UTC().Add(-time.Hour), nil)
	account := self.account()
	self.rebuild(account.Version, account.SettledNanoUsd, 0, 0, model.ComputeAccountStateActive, counters...)
}

// A direct call's request: its own request id, the declared model's worst case and the provider's costliest, on lines.
func (self *computeT3Direct) request(declared int64, costliest int64, lines []*model.ComputeBudgetLine) *controller.ComputeDirectHoldRequest {
	agentId := self.agentId
	memberId := self.memberId
	return &controller.ComputeDirectHoldRequest{
		NetworkId: self.networkId, RequestId: server.NewId(), SidecarId: self.sidecarId, AgentId: &agentId, MemberId: &memberId,
		CatalogId: self.catalogId, CatalogVersion: 3, Provider: self.providerId, PriceRead: 1764000000000,
		DeclaredNanoUsd: declared, CostliestNanoUsd: costliest, Lines: lines, Budgets: self.budgets(),
	}
}

func (self *computeT3Direct) hold(request *controller.ComputeDirectHoldRequest) *controller.ComputeHoldAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeDirectHold(self.t3.env, self.t3.ctx, self.settings, request)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return answer
}

func (self *computeT3Direct) admitDirect(request *controller.ComputeDirectHoldRequest) *controller.ComputeHoldAnswer {
	self.t3.t.Helper()
	answer := self.hold(request)
	if !answer.Admitted {
		self.t3.t.Fatalf("a direct call of %d, costliest %d, was not admitted: %+v", request.DeclaredNanoUsd, request.CostliestNanoUsd, answer.Refusal)
	}
	return answer
}

// A provider's receipt as a fake adapter returns it: the model it served and what it charged at the call's catalog
// version's prices.
type computeT3DirectReceipt struct {
	servedModelId string
	chargeNanoUsd int64
}

// The fake adapter: serves every call the model it was set to, at its charge, as engy's receipts name them.
type computeT3DirectAdapter struct {
	stateLock sync.Mutex
	receipt   computeT3DirectReceipt
	served    []server.Id
}

func (self *computeT3DirectAdapter) serve(opKey server.Id) computeT3DirectReceipt {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.served = append(self.served, opKey)
	return self.receipt
}

// The provider's ids as the broker read them at the calls' admissions: the declared entry's id, its alias and its
// prefixed form, and the whole list.
var (
	computeT3DirectDeclaredIds = []string{"glm-5.2", "glm-5.2-0915", "zai/glm-5.2"}
	computeT3DirectListedIds   = []string{"glm-5.2", "glm-5.2-0915", "glm-5.2-pro", "deepseek-v4.1-flash"}
)

// Settles opKey's call from receipt, judged against the ids read at its admission.
func (self *computeT3Direct) settleDirect(opKey server.Id, receipt computeT3DirectReceipt) *controller.ComputeDirectSettleAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeDirectSettle(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeDirectSettleRequest{
		NetworkId: self.networkId, OpKey: opKey, Outcome: computeT3Outcome(receipt.chargeNanoUsd),
		Provider: self.providerId, CatalogId: self.catalogId, ServedModelId: receipt.servedModelId,
		DeclaredModelIds: computeT3DirectDeclaredIds, ListedModelIds: computeT3DirectListedIds, Budgets: self.budgets(),
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return answer
}

func (self *computeT3Direct) exposure() *model.ComputeDirectExposure {
	self.t3.t.Helper()
	exposure, err := model.ComputeDirectExposureRead(self.t3.env, self.t3.ctx, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return exposure
}

func (self *computeT3Direct) allowed() bool {
	self.t3.t.Helper()
	allowed, err := controller.ComputeDirectAllowed(self.t3.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return allowed
}

// The agent's day, the device's ceiling and the member's day, each at its cap.
func (self *computeT3Direct) lines(agentCap int64, deviceCap int64, memberCap int64) []*model.ComputeBudgetLine {
	return []*model.ComputeBudgetLine{
		computeT3DayLine(self.agentId, model.ComputeBudgetAgent, agentCap),
		computeT3DayLine(self.sidecarId, model.ComputeBudgetCeiling, deviceCap),
		computeT3DayLine(self.memberId, "member", memberCap),
	}
}

// What a subject's budget was charged today.
func (self *computeT3Direct) charged(subjectId server.Id, budget string) int64 {
	self.t3.t.Helper()
	return self.counter(subjectId, "c", budget, model.ComputeBudgetPeriodDay, self.redisNow())
}

// R2-10's acceptance as the owner's answer to Q-BAL-16 leaves it (QD-1678): independent agent, device and member caps at
// their last cents, each in turn the one with the least room. Parallel calls behind one barrier spend no room twice: the
// first admitted reserves the smallest room, the rest are held, no line reserved past it. The fake adapter's receipt
// for a costlier model is charged to the network whole, the overrun past the reservation with it: every budget the call
// reserved in counts the whole charge, past its cap, and refuses the next call; nothing is absorbed, the charge row's
// absorbed_nano_usd zero; the day's spend and the account carry the whole charge; and the network is flagged for the
// mismatch.
func TestDirectCostlierReceiptChargedWholeToTheNetwork(t *testing.T) {
	cases := []struct {
		name string
		// what each budget's cap leaves, and which binds
		agentRoom, deviceRoom, memberRoom float64
	}{
		{name: "the agent's", agentRoom: 0.10, deviceRoom: 0.20, memberRoom: 0.30},
		{name: "the device's", agentRoom: 0.30, deviceRoom: 0.12, memberRoom: 0.25},
		{name: "the member's", agentRoom: 0.40, deviceRoom: 0.35, memberRoom: 0.07},
	}
	for _, c := range cases {
		runComputeT3(t, func(t3 *computeT3) {
			t := t3.t
			direct := newComputeT3Direct(t3)
			agentCap, deviceCap, memberCap := computeT3Usd(5), computeT3Usd(50), computeT3Usd(20)
			now := direct.redisNow()
			counter := func(subjectId server.Id, budget string, charged int64) *model.ComputeProjectionCounter {
				return &model.ComputeProjectionCounter{SubjectId: subjectId, Budget: budget, Period: model.ComputeBudgetPeriodDay, At: now, ChargedNanoUsd: charged}
			}
			direct.fund(computeT3Usd(10),
				counter(direct.agentId, model.ComputeBudgetAgent, agentCap-computeT3Usd(c.agentRoom)),
				counter(direct.sidecarId, model.ComputeBudgetCeiling, deviceCap-computeT3Usd(c.deviceRoom)),
				counter(direct.memberId, "member", memberCap-computeT3Usd(c.memberRoom)),
			)
			room := computeT3Usd(min(c.agentRoom, c.deviceRoom, c.memberRoom))
			lines := direct.lines(agentCap, deviceCap, memberCap)
			before := map[string]int64{}
			for _, line := range lines {
				before[line.Budget] = direct.charged(line.SubjectId, line.Budget)
			}

			// six parallel calls, each declaring a $0.05 model at a provider whose costliest worst case is $3
			const callCount = 6
			start := make(chan struct{})
			answers := make([]*controller.ComputeHoldAnswer, callCount)
			errs := make([]error, callCount)
			var group sync.WaitGroup
			for i := range callCount {
				request := direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)
				group.Add(1)
				go func() {
					defer group.Done()
					<-start
					answers[i], errs[i] = controller.ComputeDirectHold(t3.env, t3.ctx, direct.settings, request)
				}()
			}
			close(start)
			group.Wait()
			admitted := []*controller.ComputeHoldAnswer{}
			for i, answer := range answers {
				if errs[i] != nil {
					t.Fatal(errs[i])
				}
				if answer.Admitted {
					admitted = append(admitted, answer)
				} else if answer.Refusal == nil || answer.Refusal.Reason != controller.ComputeRefusalHeld {
					t.Errorf("%s: a call refused %+v, want held behind the open reservation", c.name, answer.Refusal)
				}
			}
			if len(admitted) != 1 {
				t.Fatalf("%s: %d admitted, want one", c.name, len(admitted))
			}
			if admitted[0].ReserveNanoUsd != room {
				t.Fatalf("%s: the call reserved %d, want the room %d", c.name, admitted[0].ReserveNanoUsd, room)
			}
			for _, line := range lines {
				reserved := direct.counter(line.SubjectId, "r", line.Budget, model.ComputeBudgetPeriodDay, now)
				if charged := direct.charged(line.SubjectId, line.Budget); line.CapNanoUsd < charged+reserved {
					t.Errorf("%s: %s's %s holds %d charged and %d reserved past its cap %d", c.name, line.SubjectId, line.Budget, charged, reserved, line.CapNanoUsd)
				}
			}
			if exposure := direct.exposure(); exposure.ShortfallNanoUsd != computeT3Usd(3)-room || exposure.ExposureNanoUsd != computeT3Usd(2.95) {
				t.Errorf("%s: the sums %+v", c.name, exposure)
			}

			// the fake adapter serves the costlier model and bills $2.40 for it: all of it the network's
			whole := computeT3Usd(2.40)
			adapter := &computeT3DirectAdapter{receipt: computeT3DirectReceipt{servedModelId: "glm-5.2-pro", chargeNanoUsd: whole}}
			opKey := admitted[0].OpKey
			settled := direct.settleDirect(opKey, adapter.serve(opKey))
			if settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != whole {
				t.Fatalf("%s: the settlement %+v, want the whole %d", c.name, settled, whole)
			}
			if settled.Served != controller.ComputeDirectServedMismatch || !settled.MismatchRecorded || settled.Refused {
				t.Errorf("%s: the mismatch %+v, want recorded, the network flagged and not yet refused", c.name, settled)
			}
			if op := direct.op(opKey); op == nil || op.Outcome == nil || op.Outcome.AmountNanoUsd != whole || op.Outcome.AbsorbedNanoUsd != 0 {
				t.Errorf("%s: the row's outcome %+v", c.name, op)
			}
			// every budget counts the whole charge, the binding one past its cap by the overrun
			for _, line := range lines {
				if charged := direct.charged(line.SubjectId, line.Budget); charged != before[line.Budget]+whole {
					t.Errorf("%s: %s is charged %d, want %d and the whole %d", c.name, line.Budget, charged, before[line.Budget], whole)
				}
			}
			if exposure := direct.exposure(); exposure.ShortfallNanoUsd != 0 || exposure.ExposureNanoUsd != 0 {
				t.Errorf("%s: the sums after the settlement %+v", c.name, exposure)
			}
			// the budget the overrun passed refuses the next call, however small
			if next := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); next.Admitted || next.Refusal == nil ||
				next.Refusal.Reason != controller.ComputeRefusalBudget {
				t.Errorf("%s: a call after the overrun: %+v", c.name, next)
			}

			// booked: the charge whole, nothing absorbed, the day's spend and the account with it
			if result := direct.book(); result.BookedCount != 1 {
				t.Fatalf("%s: booked %+v", c.name, result)
			}
			if amount := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); amount != whole {
				t.Errorf("%s: the charge is %d", c.name, amount)
			}
			if absorbed := t3.queryInt(`SELECT absorbed_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); absorbed != 0 {
				t.Errorf("%s: the charge absorbed %d", c.name, absorbed)
			}
			// what ran past the reservation, which ur compute charges says was charged past the budget's room (QD-1713)
			if overrun := t3.queryInt(`SELECT overrun_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); overrun != whole-room {
				t.Errorf("%s: the charge's overrun is %d, want %d", c.name, overrun, whole-room)
			}
			if spent := t3.queryInt(`SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge_day WHERE network_id = $1`, direct.networkId); spent != whole {
				t.Errorf("%s: the day's spend is %d", c.name, spent)
			}
			if account := direct.account(); account.SettledNanoUsd != computeT3Usd(10)-whole {
				t.Errorf("%s: the account settled %d", c.name, account.SettledNanoUsd)
			}
		})
	}
}

// The open shortfalls stay within $5: each call's reservation is its agent's room, $2 short of the provider's
// costliest $4 worst case; two such calls leave $4 short, a third is held until one settles, then admitted; a call
// whose own shortfall passes $5 is refused budget, naming the line whose room set its reservation; and a lost
// projection's rebuild gives back the sums from the rows.
func TestDirectOpenShortfallsHeldWithinFiveDollars(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.credit(model.ComputeLotKindPurchase, computeT3Usd(100), time.Now().UTC().Add(-time.Hour), nil)
		direct.rebuildFromLedger()
		// an agent each, whose fresh $2 day is its room
		call := func() (*controller.ComputeDirectHoldRequest, *controller.ComputeHoldAnswer) {
			agentId := server.NewId()
			request := direct.request(computeT3Usd(0.05), computeT3Usd(4), []*model.ComputeBudgetLine{computeT3DayLine(agentId, model.ComputeBudgetAgent, computeT3Usd(2))})
			request.AgentId = &agentId
			return request, direct.hold(request)
		}
		_, first := call()
		_, second := call()
		if !first.Admitted || !second.Admitted || first.ReserveNanoUsd != computeT3Usd(2) || second.ReserveNanoUsd != computeT3Usd(2) {
			t.Fatalf("the first two: %+v, %+v", first, second)
		}
		if exposure := direct.exposure(); exposure.ShortfallNanoUsd != computeT3Usd(4) || exposure.ExposureNanoUsd != 2*computeT3Usd(3.95) {
			t.Errorf("the sums %+v", exposure)
		}
		thirdRequest, third := call()
		if third.Admitted || third.Refusal == nil || third.Refusal.Reason != controller.ComputeRefusalHeld || third.Refusal.RetryAfter != direct.settings.HeldRetry {
			t.Fatalf("the third, $6 short in all: %+v", third)
		}
		// a lost projection's rebuild takes the sums back from the open rows
		direct.dropCache()
		if rebuilt, err := controller.ComputeRebuild(t3.env, t3.ctx, direct.settings, direct.networkId, direct.budgets()); err != nil || !rebuilt {
			t.Fatalf("the rebuild: %v, %v", rebuilt, err)
		}
		if exposure := direct.exposure(); exposure.ShortfallNanoUsd != computeT3Usd(4) || exposure.ExposureNanoUsd != 2*computeT3Usd(3.95) {
			t.Errorf("the sums after the rebuild %+v", exposure)
		}
		// the first settles honestly: its shortfall leaves, and the third's room is there
		if settled := direct.settleDirect(first.OpKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(0.03)}); settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != computeT3Usd(0.03) {
			t.Fatalf("the first's settlement %+v", settled)
		}
		thirdRequest.RequestId = server.NewId()
		if again := direct.hold(thirdRequest); !again.Admitted || again.ReserveNanoUsd != computeT3Usd(2) {
			t.Errorf("the third, asked again: %+v", again)
		}
		// a call $6 short on its own, whatever is open, is the budget's to raise
		agentId := server.NewId()
		alone := direct.request(computeT3Usd(0.05), computeT3Usd(8), []*model.ComputeBudgetLine{computeT3DayLine(agentId, model.ComputeBudgetAgent, computeT3Usd(2))})
		alone.AgentId = &agentId
		refused := direct.hold(alone)
		if refused.Admitted || refused.Refusal == nil || refused.Refusal.Reason != controller.ComputeRefusalBudget || refused.Refusal.Line != alone.Lines[0] {
			t.Errorf("a call $6 short alone: %+v", refused)
		}
	})
}

// CO-42's ordinary call on a small balance where every cap has room: $1 holds a $0.05 model at a provider whose
// costliest worst case is $3, reserving the $3 in every budget, the network at most $5 below its floor were it served
// the costliest; its row starts at its minute, keeps its reservation and costliest worst case and is charged what it
// used, its end and settle times its minutes. A $10 balance runs five such calls at once and holds a sixth; $5 runs
// three.
func TestDirectSmallBalanceCallAdmitted(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(1))
		answer := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), direct.lines(computeT3Usd(5), computeT3Usd(50), computeT3Usd(20))))
		if answer.ReserveNanoUsd != computeT3Usd(3) {
			t.Errorf("the reservation is %d", answer.ReserveNanoUsd)
		}
		op := direct.op(answer.OpKey)
		if op == nil || op.HoldNanoUsd != computeT3Usd(0.05) || op.ReserveNanoUsd != computeT3Usd(3) || op.CostliestNanoUsd == nil ||
			*op.CostliestNanoUsd != computeT3Usd(3) || op.ProviderRef != nil {
			t.Fatalf("the row: %+v", op)
		}
		if !op.StartTime.Equal(op.StartTime.Truncate(time.Minute)) || !op.StartTime.Equal(answer.StartTime) {
			t.Errorf("the row starts at %v, not its minute", op.StartTime)
		}
		if projection := direct.read(); projection.HoldsNanoUsd != computeT3Usd(0.05) || projection.AvailableNanoUsd() != computeT3Usd(0.95) {
			t.Errorf("holds %d, available %d", projection.HoldsNanoUsd, projection.AvailableNanoUsd())
		}
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != computeT3Usd(2.95) || exposure.ShortfallNanoUsd != 0 {
			t.Errorf("the sums %+v", exposure)
		}
		settled := direct.settleDirect(answer.OpKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(0.02)})
		if settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != computeT3Usd(0.02) ||
			settled.Served != controller.ComputeDirectServedDeclared {
			t.Errorf("the settlement %+v", settled)
		}
		op = direct.op(answer.OpKey)
		if op.Outcome == nil || !op.Outcome.EndTime.Equal(op.Outcome.EndTime.Truncate(time.Minute)) || !op.Outcome.SettleTime.Equal(op.Outcome.SettleTime.Truncate(time.Minute)) {
			t.Errorf("the outcome's times %+v", op.Outcome)
		}

		for _, c := range []struct {
			balance float64
			count   int
		}{{balance: 10, count: 5}, {balance: 5, count: 3}} {
			direct := newComputeT3Direct(t3)
			direct.fund(computeT3Usd(c.balance))
			lines := direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
			for i := range c.count {
				if answer := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); !answer.Admitted {
					t.Fatalf("$%v: call %d refused %+v", c.balance, i+1, answer.Refusal)
				}
			}
			if answer := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); answer.Admitted || answer.Refusal.Reason != controller.ComputeRefusalHeld {
				t.Errorf("$%v: one call past the exposure rule: %+v", c.balance, answer)
			}
		}
	})
}

// A price read while a call is open applies only to calls after it: the call admitted under the provider's $3 costliest
// worst case keeps it, its reservation and its row's price read, while the call after the read that raised it to $6
// holds the new one; a rebuild gives each its own back; and the first call's receipt for a model the provider listed
// only after that call's read is charged whole, past the first call's own reservation (QD-1678), and counts as the
// provider's substitution, never the network's mismatch.
func TestDirectPriceReadWhileOpenAppliesOnlyAfter(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.credit(model.ComputeLotKindPurchase, computeT3Usd(50), time.Now().UTC().Add(-time.Hour), nil)
		direct.rebuildFromLedger()
		lines := direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
		before := direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)
		first := direct.admitDirect(before)
		after := direct.request(computeT3Usd(0.05), computeT3Usd(6), lines)
		after.PriceRead = before.PriceRead + 3600_000
		second := direct.admitDirect(after)
		firstOp, secondOp := direct.op(first.OpKey), direct.op(second.OpKey)
		if *firstOp.CostliestNanoUsd != computeT3Usd(3) || first.ReserveNanoUsd != computeT3Usd(3) || *firstOp.PriceRead != before.PriceRead {
			t.Errorf("the first call's row %+v", firstOp)
		}
		if *secondOp.CostliestNanoUsd != computeT3Usd(6) || second.ReserveNanoUsd != computeT3Usd(6) || *secondOp.PriceRead != after.PriceRead {
			t.Errorf("the second call's row %+v", secondOp)
		}
		wantExposure := computeT3Usd(2.95) + computeT3Usd(5.95)
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != wantExposure || exposure.ShortfallNanoUsd != 0 {
			t.Errorf("the sums %+v", exposure)
		}
		direct.dropCache()
		if rebuilt, err := controller.ComputeRebuild(t3.env, t3.ctx, direct.settings, direct.networkId, direct.budgets()); err != nil || !rebuilt {
			t.Fatalf("the rebuild: %v, %v", rebuilt, err)
		}
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != wantExposure {
			t.Errorf("the sums after the rebuild %+v", exposure)
		}
		// the provider's newer model, priced at the newer read, is not in the list the first call was admitted under
		settled := direct.settleDirect(first.OpKey, computeT3DirectReceipt{servedModelId: "glm-6-ultra", chargeNanoUsd: computeT3Usd(4.50)})
		if settled.ChargedNanoUsd != computeT3Usd(4.50) || settled.Served != controller.ComputeDirectServedSubstitution || settled.MismatchRecorded {
			t.Errorf("the first call's settlement %+v", settled)
		}
		mismatches, err := model.ComputeDirectMismatchesOf(t3.env, t3.ctx, direct.networkId)
		if err != nil || len(mismatches) != 0 || !direct.allowed() {
			t.Errorf("the substitution flagged the network: %v, %v", mismatches, err)
		}
	})
}

// A second mismatch within 30 days refuses the network's direct calls, model_refused naming the mismatch, and nothing
// else: its TEE calls are admitted as before, and an enclave interval's hold is taken, since only a direct hold asks
// the record (the interval path's admission is BAL-M14-01's; its hold through the prelude is what it will take). A
// first mismatch flags; two 31 days apart refuse nothing, a third 9 days after the second counting afresh; a review that
// dismisses one of two admits the network again, and one that finds a single mismatch the network's refuses it.
func TestDirectSecondMismatchRefusesDirectCallsOnly(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(20))
		lines := direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
		report := func(at time.Time) *controller.ComputeDirectMismatchAnswer {
			answer, err := controller.ComputeDirectMismatch(t3.env, t3.ctx, direct.settings, &controller.ComputeDirectMismatchReport{
				NetworkId: direct.networkId, OpKey: server.NewId(), Provider: direct.providerId, CatalogId: direct.catalogId,
				ServedModelId: "glm-5.2-pro", Time: at,
			})
			if err != nil {
				t.Fatal(err)
			}
			return answer
		}
		now := time.Now().UTC()
		if first := report(now.Add(-40 * 24 * time.Hour)); !first.Recorded || first.Refused || !direct.allowed() {
			t.Fatalf("a first mismatch: %+v", first)
		}
		if apart := report(now.Add(-9 * 24 * time.Hour)); !apart.Recorded || apart.Refused || !direct.allowed() {
			t.Fatalf("a second, 31 days after the first: %+v", apart)
		}
		second := report(now)
		if !second.Recorded || !second.Refused || direct.allowed() {
			t.Fatalf("a second within 30 days: %+v", second)
		}
		refused := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines))
		if refused.Admitted || refused.Refusal == nil || refused.Refusal.Reason != controller.ComputeRefusalMismatch {
			t.Fatalf("a direct call of a refused network: %+v", refused)
		}
		if reply := controller.ComputeRefusalAnswer(refused.Refusal); reply.Code != "model_refused" || reply.Reason != "mismatch" {
			t.Errorf("the refusal replies %+v", reply)
		}
		if tee := direct.holdCall(direct.teeRequest(computeT3Usd(2.58))); !tee.Admitted {
			t.Errorf("a TEE call of a refused network: %+v", tee.Refusal)
		}
		if outcome := direct.classHold(server.NewId(), computeT3Usd(1), "interval", nil); outcome != "taken" {
			t.Errorf("an enclave interval of a refused network: %s", outcome)
		}
		// a review dismisses the one 9 days back: the two left are 40 days apart
		mismatches, err := model.ComputeDirectMismatchesOf(t3.env, t3.ctx, direct.networkId)
		if err != nil || len(mismatches) != 3 {
			t.Fatalf("the mismatches: %v, %v", mismatches, err)
		}
		if !mismatches[2].MismatchTime.Equal(mismatches[2].MismatchTime.Truncate(time.Minute)) {
			t.Errorf("a mismatch's time %v is not its minute", mismatches[2].MismatchTime)
		}
		stillRefused, err := controller.ComputeDirectReview(t3.env, t3.ctx, direct.settings, mismatches[1].OpKey, model.ComputeDirectMismatchReviewDismissed, "case-2071")
		if err != nil || stillRefused || !direct.allowed() {
			t.Fatalf("after the dismissal: %v, %v", stillRefused, err)
		}
		if admitted := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); !admitted.Admitted {
			t.Errorf("a direct call after the dismissal: %+v", admitted.Refusal)
		}
		// a review that finds one the network's refuses on its own
		refusedAgain, err := controller.ComputeDirectReview(t3.env, t3.ctx, direct.settings, mismatches[0].OpKey, model.ComputeDirectMismatchReviewNetwork, "case-2072")
		if err != nil || !refusedAgain || direct.allowed() {
			t.Errorf("after the review that found it the network's: %v, %v", refusedAgain, err)
		}
		// a receipt delivered twice records once
		repeat := &controller.ComputeDirectMismatchReport{
			NetworkId: direct.networkId, OpKey: mismatches[2].OpKey, Provider: direct.providerId, CatalogId: direct.catalogId,
			ServedModelId: "glm-5.2-pro", Time: now,
		}
		if again, err := controller.ComputeDirectMismatch(t3.env, t3.ctx, direct.settings, repeat); err != nil || again.Recorded {
			t.Errorf("a repeat: %+v, %v", again, err)
		}
	})
}

// An alias the provider maps to the declared entry, and its prefixed form, are no mismatch: charged as served, nothing
// recorded, the network's direct calls allowed; another model is.
func TestDirectAliasIsNoMismatch(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(20))
		lines := direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
		for _, served := range []string{"glm-5.2-0915", "zai/glm-5.2", "glm-5.2"} {
			answer := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines))
			settled := direct.settleDirect(answer.OpKey, computeT3DirectReceipt{servedModelId: served, chargeNanoUsd: computeT3Usd(0.04)})
			if settled.Served != controller.ComputeDirectServedDeclared || settled.MismatchRecorded || settled.ChargedNanoUsd != computeT3Usd(0.04) {
				t.Errorf("%s: %+v", served, settled)
			}
		}
		mismatches, err := model.ComputeDirectMismatchesOf(t3.env, t3.ctx, direct.networkId)
		if err != nil || len(mismatches) != 0 || !direct.allowed() {
			t.Fatalf("aliases flagged the network: %v, %v", mismatches, err)
		}
		answer := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines))
		if settled := direct.settleDirect(answer.OpKey, computeT3DirectReceipt{servedModelId: "deepseek-v4.1-flash", chargeNanoUsd: computeT3Usd(0.04)}); settled.Served != controller.ComputeDirectServedMismatch || !settled.MismatchRecorded {
			t.Errorf("another model: %+v", settled)
		}
	})
}

// Where the provider enforces a bound the broker signs, its costliest worst case is the bound's, the declared model's:
// the reservation is the declared worst case, nothing is short or exposed, the balance alone bounds how many run at
// once, and every receipt within the bound is charged whole, nothing absorbed, as every direct call is since QD-1678.
func TestDirectBoundEnforcedAbsorbsNothing(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(1))
		lines := direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
		bound := computeT3Usd(0.20)
		opKeys := []server.Id{}
		for range 5 {
			answer := direct.admitDirect(direct.request(bound, bound, lines))
			if answer.ReserveNanoUsd != bound {
				t.Errorf("a bound call reserves %d", answer.ReserveNanoUsd)
			}
			opKeys = append(opKeys, answer.OpKey)
		}
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != 0 || exposure.ShortfallNanoUsd != 0 {
			t.Errorf("the sums %+v", exposure)
		}
		if answer := direct.hold(direct.request(bound, bound, lines)); answer.Admitted || answer.Refusal.Reason != controller.ComputeRefusalHeld {
			t.Errorf("a sixth on $1: %+v", answer)
		}
		for i, opKey := range opKeys {
			charge := bound - int64(i)*computeT3Usd(0.03)
			settled := direct.settleDirect(opKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: charge})
			if settled.ChargedNanoUsd != charge {
				t.Errorf("a bound call's settlement %+v", settled)
			}
		}
		direct.book()
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); absorbed != 0 {
			t.Errorf("absorbed %d", absorbed)
		}
		if overrun := t3.queryInt(`SELECT coalesce(sum(overrun_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); overrun != 0 {
			t.Errorf("charges within the bound ran %d past their reservations", overrun)
		}
	})
}

// A database built from the registered groups holds the mismatch record (QD-1476), with no step of the test's own:
// compute_direct_mismatch, the nine columns compute-1's words name, its key on the call, and the index its refusal
// reads.
func TestDirectMismatchRecordIsInTheRegisteredGroups(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		if t3.queryInt(`SELECT count(*) FROM pg_class WHERE relname = 'compute_direct_mismatch' AND relkind = 'r'`) != 1 {
			t.Fatal("a database from the registered groups holds no compute_direct_mismatch")
		}
		columns := []string{"op_key", "network_id", "provider", "catalog_id", "served_model", "mismatch_time", "review", "review_time", "review_ref"}
		if t3.queryInt(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'compute_direct_mismatch'`) != int64(len(columns)) ||
			t3.queryInt(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'compute_direct_mismatch' AND column_name = ANY($1)`, columns) != int64(len(columns)) {
			t.Errorf("compute_direct_mismatch's columns are not %v", columns)
		}
		if t3.queryInt(`SELECT count(*) FROM pg_indexes WHERE tablename = 'compute_direct_mismatch' AND indexname = 'compute_direct_mismatch_network'`) != 1 {
			t.Error("no compute_direct_mismatch_network index")
		}
		if t3.queryInt(`
			SELECT count(*) FROM information_schema.key_column_usage k
			JOIN information_schema.table_constraints c ON c.constraint_name = k.constraint_name AND c.table_name = k.table_name
			WHERE k.table_name = 'compute_direct_mismatch' AND c.constraint_type = 'PRIMARY KEY' AND k.column_name = 'op_key'
		`) != 1 {
			t.Error("compute_direct_mismatch is not keyed by its call")
		}
	})
}

// Records a mismatch of a call of its own at at, failing the test on an error.
func (self *computeT3Direct) reportMismatch(at time.Time) *controller.ComputeDirectMismatchAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeDirectMismatch(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeDirectMismatchReport{
		NetworkId: self.networkId, OpKey: server.NewId(), Provider: self.providerId, CatalogId: self.catalogId,
		ServedModelId: "glm-5.2-pro", Time: at,
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	if !answer.Recorded {
		self.t3.t.Fatalf("a mismatch at %v was not recorded", at)
	}
	return answer
}

// The network's mismatches, oldest first.
func (self *computeT3Direct) mismatches() []*model.ComputeDirectMismatchRow {
	self.t3.t.Helper()
	mismatches, err := model.ComputeDirectMismatchesOf(self.t3.env, self.t3.ctx, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return mismatches
}

func (self *computeT3Direct) review(opKey server.Id, review model.ComputeDirectMismatchReview, ref string) bool {
	self.t3.t.Helper()
	refused, err := controller.ComputeDirectReview(self.t3.env, self.t3.ctx, self.settings, opKey, review, ref)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return refused
}

// The shortfall bound is D-BAL-15's now that the record is kept (QD-1476): on an agent's fresh $5 day, where the first
// call reserved its provider's $3 costliest worst case, a second reserves the $2 left, $1 short, where it was refused
// budget while no mismatch could be kept.
func TestDirectShortfallBoundOnceTheRecordIsKept(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(20))
		lines := direct.lines(computeT3Usd(5), computeT3Usd(500), computeT3Usd(500))
		if first := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); first.ReserveNanoUsd != computeT3Usd(3) {
			t.Errorf("the first reserves %d", first.ReserveNanoUsd)
		}
		second := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines))
		if !second.Admitted || second.ReserveNanoUsd != computeT3Usd(2) {
			t.Fatalf("the second, $1 short: %+v", second)
		}
		if exposure := direct.exposure(); exposure.ShortfallNanoUsd != computeT3Usd(1) {
			t.Errorf("the sums %+v", exposure)
		}
	})
}

// A lying device is bounded as §9.7 says, its network paying for every lie (Q-BAL-16 by the owner, QD-1678). Where its
// budgets have room it is charged in full for the costlier model it was served. Where they have less, each call
// reserves the room left, $5 short of a $10 costliest worst case, and the network's open shortfalls, its exposure, stay
// within the settings' $5, so a second lie waits behind the first; each lie is charged whole, the $5 past its agent's
// day too, nothing absorbed, and the second within the window refuses the network's direct calls, its TEE calls
// admitted as before: in the 30 days a device's lies run its network at most twice the exposure bound past its
// budgets' room.
func TestDirectLyingDeviceBoundedAsSection97Says(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		lie := computeT3DirectReceipt{servedModelId: "glm-5.2-pro", chargeNanoUsd: computeT3Usd(10)}

		roomy := newComputeT3Direct(t3)
		roomy.fund(computeT3Usd(100))
		call := roomy.admitDirect(roomy.request(computeT3Usd(0.05), computeT3Usd(10), roomy.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))))
		if call.ReserveNanoUsd != computeT3Usd(10) {
			t.Fatalf("a call with room reserves %d", call.ReserveNanoUsd)
		}
		if settled := roomy.settleDirect(call.OpKey, lie); settled.ChargedNanoUsd != computeT3Usd(10) || !settled.MismatchRecorded || settled.Refused {
			t.Errorf("a lie where the budgets have room: %+v", settled)
		}

		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(100))
		exposureMax := direct.settings.DirectExposureNanoUsd
		agentIds := []server.Id{}
		short := func() (*controller.ComputeDirectHoldRequest, *controller.ComputeHoldAnswer) {
			agentId := server.NewId()
			agentIds = append(agentIds, agentId)
			request := direct.request(computeT3Usd(0.05), computeT3Usd(10), []*model.ComputeBudgetLine{computeT3DayLine(agentId, model.ComputeBudgetAgent, computeT3Usd(5))})
			request.AgentId = &agentId
			return request, direct.hold(request)
		}
		_, first := short()
		if !first.Admitted || first.ReserveNanoUsd != computeT3Usd(5) {
			t.Fatalf("the first lie: %+v", first)
		}
		if exposure := direct.exposure(); exposure.ShortfallNanoUsd != exposureMax {
			t.Errorf("the first lie's shortfall %+v", exposure)
		}
		secondRequest, second := short()
		if second.Admitted || second.Refusal == nil || second.Refusal.Reason != controller.ComputeRefusalHeld {
			t.Fatalf("a second lie while the first is open, $10 short in all: %+v", second)
		}
		settled := direct.settleDirect(first.OpKey, lie)
		if settled.ChargedNanoUsd != computeT3Usd(10) || !settled.MismatchRecorded || settled.Refused {
			t.Fatalf("the first lie's settlement %+v", settled)
		}
		if charged := direct.charged(agentIds[0], model.ComputeBudgetAgent); charged != computeT3Usd(10) {
			t.Errorf("the first lie's agent is charged %d, its $5 day and the $5 past it", charged)
		}
		secondRequest.RequestId = server.NewId()
		second = direct.hold(secondRequest)
		if !second.Admitted || second.ReserveNanoUsd != computeT3Usd(5) {
			t.Fatalf("the second lie, once the first settled: %+v", second)
		}
		settled = direct.settleDirect(second.OpKey, lie)
		if settled.ChargedNanoUsd != computeT3Usd(10) || !settled.MismatchRecorded || !settled.Refused {
			t.Fatalf("the second lie's settlement %+v", settled)
		}
		if _, third := short(); third.Admitted || third.Refusal == nil || third.Refusal.Reason != controller.ComputeRefusalMismatch {
			t.Errorf("a third lie: %+v", third)
		}
		if tee := direct.holdCall(direct.teeRequest(computeT3Usd(2.58))); !tee.Admitted {
			t.Errorf("a TEE call of the refused network: %+v", tee.Refusal)
		}
		// one run books the network's shard, which another network's settled row may share
		direct.book()
		if booked := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, direct.networkId); booked != 2 {
			t.Fatalf("booked %d of the network's charges, want its two lies", booked)
		}
		if charged := t3.queryInt(`SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); charged != computeT3Usd(20) {
			t.Errorf("charged %d for the device's lies, want both whole", charged)
		}
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); absorbed != 0 {
			t.Errorf("absorbed %d for the device's lies", absorbed)
		}
		// each lie ran $5 past its reservation: twice the exposure bound in the window, charged past the budgets' room
		if overrun := t3.queryInt(`SELECT coalesce(sum(overrun_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); overrun != 2*exposureMax {
			t.Errorf("the lies ran %d past their reservations, want %d", overrun, 2*exposureMax)
		}
	})
}

// A review that finds a mismatch the network's refuses its direct calls at once, the first mismatch alone, and a later
// review dismissing it admits them again; a dismissed mismatch counts nowhere, so one within a day of it refuses
// nothing, and a third within a day of that one does.
func TestDirectReviewRefusesAtOnceAndDismissedCountsNowhere(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Now().UTC()

		reviewed := newComputeT3Direct(t3)
		reviewed.fund(computeT3Usd(20))
		if first := reviewed.reportMismatch(now); first.Refused || !reviewed.allowed() {
			t.Fatalf("a first mismatch: %+v", first)
		}
		opKey := reviewed.mismatches()[0].OpKey
		if !reviewed.review(opKey, model.ComputeDirectMismatchReviewNetwork, "case-3101") || reviewed.allowed() {
			t.Fatal("a review that found the first mismatch the network's did not refuse it")
		}
		row := reviewed.mismatches()[0]
		if row.Review == nil || *row.Review != model.ComputeDirectMismatchReviewNetwork || row.ReviewTime == nil || row.ReviewRef == nil || *row.ReviewRef != "case-3101" {
			t.Errorf("the reviewed row %+v", row)
		}
		lines := reviewed.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))
		if refused := reviewed.hold(reviewed.request(computeT3Usd(0.05), computeT3Usd(3), lines)); refused.Admitted || refused.Refusal == nil || refused.Refusal.Reason != controller.ComputeRefusalMismatch {
			t.Errorf("a direct call after the review: %+v", refused)
		}
		if reviewed.review(opKey, model.ComputeDirectMismatchReviewDismissed, "case-3102") || !reviewed.allowed() {
			t.Error("a later review dismissing it left the network refused")
		}

		dismissed := newComputeT3Direct(t3)
		dismissed.fund(computeT3Usd(20))
		dismissed.reportMismatch(now.Add(-2 * time.Hour))
		if dismissed.review(dismissed.mismatches()[0].OpKey, model.ComputeDirectMismatchReviewDismissed, "case-3103") {
			t.Fatal("a dismissal refused the network")
		}
		if second := dismissed.reportMismatch(now.Add(-time.Hour)); second.Refused || !dismissed.allowed() {
			t.Errorf("a mismatch an hour after a dismissed one: %+v", second)
		}
		if third := dismissed.reportMismatch(now); !third.Refused || dismissed.allowed() {
			t.Errorf("a mismatch an hour after an undismissed one: %+v", third)
		}
	})
}

// The record is kept 400 days and deleted with its network (compute-1's ttl, QD-1476). A network's two mismatches two
// days apart refuse it until compute_rollup_day deletes the one past 400 days, the other kept, and the network is
// admitted again. A network's compute closure, its deletion's step, deletes its mismatches in its transaction, and the
// rollup's pass deletes one a late settlement records after the closure, a closed account's.
func TestDirectMismatchPurgedAtFourHundredDaysAndWithTheNetwork(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Now().UTC()
		retention := model.DefaultComputeLedgerSettings().DirectMismatchRetention

		kept := newComputeT3Direct(t3)
		kept.fund(computeT3Usd(20))
		kept.reportMismatch(now.Add(-retention - 24*time.Hour))
		if second := kept.reportMismatch(now.Add(-retention + 24*time.Hour)); !second.Refused || kept.allowed() {
			t.Fatalf("two mismatches two days apart: %+v", second)
		}

		closing := newComputeT3Direct(t3)
		// a lot past the closure's 90 days, forfeited at the closure rather than refunded
		closing.credit(model.ComputeLotKindPurchase, computeT3Usd(20), now.Add(-100*24*time.Hour), nil)
		closing.rebuildFromLedger()
		closing.reportMismatch(now.Add(-time.Hour))
		if len(closing.mismatches()) != 1 {
			t.Fatal("the closing network's mismatch was not kept")
		}
		closed, err := controller.ComputeCloseNetwork(t3.env, t3.ctx, closing.settings, closing.networkId, nil)
		if err != nil || !closed.ClosedNow {
			t.Fatalf("the closure: %+v, %v", closed, err)
		}
		if found := closing.mismatches(); len(found) != 0 {
			t.Fatalf("the closure left %d mismatches", len(found))
		}
		// a settlement after the closure records one more, which the pass takes
		closing.reportMismatch(now)

		rollup := newComputeT3Rollup(t3, now)
		result := rollup.pass(nil)
		if result.PrunedDirectMismatchCount != 2 {
			t.Errorf("the pass deleted %d mismatches, want the old one and the closed account's", result.PrunedDirectMismatchCount)
		}
		if found := closing.mismatches(); len(found) != 0 {
			t.Errorf("the closed account keeps %d mismatches", len(found))
		}
		found := kept.mismatches()
		if len(found) != 1 || !found[0].MismatchTime.After(now.Add(-retention)) {
			t.Fatalf("the network's mismatches after the pass: %+v", found)
		}
		if !kept.allowed() {
			t.Error("the mismatch left alone still refuses the network")
		}
		// a second pass finds nothing more
		if again := rollup.pass(nil); again.PrunedDirectMismatchCount != 0 {
			t.Errorf("a second pass deleted %d", again.PrunedDirectMismatchCount)
		}
	})
}

// A direct call no lookup answers stays open, never charged, and compute_op_recover releases it at no charge once it is
// a day old, its hold and its exposure leaving the projection (§9.7, BAL-M12-04).
func TestDirectUnansweredHoldReleasedAfterADay(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(10))
		answer := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), direct.lines(computeT3Usd(500), computeT3Usd(500), computeT3Usd(500))))
		t3.mustExec(`UPDATE compute_op SET start_time = start_time - interval '25 hours' WHERE op_key = $1`, answer.OpKey)
		result, err := controller.ComputeRecover(t3.env, t3.ctx, direct.settings)
		if err != nil {
			t.Fatal(err)
		}
		if result.ExpiredProviderCounts[direct.providerId] != 1 {
			t.Errorf("the recover pass %+v", result)
		}
		if op := direct.op(answer.OpKey); op == nil || op.State != model.ComputeOpStateVoid {
			t.Errorf("the row %+v", op)
		}
		if projection := direct.read(); projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 {
			t.Errorf("the projection holds %d and owes %d", projection.HoldsNanoUsd, projection.UnsettledNanoUsd)
		}
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != 0 || exposure.ShortfallNanoUsd != 0 {
			t.Errorf("the sums %+v", exposure)
		}
	})
}

// A direct call on its own fresh agent's day, §16.5's default lines, at a provider whose costliest worst case is
// costliest: admitted, its reservation the agent's day's room where that is less.
func (self *computeT3Direct) agentCall(declared int64, costliest int64) (server.Id, *controller.ComputeDirectHoldRequest, *controller.ComputeHoldAnswer) {
	self.t3.t.Helper()
	agentId := server.NewId()
	lines, err := self.budgets()(self.t3.ctx, &controller.ComputeBudgetSubjects{
		NetworkId: self.networkId, Kind: model.ComputeChargeKindInference, SidecarId: self.sidecarId, AgentId: &agentId,
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	request := self.request(declared, costliest, lines)
	request.AgentId = &agentId
	return agentId, request, self.admitDirect(request)
}

// Nothing is absorbed on any path a direct call's overrun takes (Q-BAL-16 by the owner, QD-1678). Each call, on its own
// agent's fresh $5 day at a provider whose costliest worst case is $8, reserves the $5 and is served a costlier model
// billed $6.50. The first settles whole, its script counting the whole to its agent's day; a repeat answers the same
// whole charge and counts nothing more; the projection lost before the booking comes back from the rows with the whole
// charge unsettled and counted. The second's outcome is committed with no script, as a broker stopped after the row,
// and the booking's drop releases its hold with the whole charge counted. Booked, both charges are whole with nothing
// absorbed, the account falls by both, and the first agent's spent day refuses its next call.
func TestDirectAbsorbsNothingOnEveryPath(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(20))
		agentCap := direct.settings.DefaultAgentDayNanoUsd
		whole := computeT3Usd(6.50)
		receipt := computeT3DirectReceipt{servedModelId: "glm-5.2-pro", chargeNanoUsd: whole}

		firstAgentId, firstRequest, first := direct.agentCall(computeT3Usd(0.05), computeT3Usd(8))
		if first.ReserveNanoUsd != agentCap {
			t.Fatalf("the first call reserved %d, want the agent's day %d", first.ReserveNanoUsd, agentCap)
		}
		// the settlement, its script reaching the projection
		settled := direct.settleDirect(first.OpKey, receipt)
		if settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != whole {
			t.Fatalf("the settlement %+v", settled)
		}
		if op := direct.op(first.OpKey); op == nil || op.Outcome == nil || op.Outcome.AmountNanoUsd != whole || op.Outcome.AbsorbedNanoUsd != 0 {
			t.Fatalf("the row's outcome %+v", op)
		}
		if charged := direct.charged(firstAgentId, model.ComputeBudgetAgent); charged != whole {
			t.Errorf("the agent's day counts %d, want the whole %d", charged, whole)
		}
		// a repeat
		repeat := direct.settleDirect(first.OpKey, receipt)
		if repeat.State != controller.ComputeSettleRepeat || repeat.ChargedNanoUsd != whole {
			t.Errorf("the repeat %+v", repeat)
		}
		if charged := direct.charged(firstAgentId, model.ComputeBudgetAgent); charged != whole {
			t.Errorf("after the repeat the agent's day counts %d", charged)
		}
		// a lost projection, the first agent's counters with it, rebuilt from the rows
		direct.dropCache()
		if err := t3.redis.Delete(t3.ctx, []string{model.ComputeBudgetKey(direct.networkId, firstAgentId)}); err != nil {
			t.Fatal(err)
		}
		if rebuilt, err := controller.ComputeRebuild(t3.env, t3.ctx, direct.settings, direct.networkId, direct.budgets()); err != nil || !rebuilt {
			t.Fatalf("the rebuild: %v, %v", rebuilt, err)
		}
		if projection := direct.read(); projection.UnsettledNanoUsd != whole {
			t.Errorf("the rebuilt projection owes %d, want the whole %d", projection.UnsettledNanoUsd, whole)
		}
		if charged := direct.charged(firstAgentId, model.ComputeBudgetAgent); charged != whole {
			t.Errorf("the rebuilt agent's day counts %d, want the whole %d", charged, whole)
		}

		// the second's outcome committed with no script after it: its hold stays in the projection until the booking
		secondAgentId, _, second := direct.agentCall(computeT3Usd(0.05), computeT3Usd(8))
		outcome := computeT3Outcome(whole)
		if moved, err := model.ComputeOpSettle(t3.env, t3.ctx, direct.networkId, second.OpKey, true, outcome); err != nil || !moved.Moved {
			t.Fatalf("the second's outcome: %+v, %v", moved, err)
		}
		if charged := direct.charged(secondAgentId, model.ComputeBudgetAgent); charged != 0 {
			t.Fatalf("the second's agent counts %d before its booking", charged)
		}
		if result := direct.book(); result.BookedCount != 2 {
			t.Fatalf("booked %+v, want both calls", result)
		}
		if charged := direct.charged(secondAgentId, model.ComputeBudgetAgent); charged != whole {
			t.Errorf("the booking's drop counted %d to the second's agent, want the whole %d", charged, whole)
		}

		// booked whole, nothing absorbed, each keeping what ran past its reservation (QD-1713)
		for _, opKey := range []server.Id{first.OpKey, second.OpKey} {
			if amount := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); amount != whole {
				t.Errorf("a charge of %d, want the whole %d", amount, whole)
			}
			if overrun := t3.queryInt(`SELECT overrun_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); overrun != whole-agentCap {
				t.Errorf("a charge's overrun of %d, want %d", overrun, whole-agentCap)
			}
		}
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); absorbed != 0 {
			t.Errorf("absorbed %d", absorbed)
		}
		if account := direct.account(); account.SettledNanoUsd != computeT3Usd(20)-2*whole {
			t.Errorf("the account settled %d", account.SettledNanoUsd)
		}
		if projection := direct.read(); projection.UnsettledNanoUsd != 0 || projection.HoldsNanoUsd != 0 || projection.SettledNanoUsd != computeT3Usd(20)-2*whole {
			t.Errorf("the projection after the booking %+v", projection)
		}
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != 0 || exposure.ShortfallNanoUsd != 0 {
			t.Errorf("the sums after the booking %+v", exposure)
		}
		// the first agent's day, spent past its cap, refuses its next call
		firstRequest.RequestId = server.NewId()
		if next := direct.hold(firstRequest); next.Admitted || next.Refusal == nil || next.Refusal.Reason != controller.ComputeRefusalBudget {
			t.Errorf("the first agent's next call: %+v", next)
		}
	})
}

// The exposure bound still holds every admission, from the balance an overrun left (QD-1678): a $10 network's call,
// reserving its provider's $3 costliest worst case, is served a model billed $8 and charged all of it. On the $2 left,
// two calls at that provider are admitted, the network then at most $5 below its floor were both served the costliest,
// and a third is held until one settles.
func TestDirectExposureBoundHoldsAfterAnOverrun(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(10))
		_, _, lie := direct.agentCall(computeT3Usd(0.05), computeT3Usd(3))
		if lie.ReserveNanoUsd != computeT3Usd(3) {
			t.Fatalf("the call reserved %d", lie.ReserveNanoUsd)
		}
		if settled := direct.settleDirect(lie.OpKey, computeT3DirectReceipt{servedModelId: "glm-6-ultra", chargeNanoUsd: computeT3Usd(8)}); settled.ChargedNanoUsd != computeT3Usd(8) {
			t.Fatalf("the overrun's settlement %+v", settled)
		}
		direct.book()
		if account := direct.account(); account.SettledNanoUsd != computeT3Usd(2) {
			t.Fatalf("the account settled %d after the overrun", account.SettledNanoUsd)
		}
		_, _, first := direct.agentCall(computeT3Usd(0.05), computeT3Usd(3))
		direct.agentCall(computeT3Usd(0.05), computeT3Usd(3))
		if exposure := direct.exposure(); exposure.ExposureNanoUsd != 2*computeT3Usd(2.95) {
			t.Errorf("the sums %+v", exposure)
		}
		agentId := server.NewId()
		third := direct.request(computeT3Usd(0.05), computeT3Usd(3), []*model.ComputeBudgetLine{computeT3DayLine(agentId, model.ComputeBudgetAgent, computeT3Usd(5))})
		third.AgentId = &agentId
		if held := direct.hold(third); held.Admitted || held.Refusal == nil || held.Refusal.Reason != controller.ComputeRefusalHeld {
			t.Fatalf("a third past the exposure bound: %+v", held)
		}
		if settled := direct.settleDirect(first.OpKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(0.02)}); settled.ChargedNanoUsd != computeT3Usd(0.02) {
			t.Fatalf("the first's settlement %+v", settled)
		}
		third.RequestId = server.NewId()
		if again := direct.hold(third); !again.Admitted {
			t.Errorf("the third, once the first settled: %+v", again.Refusal)
		}
	})
}

// An overrun that takes the balance under the floor follows the ledger's floor and suspension rules as any charge
// does (QD-1678): a $1 network's call, reserving its provider's $3 costliest worst case, is served a model billed $4
// and charged all of it; booked, the account stands $3 under zero, under M12's floor of zero; the next direct call is
// refused balance; the states' review suspends the network, and its TEE calls are refused as a suspended network's.
func TestDirectOverrunUnderTheFloorSuspends(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(1))
		_, request, call := direct.agentCall(computeT3Usd(0.05), computeT3Usd(3))
		if settled := direct.settleDirect(call.OpKey, computeT3DirectReceipt{servedModelId: "glm-6-ultra", chargeNanoUsd: computeT3Usd(4)}); settled.ChargedNanoUsd != computeT3Usd(4) {
			t.Fatalf("the overrun's settlement %+v", settled)
		}
		direct.book()
		if account := direct.account(); account.SettledNanoUsd != -computeT3Usd(3) {
			t.Fatalf("the account settled %d, want $3 under zero", account.SettledNanoUsd)
		}
		request.RequestId = server.NewId()
		if next := direct.hold(request); next.Admitted || next.Refusal == nil || next.Refusal.Reason != controller.ComputeRefusalBalance {
			t.Errorf("a direct call under the floor: %+v", next)
		}
		change, err := controller.ComputeSuspendEvaluate(t3.env, t3.ctx, direct.settings, direct.networkId)
		if err != nil {
			t.Fatal(err)
		}
		if change.To != model.ComputeAccountStateSuspended || change.BalanceNanoUsd != -computeT3Usd(3) {
			t.Fatalf("the review %+v, want the network suspended", change)
		}
		if state, err := controller.ComputeAccountStateOf(t3.env, t3.ctx, direct.networkId); err != nil || state != model.ComputeAccountStateSuspended {
			t.Errorf("the stored state %s, %v", state, err)
		}
		if tee := direct.holdCall(direct.teeRequest(computeT3Usd(0.01))); tee.Admitted || tee.Refusal == nil || tee.Refusal.Reason != controller.ComputeRefusalBalance {
			t.Errorf("a TEE call of the suspended network: %+v", tee)
		}
	})
}

// The spend view counts a direct call's overrun as the network's spend (QD-1678): a direct call's row, reserving $0.25
// of its provider's $3 costliest worst case, settles a $2.40 receipt on the direct path and is booked beside a TEE
// call's $1; the view's inference line, its total and today's day, its member's row, the member's own view and the
// charges route each carry the whole $2.40, the charge's absorbed amount zero, and the charges route answers the $2.15
// past the reservation on the direct call's charge and nothing past on the TEE call's (QD-1713).
func TestDirectOverrunCountedInTheSpendView(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := computeT3Midday(time.Now().UTC())
		spending := newComputeT3Spending(t3, now)
		memberA, agentId := spending.memberA, spending.agentId
		catalogId := "engy-glm-5.2"
		version, priceRead := int64(3), int64(1764000000000)
		costliest := computeT3Usd(3)
		opKey := server.NewId()
		op := &model.ComputeOp{
			OpKey: opKey, NetworkId: spending.networkId, State: model.ComputeOpStateOpen, Kind: model.ComputeChargeKindInference,
			SubjectRef: server.NewId(), SidecarId: spending.sidecarId, AgentId: &agentId, MemberId: &memberA, CatalogId: &catalogId,
			CatalogVersion: &version, Provider: 2, PriceRead: &priceRead, HoldNanoUsd: computeT3Usd(0.05),
			ReserveNanoUsd: computeT3Usd(0.25), CostliestNanoUsd: &costliest, StartTime: now.Add(-time.Hour).Truncate(time.Minute),
		}
		if inserted, _, err := model.ComputeOpInsertOpen(spending.env, t3.ctx, spending.settings, op); err != nil || !inserted {
			t.Fatalf("the call's row: %v %v", inserted, err)
		}
		whole := computeT3Usd(2.40)
		settled, err := controller.ComputeSettle(spending.env, t3.ctx, spending.settings, &controller.ComputeSettleRequest{
			NetworkId: spending.networkId, OpKey: opKey, Path: model.ComputeHoldPathDirect,
			Outcome: &controller.ComputeOutcome{Units: model.ComputeUnits{InputTokens: 100_000, OutputTokens: 10_000}, AmountNanoUsd: whole,
				CostNanoUsd: whole * 5 / 6, EndTime: now, SettleTime: now},
		})
		if err != nil || settled.State != controller.ComputeSettleSettled || settled.Outcome.AmountNanoUsd != whole || settled.Outcome.AbsorbedNanoUsd != 0 {
			t.Fatalf("the settlement %+v, %v", settled, err)
		}
		if result := spending.book(); result.BookedCount != 1 {
			t.Fatalf("booked %+v", result)
		}
		teeKey := spending.settle(&computeT3Charge{kind: model.ComputeChargeKindInference, amount: computeT3Usd(1), start: now.Add(-2 * time.Hour),
			agentId: &agentId, memberId: &memberA, catalogId: "chutes-qwen3.8-27b-tee-high", provider: 1})
		days := func(line *handler.ComputeSpendLineBody) int64 {
			sum := int64(0)
			for _, day := range line.Days {
				if day != nil {
					sum += day.AmountNanoUsd
				}
			}
			return sum
		}
		owner := spending.device(memberA, bridge.MemberRole_MEMBER_ROLE_OWNER)
		line := computeT3SpendLine(spending.view(owner, model.ComputeSpendByNone), model.ComputeChargeKindInference)
		spent := whole + computeT3Usd(1)
		if line == nil || line.Total == nil || line.Total.AmountNanoUsd != spent || line.Total.Count != 2 || days(line) != spent {
			t.Fatalf("the inference line %+v, want the whole %d and the TEE call's $1 in its total and its days", line, whole)
		}
		byMember := computeT3SpendLine(spending.view(owner, model.ComputeSpendByMember), model.ComputeChargeKindInference)
		if byMember == nil || len(byMember.Rows) != 1 || byMember.Rows[0].Total == nil || byMember.Rows[0].Total.AmountNanoUsd != spent {
			t.Errorf("the line by member %+v", byMember)
		}
		member := spending.device(memberA, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if own := computeT3SpendLine(spending.view(member, model.ComputeSpendByNone), model.ComputeChargeKindInference); own == nil || own.Total == nil || own.Total.AmountNanoUsd != spent {
			t.Errorf("the member's own line %+v", own)
		}
		charges := spending.chargePages(owner, 100)
		if len(charges) != 2 {
			t.Fatalf("the charges route answered %d charges", len(charges))
		}
		for _, charge := range charges {
			switch charge.ChargeId {
			case opKey:
				if charge.AmountNanoUsd != whole || charge.AbsorbedNanoUsd != 0 || charge.OverrunNanoUsd != whole-computeT3Usd(0.25) {
					t.Errorf("the direct call's charge %+v", charge)
				}
			case teeKey:
				if charge.AmountNanoUsd != computeT3Usd(1) || charge.AbsorbedNanoUsd != 0 || charge.OverrunNanoUsd != 0 {
					t.Errorf("the TEE call's charge %+v", charge)
				}
			default:
				t.Errorf("a charge of no call here %+v", charge)
			}
		}
	})
}
