//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M14-03's lifecycle rules that need no person: the timeouts of a launch, a suspension and the top-up after it,
// and an interval metered again. The rooms are a synthetic provider's; their rows, holds, charges and keepers are real.
package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"
)

// 0.006 USD an hour, so one ten-minute interval costs 1,000,000 nano-USD exactly and an indexer's month 4.32 credits.
const computeEnclaveHourNanoUsd = 6_000_000

// A broker that dies as soon as an incarnation's first hold stands: its context ends, so nothing after the hold is
// written and no answer is sent.
type computeEnclaveDyingHold struct {
	computeservice.EnclaveFirstHold
	die context.CancelFunc
}

// Holds the enclave's money as the ledger does, and then the broker dies.
func (self *computeEnclaveDyingHold) Hold(ctx context.Context, record *computeservice.EnclaveRecord) error {
	defer self.die()
	return self.EnclaveFirstHold.Hold(ctx, record)
}

// Requires an incarnation's row to be in state, and its room to stand or be gone as gone says, at the provider too.
func (self *payEnclaves) requireRoom(ctx context.Context, ref computeservice.EnclaveIncarnation, state protocol.EnclaveState, gone bool) *computeservice.EnclaveRecord {
	t := self.world.t
	t.Helper()
	row, err := self.store.Read(ctx, ref)
	if err != nil || row == nil || row.State != state || row.VmGone != gone {
		t.Fatalf("the enclave is %+v, %v, want state %v with its room gone %t", row, err, state, gone)
	}
	if row.VmId != "" {
		vm, err := self.provider.Vm(row.VmId)
		if err != nil || gone != (vm.State == computeservice.ComputeVmDeleted) {
			t.Fatalf("the provider's room for state %v: %+v, %v", state, vm, err)
		}
	}
	return row
}

// The sponsor's balance as its device reads it.
func (self *payEnclaves) balance(ctx context.Context) *sidecar.ComputeBalance {
	self.world.t.Helper()
	balance, err := self.world.client(self.device).Balance(ctx)
	if err != nil || balance == nil {
		self.world.t.Fatalf("read the sponsor's balance: %+v, %v", balance, err)
	}
	return balance
}

// Five launches stop in the five states before running: the device vanished, or the broker did. Each stands until its
// own state's timeout, and the broker's next review fails it, destroys its room and gives its hold back, a provider
// that refuses the delete being asked again. Nothing is charged.
func TestComputeEnclaveStateTimeouts(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		owner := world.addNetwork(ctx, "enclave-timeouts", 1, nil).Owner()
		networkId := owner.Sidecar().Identity().NetworkId
		const credit = 10 * computeLedgerCredit
		world.paidLot(ctx, networkId, credit)
		rooms := newPayEnclaves(world, owner, computeEnclaveHourNanoUsd)
		limits := *rooms.settings.Enclave.Tiers.Community
		limits.EnclaveMaxCount, limits.FailedTryMaxCountPerDay = 5, 5
		rooms.settings.Enclave.Tiers.Community = &limits
		rooms.replaceBroker(ctx)

		steps := []protocol.EnclaveState{
			protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED,
			protocol.EnclaveState_ENCLAVE_STATE_JOINING,
		}
		standing := map[protocol.EnclaveState]computeservice.EnclaveIncarnation{}
		launch := func(state protocol.EnclaveState) *computeservice.EnclaveLaunchRequest {
			t.Helper()
			ref := computeservice.EnclaveIncarnation{NetworkId: networkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
			request, err := rooms.request(ref, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
			if err != nil {
				t.Fatal(err)
			}
			standing[state] = ref
			return request
		}
		for count := range len(steps) + 1 {
			state := protocol.EnclaveState_ENCLAVE_STATE_CREATING
			if 0 < count {
				state = steps[count-1]
			}
			request := launch(state)
			if _, err := rooms.rooms.Create(ctx, request); err != nil {
				t.Fatalf("create the enclave left in state %v: %v", state, err)
			}
			for _, step := range steps[:count] {
				if _, err := rooms.rooms.Transition(ctx, standing[state], step); err != nil {
					t.Fatalf("take the enclave to %v: %v", step, err)
				}
			}
			rooms.requireRoom(ctx, standing[state], state, false)
		}

		// The fifth broker dies between its hold and its provider call.
		redis, err := world.env.Redis()
		if err != nil {
			t.Fatal(err)
		}
		held, err := computeservice.NewEnclaveFirstIntervalAccounting(world.env, world.settings, rooms.attribution)
		if err != nil {
			t.Fatal(err)
		}
		dyingCtx, die := context.WithCancel(ctx)
		defer die()
		dying, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
			Env: world.env, Redis: redis, Provider: rooms.provider.Provider(), Clock: world.clock, Settings: rooms.settings,
			FirstHold: &computeEnclaveDyingHold{EnclaveFirstHold: held, die: die},
		})
		if err != nil {
			t.Fatal(err)
		}
		requested := launch(protocol.EnclaveState_ENCLAVE_STATE_REQUESTED)
		if _, err := dying.Create(dyingCtx, requested); err == nil {
			t.Fatal("the broker that died answered")
		}
		row := rooms.requireRoom(ctx, standing[protocol.EnclaveState_ENCLAVE_STATE_REQUESTED], protocol.EnclaveState_ENCLAVE_STATE_REQUESTED, false)
		if vms, err := rooms.provider.ListVms(ctx); err != nil || row.VmId != "" || len(vms) != len(steps)+1 {
			t.Fatalf("the broker that died made a room: %+v, %d rooms, %v", row, len(vms), err)
		}
		perHold := int64(computeEnclaveHourNanoUsd) * int64(world.settings.EnclaveInterval) / int64(time.Hour)
		if balance := rooms.balance(ctx); balance.HeldNanoUsd != 5*perHold || balance.BalanceNanoUsd != credit {
			t.Fatalf("five launches hold %+v, want five first intervals of %d", balance, perHold)
		}

		// The provider refuses the first delete it is sent.
		rooms.provider.FailNext("delete", errors.New("the synthetic provider refuses a delete"))
		started := world.clock.Now()
		failed := 0
		for _, timeout := range []struct {
			after  time.Duration
			states []protocol.EnclaveState
		}{
			{after: rooms.settings.Enclave.AttestingTimeout, states: steps},
			{after: rooms.settings.Enclave.CreatingTimeout, states: []protocol.EnclaveState{
				protocol.EnclaveState_ENCLAVE_STATE_CREATING, protocol.EnclaveState_ENCLAVE_STATE_REQUESTED,
			}},
		} {
			for _, state := range timeout.states {
				if of, timed := rooms.settings.Enclave.StateTimeout(state); !timed || of != timeout.after {
					t.Fatalf("state %v times out after %v, want %v", state, of, timeout.after)
				}
			}
			world.clock.AdvanceTo(started.Add(timeout.after - time.Millisecond))
			if err := rooms.rooms.ReviewRooms(ctx); err != nil {
				t.Fatalf("review just before the timeout: %v", err)
			}
			for _, state := range timeout.states {
				rooms.requireRoom(ctx, standing[state], state, false)
			}
			world.clock.AdvanceTo(started.Add(timeout.after))
			refused := rooms.rooms.ReviewRooms(ctx)
			if (refused != nil) != (failed == 0) {
				t.Fatalf("the review at %v answered %v", timeout.after, refused)
			}
			if err := rooms.rooms.ReviewRooms(ctx); err != nil {
				t.Fatalf("review after the refused delete: %v", err)
			}
			for _, state := range timeout.states {
				row := rooms.requireRoom(ctx, standing[state], protocol.EnclaveState_ENCLAVE_STATE_FAILED, true)
				if row.StateCause != computeservice.EnclaveCauseTimeout || !row.StateTime.Equal(started.Add(timeout.after)) {
					t.Fatalf("the enclave left in state %v failed as %+v, want its timeout", state, row)
				}
				failed++
			}
			if balance := rooms.balance(ctx); balance.HeldNanoUsd != int64(5-failed)*perHold || balance.BalanceNanoUsd != credit {
				t.Fatalf("after %d timeouts the balance is %+v", failed, balance)
			}
		}
		rooms.meter(ctx)
		world.book(ctx, networkId, 0)
		if charges := world.chargesByOperation(ctx, owner); len(charges) != 0 {
			t.Fatalf("launches that never ran were charged: %+v", charges)
		}
	})
}

// An interval's report delivered again by a new broker, after Redis lost the network's projection, books the one charge
// the first report made; so does the interval that was open when the projection was lost.
func TestComputeEnclaveIntervalChargedOnce(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "enclave-interval", 1, nil)
		owner := network.Owner()
		networkId := owner.Sidecar().Identity().NetworkId
		const credit = 10 * computeLedgerCredit
		world.paidLot(ctx, networkId, credit)
		interval := world.settings.EnclaveInterval
		world.clock.AdvanceTo(world.clock.Now().Truncate(interval).Add(interval))
		rooms := newPayEnclaves(world, owner, computeEnclaveHourNanoUsd)
		running := rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
		perInterval := int64(computeEnclaveHourNanoUsd) * int64(interval) / int64(time.Hour)

		// The first interval ends and is reported; the second is held when the projection is lost.
		world.clock.AdvanceTo(running.StateTime.Add(interval + time.Minute))
		rooms.meter(ctx)
		if balance := rooms.balance(ctx); balance.HeldNanoUsd != perInterval {
			t.Fatalf("the second interval holds %+v, want %d", balance, perInterval)
		}
		if err := world.clearLedgerProjection(ctx, network); err != nil {
			t.Fatalf("lose the network's projection: %v", err)
		}
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || projection.Present {
			t.Fatalf("the projection after its loss: %+v, %v", projection, err)
		}
		rooms.replaceBroker(ctx)
		rooms.meter(ctx)
		if rebuilt, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkId, world.inferenceBudgets); err != nil {
			t.Fatalf("rebuild the projection: %t, %v", rebuilt, err)
		}
		projection, err = computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || !projection.Present || projection.UnsettledNanoUsd != perInterval || projection.HoldsNanoUsd != perInterval {
			t.Fatalf("the rebuilt projection: %+v, %v, want one interval settled and one held", projection, err)
		}
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)

		// The room stops halfway through the second interval, which is reported twice too.
		stopAt := running.StateTime.Add(interval + interval/2)
		world.clock.AdvanceTo(stopAt)
		if stopped, err := rooms.rooms.Stop(ctx, running.Ref); err != nil || !stopped.VmGone {
			t.Fatalf("stop the enclave: %+v, %v", stopped, err)
		}
		world.clock.AdvanceTo(running.StateTime.Add(2 * interval))
		rooms.meter(ctx)
		if err := world.clearLedgerProjection(ctx, network); err != nil {
			t.Fatalf("lose the network's projection again: %v", err)
		}
		rooms.replaceBroker(ctx)
		rooms.meter(ctx)
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)

		charges := world.chargesByOperation(ctx, owner)
		if len(charges) != 2 {
			t.Fatalf("two intervals made %d charges: %+v", len(charges), charges)
		}
		for index, want := range []int64{perInterval, perInterval / 2} {
			key, start, err := computeledger.ComputeOpKeyForInterval(world.settings, running.Ref.EnclaveId, 1, running.StateTime.Add(time.Duration(index)*interval))
			if err != nil {
				t.Fatal(err)
			}
			charge := charges[key]
			if charge == nil || charge.Kind != sidecar.ComputeChargeKindEnclaveRun || charge.AmountNanoUsd != want ||
				charge.EnclaveId == nil || *charge.EnclaveId != running.Ref.EnclaveId || !charge.StartTime.Equal(start) {
				t.Fatalf("interval %d's charge: %+v, want %d", index+1, charge, want)
			}
		}
		if balance := rooms.balance(ctx); balance.BalanceNanoUsd != credit-perInterval-perInterval/2 || balance.HeldNanoUsd != 0 {
			t.Fatalf("the balance after both intervals: %+v", balance)
		}
	})
}

// One enclave a sponsor's keeper answers for: the incarnation its settings file holds, and the next it started.
type computeEnclaveKept struct {
	rooms  *payEnclaves
	keeper *sidecar.EnclaveKeeper
	record *computeservice.EnclaveRecord
	next   *computeservice.EnclaveRecord
}

// The sponsor's own settings file and keeper over an enclave that runs. What the keeper observes is the broker's row,
// the provider's room and the wallet the device reads; the room's admission counts as revoked once its room is gone.
func (self *payEnclaves) keep(ctx context.Context, name string, record *computeservice.EnclaveRecord, bootstrap []byte) *computeEnclaveKept {
	t := self.world.t
	t.Helper()
	sponsor := self.device.Sidecar()
	store, err := sponsor.EnclaveSettingsStore()
	if err != nil {
		t.Fatalf("open the sponsor's enclave settings: %v", err)
	}
	owner := sponsor.Identity().SidecarId
	state := func(room *computeservice.EnclaveRecord, bootstrap []byte) *sidecar.EnclaveProvisionState {
		guest := sidecar.NewId()
		return &sidecar.EnclaveProvisionState{Incarnation: room.Ref.Incarnation, Step: sidecar.EnclaveStepRunning, Tries: 1,
			SidecarId: &guest, Bootstrap: bootstrap, StepMs: room.StateTime.UnixMilli()}
	}
	read, err := store.Read(ctx, record.Ref.EnclaveId)
	if err != nil {
		t.Fatalf("read %s's settings: %v", name, err)
	}
	file := &sidecar.EnclaveSettingsFile{Version: 1, EnclaveId: record.Ref.EnclaveId, Name: name, Role: "agents", Shape: payRoomShape,
		Provider: sidecar.EnclaveProviderCathedral, Egress: "auto", Keeper: &owner,
		Incarnations: []*sidecar.EnclaveProvisionState{state(record, bootstrap)}}
	written, err := store.Write(ctx, read, file)
	if err != nil {
		t.Fatalf("write %s's settings: %v", name, err)
	}
	kept := &computeEnclaveKept{rooms: self, record: record}
	kept.keeper = &sidecar.EnclaveKeeper{Store: store, Clock: self.world.clock}
	kept.keeper.Observe = func(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
		row, err := self.store.Read(ctx, computeservice.EnclaveIncarnation{
			NetworkId: record.Ref.NetworkId, EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
		})
		if err != nil {
			return nil, err
		}
		cut, err := self.store.BalanceStopTime(ctx, row.Ref)
		if err != nil {
			return nil, err
		}
		reason := sidecar.EnclaveStopRecord{Cause: sidecar.EnclaveStopPerson}
		if !cut.IsZero() {
			reason.Cause = sidecar.EnclaveStopBalance
		}
		balance, err := self.world.client(self.device).Balance(ctx)
		if err != nil {
			return nil, err
		}
		return &sidecar.EnclaveKeeperObservation{View: &protocol.EnclaveView{
			EnclaveId: row.Ref.EnclaveId.Bytes(), Incarnation: row.Ref.Incarnation, Role: row.Role, Provider: string(row.Provider),
			Shape: row.ShapeId, State: row.State, BootstrapSha256: row.BootstrapSha256[:], PricePerHour: uint64(row.PricePerHourNanoUsd),
		}, Stop: reason, PinnedHost: true, Revoked: row.VmGone, BalanceReady: balance.State.CanPay() && 0 < balance.AvailableNanoUsd}, nil
	}
	kept.keeper.StartNext = func(ctx context.Context, target sidecar.EnclaveLifecycleTarget, makeBeforeBreak bool) error {
		if makeBeforeBreak || kept.next != nil || target.EnclaveId != record.Ref.EnclaveId || target.Incarnation != record.Ref.Incarnation {
			return sidecar.ErrEnclaveSettingsConflict
		}
		next := record.Ref
		next.Incarnation++
		request, err := self.request(next, record.Role, false)
		if err != nil {
			return err
		}
		created, err := self.rooms.Start(ctx, request)
		if err != nil {
			return err
		}
		kept.next = self.ready(ctx, created)
		file.Incarnations = append(file.Incarnations, state(kept.next, request.Spec.Bootstrap))
		_, err = store.Write(ctx, written, file)
		return err
	}
	return kept
}

// Runs the account review until its last page.
func (self *computeLedgerWorld) reviewSuspensions(ctx context.Context) {
	self.t.Helper()
	job := work.RegisteredJob(work.ComputeJobSuspend)
	if job == nil {
		self.t.Fatal("the account review is missing from the work registry")
	}
	for arg := []byte(nil); ; {
		next, err := job.Run(ctx, arg)
		if err != nil {
			self.t.Fatalf("review the accounts: %v", err)
		}
		if len(next) == 0 {
			return
		}
		arg = next
	}
}

// An account below zero past its grace is suspended: both agents' enclaves stop and the indexer, whose month is
// reserved, runs on. The keepers start nothing until a top-up, and then only what the suspension stopped, each as its
// next incarnation; the enclave its person had stopped stays stopped.
func TestComputeEnclaveSuspensionAndTopUp(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "enclave-suspension", 1, nil)
		owner := network.Owner()
		networkId := owner.Sidecar().Identity().NetworkId
		// the keeper's settings files live in the sponsor's own vault
		if _, err := owner.EvsClient(); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatalf("create the sponsor's vault: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
		const credit = 10 * computeLedgerCredit
		world.paidLot(ctx, networkId, credit)
		interval := world.settings.EnclaveInterval
		world.clock.AdvanceTo(world.clock.Now().Truncate(interval).Add(interval))
		// the worker's review reads the running rooms' rates, which set how far below zero the account's grace reaches
		controller.InstallComputeEnclaveWallet()
		rooms := newPayEnclaves(world, owner, computeEnclaveHourNanoUsd)
		limits := *rooms.settings.Enclave.Tiers.Community
		limits.EnclaveMaxCount = 4
		rooms.settings.Enclave.Tiers.Community = &limits
		rooms.replaceBroker(ctx)

		indexer := rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, true)
		agents := []*computeEnclaveKept{}
		for _, name := range []string{"builder", "reviewer", "archivist"} {
			ref := computeservice.EnclaveIncarnation{NetworkId: networkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
			request, err := rooms.request(ref, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
			if err != nil {
				t.Fatal(err)
			}
			created, err := rooms.rooms.Create(ctx, request)
			if err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
			agents = append(agents, rooms.keep(ctx, name, rooms.ready(ctx, created), request.Spec.Bootstrap))
		}
		stoppedByPerson, kept := agents[2], agents[:2]
		world.clock.Advance(time.Minute)
		if stopped, err := rooms.rooms.Stop(ctx, stoppedByPerson.record.Ref); err != nil || !stopped.VmGone {
			t.Fatalf("stop the archivist: %+v, %v", stopped, err)
		}
		world.clock.AdvanceTo(indexer.StateTime.Add(interval))
		rooms.meter(ctx)
		world.book(ctx, networkId, 4)

		rooms.spendTo(ctx, rooms.balance(ctx).BalanceNanoUsd, -1)
		world.reviewSuspensions(ctx)
		if balance := rooms.balance(ctx); balance.State != sidecar.ComputeAccountStateGrace {
			t.Fatalf("an account below zero is %s, want its grace", balance.State)
		}
		grace := world.clock.Now()
		until := grace.Add(world.settings.GraceMaxAge)
		for now := grace.Add(interval); !now.After(until); now = now.Add(interval) {
			for _, agent := range kept {
				rooms.requireRoom(ctx, agent.record.Ref, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false)
			}
			world.clock.AdvanceTo(now)
			rooms.meter(ctx)
			world.book(ctx, networkId, 3)
		}
		world.reviewSuspensions(ctx)
		if balance := rooms.balance(ctx); balance.State != sidecar.ComputeAccountStateSuspended {
			t.Fatalf("an account past its grace is %s, want suspended", balance.State)
		}
		rooms.meter(ctx)
		if err := rooms.rooms.ReconcileBalanceStops(ctx); err != nil {
			t.Fatalf("stop the suspended account's enclaves: %v", err)
		}
		for _, agent := range kept {
			rooms.requireRoom(ctx, agent.record.Ref, protocol.EnclaveState_ENCLAVE_STATE_STOPPED, true)
			window, err := rooms.store.ReadRunWindow(ctx, agent.record.Ref)
			if err != nil || window == nil || window.RunningUntil.Before(until) {
				t.Fatalf("the suspension closed the run at %+v, %v, want from %v", window, err, until)
			}
			card, err := agent.keeper.Housekeep(ctx, agent.record.Ref.EnclaveId)
			if err != nil || card == nil || card.Restart || agent.next != nil || card.Stop.Cause != sidecar.EnclaveStopBalance {
				t.Fatalf("the keeper of a suspended enclave answered %+v, %v", card, err)
			}
		}
		if running := rooms.requireRoom(ctx, indexer.Ref, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false); running.VmId != indexer.VmId ||
			!running.StateTime.Equal(indexer.StateTime) {
			t.Fatalf("the suspension replaced the indexer: %+v", running)
		}

		credited, err := computeledger.ComputeCreditLot(world.env, ctx, world.settings, &computeledger.ComputeCreditRequest{
			NetworkId: networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketGooglePlay,
			MarketRef: "integration-top-up-" + networkId.String(), AmountNanoUsd: credit,
		})
		if err != nil || !credited.Credited {
			t.Fatalf("top up: %+v, %v", credited, err)
		}
		world.reviewSuspensions(ctx)
		if balance := rooms.balance(ctx); !balance.State.CanPay() {
			t.Fatalf("a topped-up account is %s", balance.State)
		}
		for _, agent := range kept {
			card, err := agent.keeper.Housekeep(ctx, agent.record.Ref.EnclaveId)
			if err != nil || card == nil || !card.Restart || agent.next == nil {
				t.Fatalf("the keeper after the top-up answered %+v, %v", card, err)
			}
			next := rooms.requireRoom(ctx, agent.next.Ref, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false)
			if next.Ref.EnclaveId != agent.record.Ref.EnclaveId || next.Ref.Incarnation != 2 || next.VmId == agent.record.VmId {
				t.Fatalf("the keeper started %+v, want the enclave's second incarnation in a new room", next)
			}
		}
		card, err := stoppedByPerson.keeper.Housekeep(ctx, stoppedByPerson.record.Ref.EnclaveId)
		if err != nil || card == nil || card.Restart || stoppedByPerson.next != nil || card.Stop.Cause != sidecar.EnclaveStopPerson {
			t.Fatalf("the keeper of an enclave its person stopped answered %+v, %v", card, err)
		}
		rooms.requireRoom(ctx, stoppedByPerson.record.Ref, protocol.EnclaveState_ENCLAVE_STATE_STOPPED, true)
		rooms.requireRoom(ctx, indexer.Ref, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false)
	})
}
