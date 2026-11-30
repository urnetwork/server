//go:build sidecar_pending

package computet3

// Direct calls in the ledger on the private stack's PostgreSQL and Redis, running the real Lua (BAL-M12-21; DESIGN-COMPUTE
// §9.7's direct row and Budgets as caps, §9.11, D-BAL-5, D-BAL-15, Q-BAL-16's (b), QD-1260; R2-10's acceptance): a
// fake adapter's costlier receipt charging no agent, device or member past its cap, parallel calls spending no room
// twice, the rest absorbed, booked and shown; the open shortfalls held within $5; CO-42's ordinary call on a small
// balance; a price read while a call is open applying only to calls after it; a second mismatch refusing direct calls
// only; an alias no mismatch; a bound the provider enforces absorbing nothing; and, beside the plan's, no shortfall
// while the mismatch record is not in the database, and an unanswered hold released at no charge after a day.
//
// The mismatch record waits on question bal-m12-21-direct-mismatch-row, so its steps are not in the registered groups:
// a test that needs it applies model.ComputeDirectMismatchMigrations to its own database first, as the answer's build
// will register them.

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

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

// Applies the mismatch record's declared steps to this test's database.
func (self *computeT3Direct) applyMismatchRecord() {
	self.t3.t.Helper()
	for _, migration := range model.ComputeDirectMismatchMigrations() {
		self.t3.mustExec(migration.Sql)
	}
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

// R2-10's acceptance: independent agent, device and member caps at their last cents, each in turn the one with the
// least room. Parallel calls behind one barrier spend no room twice: the first admitted reserves the smallest room, the
// rest are held, no line reserved past it. The fake adapter's receipt for a costlier model is charged to the network no
// more than the reservation, so every budget lands at most at its cap; the rest is absorbed, booked as the charge's
// absorbed_nano_usd, kept out of the day's spend, and shown on the settlement as the provider's charge, the part
// charged and what URnetwork covered; and the network is flagged for the mismatch.
func TestDirectCostlierReceiptChargesNoOnePastACap(t *testing.T) {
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
			direct.applyMismatchRecord()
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

			// the fake adapter serves the costlier model and bills $2.40 for it
			adapter := &computeT3DirectAdapter{receipt: computeT3DirectReceipt{servedModelId: "glm-5.2-pro", chargeNanoUsd: computeT3Usd(2.40)}}
			opKey := admitted[0].OpKey
			settled := direct.settleDirect(opKey, adapter.serve(opKey))
			if settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != room ||
				settled.AbsorbedNanoUsd != computeT3Usd(2.40)-room || settled.ProviderChargeNanoUsd != computeT3Usd(2.40) {
				t.Fatalf("%s: the settlement %+v", c.name, settled)
			}
			if settled.Served != controller.ComputeDirectServedMismatch || !settled.MismatchRecorded || settled.Refused {
				t.Errorf("%s: the mismatch %+v, want recorded, the network flagged and not yet refused", c.name, settled)
			}
			for _, line := range lines {
				if charged := direct.charged(line.SubjectId, line.Budget); line.CapNanoUsd < charged {
					t.Errorf("%s: %s is charged %d past its cap %d", c.name, line.Budget, charged, line.CapNanoUsd)
				}
			}
			if charged := direct.charged(lines[0].SubjectId, lines[0].Budget); charged != agentCap-computeT3Usd(c.agentRoom)+room {
				t.Errorf("%s: the agent is charged %d", c.name, charged)
			}
			if exposure := direct.exposure(); exposure.ShortfallNanoUsd != 0 || exposure.ExposureNanoUsd != 0 {
				t.Errorf("%s: the sums after the settlement %+v", c.name, exposure)
			}

			// booked: the charge the reservation, the absorbed excess beside it, the day's spend without it
			if result := direct.book(); result.BookedCount != 1 {
				t.Fatalf("%s: booked %+v", c.name, result)
			}
			if amount := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); amount != room {
				t.Errorf("%s: the charge is %d", c.name, amount)
			}
			if absorbed := t3.queryInt(`SELECT absorbed_nano_usd FROM compute_charge WHERE charge_id = $1`, opKey); absorbed != computeT3Usd(2.40)-room {
				t.Errorf("%s: the charge absorbed %d", c.name, absorbed)
			}
			if spent := t3.queryInt(`SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge_day WHERE network_id = $1`, direct.networkId); spent != room {
				t.Errorf("%s: the day's spend is %d", c.name, spent)
			}
			if account := direct.account(); account.SettledNanoUsd != computeT3Usd(10)-room {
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
		direct.applyMismatchRecord()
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
		if settled := direct.settleDirect(first.OpKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(0.03)}); settled.State != controller.ComputeSettleSettled || settled.AbsorbedNanoUsd != 0 {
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
// used, nothing absorbed, its end and settle times its minutes. A $10 balance runs five such calls at once and holds a
// sixth; $5 runs three.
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
		if settled.State != controller.ComputeSettleSettled || settled.ChargedNanoUsd != computeT3Usd(0.02) || settled.AbsorbedNanoUsd != 0 ||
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
// only after that call's read is charged no more than the first call's own reservation and counts as the provider's
// substitution, never the network's mismatch.
func TestDirectPriceReadWhileOpenAppliesOnlyAfter(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.applyMismatchRecord()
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
		if settled.ChargedNanoUsd != computeT3Usd(3) || settled.AbsorbedNanoUsd != computeT3Usd(1.50) || settled.Served != controller.ComputeDirectServedSubstitution || settled.MismatchRecorded {
			t.Errorf("the first call's settlement %+v", settled)
		}
		mismatches, err := model.ComputeDirectMismatchesOf(t3.env, t3.ctx, direct.networkId)
		if err != nil || len(mismatches) != 0 || !direct.allowed() {
			t.Errorf("the substitution flagged the network: %v, %v", mismatches, err)
		}
	})
}

// A second mismatch within 30 days refuses the network's direct calls, model_refused naming the mismatch, and nothing
// else: its TEE calls are admitted as before. A first mismatch flags; two 31 days apart refuse nothing; a review that
// dismisses one of two admits the network again, and one that finds a single mismatch the network's refuses it.
func TestDirectSecondMismatchRefusesDirectCallsOnly(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.applyMismatchRecord()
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
		direct.applyMismatchRecord()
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
// once, and every receipt within the bound is charged whole, nothing absorbed.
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
			if settled.ChargedNanoUsd != charge || settled.AbsorbedNanoUsd != 0 {
				t.Errorf("a bound call's settlement %+v", settled)
			}
		}
		direct.book()
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, direct.networkId); absorbed != 0 {
			t.Errorf("absorbed %d", absorbed)
		}
	})
}

// While the mismatch record is not in the database (question bal-m12-21-direct-mismatch-row), the shortfall bound is
// zero: a call is admitted only where every budget can take its provider's costliest worst case, so a second call on
// an agent's fresh $5 day, where the first reserved the provider's $3, is refused budget rather than reserving the $2
// left; with the record, it reserves the $2. A mismatch is kept nowhere meanwhile and the network stays allowed.
func TestDirectWithoutTheMismatchRecordAdmitsNoShortfall(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(20))
		lines := direct.lines(computeT3Usd(5), computeT3Usd(500), computeT3Usd(500))
		if first := direct.admitDirect(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); first.ReserveNanoUsd != computeT3Usd(3) {
			t.Errorf("the first reserves %d", first.ReserveNanoUsd)
		}
		second := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines))
		if second.Admitted || second.Refusal == nil || second.Refusal.Reason != controller.ComputeRefusalBudget || second.Refusal.Line != lines[0] {
			t.Fatalf("the second without the record: %+v", second)
		}
		_, err := controller.ComputeDirectMismatch(t3.env, t3.ctx, direct.settings, &controller.ComputeDirectMismatchReport{
			NetworkId: direct.networkId, OpKey: server.NewId(), Provider: direct.providerId, CatalogId: direct.catalogId,
			ServedModelId: "glm-5.2-pro", Time: time.Now(),
		})
		if !errors.Is(err, model.ErrComputeDirectMismatchUnkept) || !direct.allowed() {
			t.Errorf("a mismatch without the record: %v", err)
		}
		direct.applyMismatchRecord()
		if again := direct.hold(direct.request(computeT3Usd(0.05), computeT3Usd(3), lines)); !again.Admitted || again.ReserveNanoUsd != computeT3Usd(2) {
			t.Errorf("the second with the record: %+v", again)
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
