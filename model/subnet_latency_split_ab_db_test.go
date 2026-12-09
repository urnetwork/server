// The reliability drain stores the latency split's shares for the treated half
// of a final block, once, and every reliability sum reads them: a re-drain
// keeps the stored shares, and the running aggregate gives each treated row its
// share and each control row 1/k.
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
			subnetLatencySplitSnapshots.readConnections = func(ctx context.Context) (map[subnetLatencyConnectionKey]subnetLatencyConnection, error) {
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

		readShares := func() map[server.Id]*int64 {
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
		shares := readShares()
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
		shares = readShares()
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
	})
}
