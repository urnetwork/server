//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The fixture controls budget lines and receipt delivery. The broker and the
// scripted deliveries share the direct ledger and its mismatch records.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// The direct fixture's service-side state. The balance, operations, budgets,
// charges and lot draws remain in the real ledger.
type directFixtureLedger struct {
	// The broker uses the real SettleDirect, FlagMismatch and DirectAllowed.
	computeservice.ComputeDirectSettleLedger
	// The real ledger whole, whose Hold takes every call a case gives no lines of its own.
	shipped computeservice.ComputeDirectLedger
	world   *computeLedgerWorld

	stateLock   sync.Mutex
	networks    map[sidecar.Id]bool
	budgetLines map[sidecar.Id][]*computemodel.ComputeBudgetLine
	// Every network's lines by who a call is for, nil for the defaults.
	resolveLines func(subjects *computeledger.ComputeBudgetSubjects) []*computemodel.ComputeBudgetLine
	holds        map[sidecar.Id]computeservice.ComputeDirectHoldRequest
}

func newDirectFixtureLedger(world *computeLedgerWorld) *directFixtureLedger {
	shipped := computeservice.NewComputeDirectLedger(world.env, world.settings)
	return &directFixtureLedger{
		ComputeDirectSettleLedger: shipped,
		shipped:                   shipped,
		world:                     world,
		networks:                  map[sidecar.Id]bool{},
		budgetLines:               map[sidecar.Id][]*computemodel.ComputeBudgetLine{},
		holds:                     map[sidecar.Id]computeservice.ComputeDirectHoldRequest{},
	}
}

// Loads standing only for this test's enrolled networks.
func (self *directFixtureLedger) allowNetwork(networkId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networks[networkId] = true
}

func (self *directFixtureLedger) Standing(networkId connect.Id) (sidecar.AbuseStanding, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return sidecar.AbuseStandingStandard, self.networks[sidecar.Id(networkId)]
}

func (self *directFixtureLedger) Verified(networkId connect.Id) (bool, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	known := self.networks[sidecar.Id(networkId)]
	return known, known
}

// Puts one subject at a named cap for the ordinary ledger's budget check.
func (self *directFixtureLedger) setBudget(networkId sidecar.Id, line *computemodel.ComputeBudgetLine) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.budgetLines[networkId] = []*computemodel.ComputeBudgetLine{line}
}

// Gives each call the lines that bind its own agent, device and member.
func (self *directFixtureLedger) setLines(resolve func(subjects *computeledger.ComputeBudgetSubjects) []*computemodel.ComputeBudgetLine) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.resolveLines = resolve
}

// The lines a case gave the call's subjects, nil for none.
func (self *directFixtureLedger) caseLines(subjects *computeledger.ComputeBudgetSubjects) []*computemodel.ComputeBudgetLine {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.resolveLines != nil {
		return self.resolveLines(subjects)
	}
	return self.budgetLines[subjects.NetworkId]
}

func (self *directFixtureLedger) budgets(ctx context.Context, subjects *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
	if lines := self.caseLines(subjects); lines != nil {
		return lines, nil
	}
	return self.world.inferenceBudgets(ctx, subjects)
}

// The real ledger's hold, under the defaults and the network's signed policy. A case that gave a subject lines of its
// own has the same hold taken against those.
func (self *directFixtureLedger) Hold(ctx context.Context, request *computeservice.ComputeDirectHoldRequest) (*computeservice.ComputeDirectHoldAnswer, error) {
	if request.CostliestNanoUsd < request.HoldNanoUsd {
		return nil, errors.New("direct fixture got a reservation below the declared hold")
	}
	lines := self.caseLines(&computeledger.ComputeBudgetSubjects{
		NetworkId: request.NetworkId, Kind: computemodel.ComputeChargeKindInference,
		SidecarId: request.SidecarId, AgentId: request.AgentId, MemberId: request.MemberId,
	})
	if lines == nil {
		answer, err := self.shipped.Hold(ctx, request)
		if err == nil && answer.Admitted {
			self.noteHold(answer.OpKey, request)
		}
		return answer, err
	}
	answer, err := computeledger.ComputeHold(self.world.env, ctx, self.world.settings, &computeledger.ComputeHoldRequest{
		NetworkId: request.NetworkId, SubjectRef: request.RequestId, SidecarId: request.SidecarId,
		AgentId: request.AgentId, MemberId: request.MemberId, CatalogId: &request.CatalogId, CatalogVersion: &request.CatalogVersion,
		Provider: int16(request.Provider), PriceRead: &request.PriceRead, HoldNanoUsd: request.HoldNanoUsd,
		ReserveNanoUsd: request.CostliestNanoUsd, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathDirect,
		Lines: lines, Budgets: self.budgets,
	})
	if err != nil {
		return nil, err
	}
	result := &computeservice.ComputeDirectHoldAnswer{Admitted: answer.Admitted, OpKey: answer.OpKey}
	if answer.Refusal != nil {
		refusal := computeledger.ComputeRefusalAnswer(answer.Refusal)
		result.Refusal = &computeservice.ComputeRefusal{
			Code: computeservice.ComputeRefusalCode(refusal.Code), Reason: refusal.Reason, RetryAfter: refusal.RetryAfter,
			Budget: refusal.Budget, Period: refusal.Period,
		}
	}
	if answer.Admitted {
		self.noteHold(answer.OpKey, request)
	}
	return result, nil
}

// Keeps what an admitted call was held under, for a case to read back.
func (self *directFixtureLedger) noteHold(opKey sidecar.Id, request *computeservice.ComputeDirectHoldRequest) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holds[opKey] = *request
}

// Releases an operation as the real retry path does after an unknown lookup.
func (self *directFixtureLedger) Release(ctx context.Context, networkId sidecar.Id, opKey sidecar.Id) (computeledger.ComputeReleaseState, error) {
	return computeledger.ComputeRelease(self.world.env, ctx, self.world.settings, networkId, opKey)
}

func (self *directFixtureLedger) hold(opKey sidecar.Id) (computeservice.ComputeDirectHoldRequest, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hold, ok := self.holds[opKey]
	return hold, ok
}

// Count the ledger's rows so replaying a receipt must leave one flag.
func (self *directFixtureLedger) mismatchCount(networkId sidecar.Id) int {
	self.world.t.Helper()
	rows, err := computemodel.ComputeDirectMismatchesOf(self.world.env, self.world.t.Context(), networkId)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return len(rows)
}

// Captures each attempt the device hands to settlement and mismatch reporting.
type directFixtureEvents struct {
	// The device's own settlement keeper, for a case that settles as the app does. Nil only records.
	settlement sidecar.InferDirectSettlement

	stateLock sync.Mutex
	calls     []*sidecar.InferDirectCall
	reports   []*sidecar.InferDirectReceiptReport
	handOff   func(ctx context.Context, call *sidecar.InferDirectCall)
}

// Without the device's keeper the test delivers the captured call later, so there is no synchronous charge.
func (self *directFixtureEvents) Keep(ctx context.Context, call *sidecar.InferDirectCall) *sidecar.InferDirectCharge {
	settlement, handOff := func() (sidecar.InferDirectSettlement, func(context.Context, *sidecar.InferDirectCall)) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.calls = append(self.calls, call)
		return self.settlement, self.handOff
	}()
	if handOff != nil {
		handOff(ctx, call)
	}
	if settlement == nil {
		return nil
	}
	return settlement.Keep(ctx, call)
}

// Runs handOff on each later call before the answer's end reaches its caller.
func (self *directFixtureEvents) onKeep(handOff func(ctx context.Context, call *sidecar.InferDirectCall)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.handOff = handOff
}

func (self *directFixtureEvents) ReportReceipt(_ context.Context, report *sidecar.InferDirectReceiptReport) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reports = append(self.reports, report)
}

func (self *directFixtureEvents) snapshot() ([]*sidecar.InferDirectCall, []*sidecar.InferDirectReceiptReport) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*sidecar.InferDirectCall(nil), self.calls...), append([]*sidecar.InferDirectReceiptReport(nil), self.reports...)
}

// Reads the actual provider adapter from the current broker generation.
func (self *directComputeWorld) directAdapter(ctx context.Context) computeservice.ComputeProvider {
	self.t.Helper()
	adapter, err := self.engine.Providers().Reachable(ctx, computeservice.ComputeProviderIdEngy)
	if err != nil {
		self.t.Fatal(err)
	}
	return adapter
}

// Looks up a recorded direct attempt through engy's signed usage endpoint.
func (self *directComputeWorld) directUsage(ctx context.Context, call *sidecar.InferDirectCall) (*computeservice.ComputeUsage, error) {
	self.awaitProviderEnd(ctx, call.Nonce)
	return self.directAdapter(ctx).DirectUsage(ctx, []byte(strconv.FormatInt(call.Nonce, 10)), nil)
}

// Runs the scripted receipt settlement handoff against the real verifier and
// accounting. The caller checks the ledger independently of this answer.
func (self *directComputeWorld) settleReceipt(ctx context.Context, call *sidecar.InferDirectCall) *computeledger.ComputeSettleAnswer {
	self.t.Helper()
	self.awaitProviderEnd(ctx, call.Nonce)
	usage, err := self.directAdapter(ctx).VerifyReceipt(call.Receipt, call.BodySha256)
	if err != nil {
		self.t.Fatalf("verify private provider receipt: %v", err)
	}
	return self.settleDirectUsage(ctx, call, usage)
}

// Writes the provider counts once through the ledger. The fixture's two
// catalog prices are fixed, so independently calculated costs are exact.
func (self *directComputeWorld) settleDirectUsage(ctx context.Context, call *sidecar.InferDirectCall, usage *computeservice.ComputeUsage) *computeledger.ComputeSettleAnswer {
	self.t.Helper()
	hold, ok := self.ledger.hold(call.OpKey)
	if !ok {
		self.t.Fatal("no committed hold for provider usage")
	}
	op, err := computemodel.ComputeOpGet(self.env, ctx, hold.NetworkId, call.OpKey)
	if err != nil {
		self.t.Fatal(err)
	}
	price := int64(1000)
	if usage.ModelId == directFixtureOther {
		price *= 2
	}
	amount := price * int64(usage.InputTokens+usage.OutputTokens)
	// The fixture's provider can report a receipt over its priced usage.
	gammaNanoUsd := sidecar.DefaultInferEngySettings().GammaNanoUsd
	receiptMicroUsd := usage.ChargeNanoGamma * gammaNanoUsd / 1_000_000_000_000
	amount = max(amount, receiptMicroUsd*1000)
	self.computeLedgerWorld.clock.AdvanceTo(op.StartTime)
	settlement, err := computeledger.ComputeSettle(self.env, ctx, self.computeLedgerWorld.settings, &computeledger.ComputeSettleRequest{
		NetworkId: hold.NetworkId, OpKey: call.OpKey, Path: computemodel.ComputeHoldPathDirect, Budgets: self.ledger.budgets,
		Outcome: &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{
				InputTokens: int64(usage.InputTokens), OutputTokens: int64(usage.OutputTokens),
				CachedTokens: int64(usage.CachedInputTokens),
			},
			AmountNanoUsd: amount, CostNanoUsd: amount, EndTime: op.StartTime, SettleTime: self.computeLedgerWorld.clock.Now(),
		},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	// The synthetic catalog has two models, with no aliases.
	declared := strings.TrimPrefix(hold.CatalogId, string(computeservice.ComputeProviderIdEngy)+"-")
	served := computeledger.ComputeDirectJudge(usage.ModelId, []string{declared}, []string{directFixtureModelPart, directFixtureOther})
	if settlement.State == computeledger.ComputeSettleSettled && served == computeledger.ComputeDirectServedMismatch {
		if err := self.ledger.FlagMismatch(ctx, &computeservice.ComputeDirectMismatch{
			NetworkId: hold.NetworkId, OpKey: call.OpKey, Provider: hold.Provider,
			CatalogId: hold.CatalogId, ServedModelId: usage.ModelId, Time: settlement.Outcome.SettleTime,
		}); err != nil {
			self.t.Fatal(err)
		}
	}
	if err := self.dropFlightHash(ctx, call.Nonce); err != nil {
		self.t.Fatal(err)
	}
	return settlement
}

// Releases the real operation at the pending fixture's 24-hour boundary.
func (self *directComputeWorld) retireUnanswered(ctx context.Context, call *sidecar.InferDirectCall, asOf time.Time) error {
	if asOf.Before(time.Unix(0, call.Nonce).Add(24 * time.Hour)) {
		return nil
	}
	hold, ok := self.ledger.hold(call.OpKey)
	if !ok {
		return fmt.Errorf("no held operation for pending provider usage")
	}
	if _, err := self.ledger.Release(ctx, hold.NetworkId, call.OpKey); err != nil {
		return err
	}
	return self.dropFlightHash(ctx, call.Nonce)
}
