//go:build sidecar_pending

// Real operator entry, synthetic Prime and chain answers, private primary only.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// A fresh command reads a durable stop. A stop during finality leaves precisely the steps already signed.
func TestComputeTopupSitting(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		settings := defaultComputeTopupSettings()
		settings.openEnv = func(ctx context.Context, envName string, treasury *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
			return env, payoutRecordTestConfig(tb), nil
		}
		code, _ := computeservice.ComputeProviderCodeOf(computeservice.ComputeProviderIdEngy)
		row := &model.ComputeProviderLedgerEntry{EntryId: sidecar.NewId(), EntryTime: settings.now(), Kind: model.ComputeProviderLedgerBalance, Provider: int16(code)}
		if _, err := model.ComputeProviderLedgerAppend(env, ctx, row, settings.treasury.RecordTextMaxByteCount); err != nil {
			tb.Fatal(err)
		}
		args := []string{"test", "engy", "--by=operator", "--reason=low"}
		var out bytes.Buffer
		if err := runComputeTopup(args, settings, &out); err == nil || !strings.Contains(err.Error(), "no operator venue") {
			tb.Fatalf("unlinked signer: %v", err)
		}
		key := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
		amount := func(value int64) *int64 { return &value }
		netuid := int32(53)
		venue := model.ComputeGammaVenuePrime
		order, withdrawal := "order", "withdrawal"
		var count int
		interrupted := false
		settings.prepare = func(ctx context.Context, triple computeservice.GammaProviderTriple, target int64, kind model.ComputeGammaOpKind) (*computeservice.GammaPreparedStep, error) {
			count++
			if target != 1_400_000_000_000 || triple.Netuid != 53 {
				tb.Fatalf("different target or subnet %d %d", target, triple.Netuid)
			}
			return &computeservice.GammaPreparedStep{
				Triple: triple, Kind: kind, MintColdkey: computeservice.GammaAccountId(key(1)),
				Quote: &computeservice.GammaMintQuote{Head: 10, FeedBlock: 7, ImpactBasisPoints: 90},
				Spend: &computeservice.GammaSpend{Netuid: 53, Hotkey: triple.ApiKeyHotkey, Service: triple.ServiceHotkey, AmountUnits: 99},
				Sign: func(ctx context.Context) (*model.ComputeGammaOp, error) {
					switch kind {
					case model.ComputeGammaOpBuy:
						return &model.ComputeGammaOp{Kind: kind, Venue: &venue, VenueRef: &order, TaoRao: amount(5_000_000_000), AmountNanoUsd: amount(1_000_000_000_000), PriceNanoUsd: amount(200_000_000_000)}, nil
					case model.ComputeGammaOpWithdrawal:
						return &model.ComputeGammaOp{Kind: kind, Venue: &venue, VenueRef: &withdrawal, TaoRao: amount(5_000_000_000), Coldkey: key(1)}, nil
					case model.ComputeGammaOpMint:
						hash := key(10)
						if interrupted {
							hash = key(11)
							if _, err := computeservice.NewComputeChainStop(db).Set(ctx, "operator", "review payment"); err != nil {
								tb.Fatal(err)
							}
						}
						return &model.ComputeGammaOp{Kind: kind, Netuid: &netuid, Hotkey: key(3), Coldkey: key(1), TaoRao: amount(5_000_000_000), GammaUnits: amount(99), BlockNumber: amount(110), ExtrinsicHash: hash}, nil
					case model.ComputeGammaOpSpend:
						return &model.ComputeGammaOp{Kind: kind, Netuid: &netuid, Hotkey: key(3), Service: key(2), GammaUnits: amount(99), BlockNumber: amount(112), ExtrinsicHash: key(12)}, nil
					}
					tb.Fatal("unexpected step")
					return nil, nil
				},
			}, nil
		}
		if err := runComputeTopup(args, settings, &out); err != nil || count != 4 {
			tb.Fatalf("operator top-up %s: %v", out.String(), err)
		}
		payment, err := model.ComputePaymentByReference(env, ctx, int16(code), model.ComputePaymentMethodGamma, hex.EncodeToString(key(12)))
		if err != nil || payment == nil || payment.AmountNanoUsd != 1_000_000_000_000 || payment.RecordedBy != "operator" {
			tb.Fatalf("recorded payment %+v: %v", payment, err)
		}
		ops, err := model.ComputeGammaOpsOfPayment(env, ctx, payment.PaymentId)
		if err != nil || len(ops) != 4 {
			tb.Fatalf("completed steps %d: %v", len(ops), err)
		}
		order, withdrawal = "order2", "withdrawal2"
		interrupted = true
		out.Reset()
		if err := runComputeTopup(args, settings, &out); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || count != 7 || !strings.Contains(out.String(), "mint completed") || strings.Contains(out.String(), "spend completed") {
			tb.Fatalf("interrupted sitting %s: %v", out.String(), err)
		}
		out.Reset()
		if err := runComputeTopup(args, settings, &out); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || count != 7 || out.Len() != 0 {
			tb.Fatalf("new command did not refuse: %v, attempts %d", err, count)
		}
	})
}
