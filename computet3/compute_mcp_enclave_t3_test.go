//go:build sidecar_pending

package computet3

// The MCP enclave broker's store on the private PostgreSQL (sidecar DESIGN-MCP.md §51.6, §51.7): what its idle sweep
// reads beside MG-C3's compute_enclave, and a replacement's row. The broker's own tests keep the rows in memory.

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// An incarnation of row's enclave at state, created at created.
func insertComputeT3McpIncarnation(t3 *computeT3, row *computeservice.McpEnclaveRow, incarnation int64, state protocol.EnclaveState, created time.Time) {
	t3.t.Helper()
	bootstrapSha256 := sha256.Sum256(row.EnclaveId.Bytes())
	t3.mustExec(`
		INSERT INTO compute_enclave (enclave_id, incarnation, network_id, sponsor_sidecar_id, shape, provider, role, label,
			egress_mode, price_per_hour_nano_usd, bootstrap_sha256, state, try_count, state_time, create_time)
		VALUES ($1, $9, $2, $3, 'cpu-2', $4, $5, 'none', 'auto', 36000, $6, $7, 1, $8, $8)
	`, row.EnclaveId, row.NetworkId, row.SidecarId, int16(computeservice.ComputeProviderCodeCathedral),
		int16(protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS), bootstrapSha256[:], int16(state), created, incarnation)
}

// A network's MCP enclave row, claimed, its incarnation at state and its last session at session.
func claimComputeT3McpEnclave(t3 *computeT3, store computeservice.McpEnclaveStore, state protocol.EnclaveState, session time.Time, agentOnly bool) *computeservice.McpEnclaveRow {
	t3.t.Helper()
	row := &computeservice.McpEnclaveRow{
		NetworkId: server.NewId(), EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1, SidecarId: server.NewId(),
		AgentOnly: agentOnly, LastSessionTime: session, CreateTime: session,
	}
	insertComputeT3McpIncarnation(t3, row, 1, state, session)
	claimed, created, err := store.Claim(t3.ctx, row)
	if err != nil || !created || *claimed != *row {
		t3.t.Fatalf("claim: %+v, %v, %v", claimed, created, err)
	}
	return claimed
}

// The idle sweep's page holds the oldest enclaves that run, one marked idle-stopped whose stop did not take among them,
// and none that stopped or failed, however old: those once filled the page for good. One whose newer incarnation started
// beside the row is read by that one, once it is as old as the idle time.
func TestComputeMcpEnclaveIdleReadsWhatRunsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		store := computeservice.NewMcpEnclaveStore(t3.env)
		start := time.Date(2026, time.November, 9, 0, 0, 0, 0, time.UTC)
		running := protocol.EnclaveState_ENCLAVE_STATE_RUNNING
		claimComputeT3McpEnclave(t3, store, protocol.EnclaveState_ENCLAVE_STATE_STOPPED, start, false)
		claimComputeT3McpEnclave(t3, store, protocol.EnclaveState_ENCLAVE_STATE_FAILED, start.Add(time.Minute), false)
		claimComputeT3McpEnclave(t3, store, running, start.Add(2*time.Minute), true)
		marked := claimComputeT3McpEnclave(t3, store, running, start.Add(3*time.Minute), false)
		idle := claimComputeT3McpEnclave(t3, store, running, start.Add(4*time.Minute), false)
		claimComputeT3McpEnclave(t3, store, running, start.Add(time.Hour), false)
		if _, err := store.Update(t3.ctx, marked.NetworkId, func(row *computeservice.McpEnclaveRow) error {
			row.IdleStopped = true
			return nil
		}); err != nil {
			t3.t.Fatal(err)
		}
		before := start.Add(30 * time.Minute)
		stopped := protocol.EnclaveState_ENCLAVE_STATE_STOPPED
		restarted := claimComputeT3McpEnclave(t3, store, stopped, start.Add(5*time.Minute), false)
		insertComputeT3McpIncarnation(t3, restarted, 2, running, before.Add(-time.Minute))
		started := claimComputeT3McpEnclave(t3, store, stopped, start.Add(6*time.Minute), false)
		insertComputeT3McpIncarnation(t3, started, 2, running, before)
		for limit, want := range [][]sidecar.Id{1: {marked.EnclaveId}, 2: {marked.EnclaveId, idle.EnclaveId},
			9: {marked.EnclaveId, idle.EnclaveId, restarted.EnclaveId}} {
			if want == nil {
				continue
			}
			rows, err := store.Idle(t3.ctx, before, limit)
			if err != nil || len(rows) != len(want) {
				t3.t.Fatalf("at most %d: %d rows, %v", limit, len(rows), err)
			}
			for index, row := range rows {
				if row.EnclaveId != want[index] {
					t3.t.Errorf("at most %d: row %d is %+v", limit, index, row)
				}
			}
		}
	})
}

// A row is removed only while it names the one enclave its delete ended: one beside it, or another in its place, would
// run on unnamed. A row already gone is removed.
func TestComputeMcpEnclaveRemovesARowThatNamesOneOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		store := computeservice.NewMcpEnclaveStore(t3.env)
		row := claimComputeT3McpEnclave(t3, store, protocol.EnclaveState_ENCLAVE_STATE_RUNNING,
			time.Date(2026, time.November, 9, 0, 0, 0, 0, time.UTC), true)
		successor, predecessor := *row, *row
		successor.SuccessorEnclaveId, successor.SuccessorSidecarId = sidecar.NewEnclaveId(), server.NewId()
		predecessor.PredecessorEnclaveId, predecessor.PredecessorIncarnation = sidecar.NewEnclaveId(), 1
		for _, current := range []computeservice.McpEnclaveRow{successor, predecessor, *row} {
			if _, err := store.Update(t3.ctx, row.NetworkId, func(kept *computeservice.McpEnclaveRow) error {
				*kept = current
				return nil
			}); err != nil {
				t3.t.Fatal(err)
			}
			enclaveId := row.EnclaveId
			if current == *row {
				enclaveId = sidecar.NewEnclaveId()
			}
			if err := store.Remove(t3.ctx, row.NetworkId, enclaveId); !errors.Is(err, computeservice.ErrEnclaveConflict) {
				t3.t.Errorf("%+v, removed as %s: %v", current, enclaveId, err)
			}
			if read, err := store.Read(t3.ctx, row.NetworkId); err != nil || *read != current {
				t3.t.Fatalf("read %+v, %v, want %+v", read, err, current)
			}
		}
		for range 2 {
			if err := store.Remove(t3.ctx, row.NetworkId, row.EnclaveId); err != nil {
				t3.t.Fatal(err)
			}
			if _, err := store.Read(t3.ctx, row.NetworkId); !errors.Is(err, computeservice.ErrMcpEnclaveNotFound) {
				t3.t.Fatalf("read after the remove: %v", err)
			}
		}
	})
}

// A replacement's row keeps the enclave it left behind, and forgets it once told.
func TestComputeMcpEnclaveKeepsItsPredecessorOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		store := computeservice.NewMcpEnclaveStore(t3.env)
		row := claimComputeT3McpEnclave(t3, store, protocol.EnclaveState_ENCLAVE_STATE_RUNNING,
			time.Date(2026, time.November, 9, 0, 0, 0, 0, time.UTC), true)
		next := *row
		next.PredecessorEnclaveId, next.PredecessorIncarnation = row.EnclaveId, 3
		next.EnclaveId, next.SidecarId = sidecar.NewEnclaveId(), server.NewId()
		for _, want := range []computeservice.McpEnclaveRow{next, *row} {
			if _, err := store.Update(t3.ctx, row.NetworkId, func(current *computeservice.McpEnclaveRow) error {
				*current = want
				return nil
			}); err != nil {
				t3.t.Fatal(err)
			}
			if read, err := store.Read(t3.ctx, row.NetworkId); err != nil || *read != want {
				t3.t.Fatalf("read %+v, %v, want %+v", read, err, want)
			}
		}
	})
}
