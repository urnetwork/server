//go:build sidecar_pending

package computet3

// What the broker's store holds an indexer enclave's start to on the private PostgreSQL and Redis (DESIGN-COMPUTE §11.10):
// one a network at a time, also when two starts race; and what it holds every enclave's start to, a place for one more
// connected device (owner decision 1515).

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// An approved launch of role in a tier with room for five computers: a new enclave, or after's next incarnation.
func (self *computeT3Enclave) launchRole(role protocol.EnclaveRole, after *computeservice.EnclaveIncarnation) *computeservice.EnclaveLaunchRequest {
	self.t3.t.Helper()
	request, reserve := self.launch(), false
	ref := computeT3EnclaveRef(request)
	if after != nil {
		ref = *after
		ref.Incarnation++
	}
	request.Tier, request.ReserveMonth, request.Role = "pro", &reserve, role
	request.Spec = self.launchSpec(ref, request.SidecarId, role)
	self.approveLaunch(request)
	return request
}

func (self *computeT3Enclave) stop(ref computeservice.EnclaveIncarnation) {
	self.t3.t.Helper()
	if row, err := self.orchestrator.Stop(self.t3.ctx, ref); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !row.VmGone {
		self.t3.t.Fatalf("stop: %+v, %v", row, err)
	}
}

// Requires run to end with want and to leave no row, no room and no hold.
func (self *computeT3Enclave) startRefused(what string, want error, run func() (*computeservice.EnclaveRecord, error)) {
	t3 := self.t3
	t3.t.Helper()
	count := func() [3]int64 {
		creates, _ := self.provider.counts()
		return [3]int64{t3.queryInt("SELECT count(*) FROM compute_enclave WHERE network_id = $1", self.networkId), int64(creates), self.read().HoldsNanoUsd}
	}
	before := count()
	if row, err := run(); !errors.Is(err, want) {
		t3.t.Fatalf("%s: %+v, %v, want %v", what, row, err, want)
	}
	if after := count(); after != before {
		t3.t.Fatalf("%s left rows, rooms and holds %v, before it %v", what, after, before)
	}
}

func TestComputeEnclaveOneIndexerOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, other := newComputeT3Enclave(t3, 1_000_000), newComputeT3Enclave(t3, 1_000_000)
		indexer, agents := protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
		create := func(request *computeservice.EnclaveLaunchRequest) func() (*computeservice.EnclaveRecord, error) {
			return func() (*computeservice.EnclaveRecord, error) { return fixture.orchestrator.Create(t3.ctx, request) }
		}
		start := func(request *computeservice.EnclaveLaunchRequest) func() (*computeservice.EnclaveRecord, error) {
			return func() (*computeservice.EnclaveRecord, error) { return fixture.orchestrator.Start(t3.ctx, request) }
		}
		firstRequest := fixture.launchRole(indexer, nil)
		first := fixture.launchWalletRequest(firstRequest)
		// another role and another network aren't in its way, and its own replay is no second one
		fixture.launchWalletRequest(fixture.launchRole(agents, nil))
		other.launchWalletRequest(other.launchRole(indexer, nil))
		if row, err := create(firstRequest)(); err != nil || row.Ref != first {
			t3.t.Fatalf("the replay: %+v, %v", row, err)
		}
		fixture.startRefused("a second indexer beside a running one", computeservice.ErrEnclaveLimit, create(fixture.launchRole(indexer, nil)))

		fixture.stop(first)
		second := fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
		fixture.startRefused("the first one's next incarnation beside the second", computeservice.ErrEnclaveLimit, start(fixture.launchRole(indexer, &first)))
		fixture.stop(second)
		row, err := start(fixture.launchRole(indexer, &first))()
		if err != nil || row.Ref.Incarnation != 2 || row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("the first one's next incarnation: %+v, %v", row, err)
		}

		// one that failed while its room may still be there stands in the way until the room is gone
		t3.mustExec("UPDATE compute_enclave SET state = $2 WHERE enclave_id = $1 AND incarnation = 2", first.EnclaveId, int16(protocol.EnclaveState_ENCLAVE_STATE_FAILED))
		fixture.startRefused("a second indexer beside a failed one's room", computeservice.ErrEnclaveLimit, create(fixture.launchRole(indexer, nil)))
		t3.mustExec("UPDATE compute_enclave SET vm_gone = true WHERE enclave_id = $1 AND incarnation = 2", first.EnclaveId)
		if _, err := create(fixture.launchRole(indexer, nil))(); err != nil {
			t3.t.Fatal(err)
		}
	})
}

func TestComputeEnclaveOneIndexerRaceOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 1_000_000)
		won, refusals := fixture.race(4, func() *computeservice.EnclaveLaunchRequest {
			return fixture.launchRole(protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, nil)
		}, fixture.orchestrator)
		for _, err := range refusals {
			if !errors.Is(err, computeservice.ErrEnclaveLimit) {
				t3.t.Fatalf("a losing start: %v", err)
			}
		}
		if creates, _ := fixture.provider.counts(); won != 1 || creates != 1 {
			t3.t.Fatalf("%d indexer enclaves started and %d rooms were made", won, creates)
		}
	})
}

// Creates count enclaves at once: how many started, and why the others didn't.
func (self *computeT3Enclave) race(count int, launch func() *computeservice.EnclaveLaunchRequest, orchestrator *computeservice.EnclaveOrchestrator) (won int, refusals []error) {
	self.t3.t.Helper()
	errs, begin := make(chan error, count), make(chan struct{})
	for range count {
		request := launch()
		go func() {
			<-begin
			_, err := orchestrator.Create(self.t3.ctx, request)
			errs <- err
		}()
	}
	close(begin)
	for range count {
		if err := <-errs; err != nil {
			refusals = append(refusals, err)
		} else {
			won++
		}
	}
	return won, refusals
}

// The devices a network has connected as the host counts them, with what a test does while they are read.
type computeT3Devices struct {
	stateLock sync.Mutex
	room      *computeservice.ComputeDeviceRoom
	err       error
	reading   func()
}

func (self *computeT3Devices) read(ctx context.Context, networkId sidecar.Id, without []sidecar.Id) (*computeservice.ComputeDeviceRoom, error) {
	self.stateLock.Lock()
	room, err, reading := self.room, self.err, self.reading
	self.reading = nil
	self.stateLock.Unlock()
	if reading != nil {
		reading()
	}
	return room, err
}

func (self *computeT3Devices) set(limit int64, connected int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.room = &computeservice.ComputeDeviceRoom{Limit: limit, Connected: connected, Upgrade: true}
}

func TestComputeEnclaveDeviceRoomOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, devices := newComputeT3Enclave(t3, 1_000_000), &computeT3Devices{}
		orchestrator, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
			Env: t3.env, Redis: t3.redis, Provider: fixture.provider, FirstHold: fixture.accounting, Settings: fixture.enclaveSettings, ChainStop: fixture,
			DeviceRoom: devices.read,
		})
		if err != nil {
			t3.t.Fatal(err)
		}
		fixture.orchestrator = orchestrator
		agents := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
		refused := func(what string, used int64, run func(context.Context, *computeservice.EnclaveLaunchRequest) (*computeservice.EnclaveRecord, error), request *computeservice.EnclaveLaunchRequest) {
			t3.t.Helper()
			var limit *computeservice.EnclaveDeviceLimitError
			fixture.startRefused(what, nil, func() (*computeservice.EnclaveRecord, error) {
				_, err := run(t3.ctx, request)
				if !errors.As(err, &limit) {
					t3.t.Fatalf("%s: %v", what, err)
				}
				return nil, nil
			})
			if limit.Limit != devices.room.Limit || limit.Used != used || !limit.Upgrade {
				t3.t.Fatalf("%s: %+v, want %d used", what, limit, used)
			}
		}

		// every place is taken, then one is free, which the started room holds before it is a connected device
		devices.set(3, 3)
		refused("a create with no place", 3, orchestrator.Create, fixture.launchRole(agents, nil))
		devices.set(3, 2)
		firstRequest := fixture.launchRole(agents, nil)
		first := fixture.launchWalletRequest(firstRequest)
		devices.set(3, 3)
		if row, err := orchestrator.Create(t3.ctx, firstRequest); err != nil || row.Ref != first {
			t3.t.Fatalf("a replay with no place: %+v, %v", row, err)
		}
		devices.set(4, 3)
		joining, err := orchestrator.Create(t3.ctx, fixture.launchRole(agents, nil))
		if err != nil {
			t3.t.Fatal(err)
		}
		refused("a create beside a room that takes the last place", 4, orchestrator.Create, fixture.launchRole(agents, nil))
		// one that began to run after the devices were read is still counted
		devices.reading = func() {
			for _, state := range []protocol.EnclaveState{
				protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED, protocol.EnclaveState_ENCLAVE_STATE_JOINING,
			} {
				if _, err := orchestrator.Transition(t3.ctx, joining.Ref, state); err != nil {
					t3.t.Error(err)
				}
			}
			_, err := orchestrator.Ready(t3.ctx, &computeservice.ComputeCaller{
				NetworkId: fixture.networkId, SidecarId: joining.SponsorSidecarId, MemberId: fixture.memberId, Consented: true,
			}, computeservice.EnclaveReadinessReport{Ref: joining.Ref, Role: agents, BootstrapSha256: joining.BootstrapSha256,
				Health: sidecar.EnclaveReadiness{HarnessServing: true, CardsTakenOver: true}, HostKeyVerified: true})
			if err != nil {
				t3.t.Error(err)
			}
		}
		refused("a create beside a room that ran meanwhile", 4, orchestrator.Create, fixture.launchRole(agents, nil))
		fixture.stop(joining.Ref)

		// a restart takes the place of the room before it, which may still count for a while; no other start does
		devices.set(3, 3)
		fixture.stop(first)
		refused("a create beside a room that just ended", 3, orchestrator.Create, fixture.launchRole(agents, nil))
		row, err := orchestrator.Start(t3.ctx, fixture.launchRole(agents, &first))
		if err != nil || row.Ref.Incarnation != 2 {
			t3.t.Fatalf("a restart at the limit: %+v, %v", row, err)
		}
		// the second incarnation never joined, so it held no connected device's place
		fixture.stop(row.Ref)
		refused("a restart of a room that never joined", 3, orchestrator.Start, fixture.launchRole(agents, &row.Ref))
		// and once the room before it is gone for longer than a client counts, its place is another's
		t3.mustExec("UPDATE compute_enclave SET state_time = state_time - interval '7 minutes' WHERE enclave_id = $1", joining.Ref.EnclaveId)
		refused("a late restart", 3, orchestrator.Start, fixture.launchRole(agents, &joining.Ref))

		// no limit, no answer, and a count that can't be read
		stop := func(row *computeservice.EnclaveRecord, err error) {
			t3.t.Helper()
			if err != nil {
				t3.t.Fatal(err)
			}
			fixture.stop(row.Ref)
		}
		devices.set(-1, 1000)
		stop(orchestrator.Create(t3.ctx, fixture.launchRole(agents, nil)))
		devices.room = nil
		stop(orchestrator.Create(t3.ctx, fixture.launchRole(agents, nil)))
		devices.set(0, 0)
		devices.err = errors.New("no answer")
		stop(orchestrator.Create(t3.ctx, fixture.launchRole(agents, nil)))
		devices.err = nil
		refused("a network that may connect nothing", 0, orchestrator.Create, fixture.launchRole(agents, nil))
	})
}

func TestComputeEnclaveDeviceRoomRaceOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, devices := newComputeT3Enclave(t3, 1_000_000), &computeT3Devices{}
		devices.set(3, 2)
		orchestrator, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
			Env: t3.env, Redis: t3.redis, Provider: fixture.provider, FirstHold: fixture.accounting, Settings: fixture.enclaveSettings, ChainStop: fixture,
			DeviceRoom: devices.read,
		})
		if err != nil {
			t3.t.Fatal(err)
		}
		won, refusals := fixture.race(4, func() *computeservice.EnclaveLaunchRequest {
			return fixture.launchRole(protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, nil)
		}, orchestrator)
		for _, err := range refusals {
			if limit := (*computeservice.EnclaveDeviceLimitError)(nil); !errors.As(err, &limit) || limit.Used != 3 {
				t3.t.Fatalf("a losing start: %v", err)
			}
		}
		if creates, _ := fixture.provider.counts(); won != 1 || creates != 1 {
			t3.t.Fatalf("%d enclaves took the one place and %d rooms were made", won, creates)
		}
	})
}

// A person's Stop is kept with the row of the indexer's room, also where the seller had already lost it, so no keeper starts
// it again. The balance's own stop is none, and an agents' enclave's row stays as it was.
func TestComputeEnclaveIndexerStopAskedOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 1_000_000)
		asked := func(ref computeservice.EnclaveIncarnation) bool {
			t3.t.Helper()
			return t3.queryInt("SELECT count(*) FROM compute_enclave WHERE enclave_id = $1 AND incarnation = $2 AND stop_asked", ref.EnclaveId, int64(ref.Incarnation)) == 1
		}
		lost := fixture.launchWalletRequest(fixture.launchRole(protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, nil))
		row, err := fixture.store.Read(t3.ctx, lost)
		if err != nil {
			t3.t.Fatal(err)
		}
		if err := fixture.provider.DeleteVm(t3.ctx, row.VmId); err != nil {
			t3.t.Fatal(err)
		}
		if row, err := fixture.orchestrator.Reconcile(t3.ctx, lost); err != nil || row.StateCause != computeservice.EnclaveCauseProviderLost || asked(lost) {
			t3.t.Fatalf("the lost room: %+v, %v", row, err)
		}
		if row, err := fixture.orchestrator.Stop(t3.ctx, lost); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !asked(lost) {
			t3.t.Fatalf("a person's stop of the lost room: %+v, %v", row, err)
		}

		balance := fixture.launchWalletRequest(fixture.launchRole(protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, nil))
		window, err := fixture.store.ReadRunWindow(t3.ctx, balance)
		if err != nil {
			t3.t.Fatal(err)
		}
		if err := fixture.store.ScheduleBalanceStop(t3.ctx, balance, window.RunningFrom); err != nil {
			t3.t.Fatal(err)
		}
		if err := fixture.orchestrator.ReconcileBalanceStops(t3.ctx); err != nil {
			t3.t.Fatal(err)
		}
		if row, err := fixture.store.Read(t3.ctx, balance); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || asked(balance) {
			t3.t.Fatalf("the balance's stop: %+v, %v", row, err)
		}
		if _, err := fixture.orchestrator.Stop(t3.ctx, balance); err != nil || !asked(balance) {
			t3.t.Fatalf("a person's stop after the balance's: %v", err)
		}

		agents := fixture.launchWalletRequest(fixture.launchRole(protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, nil))
		fixture.stop(agents)
		if asked(agents) {
			t3.t.Fatal("an agents' enclave's row holds the mark")
		}
	})
}
