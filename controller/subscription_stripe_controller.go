package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"

	"github.com/stripe/stripe-go/v85"

	stripeclient "github.com/stripe/stripe-go/v85/client"
	stripewebhook "github.com/stripe/stripe-go/v85/webhook"
)

// The key Stripe signs each webhook body with.
func stripeWebhookSigningSecret() (string, error) {
	return vaultNonblankString("stripe.yml", "webhook", "signing_secret")
}

// Why a Stripe webhook cannot be verified now, or nil.
func StripeWebhookVerifiable() error {
	_, err := stripeWebhookSigningSecret()
	return err
}

var stripeApiToken = sync.OnceValue(func() string {
	c := server.Vault.RequireSimpleResource("stripe.yml").Parse()
	return c["api"].(map[string]any)["token"].(string)
})

// A Stripe API client for stripeApiToken(). Every stripe-go call goes through a
// client, which carries its own key. The package-level functions of stripe-go
// send stripe.Key, one variable of the process that they read without a lock
// inside each call: a request that sets it changes the key of every other
// request still on its way.
func stripeClient() *stripeclient.API {
	return stripeClientForToken(stripeApiToken())
}

// A Stripe API client for apiToken. It is cheap enough to make for each call:
// its backends are the ones stripe-go shares across the process (its HTTP
// client, retries and timeouts, or what stripe.SetBackend put there). Its errors
// say nothing of a card (subscription_stripe_error_text.go), so every client is
// made here.
func stripeClientForToken(apiToken string) *stripeclient.API {
	return stripeclient.New(apiToken, stripeQuietBackends())
}

var stripePublishableKey = sync.OnceValue(func() string {
	c := server.Vault.RequireSimpleResource("stripe.yml").Parse()
	return c["api"].(map[string]any)["publishable_key"].(string)
})

var stripeSkus = sync.OnceValue(func() map[string]*Sku {
	var skus Skus
	server.Config.RequireSimpleResource("stripe.yml").UnmarshalYaml(&skus)
	return skus.Skus
})

type StripeSubscriptionPrices struct {
	Yearly  string `yaml:"yearly"`
	Monthly string `yaml:"monthly"`
}

// The Stripe price ids for the Pro plan. These live in config/<env>/stripe.yml, NOT
// the vault -- a price id is not a secret.
//
// This used to read from the Vault (where `subscription_prices` does not exist) and
// then type-assert a map[string]any straight to this struct, which would have panicked
// the moment it was called. It never was called, so the bug sat here unnoticed.
var stripeSubscriptionPrices = sync.OnceValue(func() StripeSubscriptionPrices {
	var c struct {
		SubscriptionPrices StripeSubscriptionPrices `yaml:"subscription_prices"`
	}
	// optional: an env with no config stripe.yml (local, test) simply has no prices,
	// and checkout refuses rather than the process failing to boot
	if resource, err := server.Config.SimpleResource("stripe.yml"); err == nil {
		resource.UnmarshalYaml(&c)
	}
	return c.SubscriptionPrices
})

// Where Stripe returns the customer after checkout. Configured SERVER-side on purpose:
// if the client could supply success_url, anyone could point our checkout at their own
// domain and harvest the redirect.
//
// success_url/cancel_url are the HOSTED pair. return_url is the EMBEDDED one: Stripe
// rejects success_url/cancel_url when ui_mode is embedded, and takes a single return_url
// instead (it substitutes {CHECKOUT_SESSION_ID} into it).
type StripeCheckoutUrls struct {
	SuccessUrl string `yaml:"success_url"`
	CancelUrl  string `yaml:"cancel_url"`
	ReturnUrl  string `yaml:"return_url"`
}

var stripeCheckoutUrls = sync.OnceValue(func() StripeCheckoutUrls {
	var c struct {
		Checkout StripeCheckoutUrls `yaml:"checkout"`
	}
	// optional, as above. StripeCreateCheckoutSession refuses to send a customer to
	// Stripe when these are unset, rather than sending them somewhere with no way back.
	if resource, err := server.Config.SimpleResource("stripe.yml"); err == nil {
		resource.UnmarshalYaml(&c)
	}
	return c.Checkout
})

type StripeWebhookArgs struct {
	Id   string           `json:"id"`
	Type string           `json:"type"`
	Data *StripeEventData `json:"data"`
	// when the event happened, unix seconds; 0 when the body does not say
	Created int64 `json:"created,omitempty"`
}

type StripeEventData struct {
	Object json.RawMessage `json:"object"`
	// of an update, what the object's changed fields were before it; empty for
	// any other event
	PreviousAttributes json.RawMessage `json:"previous_attributes,omitempty"`
}

type StripeEventCheckoutCompleteObject struct {
	Id                string                                `json:"id"`
	AmountTotal       int                                   `json:"amount_total"`
	Customer          string                                `json:"customer"`
	CustomerDetails   *StripeEventDataObjectCustomerDetails `json:"customer_details"`
	PaymentStatus     string                                `json:"payment_status"`
	ClientReferenceId string                                `json:"client_reference_id"`
	Subscription      string                                `json:"subscription"`
	// the three-letter currency amount_total is in, lowercase; a gift order is
	// fulfilled only for its total in usd (gift_checkout_controller.go)
	Currency string `json:"currency,omitempty"`
	// set by /pay/data/checkout (apply_to_network, network_id, network_name,
	// item_id), and by /pay/gift/checkout (gift_order_id)
	Metadata map[string]string `json:"metadata"`
	// the payment intent of a payment-mode session: an id, or an object when
	// expanded. Read only for the sales notice's payment method.
	PaymentIntent json.RawMessage `json:"payment_intent,omitempty"`
	// payment, subscription or setup; read only for the record of a failed
	// delayed payment
	Mode string `json:"mode,omitempty"`
}

// stripeAppliedNetworkName is the network a buy-data checkout was made FOR, from
// the session metadata; empty for every other checkout. The network id itself
// still comes from client_reference_id, which is what the fulfilment uses.
func stripeAppliedNetworkName(checkoutComplete *StripeEventCheckoutCompleteObject) string {
	if checkoutComplete.Metadata == nil {
		return ""
	}
	if checkoutComplete.Metadata[payDataMetadataApplyToNetwork] != payDataMetadataApplyYes {
		return ""
	}
	if checkoutComplete.ClientReferenceId == "" {
		return ""
	}
	return checkoutComplete.Metadata[payDataMetadataNetworkName]
}

type StripeEventInvoiceObject struct {
	Id          string `json:"id"`
	Total       int    `json:"total"`
	PeriodStart int    `json:"period_start"`
	PeriodEnd   int    `json:"period_end"`
	Customer    string `json:"customer"`
	Currency    string `json:"currency"`
	// subscription_create, subscription_cycle, ...; read for the sales notice
	// (new or renewal) and by the trial card check, which only ever refuses a
	// trial's first invoice (subscription_stripe_card_check.go)
	BillingReason string `json:"billing_reason,omitempty"`
	// unix seconds; read by the hourly reconcile, which leaves a $0 invoice
	// alone after a day (stripeReconcileTrialInvoiceMaxAge)
	Created int64 `json:"created,omitempty"`
}

type StripeEventDataObjectCustomerDetails struct {
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
}

// The refund/dispute event objects (UPGRADE.md §2 S7). In webhook payloads
// the invoice / payment_intent / charge references are id strings (never
// expanded objects), and null decodes to "".

type StripeEventRefundObject struct {
	Id            string `json:"id"`
	Charge        string `json:"charge"`
	PaymentIntent string `json:"payment_intent"`
	Amount        int    `json:"amount"`
}

type StripeEventChargeRefundList struct {
	Data []*StripeEventRefundObject `json:"data"`
}

type StripeEventChargeObject struct {
	Id             string `json:"id"`
	Invoice        string `json:"invoice"`
	PaymentIntent  string `json:"payment_intent"`
	Amount         int    `json:"amount"`
	AmountRefunded int    `json:"amount_refunded"`
	// its payment intent's, as they were when the charge was made
	Metadata map[string]string `json:"metadata"`
	// embedded on older API versions' charge.refunded payloads; newer
	// versions omit it and the refunds are listed by charge instead
	Refunds *StripeEventChargeRefundList `json:"refunds"`
	// false for an authorization that was never captured; nil when the
	// payload does not say
	Captured *bool `json:"captured"`
}

// Whether the charge is an authorization that was never captured, such as a
// trial's card check released at once
// (subscription_stripe_card_authorization.go): its "refund" is the hold's
// release, and no money ever moved, so nothing it bought is clawed back and
// no operator needs to look at it. A charge that does not say is a payment.
func (self *StripeEventChargeObject) neverCaptured() bool {
	return self.Captured != nil && !*self.Captured
}

// Whether the charge still holds part of its money with this refund of
// refundAmount counted, so what it bought stays paid for. A charge read back
// before it shows the refund has the refund itself to go on, and one that does
// not state its amount counts as given back.
func (self *StripeEventChargeObject) keepsPaidAmount(refundAmount int) bool {
	return max(self.AmountRefunded, refundAmount) < self.Amount
}

type StripeEventDisputeObject struct {
	Id            string `json:"id"`
	Charge        string `json:"charge"`
	PaymentIntent string `json:"payment_intent"`
	Amount        int    `json:"amount"`
	// on charge.dispute.closed: won | lost | warning_closed
	Status string `json:"status"`
}

// The dispute status that gave the money back (charge.dispute.closed).
const stripeDisputeStatusWon = "won"

// The dispute status that kept the money from us (charge.dispute.closed).
const stripeDisputeStatusLost = "lost"

// The dispute statuses of an inquiry: warning_needs_response, warning_under_review
// and warning_closed. No funds have left.
const stripeDisputeStatusInquiryPrefix = "warning_"

type StripeWebhookResultErr struct {
	Message string `json:"message"`
}

type StripeWebhookResult struct {
	Error *StripeWebhookResultErr `json:"message,omitempty"`
}

type StripeLineItems struct {
	Data []*StripeLineItem `json:"data"`
	// more lines than this page holds
	HasMore bool `json:"has_more,omitempty"`
}

type StripeSubscription struct {
	Id   string                    `json:"id"`
	Data []*StripeSubscriptionItem `json:"data"`
}

type StripeSubscriptionItem struct {
	Id                 string `json:"id"`
	CurrentPeriodStart int64  `json:"current_period_start"`
	CurrentPeriodEnd   int64  `json:"current_period_end"`
}

type StripeLineItem struct {
	Id          string `json:"id"`
	AmountTotal int    `json:"amount_total"`
	// of an invoice's line, in the currency's minor unit: negative for unused
	// days taken off, which is a proration
	Amount       int64                  `json:"amount"`
	Proration    bool                   `json:"proration"`
	Currency     string                 `json:"currency"`
	Description  string                 `json:"description"`
	Price        *StripeLineItemProduct `json:"price"`
	Quantity     int                    `json:"quantity"`
	Type         string                 `json:"type"`
	Subscription *string                `json:"subscription,omitempty"`
	Period       *StripeLineItemPeriod  `json:"period,omitempty"`
	// where API versions from 2025-03-31 name an invoice line's price
	Pricing *StripeLineItemPricing `json:"pricing,omitempty"`
}

type StripeLineItemPricing struct {
	PriceDetails *struct {
		Price string `json:"price"`
	} `json:"price_details,omitempty"`
}

// The id of the line's price in either API shape, "" when it names none.
func (self *StripeLineItem) priceId() string {
	if self.Price != nil && self.Price.Id != "" {
		return self.Price.Id
	}
	if self.Pricing != nil && self.Pricing.PriceDetails != nil {
		return self.Pricing.PriceDetails.Price
	}
	return ""
}

type StripeLineItemPeriod struct {
	End   int64 `json:"end"`
	Start int64 `json:"start"`
}

type StripeLineItemProduct struct {
	Id         string `json:"id"`
	Product    string `json:"product"`
	UnitAmount int    `json:"unit_amount"`
}

// stripePurchaseRecord is what a balance code keeps of the checkout line it was
// bought with (purchase_record): what was bought and for how much, in the
// currency's minor unit. The code's purchase event id names the checkout
// session, where Stripe has the rest.
type stripePurchaseRecord struct {
	AmountTotal int    `json:"amount_total"`
	Currency    string `json:"currency"`
	Product     string `json:"product"`
	Quantity    int    `json:"quantity"`
}

// Fails closed. stripe-go accepts a signature computed under an empty key,
// which anyone can compute, so without a configured secret every webhook is
// refused as unavailable, before its body is read.
func VerifyStripeBody(_ *session.ClientSession, req *http.Request) (io.Reader, error) {
	secret, err := stripeWebhookSigningSecret()
	if err != nil {
		glog.Warningf("[stripe]webhook refused, verification secret unavailable: %s\n", err)
		return nil, errWebhookVerificationUnavailable
	}

	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}

	_, err = stripewebhook.ConstructEventWithOptions(
		bodyBytes,
		req.Header.Get("Stripe-Signature"),
		secret,
		stripewebhook.ConstructEventOptions{IgnoreAPIVersionMismatch: true},
	)
	if err != nil {
		return nil, err
	}

	return bytes.NewReader(bodyBytes), nil
}

func StripeWebhook(
	stripeWebhook *StripeWebhookArgs,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {

	glog.Infof("Stripe webhook hit: %s", stripeWebhook.Id)

	// whoever sells what the checkout pays for, its payment may be days on its way (subscription_stripe_checkout_payment.go)
	if err := stripeKeepCheckoutPayment(clientSession.Ctx, stripeWebhook); err != nil {
		return nil, err
	}

	// compute's own purchases, told apart by the metadata compute's checkout
	// writes, go to compute's branch and never to a Pro handler, so Pro's
	// events credit no compute. A compute tier's paid invoice grants its
	// period's Pro there, through Pro's cycle chain with market compute_tier
	// (compute_stripe_renew.go, compute_tier_pro.go; DESIGN-COMPUTE §48.6),
	// never through Pro's own handlers (compute_stripe_webhook.go)
	if handled, result, err := ComputeStripeWebhook(stripeWebhook, clientSession); handled {
		return result, err
	}

	if stripeWebhook.Type == "checkout.session.completed" {

		/**
		 * need to check, but I think this is deprecated?
		 * used for topping up individual transfer balances, which we don't have in the app atm
		 */

		glog.Infof("type: checkout.session.completed")

		var checkoutCompleteObject StripeEventCheckoutCompleteObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &checkoutCompleteObject); err != nil {
			glog.Errorf("Failed to parse checkout session: %v", err)
			return nil, fmt.Errorf("failed to parse invoice: %v", err)
		}

		return stripeHandleCheckoutSessionCompleted(
			&checkoutCompleteObject,
			clientSession,
		)

	} else if stripeWebhook.Type == "checkout.session.async_payment_succeeded" && stripeWebhook.Data != nil {

		/**
		 * a checkout paid with a delayed method (a bank debit or transfer)
		 * cleared: it is fulfilled now, through the same exactly-once code as
		 * a payment that cleared at once (subscription_stripe_checkout_payment.go)
		 */

		glog.Infof("type: checkout.session.async_payment_succeeded")

		var checkoutObject StripeEventCheckoutCompleteObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &checkoutObject); err != nil {
			return nil, fmt.Errorf("failed to parse checkout session: %v", err)
		}

		return stripeHandleCheckoutSessionCompleted(&checkoutObject, clientSession)

	} else if stripeWebhook.Type == "checkout.session.async_payment_failed" && stripeWebhook.Data != nil {

		/**
		 * a checkout's delayed payment failed: nothing was fulfilled, and the
		 * failure is recorded for support (subscription_stripe_checkout_payment.go)
		 */

		glog.Infof("type: checkout.session.async_payment_failed")

		var checkoutObject StripeEventCheckoutCompleteObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &checkoutObject); err != nil {
			return nil, fmt.Errorf("failed to parse checkout session: %v", err)
		}

		return stripeHandleCheckoutSessionAsyncPaymentFailed(&checkoutObject, clientSession)

	} else if stripeWebhook.Type == "invoice.paid" {

		/**
		 * new user subscription
		 */

		glog.Infof("type: invoice.paid")

		var invoiceObject StripeEventInvoiceObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &invoiceObject); err != nil {
			return nil, fmt.Errorf("failed to parse invoice: %v", err)
		}

		// a renewal that failed before is paid now: its failure resolves and
		// the payment-failed notices still unsent are withdrawn
		// (subscription_stripe_dunning.go)
		stripeResolveInvoicePaymentFailureFunc(
			clientSession.Ctx,
			invoiceObject.Id,
			model.StripeInvoicePaymentFailureResolvePaid,
			stripeDunningNow(),
		)

		result, err := stripeHandleInvoicePaidWithOnboarding(
			&invoiceObject,
			clientSession,
		)
		if err != nil {
			return result, err
		}
		// a compute tier on Stripe includes Pro, so Pro paid beside one, on a
		// checkout page left open, is given back once it is credited
		// (compute_stripe_renew.go; DESIGN-COMPUTE §48.6)
		if err := ComputeStripeProPaid(stripeWebhook, clientSession); err != nil {
			return nil, err
		}
		return result, nil

	} else if stripeWebhook.Type == "invoice.payment_failed" && stripeWebhook.Data != nil {

		/**
		 * a renewal charge failed: ask the account to pay the invoice or update
		 * the payment method (subscription_stripe_dunning.go)
		 */

		glog.Infof("type: invoice.payment_failed")

		return stripeHandleInvoicePaymentFailed(stripeWebhook.Data.Object, clientSession)

	} else if stripeWebhook.Type == "invoice.payment_action_required" && stripeWebhook.Data != nil {

		/**
		 * a renewal (a trial's first charge among them) waits on the customer
		 * to confirm the payment with their bank (3D Secure): ask the account to
		 * confirm it, through the same notices (subscription_stripe_dunning.go)
		 */

		glog.Infof("type: invoice.payment_action_required")

		return stripeHandleInvoicePaymentFailed(stripeWebhook.Data.Object, clientSession)

	} else if (stripeWebhook.Type == "charge.failed" || stripeWebhook.Type == "setup_intent.setup_failed") && stripeWebhook.Data != nil {

		/**
		 * a card check failed: counted, and a burst of them for one owner is
		 * the card testing the monitor pages on
		 * (subscription_stripe_card_failures.go). Always 200.
		 */

		glog.Infof("type: %s", stripeWebhook.Type)

		stripeCardFailures.record(clientSession.Ctx, stripeWebhook)
		return &StripeWebhookResult{}, nil

	} else if stripeWebhook.Type == "invoice.voided" && stripeWebhook.Data != nil {

		glog.Infof("type: invoice.voided")

		return stripeHandleInvoiceResolved(stripeWebhook.Data.Object, model.StripeInvoicePaymentFailureResolveVoided, clientSession)

	} else if stripeWebhook.Type == "invoice.marked_uncollectible" && stripeWebhook.Data != nil {

		glog.Infof("type: invoice.marked_uncollectible")

		return stripeHandleInvoiceResolved(stripeWebhook.Data.Object, model.StripeInvoicePaymentFailureResolveUncollectible, clientSession)

	} else if stripeWebhook.Type == "charge.refunded" && stripeWebhook.Data != nil {

		/**
		 * the store returned the money -- claw back what the charge granted (S7)
		 */

		glog.Infof("type: charge.refunded")

		var chargeObject StripeEventChargeObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &chargeObject); err != nil {
			return nil, fmt.Errorf("failed to parse charge: %v", err)
		}

		return stripeHandleChargeRefunded(&chargeObject, clientSession)

	} else if stripeWebhook.Type == "refund.created" && stripeWebhook.Data != nil {

		glog.Infof("type: refund.created")

		var refundObject StripeEventRefundObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &refundObject); err != nil {
			return nil, fmt.Errorf("failed to parse refund: %v", err)
		}

		return stripeHandleRefundCreated(&refundObject, clientSession)

	} else if stripeWebhook.Type == "charge.dispute.created" && stripeWebhook.Data != nil {

		/**
		 * a dispute withdraws the funds immediately -- treat like a refund,
		 * with its own action label. An inquiry withdraws nothing
		 * (stripeHandleDisputeFunds).
		 */

		glog.Infof("type: charge.dispute.created")

		var disputeObject StripeEventDisputeObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &disputeObject); err != nil {
			return nil, fmt.Errorf("failed to parse dispute: %v", err)
		}

		return stripeHandleDisputeFunds(&disputeObject, "charge.dispute.created", clientSession)

	} else if stripeWebhook.Type == "charge.dispute.funds_withdrawn" && stripeWebhook.Data != nil {

		/**
		 * the funds left: for an inquiry that became a dispute this is the first
		 * sign of it, and otherwise the ledger absorbs it as the same dispute
		 */

		glog.Infof("type: charge.dispute.funds_withdrawn")

		var disputeObject StripeEventDisputeObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &disputeObject); err != nil {
			return nil, fmt.Errorf("failed to parse dispute: %v", err)
		}

		return stripeHandleDisputeFunds(&disputeObject, "charge.dispute.funds_withdrawn", clientSession)

	} else if stripeWebhook.Type == "charge.dispute.closed" && stripeWebhook.Data != nil {

		/**
		 * a dispute decided our way gives the money back -- the window it cut
		 * was paid for after all
		 */

		glog.Infof("type: charge.dispute.closed")

		var disputeObject StripeEventDisputeObject
		if err := json.Unmarshal(stripeWebhook.Data.Object, &disputeObject); err != nil {
			return nil, fmt.Errorf("failed to parse dispute: %v", err)
		}

		return stripeHandleDisputeClosed(&disputeObject, clientSession)

	} else if stripeWebhook.Type == "setup_intent.succeeded" && stripeWebhook.Data != nil {

		/**
		 * the payment sheet's card is attached: finalize the regional price
		 * tier with the card's billing country before the trial ends and
		 * credit the held trial invoice (onboarding_stripe_controller.go)
		 */

		glog.Infof("type: setup_intent.succeeded")

		return stripeHandleSetupIntentSucceeded(stripeWebhook.Data.Object, clientSession)

	} else if stripeWebhook.Type == "payment_method.attached" && stripeWebhook.Data != nil {

		glog.Infof("type: payment_method.attached")

		return stripeHandlePaymentMethodAttached(stripeWebhook.Data.Object, clientSession)

	} else if stripeWebhook.Type == "customer.updated" && stripeWebhook.Data != nil {

		glog.Infof("type: customer.updated")

		return stripeHandleCustomerUpdated(stripeWebhook.Data.Object, clientSession)

	} else if stripeWebhook.Type == "customer.subscription.deleted" && stripeWebhook.Data != nil {

		/**
		 * the onboarding trial outcome: a subscription deleted within its
		 * trial is trial.cancelled (onboarding_stripe_controller.go). Its
		 * windows no payment paid for (a trial's) end at once
		 * (subscription_stripe_deleted.go); a paid window keeps the period it
		 * paid for, which the hourly reconciler ends once it is over
		 * (reconcileStripe)
		 */

		glog.Infof("type: customer.subscription.deleted")

		// a Team subscription that ended takes its lines and its unpaid periods
		// with it, and is granted nothing more (team_stripe_events.go)
		if err := stripeHandleTeamSubscriptionDeleted(stripeWebhook.Data.Object, clientSession); err != nil {
			return nil, err
		}

		// an ended subscription's failed renewals are over: paying them would
		// not bring it back (subscription_stripe_dunning.go)
		stripeResolveDeletedSubscriptionPaymentFailures(stripeWebhook.Data.Object, clientSession)

		result, err := stripeHandleSubscriptionDeleted(stripeWebhook.Data.Object, clientSession)
		if err != nil {
			return result, err
		}
		if err := stripeEndDeletedSubscriptionUnpaidWindows(stripeWebhook.Data.Object, clientSession); err != nil {
			glog.Errorf("[stripe]customer.subscription.deleted: %s\n", err)
			return nil, err
		}
		return result, nil

	} else if stripeWebhook.Type == "customer.subscription.updated" && stripeWebhook.Data != nil {

		// two read the event, each for its own subscriptions: the customer canceled
		// or resumed a card plan in Stripe's billing portal (crypto_other_plan.go),
		// and a Team's seats or its cancellation changed (team_stripe_seats.go). The
		// card plan's comes first, so that a Team's error, which has Stripe deliver
		// the event again, leaves nothing of it undone.
		glog.Infof("type: customer.subscription.updated")

		otherPlanStripeUpdated(stripeWebhook.Data.Object, clientSession)
		if err := stripeHandleTeamSubscriptionUpdated(stripeWebhook.Data.Object, clientSession); err != nil {
			return nil, err
		}
		return &StripeWebhookResult{}, nil

	} else if stripeWebhook.Type == "customer.subscription.trial_will_end" && stripeWebhook.Data != nil {

		/**
		 * Stripe posts this three days before a trial's first charge: the
		 * trial-ending reminder for Stripe trials (service_reminders_controller.go)
		 */

		glog.Infof("type: customer.subscription.trial_will_end")

		return stripeHandleSubscriptionTrialWillEnd(stripeWebhook.Data.Object, clientSession)

	}
	// else IGNORE the event and answer 200. This is load-bearing: the endpoint
	// subscribes to the full event catalog, and a non-2xx on an unhandled type
	// would make Stripe retry it for 72h and eventually DISABLE the endpoint --
	// taking every crediting webhook down with it.

	return &StripeWebhookResult{}, nil
}

// Fulfils a checkout session whose payment cleared: checkout.session.completed
// for a payment that cleared at once, checkout.session.async_payment_succeeded
// for a delayed one, and the client's report (VerifyStripeCheckout). A session
// that is not paid fulfils nothing (stripeCheckoutSessionPaid), and a data
// pack whose charge gave the money back, or that a dispute holds, is not
// fulfilled (stripeReadDataPackCharge). Each line is fulfilled once, keyed by
// its purchase event id, however many of these arrive.
func stripeHandleCheckoutSessionCompleted(
	checkoutComplete *StripeEventCheckoutCompleteObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if _, err := stripeFulfillCheckoutSession(checkoutComplete, clientSession); err != nil {
		return nil, err
	}
	stripeCountPaidTrialPayPage(checkoutComplete)
	return &StripeWebhookResult{}, nil
}

// stripeFulfillCheckoutSession is stripeHandleCheckoutSessionCompleted with
// what it did. An error is a failure a retry can change: the webhook answers
// it non-2xx, so Stripe delivers the event again.
func stripeFulfillCheckoutSession(
	checkoutComplete *StripeEventCheckoutCompleteObject,
	clientSession *session.ClientSession,
) (stripeCheckoutFulfilment, error) {

	glog.Infof("Stripe stripeHandleCheckoutSessionCompleted")

	stripeSessionId := checkoutComplete.Id

	if !stripeCheckoutSessionPaid(checkoutComplete) {
		// a delayed payment method (a bank debit or transfer) completes the
		// session before its money arrives: async_payment_succeeded fulfils it
		// once it clears, and async_payment_failed records it when it does not
		glog.Infof("[sub]checkout %s is %q, not paid: nothing is fulfilled until its payment clears\n", stripeSessionId, checkoutComplete.PaymentStatus)
		return stripeCheckoutFulfilmentUnpaid, nil
	}

	// a gift order's checkout (metadata gift_order_id) fulfils its order's
	// codes, never the data pack skus below (gift_checkout_controller.go)
	if stripeGiftCheckout(checkoutComplete) {
		if err := stripeFulfillGiftCheckout(clientSession.Ctx, checkoutComplete); err != nil {
			return "", err
		}
		return stripeCheckoutFulfilmentFulfilled, nil
	}

	// a Team's checkout sells no sku: the invoice.paid of its subscription
	// makes the Team and its seats (team_stripe_events.go)
	if stripeTeamCheckout(checkoutComplete) {
		glog.Infof("[sub][team]checkout %s is paid: its subscription's invoice credits it\n", stripeSessionId)
		return stripeCheckoutFulfilmentFulfilled, nil
	}

	// need to make a second call to get the line items for the order
	// https://stripe.com/docs/api/checkout/sessions/line_items
	url := fmt.Sprintf(
		stripeApiBaseUrl+"/v1/checkout/sessions/%s/line_items",
		stripeSessionId,
	)
	lineItems, err := server.HttpGetRequireStatusOk[*StripeLineItems](
		clientSession.Ctx,
		url,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*StripeLineItems],
	)
	if err != nil {
		glog.Errorf("Failed to fetch line items: %v", err)
		return "", err
	}

	// paid is not enough to make a data pack's codes: its charge may have
	// given the money back since (subscription_stripe_checkout_payment.go).
	// Only a line that sells data (a known sku that is not the Pro plan's)
	// makes codes.
	sellsData := func() bool {
		skus := stripeSkusFunc()
		for _, lineItem := range lineItems.Data {
			if lineItem == nil || lineItem.Price == nil {
				continue
			}
			if sku, ok := skus[lineItem.Price.Product]; ok && !sku.Supporter {
				return true
			}
		}
		return false
	}
	if sellsData() {
		verdict, chargeDetails, err := stripeReadDataPackCharge(clientSession.Ctx, stripeSessionId)
		if err != nil {
			glog.Errorf("[sub]checkout %s is paid; its charge could not be judged: %s\n", stripeSessionId, err)
			return "", err
		}
		switch verdict {
		case stripeDataPackChargeDisputeOpen:
			// the dispute's close fulfils it if it is won (stripeHandleDisputeClosed)
			glog.Infof("[sub]checkout %s is paid and a dispute withdrew its charge's funds: not fulfilled unless the dispute is won\n", stripeSessionId)
			return stripeCheckoutFulfilmentWaiting, nil
		case stripeDataPackChargeRefunded, stripeDataPackChargeDisputeLost:
			if err := stripeRecordDataPackRefusal(clientSession.Ctx, checkoutComplete, verdict, chargeDetails); err != nil {
				return "", err
			}
			return stripeCheckoutFulfilmentRefused, nil
		}
	}

	// The checkout session we created carries client_reference_id = the network of the
	// signed-in customer. Use it: we know exactly whose balance this is, so the data can
	// land directly instead of being emailed as a code for them to redeem by hand.
	//
	// It is absent for any checkout not started from a signed-in session, in which case
	// the emailed code is the delivery mechanism -- which is what data codes are for.
	var redeemNetworkId *server.Id
	if checkoutComplete.ClientReferenceId != "" {
		if networkId, err := server.ParseId(checkoutComplete.ClientReferenceId); err == nil {
			redeemNetworkId = &networkId
		} else {
			glog.Errorf(
				"[sub]checkout %s has an unparseable client_reference_id %q: %s\n",
				checkoutComplete.Id, checkoutComplete.ClientReferenceId, err,
			)
		}
	}

	// customer_details is absent on some completed sessions, so guard the
	// deref: a nil here would panic the webhook handler rather than return
	purchaseEmail := ""
	if checkoutComplete.CustomerDetails != nil {
		purchaseEmail = checkoutComplete.CustomerDetails.Email
	}
	// No email is only fatal when we ALSO do not know the network: with a known
	// network the credit lands directly and the emailed code is just the record.
	// Erroring out here regardless meant a paid session with a known network was
	// never fulfilled once Stripe's retry window (72h) lapsed.
	if purchaseEmail == "" && redeemNetworkId == nil {
		glog.Infof("missing purchase email")
		return "", errors.New("missing purchase email to send balance code")
	}

	// a buy-data checkout made FOR a network: the credit lands there and the
	// email says so, instead of offering a code
	appliedNetworkName := ""
	if redeemNetworkId != nil {
		appliedNetworkName = stripeAppliedNetworkName(checkoutComplete)
	}

	if err := stripeFulfillCheckoutLineItemsForSale(
		clientSession.Ctx,
		stripeSessionId,
		stripeIdFromRaw(checkoutComplete.PaymentIntent),
		lineItems.Data,
		purchaseEmail,
		redeemNetworkId,
		appliedNetworkName,
	); err != nil {
		return "", err
	}

	return stripeCheckoutFulfilmentFulfilled, nil

}

// stripeCheckoutPurchaseEventId keys a balance code to ONE line of ONE checkout
// session. The first line keeps the bare session id -- the key every
// already-fulfilled session in the ledger was written under, so a late Stripe
// retry of an old session stays idempotent -- and later lines get their index
// appended, so a multi-line session fulfils every line instead of only the first.
func stripeCheckoutPurchaseEventId(stripeSessionId string, lineIndex int) string {
	if lineIndex == 0 {
		return stripeSessionId
	}
	return fmt.Sprintf("%s/%d", stripeSessionId, lineIndex)
}

// stripeSkusFunc is replaceable only by the hermetic checkout fulfillment tests
// (this test env has no config stripe.yml to read skus from). Production never
// mutates it.
var stripeSkusFunc = func() map[string]*Sku { return stripeSkus() }

// stripeApiBaseUrl / stripeApiTokenFunc are the seams for every raw-HTTP call
// to the Stripe API (the stripe-go SDK calls are separate). Replaceable only
// by hermetic tests standing up a fake Stripe backend (this test env has no
// vault stripe.yml to read the real token from) -- the S5 Play seam pattern.
// Production never mutates them.
var stripeApiBaseUrl = "https://api.stripe.com"
var stripeApiTokenFunc = func() string { return stripeApiToken() }

// stripeFulfillCheckoutLineItems fulfils EVERY line of a completed checkout
// session, quantity included. Factored out of the webhook handler so the
// per-line keying and quantity arithmetic are testable without Stripe.
func stripeFulfillCheckoutLineItems(
	ctx context.Context,
	stripeSessionId string,
	lineItems []*StripeLineItem,
	purchaseEmail string,
	redeemNetworkId *server.Id,
	appliedNetworkName string,
) error {
	return stripeFulfillCheckoutLineItemsForSale(
		ctx,
		stripeSessionId,
		"",
		lineItems,
		purchaseEmail,
		redeemNetworkId,
		appliedNetworkName,
	)
}

// stripeFulfillCheckoutLineItemsForSale is stripeFulfillCheckoutLineItems
// with the session's payment intent, which the sales notice of each new code
// reads its payment method from ("" when unknown).
func stripeFulfillCheckoutLineItemsForSale(
	ctx context.Context,
	stripeSessionId string,
	paymentIntentId string,
	lineItems []*StripeLineItem,
	purchaseEmail string,
	redeemNetworkId *server.Id,
	appliedNetworkName string,
) error {
	skus := stripeSkusFunc()
	for lineIndex, lineItem := range lineItems {
		stripeSku := lineItem.Price.Product
		if sku, ok := skus[stripeSku]; ok {

			glog.Infof("Stripe stripeHandleCheckoutSessionCompleted")

			if sku.Supporter {

				// do nothing
				// handle subscription in `invoid.paid` event

			} else {

				/**
				 * Otherwise user is purchasing balance
				 */

				purchaseRecordJsonBytes, err := json.Marshal(&stripePurchaseRecord{
					AmountTotal: lineItem.AmountTotal,
					Currency:    lineItem.Currency,
					Product:     stripeSku,
					Quantity:    lineItem.Quantity,
				})
				if err != nil {
					return err
				}

				// AmountTotal is the LINE total, so revenue already includes quantity
				netRevenue := model.UsdToNanoCents((1.0 - sku.FeeFraction) * float64(lineItem.AmountTotal) / 100.0)

				// the data must scale with quantity too: two units on one line were
				// paid for twice and used to deliver once
				quantity := model.ByteCount(lineItem.Quantity)
				if quantity <= 0 {
					quantity = 1
				}

				// the product and amounts only: the buyer's email and the
				// line's stripe ids identify the buyer (owner 2026-12-08: "logs
				// should not include unhashed ids")
				glog.Infof("[sub]create balance code: %s x%d (%d %s)\n", stripeSku, quantity, lineItem.AmountTotal, lineItem.Currency)

				purchaseEventId := stripeCheckoutPurchaseEventId(stripeSessionId, lineIndex)

				balanceByteCount := quantity * sku.BalanceByteCount()
				err = createBalanceCodeForSale(
					ctx,
					balanceByteCount,
					model.Pro().DataCodeDuration,
					netRevenue,
					purchaseEventId,
					string(purchaseRecordJsonBytes),
					purchaseEmail,
					redeemNetworkId,
					appliedNetworkName,
					func() *model.SalesPaymentNotice {
						return stripeCheckoutSalesNotice(purchaseEventId, balanceByteCount, lineItem, paymentIntentId, redeemNetworkId)
					},
				)
				if err != nil {
					return err
				}

			}

		} else {
			glog.Infof("Stripe sku not found: %s", stripeSku)
			return fmt.Errorf("Stripe sku not found: %s", stripeSku)
		}
	}

	return nil
}

type StripeCustomerExpanded struct {
	Id    string `json:"id"`
	Email string `json:"email"`
}

type StripeInvoiceExpanded struct {
	Status string `json:"status"`
	// in the currency's minor unit; 0 for a trial or a fully discounted invoice
	// (stripeInvoiceTookPayment)
	AmountPaid int64 `json:"amount_paid"`
	Total      int64 `json:"total"`
	// subscription_update for what a seat added inside a period costs (team_stripe_events.go)
	BillingReason string                  `json:"billing_reason"`
	Customer      *StripeCustomerExpanded `json:"customer"`
	Lines         *StripeLineItems        `json:"lines"`
	Subscription  *struct {
		ID       string            `json:"id"`
		Metadata map[string]string `json:"metadata"`
		// unix seconds; 0 for none
		TrialEnd int64 `json:"trial_end"`
	} `json:"subscription"`
}

// Whether the invoice bills a Team subscription: the subscription's metadata carries the team
// mark, or a line is priced at one of the Team prices (team_stripe_events.go).
func (self *StripeInvoiceExpanded) team() bool {
	if self.Subscription != nil && stripeTeamMarked(self.Subscription.Metadata) {
		return true
	}
	if self.Lines != nil {
		prices := stripeTeamPrices()
		for _, lineItem := range self.Lines.Data {
			if lineItem == nil {
				continue
			}
			if prices.any(lineItem.priceId()) {
				return true
			}
		}
	}
	return false
}

// Complete destination reads found no account. This is distinct from a named
// account's deletion and from incomplete provider or database observations.
var errStripeInvoiceDestinationUnresolved = errors.New("stripe invoice destination unresolved")

// stripeInvoiceDestinationUnresolvedError is errStripeInvoiceDestinationUnresolved
// with the Stripe identities support needs to place the payment by hand: the
// invoice, its subscription and customer (the customer email is recorded for
// support only; it is never used to pick an account), and the paid period.
type stripeInvoiceDestinationUnresolvedError struct {
	invoiceId      string
	subscriptionId string
	customerId     string
	customerEmail  string
	periodStart    int64
	periodEnd      int64
}

func (self *stripeInvoiceDestinationUnresolvedError) Error() string {
	return fmt.Sprintf("%s for invoice %s", errStripeInvoiceDestinationUnresolved, self.invoiceId)
}

func (self *stripeInvoiceDestinationUnresolvedError) Unwrap() error {
	return errStripeInvoiceDestinationUnresolved
}

// details are the payment_reconciliation_event details for support.
func (self *stripeInvoiceDestinationUnresolvedError) details() map[string]any {
	return map[string]any{
		"reason":         "destination_unresolved",
		"invoice":        self.invoiceId,
		"subscription":   self.subscriptionId,
		"customer":       self.customerId,
		"customer_email": self.customerEmail,
		"period_start":   time.Unix(self.periodStart, 0).UTC().Format(time.RFC3339),
		"period_end":     time.Unix(self.periodEnd, 0).UTC().Format(time.RFC3339),
	}
}

// Read-only input shared by real credits and reconciliation dry runs.
type stripeInvoiceCredit struct {
	networkId      server.Id
	subscriptionId string
	startTime      time.Time
	// the end of the period the invoice billed
	paidEndTime time.Time
	// the window's end: paidEndTime plus the grace of the invoice's payment
	// (stripeGraceSettings)
	endTime time.Time
	// set for a Team subscription's invoice, which never credits as Pro's
	// (team_stripe_events.go); startTime, paidEndTime and endTime are then the
	// base item's period with no grace, zero when the invoice has no base line
	team *stripeTeamInvoice
	// the subscription's trial_end, unix seconds; 0 for none
	trialEnd int64
	// the period whose unused days the invoice took off its price, for a plan
	// that changed; nil for none
	givenBack *model.ProPeriodGivenBack
}

// startingAt is the credit with its period from startTime on, where the invoice's
// window is: a card plan's first period can wait until the days paid for before it are
// over (stripeCreditInvoicePaidInTx).
func (self stripeInvoiceCredit) startingAt(startTime time.Time) *stripeInvoiceCredit {
	wait := startTime.Sub(self.startTime)
	self.startTime = startTime
	self.paidEndTime = self.paidEndTime.Add(wait)
	self.endTime = self.endTime.Add(wait)
	return &self
}

// Whether the invoice's period starts a card plan: its first invoice, the one of
// a change to another plan, or the first after days it charged nothing for, a
// free trial or days paid ahead.
func (self *stripeInvoiceCredit) startsPlan(billingReason string) bool {
	return billingReason == stripeInvoiceBillingReasonSubscriptionCreate ||
		billingReason == stripeInvoiceBillingReasonSubscriptionUpdate ||
		0 < self.trialEnd && self.trialEnd == self.startTime.Unix()
}

// Resolves the network from the subscription's network_id metadata, then the
// checkout session's client_reference_id. Nothing else names a network: the
// legacy customer-email fallback is removed (UPGRADE.md S11), because a Stripe
// customer email that matches a different account credited that account.
// A nil result means an invoice with nothing to credit: a non-subscription one,
// or the $0 one Stripe makes when the server moves the next charge
// (subscription_stripe_paid_ahead.go). It is not an unresolved destination.
func stripeResolveInvoiceCredit(
	invoiceId string,
	clientSession *session.ClientSession,
) (*stripeInvoiceCredit, error) {

	invoiceUrl := fmt.Sprintf("%s/v1/invoices/%s?expand[]=subscription&expand[]=customer", stripeApiBaseUrl, url.PathEscape(invoiceId))
	fullInvoice, err := server.HttpGetRequireStatusOk[*StripeInvoiceExpanded](
		clientSession.Ctx,
		invoiceUrl,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*StripeInvoiceExpanded],
	)
	if err != nil {
		glog.Errorf("Failed to fetch invoice details: %v", err)
		return nil, fmt.Errorf("failed to fetch invoice details: %v", err)
	}
	if fullInvoice == nil {
		return nil, errors.New("missing expanded Stripe invoice")
	}

	var subscriptionId string
	var periodStart int64
	var periodEnd int64
	var givenBack *model.ProPeriodGivenBack
	isSubscription := false

	if fullInvoice.Lines != nil {
		if len(fullInvoice.Lines.Data) > 0 {
			lineItem := fullInvoice.Lines.Data[0]
			if billed := stripeBilledLine(fullInvoice.Lines.Data); billed != nil {
				lineItem = billed
				givenBack = stripeLinesGiveBack(fullInvoice.Lines.Data)
			}

			if lineItem != nil {
				// Check if this is a subscription line item
				// if itemType, ok := lineItem["type"].(string); ok && itemType == "subscription" {
				if itemType := lineItem.Type; itemType == "subscription" {
					isSubscription = true

					if lineItem.Subscription != nil && *lineItem.Subscription != "" {
						subscriptionId = *lineItem.Subscription
					}

					// Extract period information
					if period := lineItem.Period; period != nil {
						periodStart = period.Start
						periodEnd = period.End
					}
				} else {
					glog.Infof("Line item is not a subscription type: %s", itemType)
				}
			}
		} else {
			glog.Infof("No line items found in invoice")
		}
	} else {
		glog.Infof("No lines object found in invoice")
	}

	// A Team invoice is its subscription's whatever its first line is: the
	// first line may be last period's metered item or a proration, and the
	// base item's period is read from its own line below.
	team := fullInvoice.team()
	if team && fullInvoice.Subscription != nil && fullInvoice.Subscription.ID != "" {
		isSubscription = true
		subscriptionId = fullInvoice.Subscription.ID
	}

	if !isSubscription {
		glog.Infof("Invoice is not for a subscription")
		return nil, nil
	}

	if subscriptionId == "" {
		glog.Infof("Invoice does not have a subscription in its line items")
		return nil, nil
	}

	if fullInvoice.Total == 0 && fullInvoice.BillingReason == stripeInvoiceBillingReasonSubscriptionUpdate &&
		fullInvoice.Subscription != nil && fullInvoice.Subscription.Metadata[stripeMetadataPaidAhead] != "" {
		glog.Infof("Invoice %s only moves the next charge of subscription %s", invoiceId, subscriptionId)
		return nil, nil
	}

	var networkId *server.Id

	// check subscription metadata for network id
	if fullInvoice.Subscription != nil {

		glog.Infof("checking subscription metadata for network id")

		glog.Infof("subscription metadata: %v", fullInvoice.Subscription.Metadata)

		if subNetworkId := fullInvoice.Subscription.Metadata["network_id"]; subNetworkId != "" {

			glog.Infof("found network id in subscription metadata: %s", subNetworkId)

			id, err := server.ParseId(subNetworkId)
			if err != nil {
				glog.Infof("Invalid network id format in subscription metadata: %v", err)

				// todo - we should store in the DB webhook errors table
				return nil, fmt.Errorf("failed to parse id err=%v id=%s", err, subNetworkId)

			} else {
				glog.Infof("found network id in subscription metadata: %s", id.String())
				networkId = &id
			}
		} else {
			glog.Infof("no network id in subscription metadata")
		}
	}

	if networkId == nil {

		glog.Infof("no network id in subscription metadata, checking checkout session")

		// check for client_reference_id in the checkout session: it names the
		// exact network the checkout was started from.
		networkId, err = stripeCheckoutSessionNetworkId(clientSession.Ctx, subscriptionId)
		if err != nil {
			return nil, err
		}
	}

	if networkId == nil {
		// Only complete expanded identities can prove a legacy invoice has no
		// owner. Missing expansion fields are schema failures to retry instead.
		if fullInvoice.Subscription == nil || fullInvoice.Subscription.ID != subscriptionId ||
			fullInvoice.Customer == nil || fullInvoice.Customer.Id == "" {
			return nil, errors.New("incomplete Stripe invoice destination evidence")
		}
		return nil, &stripeInvoiceDestinationUnresolvedError{
			invoiceId:      invoiceId,
			subscriptionId: subscriptionId,
			customerId:     fullInvoice.Customer.Id,
			customerEmail:  fullInvoice.Customer.Email,
			periodStart:    periodStart,
			periodEnd:      periodEnd,
		}
	}
	// in UTC, as the timestamp columns these reach hold it
	paidEndTime := time.Unix(periodEnd, 0).UTC()
	// a period that took payment keeps the manual-payment grace; a free trial
	// gets a day (subscription_stripe_grace.go)
	grace := stripeGraceSettingsFunc().periodGrace(stripeInvoiceTookPayment(fullInvoice.Status, fullInvoice.AmountPaid))
	credit := &stripeInvoiceCredit{
		networkId:      *networkId,
		subscriptionId: subscriptionId,
		startTime:      time.Unix(periodStart, 0).UTC(),
		paidEndTime:    paidEndTime,
		endTime:        paidEndTime.Add(grace),
		givenBack:      givenBack,
	}
	if fullInvoice.Subscription != nil {
		credit.trialEnd = fullInvoice.Subscription.TrialEnd
	}
	if team {
		teamInvoice, err := stripeTeamInvoiceOf(invoiceId, fullInvoice)
		if err != nil {
			return nil, err
		}
		credit.team = teamInvoice
		credit.startTime = teamInvoice.periodStart
		credit.paidEndTime = teamInvoice.periodEnd
		credit.endTime = teamInvoice.periodEnd
	}
	return credit, nil
}

// The line of the period an invoice bills, nil for none. The invoice of a plan
// that changed lists the unused days it takes off first (a proration), then the
// new period.
func stripeBilledLine(lines []*StripeLineItem) *StripeLineItem {
	for _, line := range lines {
		if line != nil && line.Type == "subscription" && !line.Proration {
			return line
		}
	}
	return nil
}

// The period whose unused days the lines take off, nil for none.
func stripeLinesGiveBack(lines []*StripeLineItem) *model.ProPeriodGivenBack {
	for _, line := range lines {
		if line != nil && line.Proration && line.Amount < 0 && line.Period != nil {
			return &model.ProPeriodGivenBack{
				Market:      model.SubscriptionMarketStripe,
				StartTime:   time.Unix(line.Period.Start, 0).UTC(),
				PaidEndTime: time.Unix(line.Period.End, 0).UTC(),
			}
		}
	}
	return nil
}

// The network named by the client_reference_id of the checkout sessions that
// started the subscription, nil when none names one. Every session must be
// listed and agree: a partial page or two different networks is an error, never
// a guess.
func stripeCheckoutSessionNetworkId(ctx context.Context, subscriptionId string) (*server.Id, error) {
	sessionsUrl := fmt.Sprintf("%s/v1/checkout/sessions?subscription=%s&limit=100", stripeApiBaseUrl, url.QueryEscape(subscriptionId))
	type checkoutSessionList struct {
		Data []*struct {
			Id                string  `json:"id"`
			ClientReferenceId *string `json:"client_reference_id"`
		} `json:"data"`
		HasMore *bool `json:"has_more"`
	}
	sessionsResp, err := server.HttpGetRequireStatusOk[*checkoutSessionList](
		ctx,
		sessionsUrl,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*checkoutSessionList],
	)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch checkout session: %v", err)
	}

	if sessionsResp == nil || sessionsResp.Data == nil || sessionsResp.HasMore == nil || *sessionsResp.HasMore {
		return nil, errors.New("incomplete Stripe checkout session destination evidence")
	}
	var networkId *server.Id
	for _, checkout := range sessionsResp.Data {
		if checkout == nil || checkout.Id == "" {
			return nil, errors.New("missing Stripe checkout session destination evidence")
		}
		if checkout.ClientReferenceId != nil && *checkout.ClientReferenceId != "" {
			id, err := server.ParseId(*checkout.ClientReferenceId)
			if err != nil {
				return nil, fmt.Errorf("invalid Stripe checkout session destination: %w", err)
			}
			if networkId != nil && *networkId != id {
				return nil, errors.New("conflicting Stripe checkout session destinations")
			}
			networkId = &id
		}
	}
	return networkId, nil
}

// The fraction of a Stripe invoice's total the server keeps out of the net
// revenue it records for a subscription period. The subscriptions dashboard's
// revenue takes the same fraction off a Stripe price
// (subscriptionMetricsStoreFeeFractions).
const stripeInvoiceFeeFraction = 0.3

// Credits through the same lifecycle and invoice ledger gate for webhook and
// reconciliation delivery. Destination reads are shared with dry-run reports.
func stripeHandleInvoicePaid(
	invoice *StripeEventInvoiceObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	return stripeHandleInvoicePaidInConn(nil, invoice, clientSession)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func stripeHandleInvoicePaidInConn(connOwner server.PgConn,
	invoice *StripeEventInvoiceObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	credit, err := stripeResolveInvoiceCredit(invoice.Id, clientSession)
	if err != nil {
		return nil, err
	}
	if credit == nil {
		return &StripeWebhookResult{}, nil
	}
	if credit.team != nil {
		// a Team invoice branches here, before the supporter credit: it writes
		// team balances and no supporter renewal
		return stripeHandleTeamInvoicePaidInConn(connOwner, invoice, credit, clientSession)
	}
	feeFraction := stripeInvoiceFeeFraction
	netRevenue := model.UsdToNanoCents((1.0 - feeFraction) * float64(invoice.Total) / 100.0)

	_, err = stripeCreditInvoicePaidInConn(connOwner,
		clientSession.Ctx,
		credit,
		invoice,
		netRevenue,
	)
	if err != nil {
		glog.Infof("Error processing invoice paid: %v", err)
		return nil, err
	}

	return &StripeWebhookResult{}, nil

}

// stripeRecordUnresolvedInvoice is the durable-record seam for paid invoices
// with no resolvable network. Replaceable only by hermetic tests (no database
// in that env). Production never mutates it.
var stripeRecordUnresolvedInvoice = model.AddPaymentReconciliationEventOnce

// stripeAcknowledgeUnresolvedInvoice answers an invoice.paid delivery whose
// invoice names no network (no subscription network_id metadata and no checkout
// client_reference_id). The payment is NOT credited to anyone. Instead it is
// recorded once as a stripe credit_unfulfillable payment_reconciliation_event
// with the Stripe identities support needs, and the delivery is acknowledged.
//
// The 2xx is load-bearing: Stripe retries a non-2xx delivery for up to 72h and
// disables an endpoint that keeps failing, which would take every crediting
// webhook down with one unresolvable legacy renewal. Only when the record
// itself cannot be written does the delivery fail, so Stripe redelivers until
// the payment is durably on file (the hourly reconciler records it as well).
func stripeAcknowledgeUnresolvedInvoice(
	ctx context.Context,
	invoice *StripeEventInvoiceObject,
	unresolved *stripeInvoiceDestinationUnresolvedError,
) (*StripeWebhookResult, error) {
	details := unresolved.details()
	details["leg"] = "webhook"
	details["amount_total"] = invoice.Total
	details["currency"] = invoice.Currency
	added, err := stripeRecordUnresolvedInvoice(ctx, &model.PaymentReconciliationEvent{
		RunId:    server.NewId(),
		Store:    model.SubscriptionMarketStripe,
		Action:   model.PaymentReconcileActionCreditUnfulfillable,
		Evidence: unresolved.invoiceId,
		Details:  details,
	})
	if err != nil {
		glog.Errorf("[sub]invoice %s: could not record unresolved destination: %s\n", unresolved.invoiceId, err)
		return nil, err
	}
	if added {
		glog.Errorf(
			"[sub]invoice %s (subscription %s, customer %s) is paid but names no network; not credited, recorded for support as credit_unfulfillable\n",
			unresolved.invoiceId,
			unresolved.subscriptionId,
			unresolved.customerId,
		)
	}
	return &StripeWebhookResult{}, nil
}

// stripeCreditInvoicePaid is the ONE place an invoice.paid turns into a credit,
// gated by the stripe_invoice ledger -- the same two-ledger shape the Apple path
// uses (apple_subscription_transaction). Stripe delivers at-least-once, and the
// 200 is only sent after commit, so a crash between commit and response
// GUARANTEES a redelivery: without this gate the renewal upsert absorbed the
// duplicate silently while AddTransferBalanceInTx inserted ANOTHER 600 GiB pro
// balance and double-counted SubsidyNetRevenue (which drives provider subsidy
// payouts).
//
// The ledger insert (ON CONFLICT DO NOTHING, rows-affected checked) and the
// credit are in the SAME tx: either both commit or neither does, and a
// concurrent duplicate delivery blocks on the ledger row and then sees zero
// rows affected. credited = false means this invoice was already credited.
//
// This form credits an invoice that took payment, whose window [startTime,
// endTime) runs the manual-payment grace past its period.
func stripeCreditInvoicePaid(
	ctx context.Context,
	networkId server.Id,
	invoiceId string,
	netRevenue model.NanoCents,
	startTime time.Time,
	endTime time.Time,
) (credited bool, returnErr error) {
	credit := &stripeInvoiceCredit{
		networkId:   networkId,
		startTime:   startTime,
		paidEndTime: endTime.Add(-stripeGraceSettingsFunc().periodGrace(true)),
		endTime:     endTime,
	}
	return stripeCreditInvoicePaidInConn(nil, ctx, credit, &StripeEventInvoiceObject{Id: invoiceId}, netRevenue)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
// invoice is the invoice as delivered; only its id is required.
func stripeCreditInvoicePaidInConn(connOwner server.PgConn,
	ctx context.Context,
	credit *stripeInvoiceCredit,
	invoice *StripeEventInvoiceObject,
	netRevenue model.NanoCents,
) (credited bool, returnErr error) {

	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		credited, returnErr = stripeCreditInvoicePaidInTx(tx, ctx, credit, invoice, netRevenue)
	}, server.TxReadCommitted)

	if returnErr != nil {
		return false, returnErr
	}

	if credited {
		// the pro balance is committed -- refresh the entitlement cache so the
		// upgrade is visible immediately rather than after ProCacheTtl
		model.UpdateProNetworkInConn(connOwner, ctx, credit.networkId)
	}

	return credited, nil
}

// The reason of a credit_withheld record: the invoice's payment was refunded
// in full, or disputed with the funds withdrawn, before its credit.
const stripeCreditWithheldReasonPaymentReversed = "payment_reversed"

// Whether the invoice's payment went back before its credit, so that nothing
// is granted. Support has the record once however many deliveries come.
func stripeWithholdReversedCreditInTx(tx server.PgTx, ctx context.Context, networkId server.Id, invoiceId string) (withheld bool) {
	reversal := model.GetStripeInvoiceReversalInTx(tx, ctx, invoiceId)
	if reversal == nil {
		return false
	}
	model.AddPaymentReconciliationEventOnceInTx(tx, ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketStripe,
		NetworkId: &networkId,
		Action:    model.PaymentReconcileActionCreditWithheld,
		Evidence:  invoiceId,
		Details: map[string]any{
			"reason":   stripeCreditWithheldReasonPaymentReversed,
			"reversal": reversal.ReversalId,
			"charge":   reversal.ChargeId,
		},
	})
	glog.Infof("[sub]invoice %s: its payment was refunded or disputed before its credit; not credited\n", invoiceId)
	return true
}

// stripeCreditInvoicePaidInTx is one attempt of the credit, in the caller's
// ReadCommitted transaction: the stripe_invoice ledger gate, then the renewal
// and the pro balance, then the sales notice of the new payment. The credit's
// window and paid period come from stripeResolveInvoiceCredit.
//
// An invoice whose payment went back before its credit is not credited: a
// refund that left none of its charge paid, or a dispute that withdrew the
// funds and was not won, that the stripe_refund ledger recorded as unmatched
// because nothing was credited yet (model.GetStripeInvoiceReversalInTx). Its
// credit is withheld and recorded once for support (credit_withheld). Before,
// the late credit (a delayed invoice.paid, or the reconciler's listing)
// granted the whole window, and nothing ended it, because the refund was
// already in the ledger. A partial refund credits: what the charge bought
// stays paid for. A refund processed after the credit commits reads the
// credit in its own transaction and ends it (stripeHandleRefundInConn).
//
// The first payment of a card plan made while the network has Pro it already
// paid for buys the days after them, so no day is paid for twice: the period
// keeps its length and waits, Stripe's next charge moves with it, and the other
// plans' renewals are turned off (subscription_stripe_paid_ahead.go). So does the
// payment of a change to another plan, but for the days of the old plan that were
// taken off its price (subscription_stripe_plan_change.go).
//
// So does a renewal whose payment failed first and that was paid after the network
// bought another plan. Before, its period ran beside the other plan's, and the
// customer lost the days that both paid for. The other plan goes on, so if it is a
// card plan its next charge is the one that moves.
func stripeCreditInvoicePaidInTx(
	tx server.PgTx,
	ctx context.Context,
	credit *stripeInvoiceCredit,
	invoice *StripeEventInvoiceObject,
	netRevenue model.NanoCents,
) (credited bool, returnErr error) {
	networkId := credit.networkId
	if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		return false, err
	}

	invoiceId := invoice.Id
	if _, ok := model.GetStripeInvoiceNetworkIdInTx(tx, ctx, invoiceId); ok {
		// a retry of an invoice that already credited -- absorb it
		glog.Infof("[sub]invoice %s already credited; ignoring redelivery\n", invoiceId)
		return false, nil
	}
	if stripeWithholdReversedCreditInTx(tx, ctx, networkId, invoiceId) {
		return false, nil
	}

	ledgerTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO stripe_invoice (invoice_id, network_id)
		VALUES ($1, $2)
		ON CONFLICT DO NOTHING
		`,
		invoiceId,
		networkId,
	))
	if ledgerTag.RowsAffected() == 0 {
		// a retry of an invoice that already credited -- absorb it
		glog.Infof("[sub]invoice %s already credited; ignoring redelivery\n", invoiceId)
		return false, nil
	}

	// the invoice's billing period; endTime runs the grace of its payment past
	// it (stripeResolveInvoiceCredit)
	startTime := credit.startTime
	startsPaidPlan := 0 < netRevenue && credit.startsPlan(invoice.BillingReason)
	paidLate := 0 < netRevenue && model.StripeInvoicePaymentFailedInTx(tx, ctx, invoiceId)
	if startsPaidPlan || paidLate {
		if credit.givenBack != nil {
			// what the period before added for those days goes with them
			model.GiveUpStoreOverlapInTx(tx, ctx, networkId, credit.givenBack, server.NowUtc())
		}
		startTime = model.PaidProCoverEndBesideInTx(tx, ctx, networkId, credit.givenBack, credit.startTime)
	}
	wait := startTime.Sub(credit.startTime)
	paidEndTime := credit.paidEndTime.Add(wait)
	endTime := credit.endTime.Add(wait)
	subscriptionRenewal := model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            endTime,
		NetRevenue:         netRevenue,
		SubscriptionMarket: model.SubscriptionMarketStripe,
		TransactionId:      invoiceId,
		PaidEndTime:        &paidEndTime,
	}

	err := model.AddSubscriptionRenewalInTx(tx, ctx, &subscriptionRenewal)
	if err != nil {
		glog.Infof("Error adding subscription renewal: %v", err)
		return false, err
	}

	// a supporter subscription -> carries the Pro entitlement; the period's
	// marker holds no data (SupporterPeriodTransferBalance)
	transferBalance := &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             startTime,
		EndTime:               endTime,
		StartBalanceByteCount: SupporterPeriodTransferBalance,
		SubsidyNetRevenue:     netRevenue,
		BalanceByteCount:      SupporterPeriodTransferBalance,
		Pro:                   true,
	}

	model.AddTransferBalanceInTx(
		ctx,
		tx,
		transferBalance,
	)
	now := server.NowUtc()
	if !startsPaidPlan && 0 < netRevenue {
		// a renewal starts where the period before it ended, also when days given
		// back or a gift year start there: the days it covers of them are added
		// after them (model/store_overlap_model.go)
		model.GiveBackStoreOverlapInTx(tx, ctx, networkId, model.SubscriptionMarketStripe, startTime, paidEndTime, now)
	}
	// the period's data: the full Pro grant for the cycle it starts
	model.GrantProCycleInTx(tx, ctx, networkId)
	taskSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	if 0 < wait {
		planInvoiceId := ""
		if paidLate {
			planInvoiceId = model.GetGoingOnTransactionInTx(tx, ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe, invoiceId, now)
		}
		scheduleMoveStripeRenewalInTx(tx, taskSession, credit, invoiceId, planInvoiceId, now)
	}
	if !startsPaidPlan {
		stripeRecordSecondSubscriptionInTx(tx, ctx, credit, invoice, now)
	} else {
		scheduleTurnOffRenewalsBesidePlanInTx(tx, taskSession, networkId, model.SubscriptionMarketStripe, now)
	}

	// the ledger row is new: this invoice is a new payment, posted once the
	// transaction commits
	addSalesPaymentNoticeInTx(tx, func() *model.SalesPaymentNotice {
		return stripeInvoiceSalesNotice(networkId, invoice, startTime, paidEndTime)
	})

	return true, nil
}

// stripeRecordSecondSubscriptionInTx records for an operator, once per invoice,
// a card subscription whose free trial starts while another one bills the network:
// the customer will pay twice. stripeNewSubscriptionRefusal refuses that when a
// checkout is made, so two checkouts opened before either was finished can both be,
// and only the credit sees the second. It runs after the credit's own rows and
// under the network's cycle lock (model.OtherSubscriptionRunsInTx), so of two
// credits at once the later one finds the earlier. Nothing is canceled here, since
// a trial paid for nothing. A paid one is not recorded: its days start after the
// other's, whose renewal is turned off (crypto_other_plan.go), as another store's
// is. A renewal, a plan switch and a window that is already over record nothing.
func stripeRecordSecondSubscriptionInTx(
	tx server.PgTx,
	ctx context.Context,
	credit *stripeInvoiceCredit,
	invoice *StripeEventInvoiceObject,
	now time.Time,
) {
	if invoice.BillingReason != stripeInvoiceBillingReasonSubscriptionCreate {
		return
	}
	if !now.Before(credit.paidEndTime) {
		return
	}
	networkId := credit.networkId
	if !model.OtherSubscriptionRunsInTx(tx, ctx, networkId, model.SubscriptionMarketStripe, invoice.Id, now) {
		return
	}
	model.AddPaymentReconciliationEventOnceInTx(tx, ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketStripe,
		NetworkId: &networkId,
		Action:    model.PaymentReconcileActionSecondSubscription,
		Evidence:  invoice.Id,
		Details: map[string]any{
			"subscription": credit.subscriptionId,
			"other_market": model.SubscriptionMarketStripe,
		},
	})
	glog.Warningf("[sub]invoice %s starts the free trial of a second card subscription; credited, and recorded for an operator\n", invoice.Id)
}

// ----- refunds / disputes (UPGRADE.md §2 S7) -----
//
// decision table (charge -> what was granted -> clawback):
//
//	a refund that leaves part of the charge paid (a partial refund)
//	    -> nothing ends: what the charge bought stays paid for. The refund is
//	       on the ledger and in the operator stream, and the refund that gives
//	       back the rest of the charge is the one that claws back
//	charge carries an invoice, invoice in the stripe_invoice ledger
//	    -> end the invoice's renewal + the pro balance it granted
//	       (EndReconciledEntitlementForTransactions, market=stripe scoped to
//	       that invoice -- the same shape the reconciler's end repair uses)
//	    -> a Team's: the period or the added seats that it paid for, and the
//	       compute credit it billed (team_stripe_refund.go)
//	charge carries an invoice we never credited        -> refund_unmatched event
//	    (the invoice's credit, if it comes later, is withheld unless the
//	    refund was partial: stripeCreditInvoicePaidInTx)
//	no invoice: charge -> checkout session -> the balance-code ledger
//	    (purchase_event_id = session id / session id per line)
//	    unredeemed code -> void it (cancel_time); redeemed -> end the granted
//	    transfer_balance
//	no invoice and no checkout session / no codes      -> refund_unmatched event
//	a dispute closed as won                            -> the window its clawback
//	                                                      cut comes back, or the
//	                                                      codes and balances it
//	                                                      took
//	                                                      (stripeHandleDisputeClosed)
//
// A refund is delivered via BOTH charge.refunded and refund.created, so the
// clawback is gated on the refund id in the stripe_refund ledger, inside the
// same tx: one clawback and one operator event per refund, however many times
// and through whichever event types it arrives. Disputes are keyed by the
// dispute id with their own action label.

type stripeCheckoutSessionList struct {
	Data []*struct {
		Id string `json:"id"`
	} `json:"data"`
}

// stripeFetchCharge reads a charge back from the API -- refund.created and
// dispute events only carry the charge id, and the clawback needs the
// charge's invoice / payment_intent to find what it bought.
func stripeFetchCharge(ctx context.Context, chargeId string) (*StripeEventChargeObject, error) {
	url := fmt.Sprintf("%s/v1/charges/%s", stripeApiBaseUrl, chargeId)
	return server.HttpGetRequireStatusOk[*StripeEventChargeObject](
		ctx,
		url,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*StripeEventChargeObject],
	)
}

// stripeFetchDispute reads a dispute back from the API, with its status now:
// the won-dispute pass reads each clawed-back dispute's close this way
// (payment_reconcile_stripe_dispute_won.go). Read-only.
func stripeFetchDispute(ctx context.Context, disputeId string) (*StripeEventDisputeObject, error) {
	disputeUrl := fmt.Sprintf("%s/v1/disputes/%s", stripeApiBaseUrl, url.PathEscape(disputeId))
	return server.HttpGetRequireStatusOk[*StripeEventDisputeObject](
		ctx,
		disputeUrl,
		stripeAuthHeader,
		server.ResponseJsonObject[*StripeEventDisputeObject],
	)
}

// stripeCheckoutSessionIdForPaymentIntent is the checkout session a
// single-charge purchase was paid through, "" when none is (a subscription's
// invoice is not a session's).
func stripeCheckoutSessionIdForPaymentIntent(ctx context.Context, paymentIntentId string) (string, error) {
	url := fmt.Sprintf("%s/v1/checkout/sessions?payment_intent=%s", stripeApiBaseUrl, paymentIntentId)
	sessions, err := server.HttpGetRequireStatusOk[*stripeCheckoutSessionList](
		ctx,
		url,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*stripeCheckoutSessionList],
	)
	if err != nil {
		return "", fmt.Errorf("failed to fetch checkout session for payment intent %s: %v", paymentIntentId, err)
	}
	if 0 < len(sessions.Data) {
		return sessions.Data[0].Id, nil
	}
	return "", nil
}

func stripeHandleChargeRefunded(
	charge *StripeEventChargeObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if charge.neverCaptured() {
		// a released authorization: nothing was paid, so nothing ends
		glog.Infof("[sub]charge.refunded %s: an authorization released, never captured; nothing to claw back\n", charge.Id)
		return &StripeWebhookResult{}, nil
	}
	refunds := []*StripeEventRefundObject{}
	if charge.Refunds != nil && 0 < len(charge.Refunds.Data) {
		refunds = charge.Refunds.Data
	} else {
		// newer API versions omit the embedded refund list from the event
		url := fmt.Sprintf("%s/v1/refunds?charge=%s&limit=100", stripeApiBaseUrl, charge.Id)
		refundList, err := server.HttpGetRequireStatusOk[*StripeEventChargeRefundList](
			clientSession.Ctx,
			url,
			func(header http.Header) {
				header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
			},
			server.ResponseJsonObject[*StripeEventChargeRefundList],
		)
		if err != nil {
			// store API failure: non-2xx so Stripe redelivers
			return nil, fmt.Errorf("failed to list refunds for charge %s: %v", charge.Id, err)
		}
		refunds = refundList.Data
	}
	if len(refunds) == 0 {
		// a refunded charge with no listable refund objects: still claw back
		// exactly once, keyed on the charge itself
		refunds = []*StripeEventRefundObject{{
			Id:     "charge/" + charge.Id,
			Charge: charge.Id,
			Amount: charge.AmountRefunded,
		}}
	}

	for _, refund := range refunds {
		if err := stripeHandleRefund(
			clientSession,
			refund.Id,
			charge.Id,
			charge.Invoice,
			charge.PaymentIntent,
			model.PaymentReconcileActionRefunded,
			"charge.refunded",
			refund.Amount,
			charge.keepsPaidAmount(refund.Amount),
		); err != nil {
			return nil, err
		}
	}
	return &StripeWebhookResult{}, nil
}

func stripeHandleRefundCreated(
	refund *StripeEventRefundObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if refund.Id == "" || refund.Charge == "" {
		glog.Infof("[sub]refund.created with no refund/charge id; ignoring\n")
		return &StripeWebhookResult{}, nil
	}
	charge, err := stripeFetchCharge(clientSession.Ctx, refund.Charge)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch charge %s: %v", refund.Charge, err)
	}
	if charge.neverCaptured() {
		// a released authorization: nothing was paid, so nothing ends
		glog.Infof("[sub]refund.created %s (charge %s): an authorization released, never captured; nothing to claw back\n", refund.Id, charge.Id)
		return &StripeWebhookResult{}, nil
	}
	if err := stripeHandleRefund(
		clientSession,
		refund.Id,
		charge.Id,
		charge.Invoice,
		charge.PaymentIntent,
		model.PaymentReconcileActionRefunded,
		"refund.created",
		refund.Amount,
		charge.keepsPaidAmount(refund.Amount),
	); err != nil {
		return nil, err
	}
	return &StripeWebhookResult{}, nil
}

// Claws back what a dispute's charge bought, once the funds have left. An inquiry (status warning_*) takes no money and may close with
// nothing more, so it ends nothing; if it becomes a dispute,
// charge.dispute.funds_withdrawn arrives then. The stripe_refund ledger, keyed on
// the dispute id, makes the two events of an ordinary dispute one clawback.
func stripeHandleDisputeFunds(
	dispute *StripeEventDisputeObject,
	eventType string,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if dispute.Id == "" || dispute.Charge == "" {
		glog.Infof("[sub]%s with no dispute/charge id; ignoring\n", eventType)
		return &StripeWebhookResult{}, nil
	}
	if strings.HasPrefix(dispute.Status, stripeDisputeStatusInquiryPrefix) {
		glog.Infof("[sub]%s: inquiry %s (%s) took no funds; nothing ends\n", eventType, dispute.Id, dispute.Status)
		return &StripeWebhookResult{}, nil
	}
	charge, err := stripeFetchCharge(clientSession.Ctx, dispute.Charge)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch charge %s: %v", dispute.Charge, err)
	}
	if err := stripeHandleRefund(
		clientSession,
		dispute.Id,
		charge.Id,
		charge.Invoice,
		charge.PaymentIntent,
		model.PaymentReconcileActionDisputed,
		eventType,
		dispute.Amount,
		false,
	); err != nil {
		return nil, err
	}
	return &StripeWebhookResult{}, nil
}

// Gives a network back the paid window a dispute cut, when the dispute is won:
// Stripe returned the money, so the purchase is paid again. A lost dispute's
// clawback stands, and an inquiry that closed took no
// money. One delivery restores, gated by the stripe_refund ledger, and every
// restoration or reason not to is one operator event.
//
// The window comes back only when all of these hold; otherwise the event says
// which did not, for support:
//   - the dispute's own clawback ended it (its disputed event says so). A window
//     cut for another reason stays cut.
//   - the charge is not refunded in full.
//   - the paid period, with its manual-payment grace while Stripe bills the
//     subscription, is still running, or waits for its start behind days paid for
//     before.
//
// A period that was cut before its paid end and is over by now gets no window back. The
// time from the cut to its paid end is added after everything the network has paid
// for instead (model.GiveBackEndedStorePeriodInTx). So is that of one whose customer
// bought a card plan again since.
//
// The subscription can be over: the server cancels it with a chargeback that
// ends the plan (stripe_refund_cancel.go), and a won one doesn't renew it. The
// time paid for comes back all the same, and the hourly reconcile leaves such a
// window to the end of its paid period (model.StripePaymentWonBackInConn).
//
// A Team's payment gives back its period or its added seats by the record its
// dispute's event keeps, to the end of the paid period, too
// (model.RestoreTeamCardPaymentInTx).
//
// The renewal and its Pro balance get the end the invoice's credit computes. A
// balance retention already removed has a zero-byte Pro marker in its place
// (RepairReconciledProEntitlement), and data comes with the monthly Pro grant,
// which the open renewal earns. No revenue and no bytes are minted.
//
// A data pack (a checkout's charge, with no invoice) gets back exactly what
// the dispute's clawback took, which its disputed event recorded
// (model.RestoreBalanceCodeClawbackInTx, owner 2026-12-10: "Restore
// automatically"): each code it voided is live again, and each balance it
// ended gets its end back, or is made again with what it held when balance
// retention removed it, unless the charge is refunded in full. A dispute
// whose clawback recorded nothing (it found no codes, or it ran before the
// record was kept) restores nothing, and its event says so. A data pack the
// dispute kept from its fulfilment (its funds were withdrawn before it was
// fulfilled) is fulfilled now (stripeFulfillWonDisputeCheckout).
func stripeHandleDisputeClosed(
	dispute *StripeEventDisputeObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if dispute.Id == "" || dispute.Charge == "" {
		glog.Infof("[sub]charge.dispute.closed with no dispute/charge id; ignoring\n")
		return &StripeWebhookResult{}, nil
	}
	ctx := clientSession.Ctx
	if dispute.Status == stripeDisputeStatusLost {
		// a gift order's lost dispute ends its redeemed years and refunds the
		// order (gift_refund_controller.go); any other lost dispute's clawback
		// stands as it is
		paymentIntentId := dispute.PaymentIntent
		if paymentIntentId == "" {
			// an older payload: the charge names it
			charge, err := stripeFetchCharge(ctx, dispute.Charge)
			if err != nil {
				return nil, fmt.Errorf("failed to fetch charge %s: %v", dispute.Charge, err)
			}
			if charge.Invoice != "" {
				return &StripeWebhookResult{}, nil
			}
			paymentIntentId = charge.PaymentIntent
		}
		if giftOrderId, err := stripeGiftOrderIdForPaymentIntent(ctx, paymentIntentId); err != nil {
			return nil, err
		} else if giftOrderId != nil {
			return stripeHandleGiftDisputeClosed(dispute, dispute.Charge, *giftOrderId, clientSession)
		}
		return &StripeWebhookResult{}, nil
	}
	if dispute.Status != stripeDisputeStatusWon {
		return &StripeWebhookResult{}, nil
	}
	if _, err := stripeRestoreWonDisputeInConn(nil, clientSession, dispute, stripeDisputeWonWebhookAudit); err != nil {
		return nil, err
	}
	return &StripeWebhookResult{}, nil
}

// Who found a won dispute's close: the source label of
// urnetwork_payment_reconcile_dispute_won_total and the source detail of the
// dispute_won event.
const (
	// charge.dispute.closed
	stripeDisputeWonSourceWebhook = "webhook"
	// the payment reconciliation's won-dispute pass, which read the close
	// from Stripe because its webhook was missed
	// (payment_reconcile_stripe_dispute_won.go)
	stripeDisputeWonSourceReconcile = "reconcile"
)

// The path a won close was found on, and the audit its records join.
type stripeDisputeWonAudit struct {
	// stripeDisputeWonSourceWebhook or stripeDisputeWonSourceReconcile
	source string
	// the reconcile run the records join; zero for a fresh provenance id, as
	// the webhook's records have
	runId server.Id
	// the details' leg of a gift order's fulfilment: "webhook", or the
	// reconciler's leg
	leg string
}

// The webhook's audit: a fresh provenance id per record.
var stripeDisputeWonWebhookAudit = stripeDisputeWonAudit{
	source: stripeDisputeWonSourceWebhook,
	leg:    "webhook",
}

// What one won close did (stripeRestoreWonDisputeInConn).
type stripeDisputeWonOutcome struct {
	// the won close's ledger key (won/<dispute>) was new: this call processed
	// the close. false when it was processed before.
	handled bool
	// what the dispute's clawback took came back, in part or whole
	restored bool
	// why nothing came back, when nothing did
	reason string
}

// stripeRestoreWonDisputeInConn is charge.dispute.closed with the status won,
// for the webhook (connOwner nil) and for the payment reconciliation's
// won-dispute pass on the run's one session: it gives back what the dispute's
// clawback took (stripeHandleDisputeClosed), once per dispute however many
// times and on whichever path the close is found, gated by the won close's
// ledger key. The audit names the path in the dispute_won event's details
// (source) and in urnetwork_payment_reconcile_dispute_won_total. An error is
// a failure a retry can change: a store read, or a write refused, which wrote
// nothing.
//
// A data pack the dispute kept from its fulfilment is fulfilled only on the
// webhook's path (stripeFulfillWonDisputeCheckout), which takes connections of
// its own. The won-dispute pass reads only disputes whose clawback took the
// checkout's codes, so its checkout was fulfilled.
func stripeRestoreWonDisputeInConn(
	connOwner server.PgConn,
	clientSession *session.ClientSession,
	dispute *StripeEventDisputeObject,
	audit stripeDisputeWonAudit,
) (*stripeDisputeWonOutcome, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()

	// the store API reads, before the tx
	charge, err := stripeFetchCharge(ctx, dispute.Charge)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch charge %s: %v", dispute.Charge, err)
	}
	// a charge with no invoice was paid through a checkout session: a gift
	// order's or a data pack's
	checkoutSessionId := ""
	if charge.Invoice == "" && charge.PaymentIntent != "" {
		checkoutSessionId, err = stripeCheckoutSessionIdForPaymentIntent(ctx, charge.PaymentIntent)
		if err != nil {
			return nil, err
		}
		// a gift order's won dispute restores exactly what the dispute voided
		// (gift_refund_controller.go)
		if giftOrderId := model.GetGiftOrderIdForStripeSessionInConn(connOwner, ctx, checkoutSessionId); giftOrderId != nil {
			return stripeHandleGiftDisputeClosedInConn(connOwner, dispute, charge.Id, *giftOrderId, clientSession, audit)
		}
		if checkoutSessionId == "" {
			// a charge of an API version that names no invoice
			if charge.Invoice, err = stripeInvoiceIdForPaymentIntent(ctx, charge.PaymentIntent); err != nil {
				return nil, err
			}
		}
	}
	if _, own := computeStripeOwnNetworkInConn(connOwner, ctx, charge.PaymentIntent, charge.Invoice); own {
		// a person's own compute credit, which waits for a review (compute_stripe_reversal.go)
		handled := computeStripeProcess().disputeWonInConn(connOwner, ctx, dispute.Id, charge.Id, audit)
		return &stripeDisputeWonOutcome{handled: handled, reason: stripeDisputeReasonComputeReview}, nil
	}
	details := map[string]any{
		"charge":     charge.Id,
		"event_type": "charge.dispute.closed",
		"source":     audit.source,
	}
	reason := ""
	var credit *stripeInvoiceCredit
	// whether Stripe still bills the subscription
	billing := false
	teamSubscription := &model.TeamCardSubscription{}
	switch {
	case charge.Invoice == "" && checkoutSessionId == "":
		// paid through nothing this server sold
		reason = "not_a_subscription_invoice"
	case 0 < charge.Amount && charge.Amount <= charge.AmountRefunded:
		reason = "charge_refunded"
	case charge.Invoice == "":
		// a data pack: the dispute's clawback kept what it took, and exactly
		// that comes back
		details["checkout_session"] = checkoutSessionId
	default:
		details["invoice"] = charge.Invoice
		credit, err = stripeResolveInvoiceCredit(charge.Invoice, clientSession)
		if errors.Is(err, errStripeInvoiceDestinationUnresolved) {
			reason = "destination_unresolved"
			break
		}
		if err != nil {
			return nil, err
		}
		if credit == nil {
			reason = "not_a_subscription_invoice"
			break
		}
		sub, err := stripeSubscriptionFromInvoice(ctx, charge.Invoice)
		if err != nil {
			return nil, err
		}
		details["subscription_status"] = sub.Status
		billing = stripeSubscriptionBilling(sub.Status)
		if credit.team != nil {
			teamSubscription.Ended = stripeSubscriptionTerminal(sub.Status)
			teamSubscription.Renews = !sub.CancelAtPeriodEnd
		}
	}

	handled := false
	var restored *model.ReconcileSubscriptionRenewal
	teamRestored := false
	added := time.Duration(0)
	proRepaid := false
	var codesRestored *model.BalanceCodeClawbackRestoration
	var eventNetworkId *server.Id
	if credit != nil {
		eventNetworkId = &credit.networkId
	}
	// the dispute id alone is the key of its clawback
	ledgerId := model.StripeRefundLedgerDisputeWonPrefix + dispute.Id
	outcome := &stripeDisputeWonOutcome{}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		handled = false
		restored = nil
		teamRestored = false
		added = 0
		proRepaid = false
		codesRestored = nil
		outcome = &stripeDisputeWonOutcome{}
		// after a clawback in flight, so what it took is read below
		// (model.LockStripeDisputeInTx)
		model.LockStripeDisputeInTx(tx, ctx, dispute.Id)
		ledgerTag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO stripe_refund (refund_id, charge_id, network_id, action)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING
			`,
			ledgerId,
			charge.Id,
			eventNetworkId,
			model.PaymentReconcileActionDisputeWon,
		))
		if ledgerTag.RowsAffected() == 0 {
			glog.Infof("[sub]won dispute %s already processed; ignoring redelivery\n", dispute.Id)
			return
		}
		handled = true

		attemptReason := reason
		credit := credit
		disputeEnded := credit != nil && model.DisputeEndedEntitlementInTx(tx, ctx, dispute.Id)
		if credit != nil && credit.team == nil {
			if term := model.GetProTermInTx(tx, ctx, credit.networkId, model.SubscriptionMarketStripe, charge.Invoice); term != nil {
				credit = credit.startingAt(term.StartTime)
			}
			if disputeEnded {
				added = model.GiveBackEndedStorePeriodInTx(tx, ctx, credit.networkId, model.SubscriptionMarketStripe, charge.Invoice, credit.paidEndTime, now)
			}
		}
		switch {
		case attemptReason != "" || 0 < added:
		case charge.Invoice == "":
			// a data pack: the codes the clawback voided are live again, and
			// the balances it ended get their ends back, under one ownership
			// admission (model.RestoreBalanceCodeClawbackInTx)
			if clawback := model.GetDisputeBalanceCodeClawbackInTx(tx, ctx, dispute.Id); clawback == nil {
				attemptReason = "dispute_ended_nothing"
			} else {
				codesRestored = model.RestoreBalanceCodeClawbackInTx(tx, ctx, clawback, now)
				if !codesRestored.Restored() {
					attemptReason = "nothing_to_restore"
				}
			}
		case credit.team != nil:
			attemptReason = "dispute_ended_nothing"
			var end *model.TeamCardPaymentEnd
			if disputeEnded {
				end = model.GetDisputeTeamCardPaymentEndInTx(ctx, tx, dispute.Id)
			}
			if end != nil {
				subscription := *teamSubscription
				if end.Cancels {
					// canceled with the chargeback, whether Stripe has confirmed it yet or not
					subscription.Ended = true
				}
				_, teamReason, restoreErr := model.RestoreTeamCardPaymentInTx(ctx, tx, charge.Invoice, end, &subscription, stripeDunningNow())
				switch {
				case errors.Is(restoreErr, model.ErrPaymentNetworkNotFound):
					attemptReason = "network_deleted"
				case restoreErr != nil:
					server.Raise(restoreErr)
				default:
					attemptReason = teamReason
					teamRestored = teamReason == ""
				}
			}
		case !now.Before(credit.endTime) || !billing && !now.Before(credit.paidEndTime):
			attemptReason = "paid_period_over"
		case !disputeEnded:
			attemptReason = "dispute_ended_nothing"
		default:
			var restoreErr error
			restored, restoreErr = model.RestoreDisputedStripeEntitlementInTx(
				tx,
				ctx,
				credit.networkId,
				charge.Invoice,
				credit.startTime.UTC(),
				credit.paidEndTime.UTC(),
				credit.endTime.UTC(),
				now,
			)
			switch {
			case errors.Is(restoreErr, model.ErrPaymentNetworkNotFound):
				attemptReason = "network_deleted"
			case restoreErr != nil:
				server.Raise(restoreErr)
			case restored == nil:
				attemptReason = "window_not_found"
			}
		}
		if credit != nil && credit.team == nil {
			// a dispute that found the window ended already took the Pro days after a Team all the same
			proRepaid = model.RepayProPaymentInTx(tx, ctx, credit.networkId, model.SubscriptionMarketStripe, charge.Invoice, now)
		}
		if credit != nil && credit.team == nil && !now.Before(credit.paidEndTime) {
			// the dispute took back the days given back for the period too, and those
			// are after it: they come again though no window does, whatever became of
			// the subscription since
			added += model.GiveBackStoreOverlapAgainInTx(tx, ctx, credit.networkId, model.SubscriptionMarketStripe, charge.Invoice, now)
		}
		if 0 < added {
			attemptReason = ""
		}

		eventDetails := map[string]any{"restored": restored != nil || teamRestored || 0 < added}
		if 0 < added {
			eventDetails["added_days"] = math.Round(added.Hours()/24*100) / 100
		}
		for key, value := range details {
			eventDetails[key] = value
		}
		wonNetworkId := eventNetworkId
		if codesRestored != nil {
			eventDetails["restored"] = codesRestored.Restored()
			eventDetails["restored_codes"] = len(codesRestored.CodeIds)
			eventDetails["restored_balances"] = len(codesRestored.BalanceIds)
			eventDetails["remade_balances"] = len(codesRestored.RemadeBalanceIds)
			if wonNetworkId == nil && 0 < len(codesRestored.NetworkIds) {
				wonNetworkId = &codesRestored.NetworkIds[0]
			}
		}
		if attemptReason != "" {
			eventDetails["reason"] = attemptReason
		}
		runId := audit.runId
		if runId == (server.Id{}) {
			runId = server.NewId()
		}
		if eventErr := model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
			RunId:     runId,
			Store:     model.SubscriptionMarketStripe,
			NetworkId: wonNetworkId,
			Action:    model.PaymentReconcileActionDisputeWon,
			Evidence:  dispute.Id,
			Details:   eventDetails,
		}); eventErr != nil {
			// the event commits with the restore or neither does; Stripe retries
			server.Raise(eventErr)
		}
		outcome.handled = true
		outcome.restored = eventDetails["restored"] == true
		outcome.reason = attemptReason
	}, server.TxReadCommitted, server.OptNoRetry())

	if handled {
		countStripeDisputeWon(audit.source, outcome.restored)
	}
	if handled && credit != nil && stripeInvoiceBilledComputeInConn(connOwner, ctx, credit.networkId, charge.Invoice) {
		// the compute credit the chargeback reversed waits for a person's review
		computeStripeProcess().disputeWon()
	}
	if handled && teamRestored {
		model.UpdateProNetworkInConn(connOwner, ctx, credit.networkId)
		clearSubscriptionDetailsCached(ctx, credit.networkId)
		glog.Infof("[sub][team]won dispute %s (charge %s, found by the %s): restored invoice %s\n", dispute.Id, charge.Id, audit.source, charge.Invoice)
	}
	if handled && codesRestored != nil {
		// a restored balance may carry Pro (a data code's balance from before
		// data codes stopped granting it)
		for _, networkId := range codesRestored.NetworkIds {
			model.UpdateProNetworkInConn(connOwner, ctx, networkId)
		}
		glog.Infof(
			"[sub]won dispute %s (charge %s, found by the %s): restored %d codes and %d balances (%d made again) of checkout %s\n",
			dispute.Id, charge.Id, audit.source, len(codesRestored.CodeIds), len(codesRestored.BalanceIds), len(codesRestored.RemadeBalanceIds), checkoutSessionId,
		)
	}
	if handled && restored != nil {
		// a balance retention removed has no row to reopen; the marker's own
		// checks make this a no-op when the balance came back with the window
		if _, err := model.RepairReconciledProEntitlementInConn(connOwner, ctx, model.SubscriptionMarketStripe, restored, server.NowUtc(), false); err != nil {
			glog.Errorf("[sub]won dispute %s: could not repair the Pro marker: %v\n", dispute.Id, err)
		}
		model.UpdateProNetworkInConn(connOwner, ctx, restored.NetworkId)
		glog.Infof("[sub]won dispute %s (charge %s, found by the %s): restored invoice %s\n", dispute.Id, charge.Id, audit.source, charge.Invoice)
	}
	if handled && 0 < added {
		model.UpdateProNetworkInConn(connOwner, ctx, credit.networkId)
		glog.Infof("[sub]won dispute %s (charge %s, found by the %s): added %s for invoice %s\n", dispute.Id, charge.Id, audit.source, added, charge.Invoice)
	} else if handled && proRepaid {
		model.UpdateProNetworkInConn(connOwner, ctx, credit.networkId)
	}
	if charge.Invoice == "" && reason == "" && connOwner == nil {
		// a data pack the dispute kept from its fulfilment (its funds were
		// withdrawn first: stripeCheckoutFulfilmentWaiting) is fulfilled now.
		// Every delivery tries, so a failure is answered non-2xx and the next
		// delivery fulfils it.
		if err := stripeFulfillWonDisputeCheckout(clientSession, checkoutSessionId); err != nil {
			glog.Errorf("[sub]won dispute %s (charge %s): could not fulfil checkout %s: %s\n", dispute.Id, charge.Id, checkoutSessionId, err)
			return nil, err
		}
	}
	return outcome, nil
}

// Fulfils a data pack checkout that a dispute kept from its fulfilment (the
// dispute withdrew the charge's funds before the checkout was fulfilled:
// stripeCheckoutFulfilmentWaiting), once the dispute is won. The session is
// read from Stripe and fulfilled as checkout.session.completed fulfils it,
// its charge judged again. A checkout that has its codes, or that is not
// complete, is left as it is.
func stripeFulfillWonDisputeCheckout(clientSession *session.ClientSession, sessionId string) error {
	ctx := clientSession.Ctx
	if _, err := model.GetBalanceCodeIdForPurchaseEventId(ctx, stripeCheckoutPurchaseEventId(sessionId, 0)); err == nil {
		// fulfilled before the dispute, or by an earlier delivery of its close
		return nil
	}
	checkoutSession, found, err := stripeReconcileFetchCheckoutSession(ctx, sessionId)
	if err != nil {
		return err
	}
	if !found || checkoutSession.Status != "complete" {
		glog.Infof("[sub]checkout %s of a won dispute is not complete (found %t): nothing to fulfil\n", sessionId, found)
		return nil
	}
	fulfilment, err := stripeFulfillCheckoutSession(checkoutSession.completedObject(), clientSession)
	if err != nil {
		return err
	}
	glog.Infof("[sub]checkout %s of a won dispute, never fulfilled before: %s\n", sessionId, fulfilment)
	return nil
}

// The reason of a dispute's disputed event when its won close was processed
// before its funds were reported withdrawn: nothing was clawed back
// (stripeHandleRefundInConn).
const stripeDisputeReasonWonFirst = "dispute_won_first"

// stripeDisputeClawbackFault, when set, runs inside a dispute's clawback
// transaction once its writes are made, before it commits, with the dispute
// id. Set only by tests, to deliver the dispute's close while the clawback is
// in flight; production never sets it.
var stripeDisputeClawbackFault func(disputeId string)

// stripeHandleRefund is the ONE place a Stripe refund or dispute turns into a
// clawback, gated by the stripe_refund ledger keyed on refundId (the refund
// or dispute id). The ledger insert, the clawback, and the operator event
// commit in the SAME tx: either the refund is fully processed or Stripe
// retries it. Where the charge cannot be mapped to anything we granted, a
// refund_unmatched event is recorded for the operator instead of guessing --
// and the handler still answers 200, since a retry cannot do better.
// keepsPaidAmount: the charge keeps part of its money, so nothing is clawed back.
func stripeHandleRefund(
	clientSession *session.ClientSession,
	refundId string,
	chargeId string,
	invoiceId string,
	paymentIntentId string,
	action string,
	eventType string,
	amount int,
	keepsPaidAmount bool,
) error {
	_, _, err := stripeHandleRefundInConn(
		nil,
		clientSession,
		refundId,
		chargeId,
		invoiceId,
		paymentIntentId,
		action,
		eventType,
		amount,
		keepsPaidAmount,
	)
	return err
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition
// boundary. The payment reconciliation's refund leg calls it on the run's one
// session (payment_reconcile_stripe_refunds.go), which is why the onboarding
// refund outcome, an analytics event written on a connection of its own, is
// recorded only from the webhook (connOwner nil). handled is false when the
// stripe_refund ledger already held refundId: nothing was done again.
// endedNetworkIds are the networks whose paid window or balance it ended.
//
// Whether an invoice's charge bought a credited window is read in the
// clawback's transaction: a credit that committed before it is ended here,
// and one that comes after finds this refund in the ledger and is withheld
// (stripeCreditInvoicePaidInTx). Before, the ledger was read before the
// transaction, so a credit that committed in between was neither ended nor
// withheld. A credit whose transaction overlaps the clawback's can still miss
// it, and be missed by it: the two are not locked against each other, since
// a payment writer that finds its resource busy refuses and is retried rather
// than wait inside its transaction (the transfer balance ownership).
//
// A dispute's clawback and its close are locked against each other
// (model.LockStripeDisputeInTx): a close is rare and short, and one that
// missed a clawback in flight would leave it standing for good, since its
// won key ends the dispute for every later path.
func stripeHandleRefundInConn(
	connOwner server.PgConn,
	clientSession *session.ClientSession,
	refundId string,
	chargeId string,
	invoiceId string,
	paymentIntentId string,
	action string,
	eventType string,
	amount int,
	keepsPaidAmount bool,
) (handled bool, endedNetworkIds []server.Id, returnErr error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()

	// resolve what the charge bought BEFORE the clawback tx (store API reads);
	// an invoice's credit is read in the tx
	var ledgerNetworkId *server.Id
	stripeSessionId := ""
	if invoiceId == "" && paymentIntentId != "" {
		// a single-charge (data pack) purchase: the checkout session id keys
		// the balance-code ledger
		sessionId, err := stripeCheckoutSessionIdForPaymentIntent(ctx, paymentIntentId)
		if err != nil {
			return false, nil, err
		}
		stripeSessionId = sessionId
		if sessionId == "" {
			// a charge of an API version that names no invoice
			if invoiceId, err = stripeInvoiceIdForPaymentIntent(ctx, paymentIntentId); err != nil {
				return false, nil, err
			}
		}
	}
	var teamPayment *model.TeamCardPayment
	if invoiceId != "" && !keepsPaidAmount {
		payment, err := stripeReversedTeamPaymentInConn(connOwner, clientSession, refundId, invoiceId)
		if err != nil {
			return false, nil, err
		}
		teamPayment = payment
		if connOwner == nil {
			// the compute credit the invoice billed, before the ledger below has the reversal, so a
			// failure is delivered again
			if err := computeStripeProcess().invoiceReversed(ctx, refundId, invoiceId, chargeId, action == model.PaymentReconcileActionDisputed); err != nil {
				return false, nil, err
			}
		}
	}
	// a gift order's checkout: its refunds and disputes follow the gift's own
	// rules, never the data pack clawback (gift_refund_controller.go)
	var giftOrderId *server.Id
	if stripeSessionId != "" {
		giftOrderId = model.GetGiftOrderIdForStripeSessionInConn(connOwner, ctx, stripeSessionId)
	}

	eventAction := action
	eventNetworkId := ledgerNetworkId
	details := map[string]any{
		"charge":     chargeId,
		"event_type": eventType,
	}
	if 0 < amount {
		details["amount"] = amount
	}
	if keepsPaidAmount {
		details["partial"] = true
	}
	endedNetworkIds = []server.Id{}

	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		if action == model.PaymentReconcileActionDisputed {
			// a dispute's clawback and its close one at a time, so each sees
			// the other (model.LockStripeDisputeInTx)
			model.LockStripeDisputeInTx(tx, ctx, refundId)
		}
		if invoiceId != "" {
			// what the invoice credited, as of this transaction
			if networkId, ok := model.GetStripeInvoiceNetworkIdInTx(tx, ctx, invoiceId); ok {
				ledgerNetworkId = &networkId
				eventNetworkId = ledgerNetworkId
			}
		}
		ledgerTag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO stripe_refund (refund_id, charge_id)
			VALUES ($1, $2)
			ON CONFLICT DO NOTHING
			`,
			refundId,
			chargeId,
		))
		if ledgerTag.RowsAffected() == 0 {
			// the same refund via the other event type (or a redelivery) --
			// exactly one clawback
			glog.Infof("[sub]refund %s already processed; ignoring redelivery\n", refundId)
			return
		}
		handled = true

		if action == model.PaymentReconcileActionDisputed && model.StripeDisputeWonInTx(tx, ctx, refundId) {
			// the dispute's won close was processed first: Stripe does not
			// order its deliveries, an operator can resend an old event, and
			// the reconcile's listing reads a dispute before it claws back. The
			// money is ours and the dispute is over, so nothing is clawed back:
			// nothing would give it back, since the won close is processed
			details["reason"] = stripeDisputeReasonWonFirst
			details["ended"] = false
			if invoiceId != "" {
				details["invoice"] = invoiceId
			} else if stripeSessionId != "" {
				details["checkout_session"] = stripeSessionId
			}
		} else if invoiceId != "" {
			details["invoice"] = invoiceId
			if ledgerNetworkId != nil && keepsPaidAmount {
				details["ended"] = false
			} else if team, teamNetworkIds := stripeEndTeamPaymentInTx(ctx, tx, invoiceId, teamPayment, details); team {
				endedNetworkIds = teamNetworkIds
			} else if ledgerNetworkId != nil {
				// a subscription invoice we credited: end its renewal and the
				// pro balance it granted
				endedNetworkIds = model.EndReconciledEntitlementForTransactionsInTx(
					tx,
					ctx,
					model.SubscriptionMarketStripe,
					[]string{invoiceId},
					now,
				)
				// a period that is over has nothing left to end, but the days
				// given back for it can still wait
				endedNetworkIds = append(endedNetworkIds, model.RevokeStoreOverlapInTx(tx, ctx, model.SubscriptionMarketStripe, invoiceId, now)...)
				details["ended"] = 0 < len(endedNetworkIds)
				for _, networkId := range endedNetworkIds {
					if reversed, standingInvoiceIds := model.StripeProPaymentReversedInTx(ctx, tx, networkId, invoiceId, now); reversed {
						scheduleCancelRefundedStripeSubscriptionInTx(ctx, tx, networkId, invoiceId, standingInvoiceIds)
						break
					}
				}
			} else {
				// the invoice never credited here -- nothing was granted,
				// nothing to claw back. A credit that comes later reads this
				// refund and is withheld unless it was partial
				// (stripeCreditInvoicePaidInTx)
				eventAction = model.PaymentReconcileActionRefundUnmatched
				details["reason"] = model.StripeRefundReasonInvoiceNotCredited
			}
		} else if stripeSessionId != "" && giftOrderId != nil {
			// a gift order's charge: a refund voids its unredeemed codes by the
			// amount refunded, partial or not, and a dispute every unredeemed
			// one; neither ends a redeemed code's year
			details["checkout_session"] = stripeSessionId
			eventAction = stripeGiftRefundInTx(tx, ctx, *giftOrderId, refundId, action, amount, details, now)
		} else if stripeSessionId != "" {
			details["checkout_session"] = stripeSessionId
			if !keepsPaidAmount {
				found, clawback, clawedNetworkIds := model.ClawbackBalanceCodesForPurchaseEventWithRecordInTx(
					tx,
					ctx,
					stripeSessionId,
					now,
				)
				if found {
					endedNetworkIds = clawedNetworkIds
					details["voided_codes"] = len(clawback.VoidedCodeIds)
					details["ended_balances"] = len(clawedNetworkIds)
					if action == model.PaymentReconcileActionDisputed {
						// exactly what the dispute took, kept with its event, so a
						// won dispute puts back the same (stripeHandleDisputeClosed)
						details["clawback"] = clawback
					}
				} else {
					eventAction = model.PaymentReconcileActionRefundUnmatched
					details["reason"] = "no_balance_code_for_session"
				}
			}
		} else {
			// no invoice and no checkout session: this charge maps to nothing
			// we granted -- record it for the operator, never guess
			eventAction = model.PaymentReconcileActionRefundUnmatched
			details["reason"] = "charge_not_mapped"
		}

		if eventNetworkId == nil && 0 < len(endedNetworkIds) {
			eventNetworkId = &endedNetworkIds[0]
		}

		// stamp the outcome on the ledger row
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE stripe_refund SET network_id = $2, action = $3
			WHERE refund_id = $1
			`,
			refundId,
			eventNetworkId,
			eventAction,
		))

		if eventErr := model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketStripe,
			NetworkId: eventNetworkId,
			Action:    eventAction,
			Evidence:  refundId,
			Details:   details,
		}); eventErr != nil {
			// the event is part of the atomic unit: abort the tx (rolling back
			// the ledger row and the clawback) so Stripe retries the whole thing
			server.Raise(eventErr)
		}
		if stripeDisputeClawbackFault != nil && action == model.PaymentReconcileActionDisputed {
			// a test's, with the clawback written and not committed
			stripeDisputeClawbackFault(refundId)
		}
	}, server.TxReadCommitted, server.OptNoRetry())

	if handled {
		for _, networkId := range endedNetworkIds {
			// the entitlement changed under the network -- make the downgrade
			// visible immediately rather than after ProCacheTtl
			model.UpdateProNetworkInConn(connOwner, ctx, networkId)
			if teamPayment != nil {
				clearSubscriptionDetailsCached(ctx, networkId)
			}
		}
		glog.Infof(
			"[sub]%s %s (charge %s): action=%s ended=%d\n",
			eventType, refundId, chargeId, eventAction, len(endedNetworkIds),
		)
		if ledgerNetworkId != nil && connOwner == nil {
			// the onboarding refund outcome (cents to dollars)
			RecordRefund(ctx, *ledgerNetworkId, model.OnboardingStoreStripe, float64(amount)/100)
		}
	}
	return handled, endedNetworkIds, nil
}

type SubscriptionType string

const (
	SubscriptionTypeMonthly SubscriptionType = "monthly"
	SubscriptionTypeYearly  SubscriptionType = "yearly"
)

type StripeCreatePaymentIntentArgs struct{}

type StripeCreatePaymentIntentArgsErr struct {
	// one of the `PurchaseErrorCode*` values, when the refusal has one. Added
	// after `Message`; older clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type StripePaymentIntent struct {
	SubscriptionType SubscriptionType `json:"subscription_type"`
	ClientSecret     string           `json:"client_secret"`
}

type StripeCreatePaymentIntentResult struct {
	PaymentIntents []StripePaymentIntent             `json:"payment_intents,omitempty"`
	EphemeralKey   *string                           `json:"ephemeral_key,omitempty"`
	CustomerId     *string                           `json:"customer_id,omitempty"`
	PublishableKey *string                           `json:"publishable_key,omitempty"`
	Error          *StripeCreatePaymentIntentArgsErr `json:"error,omitempty"`
}

func StripeCreatePaymentIntent(
	args *StripeCreatePaymentIntentArgs,
	session *session.ClientSession,
) (*StripeCreatePaymentIntentResult, error) {

	// a step that failed: the cause is logged, and the client gets the code and
	// the plain message (the cause can carry Stripe's or the database's words)
	startFailed := func(step string, err error) *StripeCreatePaymentIntentResult {
		glog.Errorf("[stripe]payment intent for network %s: %s: %v\n", session.ByJwt.NetworkId, step, err)
		return &StripeCreatePaymentIntentResult{
			Error: &StripeCreatePaymentIntentArgsErr{
				Code:    PurchaseErrorCodeStartFailed,
				Message: purchaseStartFailedMessage,
			},
		}
	}

	// two payment intents a card can be tried against: a network or address
	// that a burst of declined cards held starts none, and they spend the
	// purchase start's budgets with the Checkout sessions and the payment
	// sheet, before anything of Stripe's (subscription_stripe_purchase_limit.go)
	networkId := session.ByJwt.NetworkId
	if refusal := proRefusalForTeam(session.Ctx, networkId); refusal != nil {
		return &StripeCreatePaymentIntentResult{
			Error: &StripeCreatePaymentIntentArgsErr{Code: refusal.Code, Message: refusal.Message},
		}, nil
	}
	purchaseStart := newStripePurchaseStart(session, stripePurchaseEntryPaymentIntent, &networkId, false)
	refused := func(refusal *stripePurchaseRefusal) *StripeCreatePaymentIntentResult {
		return &StripeCreatePaymentIntentResult{
			Error: &StripeCreatePaymentIntentArgsErr{
				Code:    refusal.Code,
				Message: refusal.Message,
			},
		}
	}
	if refusal := purchaseStart.holdRefusal(session.Ctx); refusal != nil {
		return refused(refusal), nil
	}
	if refusal := purchaseStart.budgetRefusal(session.Ctx, stripePurchaseStartSettingsFunc()); refusal != nil {
		return refused(refusal), nil
	}

	stripeApi := stripeClient()

	// the network's one customer, whatever request or purchase path made it. Every other object this request makes
	// carries a key of its own, derived from the request's: a run again under the request's key gets the same objects
	// (provider_idempotency.go)
	customerId, err := stripeCustomerIdForSession(session)
	if err != nil {
		return startFailed("get or create the stripe customer", err), nil
	}
	stripeCustomerId := &customerId

	// every other object this request makes carries a key of its own, derived
	// from the request's: a run again under the request's key gets the same
	// objects (provider_idempotency.go)
	ekparams := &stripe.EphemeralKeyParams{
		Customer:      stripeCustomerId,
		StripeVersion: stripe.String("2023-08-16"),
	}
	stripeSetIdempotencyKey(session.Ctx, ekparams, "ephemeral-key")

	ek, err := stripeApi.EphemeralKeys.New(ekparams)
	if err != nil {
		return startFailed("create the stripe ephemeral key", err), nil
	}

	// prices := stripeSubscriptionPrices()

	type SubPrice struct {
		PriceId string
		Type    SubscriptionType
	}

	var subPrices []SubPrice = []SubPrice{
		// stripeSubscriptionPrices().Monthly,
		// stripeSubscriptionPrices().Yearly,
		SubPrice{
			PriceId: "price_1RGDllEqqTaiwAGPOOvPrHUX",
			Type:    SubscriptionTypeMonthly,
		},
		SubPrice{
			PriceId: "price_1S5Bd2EqqTaiwAGPuCdDFm6a",
			Type:    SubscriptionTypeYearly,
		},
	}

	var intents []StripePaymentIntent

	for _, subPrice := range subPrices {

		params := &stripe.SubscriptionParams{
			Customer: stripeCustomerId,
			Items: []*stripe.SubscriptionItemsParams{
				{Price: &subPrice.PriceId},
			},
			PaymentBehavior: stripe.String("default_incomplete"),
			BillingMode:     stripeClassicBillingMode(),
			// Save payment method for future renewals
			PaymentSettings: &stripe.SubscriptionPaymentSettingsParams{
				SaveDefaultPaymentMethod: stripe.String("on_subscription"),
			},
			Metadata: map[string]string{
				"network_id": session.ByJwt.NetworkId.String(),
			},
			Expand: []*string{
				stripe.String("latest_invoice"),
			},
		}
		stripeSetIdempotencyKey(session.Ctx, params, "subscription-"+string(subPrice.Type))

		sub, err := stripeApi.Subscriptions.New(params)
		if err != nil {
			return startFailed("create the stripe subscription", err), nil
		}

		if sub.LatestInvoice == nil || sub.LatestInvoice.ID == "" {
			return startFailed("read the subscription's latest invoice", errors.New("no latest invoice")), nil
		}

		// Define helper structs to unmarshal the invoice with PaymentIntent
		type PaymentIntent struct {
			ID           string `json:"id"`
			ClientSecret string `json:"client_secret"`
		}

		type InvoiceWithPI struct {
			PaymentIntent *PaymentIntent `json:"payment_intent"`
		}

		// Fetch the invoice with PaymentIntent expanded
		url := fmt.Sprintf(
			stripeApiBaseUrl+"/v1/invoices/%s?expand[]=payment_intent",
			sub.LatestInvoice.ID,
		)

		invoice, err := server.HttpGetRequireStatusOk[*InvoiceWithPI](
			session.Ctx,
			url,
			func(header http.Header) {
				header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
			},
			server.ResponseJsonObject[*InvoiceWithPI],
		)

		if err != nil {
			return startFailed("fetch the invoice details", err), nil
		}

		if invoice.PaymentIntent == nil || invoice.PaymentIntent.ClientSecret == "" {
			return startFailed("read the invoice's payment intent", errors.New("no payment intent on the latest invoice")), nil
		}

		intents = append(intents, StripePaymentIntent{
			ClientSecret:     invoice.PaymentIntent.ClientSecret,
			SubscriptionType: subPrice.Type,
		})
	}
	// for a burst of the intents' declined cards to find
	purchaseStart.recordOrigin(session.Ctx, "")

	// the ephemeral key opens the network's Stripe customer
	model.RecordAccountChange(session.Ctx, networkId, model.AccountChangeTrail{
		Change: model.AccountChangeStripePurchaseStarted,
	})

	pk := stripePublishableKey()

	return &StripeCreatePaymentIntentResult{
		PaymentIntents: intents,
		EphemeralKey:   &ek.Secret,
		CustomerId:     stripeCustomerId,
		PublishableKey: &pk,
	}, nil
}

type StripeCreateCustomerPortalError struct {
	// one of the `SubscriptionErrorCode*` values. Added after `Message`; older
	// clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type StripeCreateCustomerPortalResult struct {
	Url   string                           `json:"url,omitempty"`
	Error *StripeCreateCustomerPortalError `json:"error,omitempty"`
}

// The portal flow that opens straight on updating the payment method
// (StripeCreateCustomerPortalArgs.Flow).
const StripeCustomerPortalFlowPaymentMethodUpdate = "payment_method_update"

type StripeCreateCustomerPortalArgs struct {
	// "payment_method_update" opens the portal on updating the payment method,
	// and returns to Manage Subscription once it is saved; anything else opens
	// the portal's home. Added after the empty args; older clients send none.
	Flow string `json:"flow,omitempty"`
}

/**
 * Used to create a Stripe URL for the customer to manage their subscription.
 *
 * The session is for the caller's own network's customer only: it is found
 * from what the server recorded for that network (stripeCustomerIdForNetwork),
 * never from the request. A session link expires minutes after it is made, so
 * it is made on each tap and never sent anywhere.
 */
func StripeCreateCustomerPortal(
	args *StripeCreateCustomerPortalArgs,
	session *session.ClientSession,
) (*StripeCreateCustomerPortalResult, error) {

	settings := stripeDunningSettingsFunc()
	networkId := session.ByJwt.NetworkId
	stripeCustomerId, err := stripeCustomerIdForNetwork(session.Ctx, networkId, stripeDunningNow(), settings)
	if err != nil {
		glog.Errorf("[stripe]could not find the Stripe customer of network %s: %v\n", networkId, err)
		return &StripeCreateCustomerPortalResult{
			Error: &StripeCreateCustomerPortalError{
				Code:    SubscriptionErrorCodeStoreUnavailable,
				Message: "Could not open the billing portal. Please try again.",
			},
		}, nil
	}
	if stripeCustomerId == "" {
		return &StripeCreateCustomerPortalResult{
			Error: &StripeCreateCustomerPortalError{
				Code:    SubscriptionErrorCodeNoCustomer,
				Message: "No stripe customer found",
			},
		}, nil
	}

	stripeApi := stripeClient()

	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(stripeCustomerId),
		ReturnURL: stripe.String(settings.PortalReturnUrl),
	}
	if args != nil && args.Flow == StripeCustomerPortalFlowPaymentMethodUpdate {
		params.FlowData = &stripe.BillingPortalSessionFlowDataParams{
			Type: stripe.String(string(stripe.BillingPortalSessionFlowTypePaymentMethodUpdate)),
			AfterCompletion: &stripe.BillingPortalSessionFlowDataAfterCompletionParams{
				Type: stripe.String(string(stripe.BillingPortalSessionFlowAfterCompletionTypeRedirect)),
				Redirect: &stripe.BillingPortalSessionFlowDataAfterCompletionRedirectParams{
					ReturnURL: stripe.String(settings.PortalReturnUrl),
				},
			},
		}
	}

	result, err := stripeApi.BillingPortalSessions.New(params)
	if err != nil && params.FlowData != nil {
		// the portal's configuration may not offer the flow; its home still
		// lists the payment method and the open invoices
		glog.Warningf("[stripe]could not create the payment method update session for network %s, opening the portal home: %v\n", networkId, err)
		params.FlowData = nil
		result, err = stripeApi.BillingPortalSessions.New(params)
	}

	if err != nil {
		// Stripe's own words stay in the log
		glog.Errorf("[stripe]could not create the customer portal session for network %s: %v\n", networkId, err)
		return &StripeCreateCustomerPortalResult{
			Error: &StripeCreateCustomerPortalError{
				Code:    SubscriptionErrorCodeStoreUnavailable,
				Message: "Could not open the billing portal. Please try again.",
			},
		}, nil
	}

	// the portal cancels plans and changes the card, where the server does not
	// see who acts: the record is of who was given the link
	model.RecordAccountChange(session.Ctx, networkId, model.AccountChangeTrail{
		Change: model.AccountChangeBillingPortalOpened,
	})
	return &StripeCreateCustomerPortalResult{
		Url: result.URL,
	}, nil
}

// Cancels the network's Stripe subscriptions and closes the local renewal of
// each one Stripe confirms ended. A failed statement of the renewal query or
// of a renewal's close raises, which ends its transaction at once with its own
// error; keeping the error and returning normally from the transaction
// callback went on to a commit that postgres rolled back. renewalEnded is
// called for each subscription Stripe confirms this call ended.
func UnsubscribeStripe(session *session.ClientSession, renewalEnded func()) error {
	invoiceIds := []string{}

	server.Tx(session.Ctx, func(tx server.PgTx) {
		invoiceIds = nil

		// query if network has active stripe subscriptions
		result, err := tx.Query(
			session.Ctx,
			`
			SELECT DISTINCT transaction_id
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND market = $2
				AND end_time > $3
			ORDER BY transaction_id
			`,
			session.ByJwt.NetworkId,
			model.SubscriptionMarketStripe,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var invoiceId string
				server.Raise(result.Scan(&invoiceId))
				invoiceIds = append(invoiceIds, invoiceId)
			}
		})
	})

	customerId := ""
	stripeCustomerId, err := model.GetStripeCustomer(session)
	if err != nil {
		return fmt.Errorf("[unsubscribe] failed to query Stripe customer: %w", err)
	}
	if stripeCustomerId != nil {
		customerId = *stripeCustomerId
	}
	deletions, err := stripeDiscoverDeletionSubscriptions(
		session.Ctx,
		session.ByJwt.NetworkId,
		customerId,
		invoiceIds,
	)
	if err != nil {
		return fmt.Errorf("[unsubscribe] failed to discover Stripe subscriptions: %w", err)
	}

	// a failed update raises (see the doc comment), so the error result is
	// always nil
	closeRenewal := func(invoiceId string) error {
		server.Tx(session.Ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				session.Ctx,
				`
					UPDATE subscription_renewal
					SET end_time = now()
					WHERE network_id = $1
						AND market = $2
						AND transaction_id = $3
						AND end_time > now()
				`,
				session.ByJwt.NetworkId,
				model.SubscriptionMarketStripe,
				invoiceId,
			))
		})
		return nil
	}
	if err := stripeCancelDeletionSubscriptions(session.Ctx, deletions, renewalEnded, closeRenewal); err != nil {
		return fmt.Errorf("[unsubscribe] failed to cancel Stripe subscriptions: %w", err)
	}
	return nil
}

// ----- Checkout Session -----
//
// This is what the web upgrade/buy-data flows were missing entirely. The only payment
// primitive the API offered was /subscription/create-payment-id, which mints a
// correlation token -- NOT a Stripe session -- so the web client had nowhere to send
// the user and its "Subscribe with Stripe" button could only ever throw.

// The things a customer can buy on the web.
//
// Pro maps to the Stripe subscription PRICES (config stripe.yml subscription_prices).
// The data packs map to Stripe PRODUCTS (config stripe.yml skus) with the amount
// attached from pro.yml -- so price lives in one place (pro.yml) and the webhook can
// still match the product back to a sku to know how much data to grant.
const (
	StripeItemProMonthly = "pro_monthly"
	StripeItemProYearly  = "pro_yearly"
	StripeItemData1Tib   = "data_1tib"
	StripeItemData10Tib  = "data_10tib"
)

// How the customer will be shown Checkout.
//
// These are Stripe's own `ui_mode` values, and they are MUTUALLY EXCLUSIVE on a single
// session -- this is a Stripe constraint, not ours:
//
//   - hosted   -> the session has a `url` and NO client_secret. success_url/cancel_url
//     apply. The client navigates away to checkout.stripe.com.
//   - embedded -> the session has a `client_secret` and NO `url`. success_url/cancel_url
//     are REJECTED by the API; return_url applies instead. Stripe.js mounts
//     Checkout in an iframe on our own page.
//
// So one session cannot hand back both a url and a client secret, and the caller has to
// say which one it wants. Desktop (Windows/Linux) asks for embedded and renders it in a
// webview; anything that can only open a browser asks for hosted.
const (
	StripeUiModeHosted   = "hosted"
	StripeUiModeEmbedded = "embedded"
)

type StripeCreateCheckoutSessionArgs struct {
	ItemId string `json:"item_id"`
	// a store's storefront country. Stripe is not a store, so the Pro items'
	// price tier is never taken from it: the tier is the one the server's
	// country signals agree on (price_tier_signals.go), and the card's billing
	// country joins them once it is attached
	StorefrontCountry string `json:"storefront_country,omitempty"`
	// "hosted" (default) or "embedded". Defaults to hosted so existing callers, which
	// only ever read checkout_url, keep working unchanged.
	UiMode string `json:"ui_mode,omitempty"`
	// "never" keeps an EMBEDDED checkout fully inline: Stripe fires the client's
	// onComplete callback instead of redirecting anywhere, so the page the customer is
	// on (e.g. the account panel) never navigates. Only valid with ui_mode "embedded".
	// Empty means the embedded flow redirects to the configured return_url, and hosted
	// behaves as always.
	RedirectOnCompletion string `json:"redirect_on_completion,omitempty"`
	// starts the yearly plan without its free trial: see
	// StripePaymentSheetArgs.SkipTrial
	SkipTrial bool `json:"skip_trial,omitempty"`
}

type StripeCreateCheckoutSessionError struct {
	// one of the `PurchaseErrorCode*` values, when the refusal has one. Added
	// after `Message`; older clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// when a limit on purchase starts refused: which one (`PurchaseLimit*`), and when
	// to try again, on a full minute, absent when that is not known
	Limit   string     `json:"limit,omitempty"`
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

type StripeCreateCheckoutSessionResult struct {
	// Which of the two shapes below is populated.
	UiMode string `json:"ui_mode,omitempty"`

	// HOSTED: Stripe's hosted checkout url. The client simply navigates here -- no
	// Stripe.js and no publishable key needed.
	CheckoutUrl string `json:"checkout_url,omitempty"`

	// EMBEDDED: the client secret Stripe.js needs to mount Embedded Checkout, plus the
	// publishable key to initialize Stripe.js with. The publishable key is not a secret
	// (StripeCreatePaymentIntent already hands it to mobile the same way).
	ClientSecret   string `json:"client_secret,omitempty"`
	PublishableKey string `json:"publishable_key,omitempty"`

	// Both modes. The caller can use this to reconcile the purchase afterwards.
	SessionId string `json:"session_id,omitempty"`

	Error *StripeCreateCheckoutSessionError `json:"error,omitempty"`
}

// stripeCheckoutError is a refused checkout session: a `PurchaseErrorCode*`
// and its message.
func stripeCheckoutError(code string, message string) *StripeCreateCheckoutSessionResult {
	return &StripeCreateCheckoutSessionResult{
		Error: &StripeCreateCheckoutSessionError{Code: code, Message: message},
	}
}

// stripeDataPackLineItems builds the one line item of a data pack checkout: priced
// from pro.yml and attached to the EXISTING Stripe product -- so
// checkout.session.completed can still look the sku up by product id and know how
// much data to grant. Shared by the signed-in checkout and /pay/data/checkout so
// both sell exactly the same thing. A non-empty errMessage is customer-facing,
// and errCode is its `PurchaseErrorCode*`.
func stripeDataPackLineItems(itemId string) (lineItems []*stripe.CheckoutSessionLineItemParams, errCode string, errMessage string) {
	byteCount, errCode, errMessage := stripeDataPackByteCount(itemId)
	if errMessage != "" {
		return nil, errCode, errMessage
	}
	productId, ok := stripeProductForByteCount(byteCount)
	if !ok {
		glog.Errorf("[stripe]no product configured for data pack %s\n", itemId)
		return nil, PurchaseErrorCodeItemUnavailable, "That data pack is not available."
	}
	priceUsd, ok := dataPackPriceUsd(itemId, model.DataRailCard)
	if !ok {
		glog.Errorf("[stripe]no price in pro.yml for data pack %s\n", itemId)
		return nil, PurchaseErrorCodeItemUnavailable, "That data pack is not available."
	}
	return []*stripe.CheckoutSessionLineItemParams{
		{
			PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
				Currency:   stripe.String(string(stripe.CurrencyUSD)),
				Product:    stripe.String(productId),
				UnitAmount: stripe.Int64(int64(math.Round(priceUsd * 100))),
			},
			Quantity: stripe.Int64(1),
		},
	}, "", ""
}

// stripeDataPackByteCount is the amount a data pack sold by card grants, from
// pro.yml. A pack pro.yml does not sell by card (the 256 GiB pack is x402 and
// Gamma only) is refused with item_unavailable and where it is sold; an id
// that names no pack is invalid_request. A non-empty errMessage is the
// customer-facing refusal and errCode its `PurchaseErrorCode*`.
func stripeDataPackByteCount(itemId string) (byteCount model.ByteCount, errCode string, errMessage string) {
	sku, refusal := dataPackOnRail(itemId, model.DataRailCard)
	if refusal != "" {
		return 0, PurchaseErrorCodeItemUnavailable, refusal
	}
	if sku == nil || sku.Data <= 0 {
		return 0, PurchaseErrorCodeInvalidRequest, "Unknown item."
	}
	return sku.Data, "", ""
}

// stripeProductForByteCount finds the Stripe product configured for a data amount, so
// the fulfilment webhook (which looks a sku up by product id) can tell how much data
// was bought. The supporter sku is not a data pack.
func stripeProductForByteCount(byteCount model.ByteCount) (string, bool) {
	for productId, sku := range stripeSkus() {
		if sku.Supporter {
			continue
		}
		if sku.BalanceByteCount() == byteCount {
			return productId, true
		}
	}
	return "", false
}

// stripeCheckoutUiMode normalizes the requested ui mode. Empty means hosted, so callers
// written before embedded existed keep getting exactly what they got before.
func stripeCheckoutUiMode(uiMode string) (string, bool) {
	switch uiMode {
	case "":
		return StripeUiModeHosted, true
	case StripeUiModeHosted, StripeUiModeEmbedded:
		return uiMode, true
	}
	return "", false
}

// stripeCheckoutRedirectNever validates redirect_on_completion against the ui mode.
// "never" is an EMBEDDED-only concept: hosted checkout lives on stripe.com and MUST
// come back somewhere.
func stripeCheckoutRedirectNever(uiMode string, redirectOnCompletion string) (bool, bool) {
	switch redirectOnCompletion {
	case "":
		return false, true
	case "never":
		return uiMode == StripeUiModeEmbedded, uiMode == StripeUiModeEmbedded
	}
	return false, false
}

// stripeClassicBillingMode is the billing mode of every subscription the server
// makes, which existing ones have. From API version 2025-09-30 on a new
// subscription is flexible unless it says otherwise.
func stripeClassicBillingMode() *stripe.SubscriptionBillingModeParams {
	return &stripe.SubscriptionBillingModeParams{
		Type: stripe.String(string(stripe.SubscriptionBillingModeTypeClassic)),
	}
}

// stripeCheckoutApplyUiMode sets the ui-mode-specific params, and reports whether this
// env is configured for that mode at all.
//
// The two shapes MUST NOT be mixed: Stripe rejects a session that carries
// success_url/cancel_url with ui_mode embedded, and an embedded session with no
// return_url has nowhere to send the customer when they finish. Keeping this in one
// place (rather than inline) is what makes it testable without a Stripe key.
func stripeCheckoutApplyUiMode(
	params *stripe.CheckoutSessionParams,
	uiMode string,
	redirectNever bool,
	urls StripeCheckoutUrls,
) bool {
	switch uiMode {
	case StripeUiModeEmbedded:
		params.UIMode = stripe.String(string(stripe.CheckoutSessionUIModeEmbeddedPage))
		if redirectNever {
			// fully inline: Stripe fires onComplete in the client and never navigates.
			// Stripe rejects a session carrying BOTH return_url and "never", so the
			// return url is omitted -- which also means this works in an env that has
			// no checkout.return_url configured.
			params.RedirectOnCompletion = stripe.String("never")
			return true
		}
		if urls.ReturnUrl == "" {
			return false
		}
		params.ReturnURL = stripe.String(urls.ReturnUrl)
		return true

	case StripeUiModeHosted:
		if urls.SuccessUrl == "" || urls.CancelUrl == "" {
			return false
		}
		params.SuccessURL = stripe.String(urls.SuccessUrl)
		params.CancelURL = stripe.String(urls.CancelUrl)
		return true
	}
	return false
}

// StripeSubscriptionTrialDays is the free trial the YEARLY Stripe Pro
// subscription starts with, in days; the monthly plan has no trial
// (stripePlanTrialDays). It is the ONE number for the Stripe trial: Checkout
// and the payment sheet start the subscription with it, and the prices answer
// states it (StripePricesResult.YearlyTrialDays), which is what the
// Stripe-billed apps print on the plan card before the purchase starts. The
// store offers configured elsewhere must match it: the Play Console yearly
// offer and the App Store yearly introductory offer (which only allows fixed
// durations, so iOS shows the nearest one StoreKit reports).
const StripeSubscriptionTrialDays = 14

// stripePlanTrialDays is the free trial a Stripe Pro subscription of the plan
// starts with, in days: StripeSubscriptionTrialDays for the yearly plan, and
// 0 (no trial) for the monthly plan or anything else. Checkout, the payment
// sheet and the prices answer all read it through stripePurchaseTrial, so
// the trial the apps promise is the trial the purchase gives.
func stripePlanTrialDays(plan string) int {
	if plan == model.PlanYearly {
		return StripeSubscriptionTrialDays
	}
	return 0
}

// Stripe's Pro subscription records the paying membership, which changes on a Team rejoin.
// A personal network uses its owner's user id as the member id.
const stripeMetadataProPayer = "pro_payer_member_id"

// The membership whose card pays, using the owner on a personal network.
func stripeProPayerMember(clientSession *session.ClientSession) server.Id {
	if member := clientSession.ByJwt.MemberId; member != nil {
		return *member
	}
	return clientSession.ByJwt.UserId
}

// stripePurchaseTrial is the trial a network's purchase of the plan starts with, in
// days: the plan's, and none
//   - for a network that had a free trial, at any store: each account gets one
//     (owner, 2026-12-22). used says so, for the plan card.
//   - while Pro it already paid for runs. A trial would run beside the paid days and
//     give nothing: the customer pays today, and the plan starts where the paid days
//     end (subscription_stripe_paid_ahead.go).
//   - while a payment of a card plan fails: a new plan beside it is paid today, and the
//     failing one gives way to it (crypto_other_plan.go).
//   - while the question of a refused trial is open
//     (subscription_stripe_trial_question.go).
//
// The purchase is then the plan without its free days.
func stripePurchaseTrial(ctx context.Context, networkId server.Id, plan string) (trialDays int, used bool) {
	trialDays = stripePlanTrialDays(plan)
	if trialDays <= 0 {
		return 0, false
	}
	server.HandleError(func() {
		used = model.NetworkHadFreeTrial(ctx, networkId)
	}, func(err error) {
		// not refused on a guess: Stripe is asked again when the trial starts
		// (subscription_stripe_trial_rule.go)
		glog.Warningf("[stripe]trial rule: could not read whether network %s had a free trial: %s\n", networkId, err)
	})
	now := server.NowUtc()
	if used || model.GetPaidProCoverEnd(ctx, networkId, now) != nil || stripeTrialQuestionOpen(ctx, networkId) ||
		model.GetOpenStripeInvoicePaymentFailure(ctx, networkId, now.Add(-manualPaymentGracePeriod)) != nil {
		return 0, used
	}
	return trialDays, false
}

// stripePurchaseTrialDays is the trial a purchase starts with. With skipTrial the
// customer asked to pay at once (owner, 2026-12-23), and it is a purchase without a
// trial in every way: the first charge is taken now, and any way to pay that Stripe
// offers will do, since only a trial needs a card. It uses up no trial: only one that
// started counts (model.NetworkHadFreeTrial).
func stripePurchaseTrialDays(ctx context.Context, networkId server.Id, plan string, skipTrial bool) int {
	if skipTrial {
		return 0
	}
	trialDays, _ := stripePurchaseTrial(ctx, networkId, plan)
	return trialDays
}

// StripeCreateCheckoutSession creates a real Stripe Checkout Session, either hosted
// (returns Stripe's url) or embedded (returns a client secret for Stripe.js). See the
// StripeUiMode* consts: Stripe gives a session ONE of the two, never both.
//
// The session carries client_reference_id = networkId. That is how BOTH webhooks find
// the network to fulfil (stripeHandleInvoicePaid for Pro, and the checkout-complete
// handler for data packs). Removing it would take the money and deliver nothing.
func StripeCreateCheckoutSession(
	args *StripeCreateCheckoutSessionArgs,
	clientSession *session.ClientSession,
) (*StripeCreateCheckoutSessionResult, error) {

	uiMode, ok := stripeCheckoutUiMode(args.UiMode)
	if !ok {
		return stripeCheckoutError(PurchaseErrorCodeInvalidRequest, "Unknown ui mode."), nil
	}

	redirectNever, redirectOk := stripeCheckoutRedirectNever(uiMode, args.RedirectOnCompletion)
	if !redirectOk {
		return stripeCheckoutError(
			PurchaseErrorCodeInvalidRequest,
			"redirect_on_completion \"never\" requires ui_mode \"embedded\".",
		), nil
	}

	// a data pack pro.yml does not sell by card (the 256 GiB pack) is refused
	// before anything of Stripe's is touched, with where it is sold
	if isDataPackItem(args.ItemId) {
		if _, errCode, errMessage := stripeDataPackByteCount(args.ItemId); errMessage != "" {
			return stripeCheckoutError(errCode, errMessage), nil
		}
	}

	networkId := clientSession.ByJwt.NetworkId

	params := &stripe.CheckoutSessionParams{
		// the fulfilment webhooks resolve the network from this
		ClientReferenceID: stripe.String(networkId.String()),
	}

	// Where the customer lands when they are done. Note this runs BEFORE any vault access
	// below, so an env with no stripe config refuses cleanly instead of panicking on a
	// missing secret.
	if !stripeCheckoutApplyUiMode(params, uiMode, redirectNever, stripeCheckoutUrls()) {
		// refuse rather than hand a customer to Stripe with no way back
		glog.Errorf("[stripe]checkout urls are not configured for ui mode %s\n", uiMode)
		return stripeCheckoutError(PurchaseErrorCodeCheckoutUnavailable, "Checkout is not configured."), nil
	}

	if args.ItemId != StripeItemProMonthly && args.ItemId != StripeItemProYearly && !isDataPackItem(args.ItemId) {
		// refused before it spends a purchase start
		return stripeCheckoutError(PurchaseErrorCodeInvalidRequest, "Unknown item."), nil
	}

	// no Pro beside a team's own plan: refused before it spends a purchase
	// start. A data pack is sold to a team as to anybody
	if !isDataPackItem(args.ItemId) {
		if refusal := proRefusalForTeam(clientSession.Ctx, networkId); refusal != nil {
			return stripeCheckoutError(refusal.Code, refusal.Message), nil
		}
	}

	// card testers run stolen cards through checkouts: a network or address
	// that a burst of declined cards held, the address's budget the payment
	// sheet spends, then the purchase start's budgets (the yearly plan starts
	// the free trial), before anything of Stripe's
	// (subscription_stripe_purchase_limit.go)
	trialDays := 0
	if args.ItemId == StripeItemProYearly {
		trialDays = stripePurchaseTrialDays(clientSession.Ctx, networkId, model.PlanYearly, args.SkipTrial)
	}
	purchaseStart := newStripePurchaseStart(clientSession, stripePurchaseEntryCheckout, &networkId, 0 < trialDays)
	if refusal := purchaseStart.holdRefusal(clientSession.Ctx); refusal != nil {
		return refusal.checkoutResult(), nil
	}
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
		return nil, err
	}
	if refusal := purchaseStart.budgetRefusal(clientSession.Ctx, stripePurchaseStartSettingsFunc()); refusal != nil {
		return refusal.checkoutResult(), nil
	}

	switch args.ItemId {

	case StripeItemProMonthly, StripeItemProYearly:
		// never start a second card subscription while one is active (see StripePaymentSheet)
		customerId := ""
		if existing, _ := model.GetStripeCustomer(clientSession); existing != nil {
			customerId = *existing
		}
		if refusal := stripeNewSubscriptionRefusal(clientSession, customerId); refusal != "" {
			glog.Infof("[stripe]checkout: network %s already has a card subscription\n", networkId)
			return stripeCheckoutError(PurchaseErrorCodeAlreadySubscribed, refusal), nil
		}

		// the caller's regional tier price, the welcome-offer coupon when the
		// offer is redeemable (yearly only), and the win-back offer's
		// promotion code (monthly only), which Stripe applies only for the
		// customer it was made for
		priceId, discounts, onboardingMetadata, discountCustomerId, err := stripeCheckoutTierAndDiscount(args.ItemId, args.StorefrontCountry, clientSession)
		if err != nil || priceId == "" {
			glog.Errorf("[stripe]no subscription price configured for %s: %v\n", args.ItemId, err)
			return stripeCheckoutError(PurchaseErrorCodePlanUnavailable, "That plan is not available."), nil
		}
		params.Discounts = discounts
		if discountCustomerId != "" {
			params.Customer = stripe.String(discountCustomerId)
		}

		params.Mode = stripe.String(string(stripe.CheckoutSessionModeSubscription))
		params.LineItems = []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(priceId),
				Quantity: stripe.Int64(1),
			},
		}
		// Stamp the network onto the SUBSCRIPTION itself, not just the session.
		// stripeResolveInvoiceCredit resolves the network in this order:
		//   1. subscription metadata network_id  <- this
		//   2. the checkout session's client_reference_id
		// and nothing else (the customer-email fallback is removed, S11).
		// Renewal invoices carry the subscription but no checkout session, so (2) is
		// not a reliable long-term anchor. Without (1) such a renewal resolves to no
		// network: it is acknowledged and recorded for support as a
		// credit_unfulfillable event, never credited.
		params.SubscriptionData = &stripe.CheckoutSessionSubscriptionDataParams{
			BillingMode: &stripe.CheckoutSessionSubscriptionDataBillingModeParams{
				Type: stripeClassicBillingMode().Type,
			},
			Metadata: map[string]string{
				stripeMetadataNetworkId: networkId.String(),
				stripeMetadataProPayer:  stripeProPayerMember(clientSession).String(),
			},
		}
		for key, value := range onboardingMetadata {
			params.SubscriptionData.Metadata[key] = value
		}
		// only the yearly plan starts with the free trial, for a network with no
		// paid days left that did not ask to pay at once (the web app, windows and
		// linux sell Pro through these sessions)
		if 0 < trialDays {
			params.SubscriptionData.TrialPeriodDays = stripe.Int64(int64(trialDays))
			params.WalletOptions = stripeTrialWalletOptions()
		}

	default:
		if !isDataPackItem(args.ItemId) {
			return stripeCheckoutError(PurchaseErrorCodeInvalidRequest, "Unknown item."), nil
		}
		// a data pack pro.yml sells by card (refused above when it does not)
		lineItems, errCode, errMessage := stripeDataPackLineItems(args.ItemId)
		if errMessage != "" {
			return stripeCheckoutError(errCode, errMessage), nil
		}
		// a one-time payment
		params.Mode = stripe.String(string(stripe.CheckoutSessionModePayment))
		params.LineItems = lineItems
	}

	checkoutSession, err := stripeNewCheckoutSession(clientSession.Ctx, params)
	if err != nil {
		glog.Errorf("[stripe]could not create checkout session for %s: %s\n", args.ItemId, err)
		return stripeCheckoutError(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again."), nil
	}
	// for a burst of the session's declined cards to find
	purchaseStart.recordOrigin(clientSession.Ctx, checkoutSession.ID)
	if !isDataPackItem(args.ItemId) {
		// for the network's next purchase to find, if this one is paid by then
		stripeRecordProCheckout(clientSession.Ctx, networkId, checkoutSession.ID)
	}

	glog.Infof(
		"[stripe]checkout session %s created for network %s item %s (%s)\n",
		checkoutSession.ID, networkId, args.ItemId, uiMode,
	)

	result := &StripeCreateCheckoutSessionResult{
		UiMode:    uiMode,
		SessionId: checkoutSession.ID,
	}
	switch uiMode {
	case StripeUiModeEmbedded:
		// Stripe.js needs BOTH of these to mount Embedded Checkout. There is no url on
		// an embedded session -- see the StripeUiMode* comment.
		result.ClientSecret = checkoutSession.ClientSecret
		result.PublishableKey = stripePublishableKey()
	case StripeUiModeHosted:
		result.CheckoutUrl = checkoutSession.URL
	}
	return result, nil
}
