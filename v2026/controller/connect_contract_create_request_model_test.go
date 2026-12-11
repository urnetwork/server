// Two creations for one contract need, under two request ids or with none, are
// two operations: a client from before the id, or a new operation after a
// failed one's deadline, sends the need again while the first copy may still
// run. The model, not the id, keeps every escrow and balance invariant for
// that second effect: each request creates its own contract, each contract is
// escrowed on its own from the payer's balance, and the expiry sweep closes
// both unused, after which the payer's debit worker returns every byte.
package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Two identical requests sent together, first under two different ids, then
// with none, each make a contract escrowed on its own. Together they reserve
// both sizes from the payer's balance. Once the expiry sweep has closed them
// unused and the debit worker has settled them, the balance, its reservations
// and its Redis mirror are back where they started, with nothing debited.
func TestCreateContractTwoRequestsForOneNeedKeepEscrowInvariants(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		for _, withIds := range []bool{true, false} {
			f := newNetworkEscrowFixture(t, false, 64*MinContractTransferByteCount)
			ctx := model.WithProviderWorkSessionSource(f.ctx, nil)
			balances := model.GetActiveTransferBalances(ctx, f.windowNetworkId)
			if len(balances) != 1 {
				t.Fatalf("withIds=%t: the payer has %d balances, want one", withIds, len(balances))
			}
			balanceId := balances[0].BalanceId
			startAvailable := model.GetActiveTransferBalanceByteCount(ctx, f.windowNetworkId)
			startBalance := networkEscrowBalanceByteCount(t, f)
			// the closed state of a contract: its outcome is claimed once
			closed := func(contractId server.Id) bool {
				var settled bool
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `SELECT outcome IS NOT NULL FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(&settled))
				})
				return settled
			}

			// sent together: both wait at one barrier
			start := make(chan struct{})
			type answer struct {
				frames []*protocol.Frame
				err    error
			}
			answers := make(chan answer, 2)
			for range 2 {
				request := contractCreateRequestTestCreate(f.providerId, server.NewId())
				if !withIds {
					request.RequestId = nil
				}
				go func() {
					<-start
					frames, err := CreateContract(ctx, f.windowId, request, connect.DefaultContractManagerSettings())
					answers <- answer{frames: frames, err: err}
				}()
			}
			close(start)
			signed := map[server.Id]*protocol.StoredContract{}
			for range 2 {
				a := <-answers
				if a.err != nil {
					returnConnectControlFrames(a.frames)
					t.Fatalf("withIds=%t: %v", withIds, a.err)
				}
				stored := contractCreateRequestTestStored(t, a.frames)
				signed[server.Id(stored.ContractId)] = stored
			}
			if len(signed) != 2 {
				t.Fatalf("withIds=%t: two requests for one need made %d contracts, want two", withIds, len(signed))
			}

			for contractId, stored := range signed {
				requireNetworkEscrowFunded(t, "a second operation's contract", f.networkEscrowState(t, contractId), f.windowNetworkId, MinContractTransferByteCount, stored.Priority)
			}
			if pending := model.GetOpenTransferByteCount(ctx, f.windowNetworkId); pending != 2*MinContractTransferByteCount {
				t.Fatalf("withIds=%t: the payer's open contracts reserve %d bytes, want both, %d", withIds, pending, 2*MinContractTransferByteCount)
			}
			if available := model.GetActiveTransferBalanceByteCount(ctx, f.windowNetworkId); available != startAvailable-2*MinContractTransferByteCount {
				t.Fatalf("withIds=%t: %d bytes available, want %d less both reservations", withIds, available, startAvailable)
			}
			if mirrored := model.Testing_NetEscrowByteCount(ctx, balanceId); mirrored != 2*MinContractTransferByteCount {
				t.Fatalf("withIds=%t: the Redis mirror holds %d bytes, want both reservations", withIds, mirrored)
			}

			// the expiry sweep closes both unused
			count, err := model.ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 10, 1, 0, 0)
			if err != nil || count != 2 {
				t.Fatalf("withIds=%t: the sweep closed %d contracts, %v; want both", withIds, count, err)
			}
			for contractId := range signed {
				state := f.networkEscrowState(t, contractId)
				if !closed(contractId) || state.debitByteCount != 0 || state.sweepByteCount != 0 {
					t.Fatalf("withIds=%t: unused contract closed=%t debit=%d payout=%d, want closed with nothing moved", withIds, closed(contractId), state.debitByteCount, state.sweepByteCount)
				}
			}
			if pending := model.GetOpenTransferByteCount(ctx, f.windowNetworkId); pending != 0 {
				t.Fatalf("withIds=%t: %d bytes still reserved after both closed", withIds, pending)
			}
			// the payer's debit worker, which the sweep's settlement schedules,
			// applies the two empty debits and releases both reservations
			var after *server.Id
			for page := 0; ; page += 1 {
				result, err := model.FlushTransferDebits(ctx, int(balanceId[15])%model.TransferDebitShardCount, after, 16)
				if err != nil || result.Failed != 0 || result.Busy != 0 {
					t.Fatalf("withIds=%t: the debit worker failed: %+v, %v", withIds, result, err)
				}
				if !result.More || 16 <= page {
					break
				}
				after = result.LastBalanceId
			}
			if available := model.GetActiveTransferBalanceByteCount(ctx, f.windowNetworkId); available != startAvailable {
				t.Fatalf("withIds=%t: %d bytes available after both closed, want the starting %d", withIds, available, startAvailable)
			}
			if mirrored := model.Testing_NetEscrowByteCount(ctx, balanceId); mirrored != 0 {
				t.Fatalf("withIds=%t: the Redis mirror still holds %d bytes", withIds, mirrored)
			}
			if balance := networkEscrowBalanceByteCount(t, f); balance != startBalance {
				t.Fatalf("withIds=%t: the balance is %d bytes, want the starting %d: nothing debited", withIds, balance, startBalance)
			}
		}
	})
}
