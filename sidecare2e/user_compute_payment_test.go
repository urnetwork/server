//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// PAY-4 joins the real budget approval to the same enrolled agent's paid
// direct retry. The private provider and cap fixture keep each boundary close
// enough to reach in one call. The durable ledger applies all three lines.
func TestE2eUserPay4(t *testing.T) {
	stock := readUserPay4Stock(t)
	if stock != nil {
		requireUserSdkFixture(t)
	}
	// The native broker client needs the private TLS trust and loopback resolver
	// used by TestComputeBudgetRaiseStoredOnce. Isolate their process globals.
	if os.Getenv(computeBudgetChildEnv) != strconv.Itoa(os.Getppid()) {
		timeout := defaultE2eHostsSettings().CaseTimeout
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"-test.run=^" + t.Name() + "$", "-test.timeout=" + timeout.String()}
		if stock != nil {
			args = append(args, "-test.v")
		}
		command := exec.CommandContext(ctx, executable, args...)
		command.Env = append(os.Environ(), computeBudgetChildEnv+"="+strconv.Itoa(os.Getpid()),
			"BY_LOG_LOGTOSTDERR=false", "BY_LOG_STDERRTHRESHOLD=FATAL")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated PAY-4 test: %v\n%s", err, output)
		}
		stock.report(t, output)
		return
	}
	tlsConfig := computeBudgetTLS(t)

	e2eTestEnv().Run(t, func(t testing.TB) {
		listener, port := listenForComputeBudget(t)
		defer listener.Close()
		ledger := newComputeLedgerWorldOnDomain(t, net.JoinHostPort(computeBudgetDomain, port))
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world := newDirectComputeWorld(t, ctx, ledger)
		route := &computeBudgetRoute{
			authority: net.JoinHostPort(computeBudgetHost, port),
			upstream:  &worldLb{block: ledger.Block(worldBlockComputeLedger)},
		}
		brokerTls := startComputeBudgetTLS(listener, tlsConfig, route)
		defer brokerTls.Close()

		callers := world.addCallers(ctx, "dana-budget", 2)
		laptop, phone := callers[0], callers[1]
		world.confirmDirect(ctx, laptop)
		identity := laptop.device.Sidecar().Identity()
		if identity.SidecarId == phone.device.Sidecar().Identity().SidecarId || laptop.device.MemberId != phone.device.MemberId {
			t.Fatal("the budget case requires Dana's two distinct enrolled devices")
		}
		const day = computemodel.ComputeBudgetPeriodDay
		const raisedCap = 10_000_000
		agentId, runId := sidecar.NewId(), sidecar.NewId()
		runs, err := laptop.device.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "pay-budget"}); err != nil {
			t.Fatal(err)
		}
		agentLine := &computemodel.ComputeBudgetLine{SubjectId: agentId, Budget: computemodel.ComputeBudgetAgent, Period: day, CapNanoUsd: directFixtureReserve}
		deviceLine := &computemodel.ComputeBudgetLine{SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetCeiling, Period: day, CapNanoUsd: 2 * directFixtureReserve}
		memberLine := &computemodel.ComputeBudgetLine{SubjectId: laptop.device.MemberId, Budget: "member", Period: day, CapNanoUsd: 2 * directFixtureReserve}
		lines := []*computemodel.ComputeBudgetLine{agentLine, deviceLine, memberLine}
		world.ledger.stateLock.Lock()
		world.ledger.budgetLines[identity.NetworkId] = lines
		world.ledger.stateLock.Unlock()

		request := directFixtureRequest()
		request.Model = "engy-" + directFixtureOther + "-off"
		request.RunId = &runId
		request.AgentId = &agentId
		callAndSettle := func(index int) {
			t.Helper()
			stall := computetest.NewScriptedStall(1)
			defer stall.Release()
			turn := directFixtureTurn()
			turn.Stall = stall
			turn.ReceiptChargeMicro = 3_250
			world.provider.Script(turn)
			active := startDirectCall(t, ctx, laptop, request, stall)
			world.heldDirect(ctx, laptop, directFixtureReserve)
			competing := callDirect(ctx, laptop, request)
			requireDirectInferError(t, competing.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
			if got := len(world.provider.Calls()); got != index {
				t.Fatalf("the fixture provider saw %d calls under the reservation, want %d", got, index)
			}
			stall.Release()
			if got := finishDirectCall(t, ctx, active); got.err != nil || got.text != directFixtureAnswer {
				t.Fatalf("the admitted inference did not finish: %+v", got)
			}
			kept := world.keptDirectCall(laptop, index)
			if got := world.settleReceipt(ctx, kept); got.State != computeledger.ComputeSettleSettled || !got.Projected {
				t.Fatalf("the capped receipt did not settle: %+v", got)
			}
			world.checkDirectSettlement(ctx, laptop, kept, directFixtureReserve, 250_000, 1)
		}

		callAndSettle(1)
		requireDirectInferError(t, callDirect(ctx, laptop, request).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
		requireUserPayBudgetLine(ctx, world, laptop.device, &agentId, lines, agentLine)
		stock.note(t, userPay4AgentCap)
		approval := userPayBudgetApprovals(ctx, ledger, laptop.device, phone.device)
		stored, approvalId := approval.approve(ctx, &sidecar.ComputeBudgetRaiseArgs{
			AgentId: &agentId, RunId: &runId, RunAgentId: &agentId, Period: "day",
			CurrentNanoUsd: directFixtureReserve, AmountNanoUsd: raisedCap, Summary: "Continue the current run with a higher daily budget",
		}, 0)
		if len(route.presentations()) != 0 {
			t.Fatal("the agent's raise request already reached the broker before an approved spend")
		}
		requireDirectInferError(t, callDirect(ctx, laptop, request).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
		stock.note(t, userPay4PhoneApproval)
		stock.recover(ctx, t, ledger, approval, approvalId, userPay4PhoneApproval, userPay4LedgerPoint{charges: 1})
		spend := func() *sidecar.SidecarOutcome {
			t.Helper()
			action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, &agentId)
			if err != nil {
				t.Fatal(err)
			}
			action.Effect = sidecar.NewComputeBudgetRaiseEffect(laptop.device.Sidecar(), stored.Bytes)
			if err := laptop.device.Sidecar().Authorize(ctx, action, nil); err != nil || action.Outcome == nil {
				t.Fatalf("spending Dana's approval: %v", err)
			}
			return action.Outcome
		}
		first := spend()
		var lost *sidecar.ComputeServiceError
		if first.State != sidecar.ApprovalOutcomeUncertain || !errors.As(first.Err, &lost) || lost.Status != http.StatusBadGateway {
			t.Fatalf("the reply-loss outcome did not leave the approved raise retryable: %+v", first)
		}
		requireComputeBudgetRaiseCount(ctx, t, ledger.env, identity.NetworkId, 1)
		retried := spend()
		if retried.State != sidecar.ApprovalOutcomeDone || retried.Err != nil {
			t.Fatalf("Dana's raise did not finish on retry: %+v", retried)
		}
		key := sidecar.ApprovalEffectKey(approvalId, stored.ActionId(approvalId))
		keyHash := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(key[:])))
		presentations := route.presentations()
		if len(presentations) != 2 || presentations[0].keyHash != keyHash || presentations[1].keyHash != keyHash ||
			!bytes.Equal(presentations[0].answer, presentations[1].answer) || !bytes.Equal(presentations[1].answer, retried.EffectRef) {
			t.Fatalf("expected two presentations of the same paid approval use, got %d", len(presentations))
		}
		row := requireComputeBudgetRaiseResult(ctx, t, ledger.env, retried.EffectRef, computemodel.ComputeBudgetRaise{
			ApprovalId: approvalId, EffectKey: computemodel.ComputeBudgetRaiseEffectKeyId(key), NetworkId: identity.NetworkId,
			SubjectId: agentId, Period: day, AmountNanoUsd: raisedCap, CreateTime: ledger.clock.Now(),
		})
		requireComputeBudgetRaiseCount(ctx, t, ledger.env, identity.NetworkId, 1)
		requireComputePrivacyBudgetCap(ctx, t, ledger.env, computemodel.ComputeBudgetKey(identity.NetworkId, agentId), row)
		redis, err := ledger.env.Redis()
		if err != nil {
			t.Fatal(err)
		}
		field, err := computemodel.ComputeBudgetRaiseField(day, row.CreateTime)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []*computemodel.ComputeBudgetLine{deviceLine, memberLine} {
			_, found, err := redis.HashGet(ctx, computemodel.ComputeBudgetKey(identity.NetworkId, line.SubjectId), field)
			if err != nil || found {
				t.Fatalf("an agent-only approval unexpectedly raised the %s: %v", line.Budget, err)
			}
		}

		stock.note(t, userPay4RaiseReplay)
		point := userPay4LedgerPoint{charges: 1, raise: row, reference: retried.EffectRef}
		stock.recover(ctx, t, ledger, approval, approvalId, userPay4RaiseReplay, point)
		callAndSettle(2)
		requireDirectInferError(t, callDirect(ctx, laptop, request).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
		requireUserPayBudgetLine(ctx, world, laptop.device, &agentId, lines, deviceLine)
		requireUserPayBudgetLine(ctx, world, laptop.device, &agentId, []*computemodel.ComputeBudgetLine{memberLine}, memberLine)
		if len(world.provider.Calls()) != 2 {
			t.Fatal("a request passed one of the exhausted budgets")
		}
		balance, err := ledger.client(laptop.device).Balance(ctx)
		if err != nil || balance.HeldNanoUsd != 0 || balance.AvailableNanoUsd != directFixtureFunding-2*directFixtureReserve {
			t.Fatalf("the caller paid more than the two capped receipts: %+v, %v", balance, err)
		}
		stock.note(t, userPay4CappedReceipts)
		point.charges = 2
		stock.recover(ctx, t, ledger, approval, approvalId, userPay4CappedReceipts, point)
		stock.finish(t, ledger)
	})
}

// The direct fixture has already made the devices' shared vault. Bind their
// normal approval replicas without creating another vault.
func userPayBudgetApprovals(ctx context.Context, world *computeLedgerWorld, laptop, phone *sidecart3.T3Device) *computeBudgetApproval {
	t := world.t
	t.Helper()
	devices := []*sidecart3.T3Device{laptop, phone}
	records := make([]*sidecar.SidecarRecord, len(devices))
	for index, device := range devices {
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
			t.Fatal(err)
		}
		records[index] = record
	}
	gate, err := world.InstallApprovalGate(ctx, laptop)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := laptop.Sidecar().ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	approvals, err := phone.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	return &computeBudgetApproval{
		world: world, networkId: laptop.Sidecar().Identity().NetworkId, requester: laptop, approver: phone,
		records: records, gate: gate, ledger: ledger, approvals: approvals,
	}
}

// The ledger names its line even though the pinned direct broker frame keeps
// only the generic budget refusal. Check the same paid counters independently.
func requireUserPayBudgetLine(ctx context.Context, world *directComputeWorld, device *sidecart3.T3Device, agentId *sidecar.Id,
	lines []*computemodel.ComputeBudgetLine, want *computemodel.ComputeBudgetLine) {
	t := world.t
	t.Helper()
	identity := device.Sidecar().Identity()
	answer, err := computeledger.ComputeHold(world.env, ctx, world.computeLedgerWorld.settings, &computeledger.ComputeHoldRequest{
		NetworkId: identity.NetworkId, SidecarId: identity.SidecarId, MemberId: &device.MemberId, AgentId: agentId,
		SubjectRef: sidecar.NewId(), Provider: 1, HoldNanoUsd: directFixtureReserve, ReserveNanoUsd: directFixtureReserve,
		Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee, Lines: lines, Budgets: world.ledger.budgets,
	})
	if err != nil || answer == nil || answer.Admitted || answer.Refusal == nil || answer.Refusal.Reason != computeledger.ComputeRefusalBudget ||
		answer.Refusal.Line == nil || *answer.Refusal.Line != *want {
		t.Fatalf("the ledger did not name the %s daily line: %+v, %v", want.Budget, answer, err)
	}
}
