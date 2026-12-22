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
	computeledger "github.com/urnetwork/sidecar/controller"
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

// Witnesses the ordered disclosure, hold, signed request and receipt handoff.
func TestComputeDirectCallAcknowledgedHeldSignedSettled(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-ack", 1)[0]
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
		stall.Release()
		answer := finishDirectCall(t, ctx, result)
		if answer.err != nil || answer.text != directFixtureAnswer || answer.usage == nil ||
			answer.usage.InputTokens != 70 || answer.usage.OutputTokens != 20 {
			t.Fatalf("client response did not match scripted provider usage: %+v", answer)
		}
		call := world.keptDirectCall(caller, 1)
		hold, ok := world.ledger.hold(call.OpKey)
		if !ok || hold.HoldNanoUsd != directFixtureHold || hold.CostliestNanoUsd != directFixtureReserve {
			t.Fatalf("the broker priced the hold and reservation as %+v", hold)
		}
		digest, err := world.flightHash(ctx, call.Nonce)
		if err != nil || !bytes.Equal(digest, providerCalls[0].BodySha256) || !bytes.Equal(digest, call.BodySha256) {
			t.Fatalf("the authorization, upload and settlement did not agree on the body digest: %v", err)
		}
		first := world.settleReceipt(ctx, call)
		repeat := world.settleReceipt(ctx, call)
		if first.State != computeledger.ComputeSettleSettled || repeat.State != computeledger.ComputeSettleRepeat ||
			first.Outcome.Units.InputTokens != 70 || first.Outcome.Units.OutputTokens != 20 {
			t.Fatalf("receipt delivery and replay returned %+v and %+v", first, repeat)
		}
		if digest, err := world.flightHash(ctx, call.Nonce); err != nil || len(digest) != 0 {
			t.Fatalf("settlement still holds the short-lived body digest: %v", err)
		}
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

// Exercises the adapter's three real lookup replies and the broker's retry
// decision under each. The test settlement handoff consumes the finished one.
func TestComputeDirectLookupStates(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-lookup", 1)[0]
		world.confirmDirect(ctx, caller)
		for index, state := range []struct {
			lookup computetest.FakeInferenceLookup
			want   computeservice.ComputeUsageState
		}{
			{lookup: computetest.FakeInferenceLookupUnknown, want: computeservice.ComputeUsageUnknown},
			{lookup: computetest.FakeInferenceLookupInProgress, want: computeservice.ComputeUsageInProgress},
			{lookup: computetest.FakeInferenceLookupFinished, want: computeservice.ComputeUsageFinished},
		} {
			turn := directFixtureTurn()
			turn.Lookup = state.lookup
			if state.lookup == computetest.FakeInferenceLookupUnknown {
				turn.Deltas = append(turn.Deltas, "This answer is cut before the final delta.")
				turn.CutAfterDeltas = 1
			}
			world.provider.Script(turn)
			answer := callDirect(ctx, caller, directFixtureRequest())
			if state.lookup == computetest.FakeInferenceLookupUnknown {
				requireDirectInferError(t, answer.err, sidecar.InferErrorEngineFailed, "")
			} else if answer.err != nil {
				t.Fatal(answer.err)
			}
			call := world.keptDirectCall(caller, index+1)
			usage, err := world.directUsage(ctx, call)
			if err != nil || usage.State != state.want {
				t.Fatalf("lookup for %s: %+v, %v", state.lookup, usage, err)
			}
			_, err = world.retryDirectAuthorization(ctx, caller, call, call.RequestId)
			requireDirectBrokerError(t, err, computeservice.ComputeRefusalHeld, computeservice.ComputeDirectHeldWindow)
			world.clock.Advance(world.settings.Broker.DirectProviderWindow + time.Minute)

			retry, err := world.retryDirectAuthorization(ctx, caller, call, call.RequestId)
			networkId := caller.device.Sidecar().Identity().NetworkId
			switch state.lookup {
			case computetest.FakeInferenceLookupUnknown:
				if err != nil {
					t.Fatal(err)
				}
				op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, call.OpKey)
				if err != nil || op.State != computemodel.ComputeOpStateVoid {
					t.Fatalf("unknown lookup did not release the original operation: %+v, %v", op, err)
				}
				newOpKey, err := sidecar.IdFromBytes(retry.GetOpKey())
				if err != nil || newOpKey == call.OpKey {
					t.Fatalf("unknown retry did not get a fresh operation: %v", err)
				}
				if _, err := world.ledger.Release(ctx, networkId, newOpKey); err != nil {
					t.Fatal(err)
				}
			case computetest.FakeInferenceLookupInProgress:
				requireDirectBrokerError(t, err, computeservice.ComputeRefusalInvalid, computeservice.ComputeDirectInvalidServed)
				world.heldDirect(ctx, caller, directFixtureHold)
				if _, err := world.ledger.Release(ctx, networkId, call.OpKey); err != nil {
					t.Fatal(err)
				}
			case computetest.FakeInferenceLookupFinished:
				requireDirectBrokerError(t, err, computeservice.ComputeRefusalInvalid, computeservice.ComputeDirectInvalidServed)
				world.heldDirect(ctx, caller, directFixtureHold)
				if settled := world.settleDirectUsage(ctx, call, usage); settled.State != computeledger.ComputeSettleSettled {
					t.Fatalf("a finished usage lookup did not settle: %+v", settled)
				}
				world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
			}
			world.heldDirect(ctx, caller, 0)
		}
	})
}

// The provider-wide lookup gate blocks new signatures while a charge remains
// unresolved. The pending fixture releases it exactly at its expiry.
func TestComputeDirectPendingWhileTheLookupFails(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-pending", 1)[0]
		world.confirmDirect(ctx, caller)
		turn := directFixtureTurn()
		turn.Deltas = append(turn.Deltas, "This answer is cut before the final delta.")
		turn.CutAfterDeltas = 1
		world.provider.Script(turn)
		requireDirectInferError(t, callDirect(ctx, caller, directFixtureRequest()).err, sidecar.InferErrorEngineFailed, "")
		call := world.keptDirectCall(caller, 1)
		world.provider.SetLookupsFailing(true)
		world.clock.Advance(world.settings.Broker.DirectProviderWindow)
		_, err := world.retryDirectAuthorization(ctx, caller, call, call.RequestId)
		requireDirectBrokerError(t, err, computeservice.ComputeRefusalCapacity, computeservice.ComputeDirectCapacityLookup)
		signed := world.signer.sign.Load()
		_, err = world.retryDirectAuthorization(ctx, caller, call, sidecar.NewId())
		requireDirectBrokerError(t, err, computeservice.ComputeRefusalCapacity, computeservice.ComputeDirectCapacityLookup)
		if world.signer.sign.Load() != signed || len(world.provider.Calls()) != 1 {
			t.Fatal("the refused new call was sent to the provider")
		}
		expiry := time.Unix(0, call.Nonce).Add(24 * time.Hour)
		if err := world.retireUnanswered(ctx, call, expiry.Add(-time.Nanosecond)); err != nil {
			t.Fatal(err)
		}
		world.heldDirect(ctx, caller, directFixtureHold)
		if err := world.retireUnanswered(ctx, call, expiry); err != nil {
			t.Fatal(err)
		}
		world.heldDirect(ctx, caller, 0)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding {
			t.Fatalf("expired operation was charged: %+v, %v", balance, err)
		}
	})
}

func requireDirectBrokerError(t testing.TB, err error, code computeservice.ComputeRefusalCode, reason string) {
	t.Helper()
	var refusal *sidecar.ComputeServiceError
	if !errors.As(err, &refusal) || refusal.Code != string(code) || refusal.Reason != reason {
		t.Fatalf("broker answered %v, want %s %s", err, code, reason)
	}
}

// A mismatched model is paid and reported once. Only an overrun can
// pause a provider. Two substitutions within their reservations leave it usable.
func TestComputeDirectMismatchFlagged(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-mismatch", 1)[0]
		world.confirmDirect(ctx, caller)
		networkId := caller.device.Sidecar().Identity().NetworkId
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
			world.settleReceipt(ctx, call)
			world.settleReceipt(ctx, call)
			world.checkDirectSettlement(ctx, caller, call, directFixtureCharge*2, 0, 1)
			if got := world.ledger.mismatchCount(networkId); got != sequence {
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
		world.settleReceipt(ctx, world.keptDirectCall(caller, 3))
		if status, catalog := world.catalog(ctx, caller.device, worldBlockComputeLedger); status != http.StatusOK || catalog.GetVersion() != 1 {
			t.Fatalf("the mismatch gate affected catalog: %d", status)
		}
		world.heldDirect(ctx, caller, 0)
	})
}

// A receipt arriving after midnight retains the original operation's start
// day in the ledger and the device's charge view.
func TestComputeDirectSettlementAfterUtcDayRollover(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-utc-day", 1)[0]
		world.confirmDirect(ctx, caller)
		world.provider.Script(directFixtureTurn())
		if reply := callDirect(ctx, caller, directFixtureRequest()); reply.err != nil {
			t.Fatal(reply.err)
		}
		call := world.keptDirectCall(caller, 1)
		networkId := caller.device.Sidecar().Identity().NetworkId
		open, err := computemodel.ComputeOpGet(world.env, ctx, networkId, call.OpKey)
		if err != nil || open.State != computemodel.ComputeOpStateOpen {
			t.Fatalf("the provider returned before a ledger operation was committed: %+v, %v", open, err)
		}
		startDay := open.StartTime.UTC().Truncate(24 * time.Hour)
		nextDay := startDay.AddDate(0, 0, 1)
		world.computeLedgerWorld.clock.AdvanceTo(nextDay)
		settled := world.settleReceipt(ctx, call)
		if settled.State != computeledger.ComputeSettleSettled || !settled.Outcome.SettleTime.Equal(nextDay) {
			t.Fatalf("the delayed receipt did not settle on the next UTC day: %+v", settled)
		}
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
		charges, err := world.client(caller.device).Charges(ctx, "")
		if err != nil || len(charges.Charges) != 1 ||
			!charges.Charges[0].Charge.StartTime.Equal(open.StartTime) ||
			!charges.Charges[0].Charge.SettleTime.Equal(nextDay) {
			t.Fatalf("booked charge did not keep the operation's original day: %+v, %v", charges, err)
		}
	})
}
