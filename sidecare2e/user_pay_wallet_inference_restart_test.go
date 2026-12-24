//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// TestE2eUserPay3WalletInferenceAfterBrokerRestart restarts the real compute
// engine in the test process on the same PostgreSQL and Redis stores at the
// low, grace, suspension and recovery transitions. The fixture supplies the
// provider transport, direct settlement handoff and wallet's running rate.
// The wallet worker and signed Stripe webhook are real.
func TestE2eUserPay3WalletInferenceAfterBrokerRestart(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	requireLoopbackOnly(t, "the inference restart fixture")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		// Keep signed provider and authorization timestamps on their own clock.
		broker := newDirectComputeWorld(t, ctx, world.computeLedgerWorld)
		network := world.addNetwork(ctx, "pay3-inference-restart", 1, func(name string, settings *sidecar.SidecarSettings) {
			world.configureStripeBuyer(name, settings)
			broker.configureDirectDevice(name, settings)
		})
		device := network.Owner()
		identity := device.Sidecar().Identity()
		note := closing.tierNote(ctx, t, network)
		networkId := identity.NetworkId
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
		broker.ledger.allowNetwork(networkId)
		caller := broker.attachDirectCaller(ctx, device)
		broker.confirmDirect(ctx, caller)

		const initialCredits = 10
		const firstSpend = initialCredits*computeLedgerCredit - directFixtureHold
		const hourly = computeLedgerCredit / 4
		const recoveryCredits = 25
		const recovery = recoveryCredits * computeLedgerCredit
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: networkId, hourly: hourly})
		computeledger.RegisterComputeSpendableService("pay3-inference-restart", computeLedgerStripeBuyer{networkId: networkId})
		client := world.client(device)
		job := work.RegisteredJob(work.ComputeJobSuspend)
		if job == nil {
			t.Fatal("the registered compute suspension job is missing")
		}
		review := func() {
			t.Helper()
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}
		readWallet := func(state computemodel.ComputeAccountState, amount, held int64) uint64 {
			t.Helper()
			wallet, err := client.Balance(ctx)
			if err != nil || wallet == nil || wallet.State != sidecar.ComputeAccountState(state.String()) ||
				wallet.BalanceNanoUsd != amount || wallet.AvailableNanoUsd != amount-held || wallet.HeldNanoUsd != held {
				t.Fatalf("wallet = %+v, %v, want %s with %d balance and %d held", wallet, err, state, amount, held)
			}
			projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
			if err != nil || projection == nil || !projection.Present || projection.Marked || projection.State != state ||
				projection.FloorNanoUsd != hourly || projection.SettledNanoUsd != amount || projection.UnsettledNanoUsd != 0 ||
				projection.HoldsNanoUsd != held || projection.Version != strconv.FormatUint(wallet.Version, 10) {
				t.Fatalf("projection = %+v, %v, want %s with %d settled and %d held at version %d", projection, err, state, amount, held, wallet.Version)
			}
			return wallet.Version
		}
		requireWalletVersion := func(state computemodel.ComputeAccountState, amount, held int64, version uint64) {
			t.Helper()
			if got := readWallet(state, amount, held); got != version {
				t.Fatalf("%s wallet version = %d, want %d", state, got, version)
			}
		}
		readCharges := func(want int) map[sidecar.Id]*sidecar.ComputeChargeRow {
			t.Helper()
			page, err := client.Charges(ctx, "")
			if err != nil || page == nil || len(page.Charges) != want || page.NextCursor != "" {
				t.Fatalf("wallet charges = %+v, %v, want exactly %d", page, err, want)
			}
			rows := make(map[sidecar.Id]*sidecar.ComputeChargeRow, want)
			for _, entry := range page.Charges {
				if entry == nil || entry.Charge == nil || rows[entry.Charge.ChargeId] != nil {
					t.Fatalf("missing or duplicate charge in %+v", page)
				}
				rows[entry.Charge.ChargeId] = entry.Charge
			}
			return rows
		}
		hotkey := broker.signer.key.Hotkey()
		providerBalance := broker.provider.Balance(hotkey)
		completeProviderTurn := func(count int) *sidecar.InferDirectCall {
			t.Helper()
			broker.provider.Script(directFixtureTurn())
			answer := callDirect(ctx, caller, directFixtureRequest())
			if answer.err != nil || answer.text != directFixtureAnswer || answer.usage == nil ||
				answer.usage.InputTokens != 70 || answer.usage.OutputTokens != 20 {
				t.Fatalf("inference turn %d = %+v, want the scripted answer and usage", count, answer)
			}
			call := broker.keptDirectCall(caller, count)
			if !call.Complete || len(call.Receipt) == 0 {
				t.Fatalf("inference turn %d kept no complete signed receipt", count)
			}
			broker.awaitProviderEnd(ctx, call.Nonce)
			calls := broker.provider.Calls()
			if len(calls) != count || calls[count-1].State != computetest.FakeInferenceCallFinished || calls[count-1].Hotkey != hotkey ||
				calls[count-1].Nonce != call.Nonce || !bytes.Equal(calls[count-1].BodySha256, call.BodySha256) ||
				len(calls[count-1].Receipts) != 1 || calls[count-1].ChargeMicro != directFixtureCharge/1000 ||
				broker.provider.Balance(hotkey) != providerBalance-int64(count)*directFixtureCharge/1000 || len(broker.provider.Refusals()) != 0 {
				t.Fatalf("provider did not record exactly one signed completion and debit for turn %d", count)
			}
			return call
		}
		readOpenOperation := func(call *sidecar.InferDirectCall) *computemodel.ComputeOp {
			t.Helper()
			op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, call.OpKey)
			if err != nil || op == nil || op.State != computemodel.ComputeOpStateOpen || op.Outcome != nil ||
				op.Kind != computemodel.ComputeChargeKindInference || op.SubjectRef != call.RequestId ||
				op.SidecarId != identity.SidecarId || op.HoldNanoUsd != directFixtureHold {
				t.Fatalf("open inference operation = %+v, %v, want the enrolled caller's held request", op, err)
			}
			digest, err := broker.flightHash(ctx, call.Nonce)
			if err != nil || !bytes.Equal(digest, call.BodySha256) {
				t.Fatalf("the open operation's provider digest was unavailable on the broker: %v", err)
			}
			return op
		}
		bookProviderTurn := func(call *sidecar.InferDirectCall, charges int) map[sidecar.Id]*sidecar.ComputeChargeRow {
			t.Helper()
			checkUserDirectCharge(t, ctx, broker, caller, call)
			if op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, call.OpKey); op != nil || !errors.Is(err, computemodel.ErrComputeOpNotFound) {
				t.Fatalf("the booked inference operation still has a pending row: %+v, %v", op, err)
			}
			if digest, err := broker.flightHash(ctx, call.Nonce); err != nil || len(digest) != 0 {
				t.Fatalf("the booked inference operation kept its temporary digest: %v", err)
			}
			rows := readCharges(charges)
			row := rows[call.OpKey]
			if row == nil || row.Kind != sidecar.ComputeChargeKindInference || row.SubjectRef != call.RequestId ||
				row.SidecarId != identity.SidecarId || row.AmountNanoUsd != directFixtureCharge || row.AbsorbedNanoUsd != 0 ||
				row.Units.InputTokens != 70 || row.Units.OutputTokens != 20 || row.Units.CachedTokens != 0 {
				t.Fatalf("the booked charge does not match the enrolled caller's signed turn: %+v", row)
			}
			return rows
		}
		block := world.Block(worldBlockComputeLedger)
		restart := func(state computemodel.ComputeAccountState) {
			t.Helper()
			generation, previousEngine, previousCache := block.RunCount(), broker.engine, broker.cache
			if err := world.Restart(worldBlockComputeLedger); err != nil {
				t.Fatalf("restart the compute broker in %s: %v", state, err)
			}
			broker.awaitBroker(ctx)
			broker.awaitCaller(ctx, device)
			if block.RunCount() != generation+1 || broker.engine == previousEngine || broker.cache == previousCache {
				t.Fatalf("the compute block did not start a new engine and authorization cache in %s", state)
			}
		}
		checkRefusal := func(state computemodel.ComputeAccountState, reason string) {
			t.Helper()
			authorizations, signatures := broker.authorizeCount.Load(), broker.signer.sign.Load()
			before := broker.provider.Balance(hotkey)
			answer := callDirect(ctx, caller, directFixtureRequest())
			requireDirectInferError(t, answer.err, sidecar.InferErrorInsufficientQuota, reason)
			if answer.text != "" || answer.usage != nil || broker.authorizeCount.Load() <= authorizations ||
				broker.signer.sign.Load() != signatures || broker.provider.Balance(hotkey) != before ||
				len(broker.provider.Calls()) != 1 || len(broker.provider.Refusals()) != 0 {
				t.Fatalf("the %s request did not stop at the restarted broker before provider signing", state)
			}
			broker.keptDirectCall(caller, 1)
		}

		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(WorldBlockEvs) })
		// Synthetic metered spend leaves exactly enough for the model's worst-case hold.
		world.settleInference(ctx, device, firstSpend)
		world.book(ctx, networkId, 1)
		review()
		lowVersion := readWallet(computemodel.ComputeAccountStateLow, directFixtureHold, 0)
		prior := completeProviderTurn(1)
		// The first signed receipt is kept by the caller. Its ledger hold stays
		// open until the test delivers that receipt for settlement after restart.
		openBefore := readOpenOperation(prior)
		requireWalletVersion(computemodel.ComputeAccountStateLow, directFixtureHold, directFixtureHold, lowVersion)
		restart(computemodel.ComputeAccountStateLow)
		if openAfter := readOpenOperation(prior); !reflect.DeepEqual(openAfter, openBefore) {
			t.Fatal("the low-balance restart changed the open PostgreSQL operation")
		}
		review()
		checkRefusal(computemodel.ComputeAccountStateLow, sidecar.InferQuotaReasonHeld)
		requireWalletVersion(computemodel.ComputeAccountStateLow, directFixtureHold, directFixtureHold, lowVersion)
		bookProviderTurn(prior, 2)
		const remaining = directFixtureHold - directFixtureCharge
		requireWalletVersion(computemodel.ComputeAccountStateLow, remaining, 0, lowVersion+1)

		world.settleInference(ctx, device, remaining)
		world.book(ctx, networkId, 1)
		graceStarted := world.clock.Now()
		review()
		graceVersion := readWallet(computemodel.ComputeAccountStateGrace, 0, 0)
		priorCharges := readCharges(3)
		restart(computemodel.ComputeAccountStateGrace)
		checkRefusal(computemodel.ComputeAccountStateGrace, sidecar.InferQuotaReasonBalance)
		requireWalletVersion(computemodel.ComputeAccountStateGrace, 0, 0, graceVersion)
		if !reflect.DeepEqual(readCharges(3), priorCharges) {
			t.Fatal("the grace restart or refusal changed the booked charges")
		}

		deadline := graceStarted.Add(time.Hour)
		world.clock.AdvanceTo(deadline.Add(-time.Millisecond))
		review()
		requireWalletVersion(computemodel.ComputeAccountStateGrace, 0, 0, graceVersion)
		world.clock.AdvanceTo(deadline)
		review()
		requireWalletVersion(computemodel.ComputeAccountStateSuspended, 0, 0, graceVersion+1)
		restart(computemodel.ComputeAccountStateSuspended)
		checkRefusal(computemodel.ComputeAccountStateSuspended, sidecar.InferQuotaReasonBalance)
		requireWalletVersion(computemodel.ComputeAccountStateSuspended, 0, 0, graceVersion+1)
		if !reflect.DeepEqual(readCharges(3), priorCharges) {
			t.Fatal("the suspension restart or refusal changed the booked charges")
		}

		// The fake processor still uses wall time, even after the wallet clock advances.
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: recoveryCredits})
		if err != nil || checkout == nil {
			t.Fatalf("open recovery checkout: %+v, %v", checkout, err)
		}
		sessionId, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("recovery checkout did not return a private Stripe session")
		}
		intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "pay3-inference-recovery"})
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
		if count := world.stripe.RequestCount(captureRoute) - captures; count != 1 {
			t.Fatalf("recovery checkout made %d captures, want one", count)
		}
		world.checkCharge(intentId, recovery, 0)
		activeVersion := readWallet(computemodel.ComputeAccountStateActive, recovery, 0)
		if activeVersion <= graceVersion+1 {
			t.Fatalf("restoring the balance did not advance the wallet beyond its suspended version %d", graceVersion+1)
		}
		restart(computemodel.ComputeAccountStateActive)
		requireWalletVersion(computemodel.ComputeAccountStateActive, recovery, 0, activeVersion)
		recovered := completeProviderTurn(2)
		if recovered.OpKey == prior.OpKey || recovered.RequestId == prior.RequestId {
			t.Fatal("the recovered turn reused the earlier signed operation")
		}
		readOpenOperation(recovered)
		requireWalletVersion(computemodel.ComputeAccountStateActive, recovery, directFixtureHold, activeVersion)
		after := bookProviderTurn(recovered, 4)
		world.book(ctx, networkId, 0)
		requireWalletVersion(computemodel.ComputeAccountStateActive, recovery-directFixtureCharge, 0, activeVersion+1)
		delete(after, recovered.OpKey)
		if !reflect.DeepEqual(after, priorCharges) {
			t.Fatal("the recovered turn changed previously booked charges")
		}
		t.Logf("The open hold survived the low-balance restart. Fresh brokers refused model calls in grace and suspension. After capture and restart, one signed 70-input, 20-output-token turn booked %d nano-USD with zero held.", directFixtureCharge)
		closing.expectWallets(ctx, t, &payWallet{
			network: network, credited: initialCredits*computeLedgerCredit + recovery, files: []*caseRepoFile{note},
			kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: initialCredits*computeLedgerCredit + directFixtureCharge},
			statements: []string{"repo_create", "repo_grant"},
			says:       []string{"state      " + string(sidecar.ComputeAccountStateActive)},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}
