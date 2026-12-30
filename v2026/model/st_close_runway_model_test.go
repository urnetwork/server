package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Each transaction of a signer once, oldest first: at the most any of its
// attempts that may have landed could charge, never one that was only signed,
// and with the attempt that is final on the chain. Other accounts, other chains
// and older transactions are not its.
func TestStSignerTransactionGasSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		deploymentId := server.NewId().String()
		genesisHash := "0x" + strings.Repeat("a", 64)
		signer := "0x" + strings.Repeat("1", 40)
		other := "0x" + strings.Repeat("2", 40)
		to := "0x" + strings.Repeat("3", 40)
		nonce := uint64(0)
		send := func(logicalKey string, chainId uint64, from string, attempts ...func(intentId server.Id, attempt int)) {
			deploymentKey := StDeploymentKey("945:0x1000000000000000000000000000000000000001")
			if chainId != 945 {
				deploymentKey = StDeploymentKey("964:0x1000000000000000000000000000000000000001")
			}
			intent := ReserveStTransactionIntent(ctx, logicalKey, "testnet", deploymentId, deploymentKey, chainId, genesisHash, from, to, "0x"+strings.Repeat("4", 64), []byte(logicalKey), nonce)
			nonce++
			for i, attempt := range attempts {
				attempt(intent.IntentId, i+1)
			}
		}
		hashes := 0
		txHash := func(n int) string { return fmt.Sprintf("0x%064x", 0xfeed0000+n) }
		// what became of an attempt after it was signed; nil for nothing
		attempt := func(gasLimit uint64, feeCap string, then func(intentId server.Id, n int, txHash string)) func(server.Id, int) {
			return func(intentId server.Id, n int) {
				tip := "1"
				hashes++
				AddStTransactionAttempt(ctx, &StTransactionAttempt{
					IntentId: intentId, Attempt: n, Kind: StTxAttemptExecution, TxHash: txHash(hashes),
					RawTransaction: []byte{byte(n)}, GasLimit: gasLimit, GasTipCap: &tip, GasFeeCap: &feeCap,
				})
				if then != nil {
					MarkStTransactionBroadcast(ctx, intentId, n)
					then(intentId, n, txHash(hashes))
				}
			}
		}
		blockHash := "0x" + strings.Repeat("b", 64)
		pending := func(server.Id, int, string) {}
		finalized := func(intentId server.Id, n int, txHash string) {
			MarkStTransactionFinalized(ctx, intentId, n, txHash, 7, blockHash)
		}
		reverted := func(intentId server.Id, n int, txHash string) {
			MarkStTransactionReverted(ctx, intentId, n, nil)
		}
		canceled := func(intentId server.Id, n int, txHash string) {
			MarkStTransactionCanceled(ctx, intentId, n, txHash, 7, blockHash, nil)
		}
		before := server.NowUtc().Add(-time.Minute)
		// 100,000 gas at a 30 gwei cap: 0.003 TAO, not final
		send("runway-close", 945, signer, attempt(100_000, "30000000000", pending))
		// signed and never broadcast: charged nothing
		send("runway-unsent", 945, signer, attempt(200_000, "30000000000", nil))
		// final on the chain, whatever came of it
		send("runway-finalized", 945, signer, attempt(100_000, "20000000000", finalized))
		send("runway-reverted", 945, signer, attempt(100_000, "10000000000", reverted))
		send("runway-canceled", 945, signer, attempt(21_000, "10000000000", canceled))
		// another account and another chain are not this signer's
		send("runway-other-account", 945, other, attempt(100_000, "30000000000", pending))
		send("runway-other-chain", 964, signer, attempt(100_000, "30000000000", pending))

		want := []string{
			"3000000000000000 ",
			"2000000000000000 " + txHash(3),
			"1000000000000000 " + txHash(4),
			"210000000000000 " + txHash(5),
		}
		read := func(chainId uint64, fromAddress string, since time.Time) ([]string, error) {
			transactions, err := StSignerTransactionGasSince(ctx, chainId, fromAddress, since)
			got := []string{}
			for _, transaction := range transactions {
				if transaction.RecordedFeeWei != nil {
					t.Errorf("%s has the recorded fee %s", transaction.TxHash, transaction.RecordedFeeWei)
				}
				got = append(got, transaction.HighestFeeWei.String()+" "+transaction.TxHash)
			}
			return got, err
		}
		if got, err := read(945, signer, before); err != nil || !slices.Equal(got, want) {
			t.Fatalf("read %q %v, want %q", got, err, want)
		}
		// the address is matched in any case
		if got, err := read(945, strings.ToUpper(signer[:2])+signer[2:], before); err != nil || !slices.Equal(got, want) {
			t.Fatalf("read %q %v, want %q", got, err, want)
		}
		// transactions created before the window are not counted
		if got, err := read(945, signer, server.NowUtc().Add(time.Minute)); err != nil || len(got) != 0 {
			t.Fatalf("read %q %v", got, err)
		}
		if _, err := read(0, signer, before); err == nil {
			t.Fatal("a zero chain id was read")
		}
	})
}

// The newest swap that received TAO prices the funder's USDC; the newest bridge
// sends' SOL spends size a conversion; another deployment's events are not read.
func TestStDemandSwapPriceAndBridgeSpends(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		stDemandDbSetup(ctx)
		key, other := StDeploymentKey("mainnet-runway-test"), StDeploymentKey("another-runway-deployment")
		if swap := GetStDemandLastSwap(ctx, key); swap != nil {
			t.Fatalf("%+v", swap)
		}
		if spends := GetStDemandBridgeSpends(ctx, key, 8); len(spends) != 0 {
			t.Fatal(spends)
		}
		at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		AddStDemandEvent(ctx, key, at, 7, "swapped", map[string]any{"usdc_micro": 2_000_000_000, "tao_rao": 10_000_000_000, "signature": "a"})
		AddStDemandEvent(ctx, key, at.Add(time.Hour), 8, "swapped", map[string]any{"usdc_micro": 958_000_000, "tao_rao": 4_000_000_000, "signature": "b"})
		// a newer swap with no TAO is no price
		AddStDemandEvent(ctx, key, at.Add(2*time.Hour), 8, "swapped", map[string]any{"usdc_micro": 5_000_000, "tao_rao": 0, "signature": "c"})
		AddStDemandEvent(ctx, other, at.Add(3*time.Hour), 9, "swapped", map[string]any{"usdc_micro": 1, "tao_rao": 1})
		swap := GetStDemandLastSwap(ctx, key)
		if swap == nil || swap.Epoch != 8 || swap.USDCMicro != 958_000_000 || swap.TaoRao != 4_000_000_000 || !swap.EventTime.Equal(at.Add(time.Hour)) {
			t.Fatalf("%+v", swap)
		}

		for i, lamports := range []uint64{11_000_000, 0, 12_000_000, 13_000_000} {
			AddStDemandEvent(ctx, key, at.Add(time.Duration(i)*time.Hour), 8, "bridged", map[string]any{"tao_rao": 1, "signature": "s", "lamports": lamports})
		}
		AddStDemandEvent(ctx, other, at.Add(9*time.Hour), 9, "bridged", map[string]any{"lamports": 99_000_000})
		// newest first, an unread spend (0) left out
		if spends := GetStDemandBridgeSpends(ctx, key, 8); !slices.Equal(spends, []uint64{13_000_000, 12_000_000, 11_000_000}) {
			t.Fatal(spends)
		}
		if spends := GetStDemandBridgeSpends(ctx, key, 2); !slices.Equal(spends, []uint64{13_000_000, 12_000_000}) {
			t.Fatal(spends)
		}
	})
}
