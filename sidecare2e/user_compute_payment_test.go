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

// The scripted receipt is 3,250 micro-USD. Its overrun is part of the charge.
const (
	userPay4OverrunNanoUsd = 250_000
	userPay4ChargeNanoUsd  = directFixtureReserve + userPay4OverrunNanoUsd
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
		// After the first full debit each line has room for exactly one more
		// reservation. The second receipt takes both past their caps.
		const sharedCap = userPay4ChargeNanoUsd + directFixtureReserve
		deviceLine := &computemodel.ComputeBudgetLine{SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetCeiling, Period: day, CapNanoUsd: sharedCap}
		memberLine := &computemodel.ComputeBudgetLine{SubjectId: laptop.device.MemberId, Budget: "member", Period: day, CapNanoUsd: sharedCap}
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
			if got := world.settleReceipt(ctx, kept); got == nil || got.State != computeledger.ComputeSettleSettled || !got.Projected ||
				got.Outcome == nil || got.Outcome.AmountNanoUsd != userPay4ChargeNanoUsd || got.Outcome.AbsorbedNanoUsd != 0 {
				t.Fatalf("the ledger did not settle the full direct charge: %+v", got)
			}
			world.checkDirectSettlement(ctx, laptop, kept, userPay4ChargeNanoUsd, 0, 1)
			requireUserPay4Charges(ctx, ledger, laptop.device, lines, index)
		}

		callAndSettle(1)
		requireUserPay4Balance(ctx, ledger, laptop.device, 1)
		requireUserPay4Refusal(t, callDirect(ctx, laptop, request).err, agentLine)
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
		requireUserPay4Refusal(t, callDirect(ctx, laptop, request).err, agentLine)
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
		// A second costlier receipt with no answer pauses the provider. Dana keeps it, and the caps still refuse.
		requireDirectInferError(t, callDirect(ctx, laptop, request).err, sidecar.InferErrorModelRefused, string(sidecar.ComputeModelRuleProviderPaused))
		keepUserPay4Provider(ctx, ledger, laptop.device, 2)
		requireUserPay4Refusal(t, callDirect(ctx, laptop, request).err, deviceLine)
		requireUserPayBudgetLine(ctx, world, laptop.device, &agentId, lines, deviceLine)
		requireUserPayBudgetLine(ctx, world, laptop.device, &agentId, []*computemodel.ComputeBudgetLine{memberLine}, memberLine)
		if len(world.provider.Calls()) != 2 {
			t.Fatal("a request passed one of the exhausted budgets")
		}
		requireUserPay4Balance(ctx, ledger, laptop.device, 2)
		stock.note(t, userPay4DirectOverruns)
		point.charges = 2
		stock.recover(ctx, t, ledger, approval, approvalId, userPay4DirectOverruns, point)
		stock.finish(t, ledger)
	})
}

// The direct overrun is included once in the wallet debit, including on EVS recovery.
func requireUserPay4Balance(ctx context.Context, world *computeLedgerWorld, device *sidecart3.T3Device, count int) *sidecar.ComputeBalance {
	world.t.Helper()
	balance, err := world.client(device).Balance(ctx)
	want := directFixtureFunding - int64(count)*userPay4ChargeNanoUsd
	if err != nil || balance == nil || balance.HeldNanoUsd != 0 || balance.AvailableNanoUsd != want || balance.BalanceNanoUsd != want {
		world.t.Fatalf("wallet after %d direct charges: %+v, %v, want %d with zero holds", count, balance, err, want)
	}
	return balance
}

// Dana reads what the paused provider charged past its reservations and keeps it by her own act.
func keepUserPay4Provider(ctx context.Context, world *computeLedgerWorld, device *sidecart3.T3Device, count int64) {
	t := world.t
	t.Helper()
	client := world.client(device)
	view, err := client.Overruns(ctx, "")
	if err != nil || view == nil || !view.CanAnswer || int64(len(view.Overruns)) != count {
		t.Fatalf("the provider's %d overruns: %+v, %v", count, view, err)
	}
	for _, item := range view.Overruns {
		if item.AmountNanoUsd != userPay4ChargeNanoUsd || item.OverrunNanoUsd != userPay4OverrunNanoUsd {
			t.Fatalf("an overrun without its full charge: %+v", item)
		}
	}
	find := func(view *sidecar.ComputeOverrunsView) *sidecar.ComputeProviderStatus {
		for _, provider := range view.Providers {
			if provider.Provider == view.Overruns[0].ProviderSlug {
				return provider
			}
		}
		t.Fatalf("the overruns' provider has no choice: %+v", view.Providers)
		return nil
	}
	asked := find(view)
	if asked.State != "paused" || !asked.Open || asked.Count != count || asked.OverrunNanoUsd != count*userPay4OverrunNanoUsd {
		t.Fatalf("the paused provider's question: %+v", asked)
	}
	decision := sidecar.ComputeProviderDecision{Provider: asked.Provider, Answer: "keep", Revision: asked.Revision}
	if err := client.AnswerOverrun(ctx, decision, sidecar.SidecarActMcp); err == nil {
		t.Fatal("an agent's act answered the overrun question")
	}
	if err := client.AnswerOverrun(ctx, decision, sidecar.SidecarActConfirmed); err != nil {
		t.Fatalf("keep the provider: %v", err)
	}
	if view, err = client.Overruns(ctx, ""); err != nil || len(view.Overruns) == 0 {
		t.Fatalf("the overruns after the answer: %+v, %v", view, err)
	}
	if kept := find(view); kept.State != "kept" || kept.Open {
		t.Fatalf("the kept provider: %+v", kept)
	}
}

// Check the visible overrun and all three budgets independently of the
// admission refusals. Each budget counts the full debit for the call's day.
func requireUserPay4Charges(ctx context.Context, world *computeLedgerWorld, device *sidecart3.T3Device, lines []*computemodel.ComputeBudgetLine, count int) {
	t := world.t
	t.Helper()
	view, err := world.client(device).Charges(ctx, "")
	if err != nil || view == nil || len(view.Charges) != count || view.NextCursor != "" {
		t.Fatalf("expected exactly %d direct charges: %+v, %v", count, view, err)
	}
	for _, row := range view.Charges {
		if row == nil || row.Charge == nil || row.Charge.AmountNanoUsd != userPay4ChargeNanoUsd ||
			row.Charge.OverrunNanoUsd != userPay4OverrunNanoUsd || row.Charge.AbsorbedNanoUsd != 0 {
			t.Fatalf("the direct charge did not show its full debit and overrun: %+v", row)
		}
	}
	redis, err := world.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	want := strconv.FormatInt(int64(count)*userPay4ChargeNanoUsd, 10)
	for _, line := range lines {
		period, err := computemodel.ComputeBudgetPeriodField(line.Period, view.Charges[0].Charge.StartTime)
		if err != nil {
			t.Fatal(err)
		}
		key := computemodel.ComputeBudgetKey(device.Sidecar().Identity().NetworkId, line.SubjectId)
		field := line.Budget + ":" + period
		if charged, found, err := redis.HashGet(ctx, key, "c:"+field); err != nil || !found || string(charged) != want {
			t.Fatalf("the %s line counted %q, want %s: %v", line.Budget, charged, want, err)
		}
		if _, found, err := redis.HashGet(ctx, key, "r:"+field); err != nil || found {
			t.Fatalf("the %s line retained a reservation after settlement: %v", line.Budget, err)
		}
	}
}

// Makes the owner's member vault, where a device keeps its agents' sessions and its enclaves' settings, and binds the
// first device's record to it.
func createUserPayVault(ctx context.Context, world *World, network *WorldNetwork) {
	t := world.t
	t.Helper()
	device := network.Owner()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create %s's member vault: %v", device.Name, err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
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

// The device reads which budget ran out, and for what period.
func requireUserPay4Refusal(t testing.TB, err error, line *computemodel.ComputeBudgetLine) {
	t.Helper()
	refused := requireDirectInferError(t, err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
	if refused.Budget != line.Budget || refused.Period != line.Period.String() {
		t.Fatalf("the refusal names the %s budget for the %s, want the %s's %s", refused.Budget, refused.Period, line.Budget, line.Period)
	}
}

// Checks the ledger's own refusal of another call from the same counters.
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
