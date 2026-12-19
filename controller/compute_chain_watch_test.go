// Run the finalized transaction-count reader against the synthetic Subtensor RPC.
package controller

import (
	"slices"
	"testing"
)

// The coldkey, one spend hotkey and an absent hotkey are looked up in the same finalized state.
func TestComputeChainWalletCounts(t *testing.T) {
	simulation := newGammaSimChain(t, &gammaSettings{})
	wallets := [][32]byte{{1}, {2}, {3}}
	simulation.setNonce(wallets[0], 9)
	simulation.setNonce(wallets[1], 4)
	head, counts, err := computeChainWalletCounts(t.Context(), newGammaChain(simulation), wallets)
	if err != nil || head != int64(simulation.head) || !slices.Equal(counts, []uint32{9, 4, 0}) {
		t.Fatalf("head %d counts %v err %v", head, counts, err)
	}
	for _, endpoints := range [][]string{nil, {"http://invalid.invalid"}, {"https://user@invalid.invalid"}} {
		if _, _, err := ComputeChainWalletCounts(t.Context(), endpoints, wallets); err == nil {
			t.Fatal("accepted invalid endpoint")
		}
	}
}
