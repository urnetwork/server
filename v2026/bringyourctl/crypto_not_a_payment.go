// `bringyourctl crypto not-a-payment`
// (controller/crypto_pay_operator_not_a_payment.go): closes the record of an
// unfulfilled USDC transfer that is not a customer's payment. It leaves the
// uncredited gauge and the payment alerts, and nothing credits it after.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the transfer and the
// digest a commit must name. --commit --expect=<digest> reads and decides again
// under the record's row lock and writes only that.
package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

// Runs crypto not-a-payment from its options and returns the exit code.
func cryptoNotAPaymentCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	signature, _ := opts.String("--usdc-tx")
	signature = strings.TrimSpace(signature)
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	clientSession := session.NewLocalClientSession(context.Background(), "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	return runCryptoNotAPayment(stdout, stderr, commit, func() (*controller.CryptoNotAPaymentPlan, error) {
		if commit {
			return controller.CryptoOperatorCommitNotAPayment(clientSession, signature, expect)
		}
		return controller.CryptoOperatorPlanNotAPayment(clientSession.Ctx, signature)
	})
}

// Prints the record and returns the exit code: 0 for a dry run that can close
// it and for a commit that did, 1 for a refusal or a failure, which write
// nothing. A dry run that can close it ends with the command that closes
// exactly what it printed.
func runCryptoNotAPayment(stdout io.Writer, stderr io.Writer, commit bool, run func() (*controller.CryptoNotAPaymentPlan, error)) int {
	plan, err := run()
	if plan != nil {
		formatTime := func(t time.Time) string {
			return t.UTC().Format(time.RFC3339)
		}
		mode := "dry run (read only)"
		if commit {
			mode = "commit"
		}
		fmt.Fprintf(stdout, "crypto not-a-payment: %s at %s\n", mode, formatTime(plan.Time))
		fmt.Fprintf(stdout, "usdc payment %s\n", plan.Signature)
		if plan.Amount != "" {
			fmt.Fprintf(stdout, "amount: %s USDC\nsender: %s\n", plan.Amount, plan.SenderAccount)
			if plan.TransactionTime != nil {
				fmt.Fprintf(stdout, "sent: %s\n", formatTime(*plan.TransactionTime))
			}
			fmt.Fprintf(stdout, "recorded: %s\nwhy it matched no intent: %s\n", formatTime(plan.RecordTime), plan.MatchNote)
		}
		if err == nil {
			err = plan.Refusal
		}
	}
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "crypto not-a-payment: refused, nothing was written: %s\n", err)
		return 1
	case plan == nil:
		fmt.Fprintf(stderr, "crypto not-a-payment: no record was read; nothing was written\n")
		return 1
	case !commit:
		fmt.Fprintf(stdout, "to close exactly this as not a payment: bringyourctl crypto not-a-payment --usdc-tx=%s --commit --expect=%s\n", plan.Signature, plan.Digest)
		return 0
	}
	// the audit line, also in the process log
	line := fmt.Sprintf("audit crypto_not_a_payment event_id=%s signature=%s amount=%s digest=%s", plan.EventId, plan.Signature, plan.Amount, plan.Digest)
	fmt.Fprintf(stdout, "%s\n", line)
	glog.Infof("[cryptopay]%s\n", line)
	return 0
}
