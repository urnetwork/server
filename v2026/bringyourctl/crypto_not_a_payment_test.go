package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
)

// A signature alone is a dry run, and a commit names its digest.
func TestCryptoNotAPaymentArgs(t *testing.T) {
	opts, err := parseCryptoRefundArgs([]string{"crypto", "not-a-payment", "--usdc-tx=SyntheticSignature"})
	connect.AssertEqual(t, err, nil)
	notAPayment, _ := opts.Bool("not-a-payment")
	commit, _ := opts.Bool("--commit")
	connect.AssertEqual(t, notAPayment, true)
	connect.AssertEqual(t, commit, false)
	_, err = parseCryptoRefundArgs([]string{"crypto", "not-a-payment", "--usdc-tx=SyntheticSignature", "--commit", "--expect=digest"})
	connect.AssertEqual(t, err, nil)
	for _, args := range [][]string{
		{"crypto", "not-a-payment"},
		{"crypto", "not-a-payment", "--usdc-tx=SyntheticSignature", "--commit"},
	} {
		if _, err := parseCryptoRefundArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// The dry run shows the transfer and the one command that closes it; a commit
// ends with its audit line; a refusal writes to stderr and exits 1.
func TestCryptoNotAPaymentSaysWhatItCloses(t *testing.T) {
	sentAt := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	eventId := server.NewId()
	plan := &controller.CryptoNotAPaymentPlan{
		Time: sentAt.Add(time.Hour), Signature: "SyntheticSignature", Amount: "1234.500000", SenderAccount: "SyntheticSender",
		MatchNote: "memo-less: no intent was quoted 1234.500000 USDC", TransactionTime: &sentAt, RecordTime: sentAt, Digest: "syntheticdigest", EventId: &eventId,
	}
	run := func(commit bool, plan *controller.CryptoNotAPaymentPlan, err error) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runCryptoNotAPayment(&stdout, &stderr, commit, func() (*controller.CryptoNotAPaymentPlan, error) { return plan, err })
		return code, stdout.String(), stderr.String()
	}
	code, stdout, _ := run(false, plan, nil)
	connect.AssertEqual(t, code, 0)
	for _, want := range []string{"1234.500000 USDC", "SyntheticSender", "2020-01-02T03:04:05Z", "no intent was quoted",
		"bringyourctl crypto not-a-payment --usdc-tx=SyntheticSignature --commit --expect=syntheticdigest\n"} {
		connect.AssertEqual(t, strings.Contains(stdout, want), true)
	}
	code, stdout, _ = run(true, plan, nil)
	connect.AssertEqual(t, code, 0)
	connect.AssertEqual(t, strings.Contains(stdout, "audit crypto_not_a_payment event_id="+eventId.String()), true)
	code, stdout, stderr := run(false, &controller.CryptoNotAPaymentPlan{Signature: "SyntheticSignature", Refusal: errors.New("synthetic refusal")}, nil)
	connect.AssertEqual(t, code, 1)
	connect.AssertEqual(t, strings.Contains(stderr, "nothing was written: synthetic refusal"), true)
	connect.AssertEqual(t, strings.Contains(stdout, "--commit"), false)
}
