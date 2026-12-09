package main

// `bringyourctl payments goodwill` (payments_goodwill.go): the dry run, the
// digest-bound commit and its refusals, and the marker it writes keeping the
// window from the end. Every network and transaction is synthetic.

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

var paymentsGoodwillCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

func paymentsGoodwillTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = paymentsGoodwillCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// The goodwill markers of the network's transaction, latest first.
func paymentsGoodwillTestMarkers(ctx context.Context, networkId server.Id, transactionId string) int {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM payment_reconciliation_event WHERE action = $1 AND network_id = $2 AND evidence = $3`,
			model.PaymentReconcileActionGoodwill,
			networkId,
			transactionId,
		).Scan(&count))
	})
	return count
}

// The command parses with and without a commit, and needs every argument.
func TestPaymentsGoodwillCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	base := []string{"payments", "goodwill", "--network_id=" + networkId, "--transaction_id=synthetic-txn", "--until=2030-01-02T03:04:05Z", "--reason=goodwill-upgrade"}
	for _, args := range [][]string{
		base,
		append(append([]string{}, base...), "--commit", "--expect=0123456789abcdef"),
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		goodwill, _ := opts.Bool("goodwill")
		transactionId, _ := opts.String("--transaction_id")
		until, _ := opts.String("--until")
		reason, _ := opts.String("--reason")
		if !goodwill || transactionId != "synthetic-txn" || until != "2030-01-02T03:04:05Z" || reason != "goodwill-upgrade" {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"payments", "goodwill", "--network_id=" + networkId, "--transaction_id=synthetic-txn", "--until=2030-01-02T03:04:05Z"},
		append(append([]string{}, base...), "--commit"),
		append(append([]string{}, base...), "--expect=0123456789abcdef"),
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// The dry run prints the transaction's App Store window and the digest and
// writes nothing; a commit with another digest writes nothing; the commit
// writes the marker, the end then keeps the window, and the same commit again
// is refused, since the marker in force is part of the digest.
func TestPaymentsGoodwillSetsAMarkerTheEndHonors(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "payments-goodwill-"+networkId.String()[24:], server.NewId())
		transactionId := "synthetic-goodwill-command"
		now := server.NowUtc().Truncate(time.Microsecond)
		ends := now.Add(240 * 24 * time.Hour)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-125 * 24 * time.Hour),
			EndTime:            ends,
			NetRevenue:         model.UsdToNanoCents(32.0),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      transactionId,
		}); err != nil {
			t.Fatal(err)
		}
		until := ends.UTC().Format(time.RFC3339)
		args := []string{"payments", "goodwill", "--network_id=" + networkId.String(), "--transaction_id=" + transactionId, "--until=" + until, "--reason=goodwill-upgrade"}

		exit, stdout, stderr := paymentsGoodwillTestRun(t, args)
		match := paymentsGoodwillCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"payments goodwill: dry run (read only) at ",
			"App Store renewals of transaction " + transactionId + ": 1\n",
			"marker in force: none\n",
			"write a goodwill marker: the window is never ended before " + until + " (goodwill-upgrade)\n",
			"state set\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if markers := paymentsGoodwillTestMarkers(ctx, networkId, transactionId); markers != 0 {
			t.Fatal("the dry run wrote", markers)
		}

		exit, _, stderr = paymentsGoodwillTestRun(t, append(append([]string{}, args...), "--commit", "--expect=0000000000000000"))
		if exit != 1 || !strings.Contains(stderr, errPaymentsGoodwillDigestMismatch.Error()) || paymentsGoodwillTestMarkers(ctx, networkId, transactionId) != 0 {
			t.Fatal("a commit with another digest", exit, stderr)
		}

		exit, stdout, stderr = paymentsGoodwillTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+match[1]))
		if exit != 0 || stderr != "" || !strings.Contains(stdout, "audit payment_goodwill ") || paymentsGoodwillTestMarkers(ctx, networkId, transactionId) != 1 {
			t.Fatal("commit", exit, stdout, stderr)
		}

		// the end keeps the marked window
		ended, err := model.EndReconciledEntitlementForNetworkTransactions(ctx, networkId, model.SubscriptionMarketApple, []string{transactionId}, server.NowUtc())
		if err != nil || ended {
			t.Fatal("the end did not keep the marked window", ended, err)
		}

		// the same commit again: the marker in force changed the digest
		exit, _, stderr = paymentsGoodwillTestRun(t, append(append([]string{}, args...), "--commit", "--expect="+match[1]))
		if exit != 1 || !strings.Contains(stderr, errPaymentsGoodwillDigestMismatch.Error()) || paymentsGoodwillTestMarkers(ctx, networkId, transactionId) != 1 {
			t.Fatal("a repeated commit", exit, stderr)
		}
	})
}

// Refused, writing nothing: a transaction with no open App Store window on the
// network, an until that has passed or lies past the bound, a reason that is
// not a short tag, and an id that names no live network.
func TestPaymentsGoodwillRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "payments-goodwill-refused-"+networkId.String()[24:], server.NewId())
		now := server.NowUtc().Truncate(time.Microsecond)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-60 * 24 * time.Hour),
			EndTime:            now.Add(-30 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(4.0),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      "synthetic-goodwill-ended",
		}); err != nil {
			t.Fatal(err)
		}
		future := now.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
		for _, c := range []struct {
			name    string
			args    []string
			refusal string
		}{
			{
				name:    "an ended window",
				args:    []string{"--network_id=" + networkId.String(), "--transaction_id=synthetic-goodwill-ended", "--until=" + future, "--reason=goodwill"},
				refusal: "the network holds no open App Store window of transaction synthetic-goodwill-ended",
			},
			{
				name:    "an unknown transaction",
				args:    []string{"--network_id=" + networkId.String(), "--transaction_id=synthetic-goodwill-unknown", "--until=" + future, "--reason=goodwill"},
				refusal: "the network holds no open App Store window of transaction synthetic-goodwill-unknown",
			},
			{
				name:    "an until that has passed",
				args:    []string{"--network_id=" + networkId.String(), "--transaction_id=synthetic-goodwill-ended", "--until=" + now.Add(-time.Hour).UTC().Format(time.RFC3339), "--reason=goodwill"},
				refusal: "is not in the future",
			},
			{
				name:    "an until past the bound",
				args:    []string{"--network_id=" + networkId.String(), "--transaction_id=synthetic-goodwill-ended", "--until=" + now.Add(20*366*24*time.Hour).UTC().Format(time.RFC3339), "--reason=goodwill"},
				refusal: "out",
			},
			{
				name:    "a reason with a space",
				args:    []string{"--network_id=" + networkId.String(), "--transaction_id=synthetic-goodwill-ended", "--until=" + future, "--reason=good will"},
				refusal: "--reason must be a short tag",
			},
			{
				name:    "no live network",
				args:    []string{"--network_id=" + server.NewId().String(), "--transaction_id=synthetic-goodwill-ended", "--until=" + future, "--reason=goodwill"},
				refusal: "refused: ",
			},
		} {
			exit, stdout, stderr := paymentsGoodwillTestRun(t, append([]string{"payments", "goodwill"}, c.args...))
			if exit != 1 || !strings.Contains(stdout, c.refusal) || strings.Contains(stdout, "digest ") || !strings.Contains(stderr, errPaymentsGoodwillRefused.Error()) {
				t.Fatalf("%s: exit %d, want the refusal %q\n%s\n%s", c.name, exit, c.refusal, stdout, stderr)
			}
		}
		if markers := paymentsGoodwillTestMarkers(ctx, networkId, "synthetic-goodwill-ended"); markers != 0 {
			t.Fatal("a refused run wrote", markers)
		}
	})
}
