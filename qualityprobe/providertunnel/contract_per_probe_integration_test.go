package providertunnel

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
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
		originContractCounts := map[server.Id]int{}
		originByteCounts := map[int64]int{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `SELECT source_id, transfer_byte_count FROM transfer_contract
				WHERE destination_id = $1 AND companion_contract_id IS NULL`, stack.providerClientId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var sourceId server.Id
					var transferByteCount int64
					server.Raise(rows.Scan(&sourceId, &transferByteCount))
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
	})
}
