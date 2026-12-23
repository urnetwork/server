package model

// A refused client-key registration carries the cause its callers count it
// under (controller clientKeyFailureClass): a lagging authority boundary and
// a client removed before its registration ran are told apart from the
// store's other refusals.

import (
	"bytes"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

func TestStClientKeyRegistrationRefusalsCarryTheirCause(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		input := newStClientKeyHistoryTestInput(tb)
		if _, err := StoreStClientKeyRegistration(tb.Context(), input); err != nil {
			tb.Fatal(err)
		}

		rotation := input
		rotation.PublicKey = bytes.Repeat([]byte{10}, 32)
		rotation.Boundary.Block--
		if _, err := StoreStClientKeyRegistration(tb.Context(), rotation); !errors.Is(err, ErrStClientKeyBoundaryRollback) {
			tb.Fatalf("a rotation read at an earlier boundary was refused as %v", err)
		}

		// removal deactivates the client, as RemoveNetworkClient does
		server.Tx(tb.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(tb.Context(), `UPDATE network_client SET active = false WHERE client_id = $1`, input.ClientID))
		})
		rotation.Boundary.Block += 2
		_, err := StoreStClientKeyRegistration(tb.Context(), rotation)
		if !errors.Is(err, ErrStClientKeyClientInactive) {
			tb.Fatalf("a removed client's rotation was refused as %v", err)
		}
		// its callers read it as the missing row they read before
		if !errors.Is(err, pgx.ErrNoRows) {
			tb.Fatalf("a removed client's refusal %v is no longer the missing row", err)
		}
		var count int
		server.Db(tb.Context(), func(conn server.PgConn) {
			server.Raise(conn.QueryRow(tb.Context(), `SELECT COUNT(*) FROM st_client_key_history WHERE client_id = $1`, input.ClientID).Scan(&count))
		})
		if count != 1 {
			tb.Fatalf("the refused registrations committed %d generations, want the first one", count)
		}
	})
}
