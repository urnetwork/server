// `bringyourctl payments goodwill` pins a window of App Store or Google Play
// Pro as goodwill (owner, 2026-12-09: "Pin it as goodwill"; 2026-12-10, for
// Play: "Extend to Play", keyed on the purchase token and order). It writes a
// goodwill marker (model.PaymentGoodwill): the window a network's App Store
// transaction paid (--transaction_id), or a Google Play order paid for its
// purchase (--purchase_token and --order_id), is not ended before --until,
// whatever the store later reports. The App Store status leg of the hourly
// reconciliation and the App Store refund and revocation webhook leave an App
// Store window in place; the Play refund leg and voided purchase
// notification, the revocation webhook and the end of a purchase Play reports
// over leave a Play purchase's windows in place. The window still ends at its
// own end; the marker never lengthens it.
//
// The network must be live and hold a renewal of the transaction (for Play, of
// the purchase) whose window is still open; --until must be in the future and
// at most ten years out; --reason is a short tag (1 to 64 characters, no
// spaces). A Play end is scoped by the purchase, not the order, so a Play
// marker's --until must not pass the end of the purchase's open window: it
// keeps the window the order paid, never a later order's. An order recorded
// voided for another purchase is refused.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints:
//   - the network;
//   - the transaction's App Store renewals on it (for Play, the purchase's
//     Google Play renewals, and whether the order is recorded voided);
//   - the marker in force, if any;
//   - the marker a commit writes;
//   - the digest a commit must name.
//
// The digest binds the network, the transaction (for Play, the purchase and the
// order), until, reason, each of the transaction's renewals and the marker in
// force. So a renewal or marker that changes between the dry run and the
// commit changes it, and a stale dry run or a repeated commit writes nothing.
//
// A commit takes the lock every credit path takes (model.LockPaymentNetworkInTx),
// reads the plan again in its transaction, refuses unless the digest is the
// expected one, and writes the marker.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The command's tunables.
type paymentsGoodwillSettings struct {
	// The furthest --until: ten years.
	MaxHold time.Duration
	// The longest --reason, in bytes.
	MaxReasonLength int
}

// A new instance on every call.
func defaultPaymentsGoodwillSettings() *paymentsGoodwillSettings {
	return &paymentsGoodwillSettings{
		MaxHold:         10 * 366 * 24 * time.Hour,
		MaxReasonLength: 64,
	}
}

const (
	// a commit can write the marker
	paymentsGoodwillStateSet = "set"
	// a check failed; nothing will be written
	paymentsGoodwillStateRefused = "refused"
)

var errPaymentsGoodwillRefused = errors.New("payments goodwill: refused; nothing was written")

var errPaymentsGoodwillDigestMismatch = errors.New("payments goodwill: --expect is not the digest of this marker and the transaction's renewals and markers now; nothing was written; run the dry run again")

// What a marker keeps: an App Store transaction's window, or the window a
// Google Play order paid for its purchase.
type paymentsGoodwillSubject struct {
	// the App Store transaction; "" for Google Play
	TransactionId string
	// Google Play: the purchase and the order; "" for the App Store
	PurchaseToken string
	OrderId       string
}

// The store of the subject's renewals and marker: Google Play when a purchase
// token or an order is given, else the App Store.
func (self *paymentsGoodwillSubject) store() string {
	if self.PurchaseToken != "" || self.OrderId != "" {
		return model.SubscriptionMarketGoogle
	}
	return model.SubscriptionMarketApple
}

// One renewal of the transaction (for Play, of the purchase) on the network.
type paymentsGoodwillRenewal struct {
	StartTime time.Time
	EndTime   time.Time
}

type paymentsGoodwillPlan struct {
	Time      time.Time
	NetworkId server.Id
	Store     string
	paymentsGoodwillSubject
	Until  time.Time
	Reason string
	State  string
	// why the marker is refused; empty unless the state is refused
	Refusals []string

	NetworkName string
	// the transaction's App Store renewals on the network (for Play, the
	// purchase's Google Play renewals), oldest first
	Renewals []*paymentsGoodwillRenewal
	// Google Play: whether the order is recorded voided
	OrderVoided bool
	// the latest marker of the transaction (for Play, of the order) on the
	// network, if any
	Current *model.PaymentGoodwill
	// set when the state is set
	Digest string

	// a commit: the marker it wrote
	Written *model.PaymentGoodwill
}

func (self *paymentsGoodwillPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func paymentsGoodwillCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	transactionId, _ := opts.String("--transaction_id")
	purchaseToken, _ := opts.String("--purchase_token")
	orderId, _ := opts.String("--order_id")
	untilValue, _ := opts.String("--until")
	reason, _ := opts.String("--reason")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	subject := &paymentsGoodwillSubject{
		TransactionId: transactionId,
		PurchaseToken: purchaseToken,
		OrderId:       orderId,
	}
	return runPaymentsGoodwill(context.Background(), stdout, stderr, defaultPaymentsGoodwillSettings(), networkIdValue, subject, untilValue, reason, commit, expect)
}

// Prints the plan and returns the exit code: 0 for a dry run that can set the
// marker and for a commit that set it; 1 for a refusal or a failure, which
// write nothing; 2 for an argument that does not parse. A dry run that can set
// the marker ends with the command that sets exactly what it printed.
func runPaymentsGoodwill(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	settings *paymentsGoodwillSettings,
	networkIdValue string,
	subject *paymentsGoodwillSubject,
	untilValue string,
	reason string,
	commit bool,
	expect string,
) int {
	networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
	if err != nil {
		fmt.Fprintf(stderr, "payments goodwill: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}
	until, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(untilValue))
	if err != nil {
		fmt.Fprintf(stderr, "payments goodwill: --until %q is not an RFC 3339 time: %s\n", untilValue, err)
		return 2
	}
	subject = &paymentsGoodwillSubject{
		TransactionId: strings.TrimSpace(subject.TransactionId),
		PurchaseToken: strings.TrimSpace(subject.PurchaseToken),
		OrderId:       strings.TrimSpace(subject.OrderId),
	}
	reason = strings.TrimSpace(reason)

	var plan *paymentsGoodwillPlan
	if commit {
		plan, err = commitPaymentsGoodwill(ctx, settings, networkId, subject, until.UTC(), reason, expect)
	} else {
		plan, err = planPaymentsGoodwill(ctx, settings, networkId, subject, until.UTC(), reason)
	}
	if plan != nil {
		fmt.Fprint(stdout, paymentsGoodwillText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "payments goodwill: no plan; nothing was written\n")
		return 1
	}
	if plan.State == paymentsGoodwillStateRefused {
		fmt.Fprintf(stderr, "%s\n", errPaymentsGoodwillRefused)
		return 1
	}
	if commit {
		if plan.Written == nil {
			fmt.Fprintf(stderr, "payments goodwill: the commit reported no marker\n")
			return 1
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit payment_goodwill event_id=%s network_id=%s store=%s %s until=%s reason=%s digest=%s",
			plan.Written.EventId,
			plan.NetworkId,
			plan.Store,
			paymentsGoodwillSubjectArgs(plan, "", "_"),
			plan.Until.Format(time.RFC3339Nano),
			plan.Reason,
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[payments-goodwill]%s\n", line)
		return 0
	}
	fmt.Fprintf(
		stdout,
		"to set exactly this: bringyourctl payments goodwill --network_id=%s %s --until=%s --reason=%s --commit --expect=%s\n",
		plan.NetworkId,
		paymentsGoodwillSubjectArgs(plan, "--", "_"),
		plan.Until.Format(time.RFC3339Nano),
		plan.Reason,
		plan.Digest,
	)
	return 0
}

// The plan's subject as name=value pairs, each name prefixed: the App Store
// transaction id, or the Play purchase token and order id.
func paymentsGoodwillSubjectArgs(plan *paymentsGoodwillPlan, prefix string, separator string) string {
	if plan.Store == model.SubscriptionMarketGoogle {
		return fmt.Sprintf(
			"%spurchase%stoken=%s %sorder%sid=%s",
			prefix, separator, plan.PurchaseToken,
			prefix, separator, plan.OrderId,
		)
	}
	return fmt.Sprintf("%stransaction%sid=%s", prefix, separator, plan.TransactionId)
}

// The dry run: the plan in one read-only transaction.
func planPaymentsGoodwill(
	ctx context.Context,
	settings *paymentsGoodwillSettings,
	networkId server.Id,
	subject *paymentsGoodwillSubject,
	until time.Time,
	reason string,
) (plan *paymentsGoodwillPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readPaymentsGoodwill(ctx, tx, settings, networkId, subject, until, reason, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Writes the marker when its digest is expect. Returns the plan it read under
// the lock, and an error when it refuses or fails, in which case nothing was
// written.
func commitPaymentsGoodwill(
	ctx context.Context,
	settings *paymentsGoodwillSettings,
	networkId server.Id,
	subject *paymentsGoodwillSubject,
	until time.Time,
	reason string,
	expect string,
) (plan *paymentsGoodwillPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitPaymentsGoodwillInTx(ctx, tx, settings, networkId, subject, until, reason, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Written = nil
		}
		returnErr = err
	})
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the write, so the transaction ends having written
// nothing.
func commitPaymentsGoodwillInTx(
	ctx context.Context,
	tx server.PgTx,
	settings *paymentsGoodwillSettings,
	networkId server.Id,
	subject *paymentsGoodwillSubject,
	until time.Time,
	reason string,
	expect string,
	now time.Time,
) (*paymentsGoodwillPlan, error) {
	// the network cannot be deleted before this transaction ends; a missing
	// one is the plan's refusal
	if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		if !errors.Is(err, model.ErrPaymentNetworkNotFound) {
			return nil, err
		}
	}
	if subject.store() == model.SubscriptionMarketGoogle && subject.PurchaseToken != "" {
		// the lock the purchase's credit and end paths take, so no Play
		// credit or end of the purchase interleaves with the read
		if err := model.LockPlaySubscriptionPurchaseInTx(tx, ctx, networkId, subject.PurchaseToken); err != nil {
			if !errors.Is(err, model.ErrPaymentNetworkNotFound) {
				return nil, err
			}
		}
	}
	plan := readPaymentsGoodwill(ctx, tx, settings, networkId, subject, until, reason, now)
	if plan.State == paymentsGoodwillStateRefused {
		return plan, errPaymentsGoodwillRefused
	}
	if plan.Digest != expect {
		return plan, errPaymentsGoodwillDigestMismatch
	}
	goodwill := &model.PaymentGoodwill{
		Store:         plan.Store,
		NetworkId:     networkId,
		TransactionId: plan.TransactionId,
		PurchaseToken: plan.PurchaseToken,
		OrderId:       plan.OrderId,
		Until:         until,
		Reason:        reason,
	}
	server.Raise(model.AddPaymentGoodwillInTx(tx, ctx, server.NewId(), goodwill))
	plan.Written = goodwill
	return plan, nil
}

// Reads the network, the transaction's App Store renewals on it (for Play, the
// purchase's Google Play renewals and the order's void record) and the marker
// in force, and decides the state.
func readPaymentsGoodwill(
	ctx context.Context,
	tx server.PgTx,
	settings *paymentsGoodwillSettings,
	networkId server.Id,
	subject *paymentsGoodwillSubject,
	until time.Time,
	reason string,
	now time.Time,
) *paymentsGoodwillPlan {
	plan := &paymentsGoodwillPlan{
		Time:                    now,
		NetworkId:               networkId,
		Store:                   subject.store(),
		paymentsGoodwillSubject: *subject,
		Until:                   until,
		Reason:                  reason,
		State:                   paymentsGoodwillStateRefused,
		Renewals:                []*paymentsGoodwillRenewal{},
	}
	if refusal := model.LiveNetworkRefusal(ctx, tx, networkId); refusal != "" {
		plan.refuse("%s", refusal)
	} else {
		plan.NetworkName, _, _ = model.GetNetworkAdminUserAuthInTx(ctx, tx, networkId)
	}
	play := plan.Store == model.SubscriptionMarketGoogle
	// the store's evidence of the window: the transaction, or the purchase
	scoped := false
	if play {
		if plan.TransactionId != "" {
			plan.refuse("--transaction_id names an App Store transaction: give a Google Play purchase --purchase_token and --order_id alone")
		}
		if plan.PurchaseToken == "" {
			plan.refuse("--purchase_token is empty")
		}
		if plan.OrderId == "" {
			plan.refuse("--order_id is empty")
		}
		scoped = plan.PurchaseToken != "" && plan.OrderId != ""
	} else {
		if plan.TransactionId == "" {
			plan.refuse("--transaction_id is empty")
		}
		scoped = plan.TransactionId != ""
	}
	if !now.Before(until) {
		plan.refuse("--until %s is not in the future", until.Format(time.RFC3339))
	} else if now.Add(settings.MaxHold).Before(until) {
		plan.refuse("--until %s is more than %s out", until.Format(time.RFC3339), settings.MaxHold)
	}
	if reason == "" || settings.MaxReasonLength < len(reason) || strings.ContainsAny(reason, " \t\r\n") {
		plan.refuse("--reason must be a short tag, 1 to %d characters with no spaces", settings.MaxReasonLength)
	}

	if scoped {
		renewalQuery := `
			SELECT start_time, end_time
			FROM subscription_renewal
			WHERE network_id = $1
			  AND subscription_type = $2
			  AND market = $3
			  AND transaction_id = $4
			ORDER BY start_time, end_time
		`
		renewalScope := plan.TransactionId
		if play {
			renewalQuery = `
				SELECT start_time, end_time
				FROM subscription_renewal
				WHERE network_id = $1
				  AND subscription_type = $2
				  AND market = $3
				  AND purchase_token = $4
				ORDER BY start_time, end_time
			`
			renewalScope = plan.PurchaseToken
		}
		result, err := tx.Query(
			ctx,
			renewalQuery,
			networkId,
			model.SubscriptionTypeSupporter,
			plan.Store,
			renewalScope,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &paymentsGoodwillRenewal{}
				server.Raise(result.Scan(&renewal.StartTime, &renewal.EndTime))
				plan.Renewals = append(plan.Renewals, renewal)
			}
		})
		var openEndTime time.Time
		for _, renewal := range plan.Renewals {
			if now.Before(renewal.EndTime) && openEndTime.Before(renewal.EndTime) {
				openEndTime = renewal.EndTime
			}
		}
		switch {
		case openEndTime.IsZero() && play:
			plan.refuse("the network holds no open Google Play window of purchase %s: a marker would keep nothing", plan.PurchaseToken)
		case openEndTime.IsZero():
			plan.refuse("the network holds no open App Store window of transaction %s: a marker would keep nothing", plan.TransactionId)
		case play && openEndTime.Before(until):
			// a Play end is scoped by the purchase: a marker past the window
			// would keep a later order's window too
			plan.refuse("--until %s is past the end of the purchase's open window, %s: a Play marker keeps the window its order paid, never a later order's", until.Format(time.RFC3339), openEndTime.UTC().Format(time.RFC3339))
		}

		if play {
			// the order's void record names the purchase it voided
			result, err := tx.Query(
				ctx,
				`
					SELECT COALESCE(details, '')
					FROM payment_reconciliation_event
					WHERE store = $1
					  AND action = $2
					  AND evidence = $3
					  AND NOT dry_run
				`,
				model.SubscriptionMarketGoogle,
				model.PaymentReconcileActionRefunded,
				plan.OrderId,
			)
			otherPurchase := false
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var detailsJson string
					server.Raise(result.Scan(&detailsJson))
					plan.OrderVoided = true
					var details struct {
						PurchaseToken string `json:"purchase_token"`
					}
					if json.Unmarshal([]byte(detailsJson), &details) == nil && details.PurchaseToken != "" && details.PurchaseToken != plan.PurchaseToken {
						otherPurchase = true
					}
				}
			})
			if otherPurchase {
				plan.refuse("order %s is recorded voided for another purchase", plan.OrderId)
			}
			for _, goodwill := range model.GetPaymentGoodwillsInTx(tx, ctx, model.SubscriptionMarketGoogle, &networkId, []string{plan.OrderId}) {
				plan.Current = goodwill
			}
		} else {
			for _, goodwill := range model.GetPaymentGoodwillsInTx(tx, ctx, model.SubscriptionMarketApple, &networkId, []string{plan.TransactionId}) {
				plan.Current = goodwill
			}
		}
	}

	if len(plan.Refusals) == 0 {
		plan.State = paymentsGoodwillStateSet
		plan.Digest = paymentsGoodwillDigest(plan)
	}
	return plan
}

// The sha256, in hex, of the marker's canonical text: the inputs, one line per
// renewal of the transaction, and the marker in force.
func paymentsGoodwillDigest(plan *paymentsGoodwillPlan) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	lines := []string{
		"urnetwork payments goodwill v1",
		"network " + plan.NetworkId.String(),
		"store " + plan.Store,
	}
	if plan.Store == model.SubscriptionMarketGoogle {
		lines = append(
			lines,
			"purchase "+plan.PurchaseToken,
			"order "+plan.OrderId,
			fmt.Sprintf("order voided %t", plan.OrderVoided),
		)
	} else {
		lines = append(lines, "transaction "+plan.TransactionId)
	}
	lines = append(
		lines,
		"until "+formatTime(plan.Until),
		"reason "+plan.Reason,
	)
	for _, renewal := range plan.Renewals {
		lines = append(lines, fmt.Sprintf("renewal %s %s", formatTime(renewal.StartTime), formatTime(renewal.EndTime)))
	}
	if plan.Current != nil {
		lines = append(lines, fmt.Sprintf("current %s %s", plan.Current.EventId, formatTime(plan.Current.Until)))
	} else {
		lines = append(lines, "current none")
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func paymentsGoodwillText(plan *paymentsGoodwillPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "payments goodwill: %s at %s\n", mode, formatTime(plan.Time))
	if plan.NetworkName != "" {
		fmt.Fprintf(b, "network %s (%s)\n", plan.NetworkId, plan.NetworkName)
	} else {
		fmt.Fprintf(b, "network %s (not a live network)\n", plan.NetworkId)
	}
	if plan.Store == model.SubscriptionMarketGoogle {
		fmt.Fprintf(b, "Google Play renewals of purchase %s: %d\n", plan.PurchaseToken, len(plan.Renewals))
	} else {
		fmt.Fprintf(b, "App Store renewals of transaction %s: %d\n", plan.TransactionId, len(plan.Renewals))
	}
	for _, renewal := range plan.Renewals {
		fmt.Fprintf(b, "  %s to %s\n", formatTime(renewal.StartTime), formatTime(renewal.EndTime))
	}
	if plan.Current != nil {
		fmt.Fprintf(b, "marker in force: until %s (%s), set %s\n", formatTime(plan.Current.Until), plan.Current.Reason, formatTime(plan.Current.EventTime))
	} else {
		fmt.Fprintf(b, "marker in force: none\n")
	}
	if plan.Store == model.SubscriptionMarketGoogle {
		voided := "not recorded voided"
		if plan.OrderVoided {
			voided = "recorded voided"
		}
		fmt.Fprintf(b, "order %s: %s\n", plan.OrderId, voided)
	}
	fmt.Fprintf(b, "write a goodwill marker: the window is never ended before %s (%s)\n", formatTime(plan.Until), plan.Reason)
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	return b.String()
}
