package main

// `bringyourctl crypto refund` and `bringyourctl crypto return`
// (controller/crypto_pay_operator_refund.go, crypto_pay_operator_return.go;
// owner decision 3, 2026-12-10: "Add them").

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/mr-tron/base58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func parseCryptoRefundArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

// Pure: crypto refund names an invoice or an old endpoint's Solana Pay
// reference, crypto return a held receipt or an unfulfilled USDC payment; both
// are dry runs unless --commit, which needs the dry run's digest. There was
// no refund by reference and no return.
func TestCryptoRefundAndReturnCommandLines(t *testing.T) {
	intentId := server.NewId().String()
	reference := "SyntheticReference1111111111111111111111111"
	address := "SyntheticPayout1111111111111111111111111111"
	for _, args := range [][]string{
		{"crypto", "refund", "--intent=" + intentId, "--address=" + address},
		{"crypto", "refund", "--reference=" + reference, "--address=" + address},
		{"crypto", "refund", "--reference=" + reference, "--address=" + address, "--return-tx=SyntheticReturnTx"},
		{"crypto", "refund", "--intent=" + intentId, "--address=" + address, "--commit", "--expect=digest"},
	} {
		opts, err := parseCryptoRefundArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		refund, _ := opts.Bool("refund")
		intentValue, _ := opts.String("--intent")
		referenceValue, _ := opts.String("--reference")
		addressValue, _ := opts.String("--address")
		commit, _ := opts.Bool("--commit")
		expect, _ := opts.String("--expect")
		if !refund || addressValue != address || (intentValue == intentId) == (referenceValue == reference) ||
			commit != slices.Contains(args, "--commit") || (expect == "digest") != commit {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"crypto", "return", "--asset=xmr", "--receipt=SyntheticTx/0.1", "--address=" + address, "--return-tx=SyntheticReturnTx"},
		{"crypto", "return", "--asset=xmr", "--receipt=SyntheticTx/0.1", "--address=" + address, "--return-tx=SyntheticReturnTx", "--sanctions-cleared"},
		{"crypto", "return", "--usdc-tx=SyntheticSignature", "--address=" + address, "--return-tx=SyntheticReturnTx", "--commit", "--expect=digest"},
	} {
		opts, err := parseCryptoRefundArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		return_, _ := opts.Bool("return")
		returnTx, _ := opts.String("--return-tx")
		receipt, _ := opts.String("--receipt")
		usdcTx, _ := opts.String("--usdc-tx")
		if !return_ || returnTx != "SyntheticReturnTx" || (receipt == "") == (usdcTx == "") {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"crypto", "refund", "--address=" + address},
		{"crypto", "refund", "--intent=" + intentId, "--reference=" + reference, "--address=" + address},
		{"crypto", "refund", "--intent=" + intentId},
		{"crypto", "refund", "--intent=" + intentId, "--address=" + address, "--commit"},
		{"crypto", "return", "--usdc-tx=SyntheticSignature", "--address=" + address},
		{"crypto", "return", "--receipt=SyntheticTx/0.1", "--address=" + address, "--return-tx=SyntheticReturnTx"},
		{"crypto", "return", "--usdc-tx=SyntheticSignature", "--return-tx=SyntheticReturnTx"},
	} {
		if _, err := parseCryptoRefundArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// Pure: each dry run's process is read only before it opens a database
// session, and main runs both commands.
func TestCryptoRefundAndReturnDryRunProcessesAreReadOnly(t *testing.T) {
	for _, command := range []struct {
		file string
		run  string
		main string
	}{
		{"crypto_refund.go", "return runCryptoRefund(", "os.Exit(cryptoRefundCommand(opts, os.Stdout, os.Stderr))"},
		{"crypto_return.go", "return runCryptoReturn(", "os.Exit(cryptoReturnCommand(opts, os.Stdout, os.Stderr))"},
		{"crypto_not_a_payment.go", "return runCryptoNotAPayment(", "os.Exit(cryptoNotAPaymentCommand(opts, os.Stdout, os.Stderr))"},
	} {
		source, err := os.ReadFile(command.file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		readOnly := strings.Index(text, "if !commit {\n\t\tserver.RequirePgReadOnly()\n\t}")
		session := strings.Index(text, "session.NewLocalClientSession(")
		run := strings.Index(text, command.run)
		if readOnly < 0 || session < readOnly || run < readOnly {
			t.Fatal(command.file, "the dry run opens a database session before its process is read only")
		}
		main, err := os.ReadFile("main.go")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(main), command.main) {
			t.Fatal("main does not run", command.file)
		}
	}
}

func testCryptoRefundPlan(state string) *controller.CryptoRefundPlan {
	intentId := server.NewId()
	networkId := server.NewId()
	creditedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	paidEnd := creditedAt.Add(365 * 24 * time.Hour)
	plan := &controller.CryptoRefundPlan{
		Time:           time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
		Target:         controller.CryptoRefundTarget{IntentId: &intentId},
		State:          state,
		Asset:          model.CryptoAssetXmr,
		Item:           model.SolanaPlanYearly,
		Delivery:       model.CryptoDeliveryAccount,
		Market:         model.SubscriptionMarketMonero,
		Kind:           "plan",
		NetworkId:      &networkId,
		CreditedAt:     &creditedAt,
		ReceivedAtomic: 72_000_000_000,
		Received:       "0.072",
		PayoutAddress:  "5" + strings.Repeat("0", 94),
		Renewals: []*model.CryptoRefundRenewal{{
			Market:        model.SubscriptionMarketMonero,
			TransactionId: intentId.String(),
			NetworkId:     networkId,
			StartTime:     creditedAt,
			EndTime:       paidEnd.Add(30 * 24 * time.Hour),
			PaidEndTime:   &paidEnd,
			NetRevenue:    model.UsdToNanoCents(40),
		}},
		GoodwillKept: map[string]bool{},
	}
	if state != controller.CryptoRefundStateRefused {
		plan.Digest = strings.Repeat("cd", 32)
	}
	return plan
}

// Pure: the report prints before any error. A dry run that can refund ends
// with the exact commit command; a commit ends with the audit line; a refusal
// or a failure exits 1 without either; an argument that does not parse exits 2
// and runs nothing.
func TestRunCryptoRefundOutput(t *testing.T) {
	run := func(commit bool, plan *controller.CryptoRefundPlan, err error, intentValue string, referenceValue string, address string, returnTx string) (int, string, string, bool) {
		var stdout, stderr bytes.Buffer
		ran := false
		exit := runCryptoRefund(&stdout, &stderr, intentValue, referenceValue, "", address, returnTx, commit, func(target controller.CryptoRefundTarget) (*controller.CryptoRefundPlan, error) {
			ran = true
			return plan, err
		})
		return exit, stdout.String(), stderr.String(), ran
	}
	plan := testCryptoRefundPlan(controller.CryptoRefundStateRefund)
	intentValue := plan.Target.IntentId.String()

	// arguments that do not parse
	if exit, _, stderr, ran := run(false, plan, nil, "not-an-id", "", plan.PayoutAddress, ""); exit != 2 || ran || !strings.Contains(stderr, "--intent") {
		t.Fatal("a bad intent id", exit, ran, stderr)
	}
	if exit, _, stderr, ran := run(false, plan, nil, intentValue, "SyntheticReference", plan.PayoutAddress, ""); exit != 2 || ran || !strings.Contains(stderr, "one of --refund-code, --intent and --reference") {
		t.Fatal("two targets", exit, ran, stderr)
	}
	if exit, _, stderr, ran := run(false, plan, nil, intentValue, "", " ", ""); exit != 2 || ran || !strings.Contains(stderr, "--address is empty") {
		t.Fatal("no address", exit, ran, stderr)
	}

	// a dry run that can refund: what runs ends now
	exit, stdout, stderr, _ := run(false, plan, nil, intentValue, "", plan.PayoutAddress, "")
	commitLine := "to refund exactly this: bringyourctl crypto refund --intent=" + intentValue + " --address=" + plan.PayoutAddress +
		" --commit --expect=" + plan.Digest + "\n"
	for _, line := range []string{
		"crypto refund: dry run (read only) at 2026-12-10T08:00:00Z\n",
		"invoice " + intentValue + ": xmr yearly, delivery account\n",
		"  linked to network " + plan.NetworkId.String() + "\n",
		"received 0.072 XMR\n",
		"refund to " + plan.PayoutAddress + "\n",
		"  no outgoing transaction given: send the coins by hand from the cold wallet\n",
		"revenue $40.00: runs: ends now, with its Pro balance and the running Pro cycle grant\n",
		"state refund\n",
		"digest " + plan.Digest + "\n",
	} {
		if !strings.Contains(stdout, line) {
			t.Fatalf("the dry run does not print %q:\n%s", line, stdout)
		}
	}
	if exit != 0 || stderr != "" || !strings.HasSuffix(stdout, commitLine) {
		t.Fatal("dry run", exit, stdout, stderr)
	}

	// past the unlink, over already, with the outgoing transaction
	over := testCryptoRefundPlan(controller.CryptoRefundStateRefund)
	over.NetworkId = nil
	over.PastUnlink = true
	over.ReturnTx = "SyntheticReturnTx"
	over.Renewals[0].EndTime = over.Time.Add(-time.Hour)
	_, stdout, _, _ = run(false, over, nil, over.Target.IntentId.String(), "", over.PayoutAddress, over.ReturnTx)
	if !strings.Contains(stdout, "  unlinked: what it bought is found by its unlink pointer\n") ||
		!strings.Contains(stdout, "  sent in SyntheticReturnTx\n") ||
		!strings.Contains(stdout, ": over: marked refunded only\n") ||
		!strings.HasSuffix(stdout, " --return-tx=SyntheticReturnTx --commit --expect="+over.Digest+"\n") {
		t.Fatal("past the unlink", stdout)
	}

	// a Solana Pay payment of the old endpoints
	solana := testCryptoRefundPlan(controller.CryptoRefundStateRefund)
	solana.Target = controller.CryptoRefundTarget{SolanaReference: "SyntheticReference"}
	solana.Asset = model.CryptoAssetUsdcSolana
	solana.Signature = "SyntheticSignature"
	_, stdout, _, _ = run(false, solana, nil, "", "SyntheticReference", solana.PayoutAddress, "")
	if !strings.Contains(stdout, "solana payment SyntheticReference: usdc_solana, plan \"yearly\"\n  paid by SyntheticSignature\n") ||
		!strings.Contains(stdout, "bringyourctl crypto refund --reference=SyntheticReference --address=") {
		t.Fatal("solana", stdout)
	}

	// a refusal
	refused := testCryptoRefundPlan(controller.CryptoRefundStateRefused)
	refused.Refusals = []string{"the invoice was refunded already"}
	exit, stdout, stderr, _ = run(false, refused, nil, refused.Target.IntentId.String(), "", refused.PayoutAddress, "")
	if exit != 1 || !strings.Contains(stdout, "state refused\n  refused: the invoice was refunded already\n") ||
		strings.Contains(stdout, "to refund exactly") || strings.Contains(stdout, "digest ") ||
		!strings.Contains(stderr, controller.ErrCryptoRefundRefused.Error()) {
		t.Fatal("refusal", exit, stdout, stderr)
	}

	// a commit that refunded: the audit line
	refunded := testCryptoRefundPlan(controller.CryptoRefundStateRefunded)
	eventId := server.NewId()
	refunded.EventId = &eventId
	refunded.EndedNetworkIds = []server.Id{*refunded.NetworkId}
	exit, stdout, stderr, _ = run(true, refunded, nil, refunded.Target.IntentId.String(), "", refunded.PayoutAddress, "")
	auditLine := "audit crypto_refund event_id=" + eventId.String() + " target=\"invoice " + refunded.Target.IntentId.String() +
		"\" asset=xmr kind=plan past_unlink=false received_atomic=72000000000 renewals=1 balances=0 codes=0 ended_networks=1 return_tx=none digest=" +
		refunded.Digest + "\n"
	if exit != 0 || stderr != "" || !strings.HasSuffix(stdout, auditLine) || !strings.Contains(stdout, "crypto refund: commit at") ||
		!strings.Contains(stdout, "now send the refund by hand from the cold wallet") || strings.Contains(stdout, "to refund exactly") {
		t.Fatal("commit", exit, stdout, stderr)
	}

	// a commit with another digest: the plan as it is now, and the error
	exit, stdout, stderr, _ = run(true, plan, controller.ErrCryptoRefundDigestMismatch, intentValue, "", plan.PayoutAddress, "")
	if exit != 1 || !strings.Contains(stdout, "digest "+plan.Digest) || strings.Contains(stdout, "audit ") ||
		!strings.Contains(stderr, controller.ErrCryptoRefundDigestMismatch.Error()) {
		t.Fatal("mismatch", exit, stdout, stderr)
	}
	// a failure without a plan
	exit, _, stderr, _ = run(true, nil, errors.New("synthetic failure"), intentValue, "", plan.PayoutAddress, "")
	if exit != 1 || !strings.Contains(stderr, "synthetic failure") {
		t.Fatal("failure", exit, stderr)
	}

	// by the buyer's refund code: the command names the code to commit with,
	// and the plan and the audit name the invoice it found, never the code
	refundCode := model.FormatCryptoRefundCode(bytes.Repeat([]byte{7}, 20))
	byCode := testCryptoRefundPlan(controller.CryptoRefundStateRefund)
	byCode.Target.RefundCode = refundCode
	byCode.NetworkId = nil
	byCode.PastUnlink = true
	var codeOut, codeErr bytes.Buffer
	var ranWith controller.CryptoRefundTarget
	exit = runCryptoRefund(&codeOut, &codeErr, "", "", refundCode, byCode.PayoutAddress, "", false, func(target controller.CryptoRefundTarget) (*controller.CryptoRefundPlan, error) {
		ranWith = target
		return byCode, nil
	})
	if exit != 0 || ranWith.RefundCode != refundCode || ranWith.IntentId != nil ||
		!strings.Contains(codeOut.String(), "  unlinked once final: what it bought is found by its refund code\n") ||
		!strings.HasSuffix(codeOut.String(), "bringyourctl crypto refund --refund-code="+refundCode+" --address="+byCode.PayoutAddress+" --commit --expect="+byCode.Digest+"\n") {
		t.Fatal("by refund code", exit, codeOut.String(), codeErr.String())
	}
	if strings.Contains(cryptoRefundAuditLine(byCode), refundCode) || !strings.Contains(cryptoRefundAuditLine(byCode), "target=\"invoice "+byCode.Target.IntentId.String()+" by its refund code\"") {
		t.Fatal("audit by refund code", cryptoRefundAuditLine(byCode))
	}
	// a code that is not one runs nothing, and is not echoed
	codeOut.Reset()
	codeErr.Reset()
	exit = runCryptoRefund(&codeOut, &codeErr, "", "", "REFUND-NOT-A-CODE", byCode.PayoutAddress, "", false, func(target controller.CryptoRefundTarget) (*controller.CryptoRefundPlan, error) {
		t.Fatal("ran with a bad code")
		return nil, nil
	})
	if exit != 2 || !strings.Contains(codeErr.String(), "--refund-code is not a refund code") || strings.Contains(codeErr.String(), "NOT-A-CODE") {
		t.Fatal("bad code", exit, codeErr.String())
	}
}

// Pure: the return's report, its commit line and audit line, and the
// arguments it refuses before running.
func TestRunCryptoReturnOutput(t *testing.T) {
	key := model.CryptoPaymentReceiptKey{Asset: model.CryptoAssetXmr, TxId: "SyntheticTx", OutputKey: "0.7"}
	plan := &controller.CryptoReturnPlan{
		Time:         time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
		Target:       controller.CryptoReturnTarget{Receipt: &key},
		State:        controller.CryptoReturnStateReturn,
		Asset:        model.CryptoAssetXmr,
		Market:       model.SubscriptionMarketMonero,
		AmountAtomic: 36_000_000_000,
		Amount:       "0.036",
		ReceiptState: model.CryptoReceiptStateReview,
		ReviewReason: model.CryptoReviewReasonUnderpaid,
		FirstSeenAt:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		Address:      "5" + strings.Repeat("0", 94),
		ReturnTx:     "SyntheticReturnTx",
		Digest:       strings.Repeat("ef", 32),
	}
	run := func(commit bool, plan *controller.CryptoReturnPlan, err error, asset string, receipt string, usdcTx string, returnTx string) (int, string, string, *controller.CryptoReturnTarget) {
		var stdout, stderr bytes.Buffer
		var ran *controller.CryptoReturnTarget
		exit := runCryptoReturn(&stdout, &stderr, asset, receipt, usdcTx, plan.Address, returnTx, false, commit, func(target controller.CryptoReturnTarget) (*controller.CryptoReturnPlan, error) {
			ran = &target
			return plan, err
		})
		return exit, stdout.String(), stderr.String(), ran
	}

	if exit, _, stderr, ran := run(false, plan, nil, "xmr", "SyntheticTx", "", "SyntheticReturnTx"); exit != 2 || ran != nil || !strings.Contains(stderr, "<tx>/<output>") {
		t.Fatal("a receipt without its output", exit, stderr)
	}
	if exit, _, stderr, ran := run(false, plan, nil, "xmr", "SyntheticTx/0.7", "", " "); exit != 2 || ran != nil || !strings.Contains(stderr, "--return-tx is empty") {
		t.Fatal("no outgoing transaction", exit, stderr)
	}

	exit, stdout, stderr, ran := run(false, plan, nil, "xmr", "SyntheticTx/0.7", "", "SyntheticReturnTx")
	if ran == nil || *ran.Receipt != key {
		t.Fatal("the receipt's key", ran)
	}
	for _, line := range []string{
		"crypto return: dry run (read only) at 2026-12-10T08:00:00Z\n",
		"receipt xmr SyntheticTx/0.7: 0.036 xmr, review underpaid, first seen 2026-12-01T09:00:00Z\n",
		"  paid to an address no invoice was given\n",
		"returned to " + plan.Address + " in SyntheticReturnTx\n",
		"state return\n",
	} {
		if !strings.Contains(stdout, line) {
			t.Fatalf("the dry run does not print %q:\n%s", line, stdout)
		}
	}
	commitLine := "to record exactly this: bringyourctl crypto return --asset=xmr --receipt=SyntheticTx/0.7 --address=" + plan.Address +
		" --return-tx=SyntheticReturnTx --commit --expect=" + plan.Digest + "\n"
	if exit != 0 || stderr != "" || !strings.HasSuffix(stdout, commitLine) {
		t.Fatal("dry run", exit, stdout, stderr)
	}

	returned := *plan
	returned.State = controller.CryptoReturnStateReturned
	eventId := server.NewId()
	returned.EventId = &eventId
	exit, stdout, stderr, _ = run(true, &returned, nil, "xmr", "SyntheticTx/0.7", "", "SyntheticReturnTx")
	auditLine := "audit crypto_return event_id=" + eventId.String() + " target=\"receipt xmr SyntheticTx/0.7\" asset=xmr amount_atomic=36000000000 return_tx=SyntheticReturnTx sanctions_cleared=false digest=" +
		plan.Digest + "\n"
	if exit != 0 || stderr != "" || !strings.HasSuffix(stdout, auditLine) || !strings.Contains(stdout, "it no longer counts as uncredited or alerts\n") {
		t.Fatal("commit", exit, stdout, stderr)
	}

	refused := *plan
	refused.State = controller.CryptoReturnStateRefused
	refused.Digest = ""
	refused.Refusals = []string{"the payment was returned already"}
	exit, stdout, stderr, _ = run(false, &refused, nil, "xmr", "SyntheticTx/0.7", "", "SyntheticReturnTx")
	if exit != 1 || strings.Contains(stdout, "to record exactly") || !strings.Contains(stderr, controller.ErrCryptoReturnRefused.Error()) {
		t.Fatal("refusal", exit, stdout, stderr)
	}
}

// Gives the test a config home with the OFAC address table of
// cryptosanctions/testdata and everything else as it was. A refund to an
// address that cannot be screened is refused, and a config home without a
// table (a portable fixture's, or the checked-in one) screens none.
func useSyntheticSanctionsTable(t testing.TB) {
	t.Helper()
	home, err := filepath.Abs(server.ConfigHomeRoot())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "all"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := func(from string, to string, except string) {
		entries, err := os.ReadDir(from)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() == except {
				continue
			}
			if err := os.Symlink(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	link(home, root, "all")
	link(filepath.Join(home, "all"), filepath.Join(root, "all"), "crypto")
	table, err := filepath.Abs(filepath.Join("..", "cryptosanctions", "testdata", "config", "all", "crypto"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(table, filepath.Join(root, "all", "crypto")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARP_CONFIG_HOME", root)
}

// The refund by reference end to end on the test database, for a plan bought
// through POST /solana/payment-intent: the dry run in a read-only process, the
// commit with the digest it printed, which ends the plan, and the same commit
// again, refused.
func TestCryptoRefundCommandBySolanaReference(t *testing.T) {
	useSyntheticSanctionsTable(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-refund-reference", server.NewId())

		// a year bought through the old endpoint and credited as its webhook
		// credits it: the intent consumed, the renewal keyed by the reference,
		// its Pro balance
		reference := "SyntheticRefundReference" + server.NewId().String()
		signature := "SyntheticRefundSignature" + server.NewId().String()
		now := server.NowUtc()
		if err := model.CreateSolanaPaymentIntentForNetwork(ctx, reference, networkId, 40, model.SolanaPlanYearly, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		completed, err := model.MarkPaymentIntentCompleted(reference, signature, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || !completed {
			t.Fatal("complete", completed, err)
		}
		paidEnd := now.Add(365 * 24 * time.Hour)
		end := paidEnd.Add(30 * 24 * time.Hour)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now,
			EndTime:            end,
			NetRevenue:         model.UsdToNanoCents(40),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      reference,
			PaidEndTime:        &paidEnd,
		}); err != nil {
			t.Fatal(err)
		}
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:         networkId,
			StartTime:         now,
			EndTime:           end,
			SubsidyNetRevenue: model.UsdToNanoCents(40),
			Pro:               true,
		})
		if !model.IsProNetwork(ctx, networkId) {
			t.Fatal("the fixture is not Pro")
		}

		// a synthetic 32-byte key, so the sanctions screen can read it
		address := base58.Encode(bytes.Repeat([]byte{0x5a}, 32))
		args := []string{"crypto", "refund", "--reference=" + reference, "--address=" + address}
		opts, err := parseCryptoRefundArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Testing_ReleasePgReadOnly)
		var stdout, stderr bytes.Buffer
		exit := cryptoRefundCommand(opts, &stdout, &stderr)
		writeRefused := func() (refused bool) {
			defer func() {
				refused = recover() != nil
			}()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE solana_payment_intent SET expected_amount_usd = 41 WHERE payment_reference = $1`, reference))
			}, server.OptNoRetry())
			return false
		}()
		server.Testing_ReleasePgReadOnly()
		if exit != 0 || stderr.Len() != 0 || !writeRefused {
			t.Fatal("dry run", exit, stdout.String(), stderr.String(), writeRefused)
		}
		t.Logf("dry run:\n%s", stdout.String())
		match := regexp.MustCompile(`(?m)^to refund exactly this: bringyourctl crypto refund --reference=\S+ --address=\S+ --commit --expect=([0-9a-f]{64})$`).FindStringSubmatch(stdout.String())
		if match == nil {
			t.Fatal("the dry run printed no commit line", stdout.String())
		}
		if !model.IsProNetwork(ctx, networkId) {
			t.Fatal("the dry run ended the plan")
		}

		commitOpts, err := parseCryptoRefundArgs(append(args, "--commit", "--expect="+match[1]))
		if err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if exit := cryptoRefundCommand(commitOpts, &stdout, &stderr); exit != 0 || stderr.Len() != 0 {
			t.Fatal("commit", exit, stdout.String(), stderr.String())
		}
		t.Logf("commit:\n%s", stdout.String())
		if !strings.Contains(stdout.String(), "state refunded\n") || !strings.Contains(stdout.String(), "audit crypto_refund event_id=") {
			t.Fatal("commit output", stdout.String())
		}
		if model.IsProNetwork(ctx, networkId) {
			t.Fatal("the commit did not end the plan")
		}

		// the same commit again is refused and writes nothing
		stdout.Reset()
		stderr.Reset()
		if exit := cryptoRefundCommand(commitOpts, &stdout, &stderr); exit != 1 ||
			!strings.Contains(stdout.String(), "refused: the payment was refunded already") {
			t.Fatal("rerun", exit, stdout.String(), stderr.String())
		}
	})
}
