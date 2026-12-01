//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Counts actual compute_op row mutations in the test's disposable database.

package sidecare2e

import (
	"context"
	"slices"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
)

// A row mutation in database order. A zero-row UPDATE does not count.
type computeOperationWrite struct {
	action string
	state  computemodel.ComputeOpState
}

// Adds a trigger for this test's database alone and returns the mutation reader.
func recordComputeOperationWrites(ctx context.Context, t testing.TB, env operator.Env) func(sidecar.Id) []computeOperationWrite {
	t.Helper()
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		_, err := tx.Exec(ctx, `
			CREATE TABLE compute_test_operation_write (
				write_id bigserial PRIMARY KEY,
				op_key uuid NOT NULL,
				action text NOT NULL,
				state smallint NOT NULL
			);
			CREATE FUNCTION compute_test_record_operation_write() RETURNS trigger AS $$
			BEGIN
				IF TG_OP = 'DELETE' THEN
					INSERT INTO compute_test_operation_write (op_key, action, state) VALUES (OLD.op_key, TG_OP, OLD.state);
				ELSE
					INSERT INTO compute_test_operation_write (op_key, action, state) VALUES (NEW.op_key, TG_OP, NEW.state);
				END IF;
				RETURN NULL;
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER compute_test_operation_write
			AFTER INSERT OR UPDATE OR DELETE ON compute_op FOR EACH ROW
			EXECUTE FUNCTION compute_test_record_operation_write();
		`)
		return err
	}, operator.DbIsolationReadCommitted)
	if err != nil {
		t.Fatalf("install compute_op write recorder: %v", err)
	}
	return func(opKey sidecar.Id) []computeOperationWrite {
		t.Helper()
		var writes []computeOperationWrite
		err := db.Db(ctx, func(conn operator.DbConn) error {
			writes = nil
			rows, err := conn.Query(ctx, `SELECT action, state FROM compute_test_operation_write WHERE op_key = $1 ORDER BY write_id`, opKey)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var action string
				var state int16
				if err := rows.Scan(&action, &state); err != nil {
					return err
				}
				writes = append(writes, computeOperationWrite{action: action, state: computemodel.ComputeOpState(state)})
			}
			return rows.Err()
		}, operator.DbReadOnly)
		if err != nil {
			t.Fatalf("read compute_op write recorder: %v", err)
		}
		return writes
	}
}

// DESIGN-COMPUTE §14.8 allows four writes to a counted inference operation.
// The service's ledger entry points take the hold, report and replay the same
// outcome, then the booker runs twice.
func TestComputeOperationRowWritesPerCall(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "compute-op-writes", 1, nil)
		networkId := sidecar.Id(network.NetworkId)
		world.paidLot(ctx, networkId, 10*computeLedgerCredit)
		operationWrites := recordComputeOperationWrites(ctx, t, world.env)
		opKey := world.settleInference(ctx, network.Owner(), computeLedgerCredit).OpKey
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)
		want := []computeOperationWrite{
			{action: "INSERT", state: computemodel.ComputeOpStateOpen},
			{action: "UPDATE", state: computemodel.ComputeOpStateSettled},
			{action: "UPDATE", state: computemodel.ComputeOpStateApplied},
			{action: "DELETE", state: computemodel.ComputeOpStateApplied},
		}
		if got := operationWrites(opKey); !slices.Equal(got, want) {
			t.Fatalf("compute_op writes are %+v, want %+v", got, want)
		}
	})
}
