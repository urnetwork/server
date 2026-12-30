// The providers that may provide through another provider: those at or over a
// multiple of their subnet's lowest latency (subnet_latency_split.go). The
// reliability drain counts them in every block it stores
// (subnet_latency_split_drain.go), and `bringyourctl provider
// subnet-latency-split` lists those of the newest one, read only. Nothing acts
// on them.
package model

import (
	"context"
	"slices"

	"github.com/urnetwork/server/v2026"
)

// One flagged member, for the listing.
type SubnetLatencyRecursiveMember struct {
	ClientId  server.Id
	NetworkId server.Id
	// the signal the member is compared by, its latency and the subnet's
	// lowest of that signal
	Signal        string
	LatencyMillis float64
	LowestMillis  float64
	// the latency over the subnet's lowest, floored as the split floors it
	Ratio         float64
	SubnetMembers int
}

// The members of the newest drained block's subnets at or over ratio times
// their subnet's lowest latency, read only, for `bringyourctl provider
// subnet-latency-split`: every one, ordered by ratio, highest first.
func ListSubnetLatencyRecursiveMembers(ctx context.Context, ratio float64) (blockNumber int64, members []SubnetLatencyRecursiveMember, returnErr error) {
	settings := DefaultSubnetLatencySplitSettings()
	settings.RecursiveRatio = ratio
	members = []SubnetLatencyRecursiveMember{}
	blockNumber, ok, err := readSubnetLatencyDrainedBlock(ctx)
	if err != nil || !ok {
		returnErr = err
		return
	}
	rows, err := readSubnetLatencyBlockRows(ctx, blockNumber)
	if err != nil {
		returnErr = err
		return
	}
	urlTcpMillis, err := readSubnetLatencyUrlTcpMillis(ctx, server.NowUtc(), settings)
	if err != nil {
		returnErr = err
		return
	}
	keys, subnetRows := subnetLatencySubnetRows(rows)
	for _, key := range keys {
		keyRows := subnetRows[key]
		split := newSubnetLatencySplit(subnetLatencySplitMembers(keyRows, urlTcpMillis, ReliabilityBlockDuration), settings)
		for i, row := range keyRows {
			if split.recursive[i] {
				members = append(members, SubnetLatencyRecursiveMember{
					ClientId:      row.clientId,
					NetworkId:     row.networkId,
					Signal:        split.memberSignals[i],
					LatencyMillis: split.latencyMillis[i],
					LowestMillis:  split.memberLowestMillis[i],
					Ratio:         split.latencyMillis[i] / max(split.memberLowestMillis[i], settings.LatencyFloorMillis),
					SubnetMembers: len(keyRows),
				})
			}
		}
	}
	slices.SortStableFunc(members, func(a SubnetLatencyRecursiveMember, b SubnetLatencyRecursiveMember) int {
		switch {
		case b.Ratio < a.Ratio:
			return -1
		case a.Ratio < b.Ratio:
			return 1
		}
		return a.ClientId.Cmp(b.ClientId)
	})
	return
}
