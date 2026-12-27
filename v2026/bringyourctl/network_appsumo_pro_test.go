package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func networkAppSumoProTestRun(t testing.TB, args ...string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(append([]string{"network", "appsumo-pro"}, args...))
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = networkAppSumoProCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// The command names one network and one balance, is a dry run unless --commit is
// given, and --commit needs the dry run's digest.
func TestNetworkAppSumoProCommandLine(t *testing.T) {
	networkId := "--network_id=" + server.NewId().String()
	balanceId := "--balance_id=" + server.NewId().String()
	for _, args := range [][]string{
		{"network", "appsumo-pro", networkId},
		{"network", "appsumo-pro", balanceId},
		{"network", "appsumo-pro", networkId, balanceId, "--commit"},
		{"network", "appsumo-pro", networkId, balanceId, "--expect=0123456789abcdef"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
	for _, args := range [][]string{{"--network_id=no-id", balanceId}, {networkId, "--balance_id=no-id"}} {
		if exit, stdout, stderr := networkAppSumoProTestRun(t, args...); exit != 2 || stdout != "" || !strings.Contains(stderr, "no-id") {
			t.Fatal("an id that does not parse", args, exit, stdout, stderr)
		}
	}
}

// The dry run prints the command that commits exactly what it read. That command
// marks the balance and prints the audit line; it again finds the mark made.
func TestNetworkAppSumoProCommitsWhatItsDryRunPrinted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-"+networkId.String()[24:], server.NewId())
		code, err := model.CreateBalanceCode(ctx, 10*model.Tib, 36500*24*time.Hour, model.UsdToNanoCents(40), server.NewId().String(), server.NewId().String(), "")
		if err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE transfer_balance_code SET create_time = $2 WHERE balance_code_id = $1`,
				code.BalanceCodeId,
				time.Date(2026, time.January, 6, 19, 0, 0, 0, time.UTC),
			))
		})
		redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{Secret: code.Secret, NetworkId: networkId}, ctx)
		if err != nil || redeemed.TransferBalance == nil {
			t.Fatal(err, redeemed)
		}
		named := []string{"--network_id=" + networkId.String(), "--balance_id=" + redeemed.TransferBalance.TransferBalanceId.String()}

		exit, stdout, stderr := networkAppSumoProTestRun(t, named...)
		_, commitLine, found := strings.Cut(stdout, "to mark exactly this: bringyourctl network appsumo-pro ")
		if exit != 0 || stderr != "" || !found || !strings.Contains(stdout, "state mark\n") || model.IsProNetwork(ctx, networkId) {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		commit := strings.Fields(commitLine)
		exit, stdout, stderr = networkAppSumoProTestRun(t, commit...)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "audit appsumo_pro_marked event_id=") || !model.IsProNetwork(ctx, networkId) {
			t.Fatal("commit", exit, stdout, stderr)
		}
		exit, stdout, stderr = networkAppSumoProTestRun(t, commit...)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "already marked at") || strings.Contains(stdout, "audit ") {
			t.Fatal("commit again", exit, stdout, stderr)
		}
		exit, stdout, stderr = networkAppSumoProTestRun(t, named[0], "--balance_id="+server.NewId().String())
		if exit != 1 || !strings.Contains(stdout, "refused: no balance has id") || !strings.Contains(stderr, "nothing was written") {
			t.Fatal("refusal", exit, stdout, stderr)
		}
	})
}
