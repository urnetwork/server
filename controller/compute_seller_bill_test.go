package controller

// This environment's TEE sellers' bills (compute_seller_bill.go; DESIGN-COMPUTE §50.11, CACHE-20): read from config at
// each check, a month nobody entered told from a file that does not read.

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

func TestComputeSellerBillCheckReadsTheOperatorsFile(t *testing.T) {
	check := computeSellerBillCheck(nil)
	month := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	bill := check.Bills[computeservice.ComputeProviderIdChutes]
	if bill == nil || check.Served == nil {
		t.Fatalf("the deployment's check reads %v", check.Bills)
	}
	if _, err := bill.CachedBill(t.Context(), month); !errors.Is(err, computeservice.ErrComputeSellerBillAwaited) {
		t.Fatalf("with no file: %v", err)
	}
	remove := server.Config.PushSimpleResource(computeservice.ComputeSellerBillFileName,
		[]byte("chutes:\n  2026-01:\n    - {model: example/model, cached_tokens: 1000000, cached_usd: 0.09}\n"))
	defer func() { remove() }()
	// the operator's entry is read by the next check, with no restart
	lines, err := bill.CachedBill(t.Context(), month)
	if err != nil || len(lines) != 1 || *lines[0] != (computeservice.ComputeSellerBillLine{ModelId: "example/model", CachedTokens: 1_000_000, CachedNanoUsd: 90_000_000}) {
		t.Fatalf("the entered month: %v, %v", lines, err)
	}
	remove()
	remove = server.Config.PushSimpleResource(computeservice.ComputeSellerBillFileName, []byte("chutes: [\n"))
	if _, err := bill.CachedBill(t.Context(), month); !errors.Is(err, computeservice.ErrComputeSellerBillFile) {
		t.Fatalf("a file that does not parse: %v", err)
	}
	// a check of these bills is one the hourly job takes
	if _, err := computeservice.NewComputeCachedPriceCheck(check, nil); err != nil {
		t.Fatal(err)
	}
}
