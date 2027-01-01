// Failed-payment follow-up (dunning) for Stripe subscriptions.
//
// A Stripe renewal is charged off-session. When the charge fails (insufficient
// funds, a decline, a Radar block), Stripe's Smart Retries try the invoice again
// for a while and then apply the final action set in the dashboard (today:
// cancel the subscription). Many Stripe customers have no email in Stripe, so
// Stripe's own failed-payment emails cannot reach them; the account's email is
// in our database. So on invoice.payment_failed the server writes to the
// account itself (owner request, 2026-10-26: ask the customer to update their
// payment info, never let the subscription lapse without trying):
//
//   - the first notice when a renewal first fails, and the final notice when
//     Stripe's retries are about to run out (stripeDunningFinalDue). An invoice
//     owes at most these two; each links the invoice's Stripe-hosted page and
//     ur.io's Manage Subscription (StripeUpdatePaymentMethodUrl), whose
//     "Update payment method" opens the billing portal.
//   - the decision is made on the invoice's row in the failed-renewal ledger
//     (model/stripe_invoice_payment_failure_model.go), locked for the
//     transaction that also adds the notice to the account message outbox. The
//     handler reads the invoice's current state from Stripe rather than trusting
//     the event, so a redelivered, late or out-of-order event decides on what is
//     true now: a paid, voided or uncollectible invoice, or a subscription that
//     ended, owes nothing.
//   - invoice.paid, invoice.voided, invoice.marked_uncollectible and
//     customer.subscription.deleted resolve the row and withdraw the notices it
//     still has in the outbox, so a reminder never follows the payment.
//   - a personal network's notice goes to its account's email
//     (model.GetAccountEmailInTx), one message keyed by the invoice and the
//     notice. A Team's admin is its owner of record, which never signs in
//     (D-TEAM-2), so a Team's goes to its billing recipients
//     (model.GetTeamBillingRecipientsInTx, QD-1219): its Owners and Billing
//     admins, Owners first, up to the security notices'
//     TeamRecipientMemberMaxCount people (QD-1218), one message per address
//     keyed by the invoice, the notice and the address. Admins hold no billing
//     and are not told. A withdrawal reads which addresses an invoice's notices
//     still wait for, so a member that has left the Team since is withdrawn
//     too.
//   - a personal account with no email (a wallet, seedphrase or phone account)
//     gets the notices at the email on the failing invoice instead (owner,
//     2026-11-30): customer_email, which Stripe copies from the customer when
//     it finalizes the invoice, so the address the payer typed at Stripe
//     Checkout, read from the invoice the dunning already fetched. It must be
//     valid as a sign-in email is (model.NormalUserAuth), and the account's
//     own email always wins (stripeDunningRecipientInTx). The notice is the
//     one the account's email would get, in the same language: the renewal's
//     in English, the trial's in the language of the network's reader
//     (trialMailReader). With neither address no email goes out. A Team's
//     notices go to its billing members alone, so a Team none of whose billing
//     members has an email gets none. Either way the open row is the in-app
//     past-due notice
//     (SubscriptionBalanceResult.PaymentPastDue) every app shows, with the
//     same link.
//   - a renewal whose payment waits on the customer to confirm it with their
//     bank (3D Secure: the invoice's PaymentIntent requires action) is
//     followed the same way, on invoice.payment_action_required as well as
//     invoice.payment_failed, and before Stripe counts a failed attempt
//     (attempt_count 0, which the dunning used to skip: two trial conversions
//     that waited on 3D Secure in the 30 days to 2026-11-13 lapsed without an
//     email). Its notices ask the customer to confirm the payment on the
//     invoice's Stripe-hosted page, where the bank's check runs, instead of
//     saying it was declined (owner, 2026-11-13).
//   - a paid year credited before the manual-payment grace ran 30 days ends a
//     day after its period. The first failure of its renewal moves its end to
//     the 30 days that a paid period credited now has (stripeExtendPaidYearGraceInTx),
//     and a later one does if the first was missed. A customer who canceled gets
//     nothing more.
//   - an hourly taskworker sweep (subscription_stripe_dunning_sweep.go) runs
//     the backfill's send over every subscription Stripe is retrying, so a
//     notice that a lost, failed or mishandled webhook left unowed is owed
//     within the hour (owner, 2026-11-13: "send now + schedule").
//   - a free trial's first charge that its bank refused for good, or that
//     Radar blocked, is not retried (owner, 2026-12-05): the webhook cancels
//     the subscription at once, with why in its cancellation comment, and
//     records the failure resolved as permanent_decline, with no notice (the
//     subscription it would ask to pay is gone). Permanent is one of
//     stripePermanentDeclineReasons, a Radar block, or a failed CVC check. Of
//     the 281 trial first charges that failed in the week to 2026-12-05, 254
//     were retried after such a decline, up to 9 times each, and none of
//     those recovered; Radar's CVC rule alone blocked 239 retries. A soft
//     decline (insufficient funds, try again later, ...) keeps the retries and
//     the notices. Only the webhook cancels: the hourly sweep and the backfill
//     leave a subscription's retries as they were, and its next failed retry's
//     webhook decides.
//
// The billing portal opens for the caller's own network only
// (stripeCustomerIdForNetwork): the customer is found from what the server
// recorded for that network, never from the request.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// ur.io's Manage Subscription. Its "Update payment method" opens a billing
// portal session made for the signed-in network; the emails and the apps link
// here because a portal session link expires minutes after it is made.
const StripeUpdatePaymentMethodUrl = "https://ur.io/app/subscription"

// Stripe's hosted invoice pages. A notice carries the invoice's link only when
// it is on this domain.
const stripeHostedInvoiceUrlPrefix = "https://invoice.stripe.com/"

// The billing reason of an invoice that renews a subscription period, which
// Stripe charges off-session. A subscription's first invoice is paid on-session
// in the checkout or the payment sheet, which shows its failure.
const stripeBillingReasonSubscriptionCycle = "subscription_cycle"

// The notice a failed renewal owes.
type stripePaymentFailedNotice string

const (
	stripePaymentFailedNoticeNone  stripePaymentFailedNotice = ""
	stripePaymentFailedNoticeFirst stripePaymentFailedNotice = "first"
	stripePaymentFailedNoticeFinal stripePaymentFailedNotice = "final"
)

// The dunning's tunables. The retry fields mirror the Smart Retries settings in
// the Stripe dashboard (Billing, Revenue recovery, Retries); see the doc comment
// of each for what changes when they differ.
type stripeDunningSettings struct {
	// The attempts Stripe makes on a renewal invoice before its final action:
	// the first charge plus the Smart Retries retry count. 9 (8 retries) as the
	// account is set on 2026-10-26. The final notice is due once the next
	// attempt is the last. Non-positive disables this rule.
	MaxAttemptCount int
	// The Smart Retries window, counted from the invoice's creation. 2 weeks as
	// the account is set on 2026-10-26. Non-positive disables the window rule.
	RetryWindow time.Duration
	// The final notice is due once the next attempt falls within this long of the
	// end of the retry window, so the customer gets it while a retry can still
	// succeed, even when Smart Retries make fewer attempts than the count allows.
	// Non-positive disables the window rule.
	FinalNoticeLead time.Duration
	// How long after its latest recorded failure an open failure still shows the
	// in-app past-due notice. Every failure and every resolution arrives by
	// webhook, and the sweep records each failure again while Stripe still
	// retries its subscription; this ends the notice when the subscription
	// left the retries without an event that resolves the failure. Stripe
	// retries a few days apart at most.
	PastDueNoticeMaxAge time.Duration
	// Bounds each Stripe API read the dunning makes.
	StripeReadTimeout time.Duration
	// The subscriptions one page of the backfill's status listing asks Stripe
	// for: 100, the most Stripe returns. Non-positive asks for Stripe's own
	// default page.
	ListPageSize int
	// Where the billing portal returns the customer.
	PortalReturnUrl string
	// The wait between two runs of the sweep (SweepStripeDunning), and before
	// the first run a startup schedules. A notice falls due only when Stripe
	// attempts the invoice again, days apart, and the final notice is due
	// FinalNoticeLead before the retries run out, so an hour owes a notice a
	// webhook missed well inside both, at about four Stripe reads per retrying
	// subscription a run. Must be positive.
	SweepInterval time.Duration
	// The sweep's task max time: a run that has not finished by then is
	// canceled, and the next run owes what it left. Must be positive.
	SweepMaxTime time.Duration
}

func defaultStripeDunningSettings() *stripeDunningSettings {
	return &stripeDunningSettings{
		MaxAttemptCount:     9,
		RetryWindow:         14 * 24 * time.Hour,
		FinalNoticeLead:     4 * 24 * time.Hour,
		PastDueNoticeMaxAge: 7 * 24 * time.Hour,
		StripeReadTimeout:   15 * time.Second,
		ListPageSize:        100,
		PortalReturnUrl:     StripeUpdatePaymentMethodUrl,
		SweepInterval:       1 * time.Hour,
		SweepMaxTime:        30 * time.Minute,
	}
}

// The settings and the clock the dunning runs with. Replaceable only by
// hermetic tests; production never mutates them.
var stripeDunningSettingsFunc = defaultStripeDunningSettings
var stripeDunningNow = server.NowUtc

// The database writes the webhooks resolve failed renewals with. Replaceable
// only by hermetic tests (no database in that env), which drive invoice.paid
// through StripeWebhook; production never mutates them.
var stripeResolveInvoicePaymentFailureFunc = stripeResolveInvoicePaymentFailure
var stripeResolveSubscriptionPaymentFailuresFunc = stripeResolveSubscriptionPaymentFailures

// The fields of a Stripe invoice the dunning reads. The subscription id is read
// in both API shapes (stripeInvoiceSubscriptionRef).
type stripeDunningInvoice struct {
	Id            string `json:"id"`
	Status        string `json:"status"`
	BillingReason string `json:"billing_reason"`
	AttemptCount  int    `json:"attempt_count"`
	// unix seconds; null when Stripe will not retry again
	NextPaymentAttempt *int64          `json:"next_payment_attempt"`
	HostedInvoiceUrl   string          `json:"hosted_invoice_url"`
	AmountDue          int64           `json:"amount_due"`
	Currency           string          `json:"currency"`
	Created            int64           `json:"created"`
	Customer           json.RawMessage `json:"customer"`
	// the customer's email as Stripe copied it when it finalized the invoice
	// (the address typed at Stripe Checkout); null when the customer had none.
	// The notices go there when the account has no email (customerEmail)
	CustomerEmail string `json:"customer_email"`
	// what it bills, the renewed period among it (periodStartTime)
	Lines *StripeLineItems `json:"lines"`
	stripeInvoiceSubscriptionRef
	// its payment waits on the customer to confirm it with their bank (3D
	// Secure). Not a field of Stripe's invoice: read from the invoice's
	// payments (stripeDunningInvoiceActionRequired).
	PaymentActionRequired bool `json:"-"`
}

// The next automatic attempt, or nil when there is none.
func (self *stripeDunningInvoice) nextAttemptTime() *time.Time {
	if self.NextPaymentAttempt == nil || *self.NextPaymentAttempt <= 0 {
		return nil
	}
	t := time.Unix(*self.NextPaymentAttempt, 0).UTC()
	return &t
}

// Where the period the invoice bills starts, which for a renewal is where the
// period before it ended; zero when the invoice names none.
func (self *stripeDunningInvoice) periodStartTime() time.Time {
	if self.Lines == nil {
		return time.Time{}
	}
	line := stripeBilledLine(self.Lines.Data)
	if line == nil || line.Period == nil || line.Period.Start <= 0 {
		return time.Time{}
	}
	return time.Unix(line.Period.Start, 0).UTC()
}

// The customer's email on the invoice, normalized as a sign-in email is
// (model.NormalUserAuth), or "" when it is not one email address: none, a
// phone number, a list.
func (self *stripeDunningInvoice) customerEmail() string {
	normalEmail, userAuthType := model.NormalUserAuth(self.CustomerEmail)
	if userAuthType != model.UserAuthTypeEmail || normalEmail == "" {
		return ""
	}
	return normalEmail
}

// The address the invoice's notices go to, read on the caller's transaction:
// the account's email (model.GetAccountEmailInTx), else the customer's email
// on the invoice. "" when there is neither: the in-app notice only.
func stripeDunningRecipientInTx(ctx context.Context, tx server.PgTx, networkId server.Id, invoice *stripeDunningInvoice) string {
	if email := model.GetAccountEmailInTx(ctx, tx, networkId); email != "" {
		return email
	}
	return invoice.customerEmail()
}

// The fields of a Stripe subscription the dunning reads.
type stripeDunningSubscription struct {
	Id       string            `json:"id"`
	Status   string            `json:"status"`
	Customer json.RawMessage   `json:"customer"`
	Metadata map[string]string `json:"metadata"`
	// Unix seconds; 0 when Stripe gives none. A Team's row reads it (team_stripe_events.go).
	BillingCycleAnchor int64 `json:"billing_cycle_anchor"`
	// unix seconds; 0 for a subscription that never had a trial. Its first
	// charge after the trial gets the trial's notice
	// (stripeDunningTrialFirstCharge)
	TrialEnd int64 `json:"trial_end"`
	// the customer canceled it for the end of the period being billed, or for a
	// date (unix seconds; 0 for none)
	CancelAtPeriodEnd bool  `json:"cancel_at_period_end"`
	CancelAt          int64 `json:"cancel_at"`
	// a Team's items: its seats (team_stripe_seats.go)
	Items struct {
		Data []*stripeDunningSubscriptionItem `json:"data"`
	} `json:"items"`
}

// Whether the customer canceled the subscription, though it is still billed.
func (self *stripeDunningSubscription) cancelRequested() bool {
	return self.CancelAtPeriodEnd || self.CancelAt != 0
}

type stripeDunningSubscriptionItem struct {
	Id       string `json:"id"`
	Quantity int64  `json:"quantity"`
	Price    struct {
		Id string `json:"id"`
	} `json:"price"`
}

// Whether Stripe is retrying a failed renewal of the subscription: past_due
// while Smart Retries run, unpaid when the final action keeps it unpaid.
// canceled (the final action today), incomplete and the rest owe no notice.
func stripeSubscriptionRetrying(status string) bool {
	switch status {
	case "past_due", "unpaid":
		return true
	}
	return false
}

// Reads the invoice from Stripe within the read bound.
func stripeDunningFetchInvoice(ctx context.Context, invoiceId string, settings *stripeDunningSettings) (*stripeDunningInvoice, error) {
	readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
	defer cancel()
	invoice, err := server.HttpGetRequireStatusOk[*stripeDunningInvoice](
		readCtx,
		fmt.Sprintf("%s/v1/invoices/%s", stripeApiBaseUrl, url.PathEscape(invoiceId)),
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeDunningInvoice],
	)
	if err != nil {
		return nil, fmt.Errorf("invoice %s: %w", invoiceId, err)
	}
	if invoice == nil || invoice.Id != invoiceId {
		return nil, fmt.Errorf("invoice %s: Stripe returned another invoice", invoiceId)
	}
	return invoice, nil
}

// Reads the subscription from Stripe within the read bound.
func stripeDunningFetchSubscription(ctx context.Context, subscriptionId string, settings *stripeDunningSettings) (*stripeDunningSubscription, error) {
	readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
	defer cancel()
	sub, err := server.HttpGetRequireStatusOk[*stripeDunningSubscription](
		readCtx,
		fmt.Sprintf("%s/v1/subscriptions/%s", stripeApiBaseUrl, url.PathEscape(subscriptionId)),
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeDunningSubscription],
	)
	if err != nil {
		return nil, fmt.Errorf("subscription %s: %w", subscriptionId, err)
	}
	if sub == nil || sub.Id != subscriptionId || sub.Status == "" {
		return nil, fmt.Errorf("subscription %s: Stripe returned another or a malformed subscription", subscriptionId)
	}
	return sub, nil
}

// The status of a PaymentIntent that waits on the customer, here to confirm
// the payment with their bank (3D Secure).
const stripePaymentIntentStatusRequiresAction = "requires_action"

// A payment intent as GET /v1/payment_intents/{id} gives it, or expanded.
type stripeDunningPaymentIntent struct {
	Id     string `json:"id"`
	Status string `json:"status"`
}

// The invoice's payments as GET /v1/invoice_payments lists them: each attempt
// to pay the invoice, with its payment intent (an id, or an object when
// expanded).
type stripeDunningInvoicePaymentList struct {
	Data []*struct {
		// open, paid or canceled
		Status  string `json:"status"`
		Payment *struct {
			// payment_intent, charge or payment_record
			Type          string          `json:"type"`
			PaymentIntent json.RawMessage `json:"payment_intent"`
		} `json:"payment"`
	} `json:"data"`
}

// The read's authorization, with the API version pinned to the one the
// server's stripe-go speaks (stripe.APIVersion), so the read's shape does not
// depend on the account's default version, which the dunning's other reads
// use.
func stripePinnedVersionHeader(header http.Header) {
	stripeAuthHeader(header)
	header.Set("Stripe-Version", stripe.APIVersion)
}

// Whether Stripe refused a read for good (a 4xx other than a rate limit): no
// retry of the same read changes the answer.
func stripeReadRefused(err error) bool {
	var statusErr *server.HttpStatusError
	return errors.As(err, &statusErr) &&
		http.StatusBadRequest <= statusErr.StatusCode &&
		statusErr.StatusCode < http.StatusInternalServerError &&
		statusErr.StatusCode != http.StatusTooManyRequests
}

// Whether the invoice's payment waits on the customer to confirm it with
// their bank (3D Secure): an open payment of the invoice whose PaymentIntent
// requires action. An invoice lists its payments from API version 2025-03-31
// on, and these reads are pinned to such a version (stripePinnedVersionHeader).
// The payment intents are expanded in the list; a list Stripe refuses with the
// expansion is read once more without it, and each payment intent it names is
// read on its own. A read Stripe refuses for good leaves the answer unknown,
// which reads as no: the notice then says the payment did not go through, as it
// always did. Another failure is an error, and the webhook is delivered again.
func stripeDunningInvoiceActionRequired(ctx context.Context, invoiceId string, settings *stripeDunningSettings) (bool, error) {
	readList := func(expand bool) (*stripeDunningInvoicePaymentList, error) {
		query := url.Values{
			"invoice": []string{invoiceId},
			"status":  []string{"open"},
			"limit":   []string{"100"},
		}
		if expand {
			query.Set("expand[]", "data.payment.payment_intent")
		}
		readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
		defer cancel()
		return server.HttpGetRequireStatusOk[*stripeDunningInvoicePaymentList](
			readCtx,
			fmt.Sprintf("%s/v1/invoice_payments?%s", stripeApiBaseUrl, query.Encode()),
			stripePinnedVersionHeader,
			server.ResponseJsonObject[*stripeDunningInvoicePaymentList],
		)
	}
	list, err := readList(true)
	if err != nil && stripeReadRefused(err) {
		list, err = readList(false)
	}
	if err != nil {
		if stripeReadRefused(err) {
			glog.Warningf("[stripe]dunning: invoice %s: its payments could not be read, so it reads as not waiting on a confirmation: %s\n", invoiceId, err)
			return false, nil
		}
		return false, fmt.Errorf("invoice %s payments: %w", invoiceId, err)
	}
	if list == nil {
		return false, fmt.Errorf("invoice %s payments: no list", invoiceId)
	}
	for _, payment := range list.Data {
		if payment == nil || payment.Status != "open" || payment.Payment == nil || payment.Payment.Type != "payment_intent" {
			continue
		}
		var paymentIntent stripeDunningPaymentIntent
		if err := json.Unmarshal(payment.Payment.PaymentIntent, &paymentIntent); err != nil || paymentIntent.Status == "" {
			// not expanded: read the payment intent itself
			paymentIntentId := stripeIdFromRaw(payment.Payment.PaymentIntent)
			if paymentIntentId == "" {
				continue
			}
			read, err := func() (*stripeDunningPaymentIntent, error) {
				readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
				defer cancel()
				return server.HttpGetRequireStatusOk[*stripeDunningPaymentIntent](
					readCtx,
					fmt.Sprintf("%s/v1/payment_intents/%s", stripeApiBaseUrl, url.PathEscape(paymentIntentId)),
					stripePinnedVersionHeader,
					server.ResponseJsonObject[*stripeDunningPaymentIntent],
				)
			}()
			if err != nil {
				if stripeReadRefused(err) {
					glog.Warningf("[stripe]dunning: invoice %s: payment intent %s could not be read: %s\n", invoiceId, paymentIntentId, err)
					continue
				}
				return false, fmt.Errorf("invoice %s payment intent %s: %w", invoiceId, paymentIntentId, err)
			}
			if read == nil || read.Id != paymentIntentId {
				return false, fmt.Errorf("invoice %s payment intent %s: Stripe returned another payment intent", invoiceId, paymentIntentId)
			}
			paymentIntent = *read
		}
		if paymentIntent.Status == stripePaymentIntentStatusRequiresAction {
			return true, nil
		}
	}
	return false, nil
}

// The network the subscription bills, by the rules that credit its renewals
// (stripeResolveInvoiceCredit): its network_id metadata, then the
// client_reference_id of the checkout session that started it. A customer the
// server made for a network (stripe_customer) names that network last. Nil when
// nothing names one.
func stripeDunningNetworkId(ctx context.Context, sub *stripeDunningSubscription, customerId string) (*server.Id, error) {
	if subNetworkId := sub.Metadata[stripeMetadataNetworkId]; subNetworkId != "" {
		networkId, err := server.ParseId(subNetworkId)
		if err != nil {
			return nil, fmt.Errorf("subscription %s: unparseable network_id metadata: %w", sub.Id, err)
		}
		return &networkId, nil
	}
	networkId, err := stripeCheckoutSessionNetworkId(ctx, sub.Id)
	if err != nil {
		return nil, err
	}
	if networkId != nil {
		return networkId, nil
	}
	return model.GetStripeCustomerNetworkId(ctx, customerId), nil
}

// Whether the final notice is due for this failure of the invoice: the next
// attempt is Stripe's last by count, it falls in the last part of the retry
// window, or Stripe will not retry again at all.
func stripeDunningFinalDue(invoice *stripeDunningInvoice, settings *stripeDunningSettings) bool {
	nextAttemptTime := invoice.nextAttemptTime()
	if nextAttemptTime == nil {
		return true
	}
	if 0 < settings.MaxAttemptCount && settings.MaxAttemptCount <= invoice.AttemptCount+1 {
		return true
	}
	if 0 < settings.RetryWindow && 0 < settings.FinalNoticeLead && 0 < invoice.Created {
		windowEnd := time.Unix(invoice.Created, 0).UTC().Add(settings.RetryWindow)
		if !nextAttemptTime.Before(windowEnd.Add(-settings.FinalNoticeLead)) {
			return true
		}
	}
	return false
}

// The notice the failure owes, given what its ledger row (nil before the first
// record) already owed. Pure: the caller has checked the invoice is a failing
// renewal (stripeDunningFailingReason).
func stripePaymentFailedNoticeDue(
	invoice *stripeDunningInvoice,
	recorded *model.StripeInvoicePaymentFailure,
	settings *stripeDunningSettings,
) stripePaymentFailedNotice {
	if recorded != nil && (recorded.ResolveTime != nil || recorded.FinalNoticeTime != nil) {
		return stripePaymentFailedNoticeNone
	}
	if stripeDunningFinalDue(invoice, settings) {
		return stripePaymentFailedNoticeFinal
	}
	if recorded != nil && recorded.FirstNoticeTime != nil {
		return stripePaymentFailedNoticeNone
	}
	return stripePaymentFailedNoticeFirst
}

// Why the invoice is not a failing renewal the dunning follows, or "" when it
// is: an off-session renewal, still open after a failed attempt or waiting on
// the customer to confirm its payment, whose subscription Stripe is still
// retrying. A payment that waits on the bank's check can have no attempt Stripe
// counts as failed yet.
func stripeDunningFailingReason(invoice *stripeDunningInvoice, sub *stripeDunningSubscription) string {
	switch {
	case invoice.BillingReason != stripeBillingReasonSubscriptionCycle:
		return "not a renewal: billing reason " + invoice.BillingReason
	case invoice.Status != "open":
		return "invoice is " + invoice.Status
	case invoice.AttemptCount < 1 && !invoice.PaymentActionRequired:
		return "no failed attempt"
	case sub == nil:
		return "no subscription"
	case !stripeSubscriptionRetrying(sub.Status):
		return "subscription is " + sub.Status
	}
	return ""
}

// The resolve reason for an invoice that left the open state, or "".
func stripeDunningResolveReason(invoiceStatus string) string {
	switch invoiceStatus {
	case "paid":
		return model.StripeInvoicePaymentFailureResolvePaid
	case "void":
		return model.StripeInvoicePaymentFailureResolveVoided
	case "uncollectible":
		return model.StripeInvoicePaymentFailureResolveUncollectible
	}
	return ""
}

// The invoice's Stripe-hosted page when it is on Stripe's invoice domain, else "".
func stripeHostedInvoiceUrlAllowed(hostedInvoiceUrl string) string {
	if !strings.HasPrefix(hostedInvoiceUrl, stripeHostedInvoiceUrlPrefix) {
		return ""
	}
	if _, err := url.Parse(hostedInvoiceUrl); err != nil {
		return ""
	}
	return hostedInvoiceUrl
}

// Stripe's currencies without a minor unit (amounts are whole units).
var stripeZeroDecimalCurrencies = map[string]bool{
	"bif": true, "clp": true, "djf": true, "gnf": true, "jpy": true, "kmf": true, "krw": true, "mga": true,
	"pyg": true, "rwf": true, "ugx": true, "vnd": true, "vuv": true, "xaf": true, "xof": true, "xpf": true,
}

// A Stripe amount in the currency's minor unit as text: "$40.00" in US dollars,
// "40.00 EUR" in another currency with cents, "4000 JPY" in one without.
func stripeFormatAmount(amount int64, currency string) string {
	currency = strings.ToLower(strings.TrimSpace(currency))
	sign := ""
	if amount < 0 {
		sign = "-"
		amount = -amount
	}
	if stripeZeroDecimalCurrencies[currency] {
		return fmt.Sprintf("%s%d %s", sign, amount, strings.ToUpper(currency))
	}
	units := fmt.Sprintf("%d.%02d", amount/100, amount%100)
	if currency == "usd" || currency == "" {
		return sign + "$" + units
	}
	return fmt.Sprintf("%s%s %s", sign, units, strings.ToUpper(currency))
}

// The outbox key of the invoice's notice to a personal network's account.
func stripePaymentFailedNoticeKey(invoiceId string, notice stripePaymentFailedNotice) string {
	return fmt.Sprintf("%s/%s", invoiceId, notice)
}

// The outbox key of the invoice's notice to one of a Team's billing
// recipients (QD-1219). An invoice id holds no "/", so no key of one address
// is another's, nor a personal network's.
func stripePaymentFailedTeamNoticeKey(invoiceId string, notice stripePaymentFailedNotice, userAuth string) string {
	return fmt.Sprintf("%s/%s/%s", invoiceId, notice, userAuth)
}

// The email addresses the network's failed-payment notice goes to, read in tx,
// and whether the network is a Team. A personal network's goes to one address:
// its account's email, else the email on the failing invoice
// (stripeDunningRecipientInTx), or with no invoice (a compute notice) its
// account's email alone. A Team's goes to each of its billing recipients
// (model.GetTeamBillingRecipientsInTx, QD-1219), the Owners and Billing admins
// who can pay the invoice or change the payment method, Owners first: its
// admin is its owner of record, which never signs in (D-TEAM-2), so a Team's
// notice used to find no address and went to nobody. None when nobody has an
// email.
func stripePaymentFailedNoticeEmailsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, invoice *stripeDunningInvoice) (emails []string, team bool) {
	if teamEmails, ok := model.GetTeamBillingRecipientsInTx(ctx, tx, []server.Id{networkId})[networkId]; ok {
		return teamEmails, true
	}
	email := ""
	if invoice == nil {
		email = model.GetAccountEmailInTx(ctx, tx, networkId)
	} else {
		email = stripeDunningRecipientInTx(ctx, tx, networkId, invoice)
	}
	if email != "" {
		return []string{email}, false
	}
	return []string{}, false
}

// What processing one failed renewal decided.
type stripeDunningOutcome struct {
	InvoiceId      string
	SubscriptionId string
	CustomerId     string
	NetworkId      *server.Id
	AmountDue      int64
	Currency       string
	AttemptCount   int
	NextAttemptAt  *time.Time
	// the payment waits on the customer to confirm it with their bank (3D
	// Secure), so the notice asks them to confirm it
	PaymentActionRequired bool
	// the notice owed now (or, in a dry run, that would be)
	Notice stripePaymentFailedNotice
	// the notice has an address (the account's email, else the invoice's, or a
	// Team's billing recipients'), so it goes to the outbox
	HasEmail bool
	// the addresses the notice goes to: a personal network's one, or each of
	// a Team's billing recipients' (stripePaymentFailedNoticeEmailsInTx)
	EmailCount int
	// why no notice is owed, when none is
	Skip string
	// the invoice is a failing renewal on file: its failure is recorded and open
	Failing bool
	// the subscription is a Team's (team_stripe_events.go)
	Team bool
	// the permanent decline the trial's first charge was canceled for, ""
	// when it was not (stripeDunningCancelPermanentDecline)
	Canceled string
}

// Processes the invoice's current state, read from Stripe: a failing renewal is
// recorded in the ledger, and the notice it is due is added to the outbox in the
// same transaction; an invoice that left the open state resolves its failure.
// With cancelPermanent (the webhook), a trial's first charge declined for good
// cancels its subscription instead (stripeDunningCancelPermanentDecline).
// With dryRun nothing is written: the outcome is what a real run would do now.
// An error means Stripe or the database could not be read; a webhook answers it
// with a non-2xx, so Stripe delivers the event again.
func stripeDunningProcessInvoice(
	ctx context.Context,
	invoiceId string,
	now time.Time,
	settings *stripeDunningSettings,
	dryRun bool,
	cancelPermanent bool,
) (*stripeDunningOutcome, error) {
	outcome := &stripeDunningOutcome{InvoiceId: invoiceId}

	invoice, err := stripeDunningFetchInvoice(ctx, invoiceId, settings)
	if err != nil {
		return nil, err
	}
	outcome.AmountDue = invoice.AmountDue
	outcome.Currency = invoice.Currency
	outcome.AttemptCount = invoice.AttemptCount
	outcome.NextAttemptAt = invoice.nextAttemptTime()
	outcome.CustomerId = stripeIdFromRaw(invoice.Customer)
	outcome.SubscriptionId = invoice.subscriptionId()

	if resolveReason := stripeDunningResolveReason(invoice.Status); resolveReason != "" {
		// paid, voided or uncollectible since: nothing is owed, and a failure on
		// file is over (its own event may still be on the way)
		outcome.Skip = "invoice is " + invoice.Status
		if !dryRun {
			stripeResolveInvoicePaymentFailure(ctx, invoiceId, resolveReason, now)
		}
		return outcome, nil
	}
	if invoice.BillingReason != stripeBillingReasonSubscriptionCycle || outcome.SubscriptionId == "" {
		outcome.Skip = stripeDunningFailingReason(invoice, nil)
		return outcome, nil
	}

	sub, err := stripeDunningFetchSubscription(ctx, outcome.SubscriptionId, settings)
	if err != nil {
		return nil, err
	}
	if outcome.CustomerId == "" {
		outcome.CustomerId = stripeIdFromRaw(sub.Customer)
	}
	if computeStripeMarked(sub.Metadata) {
		// a compute plan or pay as you go, whose own events tell of a failed
		// invoice (compute_stripe_renew.go) and of a paid one: a failure
		// recorded here would stay. One moved over from Pro keeps the checkout
		// session that names its network
		outcome.Skip = "a compute subscription"
		return outcome, nil
	}
	outcome.Team = stripeTeamMarked(sub.Metadata)
	if invoice.Status == "open" && stripeSubscriptionRetrying(sub.Status) {
		// a payment waiting on the bank's check owes a notice before Stripe
		// counts a failed attempt, and the notice asks for the confirmation
		invoice.PaymentActionRequired, err = stripeDunningInvoiceActionRequired(ctx, invoiceId, settings)
		if err != nil {
			return nil, err
		}
		outcome.PaymentActionRequired = invoice.PaymentActionRequired
	}
	if skip := stripeDunningFailingReason(invoice, sub); skip != "" {
		outcome.Skip = skip
		return outcome, nil
	}

	networkId, err := stripeDunningNetworkId(ctx, sub, outcome.CustomerId)
	if err != nil {
		return nil, err
	}
	if networkId == nil {
		// the same rule as an unresolvable paid renewal: never guess an account
		outcome.Skip = "no network: the subscription names none"
		return outcome, nil
	}
	outcome.NetworkId = networkId

	failure := &model.StripeInvoicePaymentFailure{
		InvoiceId:        invoiceId,
		NetworkId:        *networkId,
		CustomerId:       outcome.CustomerId,
		SubscriptionId:   outcome.SubscriptionId,
		HostedInvoiceUrl: stripeHostedInvoiceUrlAllowed(invoice.HostedInvoiceUrl),
		AttemptCount:     invoice.AttemptCount,
	}

	if cancelPermanent && !dryRun && !invoice.PaymentActionRequired {
		if _, firstCharge := stripeTrialFirstChargeEnd(invoice, sub); firstCharge {
			canceled, err := stripeDunningCancelPermanentDecline(ctx, invoice, sub, failure, now, settings)
			if err != nil {
				return nil, err
			}
			if canceled != "" {
				outcome.Canceled = canceled
				outcome.Skip = "the trial's first charge was declined for good (" + canceled + "); the subscription is canceled"
				clearSubscriptionDetailsCached(ctx, *networkId)
				return outcome, nil
			}
		}
	}

	// the first charge after a free trial owes the trial's notice instead of
	// the renewal's (trial_mail_controller.go; owner 2026-11-30 decision 1)
	trialFirstCharge := stripeDunningTrialFirstCharge(ctx, invoice, sub, *networkId)

	if dryRun {
		if outcome.Team && server.SidecarMg6Linked() {
			if live := model.GetLiveTeamSubscription(ctx, *networkId); live == nil || live.SubscriptionId != outcome.SubscriptionId {
				outcome.Skip = "another or ended Team subscription"
				return outcome, nil
			}
		}
		recorded := model.GetStripeInvoicePaymentFailure(ctx, invoiceId)
		outcome.Notice = stripePaymentFailedNoticeDue(invoice, recorded, settings)
		server.Tx(ctx, func(tx server.PgTx) {
			emails, _ := stripePaymentFailedNoticeEmailsInTx(ctx, tx, *networkId, invoice)
			outcome.HasEmail = 0 < len(emails)
			outcome.EmailCount = len(emails)
		}, server.TxReadCommitted)
		if outcome.Notice == stripePaymentFailedNoticeNone {
			outcome.Skip = stripeDunningNoticeSkip(recorded)
		}
		return outcome, nil
	}

	graceExtended := false
	server.Tx(ctx, func(tx server.PgTx) {
		graceExtended = false
		outcome.Notice = stripePaymentFailedNoticeNone
		outcome.HasEmail = false
		outcome.EmailCount = 0
		outcome.Skip = ""
		outcome.Failing = false
		if outcome.Team && server.SidecarMg6Linked() {
			if !model.LockTeamBillingInTx(ctx, tx, *networkId) {
				outcome.Skip = "no Team network"
				return
			}
			if live := model.GetLiveTeamSubscriptionWithQuery(ctx, tx, *networkId); live == nil || live.SubscriptionId != outcome.SubscriptionId {
				outcome.Skip = "another or ended Team subscription"
				return
			}
		}

		recorded := model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, failure, now)
		if recorded == nil {
			server.Raise(fmt.Errorf("invoice %s: the failure was not recorded", invoiceId))
		}
		outcome.Failing = recorded.ResolveTime == nil
		if recorded.NetworkId != *networkId {
			// the first record fixed the network; a subscription whose metadata
			// changed since does not move the notices
			glog.Warningf("[stripe]dunning: invoice %s recorded for network %s, now names %s; keeping the recorded network\n", invoiceId, recorded.NetworkId, *networkId)
		}
		outcome.NetworkId = &recorded.NetworkId

		// before the notices: a failure that owes none can still owe the grace
		graceExtended = stripeExtendPaidYearGraceInTx(ctx, tx, invoice, sub, recorded, now)

		notice := stripePaymentFailedNoticeDue(invoice, recorded, settings)
		if notice == stripePaymentFailedNoticeNone {
			outcome.Skip = stripeDunningNoticeSkip(recorded)
			return
		}
		switch notice {
		case stripePaymentFailedNoticeFinal:
			model.SetStripeInvoicePaymentFailureFinalNoticeInTx(ctx, tx, invoiceId, now)
		default:
			model.SetStripeInvoicePaymentFailureFirstNoticeInTx(ctx, tx, invoiceId, now)
		}
		outcome.Notice = notice

		emails, team := stripePaymentFailedNoticeEmailsInTx(ctx, tx, recorded.NetworkId, invoice)
		if len(emails) == 0 {
			// a wallet, seedphrase or phone account whose invoice carries no
			// valid email, or a Team none of whose billing members has an
			// email: the in-app notice only
			return
		}
		outcome.HasEmail = true
		outcome.EmailCount = len(emails)
		if !team && trialFirstCharge != nil && recorded.NetworkId == *networkId {
			// a personal account's first charge after its trial: the trial's
			// notice, to the one address
			addAccountMessageInTx(ctx, tx, trialFirstCharge.message(recorded.NetworkId, emails[0], notice, invoice, failure.HostedInvoiceUrl))
			return
		}
		founder := model.HasNetworkFounderInTx(ctx, tx, recorded.NetworkId)
		messages := []*accountMessage{}
		for _, email := range emails {
			key := stripePaymentFailedNoticeKey(invoiceId, notice)
			if team {
				key = stripePaymentFailedTeamNoticeKey(invoiceId, notice, email)
			}
			messages = append(messages, &accountMessage{
				key:       key,
				networkId: &recorded.NetworkId,
				userAuth:  email,
				template: &SubscriptionPaymentFailedTemplate{
					Final:            notice == stripePaymentFailedNoticeFinal,
					ActionRequired:   invoice.PaymentActionRequired,
					HostedInvoiceUrl: failure.HostedInvoiceUrl,
					AmountDue:        invoice.AmountDue,
					Currency:         invoice.Currency,
					NextAttemptTime:  invoice.nextAttemptTime(),
					Founder:          founder,
				},
			})
		}
		addAccountMessagesInTx(ctx, tx, messages)
	}, server.TxReadCommitted)
	if graceExtended {
		model.UpdateProNetwork(ctx, *outcome.NetworkId)
		glog.Infof("[stripe]dunning: invoice %s of network %s: the paid year before it keeps Pro through the manual-payment grace\n", invoiceId, *outcome.NetworkId)
	}

	// the past-due notice shows at once
	clearSubscriptionDetailsCached(ctx, *outcome.NetworkId)
	return outcome, nil
}

// Keeps Pro through the manual-payment grace (subscription_stripe_grace.go) after
// a paid year whose window ends a day past it, when the renewal that follows it
// fails (model.ExtendStripePaidYearGraceInTx). Every other window ends as its
// credit wrote it. Nothing is extended for a customer who canceled, or once the
// failure is resolved: the invoice was paid or given up, or the subscription
// ended.
func stripeExtendPaidYearGraceInTx(
	ctx context.Context,
	tx server.PgTx,
	invoice *stripeDunningInvoice,
	sub *stripeDunningSubscription,
	recorded *model.StripeInvoicePaymentFailure,
	now time.Time,
) (extended bool) {
	paidEndTime := invoice.periodStartTime()
	if paidEndTime.IsZero() || sub.cancelRequested() || recorded.ResolveTime != nil {
		return false
	}
	graceEndTime := paidEndTime.Add(stripeGraceSettingsFunc().periodGrace(true))
	return model.ExtendStripePaidYearGraceInTx(tx, ctx, recorded.NetworkId, paidEndTime, graceEndTime, now)
}

// Why a recorded failure owes no notice now.
func stripeDunningNoticeSkip(recorded *model.StripeInvoicePaymentFailure) string {
	switch {
	case recorded == nil:
		return ""
	case recorded.ResolveTime != nil:
		return "resolved: " + recorded.ResolveReason
	case recorded.FinalNoticeTime != nil:
		return "final notice already owed"
	case recorded.FirstNoticeTime != nil:
		return "first notice already owed; the final is not due yet"
	}
	return ""
}

// Resolves the invoice's open failure and withdraws the notices it still has in
// the outbox. Nothing happens for an invoice that never failed.
func stripeResolveInvoicePaymentFailure(ctx context.Context, invoiceId string, reason string, now time.Time) {
	if invoiceId == "" {
		return
	}
	var networkId *server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		networkId = model.ResolveStripeInvoicePaymentFailureInTx(ctx, tx, invoiceId, reason, now)
		if networkId != nil {
			stripeWithdrawPaymentFailedNoticesInTx(ctx, tx, invoiceId, reason, now)
		}
	}, server.TxReadCommitted)
	if networkId != nil {
		glog.Infof("[stripe]dunning: invoice %s of network %s resolved (%s)\n", invoiceId, *networkId, reason)
		clearSubscriptionDetailsCached(ctx, *networkId)
	}
}

// Resolves every open failure of the subscription and withdraws their notices.
func stripeResolveSubscriptionPaymentFailures(ctx context.Context, subscriptionId string, reason string, now time.Time) {
	if subscriptionId == "" {
		return
	}
	var invoiceIdNetworkIds map[string]server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		invoiceIdNetworkIds = model.ResolveStripeSubscriptionPaymentFailuresInTx(ctx, tx, subscriptionId, reason, now)
		for invoiceId := range invoiceIdNetworkIds {
			stripeWithdrawPaymentFailedNoticesInTx(ctx, tx, invoiceId, reason, now)
		}
	}, server.TxReadCommitted)
	for invoiceId, networkId := range invoiceIdNetworkIds {
		glog.Infof("[stripe]dunning: invoice %s of network %s resolved (%s)\n", invoiceId, networkId, reason)
		clearSubscriptionDetailsCached(ctx, networkId)
	}
}

// Gives up the invoice's notices that are still unsent: a personal network's,
// keyed by the invoice and the notice, and each of a Team's, keyed by the
// address too (stripePaymentFailedTeamNoticeKey). A Team's addresses are the
// ones its notices still wait for in the network the failure is recorded for
// (model.GetStripeInvoicePaymentFailureNoticeUserAuthsInTx), not its billing
// recipients now, so the notice of a member that has left the Team since is
// withdrawn as well. Called in the transaction that resolves the failure.
func stripeWithdrawPaymentFailedNoticesInTx(ctx context.Context, tx server.PgTx, invoiceId string, reason string, now time.Time) {
	templateName := (&SubscriptionPaymentFailedTemplate{}).Name()
	notices := []stripePaymentFailedNotice{
		stripePaymentFailedNoticeFirst,
		stripePaymentFailedNoticeFinal,
	}
	keys := []string{}
	for _, notice := range notices {
		keys = append(keys, stripePaymentFailedNoticeKey(invoiceId, notice))
	}
	for _, userAuth := range model.GetStripeInvoicePaymentFailureNoticeUserAuthsInTx(ctx, tx, invoiceId, templateName) {
		for _, notice := range notices {
			keys = append(keys, stripePaymentFailedTeamNoticeKey(invoiceId, notice, userAuth))
		}
	}
	model.WithdrawAccountMessagesInTx(
		ctx,
		tx,
		templateName,
		keys,
		now,
		"withdrawn: the failed invoice is "+reason,
	)
	// a trial's first charge owes its notices under the trial's template
	// (stripeDunningTrialFirstCharge)
	model.WithdrawAccountMessagesInTx(
		ctx,
		tx,
		(&TrialPaymentFailedTemplate{}).Name(),
		[]string{
			stripePaymentFailedNoticeKey(invoiceId, stripePaymentFailedNoticeFirst),
			stripePaymentFailedNoticeKey(invoiceId, stripePaymentFailedNoticeFinal),
		},
		now,
		"withdrawn: the failed invoice is "+reason,
	)
}

// ----- webhooks -----

// invoice.payment_failed (an attempt to charge the invoice failed) and
// invoice.payment_action_required (the charge waits on the customer to confirm
// it with their bank, 3D Secure). Only the invoice id is taken from the event;
// the handler reads the current state, so either event of one invoice decides
// on the same ledger row. Always 200 except when Stripe or the database cannot
// be read, so Stripe delivers the event again.
func stripeHandleInvoicePaymentFailed(object json.RawMessage, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var invoice struct {
		Id            string `json:"id"`
		BillingReason string `json:"billing_reason"`
	}
	if err := json.Unmarshal(object, &invoice); err != nil {
		glog.Warningf("[stripe]dunning: could not parse the failed invoice: %s\n", err)
		return &StripeWebhookResult{}, nil
	}
	if invoice.Id == "" {
		return &StripeWebhookResult{}, nil
	}
	if invoice.BillingReason != "" && invoice.BillingReason != stripeBillingReasonSubscriptionCycle {
		// a first charge in the checkout or the payment sheet, or a one-time
		// invoice: the customer saw the failure there
		return &StripeWebhookResult{}, nil
	}
	outcome, err := stripeDunningProcessInvoice(clientSession.Ctx, invoice.Id, stripeDunningNow(), stripeDunningSettingsFunc(), false, true)
	if err != nil {
		glog.Errorf("[stripe]dunning: invoice %s: %s\n", invoice.Id, err)
		return nil, err
	}
	stripeDunningLogOutcome(outcome)
	if outcome.Team && outcome.Failing && outcome.NetworkId != nil {
		// a Team's failed renewal ends its credit line: overage refuses at once
		// while the included bytes run out (team_stripe_events.go)
		if err := stripeTeamPaymentFailed(clientSession.Ctx, *outcome.NetworkId, outcome.SubscriptionId, stripeDunningNow()); err != nil {
			glog.Errorf("[stripe]dunning: invoice %s: %s\n", invoice.Id, err)
			return nil, err
		}
	}
	return &StripeWebhookResult{}, nil
}

// invoice.voided and invoice.marked_uncollectible: the invoice will not be
// collected, so its failure is over. Always 200 unless the database fails.
//
// With the dashboard's "mark the invoice uncollectible" final action, Stripe
// marks the last failed renewal uncollectible as it cancels the subscription,
// so this can arrive before or after customer.subscription.deleted, and again.
// Whichever comes first resolves the failure, and the rest find nothing open.
// Neither touches Pro: an uncollectible invoice credited nothing, and the
// window the subscription paid for is the reconciler's (reconcileStripe). If
// the customer pays the invoice later, invoice.paid credits its period.
func stripeHandleInvoiceResolved(object json.RawMessage, reason string, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var invoice struct {
		Id string `json:"id"`
	}
	if err := json.Unmarshal(object, &invoice); err != nil {
		glog.Warningf("[stripe]dunning: could not parse the %s invoice: %s\n", reason, err)
		return &StripeWebhookResult{}, nil
	}
	stripeResolveInvoicePaymentFailureFunc(clientSession.Ctx, invoice.Id, reason, stripeDunningNow())
	return &StripeWebhookResult{}, nil
}

// customer.subscription.deleted: the subscription ended (Stripe's final action
// after the retries, or a cancel), so its failures are over and paying their
// invoices would not bring it back.
func stripeResolveDeletedSubscriptionPaymentFailures(object json.RawMessage, clientSession *session.ClientSession) {
	var sub struct {
		Id string `json:"id"`
	}
	if err := json.Unmarshal(object, &sub); err != nil {
		glog.Warningf("[stripe]dunning: could not parse the deleted subscription: %s\n", err)
		return
	}
	stripeResolveSubscriptionPaymentFailuresFunc(clientSession.Ctx, sub.Id, model.StripeInvoicePaymentFailureResolveSubscriptionEnded, stripeDunningNow())
}

// Logs what one failed renewal decided. The address is never logged.
func stripeDunningLogOutcome(outcome *stripeDunningOutcome) {
	networkId := "-"
	if outcome.NetworkId != nil {
		networkId = outcome.NetworkId.String()
	}
	if outcome.Notice == stripePaymentFailedNoticeNone {
		glog.Infof("[stripe]dunning: invoice %s (network %s, attempt %d, action required %t): no notice: %s\n", outcome.InvoiceId, networkId, outcome.AttemptCount, outcome.PaymentActionRequired, outcome.Skip)
		return
	}
	glog.Infof(
		"[stripe]dunning: invoice %s (network %s, attempt %d, action required %t): %s notice owed, email=%t to %d addresses\n",
		outcome.InvoiceId, networkId, outcome.AttemptCount, outcome.PaymentActionRequired, outcome.Notice, outcome.HasEmail, outcome.EmailCount,
	)
}

// ----- the in-app past-due notice -----

// A store could not collect a payment and is retrying it: a renewal, or a free
// trial's first charge (SubscriptionBalanceResult.PaymentPastDue). Apps show
// the payment failed notice while it is present (the sdk's
// PaymentFailedNotice), with Retry payment opening PaymentUrl when there is
// one, Update payment method opening UpdatePaymentUrl, and Pay with crypto
// where the app sells crypto (owner, 2026-11-30: "Card check + Radar").
type PaymentPastDue struct {
	// stripe
	Store string `json:"store"`
	// when the renewal first failed
	FailTime time.Time `json:"fail_time"`
	// ur.io's Manage Subscription, where the customer updates the payment method
	UpdatePaymentUrl string `json:"update_payment_url"`
	// the failing invoice's Stripe-hosted page, where the same or another card
	// pays it at once; "" when none is on file (only Stripe's
	// stripeHostedInvoiceUrlPrefix pages are given)
	PaymentUrl string `json:"payment_url,omitempty"`
	// the failing payment is the network's first Stripe charge: a free trial's
	// first period, not the renewal of a period it paid for
	FirstCharge bool `json:"first_charge,omitempty"`
}

// The network's past-due notice, or nil: an open failed renewal whose latest
// failure is recent enough (PastDueNoticeMaxAge). Never fails the balance: a
// failed read leaves the notice out.
func paymentPastDueForNetwork(ctx context.Context, networkId server.Id, now time.Time, settings *stripeDunningSettings) (pastDue *PaymentPastDue) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[stripe]dunning: could not read the past-due state of network %s: %v\n", networkId, r)
			pastDue = nil
		}
	}()
	failure := model.GetOpenStripeInvoicePaymentFailure(ctx, networkId, now.Add(-settings.PastDueNoticeMaxAge))
	if failure == nil {
		return nil
	}
	return paymentPastDueFromFailure(failure, model.NetworkHasPaidStripeRenewal(ctx, networkId))
}

// The past-due notice of an open failed payment. paidBefore: a Stripe window
// of the network took money before, so the failure is a renewal's.
func paymentPastDueFromFailure(failure *model.StripeInvoicePaymentFailure, paidBefore bool) *PaymentPastDue {
	pastDue := &PaymentPastDue{
		Store:            model.SubscriptionMarketStripe,
		FailTime:         failure.FirstFailTime,
		UpdatePaymentUrl: StripeUpdatePaymentMethodUrl,
		FirstCharge:      !paidBefore,
	}
	if strings.HasPrefix(failure.HostedInvoiceUrl, stripeHostedInvoiceUrlPrefix) {
		pastDue.PaymentUrl = failure.HostedInvoiceUrl
	}
	return pastDue
}

// ----- the billing portal customer -----

// The Stripe customer of the network, from what the server recorded for that
// network: the customer of its failing renewal, else the customer billing its
// subscription of the two it recorded, the customer it made for the network
// (stripe_customer) and the customer of its last credited Stripe renewal
// (stripeNetworkBillingCustomerId). "" when the network has none. The request
// never names a customer, so a caller can only reach its own.
func stripeCustomerIdForNetwork(ctx context.Context, networkId server.Id, now time.Time, settings *stripeDunningSettings) (string, error) {
	if failure := model.GetOpenStripeInvoicePaymentFailure(ctx, networkId, now.Add(-settings.PastDueNoticeMaxAge)); failure != nil && failure.CustomerId != "" {
		return failure.CustomerId, nil
	}
	invoiceId := ""
	if renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe); renewal != nil {
		invoiceId = renewal.TransactionId
	}
	return stripeNetworkBillingCustomerId(ctx, model.GetStripeCustomerIdForNetwork(ctx, networkId), invoiceId, settings)
}

// Of the network's recorded customers, the one the billing portal opens:
// customerId, the customer the server made for the network (stripe_customer,
// "" for none), and the customer of invoiceId, the invoice of its last
// credited Stripe renewal ("" for none). With both, the customer of the
// subscription that bills the network (stripeFindSubscription): a Checkout
// makes a customer of its own, so a network whose payment sheet was abandoned
// before it checked out keeps an abandoned customer in stripe_customer, and
// opening that one showed no subscription and took cards the trial never
// charged. When Stripe can't say, the recorded customer, which is still the
// network's own. Only these two can come back: the subscription found is the
// recorded customer's, or the one the invoice billed, whose customer is the
// invoice's (stripeSubscriptionFromInvoice).
func stripeNetworkBillingCustomerId(ctx context.Context, customerId string, invoiceId string, settings *stripeDunningSettings) (string, error) {
	if invoiceId == "" {
		return customerId, nil
	}
	if customerId == "" {
		invoice, err := stripeDunningFetchInvoice(ctx, invoiceId, settings)
		if err != nil {
			return "", err
		}
		invoiceCustomerId := stripeIdFromRaw(invoice.Customer)
		if invoiceCustomerId == "" {
			return "", errors.New("the network's last Stripe invoice names no customer")
		}
		return invoiceCustomerId, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()
	sub, err := stripeFindSubscription(lookupCtx, customerId, invoiceId)
	if err != nil {
		glog.Infof("[stripe]portal: could not find the subscription of customer %s or invoice %s, opening the customer: %v\n", customerId, invoiceId, err)
		return customerId, nil
	}
	if billingCustomerId := stripeIdFromRaw(sub.Customer); billingCustomerId != "" {
		return billingCustomerId, nil
	}
	return customerId, nil
}

// Whether the network has a Stripe customer the billing portal can open, from
// the server's records alone (no Stripe read): the gate the apps and the web
// use before offering the portal.
func stripeNetworkHasCustomer(ctx context.Context, networkId server.Id, now time.Time, settings *stripeDunningSettings) bool {
	if failure := model.GetOpenStripeInvoicePaymentFailure(ctx, networkId, now.Add(-settings.PastDueNoticeMaxAge)); failure != nil && failure.CustomerId != "" {
		return true
	}
	if model.GetStripeCustomerIdForNetwork(ctx, networkId) != "" {
		return true
	}
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	return renewal != nil && renewal.TransactionId != ""
}

// ----- the backfill (bringyourctl payments stripe-dunning) -----

// What the dunning owes one subscription Stripe is retrying.
type StripeDunningReportRow struct {
	SubscriptionId     string
	SubscriptionStatus string
	InvoiceId          string
	// nil when the subscription names no network
	NetworkId    *server.Id
	HasEmail     bool
	AmountDue    int64
	Currency     string
	AttemptCount int
	// nil when Stripe will not retry again
	NextAttemptTime *time.Time
	// the payment waits on the customer to confirm it with their bank (3D
	// Secure), and the notice asks them to confirm it
	PaymentActionRequired bool
	// first, final, or "" when nothing is owed now
	Notice string
	// why nothing is owed, when nothing is
	Skip string
}

// The amount due as the notices print it.
func (self *StripeDunningReportRow) Amount() string {
	return stripeFormatAmount(self.AmountDue, self.Currency)
}

// Lists every subscription Stripe is retrying (past_due and unpaid) with what
// the dunning owes its latest invoice now. With send it owes it: each invoice
// goes through stripeDunningProcessInvoice, the processing of
// invoice.payment_failed, so this run, the webhook and the hourly sweep (which
// runs this send) decide on the same ledger row and an invoice never gets more
// than its two notices. A send logs each notice it owes; the rows carry what
// owed nothing, which an hourly run would otherwise log for every retrying
// subscription. Without send nothing is written; Stripe and the database are
// only read.
func StripeDunningReport(ctx context.Context, send bool) ([]*StripeDunningReportRow, error) {
	settings := stripeDunningSettingsFunc()
	rows := []*StripeDunningReportRow{}
	for _, status := range []string{"past_due", "unpaid"} {
		subs, err := stripeListSubscriptionsByStatus(ctx, status, settings)
		if err != nil {
			return nil, err
		}
		for _, sub := range subs {
			row := &StripeDunningReportRow{
				SubscriptionId:     sub.Id,
				SubscriptionStatus: sub.Status,
				InvoiceId:          sub.latestInvoiceId(),
			}
			rows = append(rows, row)
			if row.InvoiceId == "" {
				row.Skip = "no latest invoice"
				continue
			}
			outcome, err := stripeDunningProcessInvoice(ctx, row.InvoiceId, stripeDunningNow(), settings, !send, false)
			if err != nil {
				row.Skip = "error: " + err.Error()
				continue
			}
			row.NetworkId = outcome.NetworkId
			row.HasEmail = outcome.HasEmail
			row.AmountDue = outcome.AmountDue
			row.Currency = outcome.Currency
			row.AttemptCount = outcome.AttemptCount
			row.NextAttemptTime = outcome.NextAttemptAt
			row.PaymentActionRequired = outcome.PaymentActionRequired
			row.Notice = string(outcome.Notice)
			row.Skip = outcome.Skip
			if send && outcome.Notice != stripePaymentFailedNoticeNone {
				stripeDunningLogOutcome(outcome)
			}
		}
	}
	return rows, nil
}

// A subscription in a status listing, with its latest invoice's id.
type stripeDunningListedSubscription struct {
	stripeDunningSubscription
	LatestInvoice json.RawMessage `json:"latest_invoice"`
}

func (self *stripeDunningListedSubscription) latestInvoiceId() string {
	return stripeIdFromRaw(self.LatestInvoice)
}

// Every subscription in the status, across validated list pages.
func stripeListSubscriptionsByStatus(ctx context.Context, status string, settings *stripeDunningSettings) ([]*stripeDunningListedSubscription, error) {
	type subscriptionList struct {
		Data    []*stripeDunningListedSubscription `json:"data"`
		HasMore bool                               `json:"has_more"`
	}
	subs := []*stripeDunningListedSubscription{}
	seenSubscriptionIds := map[string]bool{}
	startingAfter := ""
	for {
		query := url.Values{
			"status": []string{status},
		}
		if 0 < settings.ListPageSize {
			query.Set("limit", strconv.Itoa(settings.ListPageSize))
		}
		if startingAfter != "" {
			query.Set("starting_after", startingAfter)
		}
		list, err := func() (*subscriptionList, error) {
			readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
			defer cancel()
			return server.HttpGetRequireStatusOk[*subscriptionList](
				readCtx,
				fmt.Sprintf("%s/v1/subscriptions?%s", stripeApiBaseUrl, query.Encode()),
				stripeAuthHeader,
				server.ResponseJsonObject[*subscriptionList],
			)
		}()
		if err != nil {
			return nil, fmt.Errorf("list %s subscriptions: %w", status, err)
		}
		if list == nil {
			return nil, fmt.Errorf("list %s subscriptions: no list", status)
		}
		for _, sub := range list.Data {
			if sub == nil || sub.Id == "" {
				return nil, fmt.Errorf("list %s subscriptions: a malformed subscription", status)
			}
			if seenSubscriptionIds[sub.Id] {
				return nil, fmt.Errorf("list %s subscriptions: a pagination cycle", status)
			}
			seenSubscriptionIds[sub.Id] = true
			subs = append(subs, sub)
		}
		if !list.HasMore {
			return subs, nil
		}
		if len(list.Data) == 0 {
			return nil, fmt.Errorf("list %s subscriptions: an empty continuing page", status)
		}
		startingAfter = list.Data[len(list.Data)-1].Id
	}
}
