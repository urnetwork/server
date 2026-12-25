//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M14-03's concurrency: several sponsors' creates and stops arrive at two brokers at once, over one database, one
// Redis and one synthetic provider, and a broker loses an enclave's lease in the middle of an interval.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
)

// Two brokers that serve the same sponsors.
type computeEnclaveBrokers struct {
	world    *computeLedgerWorld
	sponsors map[sidecar.Id]*payEnclaves
	brokers  []*computeservice.EnclaveOrchestrator
}

// Gives every sponsor's requests the first sponsor's provider and settings, and starts the brokers.
func newComputeEnclaveBrokers(world *computeLedgerWorld, networks []*WorldNetwork, count int) *computeEnclaveBrokers {
	world.t.Helper()
	self := &computeEnclaveBrokers{world: world, sponsors: map[sidecar.Id]*payEnclaves{}}
	first := newPayEnclaves(world, networks[0].Owner(), computeEnclaveHourNanoUsd)
	redis, err := world.env.Redis()
	if err != nil {
		world.t.Fatal(err)
	}
	for range count {
		hold, err := computeservice.NewEnclaveFirstIntervalAccounting(world.env, world.settings, self.attribution)
		if err != nil {
			world.t.Fatal(err)
		}
		broker, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
			Env: world.env, Redis: redis, Provider: first.provider.Provider(), Clock: world.clock, FirstHold: hold, Settings: first.settings,
		})
		if err != nil {
			world.t.Fatal(err)
		}
		self.brokers = append(self.brokers, broker)
	}
	for _, network := range networks {
		sponsor := *first
		sponsor.device, sponsor.rooms = network.Owner(), self.brokers[0]
		self.sponsors[sidecar.Id(network.NetworkId)] = &sponsor
	}
	return self
}

// Each network's enclave is charged to its own sponsor.
func (self *computeEnclaveBrokers) attribution(ctx context.Context, ref computeservice.EnclaveIncarnation, at time.Time) (computeledger.ComputeEnclaveChargeSource, error) {
	sponsor := self.sponsors[ref.NetworkId]
	if sponsor == nil {
		return computeledger.ComputeEnclaveChargeSource{}, computeservice.ErrEnclaveConflict
	}
	return sponsor.attribution(ctx, ref, at)
}

// A meter of one broker. during, where given, runs while the broker holds the lease of the enclave it reads rates for.
func (self *computeEnclaveBrokers) meter(broker *computeservice.EnclaveOrchestrator, during func(enclaveId sidecar.Id)) *computeservice.EnclaveIntervalMeter {
	self.world.t.Helper()
	store := computeservice.NewEnclaveStore(self.world.env)
	meter, err := computeservice.NewEnclaveIntervalMeter(&computeservice.EnclaveIntervalMeterArgs{
		Rooms: broker, Budgets: self.world.inferenceBudgets, BalanceStopTime: store.BalanceStopTime,
		ScheduleBalanceStop: store.ScheduleBalanceStop, ReconcileBalanceStops: broker.ReconcileBalanceStops,
		PinnedRates: func(ctx context.Context, row computeledger.ComputeEnclaveChargeSource, at time.Time) (int64, int64, error) {
			sponsor := self.sponsors[row.NetworkId]
			if sponsor == nil {
				return 0, 0, computeservice.ErrEnclaveConflict
			}
			if during != nil {
				during(row.EnclaveId)
			}
			return sponsor.rates(ctx, row, at)
		},
	})
	if err != nil {
		self.world.t.Fatal(err)
	}
	return meter
}

// Sends run to every broker for every enclave at once. A broker that finds an enclave leased by another may refuse.
func (self *computeEnclaveBrokers) atOnce(refs []computeservice.EnclaveIncarnation, run func(*computeservice.EnclaveOrchestrator, computeservice.EnclaveIncarnation) error) error {
	var group sync.WaitGroup
	start := make(chan struct{})
	failures := make([]error, len(refs)*len(self.brokers))
	answered := make([]bool, len(failures))
	for index, ref := range refs {
		for offset, broker := range self.brokers {
			group.Go(func() {
				<-start
				slot := index*len(self.brokers) + offset
				err := run(broker, ref)
				answered[slot] = err == nil
				if err != nil && !errors.Is(err, computeservice.ErrEnclaveLease) {
					failures[slot] = fmt.Errorf("enclave %d at broker %d: %w", index+1, offset+1, err)
				}
			})
		}
	}
	close(start)
	group.Wait()
	for index := range refs {
		served := false
		for offset := range self.brokers {
			served = served || answered[index*len(self.brokers)+offset]
		}
		if !served {
			failures = append(failures, fmt.Errorf("no broker served enclave %d", index+1))
		}
	}
	return errors.Join(failures...)
}

// How often the provider's method was called for a room.
func (self *computeEnclaveBrokers) providerCalls(method string) map[string]int {
	calls := map[string]int{}
	for _, sponsor := range self.sponsors {
		for _, call := range sponsor.provider.Calls() {
			if call.Method == method && call.Err == nil {
				calls[call.VmId]++
			}
		}
		break
	}
	return calls
}

// Every create and every stop arrives at both brokers at once. Each incarnation gets one room, one destruction and one
// charge an interval, though one broker's lease moves to the other while it is metering.
func TestComputeEnclaveConcurrency(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		const sponsorCount, enclaveCount = 3, 2
		const credit = 10 * computeLedgerCredit
		networks := []*WorldNetwork{}
		networkIds := []sidecar.Id{}
		for index := range sponsorCount {
			network := world.addNetwork(ctx, fmt.Sprintf("enclave-sponsor-%d", index+1), 1, nil)
			networks = append(networks, network)
			networkIds = append(networkIds, sidecar.Id(network.NetworkId))
			world.paidLot(ctx, sidecar.Id(network.NetworkId), credit)
		}
		interval := world.settings.EnclaveInterval
		started := world.clock.Now().Truncate(interval).Add(interval)
		world.clock.AdvanceTo(started)
		brokers := newComputeEnclaveBrokers(world, networks, 2)

		refs := []computeservice.EnclaveIncarnation{}
		requests := map[computeservice.EnclaveIncarnation]*computeservice.EnclaveLaunchRequest{}
		for _, networkId := range networkIds {
			for range enclaveCount {
				ref := computeservice.EnclaveIncarnation{NetworkId: networkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
				request, err := brokers.sponsors[networkId].request(ref, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
				if err != nil {
					t.Fatal(err)
				}
				refs, requests[ref] = append(refs, ref), request
			}
		}
		if err := brokers.atOnce(refs, func(broker *computeservice.EnclaveOrchestrator, ref computeservice.EnclaveIncarnation) error {
			_, err := broker.Create(ctx, requests[ref])
			return err
		}); err != nil {
			t.Fatalf("create at both brokers: %v", err)
		}
		creates := brokers.providerCalls("create")
		if len(creates) != len(refs) {
			t.Fatalf("%d launches made rooms %v, want one each", len(refs), creates)
		}
		for _, ref := range refs {
			sponsor := brokers.sponsors[ref.NetworkId]
			created := sponsor.requireRoom(ctx, ref, protocol.EnclaveState_ENCLAVE_STATE_CREATING, false)
			if creates[created.VmId] != 1 {
				t.Fatalf("an incarnation's room was asked for %d times", creates[created.VmId])
			}
			sponsor.ready(ctx, created)
		}

		// While the first broker meters its first enclave, Redis loses that lease and the second broker meters everything.
		world.clock.AdvanceTo(started.Add(interval))
		redis, err := world.env.Redis()
		if err != nil {
			t.Fatal(err)
		}
		second := brokers.meter(brokers.brokers[1], nil)
		var moved sidecar.Id
		var movedErr error
		first := brokers.meter(brokers.brokers[0], func(enclaveId sidecar.Id) {
			if moved != (sidecar.Id{}) {
				return
			}
			moved = enclaveId
			movedErr = errors.Join(redis.Delete(ctx, []string{computeservice.ComputeEnclaveRedisKey(enclaveId) + ":lease"}), second.Run(ctx))
		})
		if err := first.Run(ctx); !errors.Is(err, computeservice.ErrEnclaveLease) || moved == (sidecar.Id{}) || movedErr != nil {
			t.Fatalf("the broker that lost a lease answered %v; the one that took it over %v", err, movedErr)
		}
		if err := first.Run(ctx); err != nil {
			t.Fatalf("the first broker's next pass: %v", err)
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != len(refs) {
			t.Fatalf("the first interval booked %d charges, want %d", booked, len(refs))
		}

		stopAt := started.Add(interval + interval/2)
		world.clock.AdvanceTo(stopAt)
		if err := brokers.atOnce(refs, func(broker *computeservice.EnclaveOrchestrator, ref computeservice.EnclaveIncarnation) error {
			_, err := broker.Stop(ctx, ref)
			return err
		}); err != nil {
			t.Fatalf("stop at both brokers: %v", err)
		}
		deletes := brokers.providerCalls("delete")
		for _, ref := range refs {
			sponsor := brokers.sponsors[ref.NetworkId]
			stopped := sponsor.requireRoom(ctx, ref, protocol.EnclaveState_ENCLAVE_STATE_STOPPED, true)
			if deletes[stopped.VmId] != 1 {
				t.Fatalf("a stopped enclave's room was deleted %d times", deletes[stopped.VmId])
			}
			window, err := sponsor.store.ReadRunWindow(ctx, ref)
			if err != nil || !window.RunningFrom.Equal(started) || !window.RunningUntil.Equal(stopAt) {
				t.Fatalf("the run window is %+v, %v, want %v to %v", window, err, started, stopAt)
			}
		}

		// Both brokers meter the last, half interval at once.
		world.clock.AdvanceTo(started.Add(2 * interval))
		passes := make(chan error, 2)
		for _, meter := range []*computeservice.EnclaveIntervalMeter{first, second} {
			go func() { passes <- meter.Run(ctx) }()
		}
		for range cap(passes) {
			// an enclave the other broker holds, or whose row it just settled, waits for the next pass
			if err := <-passes; err != nil && !errors.Is(err, computeservice.ErrEnclaveLease) && !errors.Is(err, computeservice.ErrEnclaveMeterPending) {
				t.Fatalf("meter at both brokers: %v", err)
			}
		}
		if err := errors.Join(first.Run(ctx), second.Run(ctx)); err != nil {
			t.Fatalf("meter again: %v", err)
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != len(refs) {
			t.Fatalf("the last interval booked %d charges, want %d", booked, len(refs))
		}
		perInterval := int64(computeEnclaveHourNanoUsd) * int64(interval) / int64(time.Hour)
		for _, networkId := range networkIds {
			sponsor := brokers.sponsors[networkId]
			charges := world.chargesByOperation(ctx, sponsor.device)
			amounts := map[sidecar.Id]int64{}
			for _, charge := range charges {
				if charge.Kind != sidecar.ComputeChargeKindEnclaveRun || charge.EnclaveId == nil {
					t.Fatalf("a sponsor's charge is %+v, want an enclave's run", charge)
				}
				amounts[*charge.EnclaveId] += charge.AmountNanoUsd
			}
			if len(charges) != 2*enclaveCount || len(amounts) != enclaveCount {
				t.Fatalf("a sponsor's %d enclaves have %d charges, want two each: %+v", len(amounts), len(charges), charges)
			}
			for _, amount := range amounts {
				if amount != perInterval+perInterval/2 {
					t.Fatalf("an enclave was charged %d, want %d", amount, perInterval+perInterval/2)
				}
			}
			if balance := sponsor.balance(ctx); balance.BalanceNanoUsd != credit-enclaveCount*(perInterval+perInterval/2) || balance.HeldNanoUsd != 0 {
				t.Fatalf("a sponsor's balance after its enclaves: %+v", balance)
			}
		}
	})
}
