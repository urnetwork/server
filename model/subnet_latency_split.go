// The latency split of a subnet's reliability (owner 2026-12-09: "the
// reliability score should be allocated by the latency split with max latency
// cutoff", and "the provider selection can just weight by reliability like it
// does now").
//
// Today each valid provider of a 60-second reliability block gets 1/k of its
// subnet's block, k being the valid providers on the same connection address
// hash (/29 IPv4, /56 IPv6; reliabilityRunningAggSql). The latency split
// allocates the same 1 per subnet and block by latency instead:
//
//   - the subnet compares its members by one signal: the median of each
//     member's newest successful URL probe tcp times when at least two members
//     have one, else each member's connect latency when at least two have one,
//     else none, and the split is 1/k as today;
//   - a measured member at or over CutoffRatio (1.5) times the subnet's lowest
//     latency gets nothing: "mismatched latencies means there is a fundamental
//     difference in the network, which should not be the case on a common
//     subnet" (owner);
//   - the members left share the subnet's 1 by exp(-(latency - lowest) /
//     temperature);
//   - a member without the subnet's signal is not cut off, since nothing shows
//     it differs, and is weighed as if at the slowest latency left, the lowest
//     factor in the subnet, until it is measured;
//   - a member's projected load, the subnet's load in the block times its
//     share, may not pass CapacityFraction of its measured throughput; the
//     excess goes to the members left in latency order, unmeasured last, and
//     what none has room for stays with the members left in proportion to
//     their throughput, so every subnet keeps exactly its 1.
//
// A measured member at or over RecursiveRatio (2) times the lowest is flagged:
// it may provide through another provider (owner). Flagging takes no action.
//
// Ratios read the lowest latency floored at LatencyFloorMillis, so that the
// millisecond granularity of co-located devices (a 1 ms and a 2 ms connect
// latency) is no "fundamental difference".
package model

import (
	"math"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The tunables of the latency split.
type SubnetLatencySplitSettings struct {
	// The softmax temperature over a subnet's latencies, in milliseconds: a
	// member this far behind the lowest gets 1/e of its share. 10 ms splits
	// members within 2 ms of the lowest almost evenly. Non-positive splits the
	// members left evenly.
	TemperatureMillis float64
	// A measured member at or over this multiple of the subnet's lowest
	// latency gets nothing (owner, 1.5). Non-positive cuts off no member.
	CutoffRatio float64
	// A measured member at or over this multiple of the subnet's lowest
	// latency is flagged as possibly providing through another provider
	// (owner, 2). Non-positive flags none.
	RecursiveRatio float64
	// The least lowest latency the ratios read, in milliseconds.
	LatencyFloorMillis float64
	// The fewest members a signal must measure for the subnet to compare by it.
	MinMeasuredMembers int
	// The fraction of its measured throughput a member's projected load may
	// reach before the excess goes to the next member. Non-positive disables
	// the cap.
	CapacityFraction float64
	// How many of a provider's newest successful URL probe runs give its
	// latency, by their median. A provider is probed about every 22 minutes.
	UrlRunCount int
	// How far back the URL probe runs are read.
	UrlRunMaxAge time.Duration
}

// A new instance on every call.
func DefaultSubnetLatencySplitSettings() *SubnetLatencySplitSettings {
	return &SubnetLatencySplitSettings{
		TemperatureMillis:  10,
		CutoffRatio:        1.5,
		RecursiveRatio:     2,
		LatencyFloorMillis: 10,
		MinMeasuredMembers: 2,
		CapacityFraction:   0.5,
		UrlRunCount:        3,
		UrlRunMaxAge:       time.Hour,
	}
}

// The signal a subnet compares its members by, as the metrics label it.
const (
	SubnetLatencySignalUrlTcp     = "url_tcp"
	SubnetLatencySignalConnectRtt = "connect_rtt"
	// too few members measured: 1/k as today
	SubnetLatencySignalNone = "none"
)

var subnetLatencySignals = []string{
	SubnetLatencySignalUrlTcp,
	SubnetLatencySignalConnectRtt,
	SubnetLatencySignalNone,
}

// One valid provider row of a subnet in a block.
type subnetLatencySplitMember struct {
	clientId server.Id
	// the median of the newest successful URL probe tcp times, ms; nil without
	// one
	urlTcpMillis *float64
	// the connect latency of the provider's connection on the subnet, ms; nil
	// without a test
	connectMillis *float64
	// measured throughput, bytes per second; zero unknown
	capacityBytesPerSecond float64
	// the larger direction of the block's bytes, per second
	loadBytesPerSecond float64
}

// The latency split of one subnet in one block. Every slice is in member
// order.
type subnetLatencySplit struct {
	// each member's share of the subnet's block; the shares sum to 1
	shares []float64
	// each member's latency by the subnet's signal, NaN when unmeasured or
	// when the subnet has no signal
	latencyMillis []float64
	signal        string
	// the lowest measured latency, NaN without a signal
	lowestMillis float64
	// at or over the cutoff: no share
	cutoff []bool
	// at or over the recursive ratio
	recursive []bool
	// members without the subnet's signal, kept at the lowest factor
	unmeasuredCount int
	// members whose latency share was over their cap
	cappedCount int
	// the members left had no room for some of the subnet's load
	saturated bool
}

// The median of values, false for none.
func subnetLatencyMedian(values []float64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle], true
	}
	return (sorted[middle-1] + sorted[middle]) / 2, true
}

// Allocates a subnet's block among its valid members by latency. A subnet of
// one member, or without a signal, splits as today: 1/k each.
func newSubnetLatencySplit(members []subnetLatencySplitMember, settings *SubnetLatencySplitSettings) *subnetLatencySplit {
	count := len(members)
	split := &subnetLatencySplit{
		shares:        make([]float64, count),
		latencyMillis: make([]float64, count),
		signal:        SubnetLatencySignalNone,
		lowestMillis:  math.NaN(),
		cutoff:        make([]bool, count),
		recursive:     make([]bool, count),
	}
	for i := range members {
		split.shares[i] = 1 / float64(count)
		split.latencyMillis[i] = math.NaN()
	}
	if count < 2 {
		return split
	}

	urlCount := 0
	connectCount := 0
	for _, member := range members {
		if member.urlTcpMillis != nil {
			urlCount += 1
		}
		if member.connectMillis != nil {
			connectCount += 1
		}
	}
	minMeasured := max(settings.MinMeasuredMembers, 1)
	switch {
	case minMeasured <= urlCount:
		split.signal = SubnetLatencySignalUrlTcp
		for i, member := range members {
			if member.urlTcpMillis != nil {
				split.latencyMillis[i] = *member.urlTcpMillis
			}
		}
	case minMeasured <= connectCount:
		split.signal = SubnetLatencySignalConnectRtt
		for i, member := range members {
			if member.connectMillis != nil {
				split.latencyMillis[i] = *member.connectMillis
			}
		}
	default:
		return split
	}

	lowestMillis := math.Inf(1)
	for i := range members {
		if !math.IsNaN(split.latencyMillis[i]) {
			lowestMillis = min(lowestMillis, split.latencyMillis[i])
		}
	}
	split.lowestMillis = lowestMillis
	ratioBaseMillis := max(lowestMillis, settings.LatencyFloorMillis)

	// the cutoff and the flag, for measured members only
	kept := []int{}
	keptMeasured := []int{}
	for i := range members {
		latencyMillis := split.latencyMillis[i]
		if math.IsNaN(latencyMillis) {
			split.unmeasuredCount += 1
			kept = append(kept, i)
			continue
		}
		if 0 < settings.RecursiveRatio && settings.RecursiveRatio*ratioBaseMillis <= latencyMillis {
			split.recursive[i] = true
		}
		if 0 < settings.CutoffRatio && settings.CutoffRatio*ratioBaseMillis <= latencyMillis {
			split.cutoff[i] = true
			continue
		}
		kept = append(kept, i)
		keptMeasured = append(keptMeasured, i)
	}

	// latency factors of the members left: an unmeasured member takes the
	// lowest factor of the measured ones left
	factors := make([]float64, count)
	lowestFactor := math.Inf(1)
	for _, i := range keptMeasured {
		factor := float64(1)
		if 0 < settings.TemperatureMillis {
			factor = math.Exp(-(split.latencyMillis[i] - lowestMillis) / settings.TemperatureMillis)
		}
		factors[i] = factor
		lowestFactor = min(lowestFactor, factor)
	}
	factorSum := float64(0)
	for _, i := range kept {
		if math.IsNaN(split.latencyMillis[i]) {
			factors[i] = lowestFactor
		}
		factorSum += factors[i]
	}
	for i := range members {
		split.shares[i] = 0
	}
	for _, i := range kept {
		split.shares[i] = factors[i] / factorSum
	}

	// the cap, as a share of the subnet's load in the block
	demandBytesPerSecond := float64(0)
	for _, member := range members {
		demandBytesPerSecond += member.loadBytesPerSecond
	}
	if 0 < settings.CapacityFraction && 0 < demandBytesPerSecond {
		capShare := func(i int) float64 {
			if members[i].capacityBytesPerSecond <= 0 {
				return math.Inf(1)
			}
			return settings.CapacityFraction * members[i].capacityBytesPerSecond / demandBytesPerSecond
		}
		excess := float64(0)
		for _, i := range kept {
			if c := capShare(i); c < split.shares[i] {
				excess += split.shares[i] - c
				split.shares[i] = c
				split.cappedCount += 1
			}
		}
		if 0 < excess {
			// the lowest latency first, unmeasured last, then by id
			order := slices.Clone(kept)
			slices.SortStableFunc(order, func(a int, b int) int {
				aMillis, bMillis := split.latencyMillis[a], split.latencyMillis[b]
				switch {
				case math.IsNaN(aMillis) != math.IsNaN(bMillis):
					if math.IsNaN(aMillis) {
						return 1
					}
					return -1
				case !math.IsNaN(aMillis) && aMillis < bMillis:
					return -1
				case !math.IsNaN(aMillis) && bMillis < aMillis:
					return 1
				}
				return members[a].clientId.Cmp(members[b].clientId)
			})
			for _, i := range order {
				if excess <= 0 {
					break
				}
				if room := capShare(i) - split.shares[i]; 0 < room {
					taken := min(room, excess)
					split.shares[i] += taken
					excess -= taken
				}
			}
			if 0 < excess {
				// no member left has room: the rest stays with them by
				// throughput, each as far over its cap; every one has a
				// throughput, since a member without one has unlimited room
				split.saturated = true
				capacitySum := float64(0)
				for _, i := range kept {
					capacitySum += members[i].capacityBytesPerSecond
				}
				for _, i := range kept {
					split.shares[i] += excess * members[i].capacityBytesPerSecond / capacitySum
				}
			}
		}
	}
	return split
}

// A provider's subnet for the latency split: the members of one hash in one
// block, keyed by the hash.
type subnetLatencySubnetKey string

// The valid rows of a block grouped by hash, each group in client order so a
// split is reproducible, and the groups in hash order.
func subnetLatencySubnetRows(rows []subnetLatencyBlockRow) ([]subnetLatencySubnetKey, map[subnetLatencySubnetKey][]subnetLatencyBlockRow) {
	subnetRows := map[subnetLatencySubnetKey][]subnetLatencyBlockRow{}
	for _, row := range rows {
		key := subnetLatencySubnetKey(row.clientAddressHash)
		subnetRows[key] = append(subnetRows[key], row)
	}
	keys := make([]subnetLatencySubnetKey, 0, len(subnetRows))
	for key, keyRows := range subnetRows {
		slices.SortFunc(keyRows, func(a subnetLatencyBlockRow, b subnetLatencyBlockRow) int {
			return a.clientId.Cmp(b.clientId)
		})
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys, subnetRows
}

// One valid row of a reliability block, with what the split reads of the
// provider's connection on the row's hash.
type subnetLatencyBlockRow struct {
	clientId          server.Id
	networkId         server.Id
	clientAddressHash []byte
	// the larger direction of the block's bytes
	byteCount int64
	// the connect latency of the newest connected connection on the hash, ms
	connectMillis *float64
	// its measured throughput, bytes per second; zero unknown
	capacityBytesPerSecond float64
	// the latency share the drain stored for the row, parts per billion; nil
	// keeps 1/k (subnet_latency_split_ab.go)
	storedSharePpb *int64
}

// The split's members of a subnet's rows, with the URL latencies and the
// block's length.
func subnetLatencySplitMembers(rows []subnetLatencyBlockRow, urlTcpMillis map[server.Id]float64, blockDuration time.Duration) []subnetLatencySplitMember {
	members := make([]subnetLatencySplitMember, 0, len(rows))
	seconds := blockDuration.Seconds()
	for _, row := range rows {
		member := subnetLatencySplitMember{
			clientId:               row.clientId,
			connectMillis:          row.connectMillis,
			capacityBytesPerSecond: row.capacityBytesPerSecond,
		}
		if value, ok := urlTcpMillis[row.clientId]; ok {
			urlMillis := value
			member.urlTcpMillis = &urlMillis
		}
		if 0 < seconds && 0 < row.byteCount {
			member.loadBytesPerSecond = float64(row.byteCount) / seconds
		}
		members = append(members, member)
	}
	return members
}
