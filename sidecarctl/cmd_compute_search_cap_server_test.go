//go:build sidecar_pending

// `sidecarctl compute search-cap` against the env as server reaches it (BAL-M13-02; DESIGN-COMPUTE §9.11, D-BAL-10):
// MG-C1's compute_account on the private test stack's Postgres, so this builds under sidecar_pending and runs through
// .stack/server-test.sh (server.DefaultTestEnv), under its WARP_ENV. The override reaches ComputeSearchCap, which SRCH's
// admission reads, ahead of the defaults; cleared, the defaults govern again; another env writes nothing.

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

// The command as the binary runs it against the env: its exit, stdout and stderr.
func runServerComputeSearchCap(args ...string) (int, string, string) {
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	err := runComputeSearchCapWithSettings(args, defaultComputeLedgerCommandSettings(), stdout)
	code := 0
	if err != nil {
		code = 1
		stderr.WriteString(err.Error())
	}
	return code, stdout.String(), stderr.String()
}

// A network with no account takes an override, which the cap reads before §9.11's defaults; a second override replaces
// it, printing the one it replaced; --clear takes it away, the new account's 200 governing again; another env, and a
// negative cap, write nothing.
func TestSidecarctlSearchCapOverride(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		env := server.RequireEnv()
		ledgerEnv, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		settings := model.DefaultComputeLedgerSettings()
		networkId := server.NewId()
		capOf := func() int64 {
			searchCap, err := sidecarcontroller.ComputeSearchCap(ledgerEnv, ctx, settings, networkId)
			if err != nil {
				tb.Fatal(err)
			}
			return searchCap
		}
		if before := capOf(); before != settings.SearchCapNew {
			tb.Fatalf("a new network's cap is %d", before)
		}
		// another env, a negative cap: nothing is written
		if code, _, _ := runServerComputeSearchCap("another-env", networkId.String(), "450", "--by=operator.example", "--reason=reviewed"); code != 1 || capOf() != settings.SearchCapNew {
			tb.Fatalf("another env: exit %d, cap %d", code, capOf())
		}
		if code, _, _ := runServerComputeSearchCap(env, networkId.String(), "-1", "--by=operator.example", "--reason=reviewed"); code != 1 || capOf() != settings.SearchCapNew {
			tb.Fatalf("a negative cap: exit %d, cap %d", code, capOf())
		}

		code, stdout, stderr := runServerComputeSearchCap(env, networkId.String(), "450", "--by=operator.example", "--reason=reviewed payment history")
		if code != 0 {
			tb.Fatalf("exit %d: %s", code, stderr)
		}
		if capOf() != 450 || !strings.Contains(stdout, ": 450, was none\n") || !strings.Contains(stdout, "in force now: 450 searches") ||
			!strings.Contains(stdout, "by operator.example: reviewed payment history\n") {
			tb.Fatalf("after the override: cap %d, output %q", capOf(), stdout)
		}
		// the account the override made holds nothing and stays active
		account, err := model.ComputeAccountGet(ledgerEnv, ctx, networkId)
		if err != nil || account == nil || account.SettledNanoUsd != 0 || account.State != model.ComputeAccountStateActive ||
			account.SearchCapOverride == nil || *account.SearchCapOverride != 450 {
			tb.Fatalf("the account: %+v, %v", account, err)
		}
		version := account.Version
		code, stdout, _ = runServerComputeSearchCap(env, networkId.String(), "5000", "--by=operator.example", "--reason=review raised it")
		if code != 0 || capOf() != 5000 || !strings.Contains(stdout, ": 5000, was 450\n") {
			tb.Fatalf("a second override: exit %d, cap %d, %q", code, capOf(), stdout)
		}
		code, stdout, _ = runServerComputeSearchCap(env, networkId.String(), "--clear", "--by=operator.example", "--reason=review ended")
		if code != 0 || capOf() != settings.SearchCapNew || !strings.Contains(stdout, ": none, was 5000\n") {
			tb.Fatalf("cleared: exit %d, cap %d, %q", code, capOf(), stdout)
		}
		// the override is no change of the balance: the version the projection is ordered by stands
		if account, err := model.ComputeAccountGet(ledgerEnv, ctx, networkId); err != nil || account.Version != version || account.SearchCapOverride != nil {
			tb.Fatalf("the account after the clear: %+v, %v", account, err)
		}
		// an established network's default, 2,000, governs once the override is cleared
		established := server.NewId()
		db, err := ledgerEnv.Db()
		if err != nil {
			tb.Fatal(err)
		}
		if err := db.Tx(ctx, func(tx operator.DbTx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO compute_lot (lot_id, network_id, kind, market, market_ref, amount_nano_usd, remaining_nano_usd, create_time)
				VALUES ($1, $2, $3, $4, $5, $6, $6, $7)
			`, server.NewId(), established, int16(model.ComputeLotKindPurchase), int16(model.ComputeMarketStripe), "pi_test_established",
				int64(10*model.ComputeCreditNanoUsd), time.Now().UTC().Add(-8*24*time.Hour))
			return err
		}); err != nil {
			tb.Fatal(err)
		}
		if code, _, stderr := runServerComputeSearchCap(env, established.String(), "100", "--by=operator.example", "--reason=a lower cap"); code != 0 {
			tb.Fatalf("an established network's override: %s", stderr)
		}
		if searchCap, err := sidecarcontroller.ComputeSearchCap(ledgerEnv, ctx, settings, established); err != nil || searchCap != 100 {
			tb.Fatalf("the established network's cap under its override: %d, %v", searchCap, err)
		}
		if code, _, _ := runServerComputeSearchCap(env, established.String(), "--clear", "--by=operator.example", "--reason=review ended"); code != 0 {
			tb.Fatal("the clear")
		}
		if searchCap, err := sidecarcontroller.ComputeSearchCap(ledgerEnv, ctx, settings, established); err != nil || searchCap != settings.SearchCapEstablished {
			tb.Fatalf("the established network's cap once cleared: %d, %v", searchCap, err)
		}
	})
}
