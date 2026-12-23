// The reliability drain stores the latency split's shares for the treated half
// of a final block, or for every subnet of a block from the date in the code on,
// once, and every reliability sum reads them: a re-drain keeps the stored shares,
// and the running aggregate gives each row with a share that share and each
// control row 1/k.
package model

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func TestReliabilityDrainStoresTheLatencySplitOnceAndTheSumsReadIt(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		urlLatencies := map[server.Id]float64{}
		func() {
			subnetLatencySplitSnapshots.stateLock.Lock()
			defer subnetLatencySplitSnapshots.stateLock.Unlock()
			previousUrl, previousConnections := subnetLatencySplitSnapshots.readUrl, subnetLatencySplitSnapshots.readConnections
			subnetLatencySplitSnapshots.snapshot = nil
			subnetLatencySplitSnapshots.readUrl = func(ctx context.Context, now time.Time, settings *SubnetLatencySplitSettings) (map[server.Id]float64, error) {
				return urlLatencies, nil
			}
			subnetLatencySplitSnapshots.readConnections = func(ctx context.Context, minDisconnectTime time.Time) (map[subnetLatencyConnectionKey]subnetLatencyConnection, error) {
				return map[subnetLatencyConnectionKey]subnetLatencyConnection{}, nil
			}
			t.Cleanup(func() {
				subnetLatencySplitSnapshots.stateLock.Lock()
				defer subnetLatencySplitSnapshots.stateLock.Unlock()
				subnetLatencySplitSnapshots.snapshot = nil
				subnetLatencySplitSnapshots.readUrl, subnetLatencySplitSnapshots.readConnections = previousUrl, previousConnections
			})
		}()
		resetSnapshot := func() {
			subnetLatencySplitSnapshots.stateLock.Lock()
			defer subnetLatencySplitSnapshots.stateLock.Unlock()
			subnetLatencySplitSnapshots.snapshot = nil
		}

		blockNumber := reliabilityBlockNumber(server.NowUtc()) - 3
		// the date for every subnet lies between two blocks of the present, so
		// the test doesn't depend on when it runs
		everySubnetFrom := subnetLatencySplitEverySubnetFrom
		t.Cleanup(func() {
			subnetLatencySplitEverySubnetFrom = everySubnetFrom
		})
		subnetLatencySplitEverySubnetFrom = reliabilityBlockTime(blockNumber + 1)
		networkId := server.NewId()
		treated := make([]byte, 32)
		treated[0] = 0x81
		control := make([]byte, 32)
		control[0] = 0x01
		clientIds := []server.Id{}
		for range 5 {
			clientIds = append(clientIds, server.NewId())
		}
		hashes := [][]byte{treated, treated, treated, control, control}
		// the treated subnet at 100, 110 and 150 ms: the last is cut off
		urlLatencies[clientIds[0]] = 100
		urlLatencies[clientIds[1]] = 110
		urlLatencies[clientIds[2]] = 150
		urlLatencies[clientIds[3]] = 100
		urlLatencies[clientIds[4]] = 300
		fields := map[string]string{}
		for i, clientId := range clientIds {
			prefix := fmt.Sprintf("%s:%s:%s:", hex.EncodeToString(hashes[i]), networkId, clientId)
			fields[prefix+fmt.Sprint(reliabilityCounterConnectionEstablished)] = "1"
			fields[prefix+fmt.Sprint(reliabilityCounterProvideEnabled)] = "1"
			fields[prefix+fmt.Sprint(reliabilityCounterReceiveMessage)] = "3"
			fields[prefix+fmt.Sprint(reliabilityCounterSendByte)] = "60000"
		}
		upsertClientReliabilityStatsBlock(ctx, blockNumber, fields)

		readShares := func(blockNumber int64) map[server.Id]*int64 {
			shares := map[server.Id]*int64{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT client_id, latency_share_ppb FROM client_reliability WHERE block_number = $1 AND client_id = ANY($2)`, blockNumber, clientIds)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var clientId server.Id
						var ppb *int64
						server.Raise(result.Scan(&clientId, &ppb))
						shares[clientId] = ppb
					}
				})
			})
			return shares
		}
		shares := readShares(blockNumber)
		if len(shares) != 5 {
			t.Fatalf("rows %d, want 5", len(shares))
		}
		if shares[clientIds[3]] != nil || shares[clientIds[4]] != nil {
			t.Fatalf("a control row stored a share")
		}
		if shares[clientIds[0]] == nil || shares[clientIds[1]] == nil || shares[clientIds[2]] == nil {
			t.Fatalf("a treated row stored no share")
		}
		if *shares[clientIds[2]] != 0 || *shares[clientIds[0]]+*shares[clientIds[1]]+*shares[clientIds[2]] != subnetLatencyShareScale {
			t.Fatalf("treated shares %d %d %d", *shares[clientIds[0]], *shares[clientIds[1]], *shares[clientIds[2]])
		}
		stored := []int64{*shares[clientIds[0]], *shares[clientIds[1]], *shares[clientIds[2]]}

		// a re-drain under other latencies keeps the shares already stored
		urlLatencies[clientIds[0]] = 300
		urlLatencies[clientIds[2]] = 90
		resetSnapshot()
		upsertClientReliabilityStatsBlock(ctx, blockNumber, fields)
		shares = readShares(blockNumber)
		for i := range stored {
			if *shares[clientIds[i]] != stored[i] {
				t.Fatalf("a re-drain changed a stored share: %d to %d", stored[i], *shares[clientIds[i]])
			}
		}

		// the running aggregate reads the stored shares, and 1/k elsewhere
		rels := map[server.Id]float64{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, reliabilityRunningAggSql, blockNumber, blockNumber+1, []int64{})
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkIdRead, clientId server.Id
					var ind, rel float64
					server.Raise(result.Scan(&networkIdRead, &clientId, &ind, &rel))
					if networkIdRead == networkId {
						rels[clientId] = rel
					}
				}
			})
		})
		for i := range stored {
			if math.Abs(rels[clientIds[i]]-float64(stored[i])/float64(subnetLatencyShareScale)) > 1e-12 {
				t.Fatalf("treated rel %f, want its stored share %d", rels[clientIds[i]], stored[i])
			}
		}
		for _, clientId := range clientIds[3:] {
			if math.Abs(rels[clientId]-0.5) > 1e-12 {
				t.Fatalf("control rel %f, want 1/k = 0.5", rels[clientId])
			}
		}

		// the first block at the date stores the shares of both subnets
		upsertClientReliabilityStatsBlock(ctx, blockNumber+1, fields)
		shares = readShares(blockNumber + 1)
		if len(shares) != 5 {
			t.Fatalf("rows at the date %d, want 5", len(shares))
		}
		for _, subnetClientIds := range [][]server.Id{clientIds[:3], clientIds[3:]} {
			total := int64(0)
			for _, clientId := range subnetClientIds {
				if shares[clientId] == nil {
					t.Fatalf("a row stored no share at the date for every subnet")
				}
				total += *shares[clientId]
			}
			if total != subnetLatencyShareScale {
				t.Fatalf("a subnet's shares at the date sum to %d, want %d", total, subnetLatencyShareScale)
			}
		}
	})
}

// The drain's snapshot reads a provider's latency test from any of its
// connections on a hash, open or closed since minDisconnectTime, as the shadow
// does (readSubnetLatencyBlockRows).
func TestSubnetLatencyConnectionsReadTheNewestMeasuredConnection(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Millisecond)
		handlerId := CreateNetworkClientHandler(ctx)
		hash := []byte{0xc1, 0x01}
		clientIds := []server.Id{}
		for range 4 {
			clientIds = append(clientIds, server.NewId())
		}
		minDisconnectTime := now.Add(-time.Hour)
		closedRecently := now.Add(-10 * time.Minute)
		closedLongAgo := now.Add(-2 * time.Hour)
		type connection struct {
			clientId       server.Id
			connectTime    time.Time
			disconnectTime *time.Time
			latencyMillis  int
			bytesPerSecond int64
		}
		connections := []connection{
			// two transports on the hash: the newer is never tested
			{clientIds[0], now.Add(-2 * time.Hour), nil, 25, 5e7},
			{clientIds[0], now.Add(-time.Hour), nil, 0, 0},
			// closed since minDisconnectTime
			{clientIds[1], now.Add(-3 * time.Hour), &closedRecently, 40, 6e7},
			// closed before it
			{clientIds[2], now.Add(-3 * time.Hour), &closedLongAgo, 50, 7e7},
			// two tested: the newer test
			{clientIds[3], now.Add(-2 * time.Hour), nil, 30, 1e7},
			{clientIds[3], now.Add(-time.Hour), nil, 35, 2e7},
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for _, c := range connections {
				connectionId := server.NewId()
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client_connection
						(client_id, connection_id, connected, connect_time, disconnect_time, connection_host, connection_service, connection_block,
						 client_address_hash, handler_id, ip_version, ip_family_intent)
					VALUES ($1, $2, $3, $4, $5, 'fixture', 'connect', 'fixture', $6, $7, 4, 4)`,
					c.clientId, connectionId, c.disconnectTime == nil, c.connectTime, c.disconnectTime, hash, handlerId))
				if 0 < c.latencyMillis {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, $2, 1)`,
						connectionId, c.latencyMillis))
				}
				if 0 < c.bytesPerSecond {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, $2, 1)`,
						connectionId, c.bytesPerSecond))
				}
			}
		}, server.TxReadCommitted)

		read, err := readSubnetLatencyConnections(ctx, minDisconnectTime)
		if err != nil {
			t.Fatal(err)
		}
		want := map[int][2]float64{0: {25, 5e7}, 1: {40, 6e7}, 3: {35, 2e7}}
		for i, clientId := range clientIds {
			got, ok := read[subnetLatencyConnectionKey{clientId: clientId, clientAddressHash: string(hash)}]
			w, wantOk := want[i]
			if ok != wantOk {
				t.Fatalf("provider %d read %t, want %t", i, ok, wantOk)
			}
			if !ok {
				continue
			}
			if got.connectMillis == nil || *got.connectMillis != w[0] || got.capacityBytesPerSecond != w[1] {
				t.Fatalf("provider %d reads %v %f, want %v", i, got.connectMillis, got.capacityBytesPerSecond, w)
			}
		}
	})
}
