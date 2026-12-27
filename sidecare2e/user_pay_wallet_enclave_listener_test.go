//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

type pay3ListenerWallet struct {
	state   computemodel.ComputeAccountState
	balance int64
	version int64
}

type pay3ListenerObservation struct {
	wallet pay3ListenerWallet
	err    error
}

// The fixture assigns a single ordinary VM to the test listener. The indexer
// and the already stopped VM are controls outside the listener's assignment.
type pay3EnclaveListenerFixture struct {
	networkId operator.Id
	provider  computeservice.ComputeProvider

	lock         sync.Mutex
	spec         computeservice.ComputeVmSpec
	vmId         string
	observations []pay3ListenerObservation
}

func (self *pay3EnclaveListenerFixture) Suspended(env operator.Env, ctx context.Context, networkId operator.Id) error {
	if networkId != self.networkId {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if err := self.observeWallet(env, ctx, computemodel.ComputeAccountStateSuspended); err != nil || self.vmId == "" {
		return err
	}
	if err := self.provider.DeleteVm(ctx, self.vmId); err != nil {
		return err
	}
	self.vmId = ""
	return nil
}

func (self *pay3EnclaveListenerFixture) Resumed(env operator.Env, ctx context.Context, networkId operator.Id) error {
	if networkId != self.networkId {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if err := self.observeWallet(env, ctx, computemodel.ComputeAccountStateActive); err != nil || self.vmId != "" {
		return err
	}
	next := self.spec
	next.Incarnation++
	vm, err := self.provider.CreateVm(ctx, &next)
	if err != nil {
		return err
	}
	self.spec, self.vmId = next, vm.VmId
	return nil
}

// Read the committed account and its matching admission projection inside the
// callback, before making any provider call.
func (self *pay3EnclaveListenerFixture) observeWallet(env operator.Env, ctx context.Context, state computemodel.ComputeAccountState) (err error) {
	var wallet pay3ListenerWallet
	defer func() {
		self.observations = append(self.observations, pay3ListenerObservation{wallet: wallet, err: err})
	}()
	account, err := computemodel.ComputeAccountGet(env, ctx, self.networkId)
	if err != nil || account == nil || account.State != state {
		return fmt.Errorf("listener expected committed state %s, got %+v, %v", state, account, err)
	}
	wallet = pay3ListenerWallet{state: account.State, balance: account.SettledNanoUsd, version: account.Version}
	projection, err := computemodel.ComputeProjectionRead(env, ctx, self.networkId)
	if err != nil || projection == nil || !projection.Present || projection.Marked || projection.State != state ||
		projection.Version != strconv.FormatInt(wallet.version, 10) || projection.AvailableNanoUsd() != wallet.balance {
		return fmt.Errorf("listener expected the projection of committed account %+v, got %+v, %v", wallet, projection, err)
	}
	return nil
}

func (self *pay3EnclaveListenerFixture) checkObservations(t testing.TB, want ...pay3ListenerWallet) {
	t.Helper()
	self.lock.Lock()
	defer self.lock.Unlock()
	if len(self.observations) != len(want) {
		t.Fatalf("enclave listener observations = %+v, want %+v", self.observations, want)
	}
	for i, wallet := range want {
		if got := self.observations[i]; got.err != nil || got.wallet != wallet {
			t.Fatalf("enclave listener observation %d = %+v, want %+v", i, got, wallet)
		}
	}
}

// The registered wallet worker and signed Stripe webhooks drive the production
// listener interface. VM assignment and lifecycle behavior belong to this test
// fixture. The hosted enclave routes, metering and keeper are outside this case.
func TestE2eUserPay3WalletEnclaveListenerFixture(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-enclave-listener")
		device := buyer.Owner()
		networkId := device.Sidecar().Identity().NetworkId
		client := world.client(device)

		const hourly = computeLedgerCredit / 4
		const initialCredits = 10
		const recoveryCredits = 25
		const recoveryBalance = recoveryCredits * computeLedgerCredit
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: networkId, hourly: hourly})
		computeledger.RegisterComputeSpendableService("pay3-enclave-listener", computeLedgerStripeBuyer{networkId: networkId})

		status := func(vmId string, state computeservice.ComputeVmState) computetest.FakeEnclaveVmStep {
			return computetest.FakeEnclaveVmStep{
				Operation: computetest.FakeEnclaveStatus,
				Vm:        &computeservice.ComputeVm{VmId: vmId, State: state},
			}
		}
		script := func(enclaveId sidecar.Id, incarnation uint64, vmId string, steps ...computetest.FakeEnclaveVmStep) computetest.FakeEnclaveVmScript {
			return computetest.FakeEnclaveVmScript{
				Match: computetest.FakeEnclaveVmMatch{EnclaveId: enclaveId, Incarnation: incarnation, ShapeId: "fixture-cpu", ImageVersion: "fixture-v1"},
				Vm:    &computeservice.ComputeVm{VmId: vmId, State: computeservice.ComputeVmRunning},
				Steps: steps,
			}
		}
		regularId := sidecar.NewId()
		regular := script(regularId, 1, "regular-vm-1",
			status("regular-vm-1", computeservice.ComputeVmRunning),
			computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveDelete},
			status("regular-vm-1", computeservice.ComputeVmDeleted))
		restart := script(regularId, 2, "regular-vm-2", status("regular-vm-2", computeservice.ComputeVmRunning))
		indexer := script(sidecar.NewId(), 1, "indexer-vm-1",
			status("indexer-vm-1", computeservice.ComputeVmRunning),
			status("indexer-vm-1", computeservice.ComputeVmRunning))
		manual := script(sidecar.NewId(), 1, "manual-vm-1",
			computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveDelete},
			status("manual-vm-1", computeservice.ComputeVmDeleted))
		fake := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
			Clock: world.clock, Scripts: []computetest.FakeEnclaveVmScript{regular, restart, indexer, manual},
		})
		provider := computeservice.NewReferenceProvider(fake)
		var wantCalls []computetest.FakeScriptedEnclaveCall
		createCall := func(script computetest.FakeEnclaveVmScript) computetest.FakeScriptedEnclaveCall {
			return computetest.FakeScriptedEnclaveCall{Operation: computetest.FakeEnclaveCreate, Match: script.Match, VmId: script.Vm.VmId}
		}
		seedVm := func(script computetest.FakeEnclaveVmScript) computeservice.ComputeVmSpec {
			t.Helper()
			match := script.Match
			spec := computeservice.ComputeVmSpec{
				EnclaveId: match.EnclaveId, Incarnation: match.Incarnation, ShapeId: match.ShapeId, ImageVersion: match.ImageVersion,
			}
			vm, err := provider.CreateVm(ctx, &spec)
			if err != nil || vm == nil || vm.VmId != script.Vm.VmId || vm.State != computeservice.ComputeVmRunning {
				t.Fatalf("seed VM %s: %+v, %v", script.Vm.VmId, vm, err)
			}
			wantCalls = append(wantCalls, createCall(script))
			return spec
		}
		checkStatus := func(vmId string, state computeservice.ComputeVmState) {
			t.Helper()
			vm, err := provider.VmStatus(ctx, vmId)
			if err != nil || vm == nil || vm.VmId != vmId || vm.State != state {
				t.Fatalf("VM %s status = %+v, %v, want state %v", vmId, vm, err, state)
			}
			wantCalls = append(wantCalls, computetest.FakeScriptedEnclaveCall{Operation: computetest.FakeEnclaveStatus, VmId: vmId})
		}
		checkCalls := func() {
			t.Helper()
			if got := fake.Calls(); !slices.Equal(got, wantCalls) {
				t.Fatalf("enclave provider calls = %+v, want %+v", got, wantCalls)
			}
		}

		regularSpec := seedVm(regular)
		seedVm(indexer)
		seedVm(manual)
		if err := provider.DeleteVm(ctx, manual.Vm.VmId); err != nil {
			t.Fatalf("seed the manually stopped VM: %v", err)
		}
		wantCalls = append(wantCalls, computetest.FakeScriptedEnclaveCall{Operation: computetest.FakeEnclaveDelete, VmId: manual.Vm.VmId})
		listener := &pay3EnclaveListenerFixture{networkId: networkId, provider: provider, spec: regularSpec, vmId: regular.Vm.VmId}
		computeledger.RegisterComputeSuspendListener(listener)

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
		readWallet := func(state sidecar.ComputeAccountState, balance int64) *sidecar.ComputeBalance {
			t.Helper()
			wallet, err := client.Balance(ctx)
			if err != nil || wallet == nil || wallet.State != state || wallet.BalanceNanoUsd != balance ||
				wallet.AvailableNanoUsd != balance || wallet.HeldNanoUsd != 0 {
				t.Fatalf("wallet = %+v, %v, want %s with balance %d and no open holds", wallet, err, state, balance)
			}
			return wallet
		}

		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		readWallet(sidecar.ComputeAccountStateActive, initialCredits*computeLedgerCredit)
		world.settleInference(ctx, device, initialCredits*computeLedgerCredit)
		world.book(ctx, networkId, 1)
		runReview()
		grace := readWallet(sidecar.ComputeAccountStateGrace, 0)
		deadline := world.clock.Now().Add(world.settings.GraceMaxAge)
		world.clock.AdvanceTo(deadline.Add(-time.Millisecond))
		runReview()
		if wallet := readWallet(sidecar.ComputeAccountStateGrace, 0); wallet.Version != grace.Version {
			t.Fatalf("wallet changed before the deadline from version %d to %d", grace.Version, wallet.Version)
		}
		listener.checkObservations(t)
		checkStatus(regular.Vm.VmId, computeservice.ComputeVmRunning)
		checkCalls()

		world.clock.AdvanceTo(deadline)
		runReview()
		suspended := readWallet(sidecar.ComputeAccountStateSuspended, 0)
		stopped := pay3ListenerWallet{state: computemodel.ComputeAccountStateSuspended, version: int64(suspended.Version)}
		listener.checkObservations(t, stopped)
		wantCalls = append(wantCalls, computetest.FakeScriptedEnclaveCall{Operation: computetest.FakeEnclaveDelete, VmId: regular.Vm.VmId})
		checkStatus(regular.Vm.VmId, computeservice.ComputeVmDeleted)
		checkStatus(indexer.Vm.VmId, computeservice.ComputeVmRunning)
		runReview()
		listener.checkObservations(t, stopped)
		checkCalls()

		// The ledger clock advanced an hour. FakeStripe checks its sessions on wall time.
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: recoveryCredits})
		if err != nil || checkout == nil {
			t.Fatalf("open recovery checkout: %+v, %v", checkout, err)
		}
		sessionId, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("recovery checkout returned no private mock session")
		}
		intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "pay3-enclave-recovery-card"})
		if err != nil || intentId == "" || intentId == initialIntent {
			t.Fatalf("complete the distinct recovery checkout: %q, %v", intentId, err)
		}
		const captureRoute = "POST /v1/payment_intents/{id}/capture"
		captures := world.stripe.RequestCount(captureRoute)
		if err := world.deliverStripeObject(ctx, "checkout.session.completed", sessionId); err != nil {
			t.Fatalf("deliver the signed checkout completion before capture: %v", err)
		}
		if wallet := readWallet(sidecar.ComputeAccountStateSuspended, 0); wallet.Version != suspended.Version {
			t.Fatalf("wallet version changed before capture from %d to %d", suspended.Version, wallet.Version)
		}
		listener.checkObservations(t, stopped)
		checkCalls()

		if err := world.deliverStripeObject(ctx, "payment_intent.amount_capturable_updated", intentId); err != nil {
			t.Fatalf("deliver the signed capture event: %v", err)
		}
		active := readWallet(sidecar.ComputeAccountStateActive, recoveryBalance)
		if active.Version <= suspended.Version {
			t.Fatalf("recovery left the wallet at version %d after suspension version %d", active.Version, suspended.Version)
		}
		resumed := pay3ListenerWallet{state: computemodel.ComputeAccountStateActive, balance: recoveryBalance, version: int64(active.Version)}
		listener.checkObservations(t, stopped, resumed)
		wantCalls = append(wantCalls, createCall(restart))
		checkStatus(restart.Vm.VmId, computeservice.ComputeVmRunning)
		checkStatus(indexer.Vm.VmId, computeservice.ComputeVmRunning)
		checkStatus(manual.Vm.VmId, computeservice.ComputeVmDeleted)

		if err := world.deliverStripeObject(ctx, "payment_intent.succeeded", intentId); err != nil {
			t.Fatalf("deliver the signed payment success: %v", err)
		}
		runReview()
		if wallet := readWallet(sidecar.ComputeAccountStateActive, recoveryBalance); wallet.Version != active.Version {
			t.Fatalf("replay changed the funded wallet from version %d to %d", active.Version, wallet.Version)
		}
		listener.checkObservations(t, stopped, resumed)
		checkCalls()
		if count := world.stripe.RequestCount(captureRoute) - captures; count != 1 {
			t.Fatalf("recovery checkout made %d captures, want one", count)
		}
		world.checkCharge(intentId, recoveryBalance, 0)
		closing.finishPayWallet(ctx, t, buyer, initialCredits*computeLedgerCredit+recoveryBalance, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: initialCredits * computeLedgerCredit,
		})
	})
	run.qualify(t, childOutput, ranChild)
}
