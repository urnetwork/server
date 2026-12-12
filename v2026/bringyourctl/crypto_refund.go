// `bringyourctl crypto refund` (controller/crypto_pay_operator_refund.go;
// owner decision 3, 2026-12-10: "Add them"): records the owner's refund of a
// crypto purchase and ends what it bought that still runs: a payment by the
// refund code its buyer presents (--refund-code), which is the only way to
// what a payment unlinked with its refund code bought, or, for a payment with
// no refund code (its client did not show one, or it was made before them), a
// crypto invoice (--intent) or a payment of the old Solana Pay endpoints
// (--reference). It records the refund whether what the payment bought still
// runs or is over already. The coins are the owner's to send by hand; a
// refund starts only when the customer asks (owner, 2026-11-11).
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the payment, what it
// bought (what a commit ends, what is over and only marked), the destination
// and the digest a commit must name. --commit --expect=<digest> reads and
// decides again under the payment's row lock and writes only that.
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

// Runs crypto refund from its options and returns the exit code.
func cryptoRefundCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	intentIdValue, _ := opts.String("--intent")
	referenceValue, _ := opts.String("--reference")
	refundCodeValue, _ := opts.String("--refund-code")
	address, _ := opts.String("--address")
	returnTx, _ := opts.String("--return-tx")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	clientSession := session.NewLocalClientSession(context.Background(), "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	return runCryptoRefund(
		stdout,
		stderr,
		intentIdValue,
		referenceValue,
		refundCodeValue,
		address,
		returnTx,
		commit,
		func(target controller.CryptoRefundTarget) (*controller.CryptoRefundPlan, error) {
			if commit {
				return controller.CryptoOperatorCommitRefund(clientSession, target, address, returnTx, expect)
			}
			return controller.CryptoOperatorPlanRefund(clientSession.Ctx, target, address, returnTx)
		},
	)
}

// Prints the plan and returns the exit code: 0 for a dry run that can refund
// and for a commit that refunded; 1 for a refusal or a failure, which write
// nothing; 2 for an argument that does not parse. A dry run that can refund
// ends with the command that records exactly what it printed; a commit ends
// with its audit line.
func runCryptoRefund(
	stdout io.Writer,
	stderr io.Writer,
	intentIdValue string,
	referenceValue string,
	refundCodeValue string,
	address string,
	returnTx string,
	commit bool,
	run func(target controller.CryptoRefundTarget) (*controller.CryptoRefundPlan, error),
) int {
	target := controller.CryptoRefundTarget{}
	intentIdValue = strings.TrimSpace(intentIdValue)
	referenceValue = strings.TrimSpace(referenceValue)
	refundCodeValue = strings.TrimSpace(refundCodeValue)
	switch {
	case intentIdValue != "" && referenceValue == "" && refundCodeValue == "":
		intentId, err := server.ParseId(intentIdValue)
		if err != nil {
			fmt.Fprintf(stderr, "crypto refund: --intent %q: %s\n", intentIdValue, err)
			return 2
		}
		target.IntentId = &intentId
	case intentIdValue == "" && referenceValue != "" && refundCodeValue == "":
		target.SolanaReference = referenceValue
	case intentIdValue == "" && referenceValue == "" && refundCodeValue != "":
		if _, ok := model.ParseCryptoRefundCode(refundCodeValue); !ok {
			// the code is the buyer's secret: never echoed
			fmt.Fprintf(stderr, "crypto refund: --refund-code is not a refund code\n")
			return 2
		}
		target.RefundCode = refundCodeValue
	default:
		fmt.Fprintf(stderr, "crypto refund: name one of --refund-code, --intent and --reference\n")
		return 2
	}
	if strings.TrimSpace(address) == "" {
		fmt.Fprintf(stderr, "crypto refund: --address is empty\n")
		return 2
	}

	plan, err := run(target)
	if plan != nil {
		fmt.Fprint(stdout, cryptoRefundText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "crypto refund: no plan; nothing was written\n")
		return 1
	}
	switch plan.State {
	case controller.CryptoRefundStateRefund:
		if !commit {
			command := "bringyourctl crypto refund"
			switch {
			case plan.Target.RefundCode != "":
				command += " --refund-code=" + plan.Target.RefundCode
			case plan.Target.IntentId != nil:
				command += " --intent=" + plan.Target.IntentId.String()
			default:
				command += " --reference=" + plan.Target.SolanaReference
			}
			command += " --address=" + plan.PayoutAddress
			if plan.ReturnTx != "" {
				command += " --return-tx=" + plan.ReturnTx
			}
			fmt.Fprintf(stdout, "to refund exactly this: %s --commit --expect=%s\n", command, plan.Digest)
			return 0
		}
	case controller.CryptoRefundStateRefunded:
		if commit {
			// the audit line, also in the process log
			line := cryptoRefundAuditLine(plan)
			fmt.Fprintf(stdout, "%s\n", line)
			glog.Infof("[cryptopay]%s\n", line)
			return 0
		}
	}
	fmt.Fprintf(stderr, "%s\n", controller.ErrCryptoRefundRefused)
	return 1
}

// One line naming the payment, what the refund covered and ended, the
// outgoing transaction and the digest.
func cryptoRefundAuditLine(plan *controller.CryptoRefundPlan) string {
	eventId := "none"
	if plan.EventId != nil {
		eventId = plan.EventId.String()
	}
	returnTx := plan.ReturnTx
	if returnTx == "" {
		returnTx = "none"
	}
	return fmt.Sprintf(
		"audit crypto_refund event_id=%s target=%q asset=%s kind=%s past_unlink=%t received_atomic=%d renewals=%d balances=%d codes=%d ended_networks=%d return_tx=%s digest=%s",
		eventId,
		plan.Target.String(),
		plan.Asset,
		plan.Kind,
		plan.PastUnlink,
		plan.ReceivedAtomic,
		len(plan.Renewals),
		len(plan.Balances),
		len(plan.Codes),
		len(plan.EndedNetworkIds),
		returnTx,
		plan.Digest,
	)
}

// The plan as text. It prints no email and no status token: the plan carries
// neither.
func cryptoRefundText(plan *controller.CryptoRefundPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	usd := func(nanoCents model.NanoCents) string {
		return fmt.Sprintf("$%.2f", model.NanoCentsToUsd(nanoCents))
	}
	ticker := strings.ToUpper(cryptoTicker(plan.Asset))
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "crypto refund: %s at %s\n", mode, formatTime(plan.Time))

	if plan.Target.IntentId != nil {
		fmt.Fprintf(b, "invoice %s: %s %s, delivery %s\n", plan.Target.IntentId, plan.Asset, plan.Item, plan.Delivery)
		if plan.CreditedAt != nil {
			fmt.Fprintf(b, "  credited %s\n", formatTime(*plan.CreditedAt))
		}
	} else {
		fmt.Fprintf(b, "solana payment %s: %s, plan %q\n", plan.Target.SolanaReference, plan.Asset, plan.Item)
		if plan.Signature != "" {
			fmt.Fprintf(b, "  paid by %s\n", plan.Signature)
		}
	}
	switch {
	case plan.PastUnlink && plan.Target.RefundCode != "":
		fmt.Fprintf(b, "  unlinked once final: what it bought is found by its refund code\n")
	case plan.PastUnlink:
		fmt.Fprintf(b, "  unlinked: what it bought is found by its unlink pointer\n")
	case plan.NetworkId != nil:
		fmt.Fprintf(b, "  linked to network %s\n", *plan.NetworkId)
	case plan.Asset != "":
		fmt.Fprintf(b, "  linked to no network: it delivers a code\n")
	}
	if plan.Asset != "" {
		fmt.Fprintf(b, "received %s %s\n", plan.Received, ticker)
		fmt.Fprintf(b, "refund to %s\n", plan.PayoutAddress)
		if plan.ReturnTx != "" {
			fmt.Fprintf(b, "  sent in %s\n", plan.ReturnTx)
		} else {
			fmt.Fprintf(b, "  no outgoing transaction given: send the coins by hand from the cold wallet\n")
		}
	}

	for _, renewal := range plan.Renewals {
		paidEnd := "not recorded"
		if renewal.PaidEndTime != nil {
			paidEnd = formatTime(*renewal.PaidEndTime)
		}
		fate := "over: marked refunded only"
		switch {
		case plan.GoodwillKept[renewal.TransactionId] && plan.Running(renewal.EndTime):
			fate = "kept running by a goodwill marker: not ended, marked refunded"
		case plan.Running(renewal.EndTime):
			fate = "runs: ends now, with its Pro balance and the running Pro cycle grant"
		}
		fmt.Fprintf(
			b,
			"renewal %s %s on network %s: %s to %s, paid to %s, revenue %s: %s\n",
			renewal.Market,
			renewal.TransactionId,
			renewal.NetworkId,
			formatTime(renewal.StartTime),
			formatTime(renewal.EndTime),
			paidEnd,
			usd(renewal.NetRevenue),
			fate,
		)
	}
	for _, code := range plan.Codes {
		switch {
		case code.Cancelled:
			fmt.Fprintf(b, "code %s: void already\n", code.BalanceCodeId)
		case code.RedeemBalanceId == nil:
			fmt.Fprintf(b, "code %s: unredeemed: voided now\n", code.BalanceCodeId)
		default:
			fmt.Fprintf(b, "code %s: redeemed into balance %s\n", code.BalanceCodeId, *code.RedeemBalanceId)
		}
	}
	for _, balance := range plan.Balances {
		fate := "over: marked refunded only"
		if plan.Running(balance.EndTime) {
			fate = "runs: ends now"
		}
		fmt.Fprintf(
			b,
			"balance %s on network %s: %s, %s to %s, revenue %s: %s\n",
			balance.BalanceId,
			balance.NetworkId,
			model.ByteCountHumanReadable(balance.ByteCount),
			formatTime(balance.StartTime),
			formatTime(balance.EndTime),
			usd(balance.NetRevenue),
			fate,
		)
	}
	if plan.GiftOrderId != nil {
		fmt.Fprintf(b, "gift order %s\n", *plan.GiftOrderId)
	}
	if gift := plan.Gift; gift != nil {
		fmt.Fprintf(
			b,
			"  %d of its %d codes are voided; %d redeemed and %d void already are not refundable\n",
			gift.Refunded,
			gift.Quantity,
			gift.Redeemed,
			gift.AlreadyVoid,
		)
		fmt.Fprintf(
			b,
			"  send back %s %s, the voided codes' share of the %s %s received (%.2f USD at the invoice's credited value)\n",
			gift.Refund,
			ticker,
			plan.Received,
			ticker,
			gift.RefundUsd,
		)
	}
	if plan.NothingFound != "" {
		fmt.Fprintf(b, "nothing found: %s\n", plan.NothingFound)
	}

	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	switch {
	case plan.State == controller.CryptoRefundStateRefunded:
		fmt.Fprintf(b, "refunded: %s; ended the balances of %d network(s)\n", plan.Target, len(plan.EndedNetworkIds))
		if plan.ReturnTx == "" {
			fmt.Fprintf(b, "now send the refund by hand from the cold wallet to the address given (recorded with the refund event)\n")
		}
	case commit:
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}
