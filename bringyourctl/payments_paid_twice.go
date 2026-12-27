// `bringyourctl payments paid-twice` is support's list of the plans that a
// network paid for twice and that wait for a person to decide on the money
// (model/payment_paid_twice_model.go; owner decision 1601: support decides on
// money back). Each line names the network, the plan, the second subscription
// and its invoice, and the first subscription, all as Stripe's dashboard knows
// them. The second plan does not renew beside the first.
//
// With --decided=<subscription_id> --reason=<reason> it says what a person
// decided of one, a short tag such as refunded or kept, which takes it off the
// list. It gives no money back: that is done in Stripe's dashboard, before.
// Without --commit it shows the entry and writes nothing.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The command's tunables.
type paymentsPaidTwiceSettings struct {
	// The most entries read at once.
	ListMaxCount int
	// The longest --reason, in bytes.
	MaxReasonLength int
}

// A new instance on every call.
func defaultPaymentsPaidTwiceSettings() *paymentsPaidTwiceSettings {
	return &paymentsPaidTwiceSettings{
		ListMaxCount:    1000,
		MaxReasonLength: 64,
	}
}

// 0 for a list, a decision shown and one written; 1 where nothing waits under the subscription or the database fails,
// which writes nothing; 2 for a reason that is no short tag.
func paymentsPaidTwiceCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	settings := defaultPaymentsPaidTwiceSettings()
	decided, _ := opts.String("--decided")
	reason, _ := opts.String("--reason")
	commit, _ := opts.Bool("--commit")
	if !commit {
		server.RequirePgReadOnly()
	}
	decided, reason = strings.TrimSpace(decided), strings.TrimSpace(reason)
	ctx := context.Background()
	var waiting []*model.PaidTwice
	var readErr error
	server.HandleError(func() {
		waiting = model.ListPaidTwice(ctx, settings.ListMaxCount)
	}, func(err error) {
		readErr = err
	})
	if readErr != nil {
		fmt.Fprintf(stderr, "payments paid-twice: %s\n", readErr)
		return 1
	}
	if decided == "" {
		for _, paidTwice := range waiting {
			printPaidTwice(stdout, paidTwice)
		}
		fmt.Fprintf(stdout, "%d waiting\n", len(waiting))
		return 0
	}
	if reason == "" || settings.MaxReasonLength < len(reason) || strings.ContainsAny(reason, " \t\r\n") {
		fmt.Fprintf(stderr, "payments paid-twice: --reason is a short tag without spaces, at most %d characters\n", settings.MaxReasonLength)
		return 2
	}
	index := slices.IndexFunc(waiting, func(paidTwice *model.PaidTwice) bool { return paidTwice.SubscriptionId == decided })
	if index < 0 {
		fmt.Fprintf(stderr, "payments paid-twice: %s: %s\n", decided, model.ErrPaidTwiceNotWaiting)
		return 1
	}
	printPaidTwice(stdout, waiting[index])
	if !commit {
		fmt.Fprintf(stdout, "nothing was written; to take it off the list: bringyourctl payments paid-twice --decided=%s --reason=%s --commit\n", decided, reason)
		return 0
	}
	if err := model.DecidePaidTwice(ctx, decided, reason); errors.Is(err, model.ErrPaidTwiceNotWaiting) {
		fmt.Fprintf(stderr, "payments paid-twice: %s: %s\n", decided, err)
		return 1
	} else if err != nil {
		fmt.Fprintf(stderr, "payments paid-twice: nothing was written: %s\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "decided %s reason=%s\n", decided, reason)
	return 0
}

func printPaidTwice(stdout io.Writer, paidTwice *model.PaidTwice) {
	fmt.Fprintf(
		stdout, "%s network_id=%s plan=%s second_subscription=%s invoice=%s first_subscription=%s\n",
		paidTwice.Time.Format(time.RFC3339), paidTwice.NetworkId, paidTwice.Plan, paidTwice.SubscriptionId, paidTwice.InvoiceId, paidTwice.FirstSubscriptionId,
	)
}
