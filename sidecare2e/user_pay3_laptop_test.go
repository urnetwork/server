//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-3 on Dana's laptop: pay as you go, a failed invoice, an empty balance and a purchase.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
)

// PAY-3 on Dana's laptop: pay as you go adds $5 at each fall below $5 until its $15 cap, its invoice fails, the credit
// runs out and Dana tops up. The desktop app hears each change once, ur and MCP say the same, and Dana's Bot goes on
// answering on the local model.
func TestE2eUserPay3Laptop(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 3)
	closing := newPayStripeClose(t, "PAY-3")
	binary, clientSettings, domain := userPayNativeHosts(t, "PAY-3's laptop")
	processor := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	var model *computetest.ScriptedModel
	newWorld := newUserPayDoorsWorld(clientSettings, domain)
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		model = newUserPayBotModel(t)
		return newWorld(t)
	}, processor, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		// Dana's two other computers spend in turn, neither past its own day.
		buyer := world.addNetwork(ctx, "pay3-laptop", 2, world.configureStripeBuyer)
		networkId := sidecar.Id(buyer.NetworkId)
		computeledger.RegisterComputeSpendableService("pay3-laptop", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		processor.AdvanceTo(world.clock.Now())
		doors := newUserPayDoors(ctx, world, binary, clientSettings, buyer, userPayOwnerRoot(buyer))
		defer doors.close()
		laptop := &userPay3Laptop{userPayDoors: doors, world: world, dana: world.client(buyer.Owner()), heard: make(chan struct{}, 1)}
		listener := doors.app.AddEventListener(userSdkEventListener(laptop.hear))
		defer listener.Close()
		restartBroker := func() { world.restartBlock(worldBlockComputeLedger) }

		world.purchase(ctx, laptop.dana, &sidecar.ComputeCheckoutArgs{Credits: 10})
		enablePay3Meter(ctx, world, buyer, laptop.dana)
		laptop.shows(ctx, sidecar.ComputeAccountStateActive, "on", 0)
		bot := newUserPayBot(ctx, t, buyer, model)
		agent := bot.agent(ctx, "dana-bot", "compute_balance")
		defer agent.Close()

		run.at(0, restartBroker)
		const low = 3 * computeLedgerCredit
		balance := int64(10 * computeLedgerCredit)
		spends := 0
		spendTo := func(goal int64) {
			world.settleInference(ctx, buyer.Clients[spends%2], balance-goal)
			spends++
			world.book(ctx, networkId, 1)
			balance = goal
			runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		}
		// A block leaves $8. That is a day's use after $7 spent, and no longer after $12 (§9.9), so the account stays low.
		for block, after := range []sidecar.ComputeAccountState{sidecar.ComputeAccountStateActive, sidecar.ComputeAccountStateLow, sidecar.ComputeAccountStateLow} {
			spendTo(low)
			laptop.shows(ctx, sidecar.ComputeAccountStateLow, "on", block)
			runPayMockTopupWorker(ctx, world, "charged")
			balance += pay3Block
			laptop.shows(ctx, after, "on", block+1)
		}
		spendTo(low)
		runPayMockTopupWorker(ctx, world, "limited")
		laptop.shows(ctx, sidecar.ComputeAccountStateLow, "on", 3)

		run.at(1, restartBroker)
		processor.AdvanceTo(world.clock.Now().Add(time.Second))
		if err := world.stripe.InvoicePaygo("in_pay3_laptop", "invoice.payment_failed", 3); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.payment_failed")
		laptop.shows(ctx, sidecar.ComputeAccountStateLow, "suspended", 3)

		// No enclave runs, so nothing earns a grace: the account goes from low to suspended.
		spendTo(0)
		laptop.shows(ctx, sidecar.ComputeAccountStateSuspended, "suspended", 3)
		told := bot.ask(ctx, agent, "Can we still use paid models?", "pay3-suspended", "compute_balance", `{}`, "Not until you add credits.")
		if !strings.Contains(told, "suspended") {
			t.Fatalf("Dana's Bot was not told that compute is suspended:\n%s", told)
		}

		run.at(2, restartBroker)
		processor.AdvanceTo(world.clock.Now().Add(time.Second))
		// $10 opens remote work again, and is less than the $25 the day has used.
		world.purchase(ctx, laptop.dana, &sidecar.ComputeCheckoutArgs{Credits: 10})
		laptop.shows(ctx, sidecar.ComputeAccountStateLow, "suspended", 3)
		checkUserPayPrivacy(t, world.World, nil, "Can we still use paid models?", "Not until you add credits.")
		closing.plantPayWords("Can we still use paid models?", "Not until you add credits.")
		note := closing.tierNote(ctx, t, buyer)
		closing.expectWallets(ctx, t, &payWallet{
			network: buyer, credited: 20*computeLedgerCredit + 3*pay3Block,
			kindSpent: map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: 10*computeLedgerCredit + 3*pay3Block},
			files:     []*caseRepoFile{note},
			// her second computer, the laptop with the stock ur, and the agent it asked
			statements: []string{"sidecar_admit", "sidecar_admit", "repo_create(agents)", "repo_create(agent)", "repo_create", "repo_grant"},
			others:     map[sidecar.Id]string{doors.deviceId(): "terminal"},
			says:       []string{"state      " + string(sidecar.ComputeAccountStateLow)},
			status:     func(ctx context.Context) (string, error) { return doors.compute(ctx, "status"), nil },
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}

// Dana's laptop in PAY-3, and each state of her credit that its app heard.
type userPay3Laptop struct {
	*userPayDoors
	world *computeLedgerStripeFixture
	dana  *sidecar.ComputeClient

	// the state last shown, and each change from it
	state sidecar.ComputeAccountState
	want  []string

	stateLock sync.Mutex
	states    []string
	heard     chan struct{}
}

// Keeps each state of a low balance, and wakes who waits for one.
func (self *userPay3Laptop) hear(event *sdk.SidecarEvent) {
	if event.Kind != string(sidecar.SidecarEventComputeLow) {
		return
	}
	self.stateLock.Lock()
	self.states = append(self.states, event.Outcome)
	self.stateLock.Unlock()
	select {
	case self.heard <- struct{}{}:
	default:
	}
}

// Dana's own device, the desktop app, ur and MCP show one state and one meter, and the app has heard each change of
// state once. A client that starts on an active account hears nothing of it.
func (self *userPay3Laptop) shows(ctx context.Context, state sidecar.ComputeAccountState, meter string, blocks int) {
	t := self.t
	t.Helper()
	requirePay3Meter(ctx, self.world, self.dana, meter, blocks)
	balance, err := self.dana.Balance(ctx)
	if err != nil || balance.State != state {
		t.Fatalf("Dana's device reads %+v, want %s: %v", balance, state, err)
	}
	shown, app := &sidecar.ComputeBalance{}, &sidecar.ComputeBalance{}
	self.computeJson(ctx, shown, "status")
	answer, err := self.app.Compute().Balance()
	self.appAnswer(answer, err, app)
	for door, got := range map[string]*sidecar.ComputeBalance{"ur compute status": shown, "the desktop app": app} {
		if got.State != state || got.BalanceNanoUsd != balance.BalanceNanoUsd || got.Version != balance.Version {
			t.Fatalf("%s shows %+v, and Dana's device reads %+v", door, got, balance)
		}
	}
	if printed := self.compute(ctx, "status"); !strings.Contains(printed, "state      "+string(state)) {
		t.Fatalf("ur compute status does not print %s:\n%s", state, printed)
	}
	printed := self.compute(ctx, "paygo")
	month := fmt.Sprintf("This month  %d blocks of $5.00, %s of $15.00", blocks, sidecar.ComputeMoneyText(int64(blocks)*pay3Block))
	if !strings.Contains(printed, "Pay as you go  "+meter) || !strings.Contains(printed, month) {
		t.Fatalf("ur compute paygo does not print the %s meter and %q:\n%s", meter, month, printed)
	}
	told := map[string]json.RawMessage{}
	self.mcp(ctx, "compute_balance", map[string]any{}, &told)
	figures := &sidecar.ComputeBalanceToolAnswer{}
	if err := json.Unmarshal(told["balance"], figures); err != nil || figures.State != state || figures.CanPay != state.CanPay() {
		t.Fatalf("MCP compute_balance answered %s, want %s: %v", told["balance"], state, err)
	}

	if self.state != "" && self.state != state {
		self.want = append(self.want, string(state))
	}
	self.state = state
	for {
		self.stateLock.Lock()
		states := slices.Clone(self.states)
		self.stateLock.Unlock()
		if slices.Equal(states, self.want) {
			return
		}
		if len(self.want) <= len(states) {
			t.Fatalf("the desktop app heard %v, want each change once: %v", states, self.want)
		}
		select {
		case <-self.heard:
		case <-ctx.Done():
			t.Fatal(errors.Join(fmt.Errorf("the desktop app heard %v, want %v", states, self.want), ctx.Err()))
		}
	}
}
