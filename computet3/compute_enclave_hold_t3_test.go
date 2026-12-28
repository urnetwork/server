//go:build sidecar_pending

package computet3

import (
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// An operator's hold in the middle of a run (DESIGN-COMPUTE §17.2, §11.11; owner decision 1456), on the private stores:
// the held network's agents' computers are stopped, the one that runs and the one still starting, by the Stop a person
// has, so their enclaves stay and none of them starts by itself. Its search and mail computer and another network's
// computer run on. When the hold ends nothing starts, the person starts theirs again, and it is left alone.
func TestComputeEnclaveHoldStopsAHeldNetworksRoomsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		registerComputeT3AbuseHoldListener()
		other, fixture := newComputeT3Enclave(t3, 1_000_000), newComputeT3Enclave(t3, 1_000_000)
		// both networks' rooms are on one provider, as in a deployment
		fixture.provider = other.provider
		fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
		// a tier that may have three computers at once
		launch := func(of *computeT3Enclave, role protocol.EnclaveRole) *computeservice.EnclaveLaunchRequest {
			request, reserve := of.launch(), false
			request.Tier, request.ReserveMonth, request.Role = "pro", &reserve, role
			request.Spec = of.launchSpec(computeT3EnclaveRef(request), request.SidecarId, role)
			of.approveLaunch(request)
			return request
		}
		agents := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
		others := other.launchWalletRequest(launch(other, agents))
		indexer := fixture.launchWalletRequest(launch(fixture, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER))
		running := fixture.launchWalletRequest(launch(fixture, agents))
		created, err := fixture.orchestrator.Create(t3.ctx, launch(fixture, agents))
		if err != nil {
			t3.t.Fatal(err)
		}
		starting := created.Ref

		pass := func() int {
			t3.t.Helper()
			_, before := fixture.provider.counts()
			if err := fixture.orchestrator.ReconcileHoldStops(t3.ctx); err != nil {
				t3.t.Fatal(err)
			}
			_, after := fixture.provider.counts()
			return after - before
		}
		read := func(ref computeservice.EnclaveIncarnation) *computeservice.EnclaveRecord {
			t3.t.Helper()
			row, err := fixture.store.Read(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			return row
		}
		act := func(run bool) {
			t3.t.Helper()
			request := &sidecarcontroller.ComputeAbuseHoldRequest{NetworkId: operator.Id(fixture.networkId), Reason: model.ComputeAbuseHoldReasonMining, StaffId: operator.Id(sidecar.NewId())}
			do := sidecarcontroller.ComputeAbuseHoldSuspend
			if run {
				do = sidecarcontroller.ComputeAbuseHoldResume
			}
			if answer := computeT3AbuseHoldAct(t3, do, request); !answer.Changed {
				t3.t.Fatalf("the act changed nothing: %+v", answer)
			}
		}
		// what api's listener answers the operator, with a short wait
		stopped := computeservice.NewEnclaveHoldWait(&computeservice.EnclaveHoldWaitSettings{Timeout: 50 * time.Millisecond, PollInterval: 10 * time.Millisecond})

		if deletes := pass(); deletes != 0 {
			t3.t.Fatalf("%d rooms were stopped before the hold", deletes)
		}
		act(false)
		if err := stopped.Held(t3.env, t3.ctx, operator.Id(fixture.networkId)); !errors.Is(err, computeservice.ErrEnclaveHoldWait) {
			t3.t.Fatalf("before the block's pass the operator is told %v", err)
		}
		if deletes := pass(); deletes != 2 {
			t3.t.Fatalf("the hold stopped %d rooms, want 2", deletes)
		}
		if err := stopped.Held(t3.env, t3.ctx, operator.Id(fixture.networkId)); err != nil {
			t3.t.Fatalf("after the block's pass the operator is told %v", err)
		}
		for _, ref := range []computeservice.EnclaveIncarnation{running, starting} {
			row := read(ref)
			if row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !row.VmGone || !row.RemovedTime.IsZero() || row.StateCause != computeservice.EnclaveCauseNone {
				t3.t.Fatalf("a held network's computer: %+v", row)
			}
			if count := t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id = $1 AND balance_restart`, ref.EnclaveId); count != 0 {
				t3.t.Fatal("a keeper may start a computer the hold stopped")
			}
		}
		for _, ref := range []computeservice.EnclaveIncarnation{indexer, others} {
			if row := read(ref); row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING || row.VmGone {
				t3.t.Fatalf("a computer the hold leaves alone: %+v", row)
			}
		}
		if deletes := pass(); deletes != 0 {
			t3.t.Fatalf("a second pass stopped %d rooms", deletes)
		}

		act(true)
		if deletes := pass(); deletes != 0 || read(running).State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
			t3.t.Fatalf("the end of the hold touched the rooms: %d deletes", deletes)
		}
		request := launch(fixture, agents)
		next := running
		next.Incarnation = 2
		request.Spec = fixture.launchSpec(next, request.SidecarId, request.Role)
		fixture.approveLaunch(request)
		if row, err := fixture.orchestrator.Start(t3.ctx, request); err != nil || row.Ref != next || row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("the person's start after the hold: %+v, %v", row, err)
		}
		if deletes := pass(); deletes != 0 || read(next).State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatal("a computer started after the hold was stopped")
		}
	})
}
