//go:build sidecar_pending && sidecar_testhooks

package computet3

// A keeper's start of the network's indexer enclave (owner decision 1505, DESIGN-COMPUTE §11.10) in the broker's store on
// the private PostgreSQL and Redis: when it is taken, when a person has to ask, and that the network is told of each one
// in the transaction that writes its row.

import (
	"context"
	"errors"
	"sync"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
)

// The restarts the registered notifier was told of, by network, and the error it answers with next.
var computeT3Restarts = struct {
	stateLock sync.Mutex
	told      map[operator.Id][]*controller.ComputeIndexerRestart
	err       error
}{told: map[operator.Id][]*controller.ComputeIndexerRestart{}}

func (self *computeT3Notices) IndexerRestartedInTx(env operator.Env, ctx context.Context, tx operator.DbTx, restart *controller.ComputeIndexerRestart) error {
	// the restart's row is there in the same transaction, and nowhere else yet
	rows, err := tx.Query(ctx, "SELECT 1 FROM compute_enclave WHERE enclave_id = $1 AND incarnation = $2 AND network_id = $3 AND sponsor_sidecar_id = $4 AND create_time = $5 AND keeper_start",
		restart.EnclaveId, restart.Incarnation, restart.NetworkId, restart.SidecarId, restart.Time)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return errors.New("told of a start without its row")
	}
	computeT3Restarts.stateLock.Lock()
	defer computeT3Restarts.stateLock.Unlock()
	if computeT3Restarts.err != nil {
		return computeT3Restarts.err
	}
	computeT3Restarts.told[restart.NetworkId] = append(computeT3Restarts.told[restart.NetworkId], restart)
	return nil
}

func (self *computeT3Enclave) told() int {
	computeT3Restarts.stateLock.Lock()
	defer computeT3Restarts.stateLock.Unlock()
	return len(computeT3Restarts.told[self.networkId])
}

// Takes the room away as a seller that lost it.
func (self *computeT3Enclave) lose(ref computeservice.EnclaveIncarnation) {
	t3 := self.t3
	t3.t.Helper()
	row, err := self.store.Read(t3.ctx, ref)
	if err != nil {
		t3.t.Fatal(err)
	}
	if err := self.provider.DeleteVm(t3.ctx, row.VmId); err != nil {
		t3.t.Fatal(err)
	}
	if row, err := self.orchestrator.Reconcile(t3.ctx, ref); err != nil || row.StateCause != computeservice.EnclaveCauseProviderLost || !row.VmGone {
		t3.t.Fatalf("the lost room: %+v, %v", row, err)
	}
}

// The start of after's next incarnation by the keeper.
func (self *computeT3Enclave) keeperStart(after computeservice.EnclaveIncarnation, role protocol.EnclaveRole, change func(*computeservice.EnclaveLaunchRequest)) func() (*computeservice.EnclaveRecord, error) {
	return func() (*computeservice.EnclaveRecord, error) {
		request := self.launchRole(role, &after)
		computeservice.KeeperLaunchForTest(request)
		if change != nil {
			change(request)
		}
		return self.orchestrator.Start(self.t3.ctx, request)
	}
}

func newComputeT3Keeper(t3 *computeT3) *computeT3Enclave {
	t3.t.Helper()
	computeT3RenewRegister()
	fixture := newComputeT3Enclave(t3, 1_000_000)
	fixture.orchestrator.BalanceLedgerForTest(fixture.settings)
	return fixture
}

func TestComputeEnclaveKeeperStartsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Keeper(t3)
		indexer := protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
		ref := fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
		fixture.startRefused("a start beside the running room", computeservice.ErrEnclaveConflict, fixture.keeperStart(ref, indexer, nil))
		fixture.lose(ref)
		restart := func() {
			t3.t.Helper()
			before := fixture.told()
			row, err := fixture.keeperStart(ref, indexer, nil)()
			if err != nil || row.Ref.Incarnation != ref.Incarnation+1 || row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || row.Authorization != nil {
				t3.t.Fatalf("a keeper's start: %+v, %v", row, err)
			}
			if fixture.told() != before+1 {
				t3.t.Fatalf("told %d times of one start", fixture.told()-before)
			}
			ref = row.Ref
		}

		// a notice that can't be written ends the start, before a room or a hold
		failed := errors.New("no notice")
		computeT3Restarts.err = failed
		fixture.startRefused("a start nobody could be told of", failed, fixture.keeperStart(ref, indexer, nil))
		computeT3Restarts.err = nil

		restart()
		fixture.lose(ref)
		restart()
		fixture.lose(ref)
		told := fixture.told()
		fixture.startRefused("a third start in a week", computeservice.ErrEnclaveKeeperLimit, fixture.keeperStart(ref, indexer, nil))
		if fixture.told() != told {
			t3.t.Fatal("told of a refused start")
		}

		// a person's approval starts it as before, and gives the keeper no more starts this week
		row, err := fixture.orchestrator.Start(t3.ctx, fixture.launchRole(indexer, &ref))
		if err != nil || fixture.told() != told {
			t3.t.Fatalf("an approved start: %+v, %v", row, err)
		}
		ref = row.Ref
		fixture.lose(ref)
		fixture.startRefused("a third start after an approved one", computeservice.ErrEnclaveKeeperLimit, fixture.keeperStart(ref, indexer, nil))
		t3.mustExec("UPDATE compute_enclave SET create_time = create_time - interval '8 days' WHERE enclave_id = $1 AND keeper_start", ref.EnclaveId)
		restart()
	})
}

func TestComputeEnclaveKeeperRefusalsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Keeper(t3)
		indexer, agents := protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
		lost := func() computeservice.EnclaveIncarnation {
			t3.t.Helper()
			ref := fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
			fixture.lose(ref)
			return ref
		}
		conflict := computeservice.ErrEnclaveConflict

		ref := lost()
		fixture.startRefused("another role", conflict, fixture.keeperStart(ref, agents, nil))
		fixture.startRefused("another price", computeservice.ErrEnclaveInvalid, fixture.keeperStart(ref, indexer, func(request *computeservice.EnclaveLaunchRequest) {
			request.PricePerHourNanoUsd++
		}))
		t3.mustExec("UPDATE compute_enclave SET shape = 'cpu-4' WHERE enclave_id = $1", ref.EnclaveId)
		fixture.startRefused("another shape", computeservice.ErrEnclaveInvalid, fixture.keeperStart(ref, indexer, nil))
		t3.mustExec("UPDATE compute_enclave SET shape = $2 WHERE enclave_id = $1", ref.EnclaveId, computeT3EnclaveShapeId)
		t3.mustExec("UPDATE compute_enclave SET approval_id = NULL, approval_use = NULL, effect_key = NULL WHERE enclave_id = $1", ref.EnclaveId)
		fixture.startRefused("an enclave no person approved", conflict, fixture.keeperStart(ref, indexer, nil))

		ref = lost()
		if _, err := fixture.orchestrator.Stop(t3.ctx, ref); err != nil {
			t3.t.Fatal(err)
		}
		fixture.startRefused("a person's stop of the lost room", conflict, fixture.keeperStart(ref, indexer, nil))
		ref = fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
		fixture.stop(ref)
		fixture.startRefused("a person's stop", conflict, fixture.keeperStart(ref, indexer, nil))
		ref = lost()
		if _, err := fixture.orchestrator.Delete(t3.ctx, ref); err != nil {
			t3.t.Fatal(err)
		}
		fixture.startRefused("a removal", conflict, fixture.keeperStart(ref, indexer, nil))
		if fixture.told() != 0 {
			t3.t.Fatal("told of a refused start")
		}
	})
}

// §11.10: a keeper's start that failed before it ran is made again on what it was made for, and counts to its two. One
// that a person made, or whose own stop a person asked for since, is not.
func TestComputeEnclaveKeeperStartsAgainOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Keeper(t3)
		indexer := protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
		ref := fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
		fixture.lose(ref)
		fails := func(started *computeservice.EnclaveRecord, err error) computeservice.EnclaveIncarnation {
			t3.t.Helper()
			if err != nil {
				t3.t.Fatal(err)
			}
			row, err := fixture.orchestrator.Transition(t3.ctx, started.Ref, protocol.EnclaveState_ENCLAVE_STATE_FAILED)
			if err != nil || !row.VmGone || row.StateCause != computeservice.EnclaveCauseProvisioningRefused {
				t3.t.Fatalf("the failed start: %+v, %v", row, err)
			}
			return started.Ref
		}
		ref = fails(fixture.keeperStart(ref, indexer, nil)())
		second, err := fixture.keeperStart(ref, indexer, nil)()
		if err != nil || second.Ref.Incarnation != 3 || !second.KeeperStart || second.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || fixture.told() != 2 {
			t3.t.Fatalf("the start after a failed one: %+v, %v, told %d times", second, err, fixture.told())
		}
		ref = fails(second, nil)
		fixture.startRefused("a third start in a week", computeservice.ErrEnclaveKeeperLimit, fixture.keeperStart(ref, indexer, nil))
		// a person's start that failed is theirs to make again
		ref = fails(fixture.orchestrator.Start(t3.ctx, fixture.launchRole(indexer, &ref)))
		t3.mustExec("UPDATE compute_enclave SET create_time = create_time - interval '8 days' WHERE enclave_id = $1 AND keeper_start", ref.EnclaveId)
		fixture.startRefused("a start after a person's own", computeservice.ErrEnclaveConflict, fixture.keeperStart(ref, indexer, nil))

		ref = fixture.launchWalletRequest(fixture.launchRole(indexer, nil))
		fixture.lose(ref)
		ref = fails(fixture.keeperStart(ref, indexer, nil)())
		if _, err := fixture.orchestrator.Stop(t3.ctx, ref); err != nil {
			t3.t.Fatal(err)
		}
		fixture.startRefused("a person's stop of the failed start", computeservice.ErrEnclaveConflict, fixture.keeperStart(ref, indexer, nil))
	})
}

// The balance's stop, once the balance has something again, and an agents' enclave's keeper, which nobody is told of.
func TestComputeEnclaveKeeperAfterBalanceOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Keeper(t3)
		for _, role := range []protocol.EnclaveRole{protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS} {
			ref := fixture.launchWalletRequest(fixture.launchRole(role, nil))
			window, err := fixture.store.ReadRunWindow(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			if err := fixture.store.ScheduleBalanceStop(t3.ctx, ref, window.RunningFrom); err != nil {
				t3.t.Fatal(err)
			}
			if err := fixture.orchestrator.ReconcileBalanceStops(t3.ctx); err != nil {
				t3.t.Fatal(err)
			}
			if row, err := fixture.store.Read(t3.ctx, ref); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
				t3.t.Fatalf("the balance's stop: %+v, %v", row, err)
			}
			suspend := func(state int) {
				t3.mustExec("UPDATE compute_account SET state = $2 WHERE network_id = $1", fixture.networkId, state)
			}
			suspend(4)
			fixture.startRefused("a suspended account", computeservice.ErrEnclaveConflict, fixture.keeperStart(ref, role, nil))
			suspend(1)
			if row, err := fixture.keeperStart(ref, role, nil)(); err != nil || row.Ref.Incarnation != 2 {
				t3.t.Fatalf("%v after the balance recovered: %+v, %v", role, row, err)
			}
			if told := fixture.told(); told != 1 {
				t3.t.Fatalf("told of %d starts", told)
			}
		}
	})
}
