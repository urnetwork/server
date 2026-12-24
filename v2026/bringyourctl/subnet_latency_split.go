package main

import (
	"context"
	"fmt"
	"strconv"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/model"
)

// `bringyourctl provider subnet-latency-split`: the providers of the newest
// drained reliability block at or over a multiple of their subnet's lowest
// latency, read only (model/subnet_latency_split.go). At the default 2 they
// may provide through another provider (owner 2026-12-09); the listing is for
// investigation and changes nothing.
func providerSubnetLatencySplit(opts docopt.Opts) {
	ctx := context.Background()
	ratio := 2.0
	if value, _ := opts.String("--ratio"); value != "" {
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil || parsed <= 0 {
			panic(fmt.Errorf("--ratio must be a positive number: %q", value))
		}
		ratio = parsed
	}
	blockNumber, members, err := model.ListSubnetLatencyRecursiveMembers(ctx, ratio)
	if err != nil {
		panic(err)
	}
	fmt.Printf("block %d: %d providers at or over %.2f times their subnet's lowest latency (the lowest floored as the split floors it)\n", blockNumber, len(members), ratio)
	if len(members) == 0 {
		return
	}
	fmt.Printf("%-36s  %-36s  %-11s  %10s  %10s  %6s  %9s\n", "client_id", "network_id", "signal", "latency_ms", "lowest_ms", "ratio", "providers")
	for _, member := range members {
		fmt.Printf(
			"%-36s  %-36s  %-11s  %10.1f  %10.1f  %6.2f  %9d\n",
			member.ClientId,
			member.NetworkId,
			member.Signal,
			member.LatencyMillis,
			member.LowestMillis,
			member.Ratio,
			member.SubnetMembers,
		)
	}
}
