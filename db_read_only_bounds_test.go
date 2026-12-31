package server

import (
	"testing"
	"time"
)

// A read-only process's sessions carry the bounds it set as startup
// parameters, next to default_transaction_read_only, so no statement or
// transaction of a shadow close outlives them on the primary; an ordinary
// process's sessions carry none even with bounds set, and releasing the
// read-only state drops them. The pools open from synthetic resources and make
// no connection.
func TestPgReadOnlyBoundsAreStartupParametersOfAReadOnlyProcess(t *testing.T) {
	pushPgKeepaliveResources(t)
	t.Cleanup(Testing_ReleasePgReadOnly)
	bounds := PgReadOnlyBounds{StatementTimeout: 5 * time.Minute, TransactionTimeout: 10 * time.Minute, IdleInTransactionTimeout: time.Minute}

	SetPgReadOnlyBounds(bounds)
	params := safePool.open().Config().ConnConfig.RuntimeParams
	for _, name := range []string{"statement_timeout", "transaction_timeout", "idle_in_transaction_session_timeout", "default_transaction_read_only"} {
		if value, ok := params[name]; ok {
			t.Fatalf("an ordinary process's session carries %s = %s", name, value)
		}
	}
	if PgReadOnly() {
		t.Fatal("an ordinary process reports read only")
	}

	RequirePgReadOnly()
	SetPgReadOnlyBounds(bounds)
	if !PgReadOnly() {
		t.Fatal("a read-only process does not report it")
	}
	for _, pool := range []*safePgPool{safePool, safeMaintenancePool} {
		params := pool.open().Config().ConnConfig.RuntimeParams
		for name, want := range map[string]string{"statement_timeout": "300000", "transaction_timeout": "600000", "idle_in_transaction_session_timeout": "60000", "default_transaction_read_only": "on"} {
			if params[name] != want {
				t.Fatalf("a read-only process's %s session carries %s = %q, want %q", pool.vaultResourceName, name, params[name], want)
			}
		}
		if value, ok := params["jit"]; ok {
			t.Fatalf("a read-only process's %s session carries jit = %s unasked", pool.vaultResourceName, value)
		}
	}
	bounds.NoJit = true
	SetPgReadOnlyBounds(bounds)
	if value := safeMaintenancePool.open().Config().ConnConfig.RuntimeParams["jit"]; value != "off" {
		t.Fatalf("without jit a read-only process's session carries jit = %q", value)
	}

	Testing_ReleasePgReadOnly()
	if pgReadOnlyBounds.Load() != nil || PgReadOnly() {
		t.Fatal("releasing the read-only state kept its bounds")
	}
	params = safePool.open().Config().ConnConfig.RuntimeParams
	if _, ok := params["statement_timeout"]; ok {
		t.Fatal("a released process's session still carries statement_timeout")
	}
}
