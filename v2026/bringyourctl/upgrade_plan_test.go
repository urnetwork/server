package main

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func parseUpgradePlanArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

var upgradePlanCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

// The command is a dry run unless --commit is given, and --commit needs the
// dry run's digest; --days is optional. The kind of the days is not: one of
// --given-back and --free-gift, and only one.
func TestUpgradePlanCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	for _, args := range [][]string{
		{"upgrade-plan", "--network_id=" + networkId, "--given-back"},
		{"upgrade-plan", "--network_id=" + networkId, "--free-gift"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--days=395"},
		{"upgrade-plan", "--network_id=" + networkId, "--free-gift", "--commit", "--expect=digest"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--days=395", "--commit", "--expect=digest"},
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		upgradePlan, _ := opts.Bool("upgrade-plan")
		networkIdValue, _ := opts.String("--network_id")
		days, _ := opts.String("--days")
		commit, _ := opts.Bool("--commit")
		expect, _ := opts.String("--expect")
		givenBack, _ := opts.Bool("--given-back")
		freeGift, _ := opts.Bool("--free-gift")
		if givenBack == freeGift || givenBack != strings.Contains(strings.Join(args, " "), "--given-back") {
			t.Fatal("the kind of the days", args, opts)
		}
		if !upgradePlan || networkIdValue != networkId || (days == "395") != strings.Contains(strings.Join(args, " "), "--days") ||
			commit != strings.Contains(strings.Join(args, " "), "--commit") || (expect == "digest") != commit {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"upgrade-plan"},
		{"upgrade-plan", "--network_id=" + networkId},
		{"upgrade-plan", "--network_id=" + networkId, "--days=395"},
		{"upgrade-plan", "--network_id=" + networkId, "--commit", "--expect=digest"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--free-gift"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--commit"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--expect=digest"},
		{"upgrade-plan", "--network_id=" + networkId, "--given-back", "--dry-run"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// An argument that does not parse runs nothing and exits 2.
func TestUpgradePlanRefusesUnparsedArguments(t *testing.T) {
	networkId := server.NewId().String()
	for _, c := range []struct {
		networkId string
		kind      upgradePlanKind
		days      string
		option    string
	}{
		{networkId: "not-an-id", kind: upgradePlanKindGivenBack, days: "", option: "--network_id"},
		{networkId: networkId, kind: upgradePlanKindFreeGift, days: "a year", option: "--days"},
		{networkId: networkId, kind: "", days: "", option: "--given-back"},
		{networkId: networkId, kind: "a year", days: "", option: "--free-gift"},
	} {
		var stdout, stderr bytes.Buffer
		exit := runUpgradePlan(context.Background(), &stdout, &stderr, defaultUpgradePlanSettings(), c.networkId, c.kind, c.days, false, "")
		if exit != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), c.option) {
			t.Fatal("an unparsed argument", c, exit, stdout.String(), stderr.String())
		}
	}
}

func upgradePlanTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = upgradePlanCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// The rows an id holds: its supporter renewals, its transfer balances and its
// audit events.
func upgradePlanTestState(ctx context.Context, id server.Id) (renewals int, balances int, auditEvents int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, id).Scan(&renewals))
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM transfer_balance WHERE network_id = $1`, id).Scan(&balances))
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM audit_network_event WHERE network_id = $1`, id).Scan(&auditEvents))
	})
	return
}

// The network's manual renewals, oldest first: start, paid end and end.
func upgradePlanTestManualRenewals(ctx context.Context, networkId server.Id) [][3]time.Time {
	windows := [][3]time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT start_time, paid_end_time, end_time
				FROM subscription_renewal
				WHERE network_id = $1 AND market = $2 AND subscription_type = $3 AND net_revenue_nano_cents = 0
				ORDER BY start_time
			`,
			networkId,
			model.SubscriptionMarketManual,
			model.SubscriptionTypeSupporter,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var window [3]time.Time
				server.Raise(result.Scan(&window[0], &window[1], &window[2]))
				windows = append(windows, window)
			}
		})
	})
	return windows
}

// The 2025-09-14 shape: an operator names the admin user's id, not its
// network's. The dry run and a commit refuse it and name the network the
// user administers, and nothing is written for the user or for its network.
// The network's own id is then granted a year of Pro, after a dry run whose
// digest the commit names.
func TestUpgradePlanRefusesAUserIdThenGrantsItsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		userId := server.NewId()
		networkId := server.NewId()
		networkName := "upgrade-plan-" + networkId.String()[24:]
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)

		for _, args := range [][]string{
			{"upgrade-plan", "--network_id=" + userId.String(), "--given-back"},
			{"upgrade-plan", "--network_id=" + userId.String(), "--given-back", "--commit", "--expect=0000000000000000"},
		} {
			exit, stdout, stderr := upgradePlanTestRun(t, args)
			refusal := "refused: no network has id " + userId.String() + ": it is the id of a user, the admin of network " +
				networkId.String() + " (" + networkName + ")"
			if exit != 1 || !strings.Contains(stdout, refusal) || strings.Contains(stdout, "digest ") ||
				!strings.Contains(stderr, errUpgradePlanRefused.Error()) {
				t.Fatal("a user's id", args, exit, stdout, stderr)
			}
		}
		for _, id := range []server.Id{userId, networkId} {
			if renewals, balances, auditEvents := upgradePlanTestState(ctx, id); renewals != 0 || balances != 0 || auditEvents != 0 {
				t.Fatal("a refused run wrote", id, renewals, balances, auditEvents)
			}
		}
		if model.IsProNetwork(ctx, networkId) {
			t.Fatal("the network is Pro before its grant")
		}

		exit, stdout, stderr := upgradePlanTestRun(t, []string{"upgrade-plan", "--network_id=" + networkId.String(), "--free-gift"})
		match := upgradePlanCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"upgrade-plan: dry run (read only) at ",
			"network " + networkId.String() + " (" + networkName + "), admin " + networkId.String() + "@",
			"open supporter renewals: 0\n",
			"paid Pro: none runs past now; pro now false\n",
			"insert one manual supporter renewal of 365 days, no revenue:\n",
			"  free gift: a plan bought later starts at once, beside it\n",
			"  from the commit's time\n",
			"state grant\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if renewals, balances, auditEvents := upgradePlanTestState(ctx, networkId); renewals != 0 || balances != 0 || auditEvents != 0 {
			t.Fatal("the dry run wrote", renewals, balances, auditEvents)
		}

		before := server.NowUtc()
		exit, stdout, stderr = upgradePlanTestRun(t, []string{"upgrade-plan", "--network_id=" + networkId.String(), "--free-gift", "--commit", "--expect=" + match[1]})
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "; Pro cycle granted now true; pro now true\n") ||
			!strings.Contains(stdout, "audit upgrade_plan_granted ") {
			t.Fatal("commit", exit, stdout, stderr)
		}
		windows := upgradePlanTestManualRenewals(ctx, networkId)
		if len(windows) != 1 {
			t.Fatal("manual renewals", windows)
		}
		start, paidEnd, end := windows[0][0], windows[0][1], windows[0][2]
		if start.Before(before.Add(-time.Second)) || server.NowUtc().Before(start) ||
			paidEnd.Sub(start) != 365*24*time.Hour || end.Sub(paidEnd) != 24*time.Hour {
			t.Fatal("the year's window", start, paidEnd, end)
		}
		if renewals, _, auditEvents := upgradePlanTestState(ctx, networkId); renewals != 1 || auditEvents != 1 {
			t.Fatal("after the commit", renewals, auditEvents)
		}
		if !model.IsProNetwork(ctx, networkId) {
			t.Fatal("the services do not see Pro after the commit")
		}
		// nothing was written for the user's id
		if renewals, balances, auditEvents := upgradePlanTestState(ctx, userId); renewals != 0 || balances != 0 || auditEvents != 0 {
			t.Fatal("the user's id holds rows", renewals, balances, auditEvents)
		}
	})
}

// A network already paid into the future: the grant starts at its paid Pro
// end, not now, so it adds to the paid time. The dry run writes nothing; a
// commit with another digest writes nothing; the commit stacks the window;
// the same commit again is refused, since the plan now stacks after the new
// paid end.
func TestUpgradePlanStacksAfterThePaidProEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "upgrade-plan-stack-"+networkId.String()[24:], server.NewId())
		now := server.NowUtc().Truncate(time.Second)
		paidStart := now.Add(-10 * 24 * time.Hour)
		paidEnd := now.Add(20 * 24 * time.Hour)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          paidStart,
			EndTime:            paidEnd.Add(30 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(5),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      "upgrade-plan-stack-" + server.NewId().String(),
			PaidEndTime:        &paidEnd,
		}); err != nil {
			t.Fatal(err)
		}
		renewalsBefore, balancesBefore, _ := upgradePlanTestState(ctx, networkId)

		dryRun := []string{"upgrade-plan", "--network_id=" + networkId.String(), "--given-back", "--days=30"}
		exit, stdout, stderr := upgradePlanTestRun(t, dryRun)
		match := upgradePlanCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"open supporter renewals: 1\n",
			"paid Pro through " + paidEnd.Format(time.RFC3339) + "; pro now ",
			"insert one manual supporter renewal of 30 days, no revenue:\n",
			"  days given back: a plan bought later starts after them\n",
			"  from " + paidEnd.Format(time.RFC3339) + ", the paid Pro end\n",
			"  paid to " + paidEnd.Add(30*24*time.Hour).Format(time.RFC3339) + ", Pro to " + paidEnd.Add(31*24*time.Hour).Format(time.RFC3339) + " with its grace\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		digest := match[1]
		if renewals, balances, _ := upgradePlanTestState(ctx, networkId); renewals != renewalsBefore || balances != balancesBefore {
			t.Fatal("the dry run wrote", renewals, balances)
		}

		exit, stdout, stderr = upgradePlanTestRun(t, append(dryRun, "--commit", "--expect=0000000000000000"))
		if exit != 1 || !strings.Contains(stderr, errUpgradePlanDigestMismatch.Error()) || !strings.Contains(stdout, "nothing was written\n") {
			t.Fatal("a commit with another digest", exit, stdout, stderr)
		}
		if renewals, balances, auditEvents := upgradePlanTestState(ctx, networkId); renewals != renewalsBefore || balances != balancesBefore || auditEvents != 0 {
			t.Fatal("a commit with another digest wrote", renewals, balances, auditEvents)
		}

		exit, stdout, stderr = upgradePlanTestRun(t, append(dryRun, "--commit", "--expect="+digest))
		if exit != 0 || stderr != "" {
			t.Fatal("commit", exit, stdout, stderr)
		}
		windows := upgradePlanTestManualRenewals(ctx, networkId)
		if len(windows) != 1 || !windows[0][0].Equal(paidEnd) ||
			!windows[0][1].Equal(paidEnd.Add(30*24*time.Hour)) || !windows[0][2].Equal(paidEnd.Add(31*24*time.Hour)) {
			t.Fatal("the stacked window", windows)
		}

		// the same commit again: the plan now stacks after the new paid end
		exit, stdout, stderr = upgradePlanTestRun(t, append(dryRun, "--commit", "--expect="+digest))
		if exit != 1 || !strings.Contains(stderr, errUpgradePlanDigestMismatch.Error()) ||
			!strings.Contains(stdout, "  from "+paidEnd.Add(30*24*time.Hour).Format(time.RFC3339)+", the paid Pro end\n") {
			t.Fatal("a repeated commit", exit, stdout, stderr)
		}
		if windows := upgradePlanTestManualRenewals(ctx, networkId); len(windows) != 1 {
			t.Fatal("a repeated commit wrote", windows)
		}
		if renewals, _, auditEvents := upgradePlanTestState(ctx, networkId); renewals != renewalsBefore+1 || auditEvents != 1 {
			t.Fatal("after the repeat", renewals, auditEvents)
		}
	})
}

// A make-good the command stacked after a paid window slides up when a refund
// cuts that window short (model/payment_make_good_slide_model.go): the refund's
// end leaves the make-good starting at the refund, its length kept, and the
// network Pro throughout. Before the slide the make-good kept its stacked
// start, and the network was out of Pro until then.
func TestUpgradePlanStackedMakeGoodSlidesToARefund(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "upgrade-plan-slide-"+networkId.String()[24:], server.NewId())
		now := server.NowUtc().Truncate(time.Second)
		paidStart := now.Add(-10 * 24 * time.Hour)
		paidEnd := now.Add(20 * 24 * time.Hour)
		transactionId := "upgrade-plan-slide-" + server.NewId().String()
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          paidStart,
			EndTime:            paidEnd.Add(30 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(5),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      transactionId,
			PaidEndTime:        &paidEnd,
		}); err != nil {
			t.Fatal(err)
		}
		if !model.GrantProCycleForNetwork(ctx, networkId) {
			t.Fatal("no cycle granted for the paid window")
		}

		dryRun := []string{"upgrade-plan", "--network_id=" + networkId.String(), "--given-back", "--days=365"}
		exit, stdout, stderr := upgradePlanTestRun(t, dryRun)
		match := upgradePlanCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil || !strings.Contains(stdout, "  from "+paidEnd.Format(time.RFC3339)+", the paid Pro end\n") {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		exit, stdout, stderr = upgradePlanTestRun(t, append(dryRun, "--commit", "--expect="+match[1]))
		if exit != 0 || stderr != "" {
			t.Fatal("commit", exit, stdout, stderr)
		}

		refundedAt := server.NowUtc()
		ended, err := model.EndReconciledEntitlementForNetworkTransactions(ctx, networkId, model.SubscriptionMarketSolana, []string{transactionId}, refundedAt)
		if err != nil || !ended {
			t.Fatal("the refund ended nothing", ended, err)
		}
		windows := upgradePlanTestManualRenewals(ctx, networkId)
		if len(windows) != 1 || !windows[0][0].Equal(refundedAt) ||
			!windows[0][1].Equal(refundedAt.Add(365*24*time.Hour)) || !windows[0][2].Equal(refundedAt.Add(366*24*time.Hour)) {
			t.Fatal("the make-good after the refund, want it from the refund", refundedAt, windows)
		}
		if !model.IsProNetworkFresh(ctx, networkId) {
			t.Fatal("not Pro after the refund: the make-good left a gap")
		}
	})
}

// A grant outside 1 to the maximum days, and a deleted network's id, are
// refused and write nothing.
func TestUpgradePlanRefusesItsLengthAndADeletedNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "upgrade-plan-days-"+networkId.String()[24:], server.NewId())
		for _, days := range []string{"0", "-1", "3661"} {
			exit, stdout, stderr := upgradePlanTestRun(t, []string{"upgrade-plan", "--network_id=" + networkId.String(), "--given-back", "--days=" + days})
			if exit != 1 || !strings.Contains(stdout, "refused: the grant must be 1 to 3660 days, not "+days) || !strings.Contains(stderr, errUpgradePlanRefused.Error()) {
				t.Fatal("days", days, exit, stdout, stderr)
			}
		}

		deletedId := server.NewId()
		deletedAt := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		server.Tx(ctx, func(tx server.PgTx) {
			model.RecordNetworkDeletionInTx(tx, ctx, deletedId, model.NetworkDeletionSourceAccount, deletedAt)
		})
		exit, stdout, stderr := upgradePlanTestRun(t, []string{"upgrade-plan", "--network_id=" + deletedId.String(), "--given-back", "--commit", "--expect=0000000000000000"})
		if exit != 1 || !strings.Contains(stdout, "refused: no network has id "+deletedId.String()+": that network was deleted at "+deletedAt.Format(time.RFC3339)) {
			t.Fatal("a deleted network", exit, stdout, stderr)
		}
		for _, id := range []server.Id{networkId, deletedId} {
			if renewals, balances, auditEvents := upgradePlanTestState(ctx, id); renewals != 0 || balances != 0 || auditEvents != 0 {
				t.Fatal("a refused run wrote", id, renewals, balances, auditEvents)
			}
		}
	})
}

// Days given back count as paid for, whatever starts next: a plan bought later
// starts after them, not beside them. A free gift was paid for by nobody and
// delays nothing. The kind is in the audit event and in the digest: a dry run of
// one kind commits nothing of the other. Before, the command wrote both alike, and
// a plan bought later ran beside days that were owed.
func TestUpgradePlanDaysGivenBackCountAsPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		proCycleGrantTestPlan(t)
		auditEventId := regexp.MustCompile(`audit upgrade_plan_granted event_id=([0-9a-f-]+) `)
		for _, kind := range []struct {
			option string
			other  string
			name   string
			paid   bool
		}{
			{option: "--given-back", other: "--free-gift", name: "given-back", paid: true},
			{option: "--free-gift", other: "--given-back", name: "free-gift", paid: false},
		} {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "upgrade-plan-kind-"+networkId.String()[24:], server.NewId())
			args := func(option string, more ...string) []string {
				return append([]string{"upgrade-plan", "--network_id=" + networkId.String(), option, "--days=90"}, more...)
			}
			exit, stdout, stderr := upgradePlanTestRun(t, args(kind.option))
			match := upgradePlanCommitLine.FindStringSubmatch(stdout)
			if exit != 0 || stderr != "" || match == nil ||
				!strings.Contains(stdout, "to grant exactly this: bringyourctl upgrade-plan --network_id="+networkId.String()+" "+kind.option+" --days=90 --commit ") {
				t.Fatal("dry run", kind.name, exit, stdout, stderr)
			}
			exit, stdout, stderr = upgradePlanTestRun(t, args(kind.other, "--commit", "--expect="+match[1]))
			if exit != 1 || !strings.Contains(stderr, errUpgradePlanDigestMismatch.Error()) {
				t.Fatal("a commit of the other kind", kind.name, exit, stdout, stderr)
			}
			if renewals, balances, auditEvents := upgradePlanTestState(ctx, networkId); renewals != 0 || balances != 0 || auditEvents != 0 {
				t.Fatal("a commit of the other kind wrote", kind.name, renewals, balances, auditEvents)
			}
			exit, stdout, stderr = upgradePlanTestRun(t, args(kind.option, "--commit", "--expect="+match[1]))
			eventMatch := auditEventId.FindStringSubmatch(stdout)
			if exit != 0 || stderr != "" || eventMatch == nil {
				t.Fatal("commit", kind.name, exit, stdout, stderr)
			}

			var transactionId string
			var eventKind string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(transaction_id, '') FROM subscription_renewal WHERE network_id = $1`, networkId).Scan(&transactionId))
				server.Raise(conn.QueryRow(ctx, `SELECT event_details::jsonb ->> 'kind' FROM audit_network_event WHERE network_id = $1 AND event_id = $2`, networkId, server.RequireParseId(eventMatch[1])).Scan(&eventKind))
			})
			wantTransactionId := ""
			if kind.paid {
				wantTransactionId = "makegood:upgrade-plan:" + eventMatch[1]
			}
			if transactionId != wantTransactionId || eventKind != kind.name {
				t.Fatalf("%s wrote the renewal %q and the kind %q, want %q", kind.name, transactionId, eventKind, wantTransactionId)
			}

			// where a plan bought now would start
			windows := upgradePlanTestManualRenewals(ctx, networkId)
			end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc())
			if len(windows) != 1 || kind.paid != (end != nil) || end != nil && !end.Equal(windows[0][1]) {
				t.Fatalf("after %s a plan bought now would start %v, the days %v", kind.name, end, windows)
			}
		}
	})
}
