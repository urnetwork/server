// The latency split's reads and its shadow after an export, against a
// database: the newest drained block's valid rows with each connection's
// latency and throughput, the median of each provider's newest successful URL
// probe tcp times, the shadow computed once per interval and published, the
// read-only listing of the members flagged as possibly providing through
// another provider, and the export's scores left as they were.
package model

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

type subnetLatencySplitDbFixture struct {
	clientIds   []server.Id
	networkId   server.Id
	blockNumber int64
	now         time.Time
}

// Four providers in the newest drained block: three on one hash, at URL tcp
// medians of 100, 120 and 230 ms, and one alone; plus an invalid row on the
// shared hash that no split counts.
func newSubnetLatencySplitDbFixture(t testing.TB) *subnetLatencySplitDbFixture {
	t.Helper()
	ctx := t.Context()
	f := &subnetLatencySplitDbFixture{
		networkId: server.NewId(),
		now:       server.NowUtc().Truncate(time.Millisecond),
	}
	for range 5 {
		f.clientIds = append(f.clientIds, server.NewId())
	}
	f.blockNumber = reliabilityBlockNumber(f.now) - 2
	handlerId := CreateNetworkClientHandler(ctx)
	sharedHash := []byte{0xa1, 0x01}
	ownHash := []byte{0xa2, 0x02}
	hashes := [][]byte{sharedHash, sharedHash, sharedHash, ownHash, sharedHash}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO client_reliability_rollup (singleton_id, max_drained_block, update_time)
			VALUES (1, $1, $2)
			ON CONFLICT (singleton_id) DO UPDATE
			SET max_drained_block = EXCLUDED.max_drained_block, update_time = EXCLUDED.update_time`,
			f.blockNumber, f.now))
		for i, clientId := range f.clientIds {
			valid := i < 4
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO client_reliability (
					block_number, client_address_hash, network_id, client_id,
					connection_established_count, provide_enabled_count, receive_message_count,
					send_byte_count, receive_byte_count, valid
				) VALUES ($1, $2, $3, $4, 1, 1, 1, $5, $6, $7)`,
				f.blockNumber, hashes[i], f.networkId, clientId, int64(60_000*(i+1)), int64(30_000), valid))
			connectionId := server.NewId()
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_connection
					(client_id, connection_id, connect_time, connection_host, connection_service, connection_block,
					 client_address_hash, handler_id, ip_version, ip_family_intent)
				VALUES ($1, $2, $3, 'fixture', 'connect', 'fixture', $4, $5, 4, 4)`,
				clientId, connectionId, f.now.Add(-time.Hour), hashes[i], handlerId))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, $2, 1)`,
				connectionId, 20+10*i))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, $2, 1)`,
				connectionId, int64(1e8)))
		}
		insertRun := func(clientId server.Id, measuredAt time.Time, okCount int, tcpMillis any) {
			evidence := map[string]any{"tcp_ms": tcpMillis}
			encoded, err := json.Marshal(evidence)
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO provider_egress_health_history
					(run_id, client_id, measured_at, ok_count, total_count, class_results, tls_authentication_failure, url_probe, url_probe_evidence, url_probe_policy_version)
				VALUES ($1, $2, $3, $4, 1, '{}', false, true, $5::jsonb, $6)`,
				server.NewId(), clientId, measuredAt.UTC(), okCount, string(encoded), SelectedProviderUrlProbePolicyVersion()))
		}
		// the first provider: the newest three successful runs are 90, 100
		// and 140, median 100; an older run, a failed run and a run outside
		// the window do not count
		insertRun(f.clientIds[0], f.now.Add(-5*time.Minute), 1, 100)
		insertRun(f.clientIds[0], f.now.Add(-10*time.Minute), 0, 5)
		insertRun(f.clientIds[0], f.now.Add(-15*time.Minute), 1, 140)
		insertRun(f.clientIds[0], f.now.Add(-20*time.Minute), 1, 90)
		insertRun(f.clientIds[0], f.now.Add(-25*time.Minute), 1, 400)
		insertRun(f.clientIds[0], f.now.Add(-2*time.Hour), 1, 1)
		insertRun(f.clientIds[1], f.now.Add(-5*time.Minute), 1, 120)
		insertRun(f.clientIds[2], f.now.Add(-5*time.Minute), 1, 230)
		insertRun(f.clientIds[3], f.now.Add(-5*time.Minute), 1, 70)
		// a run without a numeric tcp time does not count
		insertRun(f.clientIds[3], f.now.Add(-3*time.Minute), 1, "n/a")
	}, server.TxReadCommitted)
	return f
}

func TestSubnetLatencySplitReadsTheDrainedBlockAndUrlLatencies(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newSubnetLatencySplitDbFixture(t)

		blockNumber, ok, err := readSubnetLatencyDrainedBlock(ctx)
		if err != nil || !ok || blockNumber != f.blockNumber {
			t.Fatalf("drained block %d, %t, %v; want %d", blockNumber, ok, err, f.blockNumber)
		}
		rows, err := readSubnetLatencyBlockRows(ctx, blockNumber)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 4 {
			t.Fatalf("rows = %d, want the 4 valid ones", len(rows))
		}
		for _, row := range rows {
			index := -1
			for i, clientId := range f.clientIds {
				if clientId == row.clientId {
					index = i
				}
			}
			if index < 0 || 4 <= index {
				t.Fatalf("an unexpected row %+v", row)
			}
			if row.connectMillis == nil || *row.connectMillis != float64(20+10*index) || row.capacityBytesPerSecond != 1e8 {
				t.Fatalf("row %d connect %v capacity %f", index, row.connectMillis, row.capacityBytesPerSecond)
			}
			if row.byteCount != int64(60_000*(index+1)) || row.networkId != f.networkId {
				t.Fatalf("row %d bytes %d network %s", index, row.byteCount, row.networkId)
			}
		}

		urlTcpMillis, err := readSubnetLatencyUrlTcpMillis(ctx, f.now, DefaultSubnetLatencySplitSettings())
		if err != nil {
			t.Fatal(err)
		}
		want := map[server.Id]float64{f.clientIds[0]: 100, f.clientIds[1]: 120, f.clientIds[2]: 230, f.clientIds[3]: 70}
		for clientId, millis := range want {
			if urlTcpMillis[clientId] != millis {
				t.Fatalf("url latency of %s = %f, want %f (all %v)", clientId, urlTcpMillis[clientId], millis, urlTcpMillis)
			}
		}
		if _, ok := urlTcpMillis[f.clientIds[4]]; ok {
			t.Fatalf("a provider without runs has a url latency")
		}

		listedBlock, members, err := ListSubnetLatencyRecursiveMembers(ctx, 2)
		if err != nil || listedBlock != f.blockNumber {
			t.Fatalf("listing block %d, %v", listedBlock, err)
		}
		if len(members) != 1 || members[0].ClientId != f.clientIds[2] || members[0].LatencyMillis != 230 || members[0].LowestMillis != 100 || members[0].SubnetMembers != 3 || math.Abs(members[0].Ratio-2.3) > 1e-9 {
			t.Fatalf("recursive members %+v, want the 230 ms provider of three", members)
		}
	})
}

func TestSubnetLatencyShadowRunsOncePerIntervalAndLeavesTheScores(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newSubnetLatencySplitDbFixture(t)
		locationClientScores := subnetLatencyShadowTestScores(f.clientIds[:4])
		before := subnetLatencyShadowTestCopyScores(locationClientScores)
		previous := subnetLatencyShadowMetrics.summary

		runSubnetLatencyShadow(ctx, locationClientScores, f.now)
		summary := func() *subnetLatencyShadowSummary {
			subnetLatencyShadowMetrics.stateLock.Lock()
			defer subnetLatencyShadowMetrics.stateLock.Unlock()
			return subnetLatencyShadowMetrics.summary
		}()
		if summary == nil || summary == previous || summary.blockNumber != f.blockNumber {
			t.Fatalf("the shadow did not publish a computation of block %d", f.blockNumber)
		}
		if summary.sharedSubnets != 1 || summary.cutoffMembers != 1 || summary.recursiveMember != 1 {
			t.Fatalf("shared %d cut off %d recursive %d", summary.sharedSubnets, summary.cutoffMembers, summary.recursiveMember)
		}
		if after := subnetLatencyShadowTestCopyScores(locationClientScores); !reflect.DeepEqual(before, after) {
			t.Fatalf("the shadow changed the export's scores")
		}

		// a second export within the interval does not compute again
		runSubnetLatencyShadow(ctx, locationClientScores, f.now.Add(time.Second))
		again := func() *subnetLatencyShadowSummary {
			subnetLatencyShadowMetrics.stateLock.Lock()
			defer subnetLatencyShadowMetrics.stateLock.Unlock()
			return subnetLatencyShadowMetrics.summary
		}()
		if again != summary {
			t.Fatalf("a second export within the interval computed the shadow again")
		}
	})
}
