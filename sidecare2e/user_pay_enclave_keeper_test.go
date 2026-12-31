//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// PAY-3. A processor invoice failure disables further blocks. The
// independent uncollectible-invoice journey covers chargeback reversal
// and its review hold. A top-up cannot clear a chargeback.
package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
)

const userPayEgressBytes = 2 * 1024 * 1024

// Use the enrolled owner and a new broker at each edge. Both roles run
// on the same synthetic provider. All debits are actual ledger operations.
// Once both rooms have stopped, closes gets what the buyer was credited and what each kind of work cost.
func runUserPayEnclaveKeeper(t *testing.T,
	closes func(ctx context.Context, world *computeLedgerStripeFixture, buyer *WorldNetwork, credited int64, kindSpent map[computemodel.ComputeChargeKind]int64)) {
	run := readUserPayRun(t, "PAY-3", 1)
	processor := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, newComputeLedgerWorld, processor, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-keeper")
		device := buyer.Owner()
		createUserPayVault(ctx, world.World, buyer)
		owner := device.Sidecar().Identity()
		client := world.client(device)
		network := owner.NetworkId
		computeledger.RegisterComputeSpendableService("pay3-keeper", computeLedgerStripeBuyer{networkId: network})
		controller.InstallComputeAutoRenew()
		controller.InstallComputeEnclaveWallet()
		processor.AdvanceTo(world.clock.Now())
		initial, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: 10})
		enablePay3Meter(ctx, world, buyer, client)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		wallet := func() *sidecar.ComputeBalance {
			t.Helper()
			row, err := client.Balance(ctx)
			if err != nil || row == nil {
				t.Fatalf("read the enrolled owner's wallet: %v", err)
			}
			// The indexer's current hold is already inside its month.
			// Subtracting all holds again understates the free balance.
			var actual *computemodel.ComputeAccountBalance
			if err := db.Tx(ctx, func(tx operator.DbTx) error {
				var readErr error
				actual, readErr = computemodel.ComputeAccountBalanceInTx(world.env, ctx, tx, world.settings, network)
				return readErr
			}, operator.DbIsolationRepeatableRead, operator.DbReadOnly, operator.DbRetryNone); err != nil {
				t.Fatal(err)
			}
			if actual == nil || actual.BalanceNanoUsd != row.BalanceNanoUsd ||
				row.AvailableNanoUsd != row.BalanceNanoUsd-row.HeldNanoUsd+actual.ReserveHeldNanoUsd {
				t.Fatal("balance projection counted an interval twice")
			}
			return row
		}
		// The month costs 4.32 credits. The unreserved room and
		// the reserved indexer enter the same full ten-minute slot.
		const hourly = int64(6_000_000)
		egress := int64(0)
		grid := world.settings.EnclaveInterval
		world.clock.AdvanceTo(world.clock.Now().Truncate(grid).Add(grid))
		rooms := newPayEnclaves(world.computeLedgerWorld, device, hourly)
		indexer := rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, true)
		original := computeservice.EnclaveIncarnation{NetworkId: network, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
		request, err := rooms.request(original, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
		if err != nil {
			t.Fatal(err)
		}
		created, err := rooms.rooms.Create(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		running := rooms.ready(ctx, created)
		if !running.StateTime.Equal(indexer.StateTime) || running.VmId == indexer.VmId || wallet().HeldNanoUsd <= 0 {
			t.Fatal("missing distinct running machines or their first holds")
		}
		checkIndexer := func() {
			t.Helper()
			row, err := rooms.store.Read(ctx, indexer.Ref)
			if err != nil || row == nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING || row.VmGone || row.VmId != indexer.VmId || !row.StateTime.Equal(indexer.StateTime) {
				t.Fatalf("reserved indexer lost its original running window: %v", err)
			}
			if cut, err := rooms.store.BalanceStopTime(ctx, indexer.Ref); err != nil || !cut.IsZero() {
				t.Fatal("the indexer's month was not protected")
			}
			vm, err := rooms.provider.VmStatus(ctx, indexer.VmId)
			if err != nil || vm == nil || vm.State != computeservice.ComputeVmRunning {
				t.Fatal("the reserved machine is no longer running")
			}
		}
		checkIndexer()
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		// The same worker sees a settled fall below T once, never an
		// open hold. Three $5 blocks exhaust the $15 signed web mandate.
		runPayMockTopupWorker(ctx, world, "above")
		requirePay3Meter(ctx, world, client, "on", 0)
		for cycle := 1; cycle <= 4; cycle++ {
			before := wallet()
			const low = 3 * computeLedgerCredit
			rooms.spendTo(ctx, before.BalanceNanoUsd, low)
			egress += before.BalanceNanoUsd - low
			if wallet().BalanceNanoUsd != low {
				t.Fatal("settled spend missed the threshold")
			}
			want, outcome := cycle, "charged"
			expected := low + pay3Block
			if cycle == 4 {
				want, outcome = 3, "limited"
				expected = low
			}
			runPayMockTopupWorker(ctx, world, outcome)
			requirePay3Meter(ctx, world, client, "on", want)
			// the third block uses up the cap, whatever the balance is
			if cycle < 3 {
				runPayMockTopupWorker(ctx, world, "above")
			} else {
				runPayMockTopupWorker(ctx, world, "limited")
			}
			requirePay3Meter(ctx, world, client, "on", want)
			if wallet().BalanceNanoUsd != expected {
				t.Fatal("incorrect metered balance or repeated block")
			}
		}
		processor.AdvanceTo(world.clock.Now().Add(time.Second))
		if err := world.stripe.InvoicePaygo("in_pay3_keeper", "invoice.payment_failed", 3); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.payment_failed")
		requirePay3Meter(ctx, world, client, "suspended", 3)

		// Review a settled loss, excluding all outstanding holds. Crossing
		// zero refuses paid calls and searches while the paid indexer runs.
		review := func(want sidecar.ComputeAccountState) {
			t.Helper()
			job := work.RegisteredJob(work.ComputeJobSuspend)
			if job == nil {
				t.Fatal("missing suspension worker")
			}
			for arg := []byte(nil); ; {
				next, err := job.Run(ctx, arg)
				if err != nil {
					t.Fatal(err)
				}
				if len(next) == 0 {
					break
				}
				arg = next
			}
			row := wallet()
			if row.State != want {
				t.Fatalf("wallet state %s, want %s", row.State, want)
			}
			if want != sidecar.ComputeAccountStateSuspended {
				if len(row.AtRiskEnclaveIds) != 1 || row.AtRiskEnclaveIds[0] != original.EnclaveId || row.IndexerDaysLeft == nil || *row.IndexerDaysLeft < 30 {
					t.Fatal("risk display must distinguish the month from the uncovered room")
				}
			}
			checkIndexer()
		}
		rooms.replaceBroker(ctx)
		review(sidecar.ComputeAccountStateLow)
		last := wallet().BalanceNanoUsd
		rooms.spendTo(ctx, last, -1)
		egress += last + 1
		review(sidecar.ComputeAccountStateGrace)
		notice := client.LowNotice()
		if notice == nil || notice.State != sidecar.ComputeAccountStateGrace || notice.IndexerDaysLeft == nil || *notice.IndexerDaysLeft < 30 ||
			len(notice.EnclaveIds) != 1 || notice.EnclaveIds[0] != original.EnclaveId {
			t.Fatal("the enrolled device did not identify the uncovered room in grace")
		}
		rooms.requirePaidRefusal(ctx)
		grace := world.clock.Now()
		until := grace.Add(world.settings.GraceMaxAge)
		for now := grace.Add(grid); !now.After(until); now = now.Add(grid) {
			world.clock.AdvanceTo(now)
			rooms.meter(ctx)
			rooms.meter(ctx)
			world.book(ctx, network, 2)
			world.book(ctx, network, 0)
			if now.Before(until) {
				review(sidecar.ComputeAccountStateGrace)
			}
		}
		rooms.replaceBroker(ctx)
		review(sidecar.ComputeAccountStateSuspended)
		rooms.requirePaidRefusal(ctx)
		for range 2 {
			if err := rooms.rooms.ReconcileBalanceStops(ctx); err != nil {
				t.Fatal(err)
			}
			review(sidecar.ComputeAccountStateSuspended)
		}
		stopped, err := rooms.store.Read(ctx, original)
		if err != nil || stopped == nil || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !stopped.VmGone {
			t.Fatal("the uncovered room did not stop after grace")
		}
		cut, err := rooms.store.BalanceStopTime(ctx, original)
		if err != nil || !cut.Equal(until) {
			t.Fatal("lost the funded cutoff at suspension")
		}

		keeper := rooms.keeperDevice(ctx, client, running, request)
		keeper.refuseWhileSuspended(ctx)
		rooms.replaceBroker(ctx)
		processor.AdvanceTo(world.clock.Now())
		recoverPay3Wallet(ctx, world, client, initial)
		requirePay3Meter(ctx, world, client, "suspended", 3)
		if !wallet().State.CanPay() {
			t.Fatal("top-up did not restore paid admission")
		}
		restarted := keeper.restartAfterFunding(ctx)
		if restarted.Ref.EnclaveId != original.EnclaveId || restarted.Ref.Incarnation != 2 || restarted.VmId == running.VmId || restarted.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
			t.Fatal("funding must start a new incarnation of the stopped room")
		}
		if err := rooms.store.ScheduleBalanceStop(ctx, original, cut.Add(grid)); err != nil {
			t.Fatal(err)
		}
		if err := rooms.rooms.ReconcileBalanceStops(ctx); err != nil {
			t.Fatal(err)
		}
		if active, err := rooms.store.Read(ctx, restarted.Ref); err != nil || active == nil || active.VmGone || active.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
			t.Fatal("a stale suspension reached the successor")
		}
		checkIndexer()
		const paid = computeLedgerCredit / 100
		before := wallet().BalanceNanoUsd
		call, err := world.prepareInference(ctx, device, paid)
		if err != nil {
			t.Fatalf("the paid call after recovery: %v", err)
		}
		// Redis stamped the hold with the real time. The call ends by the ledger's clock, days ahead of it, so that its
		// repeat is inside the settlement window.
		call.Outcome.EndTime, call.Outcome.SettleTime = world.clock.Now(), world.clock.Now()
		if err := world.reportInference(ctx, call, true); err != nil {
			t.Fatal(err)
		}
		world.book(ctx, network, 1)
		if wallet().BalanceNanoUsd != before-paid {
			t.Fatal("paid inference failed after recovery")
		}

		// Both rooms stop at the end of a slot, and each machine cost its rate for as long as it ran.
		world.clock.AdvanceTo(world.clock.Now().Truncate(grid).Add(grid))
		for _, room := range []*computeservice.EnclaveRecord{indexer, restarted} {
			if ended, err := rooms.rooms.Stop(ctx, room.Ref); err != nil || ended == nil || !ended.VmGone || ended.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
				t.Fatalf("stop the room: %+v, %v", ended, err)
			}
		}
		rooms.meter(ctx)
		rooms.meter(ctx)
		world.book(ctx, network, 2)
		world.book(ctx, network, 0)
		ran := int64(0)
		for _, room := range []*computeservice.EnclaveRecord{indexer, running, restarted} {
			window, err := rooms.store.ReadRunWindow(ctx, room.Ref)
			if err != nil || window == nil || window.RunningFrom.IsZero() || window.RunningUntil.IsZero() {
				t.Fatalf("the machine's committed window: %+v, %v", window, err)
			}
			// a month's price and running time are rounded alike
			cost, err := computeledger.ComputeEnclaveReserveAmount(hourly, window.RunningFrom, window.RunningUntil)
			if err != nil {
				t.Fatal(err)
			}
			ran += cost
		}
		closes(ctx, world, buyer, (10+25)*computeLedgerCredit+3*pay3Block, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindEnclaveHostEgress: egress, computemodel.ComputeChargeKindInference: paid,
			computemodel.ComputeChargeKindEnclaveRun: ran,
		})
	})
	run.qualify(t, childOutput, ranChild)
}

// Submit each completed synthetic egress hour through the origin ledger.
// A unique subject keeps each debit independent of the two running rooms.
func (self *payEnclaves) spendTo(ctx context.Context, balance, goal int64) {
	world := self.world
	t := world.t
	t.Helper()
	if balance <= goal {
		t.Fatal("missing spendable credits for the next wallet edge")
	}
	owner := self.device.Sidecar().Identity()
	subject := sidecar.NewEnclaveId()
	amount := balance - goal
	end := world.clock.Now().UTC().Truncate(time.Hour)
	key, start, err := computeledger.ComputeOpKeyForEgressHour(world.settings, subject, 1, end.Add(-time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	row, err := computeledger.ComputeWriteSettled(world.env, ctx, world.settings, &computeledger.ComputeSettledWrite{
		NetworkId: owner.NetworkId, OpKey: key, Kind: computemodel.ComputeChargeKindEnclaveHostEgress,
		SubjectRef: subject, SidecarId: owner.SidecarId, MemberId: &self.device.MemberId, EnclaveId: &subject,
		Provider: int16(computeservice.ComputeProviderCodeReference), StartTime: start,
		Outcome: &computeledger.ComputeOutcome{AmountNanoUsd: amount, CostNanoUsd: amount / 2, Units: computemodel.ComputeUnits{EgressBytes: userPayEgressBytes}, EndTime: end, SettleTime: world.clock.Now()},
	})
	if err != nil || row == nil || !row.Written {
		t.Fatalf("book the completed egress hour: %v", err)
	}
	world.book(ctx, owner.NetworkId, 1)
}

// Recreate the lifecycle and its ledger readers from the primary while
// retaining only the synthetic provider, clock and explicit settings.
func (self *payEnclaves) replaceBroker(ctx context.Context) {
	world := self.world
	world.t.Helper()
	redis, err := world.env.Redis()
	if err != nil {
		world.t.Fatal(err)
	}
	first, err := computeservice.NewEnclaveFirstIntervalAccounting(world.env, world.settings, self.attribution)
	if err != nil {
		world.t.Fatal(err)
	}
	month, err := computeservice.NewEnclaveMonthReserveAccounting(world.env, world.settings)
	if err != nil {
		world.t.Fatal(err)
	}
	fresh, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
		Env: world.env, Redis: redis, Provider: self.provider.Provider(), Clock: world.clock,
		FirstHold: first, MonthReserve: month, Settings: self.settings,
	})
	if err != nil || fresh == nil || fresh == self.rooms || ctx.Err() != nil {
		world.t.Fatalf("reconstruct the enclave broker: %v", err)
	}
	self.rooms, self.store = fresh, computeservice.NewEnclaveStore(world.env)
}

// Even a zero-price probe must be refused for the account state, not
// for a budget amount or an absent provider.
func (self *payEnclaves) requirePaidRefusal(ctx context.Context) {
	w := self.world
	w.t.Helper()
	answer, err := w.holdInference(ctx, self.device, 0)
	if err != nil || answer == nil || answer.Admitted || answer.Refusal == nil || answer.Refusal.Reason != computeledger.ComputeRefusalBalance {
		w.t.Fatalf("balance refusal for inference: %v", err)
	}
	owner := self.device.Sidecar().Identity()
	request := sidecar.NewId()
	key, minute, err := computeledger.ComputeOpKeyForSearch(w.settings, owner.NetworkId, request, 1, w.clock.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	search, err := computeservice.NewComputeSearchLedger(w.env, w.settings).Hold(ctx, &computeservice.ComputeSearchHoldRequest{
		NetworkId: owner.NetworkId, RequestId: request, Attempt: 1, OpKey: key, Minute: minute,
		SidecarId: owner.SidecarId, MemberId: &self.device.MemberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: 1,
	})
	if err != nil || search == nil || search.Admitted || search.Refusal == nil || search.Refusal.Reason != string(computeledger.ComputeRefusalBalance) {
		w.t.Fatalf("balance refusal for search: %v", err)
	}
}

// Use a new manual checkout and redeliver the same signed store events.
// Meter suspension and account suspension have distinct recovery rules.
func recoverPay3Wallet(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, initial string) {
	t := world.t
	t.Helper()
	const credits = 25
	const capture = "POST /v1/payment_intents/{id}/capture"
	checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: credits})
	if err != nil || checkout == nil {
		t.Fatalf("new recovery checkout: %v", err)
	}
	session, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
	if !ok || session == "" {
		t.Fatal("recovery is outside the mock checkout")
	}
	before := world.stripe.RequestCount(capture)
	intent, err := world.stripe.CompleteCheckout(session, &computetest.FakeStripeCard{Label: "pay3-keeper"})
	if err != nil || intent == "" || intent == initial {
		t.Fatal("missing distinct recovery payment")
	}
	for _, event := range []struct{ kind, id string }{
		{"payment_intent.amount_capturable_updated", intent}, {"payment_intent.succeeded", intent}, {"checkout.session.completed", session},
	} {
		if err := world.deliverStripeObject(ctx, event.kind, event.id); err != nil {
			t.Fatal(err)
		}
	}
	if world.stripe.RequestCount(capture) != before+1 {
		t.Fatal("unexpected capture count after recovery")
	}
	world.checkCharge(intent, credits*computeLedgerCredit, 0)
}

// The fake machine supplies the guest identity and pinned-host result.
// The enrolled sponsor's own settings, record writer and keeper make the
// decision. Only a fresh, separately approved sponsor launch can run.
type pay3Keeper struct {
	rooms  *payEnclaves
	keeper *sidecar.EnclaveKeeper
	target sidecar.EnclaveLifecycleTarget
	pinned bool
	next   *computeservice.EnclaveRecord
	// A reader that wrote nothing, as the member's other devices are: it knows the cause from the record alone.
	other *sidecar.EnclaveStopReader
}

func (self *payEnclaves) keeperDevice(ctx context.Context, client *sidecar.ComputeClient, original *computeservice.EnclaveRecord, request *computeservice.EnclaveLaunchRequest) *pay3Keeper {
	w := self.world
	t := w.t
	t.Helper()
	sponsor := self.device.Sidecar()
	store, err := sponsor.EnclaveSettingsStore()
	if err != nil || store == nil {
		t.Fatalf("load sponsor's enclave settings: %v", err)
	}
	id := original.Ref.EnclaveId
	first, err := store.Read(ctx, id)
	if err != nil || first == nil || first.File != nil {
		t.Fatalf("unexpected earlier settings: %+v, %v", first, err)
	}
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: id, Incarnation: original.Ref.Incarnation, SidecarId: sidecar.NewId()}
	owner := sponsor.Identity().SidecarId
	state := func(room *computeservice.EnclaveRecord, guest sidecar.Id, launch *computeservice.EnclaveLaunchRequest) *sidecar.EnclaveProvisionState {
		if sidecar.EnclaveBootstrapSha256(launch.Spec.Bootstrap) != room.BootstrapSha256 || room.SponsorSidecarId != owner {
			t.Fatal("changed sponsor or bootstrap")
		}
		return &sidecar.EnclaveProvisionState{Incarnation: room.Ref.Incarnation, Step: sidecar.EnclaveStepRunning, Tries: 1,
			SidecarId: &guest, Bootstrap: launch.Spec.Bootstrap, StepMs: room.StateTime.UnixMilli()}
	}
	file := &sidecar.EnclaveSettingsFile{Version: 1, EnclaveId: id, Name: "pay-wallet", Role: "agents", Shape: payRoomShape,
		Provider: sidecar.EnclaveProviderCathedral, Egress: "auto", Keeper: &owner,
		Incarnations: []*sidecar.EnclaveProvisionState{state(original, target.SidecarId, request)}}
	written, err := store.Write(ctx, first, file)
	if err != nil || written == nil || written.File == nil {
		t.Fatalf("store the signed initial target: %v", err)
	}
	// nobody tells the device why the room stopped: the broker's view has no cause, and this observation leaves it out
	stops, err := sponsor.EnclaveStopReader(store)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sponsor.EnclaveStopReader(store)
	if err != nil {
		t.Fatal(err)
	}
	k := &pay3Keeper{rooms: self, target: target, pinned: true, other: other}
	k.keeper = &sidecar.EnclaveKeeper{Store: store, Clock: w.clock}
	k.keeper.Observe = func(ctx context.Context, current sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
		if current != target {
			return nil, sidecar.ErrEnclaveSettingsConflict
		}
		row, err := self.store.Read(ctx, original.Ref)
		if err != nil {
			return nil, err
		}
		if row == nil || row.Ref != original.Ref || row.VmId != original.VmId || row.BootstrapSha256 != original.BootstrapSha256 || !row.VmGone ||
			row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || row.Provider != computeservice.ComputeProviderIdCathedral {
			return nil, sidecar.ErrEnclaveSettingsConflict
		}
		vm, err := self.provider.VmStatus(ctx, row.VmId)
		if err != nil || vm == nil || vm.State != computeservice.ComputeVmDeleted {
			return nil, sidecar.ErrEnclaveSettingsUnavailable
		}
		balance, err := client.Balance(ctx)
		if err != nil || balance == nil {
			return nil, sidecar.ErrEnclaveSettingsUnavailable
		}
		return &sidecar.EnclaveKeeperObservation{View: &protocol.EnclaveView{
			EnclaveId: id.Bytes(), Incarnation: current.Incarnation, Role: row.Role, Provider: string(row.Provider), Shape: row.ShapeId,
			State: row.State, StateMs: row.StateTime.UnixMilli(), BootstrapSha256: row.BootstrapSha256[:], PricePerHour: uint64(row.PricePerHourNanoUsd),
		}, PinnedHost: k.pinned, Revoked: true, BalanceReady: balance.State.CanPay() && balance.AvailableNanoUsd > 0}, nil
	}
	k.keeper.StartNext = func(ctx context.Context, current sidecar.EnclaveLifecycleTarget, handoff bool) error {
		if current != target || handoff || k.next != nil {
			return sidecar.ErrEnclaveSettingsConflict
		}
		fresh, err := k.keeper.Card(ctx, id)
		if err != nil || fresh == nil || fresh.Target != target || !fresh.Restart {
			return sidecar.ErrEnclaveSettingsConflict
		}
		next := original.Ref
		next.Incarnation++
		launch, err := self.request(next, original.Role, false)
		if err != nil {
			return err
		}
		created, err := self.rooms.Start(ctx, launch)
		if err != nil {
			return err
		}
		k.next = self.ready(ctx, created)
		file.Incarnations = append(file.Incarnations, state(k.next, sidecar.NewId(), launch))
		_, err = store.Write(ctx, written, file)
		return err
	}
	stops.Explain(k.keeper)
	return k
}

// A funded wake alone cannot override the stop cause or placement.
func (self *pay3Keeper) refuseWhileSuspended(ctx context.Context) {
	t := self.rooms.world.t
	t.Helper()
	card, err := self.keeper.Housekeep(ctx, self.target.EnclaveId)
	if err != nil || card == nil || card.Target != self.target || card.Restart || card.Stop.Cause != sidecar.EnclaveStopBalance || self.next != nil {
		t.Fatalf("unexpected keeper card before funding: %+v, %v", card, err)
	}
}

func (self *pay3Keeper) restartAfterFunding(ctx context.Context) *computeservice.EnclaveRecord {
	t := self.rooms.world.t
	t.Helper()
	self.pinned = false
	card, err := self.keeper.Housekeep(ctx, self.target.EnclaveId)
	if err != nil || card == nil || !card.AskPerson || card.Restart || self.next != nil {
		t.Fatalf("unverified placement allowed: %v", err)
	}
	// the suspension is over by the device's own clock, days behind the broker's here: only what the keeper wrote says it
	if card.Stop.Cause != sidecar.EnclaveStopBalance {
		t.Fatalf("the card lost the balance as its cause once funded: %+v", card.Stop)
	}
	// the entry leaves as the daemon's record component sends it, and then a reader that wrote nothing finds it
	record, err := self.rooms.device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("send the stop's entry: %v", err)
	}
	facts, err := self.keeper.Observe(ctx, self.target)
	if err != nil {
		t.Fatal(err)
	}
	if stop := self.other.Stop(ctx, self.target.EnclaveId, self.target.Incarnation, facts.View); stop.Cause != sidecar.EnclaveStopBalance {
		t.Fatalf("the record says %+v stopped the room, want the balance", stop)
	}
	self.pinned = true
	card, err = self.keeper.Housekeep(ctx, self.target.EnclaveId)
	if err != nil || card == nil || !card.Restart || card.Target != self.target || self.next == nil {
		t.Fatalf("funded keeper did not restart on the pinned host: %v", err)
	}
	if _, err := self.keeper.Housekeep(ctx, self.target.EnclaveId); err != sidecar.ErrEnclaveSettingsConflict {
		t.Fatal("stale stop was offered to a successor")
	}
	return self.next
}
