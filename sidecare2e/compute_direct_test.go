//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const directFixturePrompt = "Check the synthetic direct inference fixture."
const directFixtureCharge = 90_000

// One ordinary requester and independently specified provider usage.
func directFixtureRequest() *sidecar.InferRequest {
	return &sidecar.InferRequest{
		Model: directFixtureModel,
		Messages: []*sidecar.InferMessage{{
			Role:  sidecar.InferRoleUser,
			Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: directFixturePrompt}},
		}},
	}
}

func directFixtureTurn() *computetest.FakeInferenceTurn {
	return &computetest.FakeInferenceTurn{
		Deltas: []string{directFixtureAnswer}, Usage: &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20},
	}
}

// Collects one user-visible response and its final verdict.
type directFixtureResult struct {
	// the whole answer of a call that ended
	text string
	// what the call showed, however it ended
	shown string
	usage *sidecar.InferUsage
	err   error
}

// Prints the usage and the refusal a failed check has to show, not their addresses.
func (self directFixtureResult) String() string {
	usage := "none"
	if self.usage != nil {
		usage = fmt.Sprintf("%+v", *self.usage)
	}
	return fmt.Sprintf("{text %q, usage %s, error %v}", self.text, usage, self.err)
}

func readDirectAnswer(ctx context.Context, events <-chan *sidecar.InferEvent, err error) directFixtureResult {
	if err != nil {
		return directFixtureResult{err: err}
	}
	var text strings.Builder
	answer := directFixtureResult{}
	for {
		select {
		case <-ctx.Done():
			return directFixtureResult{err: ctx.Err()}
		case event, ok := <-events:
			if !ok {
				return directFixtureResult{err: errors.New("inference stream closed without a verdict")}
			}
			switch event.Kind {
			case sidecar.InferEventText:
				text.WriteString(event.Text)
				answer.shown = text.String()
			case sidecar.InferEventUsage:
				answer.usage = event.Usage
			case sidecar.InferEventError:
				answer.err = event.Error
				return answer
			case sidecar.InferEventEnd:
				answer.text = text.String()
				return answer
			}
		}
	}
}

func callDirect(ctx context.Context, caller *directComputeCaller, request *sidecar.InferRequest) directFixtureResult {
	events, err := caller.Router.Infer(ctx, request)
	return readDirectAnswer(ctx, events, err)
}

// Returns once the provider accepted the request and stopped at its barrier.
func startDirectCall(t testing.TB, ctx context.Context, caller *directComputeCaller, request *sidecar.InferRequest, stall *computetest.ScriptedStall) <-chan directFixtureResult {
	t.Helper()
	result := make(chan directFixtureResult, 1)
	go func() { result <- callDirect(ctx, caller, request) }()
	select {
	case <-stall.Reached():
	case answer := <-result:
		t.Fatalf("inference finished before the provider checkpoint: %+v", answer)
	case <-ctx.Done():
		t.Fatalf("wait for the provider checkpoint: %v", ctx.Err())
	}
	return result
}

// Waits for a terminal result after releasing a provider barrier.
func finishDirectCall(t testing.TB, ctx context.Context, result <-chan directFixtureResult) directFixtureResult {
	t.Helper()
	select {
	case answer := <-result:
		return answer
	case <-ctx.Done():
		t.Fatalf("wait for direct inference: %v", ctx.Err())
		return directFixtureResult{}
	}
}

func requireDirectInferError(t testing.TB, err error, code sidecar.InferErrorCode, reason string) *sidecar.InferError {
	t.Helper()
	var infer *sidecar.InferError
	if !errors.As(err, &infer) || infer.Code != code || (reason != "" && infer.Reason != reason) {
		t.Fatalf("inference answered %v, want %s %s", err, code, reason)
	}
	return infer
}

func (self *directComputeWorld) confirmDirect(ctx context.Context, caller *directComputeCaller) {
	self.t.Helper()
	if err := caller.acknowledge(ctx); err != nil {
		self.t.Fatalf("record the person's disclosure confirmation: %v", err)
	}
}

func (self *directComputeWorld) heldDirect(ctx context.Context, caller *directComputeCaller, held int64) {
	self.t.Helper()
	balance, err := self.client(caller.device).Balance(ctx)
	if err != nil || balance.HeldNanoUsd != held {
		self.t.Fatalf("the device saw balance %+v, %v, want held %d", balance, err, held)
	}
}

func (self *directComputeWorld) checkDirectSettlement(ctx context.Context, caller *directComputeCaller, call *sidecar.InferDirectCall, charge int64, absorbed int64, wantCount int) {
	self.t.Helper()
	networkId := caller.device.Sidecar().Identity().NetworkId
	self.book(ctx, networkId, wantCount)
	self.heldDirect(ctx, caller, 0)
	charges, err := self.client(caller.device).Charges(ctx, "")
	if err != nil {
		self.t.Fatal(err)
	}
	matches := 0
	for _, row := range charges.Charges {
		if row.Charge.ChargeId == call.OpKey {
			matches++
			if row.Charge.SubjectRef != call.RequestId || row.Charge.AmountNanoUsd != charge || row.Charge.AbsorbedNanoUsd != absorbed {
				self.t.Fatalf("unexpected booked direct charge: %+v", row.Charge)
			}
		}
	}
	if matches != 1 {
		self.t.Fatalf("operation appeared %d times in the device's charges", matches)
	}
}

// Issues a normal retry of the same admitted operation under a fresh nonce.
func (self *directComputeWorld) retryDirectAuthorization(ctx context.Context, caller *directComputeCaller, call *sidecar.InferDirectCall, requestId sidecar.Id) (*protocol.InferAuthorizeAnswer, error) {
	answer := &protocol.InferAuthorizeAnswer{}
	err := caller.Broker.Post(ctx, "/v1/infer/authorize", &protocol.InferAuthorizeRequest{
		CatalogVersion: call.CatalogVersion, Model: call.Name, RequestId: requestId.Bytes(), BodySha256: call.BodySha256,
		MaxInputTokens: 1000, MaxOutputTokens: 500, Nonce: self.clock.Now().UnixNano(),
	}, answer, 0)
	return answer, err
}

func (self *directComputeWorld) keptDirectCall(caller *directComputeCaller, count int) *sidecar.InferDirectCall {
	self.t.Helper()
	calls, _ := caller.keeps.snapshot()
	if len(calls) != count {
		self.t.Fatalf("device kept %d authorized calls, want %d", len(calls), count)
	}
	return calls[count-1]
}

// The person's confirmation, the hold, the signed request, and the charge the
// device's own keeper brings back from the broker with the receipt.
func TestComputeDirectCallAcknowledgedHeldSignedSettled(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		settled := world.attachSettledCaller(ctx, world.addCallers(ctx, "direct-ack", 1)[0])
		caller := settled.directComputeCaller
		disclosure, err := caller.Disclosures.View(directFixtureDisclosure, "en")
		if err != nil || disclosure.Summary == "" || len(disclosure.Exposed) == 0 || len(disclosure.Private) == 0 {
			t.Fatalf("fixture disclosure's full text unavailable: %+v, %v", disclosure, err)
		}
		before := callDirect(ctx, caller, directFixtureRequest())
		missing := requireDirectInferError(t, before.err, sidecar.InferErrorDisclosureRequired, sidecar.InferDisclosureReasonUnacknowledged)
		if missing.DisclosureId != directFixtureDisclosure || missing.DisclosureVersion != 1 {
			t.Fatalf("wrong disclosure requirement: %+v", missing)
		}
		if world.authorizeCount.Load() != 0 || world.signer.sign.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("inference passed the disclosure before a confirmation")
		}
		world.heldDirect(ctx, caller, 0)
		world.confirmDirect(ctx, caller)

		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := directFixtureTurn()
		turn.Stall = stall
		world.provider.Script(turn)
		result := startDirectCall(t, ctx, caller, directFixtureRequest(), stall)
		world.heldDirect(ctx, caller, directFixtureHold)
		providerCalls := world.provider.Calls()
		if len(providerCalls) != 1 || !providerCalls[0].ZeroRetentionAsked || !providerCalls[0].Stream ||
			providerCalls[0].Hotkey != world.signer.key.Hotkey() || providerCalls[0].DeclaredModel != directFixtureModelPart {
			t.Fatalf("provider did not accept one signed zero-retention call: %+v", providerCalls)
		}
		digest, err := world.flightHash(ctx, providerCalls[0].Nonce)
		if err != nil || !bytes.Equal(digest, providerCalls[0].BodySha256) {
			t.Fatalf("the broker did not keep the uploaded body's digest while the call ran: %v", err)
		}
		// Only the receipt can settle the call while the provider answers no lookup.
		world.provider.SetLookupsFailing(true)
		stall.Release()
		answer := finishDirectCall(t, ctx, result)
		if answer.err != nil || answer.text != directFixtureAnswer || answer.usage == nil ||
			answer.usage.InputTokens != 70 || answer.usage.OutputTokens != 20 || answer.usage.ChargeNanoUsd != directFixtureCharge {
			t.Fatalf("client response did not match scripted provider usage and its price: %+v", answer)
		}
		call := world.keptDirectCall(caller, 1)
		hold, ok := world.ledger.hold(call.OpKey)
		if !ok || hold.HoldNanoUsd != directFixtureHold || hold.CostliestNanoUsd != directFixtureReserve {
			t.Fatalf("the broker priced the hold and reservation as %+v", hold)
		}
		if !bytes.Equal(digest, call.BodySha256) {
			t.Fatal("the authorization and the settlement did not agree on the body digest")
		}
		world.requireSettledCharge(settled, call, directFixtureCharge, directFixtureModelPart)
		if digest, err := world.flightHash(ctx, call.Nonce); err != nil || len(digest) != 0 {
			t.Fatalf("settlement still holds the short-lived body digest: %v", err)
		}
		world.repeatDirectSettlement(ctx, settled, call, directFixtureCharge)
		world.provider.SetLookupsFailing(false)
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-directFixtureCharge {
			t.Fatalf("the receipt did not debit the credit once: %+v, %v", balance, err)
		}
		// Compare the scripted canary counts through the provider's independent usage route.
		usage, err := world.directUsage(ctx, call)
		if err != nil || usage.State != computeservice.ComputeUsageFinished ||
			usage.InputTokens != 70 || usage.OutputTokens != 20 || world.provider.Balance(world.signer.key.Hotkey()) != 1_000_000-90 {
			t.Fatalf("provider canary usage or debit disagreed: %+v, %v", usage, err)
		}
		world.checkDirectPrivacy(directFixturePrompt, call)
	})
}

// A turn whose stream breaks after the first of its deltas, with no receipt.
func directCutTurn(lookup computetest.FakeInferenceLookup) *computetest.FakeInferenceTurn {
	turn := directFixtureTurn()
	turn.Deltas = append(turn.Deltas, "This answer is cut before the final delta.")
	turn.CutAfterDeltas = 1
	turn.Lookup = lookup
	return turn
}

// Runs the minute job on a taskworker whose clock reads at.
func (self *directComputeWorld) settleJobAt(ctx context.Context, at time.Time) {
	self.t.Helper()
	if err := self.settleJobAhead(at.Sub(self.computeLedgerWorld.clock.Now())).Run(ctx); err != nil {
		self.t.Fatalf("run the settlement job: %v", err)
	}
}

// Requires the operation's state in the ledger.
func (self *directComputeWorld) requireDirectOp(ctx context.Context, networkId sidecar.Id, opKey sidecar.Id, state computemodel.ComputeOpState) {
	self.t.Helper()
	op, err := computemodel.ComputeOpGet(self.env, ctx, networkId, opKey)
	if err != nil || op == nil || op.State != state {
		self.t.Fatalf("the operation reads %+v, %v, want state %v", op, err, state)
	}
}

// The network's one operation still open, as a call under way has it.
func (self *directComputeWorld) openDirectOp(ctx context.Context, networkId sidecar.Id) *computemodel.ComputeOp {
	self.t.Helper()
	self.ledger.stateLock.Lock()
	opKeys := []sidecar.Id{}
	for opKey, hold := range self.ledger.holds {
		if hold.NetworkId == networkId {
			opKeys = append(opKeys, opKey)
		}
	}
	self.ledger.stateLock.Unlock()
	open := []*computemodel.ComputeOp{}
	for _, opKey := range opKeys {
		op, err := computemodel.ComputeOpGet(self.env, ctx, networkId, opKey)
		if err != nil {
			self.t.Fatal(err)
		}
		if op.State == computemodel.ComputeOpStateOpen {
			open = append(open, op)
		}
	}
	if len(open) != 1 {
		self.t.Fatalf("the network has %d open operations, want one", len(open))
	}
	return open[0]
}

// Requires that the device was shown the settled call's charge and the model that served it.
func (self *directComputeWorld) requireSettledCharge(caller *directSettledCaller, call *sidecar.InferDirectCall, chargeNanoUsd uint64, servedModelId string) {
	self.t.Helper()
	charge := caller.events.charge(call.OpKey)
	if charge == nil || charge.Usage == nil || charge.Usage.ChargeNanoUsd != chargeNanoUsd || charge.ServedModelId != servedModelId {
		self.t.Fatalf("the device was shown %+v, want %d for %s", charge, chargeNanoUsd, servedModelId)
	}
	if kept := caller.events.keeper.Kept(); len(kept) != 0 {
		self.t.Fatalf("the device still keeps %d settled calls", len(kept))
	}
}

// Sends the settled call's material again, which answers the same charge.
func (self *directComputeWorld) repeatDirectSettlement(ctx context.Context, caller *directSettledCaller, call *sidecar.InferDirectCall, chargeNanoUsd int64) {
	self.t.Helper()
	answer, err := caller.route.Settle(ctx, directSettleRequest(call))
	if err != nil || answer.GetState() != protocol.InferSettleState_INFER_SETTLE_STATE_SETTLED || answer.GetChargeNanoUsd() != chargeNanoUsd {
		self.t.Fatalf("the repeated settlement answered %+v, %v, want the same %d", answer, err, chargeNanoUsd)
	}
}

// The provider's three usage lookups, through the settlement job and the
// broker's retry decision. Unknown ends the hold at no charge a minute after
// the window, in progress keeps it, and finished charges the usage once.
func TestComputeDirectLookupStates(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addCallers(ctx, "direct-lookup", 2)
		settled := world.attachSettledCaller(ctx, callers[0])
		caller, lost := settled.directComputeCaller, callers[1]
		world.confirmDirect(ctx, caller)
		world.confirmDirect(ctx, lost)
		networkId := settled.networkId()
		broker := world.settings.Broker
		nonceTime := func(nonce int64) time.Time { return time.Unix(0, nonce) }
		served := func(call *sidecar.InferDirectCall, requestId sidecar.Id) {
			t.Helper()
			_, err := world.retryDirectAuthorization(ctx, caller, call, requestId)
			requireDirectBrokerError(t, err, computeservice.ComputeRefusalInvalid, computeservice.ComputeDirectInvalidServed)
		}

		// Unknown, ended by the job.
		world.provider.Script(directCutTurn(computetest.FakeInferenceLookupUnknown))
		requireDirectInferError(t, callDirect(ctx, caller, directFixtureRequest()).err, sidecar.InferErrorEngineFailed, "")
		unknown := world.keptDirectCall(caller, 1)
		_, err := world.retryDirectAuthorization(ctx, caller, unknown, unknown.RequestId)
		requireDirectBrokerError(t, err, computeservice.ComputeRefusalHeld, computeservice.ComputeDirectHeldWindow)
		release := nonceTime(unknown.Nonce).Add(broker.DirectProviderWindow + broker.DirectUnknownGrace)
		world.settleJobAt(ctx, release.Add(-time.Nanosecond))
		world.requireDirectOp(ctx, networkId, unknown.OpKey, computemodel.ComputeOpStateOpen)
		world.heldDirect(ctx, caller, directFixtureHold)
		world.settleJobAt(ctx, release)
		world.requireDirectOp(ctx, networkId, unknown.OpKey, computemodel.ComputeOpStateVoid)
		world.heldDirect(ctx, caller, 0)
		if digest, err := world.flightHash(ctx, unknown.Nonce); err != nil || len(digest) != 0 {
			t.Fatalf("a released call still holds its body digest: %v", err)
		}

		// Unknown, ended by the request's own retry, whose fresh operation the provider never saw.
		world.provider.Script(directCutTurn(computetest.FakeInferenceLookupUnknown))
		requireDirectInferError(t, callDirect(ctx, caller, directFixtureRequest()).err, sidecar.InferErrorEngineFailed, "")
		retried := world.keptDirectCall(caller, 2)
		world.computeLedgerWorld.clock.Advance(broker.DirectProviderWindow + broker.DirectUnknownGrace)
		retry, err := world.retryDirectAuthorization(ctx, caller, retried, retried.RequestId)
		if err != nil {
			t.Fatal(err)
		}
		world.requireDirectOp(ctx, networkId, retried.OpKey, computemodel.ComputeOpStateVoid)
		fresh := world.openDirectOp(ctx, networkId)
		if freshOpKey, err := sidecar.IdFromBytes(retry.GetOpKey()); err != nil || freshOpKey != fresh.OpKey || freshOpKey == retried.OpKey {
			t.Fatalf("unknown retry did not get a fresh operation: %v", err)
		}
		world.settleJobAt(ctx, nonceTime(retry.GetHeaders().GetNonce()).Add(broker.DirectProviderWindow+broker.DirectUnknownGrace))
		world.requireDirectOp(ctx, networkId, fresh.OpKey, computemodel.ComputeOpStateVoid)
		world.heldDirect(ctx, caller, 0)
		// The device asks about both cut calls again, hears that they were released, and shows no charge.
		if err := settled.retry.AwaitTimers(ctx, 1); err != nil {
			t.Fatal(err)
		}
		settled.retry.Advance(caller.device.Settings.Infer.DirectSettleRetryInterval)
		if err := settled.events.keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatalf("the device still keeps %d released calls: %v", len(settled.events.keeper.Kept()), err)
		}
		if settled.events.charge(unknown.OpKey) != nil || settled.events.charge(retried.OpKey) != nil {
			t.Fatal("a released call showed the person a charge")
		}

		// In progress: the hold outlives the window and the hash's life, until the answer ends and its receipt settles it.
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := directFixtureTurn()
		turn.Stall = stall
		world.provider.Script(turn)
		result := startDirectCall(t, ctx, caller, directFixtureRequest(), stall)
		providerCalls := world.provider.Calls()
		runningNonce := providerCalls[len(providerCalls)-1].Nonce
		running := world.openDirectOp(ctx, networkId)
		world.settleJobAt(ctx, nonceTime(runningNonce).Add(broker.DirectProviderWindow+broker.DirectUnknownGrace))
		world.requireDirectOp(ctx, networkId, running.OpKey, computemodel.ComputeOpStateOpen)
		world.computeLedgerWorld.clock.Advance(broker.DirectProviderWindow + broker.DirectUnknownGrace)
		served(&sidecar.InferDirectCall{
			CatalogVersion: unknown.CatalogVersion, Name: unknown.Name, BodySha256: providerCalls[len(providerCalls)-1].BodySha256,
		}, running.SubjectRef)
		world.settleJobAt(ctx, nonceTime(runningNonce).Add(broker.DirectHashTtl))
		world.requireDirectOp(ctx, networkId, running.OpKey, computemodel.ComputeOpStateOpen)
		world.heldDirect(ctx, caller, directFixtureHold)
		stall.Release()
		if answer := finishDirectCall(t, ctx, result); answer.err != nil || answer.usage == nil || answer.usage.ChargeNanoUsd != directFixtureCharge {
			t.Fatalf("the answer that was in progress ended as %+v", answer)
		}
		call := world.keptDirectCall(caller, 3)
		if call.OpKey != running.OpKey {
			t.Fatal("the device kept another operation than the one in progress")
		}
		world.requireSettledCharge(settled, call, directFixtureCharge, directFixtureModelPart)
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)

		// Finished: a device that never returns its receipt, settled from the provider's usage.
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, lost, directFixtureRequest()); answer.err != nil {
			t.Fatal(answer.err)
		}
		finished := world.keptDirectCall(lost, 1)
		usage, err := world.directUsage(ctx, finished)
		if err != nil || usage.State != computeservice.ComputeUsageFinished {
			t.Fatalf("lookup of the finished call: %+v, %v", usage, err)
		}
		window := nonceTime(finished.Nonce).Add(broker.DirectProviderWindow)
		world.settleJobAt(ctx, window.Add(-time.Nanosecond))
		world.requireDirectOp(ctx, networkId, finished.OpKey, computemodel.ComputeOpStateOpen)
		world.computeLedgerWorld.clock.Advance(broker.DirectProviderWindow + broker.DirectUnknownGrace)
		served(finished, finished.RequestId)
		world.heldDirect(ctx, lost, directFixtureHold)
		for range 2 {
			world.settleJobAt(ctx, window.Add(broker.DirectUnknownGrace))
		}
		op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, finished.OpKey)
		if err != nil || op.State != computemodel.ComputeOpStateSettled || op.Outcome == nil ||
			op.Outcome.Units.InputTokens != 70 || op.Outcome.Units.OutputTokens != 20 {
			t.Fatalf("a finished usage lookup did not settle its counts: %+v, %v", op, err)
		}
		world.checkDirectSettlement(ctx, lost, finished, directFixtureCharge, 0, 1)
		balance, err := world.client(lost.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-2*directFixtureCharge {
			t.Fatalf("two charged and three released operations left %+v, %v", balance, err)
		}
	})
}

// While the provider's lookups fail, its calls stay held and nothing new is
// signed to it for anyone. A call whose lookup answers again is charged once,
// and one no lookup ever answers is released at no charge within its 24 hours.
func TestComputeDirectPendingWhileTheLookupFails(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addCallers(ctx, "direct-pending", 2)
		settled := world.attachSettledCaller(ctx, callers[0])
		caller, lost := settled.directComputeCaller, callers[1]
		world.confirmDirect(ctx, caller)
		world.confirmDirect(ctx, lost)
		bystander := world.addSettledCallers(ctx, "direct-pending-bystander", 1)[0]
		networkId := settled.networkId()
		broker := world.settings.Broker

		// One call was cut and its lookup never answers. The other ended, and its device never returned the receipt.
		world.provider.Script(directCutTurn(computetest.FakeInferenceLookupFailing))
		requireDirectInferError(t, callDirect(ctx, caller, directFixtureRequest()).err, sidecar.InferErrorEngineFailed, "")
		unanswered := world.keptDirectCall(caller, 1)
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, lost, directFixtureRequest()); answer.err != nil {
			t.Fatal(answer.err)
		}
		recovered := world.keptDirectCall(lost, 1)
		world.awaitProviderEnd(ctx, recovered.Nonce)

		world.provider.SetLookupsFailing(true)
		pendingAt := time.Unix(0, recovered.Nonce).Add(broker.DirectProviderWindow + broker.DirectUnknownGrace)
		world.settleJobAt(ctx, pendingAt)
		world.requireDirectOp(ctx, networkId, unanswered.OpKey, computemodel.ComputeOpStateOpen)
		world.requireDirectOp(ctx, networkId, recovered.OpKey, computemodel.ComputeOpStateOpen)
		world.heldDirect(ctx, caller, 2*directFixtureHold)

		signed, accepted := world.signer.sign.Load(), len(world.provider.Calls())
		for _, refused := range []*directComputeCaller{caller, bystander.directComputeCaller} {
			_, err := world.retryDirectAuthorization(ctx, refused, unanswered, sidecar.NewId())
			requireDirectBrokerError(t, err, computeservice.ComputeRefusalCapacity, computeservice.ComputeDirectCapacityLookup)
			requireDirectInferError(t, callDirect(ctx, refused, directFixtureRequest()).err, sidecar.InferErrorCapacity, "")
		}
		if world.signer.sign.Load() != signed || len(world.provider.Calls()) != accepted {
			t.Fatal("a call was signed or sent to a provider whose lookups fail")
		}
		world.heldDirect(ctx, bystander.directComputeCaller, 0)

		world.provider.SetLookupsFailing(false)
		for range 2 {
			world.settleJobAt(ctx, pendingAt)
		}
		world.requireDirectOp(ctx, networkId, unanswered.OpKey, computemodel.ComputeOpStateOpen)
		world.checkPendingSettlement(ctx, lost, recovered, directFixtureHold)

		// The bound is the world's clock, which the broker, the ledger and the job read.
		world.redis.followsClock.Store(true)
		expiry := time.Unix(0, unanswered.Nonce).Add(broker.DirectPendingMaxAge - broker.DirectSettleRetryAfter)
		world.computeLedgerWorld.clock.AdvanceTo(expiry.Add(-time.Nanosecond))
		world.settleJobAt(ctx, world.computeLedgerWorld.clock.Now())
		world.requireDirectOp(ctx, networkId, unanswered.OpKey, computemodel.ComputeOpStateOpen)
		world.heldDirect(ctx, caller, directFixtureHold)
		world.computeLedgerWorld.clock.AdvanceTo(expiry)
		world.settleJobAt(ctx, expiry)
		world.requireDirectOp(ctx, networkId, unanswered.OpKey, computemodel.ComputeOpStateVoid)
		world.heldDirect(ctx, caller, 0)
		if err := settled.retry.AwaitTimers(ctx, 1); err != nil {
			t.Fatal(err)
		}
		settled.retry.Advance(caller.device.Settings.Infer.DirectSettleRetryInterval)
		if err := settled.events.keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatalf("the device still keeps the released call: %v", err)
		}
		if settled.events.charge(unanswered.OpKey) != nil {
			t.Fatal("the released call showed the person a charge")
		}
		world.book(ctx, networkId, 0)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-directFixtureCharge {
			t.Fatalf("the expired operation was charged: %+v, %v", balance, err)
		}
	})
}

// Requires one booked charge for call while the network keeps held.
func (self *directComputeWorld) checkPendingSettlement(ctx context.Context, caller *directComputeCaller, call *sidecar.InferDirectCall, held int64) {
	self.t.Helper()
	self.book(ctx, caller.device.Sidecar().Identity().NetworkId, 1)
	charge := self.chargesByOperation(ctx, caller.device)[call.OpKey]
	if charge == nil || charge.SubjectRef != call.RequestId || charge.AmountNanoUsd != directFixtureCharge {
		self.t.Fatalf("the pending call was charged as %+v", charge)
	}
	self.heldDirect(ctx, caller, held)
}

func requireDirectBrokerError(t testing.TB, err error, code computeservice.ComputeRefusalCode, reason string) {
	t.Helper()
	var refusal *sidecar.ComputeServiceError
	if !errors.As(err, &refusal) || refusal.Code != string(code) || refusal.Reason != reason {
		t.Fatalf("broker answered %v, want %s %s", err, code, reason)
	}
}

// The broker charges a mismatched model's whole price and flags it once. Only
// an overrun can pause a provider. Two substitutions within their reservations
// leave it usable.
func TestComputeDirectMismatchFlagged(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		settled := world.addSettledCallers(ctx, "direct-mismatch", 1)[0]
		caller := settled.directComputeCaller
		for sequence := 1; sequence <= 2; sequence++ {
			turn := directFixtureTurn()
			turn.ServedModel = directFixtureOther
			world.provider.Script(turn)
			requireDirectInferError(t, callDirect(ctx, caller, directFixtureRequest()).err, sidecar.InferErrorModelRefused, sidecar.InferRefusedRuleReceipt)
			call := world.keptDirectCall(caller, sequence)
			_, reports := caller.keeps.snapshot()
			if len(reports) != sequence || reports[sequence-1].RequestId != call.RequestId || reports[sequence-1].ServedModelId != directFixtureOther {
				t.Fatalf("device recorded the wrong receipt mismatch: %+v", reports)
			}
			world.requireSettledCharge(settled, call, directFixtureCharge*2, directFixtureOther)
			world.repeatDirectSettlement(ctx, settled, call, directFixtureCharge*2)
			world.checkDirectSettlement(ctx, caller, call, directFixtureCharge*2, 0, 1)
			if got := world.ledger.mismatchCount(settled.networkId()); got != sequence {
				t.Fatalf("network has %d unique mismatches, want %d", got, sequence)
			}
		}
		world.provider.Script(directFixtureTurn())
		if result := callDirect(ctx, caller, directFixtureRequest()); result.err != nil {
			t.Fatal(result.err)
		}
		if calls := world.provider.Calls(); len(calls) != 3 {
			t.Fatalf("only %d calls reached the provider", len(calls))
		}
		world.requireSettledCharge(settled, world.keptDirectCall(caller, 3), directFixtureCharge, directFixtureModelPart)
		if got := world.ledger.mismatchCount(settled.networkId()); got != 2 {
			t.Fatalf("the declared model's call left %d mismatches, want 2", got)
		}
		if status, catalog := world.catalog(ctx, caller.device, worldBlockComputeLedger); status != http.StatusOK || catalog.GetVersion() != 1 {
			t.Fatalf("the mismatch gate affected catalog: %d", status)
		}
		world.heldDirect(ctx, caller, 0)
	})
}

// A call that starts before midnight and ends after it keeps the original
// operation's start day in the ledger and the device's charge view.
func TestComputeDirectSettlementAfterUtcDayRollover(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		settled := world.addSettledCallers(ctx, "direct-utc-day", 1)[0]
		caller := settled.directComputeCaller
		world.redis.followsClock.Store(true)
		clock := world.computeLedgerWorld.clock
		// The broker's clock also runs by the real seconds a call takes, so the call starts well before midnight.
		const beforeMidnight = 10 * time.Minute
		nextDay := clock.Now().UTC().Add(beforeMidnight).Truncate(24*time.Hour).AddDate(0, 0, 1)
		clock.AdvanceTo(nextDay.Add(-beforeMidnight))

		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := directFixtureTurn()
		turn.Stall = stall
		world.provider.Script(turn)
		result := startDirectCall(t, ctx, caller, directFixtureRequest(), stall)
		open := world.openDirectOp(ctx, settled.networkId())
		if !open.StartTime.Before(nextDay) {
			t.Fatalf("the call started at %s, not before %s", open.StartTime, nextDay)
		}
		clock.AdvanceTo(nextDay)
		stall.Release()
		if answer := finishDirectCall(t, ctx, result); answer.err != nil {
			t.Fatal(answer.err)
		}
		call := world.keptDirectCall(caller, 1)
		world.requireSettledCharge(settled, call, directFixtureCharge, directFixtureModelPart)
		op, err := computemodel.ComputeOpGet(world.env, ctx, settled.networkId(), call.OpKey)
		if err != nil || op.OpKey != open.OpKey || op.State != computemodel.ComputeOpStateSettled || op.Outcome == nil ||
			!op.StartTime.Equal(open.StartTime) || op.Outcome.SettleTime.Before(nextDay) {
			t.Fatalf("the delayed receipt did not settle on the next UTC day: %+v, %v", op, err)
		}
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
		charge := world.chargesByOperation(ctx, caller.device)[call.OpKey]
		if charge == nil || !charge.StartTime.Equal(open.StartTime) || !charge.SettleTime.Equal(op.Outcome.SettleTime) {
			t.Fatalf("booked charge did not keep the operation's original day: %+v", charge)
		}
	})
}
