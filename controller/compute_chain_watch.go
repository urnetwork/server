// Read-only Bittensor account counts at a single finalized state (QD-1774).
// The taskworker has no access here to a signing key, venue, transfer or submission method.
package controller

import (
	"context"
	"errors"
	"math"
	"net/url"
)

// Public endpoints from the worker's own configuration. Tests pass the local RPC simulator.
func ComputeChainWalletCounts(ctx context.Context, endpoints []string, wallets [][32]byte) (int64, []uint32, error) {
	if len(endpoints) == 0 {
		return 0, nil, errors.New("no wallet watch endpoint")
	}
	for _, endpoint := range endpoints {
		target, err := url.Parse(endpoint)
		if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
			return 0, nil, errors.New("invalid wallet watch endpoint")
		}
	}
	return computeChainWalletCounts(ctx, gammaChainFor(endpoints), wallets)
}

// Holding the head constant makes a top-up concurrent with the check visible on both sides or neither.
func computeChainWalletCounts(ctx context.Context, chain *gammaChain, wallets [][32]byte) (int64, []uint32, error) {
	hash, head, err := chain.FinalizedHead(ctx)
	if err != nil {
		return 0, nil, err
	}
	if head > math.MaxInt64 {
		return 0, nil, errors.New("invalid finalized block number")
	}
	runtime, err := chain.RuntimeAt(ctx, hash)
	if err != nil {
		return 0, nil, err
	}
	if err := runtime.Supported(); err != nil {
		return 0, nil, err
	}
	counts := make([]uint32, len(wallets))
	for i, wallet := range wallets {
		account, err := chain.Account(ctx, runtime, hash, wallet)
		if err != nil {
			return 0, nil, err
		}
		counts[i] = account.Nonce
	}
	return int64(head), counts, nil
}
