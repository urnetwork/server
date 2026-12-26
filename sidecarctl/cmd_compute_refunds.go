// `sidecarctl compute refunds <env>` lists the refunds to a card that did not get there (DESIGN-COMPUTE §9.12), reading
// alone:
//
//   - owed: the ledger returned a credit, and Stripe has refused the refund for longer than --older-than (a day). The
//     queued run asks again each hour, for as long as it is refused, or until `bringyourctl task rm` takes its task away.
//   - sent back: Stripe took the refund, and the card's company returned it, up to 30 days later. The money is on our
//     Stripe balance, and nothing asks again.
//
// In both the person has neither the credit nor the money, so somebody has to settle it: another way of paying it back,
// agreed with the person, or the credit again by `sidecarctl compute adjust --credit`. The lines name the network, the lot
// and the payment in Stripe, and are for the operator's terminal alone.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

const computeRefundsWords = "compute refunds"

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   computeRefundsWords,
		usage:   "<env> [--older-than=<duration>]",
		summary: "List the refunds to a card that did not get there in the env WARP_ENV names: those Stripe has refused for a day, and those the card's company sent back. It changes nothing.",
		run: func(args []string, out io.Writer) error {
			return sidecarctlServerCall(func() error {
				return runComputeRefunds(args, defaultComputeRefundsSettings(), out)
			})
		},
	})
}

// What the command runs with. A test replaces the reads and the clock.
type computeRefundsSettings struct {
	timeout time.Duration
	// How long a refund is owed before it is listed. The first tries are minutes apart and need nobody.
	olderThan time.Duration
	// How far back Stripe's refunds are read. A card's company sends one back within 30 days.
	sentBackWindow time.Duration
	now            func() time.Time
	// Opens env's Env, refusing one this process does not run as.
	openEnv  func(ctx context.Context, env string) (operator.Env, error)
	owed     func(ctx context.Context) ([]*sidecarhost.PendingRequest, error)
	lot      func(env operator.Env, ctx context.Context, lotId operator.Id) (*model.ComputeLot, error)
	sentBack func(ctx context.Context, since time.Time) ([]*controller.ComputeStripeFailedRefund, error)
}

// The defaults, against the env as server reaches it. A caller changes its own copy.
func defaultComputeRefundsSettings() *computeRefundsSettings {
	return &computeRefundsSettings{
		timeout:        2 * time.Minute,
		olderThan:      24 * time.Hour,
		sentBackWindow: 45 * 24 * time.Hour,
		now:            time.Now,
		openEnv: func(ctx context.Context, env string) (operator.Env, error) {
			server.RequirePgReadOnly()
			return openServerComputeLedgerEnv(ctx, env)
		},
		owed: func(ctx context.Context) ([]*sidecarhost.PendingRequest, error) {
			return sidecarhost.NewTasks(nil).Pending(ctx, work.ComputeJobTaskName(work.ComputeJobRefundSend))
		},
		lot: computeRefundsLot,
		sentBack: func(ctx context.Context, since time.Time) ([]*controller.ComputeStripeFailedRefund, error) {
			return controller.NewComputeServerStripe(nil, nil).FailedRefunds(ctx, since)
		},
	}
}

// lotId's lot, nil for none.
func computeRefundsLot(env operator.Env, ctx context.Context, lotId operator.Id) (*model.ComputeLot, error) {
	db, err := env.Db()
	if err != nil {
		return nil, err
	}
	var lot *model.ComputeLot
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		lot, err = model.ComputeLotGetInTx(env, ctx, tx, lotId)
		return err
	}, operator.DbIsolationReadCommitted)
	return lot, err
}

// Parses args, reads the queue and Stripe, and prints both lists.
func runComputeRefunds(args []string, settings *computeRefundsSettings, out io.Writer) error {
	flags := flag.NewFlagSet(computeRefundsWords, flag.ContinueOnError)
	olderThan := flags.Duration("older-than", settings.olderThan, "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	envName, _, err := computeProviderPositionals(positionals, 1)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	env, err := settings.openEnv(ctx, envName)
	if err != nil {
		return err
	}
	now := settings.now().UTC()
	pending, err := settings.owed(ctx)
	if err != nil {
		return fmt.Errorf("the refunds in the queue: %w", err)
	}

	var text strings.Builder
	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	owedCount := 0
	fmt.Fprintln(table, "OWED SINCE (UTC)\tTRIES\tUSD\tNETWORK\tCREDIT\tPAYMENT IN STRIPE\tTASK")
	for _, one := range pending {
		if now.Sub(one.QueueTime) < *olderThan {
			continue
		}
		owedCount += 1
		lotId, err := sidecar.ParseId(string(one.Request.Args))
		if err != nil {
			return fmt.Errorf("a refund in the queue names no credit: %w", err)
		}
		lot, err := settings.lot(env, ctx, lotId)
		if err != nil {
			return fmt.Errorf("the credit %s: %w", lotId, err)
		}
		amount, network, payment := "-", "-", "-"
		if lot != nil {
			network, payment = lot.NetworkId.String(), lot.MarketRef
			if lot.RefundedNanoUsd != nil {
				amount = sidecar.ComputeMoneyText(*lot.RefundedNanoUsd)
			}
		}
		fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", one.QueueTime.Format(time.RFC3339), one.ErrorCount, amount, network, lotId, payment, one.TaskId)
	}
	if owedCount == 0 {
		fmt.Fprintf(out, "%s: no refund has been owed for longer than %s\n", envName, *olderThan)
	} else {
		table.Flush()
		fmt.Fprintf(out, "%s: owed for longer than %s, refused by Stripe: %d\n%s", envName, *olderThan, owedCount, text.String())
	}

	// the queue's list stands also where Stripe does not answer
	since := now.Add(-settings.sentBackWindow)
	sentBack, err := settings.sentBack(ctx, since)
	if err != nil {
		return fmt.Errorf("the refunds that a card's company sent back were not read: %w", err)
	}
	if len(sentBack) == 0 {
		fmt.Fprintf(out, "%s: no refund since %s was sent back\n", envName, since.Format(time.DateOnly))
		return nil
	}
	text.Reset()
	table = tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "REFUNDED (UTC)\tWHY\tUSD\tCREDIT\tPAYMENT IN STRIPE")
	for _, refund := range sentBack {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", refund.CreateTime.Format(time.RFC3339), computeRefundsText(refund.FailureReason),
			sidecar.ComputeMoneyText(refund.AmountCents*(model.ComputeCreditNanoUsd/100)), computeRefundsText(refund.LotId), computeRefundsText(refund.PaymentIntentId))
	}
	table.Flush()
	fmt.Fprintf(out, "%s: sent back since %s, the money on our Stripe balance: %d\n%s", envName, since.Format(time.DateOnly), len(sentBack), text.String())
	return nil
}

// text, or a dash for none.
func computeRefundsText(text string) string {
	if text == "" {
		return "-"
	}
	return text
}
