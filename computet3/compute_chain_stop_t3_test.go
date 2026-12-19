//go:build sidecar_pending

// Use the migrated private primary and a fresh reader for each decision (GAMMA-M12-15).
package computet3

import (
	"errors"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// Restart with no process state. A missing row must not reset a stop.
func TestChainStopSurvivesRestart(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		reader := func() *computeservice.ComputeChainStop { return computeservice.NewComputeChainStop(t3.db) }
		if stopped, err := reader().Standing(t3.ctx); err != nil || stopped {
			t3.t.Fatalf("fresh stop %t %v", stopped, err)
		}
		first, err := reader().Set(t3.ctx, "watcher", "unrecorded transfer")
		if err != nil {
			t3.t.Fatal(err)
		}
		if stopped, err := reader().Standing(t3.ctx); err != nil || !stopped {
			t3.t.Fatalf("restarted stop %t %v", stopped, err)
		}
		if err := reader().Acknowledge(t3.ctx, first.Revision+1); err == nil {
			t3.t.Fatal("accepted a future answer")
		}
		if err := reader().Acknowledge(t3.ctx, first.Revision); err != nil {
			t3.t.Fatal(err)
		}
		if err := reader().Acknowledge(t3.ctx, 0); err != nil {
			t3.t.Fatal(err)
		}
		status, err := reader().Status(t3.ctx)
		if err != nil || status.SignerRevision != first.Revision {
			t3.t.Fatalf("lost signer answer %v %v", status, err)
		}
		t3.mustExec("DELETE FROM compute_chain_stop")
		if stopped, err := reader().Standing(t3.ctx); !errors.Is(err, model.ErrComputeChainStopUnreadable) || !stopped {
			t3.t.Fatalf("missing stop %t %v", stopped, err)
		}
	})
}

// A second operator cannot overwrite an active incident, its identity, timestamp or reason.
func TestChainStopSetOnceKeepsFirst(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		stop := computeservice.NewComputeChainStop(t3.db)
		first, err := stop.Set(t3.ctx, "operator-one", "payment anomaly")
		if err != nil {
			t3.t.Fatal(err)
		}
		second, err := stop.Set(t3.ctx, "operator-two", "another reason")
		if err != nil || first.Revision != 1 || second.Revision != 1 || first.IncidentId == "" || first.IncidentId != second.IncidentId ||
			second.RecordedBy != "operator-one" || second.Reason != "payment anomaly" || !second.SetTime.Equal(*first.SetTime) {
			t3.t.Fatalf("first %v second %v %v", first, second, err)
		}
	})
}

// The current decision and operator acknowledgments name no customer.
func TestChainStopRowHoldsNoUser(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		if t3.queryInt("SELECT count(*) FROM compute_chain_stop") != 1 || t3.queryInt(`SELECT count(*) FROM information_schema.columns WHERE table_name='compute_chain_stop' AND column_name ~ '(user|network|sidecar|device|client|agent|member|address)'`) != 0 {
			t3.t.Fatal("unexpected payment stop shape")
		}
	})
}

// The stop advances on a different host while an answer is in flight. An
// older match may never advance the acknowledgment on this newer incident.
func TestChainStopReorderedSignerAnswer(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		stop := computeservice.NewComputeChainStop(t3.db)
		first, err := stop.Set(t3.ctx, "watcher", "unrecorded transfer")
		if err != nil {
			t3.t.Fatal(err)
		}
		// Simulate the later committed stop, still awaiting its first delivery.
		t3.mustExec("UPDATE compute_chain_stop SET revision=revision+2 WHERE singleton")
		if err := stop.Acknowledge(t3.ctx, first.Revision); err == nil {
			t3.t.Fatal("accepted an out-of-order answer")
		}
		status, err := stop.Status(t3.ctx)
		if err != nil || status.Revision != first.Revision+2 || status.SignerRevision != first.SignerRevision {
			t3.t.Fatalf("stale answer changed the pending stop: %+v %v", status, err)
		}
		if err := stop.Acknowledge(t3.ctx, status.Revision); err != nil {
			t3.t.Fatal(err)
		}
	})
}
