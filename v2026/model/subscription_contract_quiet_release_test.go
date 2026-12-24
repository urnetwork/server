// The payer's reservation of a contract that no side has reported.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A contract that nobody reported gives its whole reservation back with the
// regular sweep, before its deadline. The other two keep theirs.
func TestForceCloseUnreportedContractReleasesItsReservationAfterTheQuietPeriod(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		unreported := createRedisAdmissionTest(ctx, f, 500)
		reported := createRedisAdmissionTest(ctx, f, 200)
		fresh := createRedisAdmissionTest(ctx, f, 100)
		// the sweep's cutoff: closeExpiredContractsCutoff
		cutoff := server.NowUtc().Add(-12 * time.Minute)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, contractId := range []server.Id{unreported.ContractId, reported.ContractId} {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=$2 WHERE contract_id=$1`, contractId, cutoff.Add(-time.Minute)))
			}
		})
		if remaining := time.Until(unreported.ExpirationTime); remaining < 30*time.Minute {
			t.Fatalf("the deadline is in %s, so it could release the reservation too", remaining)
		}
		server.Raise(CloseContract(ctx, reported.ContractId, f.destinationId, 0, false))

		requireReserved := func(want ByteCount) {
			t.Helper()
			flushed, err := FlushTransferDebits(ctx, int(f.balanceId[15])%TransferDebitShardCount, nil, 1)
			if err != nil || flushed.Failed != 0 {
				t.Fatalf("debit flush failed: %+v, %v", flushed, err)
			}
			if got := Testing_NetEscrowByteCount(ctx, f.balanceId); got != want {
				t.Fatalf("reserved %d, want %d", got, want)
			}
			if available := GetActiveTransferBalanceByteCount(ctx, f.sourceNetworkId); available != 1000-want {
				t.Fatalf("available %d, want %d", available, 1000-want)
			}
		}
		requireReserved(800)
		count, _, err := ForceCloseOpenContractIdsPage(ctx, cutoff, 32, 1, 0, 0, nil)
		if err != nil || count != 1 {
			t.Fatalf("the sweep closed %d contracts, want the unreported one: %v", count, err)
		}
		requireReserved(300)
		for contractId, want := range map[server.Id]bool{unreported.ContractId: true, reported.ContractId: false, fresh.ContractId: false} {
			if _, closed := GetContractClose(ctx, contractId); closed != want {
				t.Errorf("contract %s closed=%t, want %t", contractId, closed, want)
			}
		}
	})
}
