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
//     have one, else each member's connect latency;
//   - a member without the subnet's signal is compared by the other one, with
//     the subnet's lowest of that signal: most members have a connect latency,
//     and a provider is probed about every 22 minutes, so a provider without
//     a URL probe time is mostly one not probed in the window or failing its
//     probes;
//   - a member with neither gets nothing: "providers without latency checks
//     should be cut. if they are operating correctly they will get a latency
//     check" (owner, 2026-12-09). A subnet where no member has either splits
//     1/k as today: nothing tells its members apart, and cutting them all
//     would drop the subnet's reliability;
//   - a member at or over CutoffRatio (1.5) times the lowest of the signal it
//     is compared by gets nothing: "mismatched latencies means there is a
//     fundamental difference in the network, which should not be the case on
//     a common subnet" (owner);
//   - the members left compared by the subnet's signal share the subnet's 1
//     by exp(-(latency - lowest) / temperature); a member left compared by the
//     other signal is weighed as the slowest of them, the lowest factor, since
//     the two signals do not compare;
//   - a member's projected load, the subnet's load in the block times its
//     share, may not pass CapacityFraction of its measured throughput; the
//     excess goes to the members left nearest their signal's lowest first, and
//     what none has room for stays with the members left in proportion to
//     their throughput, so every subnet keeps exactly its 1.
//
// A member at or over RecursiveRatio (2) times the lowest of its signal is
// flagged: it may provide through another provider (owner). Flagging takes no
// action.
//
// Ratios read the lowest latency floored at LatencyFloorMillis, so that the
// millisecond granularity of co-located devices (a 1 ms and a 2 ms connect
// latency) is no "fundamental difference".
package model

import (
	"math"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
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
	// The fewest members with a URL probe latency for the subnet to compare by
	// it rather than by the connect latency.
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
	// no member measured: 1/k as today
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
	// the provider's newest connect latency on the subnet, ms; nil without a
	// test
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
	// each member's latency by the signal it is compared by, NaN when
	// unmeasured
	latencyMillis []float64
	// the signal each member is compared by: the subnet's when it has it,
	// else the other one; empty when unmeasured
	memberSignals []string
	// the subnet's lowest latency of each member's signal, NaN when unmeasured
	memberLowestMillis []float64
	signal             string
	// the lowest latency of the subnet's signal, NaN without a signal
	lowestMillis float64
	// at or over the cutoff: no share
	cutoff []bool
	// at or over the recursive ratio
	recursive []bool
	// members with neither signal: no share, unless no member is measured
	unmeasured      []bool
	unmeasuredCount int
	// members compared by the other signal than the subnet's
	otherSignalCount int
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
// one member, or with no member measured, splits as today: 1/k each.
func newSubnetLatencySplit(members []subnetLatencySplitMember, settings *SubnetLatencySplitSettings) *subnetLatencySplit {
	count := len(members)
	split := &subnetLatencySplit{
		shares:             make([]float64, count),
		latencyMillis:      make([]float64, count),
		memberSignals:      make([]string, count),
		memberLowestMillis: make([]float64, count),
		signal:             SubnetLatencySignalNone,
		lowestMillis:       math.NaN(),
		cutoff:             make([]bool, count),
		recursive:          make([]bool, count),
		unmeasured:         make([]bool, count),
	}
	for i := range members {
		split.shares[i] = 1 / float64(count)
		split.latencyMillis[i] = math.NaN()
		split.memberLowestMillis[i] = math.NaN()
	}
	if count < 2 {
		return split
	}

	signalMillis := func(member subnetLatencySplitMember, signal string) *float64 {
		if signal == SubnetLatencySignalUrlTcp {
			return member.urlTcpMillis
		}
		return member.connectMillis
	}
	signalCounts := map[string]int{}
	lowestMillis := map[string]float64{}
	for _, member := range members {
		for _, signal := range []string{SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt} {
			if millis := signalMillis(member, signal); millis != nil {
				if signalCounts[signal] == 0 || *millis < lowestMillis[signal] {
					lowestMillis[signal] = *millis
				}
				signalCounts[signal] += 1
			}
		}
	}
	var otherSignal string
	switch {
	case max(settings.MinMeasuredMembers, 1) <= signalCounts[SubnetLatencySignalUrlTcp]:
		split.signal, otherSignal = SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt
	case 0 < signalCounts[SubnetLatencySignalConnectRtt]:
		split.signal, otherSignal = SubnetLatencySignalConnectRtt, SubnetLatencySignalUrlTcp
	case 0 < signalCounts[SubnetLatencySignalUrlTcp]:
		split.signal, otherSignal = SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt
	default:
		// no member measured
		split.unmeasuredCount = count
		for i := range members {
			split.unmeasured[i] = true
		}
		return split
	}
	split.lowestMillis = lowestMillis[split.signal]

	// each member by the subnet's signal, else the other one; the cutoff and
	// the flag against the lowest of that signal
	kept := []int{}
	for i, member := range members {
		for _, signal := range []string{split.signal, otherSignal} {
			if millis := signalMillis(member, signal); millis != nil {
				split.latencyMillis[i] = *millis
				split.memberSignals[i] = signal
				split.memberLowestMillis[i] = lowestMillis[signal]
				break
			}
		}
		switch split.memberSignals[i] {
		case "":
			split.unmeasured[i] = true
			split.unmeasuredCount += 1
			continue
		case otherSignal:
			split.otherSignalCount += 1
		}
		ratioBaseMillis := max(split.memberLowestMillis[i], settings.LatencyFloorMillis)
		if 0 < settings.RecursiveRatio && settings.RecursiveRatio*ratioBaseMillis <= split.latencyMillis[i] {
			split.recursive[i] = true
		}
		if 0 < settings.CutoffRatio && settings.CutoffRatio*ratioBaseMillis <= split.latencyMillis[i] {
			split.cutoff[i] = true
			continue
		}
		kept = append(kept, i)
	}

	// latency factors of the members left: one compared by the other signal
	// takes the lowest factor of those compared by the subnet's. The lowest
	// member of the subnet's signal is always left.
	factors := make([]float64, count)
	lowestFactor := math.Inf(1)
	for _, i := range kept {
		if split.memberSignals[i] != split.signal {
			continue
		}
		factor := float64(1)
		if 0 < settings.TemperatureMillis {
			factor = math.Exp(-(split.latencyMillis[i] - split.lowestMillis) / settings.TemperatureMillis)
		}
		factors[i] = factor
		lowestFactor = min(lowestFactor, factor)
	}
	factorSum := float64(0)
	for _, i := range kept {
		if split.memberSignals[i] != split.signal {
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
			// nearest the lowest of its signal first, then by id
			order := slices.Clone(kept)
			slices.SortStableFunc(order, func(a int, b int) int {
				aMillis := split.latencyMillis[a] - split.memberLowestMillis[a]
				bMillis := split.latencyMillis[b] - split.memberLowestMillis[b]
				switch {
				case aMillis < bMillis:
					return -1
				case bMillis < aMillis:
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
	// the newest connect latency of the provider's connections on the hash,
	// ms (readSubnetLatencyBlockRows)
	connectMillis *float64
	// the newest measured throughput there, bytes per second; zero unknown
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
