package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func parseProCycleGrantArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

var proCycleGrantCommitLine = regexp.MustCompile(`commit with: --commit --expect=([0-9a-f]{16})\n`)

// The command is a dry run unless --commit is given, and --commit needs the
// dry run's digest.
func TestProCycleGrantCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	for _, args := range [][]string{
		{"pro", "cycle-grant", "--network_id=" + networkId},
		{"pro", "cycle-grant", "--network_ids_file=networks.txt"},
		{"pro", "cycle-grant", "--network_ids_file=networks.txt", "--commit", "--expect=digest"},
	} {
		opts, err := parseProCycleGrantArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		pro, _ := opts.Bool("pro")
		cycleGrant, _ := opts.Bool("cycle-grant")
		commit, _ := opts.Bool("--commit")
		expect, _ := opts.String("--expect")
		if !pro || !cycleGrant || commit != (len(args) == 5) || (expect == "digest") != commit {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"pro", "cycle-grant"},
		{"pro", "cycle-grant", "--network_id=" + networkId, "--network_ids_file=networks.txt"},
		{"pro", "cycle-grant", "--network_id=" + networkId, "--commit"},
		{"pro", "cycle-grant", "--network_id=" + networkId, "--expect=digest"},
	} {
		if _, err := parseProCycleGrantArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// Sets the Pro plan for the test: 10 TiB a cycle, SOCKS and WireGuard in Pro
// only and enforced, and a Pro concurrent-client allowance above the free one.
func proCycleGrantTestPlan(t testing.TB) {
	config := model.Pro()
	previous := *config
	t.Cleanup(func() { *config = previous })
	config.EnforceFeatures = true
	config.Pro.Data = 10 * model.Tib
	config.Pro.SocksProxy = true
	config.Pro.WireguardProxy = true
	config.Pro.ConcurrentClients = 10
	config.Free.SocksProxy = false
	config.Free.WireguardProxy = false
	config.Free.ConcurrentClients = 2
}

// A paid yearly App Store subscriber written before paid_end_time: the row has
// the year and its day of grace, the activation balance a month, and the last
// calendar grant ended five days ago, so the network holds no Pro now.
func proCycleGrantTestNetwork(t testing.TB, ctx context.Context, now time.Time) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "pro-cycle-grant-"+networkId.String()[24:], server.NewId())
	yearStart := now.Add(-330 * 24 * time.Hour)
	if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          yearStart,
		EndTime:            yearStart.Add(366 * 24 * time.Hour),
		NetRevenue:         model.UsdToNanoCents(31.99),
		SubscriptionMarket: model.SubscriptionMarketApple,
		TransactionId:      "pro-cycle-grant-" + server.NewId().String(),
	}); err != nil {
		t.Fatal(err)
	}
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             yearStart,
		EndTime:               yearStart.Add(32 * 24 * time.Hour),
		StartBalanceByteCount: 600 * model.Gib,
		BalanceByteCount:      600 * model.Gib,
		Pro:                   true,
	})
	legacyEnd := now.Add(-5 * 24 * time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(model.AddGrantTransferBalanceInTx(tx, ctx, networkId, model.GrantKindPro, 10*model.Tib, legacyEnd.Add(-31*24*time.Hour), legacyEnd))
	})
	return networkId
}

// The network's recorded cycles and its Pro balances that are active now.
func proCycleGrantTestState(ctx context.Context, networkId server.Id) (cycles int, activePro int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM pro_grant_cycle WHERE network_id = $1`, networkId).Scan(&cycles))
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM transfer_balance WHERE network_id = $1 AND pro AND start_time <= now() AND now() < end_time`,
			networkId,
		).Scan(&activePro))
	})
	return
}

func proCycleGrantTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseProCycleGrantArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = proCycleGrantCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// The dry run writes nothing and prints the cycle and the digest; a commit
// with another digest writes nothing; a commit with the dry run's digest
// grants each network once, through the sweep's grant, and the services then
// see Pro, SOCKS, WireGuard and the Pro allowance; repeating the commit, or
// the sweep, grants nothing more.
func TestProCycleGrantDryRunThenCommitGrantsEachNetworkOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		now := server.NowUtc()
		networkIds := []server.Id{
			proCycleGrantTestNetwork(t, ctx, now),
			proCycleGrantTestNetwork(t, ctx, now),
		}
		path := filepath.Join(t.TempDir(), "networks.txt")
		if err := os.WriteFile(path, []byte(networkIds[0].String()+"\n\n"+networkIds[1].String()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, networkId := range networkIds {
			if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 0 || activePro != 0 {
				t.Fatal("fixture", networkId, cycles, activePro)
			}
			if model.IsProNetwork(ctx, networkId) {
				t.Fatal("the fixture network is Pro before the grant")
			}
		}

		exit, stdout, stderr := proCycleGrantTestRun(t, []string{"pro", "cycle-grant", "--network_ids_file=" + path})
		match := proCycleGrantCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		digest := match[1]
		for _, want := range []string{
			"pro cycle-grant dry run (read only): 2 networks, 0 refused\n",
			"network " + networkIds[0].String() + " at ",
			"network " + networkIds[1].String() + " at ",
			"pro now false",
			"grant 10tib (10995116277760 bytes)",
			"carries a grant true, already recorded false",
			"digest " + digest + "\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		for _, networkId := range networkIds {
			if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 0 || activePro != 0 {
				t.Fatal("the dry run wrote", networkId, cycles, activePro)
			}
		}

		exit, stdout, stderr = proCycleGrantTestRun(t, []string{"pro", "cycle-grant", "--network_ids_file=" + path, "--commit", "--expect=0000000000000000"})
		if exit != 1 || !strings.Contains(stderr, errProCycleGrantDigestMismatch.Error()) || strings.Contains(stdout, "granted true") {
			t.Fatal("a commit with another digest", exit, stdout, stderr)
		}
		for _, networkId := range networkIds {
			if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 0 || activePro != 0 {
				t.Fatal("a commit with another digest wrote", networkId, cycles, activePro)
			}
		}

		exit, stdout, stderr = proCycleGrantTestRun(t, []string{"pro", "cycle-grant", "--network_ids_file=" + path, "--commit", "--expect=" + digest})
		if exit != 0 || stderr != "" || strings.Count(stdout, "granted true, cycle recorded true; services see pro true, socks true, wireguard true, concurrent clients 10; verified true") != 2 {
			t.Fatal("commit", exit, stdout, stderr)
		}
		for _, networkId := range networkIds {
			if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 1 || activePro != 1 {
				t.Fatal("after the commit", networkId, cycles, activePro)
			}
			if !model.IsProNetwork(ctx, networkId) ||
				!model.NetworkFeatureAllowed(ctx, networkId, model.FeatureSocksProxy) ||
				!model.NetworkFeatureAllowed(ctx, networkId, model.FeatureWireguardProxy) {
				t.Fatal("the services do not see Pro after the commit", networkId)
			}
		}

		// once: the same commit is refused, and the sweep finds the cycles granted
		exit, stdout, stderr = proCycleGrantTestRun(t, []string{"pro", "cycle-grant", "--network_ids_file=" + path, "--commit", "--expect=" + digest})
		if exit != 1 || !strings.Contains(stdout, "REFUSED: no cycle is due") || !strings.Contains(stderr, errProCycleGrantRefused.Error()) {
			t.Fatal("a repeated commit", exit, stdout, stderr)
		}
		granted, _ := model.GrantDueProCycles(ctx)
		for _, networkId := range networkIds {
			for _, grantedId := range granted {
				if grantedId == networkId {
					t.Fatal("the sweep granted the network again", networkId)
				}
			}
			if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 1 || activePro != 1 {
				t.Fatal("after the repeats", networkId, cycles, activePro)
			}
		}
	})
}

// A network with nothing due is refused: no digest line, nothing written.
func TestProCycleGrantRefusesANetworkWithNothingDue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "pro-cycle-grant-free-"+networkId.String()[24:], server.NewId())
		for _, args := range [][]string{
			{"pro", "cycle-grant", "--network_id=" + networkId.String()},
			{"pro", "cycle-grant", "--network_id=" + server.NewId().String()},
		} {
			exit, stdout, stderr := proCycleGrantTestRun(t, args)
			if exit != 1 || !strings.Contains(stdout, "REFUSED: ") || strings.Contains(stdout, "commit with:") || !strings.Contains(stderr, errProCycleGrantRefused.Error()) {
				t.Fatal("refused", args, exit, stdout, stderr)
			}
		}
		if cycles, activePro := proCycleGrantTestState(ctx, networkId); cycles != 0 || activePro != 0 {
			t.Fatal("a refused run wrote", cycles, activePro)
		}
	})
}
