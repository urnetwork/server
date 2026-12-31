// A provider's earnings are its sweeps alone (BILLING-SPLIT.md). These helpers
// check that no settlement path credits or queues lifetime provider totals.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The function name of the provider totals rows that settlement queued before
// 2026-11-11. The function is gone; tests look for its name to prove that
// nothing queues such a row.
const removedProviderTotalsFunctionName = "github.com/urnetwork/server/v2026/model.ApplyLegacyProviderTotals"

func providerTotalsTestEnv(t *testing.T, run func(testing.TB, context.Context)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		run(t, ctx)
	})
}

// A provider network's earnings are its sweeps. Settlement credits no
// lifetime provider totals since 2026-11-11 (BILLING-SPLIT.md), so the
// account balance's provided totals stay zero while the network's sweeps hold
// the exact bytes and, within revenueTolerance nanocents, the revenue the
// totals used to show.
func assertProviderSweepTotalsForTest(t testing.TB, clientSession *session.ClientSession, wantBytes ByteCount, wantRevenue NanoCents, revenueTolerance int64) {
	t.Helper()
	balance := GetAccountBalance(clientSession).Balance
	if balance.ProvidedByteCount != 0 || balance.ProvidedNetRevenue != 0 {
		t.Fatalf("settlement credited lifetime provider totals %d/%d", balance.ProvidedByteCount, balance.ProvidedNetRevenue)
	}
	var bytes ByteCount
	var revenue NanoCents
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(clientSession.Ctx, `SELECT COALESCE(sum(payout_byte_count),0)::bigint, COALESCE(sum(payout_net_revenue_nano_cents),0)::bigint
			FROM transfer_escrow_sweep WHERE network_id=$1`, clientSession.ByJwt.NetworkId).Scan(&bytes, &revenue))
	})
	if bytes != wantBytes || revenue-wantRevenue < -revenueTolerance || revenueTolerance < revenue-wantRevenue {
		t.Fatalf("provider sweeps %d bytes, %d nanocents; want %d bytes, %d nanocents (within %d)", bytes, revenue, wantBytes, wantRevenue, revenueTolerance)
	}
}

// A trigger observes committed accounting writes, independently of Go helpers.
func providerTotalsBatchWriteCounter(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
            CREATE TABLE test_provider_total_write (network_id uuid NOT NULL);
            CREATE FUNCTION test_provider_total_write() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN INSERT INTO test_provider_total_write VALUES (NEW.network_id); RETURN NEW; END $$;
            CREATE TRIGGER test_provider_total_write AFTER INSERT OR UPDATE ON account_balance
            FOR EACH ROW EXECUTE FUNCTION test_provider_total_write()`))
	})
}
