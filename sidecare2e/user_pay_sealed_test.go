//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-3 and PAY-4 on a model inside verified hardware: the broker tells the device which of the balance and the
// budgets refused the call, no provider is reached, and the top-up or the raise serves the next one.

package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPaySealedPrompt = "Private canary wren: which crate comes first?"
	userPaySealedAnswer = "Private canary finch: the cedar crate."
	// 100 input tokens at $1 a million and 20 output tokens at $2.
	userPaySealedCharge = 100*1_000 + 20*2_000
)

// Has the TEE model give its answer to the next count calls.
func scriptUserPaySealed(world *teeComputeWorld, count int) {
	world.t.Helper()
	for range count {
		if err := world.chutes.Script(&computetest.FakeTeeTurn{
			Text: userPaySealedAnswer, Usage: &computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 20},
		}); err != nil {
			world.t.Fatal(err)
		}
	}
}

// Checks how many calls the provider's instances answered, and that none went anywhere else.
func requireUserPaySealedCalls(world *teeComputeWorld, want int) {
	world.t.Helper()
	if calls := len(world.chutes.Calls()); calls != want || len(world.second.Calls()) != 0 || len(world.provider.Calls()) != 0 ||
		len(world.chutes.PlainRequests()) != 0 || world.authorizeCount.Load() != 0 {
		world.t.Fatalf("the provider's instances answered %d calls, want %d, and %d went to the direct provider", calls, want, len(world.provider.Calls()))
	}
}

// Dana's credits run out between two sealed calls. The next ones, an app's and Codex's, are refused for the balance
// before the provider, and the top-up serves the one after.
func TestE2eUserPay3Sealed(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newCaseClose(t, "PAY-3", nil)
	settings := defaultTeeComputeWorldSettings()
	settings.FundingNanoUsd = computeLedgerCredit
	runTeeComputeCase(t, settings, func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		callers := world.addTeeCallers(ctx, "pay3-sealed", 2)
		laptop := callers[0]
		networkId := laptop.device.Sidecar().Identity().NetworkId
		record, _ := world.bindRecords(callers)
		consumers := newComputeTeeConsumers(t, ctx, world.ledgerWorld, laptop.device, record, laptop.Router, teeWorldModel)
		defer consumers.close()
		scriptUserPaySealed(world, 2)
		if got := callDirect(ctx, laptop, teeWorldRequest(userPaySealedPrompt)); got.err != nil || got.text != userPaySealedAnswer {
			t.Fatalf("the paid sealed call answered %s", got)
		}
		world.book(ctx, networkId, 1)
		world.settleInference(ctx, laptop.device, computeLedgerCredit-userPaySealedCharge)
		world.book(ctx, networkId, 1)
		if balance, err := world.client(laptop.device).Balance(ctx); err != nil || balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 {
			t.Fatalf("the spent balance reads %+v, %v", balance, err)
		}
		run.at(0, func() {
			world.restartBroker(ctx)
			world.awaitCaller(ctx, laptop.device)
		})

		refused := requireDirectInferError(t, callDirect(ctx, laptop, teeWorldRequest(userPaySealedPrompt)).err,
			sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBalance)
		if refused.Budget != "" || !strings.Contains(refused.Message, "balance") {
			t.Fatalf("the refusal does not name the balance: %+v", refused)
		}
		reply := consumers.respond(ctx, userPaySealedPrompt, "pay3-sealed")
		if reply.err != nil || reply.status != http.StatusTooManyRequests || !bytes.Contains(reply.body, []byte("Your compute balance ran out.")) {
			t.Fatalf("Codex read %d %s: %v", reply.status, reply.body, reply.err)
		}
		requireUserPaySealedCalls(world, 1)
		world.heldDirect(ctx, laptop, 0)

		credited, err := computeledger.ComputeCreditLot(world.env, ctx, world.ledgerWorld.settings, &computeledger.ComputeCreditRequest{
			NetworkId: networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketGooglePlay,
			MarketRef: "pay3-sealed-top-up-" + networkId.String(), AmountNanoUsd: 5 * computeLedgerCredit,
		})
		if err != nil || !credited.Credited || !credited.Projected {
			t.Fatalf("top up: %+v, %v", credited, err)
		}
		if got := callDirect(ctx, laptop, teeWorldRequest(userPaySealedPrompt)); got.err != nil || got.text != userPaySealedAnswer {
			t.Fatalf("the sealed call after the top-up answered %s", got)
		}
		world.book(ctx, networkId, 1)
		requireUserPaySealedCalls(world, 2)
		if balance, err := world.client(laptop.device).Balance(ctx); err != nil || balance.BalanceNanoUsd != 5*computeLedgerCredit-userPaySealedCharge || balance.HeldNanoUsd != 0 {
			t.Fatalf("the balance after the top-up reads %+v, %v", balance, err)
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, userPaySealedPrompt, userPaySealedAnswer)
		closing.plantPayWords(userPaySealedPrompt, userPaySealedAnswer)
		closing.finishPayWallet(ctx, t, laptop.network, 6*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: computeLedgerCredit + userPaySealedCharge,
		})
	})
	run.qualify(t, nil, false)
}

// Dana's agent has spent its day on sealed calls. The next one names the agent's day, another agent's goes on, and
// Dana's yes on the phone serves the first agent again.
func TestE2eUserPay4Sealed(t *testing.T) {
	// the approved raise goes to the broker by the device's own client
	closing := newPayBudgetClose(t, "PAY-4")
	runUserPayLedger(t, "PAY-4", 1, nil, func(ctx context.Context, run *userPayRun, ledger *computeLedgerWorld) {
		t := ledger.t
		world := newTeeComputeWorld(t, ctx, ledger, defaultTeeComputeWorldSettings())
		defer func() {
			if t.Failed() {
				world.logCalls()
			}
		}()
		callers := world.addTeeCallers(ctx, "pay4-sealed", 2)
		laptop := callers[0]
		devices := &userPay4Devices{directComputeWorld: world.directComputeWorld, laptop: laptop, phone: callers[1],
			networkId: laptop.device.Sidecar().Identity().NetworkId}
		devices.approval = userPayBudgetApprovals(ctx, world.ledgerWorld, laptop.device, callers[1].device)
		runs, err := laptop.device.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		request := func(agentId sidecar.Id) *sidecar.InferRequest {
			runId := sidecar.NewId()
			if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "pay-sealed"}); err != nil {
				t.Fatal(err)
			}
			request := teeWorldRequest(userPaySealedPrompt)
			request.RunId, request.AgentId = &runId, &agentId
			return request
		}
		scriptUserPaySealed(world, 2)
		agentId := sidecar.NewId()
		devices.spend(ctx, agentId, 5*computeLedgerCredit-userPaySealedCharge)
		run.at(0, func() {
			world.restartBroker(ctx)
			world.awaitCaller(ctx, laptop.device)
		})

		refused := requireDirectInferError(t, callDirect(ctx, laptop, request(agentId)).err,
			sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
		if refused.Budget != computemodel.ComputeBudgetAgent || refused.Period != userPay4Day.String() {
			t.Fatalf("the refusal names the %s budget for the %s, want the agent's day", refused.Budget, refused.Period)
		}
		requireUserPaySealedCalls(world, 0)
		if got := callDirect(ctx, laptop, request(sidecar.NewId())); got.err != nil || got.text != userPaySealedAnswer {
			t.Fatalf("another agent's sealed call answered %s", got)
		}

		approvalId := devices.approval.file(ctx, &sidecar.ComputeBudgetRaiseArgs{
			AgentId: &agentId, Period: "day", CurrentNanoUsd: 5 * computeLedgerCredit, AmountNanoUsd: 10 * computeLedgerCredit,
			Summary: "Finish the crates",
		}, 0)
		stored := devices.answerOnPhone(ctx, approvalId, agentId, "Finish the crates", sdk.SidecarDecisionApprove)
		requireUserPay4Raise(t, stored, agentId)
		if outcome, err := devices.approval.run(ctx, stored); err != nil || outcome.State != sidecar.ApprovalOutcomeDone || outcome.Err != nil {
			t.Fatalf("the approved raise: %+v, %v", outcome, err)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		if got := callDirect(ctx, laptop, request(agentId)); got.err != nil || got.text != userPaySealedAnswer {
			t.Fatalf("the agent's sealed call after the raise answered %s", got)
		}
		requireUserPaySealedCalls(world, 2)
		world.heldDirect(ctx, laptop, 0)
		checkUserPayPrivacy(t, world.World, world.serviceLog, userPaySealedPrompt, userPaySealedAnswer)
		// the worker books the agent's earlier spend and its two sealed calls
		devices.computeLedgerWorld.book(ctx, devices.networkId, 3)
		closing.plantPayWords(userPaySealedPrompt, userPaySealedAnswer, "Finish the crates")
		closing.finishPayWallet(ctx, t, laptop.network, defaultTeeComputeWorldSettings().FundingNanoUsd, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: 5*computeLedgerCredit + userPaySealedCharge,
		})
	})
}
