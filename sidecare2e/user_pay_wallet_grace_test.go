//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// Supplies the wallet's running rate input for one test network. There is no
// provider or enclave lifecycle behind this rate.
type pay3WalletGraceRates struct {
	networkId sidecar.Id
	hourly    int64
}

func (self pay3WalletGraceRates) Rates(_ operator.Env, _ context.Context, networkId operator.Id) (*computeledger.ComputeEnclaveRateSet, error) {
	if networkId != self.networkId {
		return nil, nil
	}
	return &computeledger.ComputeEnclaveRateSet{HourlyNanoUsd: self.hourly}, nil
}

// TestE2eUserPay3WalletGrace covers the wallet worker and the inference ledger
// gate with a synthetic running rate. Zero-priced holds isolate the effect of
// the wallet state at an unchanged zero balance. The same device keeps its
// local Harness and workspace usable during grace and suspension. Stripe runs
// on loopback.
func TestE2eUserPay3WalletGrace(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		model := newUserBotFileModel(t, nil)
		// Enrollment builds the device router from the current release manifest.
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		buyer := world.buyer(ctx, "pay3-wallet-grace")
		note := closing.tierNote(ctx, t, buyer)
		device := buyer.Owner()
		createUserPayVault(ctx, world.World, buyer)
		networkId := device.Sidecar().Identity().NetworkId
		client := world.client(device)

		const initialCredits = 10
		const initial = initialCredits * computeLedgerCredit
		const firstSpend = 7 * computeLedgerCredit
		const remaining = initial - firstSpend
		const hourly = computeLedgerCredit / 4
		const recoveryCredits = 25
		const recovery = recoveryCredits * computeLedgerCredit
		const probe = computeLedgerCredit / 100
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: networkId, hourly: hourly})
		computeledger.RegisterComputeSpendableService("pay3-wallet-grace", computeLedgerStripeBuyer{networkId: networkId})

		job := work.RegisteredJob(work.ComputeJobSuspend)
		if job == nil {
			t.Fatal("the wallet suspension job is missing")
		}
		runReview := func() {
			t.Helper()
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered wallet suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}
		readWallet := func(state sidecar.ComputeAccountState, balance, held int64) *sidecar.ComputeBalance {
			t.Helper()
			wallet, err := client.Balance(ctx)
			if err != nil || wallet == nil || wallet.State != state || wallet.BalanceNanoUsd != balance ||
				wallet.AvailableNanoUsd != balance-held || wallet.HeldNanoUsd != held {
				t.Fatalf("wallet read = %+v, %v, want %s with balance %d and held %d", wallet, err, state, balance, held)
			}
			return wallet
		}
		checkProjection := func(state computemodel.ComputeAccountState, wallet *sidecar.ComputeBalance) {
			t.Helper()
			p, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
			if err != nil || p == nil || !p.Present || p.Marked || p.State != state || p.FloorNanoUsd != hourly ||
				p.Version != strconv.FormatUint(wallet.Version, 10) || p.AvailableNanoUsd() != wallet.AvailableNanoUsd {
				t.Fatalf("admission projection = %+v, %v, want state %s with floor %d at wallet version %d", p, err, state, hourly, wallet.Version)
			}
		}
		checkAdmitted := func(state sidecar.ComputeAccountState, amount int64) {
			t.Helper()
			answer, err := world.holdInference(ctx, device, amount)
			if err != nil || answer == nil || !answer.Admitted || answer.Refusal != nil {
				t.Fatalf("inference hold of %d in wallet state %s = %+v, %v, want admission", amount, state, answer, err)
			}
			released, err := computeledger.ComputeRelease(world.env, ctx, world.settings, networkId, answer.OpKey)
			if err != nil || released != computeledger.ComputeReleaseReleased {
				t.Fatalf("release the inference probe in wallet state %s: %q, %v", state, released, err)
			}
		}
		checkRefused := func(state sidecar.ComputeAccountState) {
			t.Helper()
			answer, err := world.holdInference(ctx, device, 0)
			if err != nil || answer == nil || answer.Admitted || answer.Refusal == nil ||
				answer.Refusal.Reason != computeledger.ComputeRefusalBalance {
				t.Fatalf("zero-priced inference hold in wallet state %s = %+v, %v, want a balance refusal", state, answer, err)
			}
		}

		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		readWallet(sidecar.ComputeAccountStateActive, initial, 0)
		localTurn, closeLocal := openPay3WalletLocalHarness(ctx, t, device.Sidecar(), model)
		defer closeLocal()
		checkLocal := func(wallet *sidecar.ComputeBalance) {
			t.Helper()
			localTurn(wallet.State)
			if after := readWallet(wallet.State, 0, 0); after.Version != wallet.Version {
				t.Fatalf("local work in wallet state %s changed its version from %d to %d", wallet.State, wallet.Version, after.Version)
			}
		}
		world.settleInference(ctx, device, firstSpend)
		world.book(ctx, networkId, 1)
		runReview()
		low := readWallet(sidecar.ComputeAccountStateLow, remaining, 0)

		lastSpend, err := world.prepareInference(ctx, device, remaining)
		if err != nil {
			t.Fatalf("hold the remaining credit: %v", err)
		}
		runReview()
		held := readWallet(sidecar.ComputeAccountStateLow, remaining, remaining)
		if held.Version != low.Version {
			t.Fatalf("the open hold changed the wallet version from %d to %d", low.Version, held.Version)
		}

		world.clock.AdvanceTo(lastSpend.Outcome.EndTime)
		if err := world.reportInference(ctx, lastSpend, true); err != nil {
			t.Fatal(err)
		}
		world.book(ctx, networkId, 1)
		empty := readWallet(sidecar.ComputeAccountStateLow, 0, 0)
		checkProjection(computemodel.ComputeAccountStateLow, empty)
		checkAdmitted(sidecar.ComputeAccountStateLow, 0)
		if released := readWallet(sidecar.ComputeAccountStateLow, 0, 0); released.Version != empty.Version {
			t.Fatalf("the zero-priced control changed the wallet version from %d to %d", empty.Version, released.Version)
		}

		graceStarted := world.clock.Now()
		runReview()
		grace := readWallet(sidecar.ComputeAccountStateGrace, 0, 0)
		if grace.Version != empty.Version+1 {
			t.Fatalf("entering grace changed wallet version %d to %d, want one increment", empty.Version, grace.Version)
		}
		checkProjection(computemodel.ComputeAccountStateGrace, grace)
		checkRefused(sidecar.ComputeAccountStateGrace)
		checkLocal(grace)

		deadline := graceStarted.Add(time.Hour)
		world.clock.AdvanceTo(deadline.Add(-time.Millisecond))
		runReview()
		if last := readWallet(sidecar.ComputeAccountStateGrace, 0, 0); last.Version != grace.Version {
			t.Fatalf("the wallet changed before its grace deadline from version %d to %d", grace.Version, last.Version)
		}
		world.clock.AdvanceTo(deadline)
		runReview()
		suspended := readWallet(sidecar.ComputeAccountStateSuspended, 0, 0)
		if suspended.Version != grace.Version+1 {
			t.Fatalf("suspension changed wallet version %d to %d, want one increment", grace.Version, suspended.Version)
		}
		checkProjection(computemodel.ComputeAccountStateSuspended, suspended)
		checkRefused(sidecar.ComputeAccountStateSuspended)
		checkLocal(suspended)
		runReview()
		if replay := readWallet(sidecar.ComputeAccountStateSuspended, 0, 0); replay.Version != suspended.Version {
			t.Fatalf("replaying the worker changed the suspended wallet from version %d to %d", suspended.Version, replay.Version)
		}

		// Checkout sessions follow the processor's wall clock. Only the wallet
		// review clock advanced an hour, so let FakeStripe enforce its expiry.
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: recoveryCredits})
		if err != nil || checkout == nil {
			t.Fatalf("open private recovery checkout: %+v, %v", checkout, err)
		}
		sessionId, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("recovery checkout did not return a private mock session")
		}
		intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "pay3-wallet-grace-card"})
		if err != nil || intentId == "" || intentId == initialIntent {
			t.Fatalf("complete the distinct recovery checkout: %q, %v", intentId, err)
		}
		const captureRoute = "POST /v1/payment_intents/{id}/capture"
		captures := world.stripe.RequestCount(captureRoute)
		for _, event := range []struct{ kind, id string }{
			{"payment_intent.amount_capturable_updated", intentId},
			{"payment_intent.succeeded", intentId},
			{"checkout.session.completed", sessionId},
		} {
			if err := world.deliverStripeObject(ctx, event.kind, event.id); err != nil {
				t.Fatalf("deliver signed recovery event %s: %v", event.kind, err)
			}
		}
		if count := world.stripe.RequestCount(captureRoute); count != captures+1 {
			t.Fatalf("recovery checkout made %d captures, want one", count-captures)
		}
		world.checkCharge(intentId, recovery, 0)

		active := readWallet(sidecar.ComputeAccountStateActive, recovery, 0)
		if active.Version <= suspended.Version {
			t.Fatalf("the top-up did not advance the wallet version from %d to %d", suspended.Version, active.Version)
		}
		checkProjection(computemodel.ComputeAccountStateActive, active)
		checkAdmitted(sidecar.ComputeAccountStateActive, probe)
		readWallet(sidecar.ComputeAccountStateActive, recovery, 0)
		wallet := paySoloWallet(buyer, note, initial+recovery, 0, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: initial})
		wallet.says = []string{"state      " + string(sidecar.ComputeAccountStateActive)}
		// the local agent that worked through the grace, after the note
		wallet.statements = append(wallet.statements, "repo_create(agents)", "repo_create(agent)")
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}

// Opens the enrolled device's native Harness and supplies only its local engine.
// The suspended turn reads the file made by the grace turn through the built-in tools.
func openPay3WalletLocalHarness(ctx context.Context, t testing.TB, device *sidecar.Sidecar, model *computetest.ScriptedModel) (func(sidecar.ComputeAccountState), func()) {
	t.Helper()
	const name = "checklist.txt"
	const note = "Bring the printed agenda to the rehearsal."
	grace := userBotFileTurn{
		prompt: "Save this rehearsal reminder in my checklist.",
		answer: "I saved the rehearsal reminder.",
		// A strong run files its work plan before its first write (QD-2024).
		steps: []userBotFileStep{
			{id: "plan-checklist", name: sidecar.AgentToolWorkPlan, result: "Work plan updated.", args: map[string]any{
				"goal": "Save the rehearsal reminder", "done": "The checklist holds the reminder", "first_pass": []string{"save"},
				"deadline": "propose", "estimate": 5, "steps": []map[string]any{
					{"id": "save", "title": "Save the reminder", "state": "doing", "estimate": 5, "makes": []string{"checklist"}},
				}}},
			{id: "write-checklist", name: "write", args: map[string]any{"path": name, "content": note}, result: "Successfully wrote to " + name},
		},
	}
	suspended := userBotFileTurn{
		prompt: "Open my saved rehearsal checklist.",
		answer: "The checklist says to bring the printed agenda.",
		steps: []userBotFileStep{{id: "read-checklist", name: "read",
			args: map[string]any{"path": name}, result: note}},
	}
	if err := model.Script(append(userBotFileTurns(t, grace.prompt, grace.answer, grace.steps),
		userBotFileTurns(t, suspended.prompt, suspended.answer, suspended.steps)...)...); err != nil {
		t.Fatal(err)
	}
	if err := device.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	harness, err := device.Harness()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	harness.SetHost(userBotFileWorkspace(workspace))
	workspace = harness.WorkspaceParentForTest()
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "pay3-local-checklist", Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.AgentToolWorkPlan, "read", "write"},
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 128)
	listenCtx, cancelListener := context.WithCancel(ctx)
	unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
		line, err := event.Json()
		if err != nil {
			t.Errorf("encode the local Harness event: %v", err)
			return
		}
		select {
		case events <- string(line):
		case <-listenCtx.Done():
		}
	})

	run := func(state sidecar.ComputeAccountState) {
		t.Helper()
		turn := grace
		if state == sidecar.ComputeAccountStateSuspended {
			turn = suspended
		}
		stepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		before := len(model.Calls())
		if err := agent.Prompt(stepCtx, turn.prompt, nil); err != nil {
			t.Fatalf("run local work in wallet state %s: %v", state, err)
		}
		observed := checkUserBotFileEvents(stepCtx, t, events, turn.steps, turn.answer, true)
		userBot4Idle(stepCtx, t, agent)
		last := len(turn.steps) - 1
		if observed.answer != turn.answer || observed.tools[last].text != turn.steps[last].result ||
			len(model.Calls()) != before+len(turn.steps)+1 {
			t.Fatalf("local work in wallet state %s did not complete its exact answer, tool results and local calls", state)
		}
		data, err := os.ReadFile(filepath.Join(checkUserBotFileWorkspace(t, workspace, true), name))
		if err != nil || string(data) != note {
			t.Fatalf("the local workspace in wallet state %s did not contain the written checklist: %q, %v", state, data, err)
		}
	}
	return run, func() {
		cancelListener()
		unsubscribe()
		agent.Close()
	}
}
