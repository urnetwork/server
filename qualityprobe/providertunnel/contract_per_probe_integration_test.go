package providertunnel

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The root cause of half of the prober's contracts, end to end through the
// real exchange, provider NAT, local authority and contract store.
//
// Each probe opens a tunnel, makes a URL load that carries a few kilobytes
// and closes the tunnel. Under the Network relationship each probe's window
// client took its opening 1 MiB contract and in the same step requested a
// 32.75 MiB successor, which nothing ever used: two origin contracts per
// probe. Each probe now opens exactly one origin contract, its opening 1 MiB,
// and the probes' loads, returns and teardown are unchanged.
//
// Each probe's measurement stays its own: its bytes ride the contract its own
// derived client opened, never another probe's, so every probe still waits
// for its opening contract as before. And the payer is billed exactly what
// the probes carried: every escrow settles, each probe's contract pays out
// its probe's bytes, and the probe network's balance falls by the payouts
// alone.
func TestProviderTunnelProbesOpenOneOriginContractEach(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		stack, closeStack := newTeardownReturnStack(tb, ctx)
		defer closeStack()
		// a URL probe's tunnel: data-only, with the shared contract ramp
		cfg := stack.cfg
		cfg.ContractReservationByteCount = 0

		const probeCount = 3
		for probe := range probeCount {
			tunnel, err := Open(ctx, cfg, connect.Id(stack.providerClientId))
			if err != nil {
				tb.Fatal(err)
			}
			client := tunnel.HttpClientForHosts(20*time.Second, []string{stack.payloadHost})
			response, err := client.Get(stack.payloadUrl)
			if err != nil {
				tunnel.Close()
				tb.Fatalf("probe %d: provider DNS/TLS payload: %v", probe, err)
			}
			if _, err := io.ReadFull(response.Body, make([]byte, 16*1024)); err != nil {
				response.Body.Close()
				tunnel.Close()
				tb.Fatalf("probe %d: payload prefix: %v", probe, err)
			}
			response.Body.Close()
			if err := tunnel.Close(); err != nil {
				tb.Fatalf("probe %d: joined retirement: %v", probe, err)
			}
		}
		stack.requireRetiredAfterFlowsEnded(tb)

		// every origin contract to the provider: the probes' derived clients
		// are its only sources
		originContractSources := map[server.Id]server.Id{}
		originContractCounts := map[server.Id]int{}
		originByteCounts := map[int64]int{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `SELECT contract_id, source_id, transfer_byte_count FROM transfer_contract
				WHERE destination_id = $1 AND companion_contract_id IS NULL`, stack.providerClientId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var contractId server.Id
					var sourceId server.Id
					var transferByteCount int64
					server.Raise(rows.Scan(&contractId, &sourceId, &transferByteCount))
					originContractSources[contractId] = sourceId
					originContractCounts[sourceId] += 1
					originByteCounts[transferByteCount] += 1
				}
			})
		})
		if len(originContractCounts) != probeCount {
			tb.Fatalf("%d probes reached the provider from %d derived clients, want one each", probeCount, len(originContractCounts))
		}
		for sourceId, count := range originContractCounts {
			if count != 1 {
				tb.Fatalf("a probe's derived client %s opened %d origin contracts, want its one opening contract (grants by size: %v)",
					sourceId, count, originByteCounts)
			}
		}
		openingByteCount := int64(connect.DefaultContractManagerSettings().InitialContractTransferByteCount)
		if originByteCounts[openingByteCount] != probeCount {
			tb.Fatalf("origin grants by size %v, want %d opening contracts of %d bytes", originByteCounts, probeCount, openingByteCount)
		}

		// settle everything the probe network pays for, the provider's
		// returns included
		var payout, balance, unsettled int64
		settlementDeadline := time.Now().Add(20 * time.Second)
		for {
			if err := model.ForceCloseAllOpenContractIds(ctx, server.NowUtc().Add(time.Second)); err != nil {
				tb.Fatal("settlement", err)
			}
			for shard := range model.TransferDebitShardCount {
				if _, err := model.FlushTransferDebits(ctx, shard, nil, 64); err != nil {
					tb.Fatal("asynchronous payer debit", err)
				}
			}
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT
					(SELECT COALESCE(SUM(sweep.payout_byte_count),0)::bigint FROM transfer_escrow_sweep sweep JOIN transfer_contract tc USING (contract_id) WHERE tc.payer_network_id=$1),
					(SELECT count(*) FROM transfer_escrow te JOIN transfer_contract tc USING (contract_id) WHERE tc.payer_network_id=$1 AND NOT te.settled)`, stack.sourceNetworkId).Scan(&payout, &unsettled))
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(SUM(balance_byte_count),0) FROM transfer_balance WHERE network_id=$1 AND active=true AND start_time<=$2 AND $2<end_time`, stack.sourceNetworkId, server.NowUtc()).Scan(&balance))
			})
			if unsettled == 0 {
				break
			}
			if time.Now().After(settlementDeadline) {
				tb.Fatalf("settlement did not finish: %d escrows unsettled", unsettled)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if payout <= 0 || balance != (8<<30)-payout {
			tb.Fatalf("payer ledger mismatch: payout=%d balance=%d", payout, balance)
		}

		// each probe's own contract carried, and was paid for, that probe's
		// bytes
		originPayouts := map[server.Id]int64{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `SELECT tc.contract_id, COALESCE(SUM(sweep.payout_byte_count),0)::bigint FROM transfer_contract tc
				LEFT JOIN transfer_escrow_sweep sweep ON sweep.contract_id = tc.contract_id
				WHERE tc.destination_id = $1 AND tc.companion_contract_id IS NULL AND tc.payer_network_id = $2
				GROUP BY tc.contract_id`, stack.providerClientId, stack.sourceNetworkId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var contractId server.Id
					var contractPayout int64
					server.Raise(rows.Scan(&contractId, &contractPayout))
					originPayouts[contractId] = contractPayout
				}
			})
		})
		if len(originPayouts) != len(originContractSources) {
			tb.Fatalf("the probe network pays for %d of the %d origin contracts", len(originPayouts), len(originContractSources))
		}
		for contractId, contractPayout := range originPayouts {
			if contractPayout <= 0 {
				tb.Fatalf("the origin contract of derived client %s paid out %d bytes, want its probe's bytes",
					originContractSources[contractId], contractPayout)
			}
		}
	})
}
