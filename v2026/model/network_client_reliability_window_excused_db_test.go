package model

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Two networks over nine 15-minute buckets, written by the window task from
// client_reliability rows:
//   - buckets 0, 2, 5, 7 and 8: both networks report
//   - bucket 1: only network a reports; network b is out, its own outage
//   - buckets 3 and 4: both report, but the fleet's valid count falls under
//     0.95x its trailing median, so every block is excused as a platform
//     event and no network has a row
//   - bucket 6: nothing was drained, so no network has a row
//   - bucket 8 is the newest, which the window drops
//
// Network a has two clients on their own addresses, weight 2 in each bucket,
// and network b one client, weight 1. Each address is in its own /29, which
// the address hash groups (server.ClientIpHashForAddr).
type reliabilityWindowExcusedFixture struct {
	networkIdA    server.Id
	networkIdB    server.Id
	bucketNumber0 int64
}

const reliabilityWindowExcusedFixtureBucketCount = 9

// The buckets returned: 0 to 7. Buckets 3, 4 and 6 have no row for any network.
var reliabilityWindowExcusedFixtureExcused = []bool{false, false, false, true, true, false, true, false}

func newReliabilityWindowExcusedFixture(ctx context.Context) *reliabilityWindowExcusedFixture {
	blockCountPerBucket := int64(ReliabilityBlockCountPerBucket())
	// a fixed bucket, so nothing depends on the clock
	bucketNumber0 := int64(1_933_000)
	blockNumber0 := bucketNumber0 * blockCountPerBucket
	blockCount := reliabilityWindowExcusedFixtureBucketCount * blockCountPerBucket

	stats := &ClientReliabilityStats{
		ConnectionEstablishedCount: 1,
		ProvideEnabledCount:        1,
		ReceiveMessageCount:        1,
	}
	report := func(networkId server.Id, ip string, bucketIndexes ...int64) {
		clientId := server.NewId()
		clientAddressHash := server.ClientIpHashForAddr(netip.MustParseAddr(ip))
		for _, bucketIndex := range bucketIndexes {
			AddClientReliabilityStatsRange(
				ctx,
				networkId,
				clientId,
				clientAddressHash,
				reliabilityBlockTime(blockNumber0+bucketIndex*blockCountPerBucket),
				reliabilityBlockTime(blockNumber0+(bucketIndex+1)*blockCountPerBucket-1),
				stats,
			)
		}
	}

	networkIdA := server.NewId()
	networkIdB := server.NewId()
	report(networkIdA, "192.0.2.8", 0, 1, 2, 3, 4, 5, 7, 8)
	report(networkIdA, "192.0.2.16", 0, 1, 2, 3, 4, 5, 7, 8)
	report(networkIdB, "192.0.2.24", 0, 2, 3, 4, 5, 7, 8)

	// The fleet's valid count per drained block, as the rollup records it, for
	// a fleet of 1000 with an hour of history before bucket 0. In buckets 3
	// and 4 it falls to 300. Bucket 6 was never drained, so it has no count.
	server.Tx(ctx, func(tx server.PgTx) {
		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for blockNumber := blockNumber0 - 60; blockNumber < blockNumber0+blockCount; blockNumber += 1 {
				validClientCount := 1000
				if blockNumber0 <= blockNumber {
					switch (blockNumber - blockNumber0) / blockCountPerBucket {
					case 3, 4:
						validClientCount = 300
					case 6:
						continue
					}
				}
				batch.Queue(
					`INSERT INTO client_reliability_block (block_number, client_count, valid_client_count) VALUES ($1, $2, $3)`,
					blockNumber,
					validClientCount+100,
					validClientCount,
				)
			}
		})
	})

	UpdateNetworkReliabilityWindow(
		ctx,
		reliabilityBlockTime(blockNumber0),
		reliabilityBlockTime(blockNumber0+blockCount-1),
		false,
	)

	return &reliabilityWindowExcusedFixture{
		networkIdA:    networkIdA,
		networkIdB:    networkIdB,
		bucketNumber0: bucketNumber0,
	}
}

// The window as GET /network/reliability encodes it, with its `excused` flags
// read from the JSON.
func testingReadReliabilityWindow(
	t testing.TB,
	ctx context.Context,
	fixture *reliabilityWindowExcusedFixture,
	networkId server.Id,
) (window *ReliabilityWindow, excused []bool, hasExcused bool) {
	t.Helper()
	window = getNetworkReliabilityWindow(ctx, networkId, nil)
	if window.MinBucketNumber != fixture.bucketNumber0 || window.MaxBucketNumber != fixture.bucketNumber0+reliabilityWindowExcusedFixtureBucketCount-1 {
		t.Fatalf("window buckets [%d, %d), want [%d, %d)", window.MinBucketNumber, window.MaxBucketNumber, fixture.bucketNumber0, fixture.bucketNumber0+reliabilityWindowExcusedFixtureBucketCount-1)
	}
	n := reliabilityWindowExcusedFixtureBucketCount - 1
	if len(window.ReliabilityWeights) != n || len(window.ClientCounts) != n || len(window.TotalClientCounts) != n {
		t.Fatalf("window lengths %d, %d, %d, want %d", len(window.ReliabilityWeights), len(window.ClientCounts), len(window.TotalClientCounts), n)
	}

	body, err := json.Marshal(window)
	if err != nil {
		t.Fatalf("encode window: %v", err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode window: %v", err)
	}
	var raw json.RawMessage
	raw, hasExcused = fields["excused"]
	if hasExcused {
		if err := json.Unmarshal(raw, &excused); err != nil {
			t.Fatalf("decode excused %s: %v", raw, err)
		}
	}
	return
}

func testingAssertReliabilityWindowMean(t testing.TB, network string, window *ReliabilityWindow, want float64) {
	t.Helper()
	if d := window.MeanReliabilityWeight - want; d < -1e-9 || 1e-9 < d {
		t.Errorf("network %s: mean %v, want %v", network, window.MeanReliabilityWeight, want)
	}
}

// Buckets 3 and 4 are fully excused and bucket 6 was never drained, so no
// network has a row for them. They used to read as 0 for every network, a
// dip at the same moment on every chart, and lowered every mean. Each now
// takes the weight and both client counts of the network's bucket before it,
// and the mean is that of the real buckets.
func TestNetworkReliabilityWindowExcusedBucketNotZero(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fixture := newReliabilityWindowExcusedFixture(ctx)
		testingResetReliabilityWindowPresences()

		for _, c := range []struct {
			network     string
			networkId   server.Id
			weight      float64
			clientCount int
			// real buckets 0, 1, 2, 5 and 7; network b's bucket 1 is 0
			mean float64
		}{
			{network: "a", networkId: fixture.networkIdA, weight: 2, clientCount: 2, mean: 2},
			{network: "b", networkId: fixture.networkIdB, weight: 1, clientCount: 1, mean: 0.8},
		} {
			window, _, _ := testingReadReliabilityWindow(t, ctx, fixture, c.networkId)
			for _, bucketIndex := range []int{3, 4, 6} {
				if window.ReliabilityWeights[bucketIndex] != c.weight {
					t.Errorf("network %s: bucket %d weight %v, want %v", c.network, bucketIndex, window.ReliabilityWeights[bucketIndex], c.weight)
				}
				if window.ClientCounts[bucketIndex] != c.clientCount || window.TotalClientCounts[bucketIndex] != c.clientCount {
					t.Errorf("network %s: bucket %d client counts %d of %d, want %d of %d", c.network, bucketIndex, window.ClientCounts[bucketIndex], window.TotalClientCounts[bucketIndex], c.clientCount, c.clientCount)
				}
			}
			testingAssertReliabilityWindowMean(t, c.network, window, c.mean)
		}
	})
}

// Bucket 1 has a row for network a only: network b was out. That is b's own
// outage, so it stays 0, is not excused, and counts in b's mean.
func TestNetworkReliabilityWindowOwnOutageStaysZero(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fixture := newReliabilityWindowExcusedFixture(ctx)
		testingResetReliabilityWindowPresences()

		window, excused, hasExcused := testingReadReliabilityWindow(t, ctx, fixture, fixture.networkIdB)
		if window.ReliabilityWeights[1] != 0 || window.ClientCounts[1] != 0 || window.TotalClientCounts[1] != 0 {
			t.Errorf("network b: own outage bucket 1 reads weight %v, client counts %d of %d, want 0", window.ReliabilityWeights[1], window.ClientCounts[1], window.TotalClientCounts[1])
		}
		if !hasExcused || len(excused) <= 1 || excused[1] {
			t.Errorf("network b: own outage bucket 1 excused flags %v (present %t), want present and false at 1", excused, hasExcused)
		}
		// (1 + 0 + 1 + 1 + 1) / 5: bucket 1 counts as 0, the excused buckets not at all
		testingAssertReliabilityWindowMean(t, "b", window, 0.8)
	})
}

// The `excused` flags mark exactly the buckets no network has a row for, one
// per bucket, for every network. The second read answers buckets 3, 4 and 6
// from the process cache.
func TestNetworkReliabilityWindowExcusedFlagsOnlyFilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fixture := newReliabilityWindowExcusedFixture(ctx)
		testingResetReliabilityWindowPresences()

		for _, c := range []struct {
			network   string
			networkId server.Id
		}{
			{network: "a", networkId: fixture.networkIdA},
			{network: "b", networkId: fixture.networkIdB},
		} {
			_, excused, hasExcused := testingReadReliabilityWindow(t, ctx, fixture, c.networkId)
			if !hasExcused {
				t.Errorf("network %s: the window has no excused flags, want %v", c.network, reliabilityWindowExcusedFixtureExcused)
				continue
			}
			if !slices.Equal(excused, reliabilityWindowExcusedFixtureExcused) {
				t.Errorf("network %s: excused flags %v, want %v", c.network, excused, reliabilityWindowExcusedFixtureExcused)
			}
		}
	})
}

// A network with no rows returns an empty window, and its flags encode as an
// empty list, never null.
func TestNetworkReliabilityWindowEmptyExcused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		testingResetReliabilityWindowPresences()
		window := getNetworkReliabilityWindow(ctx, server.NewId(), nil)
		body, err := json.Marshal(window)
		if err != nil {
			t.Fatalf("encode window: %v", err)
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatalf("decode window: %v", err)
		}
		if raw := string(fields["excused"]); raw != "[]" {
			t.Fatalf("empty window excused %q, want []", raw)
		}
	})
}
