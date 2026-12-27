// The latency split applied to stored reliability, tested on half the subnets
// until a date written here (owner 2026-12-09: "the reliability score should
// be allocated by the latency split with max latency cutoff"; the A/B "with the
// date for switching to all subnets written in the code").
//
// The drain (upsertClientReliabilityStatsBlock) splits each final block's
// subnets that the split applies to and stores each valid row's share in
// client_reliability.latency_share_ppb, parts per billion that sum to exactly
// a billion per subnet and block. Every reliability sum reads a row's stored
// share where it has one and 1/k where it does not, so selection, which
// weights by reliability, follows the split with no change of its own.
//
// Which subnets: before subnetLatencySplitEverySubnetFrom, those whose keyed
// address hash has its first bit set (the treated half; the other half is the
// control); from that date, every subnet. A subnet with no provider measured,
// or of one valid provider, keeps 1/k either way, as the split itself does.
//
// The share is written once: the drain's upsert keeps a stored share over a
// later one, so a block re-drained after a crash keeps the contribution the
// running sums already hold. The latencies come from a snapshot each taskworker
// process reads at most every SnapshotMaxAge; a block drained without a usable
// snapshot stores no share and keeps 1/k.
package model

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// From this time every subnet's reliability follows the latency split; before
// it, only the treated half's. The A/B ends here with no deploy.
var subnetLatencySplitEverySubnetFrom = time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

// The arms of the test, as the metrics label them.
const (
	subnetLatencySplitArmTreated = "treated"
	subnetLatencySplitArmControl = "control"
)

// The arm of a subnet for a block at blockTime.
func subnetLatencySplitArm(clientAddressHash []byte, blockTime time.Time) string {
	if !blockTime.Before(subnetLatencySplitEverySubnetFrom) {
		return subnetLatencySplitArmTreated
	}
	if 0 < len(clientAddressHash) && clientAddressHash[0]&0x80 != 0 {
		return subnetLatencySplitArmTreated
	}
	return subnetLatencySplitArmControl
}

// A subnet's block in stored shares: a billion parts.
const subnetLatencyShareScale = int64(1_000_000_000)

// The shares in parts per billion, summing to exactly a billion: each share's
// floor, and the parts left to the largest remainders, ties to the earlier
// member.
func subnetLatencySharePpbs(shares []float64) []int64 {
	ppbs := make([]int64, len(shares))
	if len(shares) == 0 {
		return ppbs
	}
	remainders := make([]float64, len(shares))
	total := int64(0)
	for i, share := range shares {
		scaled := max(share, 0) * float64(subnetLatencyShareScale)
		ppbs[i] = int64(math.Floor(scaled))
		remainders[i] = scaled - float64(ppbs[i])
		total += ppbs[i]
	}
	// only members with a share take a part left: a member cut off keeps none
	order := []int{}
	for i, share := range shares {
		if 0 < share {
			order = append(order, i)
		}
	}
	if len(order) == 0 {
		return ppbs
	}
	slices.SortStableFunc(order, func(a int, b int) int {
		switch {
		case remainders[b] < remainders[a]:
			return -1
		case remainders[a] < remainders[b]:
			return 1
		}
		return a - b
	})
	// the floors lose less than one part each, so the parts left number fewer
	// than the members, and never go below zero: shares sum to at most 1 plus
	// rounding, which the floors take back
	for k := int64(0); k < subnetLatencyShareScale-total; k += 1 {
		ppbs[order[int(k)%len(order)]] += 1
	}
	return ppbs
}

// A provider's connection on one hash, as the snapshot holds it.
type subnetLatencyConnectionKey struct {
	clientId          server.Id
	clientAddressHash string
}

type subnetLatencyConnection struct {
	connectMillis          *float64
	capacityBytesPerSecond float64
}

// The latencies a drain splits by.
type subnetLatencySplitSnapshot struct {
	readAt       time.Time
	urlTcpMillis map[server.Id]float64
	connections  map[subnetLatencyConnectionKey]subnetLatencyConnection
}

// The tunables of the stored split.
type SubnetLatencySplitAbSettings struct {
	Split *SubnetLatencySplitSettings
	// Target rows per drain transaction. Always finish the last subnet
	// in the batch, even when that subnet alone exceeds the target.
	DrainBatchRows int
	// How long a process uses its snapshot before reading a new one.
	SnapshotMaxAge time.Duration
	// How long a process keeps using its snapshot when a read fails; past it
	// a block stores no share.
	SnapshotMaxStale time.Duration
	// The bound of a snapshot's reads together.
	SnapshotReadTimeout time.Duration
	// How long a closed connection's latency and throughput stay in the
	// snapshot: a block drained this long after it ended still reads the
	// connections that served it. Closed connections are kept 8 hours.
	ClosedConnectionMaxAge time.Duration
}

// A new instance on every call.
func DefaultSubnetLatencySplitAbSettings() *SubnetLatencySplitAbSettings {
	return &SubnetLatencySplitAbSettings{
		Split:                  DefaultSubnetLatencySplitSettings(),
		DrainBatchRows:         5000,
		SnapshotMaxAge:         10 * time.Minute,
		SnapshotMaxStale:       30 * time.Minute,
		SnapshotReadTimeout:    30 * time.Second,
		ClosedConnectionMaxAge: 2 * time.Hour,
	}
}

// Each provider's newest connect latency and newest measured throughput on
// each hash: each from the newest of its connections there, open or closed
// since minDisconnectTime, that has one. A provider can hold several
// connections on one hash, and the connect service tests the latency of some
// only (readSubnetLatencyBlockRows); a connection closed since a block began
// served the block.
func readSubnetLatencyConnections(ctx context.Context, minDisconnectTime time.Time) (connections map[subnetLatencyConnectionKey]subnetLatencyConnection, returnErr error) {
	connections = map[subnetLatencyConnectionKey]subnetLatencyConnection{}
	returnErr = server.HandleError1(func() error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT DISTINCT ON (network_client_connection.client_id, network_client_connection.client_address_hash)
					network_client_connection.client_id,
					network_client_connection.client_address_hash,
					network_client_latency.latency_ms
				FROM network_client_connection
				INNER JOIN network_client_latency ON
					network_client_latency.connection_id = network_client_connection.connection_id
				WHERE network_client_connection.connected = true OR $1 <= network_client_connection.disconnect_time
				ORDER BY
					network_client_connection.client_id,
					network_client_connection.client_address_hash,
					network_client_connection.connect_time DESC
				`,
				minDisconnectTime.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var clientAddressHash []byte
					var latencyMillis int64
					server.Raise(result.Scan(&clientId, &clientAddressHash, &latencyMillis))
					key := subnetLatencyConnectionKey{clientId: clientId, clientAddressHash: string(clientAddressHash)}
					connection := connections[key]
					connectMillis := float64(latencyMillis)
					connection.connectMillis = &connectMillis
					connections[key] = connection
				}
			})
			result, err = conn.Query(
				ctx,
				`
				SELECT DISTINCT ON (network_client_connection.client_id, network_client_connection.client_address_hash)
					network_client_connection.client_id,
					network_client_connection.client_address_hash,
					network_client_speed.bytes_per_second
				FROM network_client_connection
				INNER JOIN network_client_speed ON
					network_client_speed.connection_id = network_client_connection.connection_id
				WHERE network_client_connection.connected = true OR $1 <= network_client_connection.disconnect_time
				ORDER BY
					network_client_connection.client_id,
					network_client_connection.client_address_hash,
					network_client_connection.connect_time DESC
				`,
				minDisconnectTime.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var clientAddressHash []byte
					var bytesPerSecond int64
					server.Raise(result.Scan(&clientId, &clientAddressHash, &bytesPerSecond))
					if bytesPerSecond <= 0 {
						continue
					}
					key := subnetLatencyConnectionKey{clientId: clientId, clientAddressHash: string(clientAddressHash)}
					connection := connections[key]
					connection.capacityBytesPerSecond = float64(bytesPerSecond)
					connections[key] = connection
				}
			})
		}, server.OptNoRetry())
		return nil
	}, func(err error) error {
		return err
	})
	return
}

// The process's snapshot, read again once it is older than SnapshotMaxAge.
// Safe for concurrent use.
type subnetLatencySplitSnapshotCache struct {
	stateLock sync.Mutex
	snapshot  *subnetLatencySplitSnapshot
	// the reads, which tests replace
	readUrl         func(ctx context.Context, now time.Time, settings *SubnetLatencySplitSettings) (map[server.Id]float64, error)
	readConnections func(ctx context.Context, minDisconnectTime time.Time) (map[subnetLatencyConnectionKey]subnetLatencyConnection, error)
}

var subnetLatencySplitSnapshots = &subnetLatencySplitSnapshotCache{
	readUrl:         readSubnetLatencyUrlTcpMillis,
	readConnections: readSubnetLatencyConnections,
}

// The snapshot to split a block by at now, nil when none is usable.
func (self *subnetLatencySplitSnapshotCache) current(ctx context.Context, now time.Time, settings *SubnetLatencySplitAbSettings) *subnetLatencySplitSnapshot {
	snapshot := func() *subnetLatencySplitSnapshot {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.snapshot
	}()
	if snapshot != nil && now.Sub(snapshot.readAt) < settings.SnapshotMaxAge {
		return snapshot
	}
	readCtx, cancel := context.WithTimeout(ctx, settings.SnapshotReadTimeout)
	defer cancel()
	urlTcpMillis, err := self.readUrl(readCtx, now, settings.Split)
	var connections map[subnetLatencyConnectionKey]subnetLatencyConnection
	if err == nil {
		connections, err = self.readConnections(readCtx, now.Add(-settings.ClosedConnectionMaxAge))
	}
	if err != nil {
		subnetLatencySplitSnapshotReads.WithLabelValues("failed").Inc()
		glog.Errorf("[ncr]latency split snapshot read: %s\n", err)
		if snapshot != nil && now.Sub(snapshot.readAt) < settings.SnapshotMaxStale {
			return snapshot
		}
		return nil
	}
	subnetLatencySplitSnapshotReads.WithLabelValues("read").Inc()
	snapshot = &subnetLatencySplitSnapshot{
		readAt:       now,
		urlTcpMillis: urlTcpMillis,
		connections:  connections,
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.snapshot = snapshot
	}()
	return snapshot
}

// One valid row of a block being drained.
type subnetLatencyDrainRow struct {
	clientId          server.Id
	clientAddressHash []byte
	// the larger direction of the block's bytes
	byteCount int64
}

// What a block's split stored, by arm.
type subnetLatencyDrainOutcome struct {
	// rows that store a share, and those of them that store none of the
	// block: cut off at 1.5 times, or without a latency
	sharedRows     map[string]int
	cutoffRows     map[string]int
	unmeasuredRows map[string]int
	// subnets split, and subnets that kept 1/k with no provider measured
	splitSubnets  map[string]int
	signalSubnets map[string]int
}

// The stored shares of a block's valid rows, by row index: parts per billion
// for each row of a subnet the split applies to and compares by a signal, and
// none for the rest, which keep 1/k.
func subnetLatencySplitDrainShares(
	rows []subnetLatencyDrainRow,
	blockTime time.Time,
	snapshot *subnetLatencySplitSnapshot,
	settings *SubnetLatencySplitSettings,
) (sharePpbs map[int]int64, outcome *subnetLatencyDrainOutcome) {
	sharePpbs = map[int]int64{}
	outcome = &subnetLatencyDrainOutcome{
		sharedRows:     map[string]int{},
		cutoffRows:     map[string]int{},
		unmeasuredRows: map[string]int{},
		splitSubnets:   map[string]int{},
		signalSubnets:  map[string]int{},
	}
	if snapshot == nil {
		return
	}
	hashRowIndexes := map[string][]int{}
	hashes := []string{}
	for i, row := range rows {
		key := string(row.clientAddressHash)
		if _, ok := hashRowIndexes[key]; !ok {
			hashes = append(hashes, key)
		}
		hashRowIndexes[key] = append(hashRowIndexes[key], i)
	}
	slices.Sort(hashes)
	seconds := ReliabilityBlockDuration.Seconds()
	for _, hash := range hashes {
		indexes := hashRowIndexes[hash]
		if len(indexes) < 2 {
			continue
		}
		arm := subnetLatencySplitArm([]byte(hash), blockTime)
		if arm != subnetLatencySplitArmTreated {
			continue
		}
		slices.SortFunc(indexes, func(a int, b int) int {
			return rows[a].clientId.Cmp(rows[b].clientId)
		})
		members := make([]subnetLatencySplitMember, 0, len(indexes))
		for _, i := range indexes {
			row := rows[i]
			member := subnetLatencySplitMember{clientId: row.clientId}
			if value, ok := snapshot.urlTcpMillis[row.clientId]; ok {
				urlMillis := value
				member.urlTcpMillis = &urlMillis
			}
			if connection, ok := snapshot.connections[subnetLatencyConnectionKey{clientId: row.clientId, clientAddressHash: hash}]; ok {
				member.connectMillis = connection.connectMillis
				member.capacityBytesPerSecond = connection.capacityBytesPerSecond
			}
			if 0 < seconds && 0 < row.byteCount {
				member.loadBytesPerSecond = float64(row.byteCount) / seconds
			}
			members = append(members, member)
		}
		split := newSubnetLatencySplit(members, settings)
		if split.signal == SubnetLatencySignalNone {
			outcome.signalSubnets[arm] += 1
			continue
		}
		outcome.splitSubnets[arm] += 1
		ppbs := subnetLatencySharePpbs(split.shares)
		for j, i := range indexes {
			sharePpbs[i] = ppbs[j]
			outcome.sharedRows[arm] += 1
			switch {
			case split.unmeasured[j]:
				outcome.unmeasuredRows[arm] += 1
			case split.cutoff[j]:
				outcome.cutoffRows[arm] += 1
			}
		}
	}
	return
}

// Whether a row's counters make it valid, as client_reliability_valid does.
func subnetLatencyRowValid(counters *[clientReliabilityCounterCount]int64) bool {
	return counters[reliabilityCounterConnectionNew] <= ReliabilityAllowDisconnectCountPerBlock &&
		1 <= counters[reliabilityCounterConnectionEstablished] &&
		1 <= counters[reliabilityCounterProvideEnabled] &&
		counters[reliabilityCounterProvideChanged] == 0 &&
		1 <= counters[reliabilityCounterReceiveMessage]
}

var (
	subnetLatencySplitSnapshotReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_subnet_latency_split_snapshot_reads_total",
		Help: "Latency snapshots the reliability drain read to split subnets by, by outcome: read and failed (a failed read keeps the previous snapshot for 30 minutes, then blocks store no share and keep 1/k)",
	}, []string{"outcome"})
	subnetLatencySplitDrainRows = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_subnet_latency_split_drain_rows_total",
		Help: "Valid reliability rows the drain stored a latency share for, by arm (treated: the split applies; control: 1/k) and kind: shared (a share stored), cutoff (a share of nothing, at or over 1.5 times the subnet's lowest latency of the signal the provider is compared by) and unmeasured (a share of nothing, no latency measurement while another provider of the subnet has one)",
	}, []string{"arm", "kind"})
	subnetLatencySplitDrainSubnets = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_subnet_latency_split_drain_subnets_total",
		Help: "Shared subnets of drained reliability blocks, by arm and outcome: split (shares stored) and no_signal (no provider measured; 1/k)",
	}, []string{"arm", "outcome"})
	subnetLatencySplitDrainBlocks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_subnet_latency_split_drain_blocks_total",
		Help: "Reliability blocks the drain stored, by outcome: split (with a usable latency snapshot) and no_snapshot (none usable; every row keeps 1/k)",
	}, []string{"outcome"})
)

func init() {
	for _, outcome := range []string{"read", "failed"} {
		subnetLatencySplitSnapshotReads.WithLabelValues(outcome)
	}
	for _, arm := range []string{subnetLatencySplitArmTreated, subnetLatencySplitArmControl} {
		for _, kind := range []string{"shared", "cutoff", "unmeasured"} {
			subnetLatencySplitDrainRows.WithLabelValues(arm, kind)
		}
		for _, outcome := range []string{"split", "no_signal"} {
			subnetLatencySplitDrainSubnets.WithLabelValues(arm, outcome)
		}
	}
	for _, outcome := range []string{"split", "no_snapshot"} {
		subnetLatencySplitDrainBlocks.WithLabelValues(outcome)
	}
	prometheus.MustRegister(subnetLatencySplitSnapshotReads, subnetLatencySplitDrainRows, subnetLatencySplitDrainSubnets, subnetLatencySplitDrainBlocks)
}

// Counts a drained block's split.
func observeSubnetLatencySplitDrain(snapshot *subnetLatencySplitSnapshot, outcome *subnetLatencyDrainOutcome) {
	if snapshot == nil {
		subnetLatencySplitDrainBlocks.WithLabelValues("no_snapshot").Inc()
		return
	}
	subnetLatencySplitDrainBlocks.WithLabelValues("split").Inc()
	for arm, count := range outcome.sharedRows {
		subnetLatencySplitDrainRows.WithLabelValues(arm, "shared").Add(float64(count))
	}
	for arm, count := range outcome.cutoffRows {
		subnetLatencySplitDrainRows.WithLabelValues(arm, "cutoff").Add(float64(count))
	}
	for arm, count := range outcome.unmeasuredRows {
		subnetLatencySplitDrainRows.WithLabelValues(arm, "unmeasured").Add(float64(count))
	}
	for arm, count := range outcome.splitSubnets {
		subnetLatencySplitDrainSubnets.WithLabelValues(arm, "split").Add(float64(count))
	}
	for arm, count := range outcome.signalSubnets {
		subnetLatencySplitDrainSubnets.WithLabelValues(arm, "no_signal").Add(float64(count))
	}
}
