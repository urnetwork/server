//go:build sidecar_pending

// QD-2226. The second broker observes the real Redis lease while the
// first transaction still owns the lifecycle fence and the provider call.
package computet3

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// Hold the synthetic provider call until the other broker has attempted
// acquisition. Both outcomes matter because a failed delete leaves the
// stopping row for a later owner.
type computeT3PendingDelete struct {
	*computeT3EnclaveProvider
	entered   chan struct{}
	contended chan struct{}
	refuse    bool
}

func (self *computeT3PendingDelete) DeleteVm(ctx context.Context, id string) error {
	close(self.entered)
	select {
	case <-self.contended:
	case <-ctx.Done():
		return ctx.Err()
	}
	if self.refuse {
		return computeservice.ErrEnclaveProvider
	}
	return self.computeT3EnclaveProvider.DeleteVm(ctx, id)
}

// Observe only the requested room's lease. Do not replace the grant or
// change its result, lifetime or value.
type computeT3ContendingStop struct {
	sidecar.Redis
	leaseKey  string
	contended chan struct{}
}

func (self *computeT3ContendingStop) SetIfAbsent(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	held, err := self.Redis.SetIfAbsent(ctx, key, value, ttl)
	if !held && err == nil && key == self.leaseKey {
		close(self.contended)
	}
	return held, err
}

func TestComputeEnclaveBalanceStopDuringCleanupOnT3(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		runComputeT3(t, func(t3 *computeT3) {
			fixture := newComputeT3Enclave(t3, 100_000)
			ref := fixture.launchWalletRoom(false, false)
			ctx, cancel := context.WithCancel(t3.ctx)
			defer cancel()
			window, err := fixture.store.ReadRunWindow(ctx, ref)
			if err != nil || window == nil {
				t3.t.Fatal("missing active incarnation")
			}
			cut := window.RunningFrom
			if err := fixture.store.ScheduleBalanceStop(ctx, ref, cut); err != nil {
				t3.t.Fatal(err)
			}
			provider := &computeT3PendingDelete{computeT3EnclaveProvider: fixture.provider, entered: make(chan struct{}), contended: make(chan struct{}), refuse: refuse}
			cleanup, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
				Env: t3.env, Redis: t3.redis, Provider: provider, FirstHold: fixture.accounting, Settings: fixture.enclaveSettings, ChainStop: fixture,
			})
			if err != nil {
				t3.t.Fatal(err)
			}
			key := computeservice.ComputeEnclaveRedisKey(ref.EnclaveId) + ":lease"
			manual, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
				Env: t3.env, Redis: &computeT3ContendingStop{Redis: t3.redis, leaseKey: key, contended: provider.contended},
				Provider: fixture.provider, FirstHold: fixture.accounting, Settings: fixture.enclaveSettings, ChainStop: fixture,
			})
			if err != nil {
				t3.t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- cleanup.ReconcileBalanceStops(ctx)
			}()
			select {
			case <-provider.entered:
			case err := <-done:
				t3.t.Fatalf("did not enter provider cleanup: %v", err)
			case <-ctx.Done():
				t3.t.Fatal(ctx.Err())
			}
			fence := t3.queryInt("SELECT lease_fence FROM compute_enclave WHERE enclave_id=$1 AND incarnation=1", ref.EnclaveId)
			eligible := t3.queryInt("SELECT count(*) FROM compute_enclave WHERE enclave_id=$1 AND balance_restart", ref.EnclaveId)
			_, stopErr := manual.Stop(ctx, ref)
			cleanupErr := <-done
			if !errors.Is(stopErr, computeservice.ErrEnclaveLease) || eligible != 1 {
				t3.t.Fatalf("second stop did not contend with the balance stop: %v", stopErr)
			}
			if refuse && !errors.Is(cleanupErr, computeservice.ErrEnclaveProvider) || !refuse && cleanupErr != nil {
				t3.t.Fatalf("unexpected provider result: %v", cleanupErr)
			}
			if t3.queryInt("SELECT lease_fence FROM compute_enclave WHERE enclave_id=$1 AND incarnation=1", ref.EnclaveId) != fence {
				t3.t.Fatal("a contending stop advanced the other broker's fence")
			}
			assertWithdrawn := func() {
				t3.t.Helper()
				if t3.queryInt("SELECT count(*) FROM compute_enclave WHERE enclave_id=$1 AND NOT balance_restart", ref.EnclaveId) != 1 {
					t3.t.Fatal("a manual stop left automatic restart eligible")
				}
				if at, err := fixture.store.BalanceStopTime(ctx, ref); err != nil || !at.Equal(cut) {
					t3.t.Fatal("a manual stop changed the funded cutoff")
				}
			}
			assertWithdrawn()
			if err := fixture.store.ScheduleBalanceStop(ctx, ref, cut.Add(time.Hour)); err != nil {
				t3.t.Fatal(err)
			}
			if err := fixture.orchestrator.ReconcileBalanceStops(ctx); err != nil {
				t3.t.Fatal(err)
			}
			assertWithdrawn()
			if row, err := fixture.store.Read(ctx, ref); err != nil || row == nil || !row.VmGone || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
				t3.t.Fatal("terminal confirmation was lost")
			}
			if creates, deletes := fixture.provider.counts(); creates != 1 || deletes != 1 {
				t3.t.Fatal("the competing stop repeated a provider action")
			}
		})
	}
}

func TestComputeEnclaveManualStopBeforeBalanceOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 100_000)
		ref := fixture.launchWalletRoom(false, false)
		ctx := t3.ctx
		window, err := fixture.store.ReadRunWindow(ctx, ref)
		if err != nil || window == nil {
			t3.t.Fatal("missing active incarnation")
		}
		if err := fixture.store.ScheduleBalanceStop(ctx, ref, window.RunningFrom); err != nil {
			t3.t.Fatal(err)
		}
		if row, err := fixture.orchestrator.Stop(ctx, ref); err != nil || row == nil || !row.VmGone {
			t3.t.Fatal("manual stop did not complete")
		}
		if err := fixture.orchestrator.ReconcileBalanceStops(ctx); err != nil {
			t3.t.Fatal(err)
		}
		if t3.queryInt("SELECT count(*) FROM compute_enclave WHERE enclave_id=$1 AND NOT balance_restart", ref.EnclaveId) != 1 {
			t3.t.Fatal("a later balance pass revived a manual stop")
		}
		if at, err := fixture.store.BalanceStopTime(ctx, ref); err != nil || !at.Equal(window.RunningFrom) {
			t3.t.Fatal("the manual stop did not preserve the paid boundary")
		}
	})
}

// A person's stop that the provider refused leaves a stopping room with no balance stop due, which the next balance pass
// finishes all the same: nothing else asks for it again.
func TestComputeEnclaveStopTheProviderRefusedIsFinishedOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 100_000)
		ref := fixture.launchWalletRoom(false, false)
		provider := &computeT3PendingDelete{computeT3EnclaveProvider: fixture.provider, entered: make(chan struct{}), contended: make(chan struct{}), refuse: true}
		close(provider.contended)
		refused, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
			Env: t3.env, Redis: t3.redis, Provider: provider, FirstHold: fixture.accounting, Settings: fixture.enclaveSettings, ChainStop: fixture,
		})
		if err != nil {
			t3.t.Fatal(err)
		}
		if _, err := refused.Stop(t3.ctx, ref); !errors.Is(err, computeservice.ErrEnclaveProvider) {
			t3.t.Fatalf("a stop the provider refused: %v", err)
		}
		row, err := fixture.store.Read(t3.ctx, ref)
		if err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPING || row.VmGone ||
			t3.queryInt("SELECT count(*) FROM compute_enclave WHERE enclave_id=$1 AND balance_stop_time <= now()", ref.EnclaveId) != 0 {
			t3.t.Fatalf("the room to finish: %+v, %v", row, err)
		}
		if err := fixture.orchestrator.ReconcileBalanceStops(t3.ctx); err != nil {
			t3.t.Fatal(err)
		}
		if row, err = fixture.store.Read(t3.ctx, ref); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !row.VmGone {
			t3.t.Fatalf("after the next pass: %+v, %v", row, err)
		}
	})
}
