package main

// `bringyourctl network founder --grant` (network_founder_grant.go): the dry
// run, the digest-bound commit that puts a Pro buyer on the Pro (Founder)
// plan, and its refusals. Every network is synthetic.

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var networkFounderGrantCommitLine = regexp.MustCompile(`--grant --commit --expect=([0-9a-f]{16})\n`)

func networkFounderGrantTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = networkFounderGrantCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

func networkFounderGrantTestRowCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_founder WHERE network_id = $1`, networkId).Scan(&count))
	})
	return
}

// A new network with a supporter renewal of the market from start to end and,
// when pro, its Pro balance. A Stripe invoice that charged has revenue; a
// Stripe trial is a $0 invoice.
func networkFounderGrantTestNetwork(t testing.TB, ctx context.Context, name string, market string, start time.Time, end time.Time, revenue float64, pro bool) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String()[24:], server.NewId())
	paidEndTime := end.Add(-24 * time.Hour)
	if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            end,
		NetRevenue:         model.UsdToNanoCents(revenue),
		TransactionId:      "synthetic-" + server.NewId().String(),
		SubscriptionMarket: market,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		t.Fatal(err)
	}
	if pro {
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:         networkId,
			StartTime:         start,
			EndTime:           end,
			SubsidyNetRevenue: model.UsdToNanoCents(revenue),
			Pro:               true,
		})
	}
	return networkId
}

// The grant parses as a dry run and with a commit, in either option order;
// --commit needs --expect, and --commit is only for --grant.
func TestNetworkFounderGrantCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	for _, args := range [][]string{
		{"network", "founder", "--network_id=" + networkId, "--grant"},
		{"network", "founder", "--network_id=" + networkId, "--grant", "--commit", "--expect=0123456789abcdef"},
		{"network", "founder", "--grant", "--network_id=" + networkId, "--commit", "--expect=0123456789abcdef"},
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		founder, _ := opts.Bool("founder")
		grant, _ := opts.Bool("--grant")
		parsedNetworkId, _ := opts.String("--network_id")
		if !founder || !grant || parsedNetworkId != networkId {
			t.Fatal("command line", args, opts)
		}
	}
	opts, err := parseUpgradePlanArgs([]string{"network", "founder", "--network_id=" + networkId})
	if err != nil {
		t.Fatal(err)
	}
	if grant, _ := opts.Bool("--grant"); grant {
		t.Fatal("the read-only form parsed as a grant")
	}
	for _, args := range [][]string{
		{"network", "founder", "--network_id=" + networkId, "--grant", "--commit"},
		{"network", "founder", "--network_id=" + networkId, "--grant", "--expect=0123456789abcdef"},
		{"network", "founder", "--network_id=" + networkId, "--commit", "--expect=0123456789abcdef"},
		{"network", "founder", "--grant"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// A network that bought Pro after the cutoff (a Stripe yearly that charged)
// and holds it: the dry run prints its paid period, no row and the row to
// write, and writes nothing; the commit writes an active row, basis
// owner_grant, with 1000 and the cutoff's time, prints the audit line, and the
// network holds Pro (Founder) at 1000. The same commit again is refused by the
// row it wrote.
func TestNetworkFounderGrantPutsAProBuyerOnTheFounderPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := networkFounderGrantTestNetwork(t, ctx, "founder-grant", model.SubscriptionMarketStripe, now.Add(-24*time.Hour), now.Add(365*24*time.Hour), 40, true)
		args := []string{"network", "founder", "--network_id=" + networkId.String(), "--grant"}

		exit, stdout, stderr := networkFounderGrantTestRun(t, args)
		match := networkFounderGrantCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"network founder --grant: dry run (read only) at ",
			"pro now: true\n",
			"paid Pro periods: 1\n",
			"  stripe ",
			"founder row: none\n",
			"write a founder row: state active, basis owner_grant, proxy limit 1000, cutoff 2026-12-06T00:00:00Z\n",
			"state grant\n",
			"to write exactly this: bringyourctl network founder --network_id=" + networkId.String() + " --grant --commit --expect=",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if rows := networkFounderGrantTestRowCount(ctx, networkId); rows != 0 {
			t.Fatal("the dry run wrote", rows)
		}

		commitArgs := append(append([]string{}, args...), "--commit", "--expect="+match[1])
		exit, stdout, stderr = networkFounderGrantTestRun(t, commitArgs)
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "audit network_founder_grant network_id="+networkId.String()+" state=active basis=owner_grant proxy_limit=1000 cutoff=2026-12-06T00:00:00Z paid_periods=1 digest="+match[1]+"\n") {
			t.Fatal("commit", exit, stdout, stderr)
		}
		row := model.GetNetworkFounder(ctx, networkId)
		if row == nil || row.State != model.NetworkFounderStateActive || row.Basis != model.NetworkFounderBasisOwnerGrant || row.ProxyLimit != 1000 || !row.CutoffTime.Equal(server.NetworkFounderCutoffTime()) {
			t.Fatal("the row", row)
		}
		status := model.GetNetworkFounderStatus(ctx, networkId, true)
		if !status.Founder || status.ProxyLimit != 1000 || model.NetworkPlanLabel(ctx, networkId, true) != model.PlanLabelProFounder {
			t.Fatal("the plan", status)
		}

		// the same commit again: the row it wrote refuses it
		exit, stdout, stderr = networkFounderGrantTestRun(t, commitArgs)
		if exit != 1 || !strings.Contains(stdout, "the network already has a Pro (Founder) row (state active, basis owner_grant)") || !strings.Contains(stderr, errNetworkFounderGrantRefused.Error()) || networkFounderGrantTestRowCount(ctx, networkId) != 1 {
			t.Fatal("a repeated commit", exit, stdout, stderr)
		}
	})
}

// Refused, writing nothing: a network that already has a row (a cutoff
// Founder), one whose Pro is a Stripe trial ($0 invoice, no purchase), one
// that paid once but holds no Pro now, and an id that is not a live network.
// A commit whose digest is not the dry run's writes nothing either.
func TestNetworkFounderGrantRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour

		founderId := networkFounderGrantTestNetwork(t, ctx, "founder-grant-founder", model.SubscriptionMarketStripe, now.Add(-30*day), now.Add(335*day), 40, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_founder (network_id, state, basis, proxy_limit, cutoff_time) VALUES ($1, $2, $3, 1000, $4)`,
				founderId,
				model.NetworkFounderStateActive,
				model.NetworkFounderBasisPaid,
				server.NetworkFounderCutoffTime(),
			))
		})
		trialId := networkFounderGrantTestNetwork(t, ctx, "founder-grant-trial", model.SubscriptionMarketStripe, now.Add(-day), now.Add(6*day), 0, true)
		lapsedId := networkFounderGrantTestNetwork(t, ctx, "founder-grant-lapsed", model.SubscriptionMarketStripe, now.Add(-60*day), now.Add(-30*day), 5, false)
		unknownId := server.NewId()

		for _, c := range []struct {
			name      string
			networkId server.Id
			refusal   string
		}{
			{"a network with a row", founderId, "the network already has a Pro (Founder) row (state active, basis paid)"},
			{"a trial, not a purchase", trialId, "the network has no paid Pro period"},
			{"a buyer without Pro now", lapsedId, "the network does not hold Pro now"},
			{"not a live network", unknownId, "no network has id " + unknownId.String()},
		} {
			exit, stdout, stderr := networkFounderGrantTestRun(t, []string{"network", "founder", "--network_id=" + c.networkId.String(), "--grant"})
			if exit != 1 || !strings.Contains(stdout, c.refusal) || strings.Contains(stdout, "digest ") || !strings.Contains(stderr, errNetworkFounderGrantRefused.Error()) {
				t.Fatalf("%s: exit %d, want the refusal %q\n%s\n%s", c.name, exit, c.refusal, stdout, stderr)
			}
			exit, _, stderr = networkFounderGrantTestRun(t, []string{"network", "founder", "--network_id=" + c.networkId.String(), "--grant", "--commit", "--expect=0123456789abcdef"})
			if exit != 1 || !strings.Contains(stderr, errNetworkFounderGrantRefused.Error()) {
				t.Fatalf("%s: a commit was not refused: exit %d\n%s", c.name, exit, stderr)
			}
		}
		for _, networkId := range []server.Id{trialId, lapsedId, unknownId} {
			if rows := networkFounderGrantTestRowCount(ctx, networkId); rows != 0 {
				t.Fatal("a refused run wrote", networkId, rows)
			}
		}
		if row := model.GetNetworkFounder(ctx, founderId); row == nil || row.Basis != model.NetworkFounderBasisPaid {
			t.Fatal("a refused run changed the cutoff's row", row)
		}

		// a buyer, but not the dry run's digest
		buyerId := networkFounderGrantTestNetwork(t, ctx, "founder-grant-stale", model.SubscriptionMarketStripe, now.Add(-day), now.Add(30*day), 5, true)
		exit, _, stderr := networkFounderGrantTestRun(t, []string{"network", "founder", "--network_id=" + buyerId.String(), "--grant", "--commit", "--expect=0123456789abcdef"})
		if exit != 1 || !strings.Contains(stderr, errNetworkFounderGrantDigestMismatch.Error()) || networkFounderGrantTestRowCount(ctx, buyerId) != 0 {
			t.Fatal("a stale digest", exit, stderr)
		}
	})
}

// A new network that redeemed one code with the given revenue (a sold code has
// revenue, a free one none). With grandfatheredPro its balance is Pro for the
// code's whole window, as a code redeemed before data codes became data only
// (July 2026) kept it: the lifetime-deal code. Without, the code is data only.
func networkFounderGrantTestCodeNetwork(t testing.TB, ctx context.Context, name string, revenue float64, grandfatheredPro bool) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String()[24:], server.NewId())
	code, err := model.CreateBalanceCode(
		ctx,
		model.ByteCount(1024*1024),
		100*365*24*time.Hour,
		model.UsdToNanoCents(revenue),
		"synthetic-"+server.NewId().String(),
		"synthetic-"+server.NewId().String(),
		"synthetic@example.com",
	)
	if err != nil {
		t.Fatal(err)
	}
	redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{
		Secret:    code.Secret,
		NetworkId: networkId,
	}, ctx)
	if err != nil || redeemed == nil || redeemed.Error != nil || redeemed.TransferBalance == nil {
		t.Fatal("redeem", err, redeemed)
	}
	if grandfatheredPro {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE transfer_balance SET pro = true WHERE balance_id = $1`,
				redeemed.TransferBalance.TransferBalanceId,
			))
		})
	}
	return networkId
}

// A redeemed code that was sold counts as a purchase (owner, 2026-12-17: "Yes,
// codes count"): a network whose Pro is a lifetime-deal code, with no store
// renewal at all, is granted. A free code, a sold code that grants data only
// beside a Stripe trial's Pro, and a sold code that was cancelled are not
// purchases of Pro, and are refused. Before codes counted, the paid periods
// were read from the store renewals only, and a lifetime-deal buyer was
// refused as one that never bought Pro.
func TestNetworkFounderGrantCountsARedeemedPaidCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour

		lifetimeId := networkFounderGrantTestCodeNetwork(t, ctx, "founder-grant-lifetime", 0.4, true)
		args := []string{"network", "founder", "--network_id=" + lifetimeId.String(), "--grant"}
		exit, stdout, stderr := networkFounderGrantTestRun(t, args)
		match := networkFounderGrantCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"pro now: true\n",
			"paid Pro periods: 1\n",
			"  " + model.NetworkFounderGrantMarketCode + " ",
			"founder row: none\n",
			"state grant\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		exit, stdout, stderr = networkFounderGrantTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+match[1]))
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "audit network_founder_grant network_id="+lifetimeId.String()+" state=active basis=owner_grant proxy_limit=1000 ") {
			t.Fatal("commit", exit, stdout, stderr)
		}
		if row := model.GetNetworkFounder(ctx, lifetimeId); row == nil || row.State != model.NetworkFounderStateActive || row.Basis != model.NetworkFounderBasisOwnerGrant {
			t.Fatal("the row", row)
		}

		freeCodeId := networkFounderGrantTestCodeNetwork(t, ctx, "founder-grant-free-code", 0, true)
		dataCodeId := networkFounderGrantTestNetwork(t, ctx, "founder-grant-data-code", model.SubscriptionMarketStripe, now.Add(-day), now.Add(6*day), 0, true)
		{
			// a sold data code on the trial's network: data only
			code, err := model.CreateBalanceCode(ctx, model.ByteCount(1024*1024), 30*day, model.UsdToNanoCents(5), "synthetic-"+server.NewId().String(), "synthetic-"+server.NewId().String(), "synthetic@example.com")
			if err != nil {
				t.Fatal(err)
			}
			if redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{Secret: code.Secret, NetworkId: dataCodeId}, ctx); err != nil || redeemed == nil || redeemed.Error != nil {
				t.Fatal("redeem", err, redeemed)
			}
		}
		cancelledId := networkFounderGrantTestCodeNetwork(t, ctx, "founder-grant-cancelled-code", 0.4, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance_code SET cancel_time = $2 WHERE network_id = $1`, cancelledId, now))
		})

		for _, c := range []struct {
			name      string
			networkId server.Id
		}{
			{"a free code", freeCodeId},
			{"a data-only code beside a trial", dataCodeId},
			{"a cancelled code", cancelledId},
		} {
			exit, stdout, stderr := networkFounderGrantTestRun(t, []string{"network", "founder", "--network_id=" + c.networkId.String(), "--grant"})
			if exit != 1 || !strings.Contains(stdout, "pro now: true\n") || !strings.Contains(stdout, "the network has no paid Pro period") || strings.Contains(stdout, "digest ") || !strings.Contains(stderr, errNetworkFounderGrantRefused.Error()) {
				t.Fatalf("%s: exit %d, want the refusal for no paid Pro period\n%s\n%s", c.name, exit, stdout, stderr)
			}
			if rows := networkFounderGrantTestRowCount(ctx, c.networkId); rows != 0 {
				t.Fatal("a refused run wrote", c.name, rows)
			}
		}
	})
}
