//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The current direct ledger and settlement worker are unbound. This fixture
// bridges the ordinary ledger hold and accounting operations, and emulates only
// the missing post-admission decisions with the real provider adapter's usage.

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
	world *computeLedgerWorld

	stateLock   sync.Mutex
	networks    map[sidecar.Id]bool
	budgetLines map[sidecar.Id][]*computemodel.ComputeBudgetLine
	holds       map[sidecar.Id]computeservice.ComputeDirectHoldRequest
	mismatches  map[sidecar.Id]map[sidecar.Id]bool
}

func newDirectFixtureLedger(world *computeLedgerWorld) *directFixtureLedger {
	return &directFixtureLedger{
		world: world, networks: map[sidecar.Id]bool{}, budgetLines: map[sidecar.Id][]*computemodel.ComputeBudgetLine{},
		holds: map[sidecar.Id]computeservice.ComputeDirectHoldRequest{}, mismatches: map[sidecar.Id]map[sidecar.Id]bool{},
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

func (self *directFixtureLedger) budgets(ctx context.Context, subjects *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
	lines := func() []*computemodel.ComputeBudgetLine {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.budgetLines[subjects.NetworkId]
	}()
	if lines != nil {
		return lines, nil
	}
	return self.world.inferenceBudgets(ctx, subjects)
}

// Takes an ordinary inference hold on the private ledger. The registered
// authorization handler still calculates and passes the direct reservation.
func (self *directFixtureLedger) Hold(ctx context.Context, request *computeservice.ComputeDirectHoldRequest) (*computeservice.ComputeDirectHoldAnswer, error) {
	if request.CostliestNanoUsd < request.HoldNanoUsd {
		return nil, errors.New("direct fixture got a reservation below the declared hold")
	}
	lines, err := self.budgets(ctx, &computeledger.ComputeBudgetSubjects{
		NetworkId: request.NetworkId, Kind: computemodel.ComputeChargeKindInference,
		SidecarId: request.SidecarId, AgentId: request.AgentId, MemberId: request.MemberId,
	})
	if err != nil {
		return nil, err
	}
	answer, err := computeledger.ComputeHold(self.world.env, ctx, self.world.settings, &computeledger.ComputeHoldRequest{
		NetworkId: request.NetworkId, SubjectRef: request.RequestId, SidecarId: request.SidecarId,
		AgentId: request.AgentId, MemberId: request.MemberId, CatalogId: &request.CatalogId, CatalogVersion: &request.CatalogVersion,
		Provider: int16(request.Provider), PriceRead: &request.PriceRead, HoldNanoUsd: request.HoldNanoUsd,
		ReserveNanoUsd: request.HoldNanoUsd, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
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
		}
	}
	if answer.Admitted {
		self.stateLock.Lock()
		self.holds[answer.OpKey] = *request
		self.stateLock.Unlock()
	}
	return result, nil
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

// Models the unfinished direct-only mismatch flag. A repeated receipt for
// the same operation still leaves one flag.
func (self *directFixtureLedger) noteMismatch(networkId sidecar.Id, opKey sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.mismatches[networkId] == nil {
		self.mismatches[networkId] = map[sidecar.Id]bool{}
	}
	self.mismatches[networkId][opKey] = true
}

func (self *directFixtureLedger) mismatchCount(networkId sidecar.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.mismatches[networkId])
}

// Applies the fixture mismatch admission decision after the normal guard.
func (self *directFixtureLedger) checkMismatch(request *computeservice.ComputeRequest) *computeservice.ComputeRefusal {
	if request.Route().Name == computeservice.ComputeRouteInferAuthorize && self.mismatchCount(request.Caller.NetworkId) >= 2 {
		return &computeservice.ComputeRefusal{Code: computeservice.ComputeRefusalModelRefused, Reason: "direct_mismatch"}
	}
	return nil
}

// Captures each attempt the device hands to settlement and mismatch reporting.
type directFixtureEvents struct {
	stateLock sync.Mutex
	calls     []*sidecar.InferDirectCall
	reports   []*sidecar.InferDirectReceiptReport
}

func (self *directFixtureEvents) Keep(_ context.Context, call *sidecar.InferDirectCall) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls = append(self.calls, call)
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

// Runs the missing receipt settlement handoff against the real verifier and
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
		NetworkId: hold.NetworkId, OpKey: call.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: self.ledger.budgets,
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
	if !strings.HasSuffix(hold.CatalogId, "-"+usage.ModelId) {
		self.ledger.noteMismatch(hold.NetworkId, call.OpKey)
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
