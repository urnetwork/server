// `bringyourctl crypto return` (controller/crypto_pay_operator_return.go;
// owner decision 3, 2026-12-10: "Add them"): records that the owner sent back
// by hand a crypto payment that bought nothing: a held receipt of the crypto
// rail (--asset --receipt=<tx>/<output>), or an unfulfilled USDC payment
// (--usdc-tx). The payment leaves the uncredited gauge and the payment alerts,
// and nothing credits it after. It records the outgoing transaction
// (--return-tx) and the destination; it sends nothing, and a return starts
// only when the customer asks (owner, 2026-11-11).
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the payment, the
// return and the digest a commit must name. --commit --expect=<digest> reads
// and decides again under the payment's row lock and writes only that.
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
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Runs crypto return from its options and returns the exit code.
func cryptoReturnCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	asset, _ := opts.String("--asset")
	receiptValue, _ := opts.String("--receipt")
	usdcSignature, _ := opts.String("--usdc-tx")
	address, _ := opts.String("--address")
	returnTx, _ := opts.String("--return-tx")
	sanctionsCleared, _ := opts.Bool("--sanctions-cleared")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	clientSession := session.NewLocalClientSession(context.Background(), "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	return runCryptoReturn(
		stdout,
		stderr,
		asset,
		receiptValue,
		usdcSignature,
		address,
		returnTx,
		sanctionsCleared,
		commit,
		func(target controller.CryptoReturnTarget) (*controller.CryptoReturnPlan, error) {
			if commit {
				return controller.CryptoOperatorCommitReturn(clientSession, target, address, returnTx, sanctionsCleared, expect)
			}
			return controller.CryptoOperatorPlanReturn(clientSession.Ctx, target, address, returnTx, sanctionsCleared)
		},
	)
}

// The receipt's key from --asset and --receipt=<tx>/<output>: a transaction
// id has no "/", so the first one ends it.
func parseCryptoReturnReceipt(asset string, receiptValue string) (*model.CryptoPaymentReceiptKey, bool) {
	txId, outputKey, found := strings.Cut(strings.TrimSpace(receiptValue), "/")
	asset = strings.TrimSpace(asset)
	if !found || asset == "" || txId == "" || outputKey == "" {
		return nil, false
	}
	return &model.CryptoPaymentReceiptKey{Asset: asset, TxId: txId, OutputKey: outputKey}, true
}

// Prints the plan and returns the exit code: 0 for a dry run that can record
// the return and for a commit that recorded it; 1 for a refusal or a failure,
// which write nothing; 2 for an argument that does not parse. A dry run that
// can record ends with the command that records exactly what it printed; a
// commit ends with its audit line.
func runCryptoReturn(
	stdout io.Writer,
	stderr io.Writer,
	asset string,
	receiptValue string,
	usdcSignature string,
	address string,
	returnTx string,
	sanctionsCleared bool,
	commit bool,
	run func(target controller.CryptoReturnTarget) (*controller.CryptoReturnPlan, error),
) int {
	target := controller.CryptoReturnTarget{}
	usdcSignature = strings.TrimSpace(usdcSignature)
	switch {
	case strings.TrimSpace(receiptValue) != "" && usdcSignature == "":
		key, ok := parseCryptoReturnReceipt(asset, receiptValue)
		if !ok {
			fmt.Fprintf(stderr, "crypto return: --receipt %q is not <tx>/<output> with --asset\n", receiptValue)
			return 2
		}
		target.Receipt = key
	case strings.TrimSpace(receiptValue) == "" && usdcSignature != "":
		target.UsdcSignature = usdcSignature
	default:
		fmt.Fprintf(stderr, "crypto return: name one of --receipt and --usdc-tx\n")
		return 2
	}
	if strings.TrimSpace(address) == "" {
		fmt.Fprintf(stderr, "crypto return: --address is empty\n")
		return 2
	}
	if strings.TrimSpace(returnTx) == "" {
		fmt.Fprintf(stderr, "crypto return: --return-tx is empty: record the return once the coins are sent\n")
		return 2
	}

	plan, err := run(target)
	if plan != nil {
		fmt.Fprint(stdout, cryptoReturnText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "crypto return: no plan; nothing was written\n")
		return 1
	}
	switch plan.State {
	case controller.CryptoReturnStateReturn:
		if !commit {
			command := "bringyourctl crypto return"
			if key := plan.Target.Receipt; key != nil {
				command += fmt.Sprintf(" --asset=%s --receipt=%s/%s", key.Asset, key.TxId, key.OutputKey)
			} else {
				command += " --usdc-tx=" + plan.Target.UsdcSignature
			}
			command += " --address=" + plan.Address + " --return-tx=" + plan.ReturnTx
			if plan.SanctionsCleared {
				command += " --sanctions-cleared"
			}
			fmt.Fprintf(stdout, "to record exactly this: %s --commit --expect=%s\n", command, plan.Digest)
			return 0
		}
	case controller.CryptoReturnStateReturned:
		if commit {
			// the audit line, also in the process log
			line := cryptoReturnAuditLine(plan)
			fmt.Fprintf(stdout, "%s\n", line)
			glog.Infof("[cryptopay]%s\n", line)
			return 0
		}
	}
	fmt.Fprintf(stderr, "%s\n", controller.ErrCryptoReturnRefused)
	return 1
}

// One line naming the payment, the amount, the outgoing transaction and the
// digest.
func cryptoReturnAuditLine(plan *controller.CryptoReturnPlan) string {
	eventId := "none"
	if plan.EventId != nil {
		eventId = plan.EventId.String()
	}
	return fmt.Sprintf(
		"audit crypto_return event_id=%s target=%q asset=%s amount_atomic=%d return_tx=%s sanctions_cleared=%t digest=%s",
		eventId,
		plan.Target.String(),
		plan.Asset,
		plan.AmountAtomic,
		plan.ReturnTx,
		plan.SanctionsCleared,
		plan.Digest,
	)
}

// The plan as text. It prints no email and no status token: the plan carries
// neither.
func cryptoReturnText(plan *controller.CryptoReturnPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "crypto return: %s at %s\n", mode, formatTime(plan.Time))
	if key := plan.Target.Receipt; key != nil {
		fmt.Fprintf(b, "receipt %s %s/%s", key.Asset, key.TxId, key.OutputKey)
		if plan.ReceiptState != "" {
			fmt.Fprintf(b, ": %s %s, %s %s, first seen %s", plan.Amount, cryptoTicker(plan.Asset), plan.ReceiptState, plan.ReviewReason, formatTime(plan.FirstSeenAt))
		}
		fmt.Fprintf(b, "\n")
		switch {
		case plan.IntentId != nil && plan.NetworkId != nil:
			fmt.Fprintf(b, "  paid to invoice %s of network %s\n", *plan.IntentId, *plan.NetworkId)
		case plan.IntentId != nil:
			fmt.Fprintf(b, "  paid to invoice %s, linked to no network\n", *plan.IntentId)
		case plan.ReceiptState != "":
			fmt.Fprintf(b, "  paid to an address no invoice was given\n")
		}
	} else {
		fmt.Fprintf(b, "usdc payment %s", plan.Target.UsdcSignature)
		if plan.Reason != "" {
			fmt.Fprintf(b, ": %s %s, recorded %s %s", plan.Amount, cryptoTicker(plan.Asset), plan.Reason, formatTime(plan.RecordTime))
			if plan.TransactionTime != nil {
				fmt.Fprintf(b, ", sent %s", formatTime(*plan.TransactionTime))
			}
		}
		fmt.Fprintf(b, "\n")
		if plan.PaymentReference != nil {
			fmt.Fprintf(b, "  named reference %s\n", *plan.PaymentReference)
		}
		if plan.NetworkId != nil {
			fmt.Fprintf(b, "  recorded for network %s\n", *plan.NetworkId)
		}
	}
	fmt.Fprintf(b, "returned to %s in %s\n", plan.Address, plan.ReturnTx)
	if plan.SanctionsCleared {
		fmt.Fprintf(b, "  a sanctions hold the owner and counsel cleared\n")
	}
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	switch {
	case plan.State == controller.CryptoReturnStateReturned:
		fmt.Fprintf(b, "returned: %s; it no longer counts as uncredited or alerts\n", plan.Target)
	case commit:
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}
