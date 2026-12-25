package controller

// The sales channel notice of each payment path (owner request 2026-10-28;
// model/sales_payment_notice.go). Each payment path registers its notice in
// the transaction that newly creates the payment's durable record, on the
// branch where that record's idempotency gate inserted a row:
//
//	Stripe invoice (Pro, new and renewal)   stripe_invoice ledger insert
//	Stripe checkout and Coinbase (data)     transfer_balance_code insert
//	Apple App Store (Pro, new and renewal)  apple_subscription_transaction ledger insert
//	Google Play (Pro and data)              purchase-token lock and overlap re-check
//	x402 (Pro and data)                     settle-transaction lock and grant re-check
//	Solana Pay (Pro and data)               solana_payment_intent one-shot
//	crypto invoices (every rail coin)       crypto_payment_intent one-shot
//	Pay with Gamma (Pro and data)           gamma_payment_intent credited mark
//
// The notice of a crypto payment (Solana Pay, crypto invoices) whose client
// showed its refund code holds no network: the payment is unlinked from the
// account it paid for once final (owner, 2026-12-10; decision 31), and the
// channel keeps every notice. Any other crypto payment's holds its network,
// as before refund codes.
//
// The webhooks, the client reports, the scheduled renewals and the payment
// reconciler all credit through these gates, so each payment is posted once
// whichever of them records it. Building a notice never fails the purchase:
// a builder that panics is counted and logged, and the purchase goes on.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// addSalesPaymentNoticeInTx registers the notice build returns on tx's commit.
// It never fails the caller: the builders read only what the path already
// holds, and a builder that panics anyway is counted and logged.
func addSalesPaymentNoticeInTx(tx server.PgTx, build func() *model.SalesPaymentNotice) {
	var notice *model.SalesPaymentNotice
	if r := server.HandleError(func() {
		notice = build()
	}); r != nil {
		model.CountSalesPaymentNotice(model.SalesPaymentNoticeResultBuildError)
		glog.Errorf("[sales]payment notice could not be built: %v\n", r)
		return
	}
	model.AddSalesPaymentNoticeInTx(tx, notice)
}

// salesConfiguredUsdAmount is a configured USD price, marked as the list
// price.
func salesConfiguredUsdAmount(priceUsd float64, store string) string {
	if !(0 < priceUsd) {
		return fmt.Sprintf("not reported by %s", store)
	}
	return fmt.Sprintf(
		"%s (configured list price; %s does not report the charged amount)",
		model.SalesAmount64(int64(math.Round(priceUsd*100)), 2, "USD"),
		store,
	)
}

// salesNanoCentsUsd is a USD amount held as model.NanoCents, exactly
// (model.UsdToNanoCents: a dollar is 1e9).
func salesNanoCentsUsd(nanoCents model.NanoCents) string {
	return model.SalesAmount64(nanoCents, 9, "USD")
}

// ----- stripe -----

// stripeCurrencyExponent is the decimals of a Stripe amount in currency:
// Stripe's zero-decimal and three-decimal currencies, two otherwise
// (docs.stripe.com/currencies).
func stripeCurrencyExponent(currency string) int {
	switch strings.ToUpper(currency) {
	case "BIF", "CLP", "DJF", "GNF", "JPY", "KMF", "KRW", "MGA", "PYG", "RWF",
		"UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "JOD", "KWD", "OMR", "TND":
		return 3
	default:
		return 2
	}
}

// stripeSalesAmount is a Stripe amount in its currency's smallest unit.
func stripeSalesAmount(amount int64, currency string) string {
	currency = model.SalesCurrencyCode(currency)
	if currency == "" {
		return "not reported by Stripe"
	}
	return model.SalesAmount64(amount, stripeCurrencyExponent(currency), currency)
}

// stripeSalesKind is new, renewal or plan change from an invoice's
// billing_reason.
func stripeSalesKind(billingReason string, zeroAmount bool) string {
	switch billingReason {
	case "subscription_create":
		if zeroAmount {
			return "new, no charge"
		}
		return model.SalesPaymentKindNew
	case "subscription_cycle":
		return model.SalesPaymentKindRenewal
	case "subscription_update":
		return model.SalesPaymentKindPlanChange
	}
	return ""
}

// stripeSalesPlanForPeriod is the plan of a paid period, by its length. The
// period ends at the invoice's period end, before the grace its window runs
// (stripeResolveInvoiceCredit).
func stripeSalesPlanForPeriod(startTime time.Time, paidEndTime time.Time) string {
	paid := paidEndTime.Sub(startTime)
	day := 24 * time.Hour
	switch {
	case 27*day <= paid && paid <= 32*day:
		return model.PlanMonthly
	case 360*day <= paid && paid <= 370*day:
		return model.PlanYearly
	}
	return ""
}

// stripeSalesPlanForInterval is the plan of a recurring price's interval.
func stripeSalesPlanForInterval(interval string) string {
	switch interval {
	case "month":
		return model.PlanMonthly
	case "year":
		return model.PlanYearly
	}
	return ""
}

// A day shorter than the shortest paid period, a 28-day February month. A
// subscription period shorter than this is a free trial. The Stripe trial is
// 14 days (StripeSubscriptionTrialDays); a free period of this length or more
// would post its start as "new, no charge" and its first charge as a renewal.
const stripeShortestPaidPeriod = 27 * 24 * time.Hour

// stripeTrialPeriod is whether a subscription period this long is a free
// trial. Only the yearly plan carries one (StripeSubscriptionTrialDays).
func stripeTrialPeriod(length time.Duration) bool {
	return 0 < length && length < stripeShortestPaidPeriod
}

// stripeInvoiceStartsTrial is whether the invoice starts a free trial: the
// subscription's first invoice, for nothing, for a trial-length period.
func stripeInvoiceStartsTrial(billingReason string, amount int64, periodLength time.Duration) bool {
	return amount == 0 &&
		(billingReason == "subscription_create" || billingReason == "") &&
		stripeTrialPeriod(periodLength)
}

// stripeInvoiceEndsTrial is whether the invoice is the first charge after a
// free trial: a cycle's charge whose invoice looks back on a trial-length
// period. A subscription invoice's own period_start and period_end are the
// period before the one it bills.
func stripeInvoiceEndsTrial(billingReason string, amount int64, previousPeriodLength time.Duration) bool {
	return 0 < amount &&
		billingReason == "subscription_cycle" &&
		stripeTrialPeriod(previousPeriodLength)
}

// stripeUnixPeriodLength is the length of a period in unix seconds, zero
// when either end is missing.
func stripeUnixPeriodLength(start int64, end int64) time.Duration {
	if start <= 0 || end <= 0 {
		return 0
	}
	return time.Duration(end-start) * time.Second
}

// stripeMarkTrialNotice makes the notice a trial's start: nothing charged,
// through trialEnd (zero when unknown).
func stripeMarkTrialNotice(notice *model.SalesPaymentNotice, trialEnd time.Time) {
	notice.Trial = true
	notice.Kind = model.SalesPaymentKindNew
	notice.Amount = model.SalesFreeTrialAmount(trialEnd)
	notice.Method = "Stripe"
	if notice.Item == model.SalesProItem("") {
		// both paths that start a Stripe trial start it on the yearly plan
		notice.Item = model.SalesProItem(model.PlanYearly)
	}
}

// stripeInvoiceSalesNotice is the notice of a credited subscription invoice,
// whose period runs from startTime to paidEndTime (its window's grace left
// out). What the delivered invoice carries is the fallback; the worker reads
// the invoice back from Stripe for the amount paid, the reason, the plan, the
// trial and the charge's payment method.
func stripeInvoiceSalesNotice(
	networkId server.Id,
	invoice *StripeEventInvoiceObject,
	startTime time.Time,
	paidEndTime time.Time,
) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "stripe_invoice/" + invoice.Id,
		NetworkId: &networkId,
		Item:      model.SalesProItem(stripeSalesPlanForPeriod(startTime, paidEndTime)),
		Kind:      stripeSalesKind(invoice.BillingReason, invoice.Total == 0),
		Amount:    "not reported by Stripe",
		Method:    "Stripe",
	}
	if model.SalesCurrencyCode(invoice.Currency) != "" {
		notice.Amount = stripeSalesAmount(int64(invoice.Total), invoice.Currency)
	}
	// Only a delivered invoice (it names its currency) is read for a trial
	// here: the reconciler credits by id alone, and the read back decides.
	if model.SalesCurrencyCode(invoice.Currency) != "" {
		if stripeInvoiceStartsTrial(invoice.BillingReason, int64(invoice.Total), paidEndTime.Sub(startTime)) {
			stripeMarkTrialNotice(notice, paidEndTime)
		} else if stripeInvoiceEndsTrial(invoice.BillingReason, int64(invoice.Total), stripeUnixPeriodLength(int64(invoice.PeriodStart), int64(invoice.PeriodEnd))) {
			notice.Kind = model.SalesPaymentKindAfterTrial
		}
	}
	invoiceId := invoice.Id
	notice.Enrich = func(ctx context.Context, notice *model.SalesPaymentNotice) {
		stripeEnrichInvoiceSalesNotice(ctx, invoiceId, notice)
	}
	return notice
}

// stripeSalesInvoice is what a notice reads off a Stripe invoice. Every field
// is optional, since the invoice's shape differs across API versions.
type stripeSalesInvoice struct {
	BillingReason string          `json:"billing_reason"`
	AmountPaid    *int64          `json:"amount_paid"`
	Total         *int64          `json:"total"`
	Currency      string          `json:"currency"`
	Charge        json.RawMessage `json:"charge"`
	PaymentIntent json.RawMessage `json:"payment_intent"`
	// the period before the one a subscription invoice bills
	PeriodStart int64 `json:"period_start"`
	PeriodEnd   int64 `json:"period_end"`
	Lines       *struct {
		Data []*struct {
			// unused days taken off, for a plan that changed
			Proration bool            `json:"proration"`
			Price     json.RawMessage `json:"price"`
			Plan      json.RawMessage `json:"plan"`
			Period    *struct {
				Start int64 `json:"start"`
				End   int64 `json:"end"`
			} `json:"period"`
		} `json:"data"`
	} `json:"lines"`
}

// linePeriod is the period the invoice bills: its first line's with one, but for
// unused days taken off.
func (self *stripeSalesInvoice) linePeriod() (start int64, end int64, ok bool) {
	if self.Lines == nil {
		return 0, 0, false
	}
	for _, line := range self.Lines.Data {
		if line != nil && !line.Proration && line.Period != nil && 0 < line.Period.Start && 0 < line.Period.End {
			return line.Period.Start, line.Period.End, true
		}
	}
	return 0, 0, false
}

// interval is the first recurring interval of the invoice's lines, but for unused
// days taken off.
func (self *stripeSalesInvoice) interval() string {
	if self.Lines == nil {
		return ""
	}
	for _, line := range self.Lines.Data {
		if line == nil || line.Proration {
			continue
		}
		var price struct {
			Recurring *struct {
				Interval string `json:"interval"`
			} `json:"recurring"`
		}
		if json.Unmarshal(line.Price, &price) == nil && price.Recurring != nil && price.Recurring.Interval != "" {
			return price.Recurring.Interval
		}
		var plan struct {
			Interval string `json:"interval"`
		}
		if json.Unmarshal(line.Plan, &plan) == nil && plan.Interval != "" {
			return plan.Interval
		}
	}
	return ""
}

// stripeSalesCharge is the payment method a charge reports.
type stripeSalesCharge struct {
	PaymentMethodDetails *struct {
		Type string `json:"type"`
		Card *struct {
			Wallet *struct {
				Type string `json:"type"`
			} `json:"wallet"`
		} `json:"card"`
	} `json:"payment_method_details"`
}

// stripeSalesPaymentIntent is where a payment intent names its charge: the id
// of its latest charge, or (older API versions) the charges themselves.
type stripeSalesPaymentIntent struct {
	LatestCharge json.RawMessage `json:"latest_charge"`
	Charges      *struct {
		Data []*stripeSalesCharge `json:"data"`
	} `json:"charges"`
}

var stripeSalesPaymentMethodTypePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

var stripeSalesPaymentMethodNames = map[string]string{
	"acss_debit":        "pre-authorized debit",
	"affirm":            "Affirm",
	"afterpay_clearpay": "Afterpay",
	"alipay":            "Alipay",
	"amazon_pay":        "Amazon Pay",
	"apple_pay":         "Apple Pay",
	"bancontact":        "Bancontact",
	"cashapp":           "Cash App Pay",
	"crypto":            "crypto",
	"google_pay":        "Google Pay",
	"ideal":             "iDEAL",
	"klarna":            "Klarna",
	"link":              "Link",
	"paypal":            "PayPal",
	"revolut_pay":       "Revolut Pay",
	"samsung_pay":       "Samsung Pay",
	"sepa_debit":        "SEPA Direct Debit",
	"us_bank_account":   "US bank account",
	"wechat_pay":        "WeChat Pay",
}

func stripeSalesPaymentMethodName(paymentMethodType string) string {
	if name, ok := stripeSalesPaymentMethodNames[paymentMethodType]; ok {
		return name
	}
	if stripeSalesPaymentMethodTypePattern.MatchString(paymentMethodType) {
		return strings.ReplaceAll(paymentMethodType, "_", " ")
	}
	return "other"
}

// stripeSalesPaymentMethod is "Stripe (card)", "Stripe (Link)", ... from the
// charge's payment method details: Link pays either as its own payment method
// type or as a card in the Link wallet.
func stripeSalesPaymentMethod(charge *stripeSalesCharge) string {
	if charge == nil || charge.PaymentMethodDetails == nil || charge.PaymentMethodDetails.Type == "" {
		return "Stripe"
	}
	details := charge.PaymentMethodDetails
	if details.Type == "card" {
		if details.Card != nil && details.Card.Wallet != nil && details.Card.Wallet.Type != "" {
			if details.Card.Wallet.Type == "link" {
				return "Stripe (Link)"
			}
			return fmt.Sprintf("Stripe (card, %s)", stripeSalesPaymentMethodName(details.Card.Wallet.Type))
		}
		return "Stripe (card)"
	}
	return fmt.Sprintf("Stripe (%s)", stripeSalesPaymentMethodName(details.Type))
}

func stripeSalesGet[R any](ctx context.Context, path string) (R, error) {
	return server.HttpGetRequireStatusOk[R](
		ctx,
		stripeApiBaseUrl+path,
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[R],
	)
}

// stripeSalesChargeMethod reads a charge's payment method.
func stripeSalesChargeMethod(ctx context.Context, chargeId string) (string, bool) {
	if chargeId == "" {
		return "", false
	}
	charge, err := stripeSalesGet[*stripeSalesCharge](ctx, "/v1/charges/"+url.PathEscape(chargeId))
	if err != nil || charge == nil {
		return "", false
	}
	return stripeSalesPaymentMethod(charge), true
}

// stripeSalesPaymentIntentMethod reads the payment method of a payment
// intent's charge.
func stripeSalesPaymentIntentMethod(ctx context.Context, paymentIntentId string) (string, bool) {
	if paymentIntentId == "" {
		return "", false
	}
	paymentIntent, err := stripeSalesGet[*stripeSalesPaymentIntent](ctx, "/v1/payment_intents/"+url.PathEscape(paymentIntentId))
	if err != nil || paymentIntent == nil {
		return "", false
	}
	if chargeId := stripeIdFromRaw(paymentIntent.LatestCharge); chargeId != "" {
		return stripeSalesChargeMethod(ctx, chargeId)
	}
	if paymentIntent.Charges != nil && 0 < len(paymentIntent.Charges.Data) && paymentIntent.Charges.Data[0] != nil {
		return stripeSalesPaymentMethod(paymentIntent.Charges.Data[0]), true
	}
	return "", false
}

// stripeEnrichInvoiceSalesNotice fills a notice in from the invoice as Stripe
// reports it now. Runs on the notice worker, after the commit.
func stripeEnrichInvoiceSalesNotice(ctx context.Context, invoiceId string, notice *model.SalesPaymentNotice) {
	invoice, err := stripeSalesGet[*stripeSalesInvoice](ctx, "/v1/invoices/"+url.PathEscape(invoiceId))
	if err != nil || invoice == nil {
		glog.Infof("[sales]invoice %s: could not read it back from stripe: %s\n", invoiceId, err)
		return
	}
	amount := invoice.AmountPaid
	if amount == nil {
		amount = invoice.Total
	}
	if plan := stripeSalesPlanForInterval(invoice.interval()); plan != "" {
		notice.Item = model.SalesProItem(plan)
	}
	// a trial's start, as Stripe reports it now: an invoice that charged
	// something is no trial, and a free one is when it bills a trial-length
	// period. Without the lines' period the delivered invoice's verdict stands.
	if amount != nil {
		if 0 < *amount {
			notice.Trial = false
		} else if lineStart, lineEnd, ok := invoice.linePeriod(); ok {
			notice.Trial = stripeInvoiceStartsTrial(invoice.BillingReason, *amount, stripeUnixPeriodLength(lineStart, lineEnd))
			if notice.Trial {
				stripeMarkTrialNotice(notice, time.Unix(lineEnd, 0))
			}
		}
	}
	if notice.Trial {
		return
	}
	if amount != nil && model.SalesCurrencyCode(invoice.Currency) != "" {
		notice.Amount = stripeSalesAmount(*amount, invoice.Currency)
	}
	if kind := stripeSalesKind(invoice.BillingReason, amount != nil && *amount == 0); kind != "" {
		notice.Kind = kind
	}
	if amount != nil && stripeInvoiceEndsTrial(invoice.BillingReason, *amount, stripeUnixPeriodLength(invoice.PeriodStart, invoice.PeriodEnd)) {
		notice.Kind = model.SalesPaymentKindAfterTrial
	}
	if method, ok := stripeSalesChargeMethod(ctx, stripeIdFromRaw(invoice.Charge)); ok {
		notice.Method = method
	} else if method, ok := stripeSalesPaymentIntentMethod(ctx, stripeIdFromRaw(invoice.PaymentIntent)); ok {
		notice.Method = method
	} else if amount != nil && *amount == 0 {
		notice.Method = "Stripe (no charge)"
	} else if method, ok := stripeSalesInvoicePaymentMethod(ctx, invoiceId); ok {
		notice.Method = method
	}
}

// stripeSalesInvoicePayments is the invoice's payments, which name the
// payment intent or charge on API versions whose invoice no longer does
// (2025-03-31 and later).
type stripeSalesInvoicePayments struct {
	Data []*struct {
		Payment *struct {
			PaymentIntent json.RawMessage `json:"payment_intent"`
			Charge        json.RawMessage `json:"charge"`
		} `json:"payment"`
	} `json:"data"`
}

// stripeSalesInvoicePaymentMethod reads the payment method through the
// invoice's payments.
func stripeSalesInvoicePaymentMethod(ctx context.Context, invoiceId string) (string, bool) {
	payments, err := stripeSalesGet[*stripeSalesInvoicePayments](ctx, "/v1/invoice_payments?invoice="+url.QueryEscape(invoiceId)+"&limit=1")
	if err != nil || payments == nil || len(payments.Data) == 0 || payments.Data[0] == nil || payments.Data[0].Payment == nil {
		return "", false
	}
	payment := payments.Data[0].Payment
	if method, ok := stripeSalesPaymentIntentMethod(ctx, stripeIdFromRaw(payment.PaymentIntent)); ok {
		return method, true
	}
	return stripeSalesChargeMethod(ctx, stripeIdFromRaw(payment.Charge))
}

// stripeCheckoutSalesNotice is the notice of one data line of a completed
// checkout session, made into a balance code.
func stripeCheckoutSalesNotice(
	purchaseEventId string,
	byteCount model.ByteCount,
	lineItem *StripeLineItem,
	paymentIntentId string,
	redeemNetworkId *server.Id,
) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "balance_code/" + purchaseEventId,
		NetworkId: redeemNetworkId,
		Item:      model.SalesDataItem(byteCount),
		Kind:      model.SalesPaymentKindOneTime,
		Amount:    stripeSalesAmount(int64(lineItem.AmountTotal), lineItem.Currency),
		Method:    "Stripe",
	}
	if paymentIntentId != "" {
		notice.Enrich = func(ctx context.Context, notice *model.SalesPaymentNotice) {
			if method, ok := stripeSalesPaymentIntentMethod(ctx, paymentIntentId); ok {
				notice.Method = method
			}
		}
	}
	return notice
}

// ----- coinbase -----

var salesDecimalPattern = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,18})?$`)

var coinbaseSalesCryptoPattern = regexp.MustCompile(`^[A-Z0-9]{2,10}$`)

// coinbaseSalesNotice is the notice of a confirmed Coinbase charge, made into
// a balance code. The webhook reads the payment's net amount, after Coinbase's
// fee, and the notice says so.
func coinbaseSalesNotice(
	chargeId string,
	byteCount model.ByteCount,
	payment *CoinbaseEventDataPayment,
	redeemNetworkId *server.Id,
) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "balance_code/" + chargeId,
		NetworkId: redeemNetworkId,
		Item:      model.SalesDataItem(byteCount),
		Kind:      model.SalesPaymentKindOneTime,
		Amount:    "not reported by Coinbase",
		Method:    "Coinbase Commerce",
	}
	if payment == nil || payment.Net == nil {
		return notice
	}
	if local := payment.Net.Local; local != nil && salesDecimalPattern.MatchString(local.Amount) {
		if currency := model.SalesCurrencyCode(local.Currency); currency != "" {
			notice.Amount = fmt.Sprintf("%s %s (net of the Coinbase fee)", local.Amount, currency)
		}
	}
	if crypto := payment.Net.Crypto; crypto != nil && coinbaseSalesCryptoPattern.MatchString(crypto.Currency) {
		notice.Method = fmt.Sprintf("Coinbase Commerce (%s)", crypto.Currency)
	}
	return notice
}

// ----- apple -----

// A day shorter than the shortest paid period, a 28-day February month. A
// renewal less than this after the subscription's first purchase follows a
// free trial: no paid period is that short. The App Store trial is 14 days; a
// free period of this length or more (a month-long offer code) would post its
// first charge as a renewal.
const appleShortestPaidPeriod = 27 * 24 * time.Hour

// appleSalesKind is new or renewal: the transaction's reason (PURCHASE or
// RENEWAL), else whether it is the subscription's first transaction. A
// charged renewal that comes less than a paid period after the subscription's
// first purchase is the first charge after a free trial.
func appleSalesKind(transaction *validatedAppleTransaction) string {
	kind := ""
	switch transaction.transactionReason {
	case "RENEWAL":
		kind = model.SalesPaymentKindRenewal
	case "PURCHASE":
		kind = model.SalesPaymentKindNew
	default:
		if transaction.originalTransactionId != "" {
			if transaction.originalTransactionId == transaction.transactionId {
				kind = model.SalesPaymentKindNew
			} else {
				kind = model.SalesPaymentKindRenewal
			}
		}
	}
	if kind == model.SalesPaymentKindRenewal && 0 < transaction.priceMilliunits && appleRenewalFollowsTrial(transaction) {
		kind = model.SalesPaymentKindAfterTrial
	}
	return kind
}

// appleRenewalFollowsTrial is whether the renewal came less than a paid
// period after the subscription's first purchase: its first period was a
// free trial. A charge that recovers more than that late, after billing
// retry, reads as a plain renewal.
func appleRenewalFollowsTrial(transaction *validatedAppleTransaction) bool {
	if transaction.originalPurchaseTime.IsZero() {
		return false
	}
	sinceFirst := transaction.purchaseTime.Sub(transaction.originalPurchaseTime)
	return 0 < sinceFirst && sinceFirst < appleShortestPaidPeriod
}

// appleTransactionIsFreeTrial is whether the transaction starts a free trial:
// the subscription's first purchase, free, under a free-trial offer.
func appleTransactionIsFreeTrial(transaction *validatedAppleTransaction) bool {
	return appleSalesKind(transaction) == model.SalesPaymentKindNew &&
		transaction.priceMilliunits == 0 &&
		transaction.offerDiscountType == "FREE_TRIAL"
}

// appleSalesNotice is the notice of a credited App Store transaction: a sale
// at the price the transaction reports, in milliunits of its currency, or a
// free trial's start.
func appleSalesNotice(transaction *validatedAppleTransaction) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "apple_transaction/" + transaction.transactionId,
		NetworkId: &transaction.networkId,
		Item:      model.SalesProItem(applePlanForProductId(transaction.productId)),
		Kind:      appleSalesKind(transaction),
		Amount:    model.SalesAmount64(transaction.priceMilliunits, 3, transaction.currency),
		Method:    "Apple App Store",
	}
	if appleTransactionIsFreeTrial(transaction) {
		notice.Trial = true
		notice.Amount = model.SalesFreeTrialAmount(transaction.expiresTime)
	}
	return notice
}

// ----- google play -----

// playSalesOrderId is the order that paid for the window being credited.
func playSalesOrderId(sub *PlaySubscription) string {
	var latest *PlaySubscriptionPurchaseLineItem
	for _, item := range sub.LineItems {
		if item == nil || item.LatestSuccessfulOrderId == "" {
			continue
		}
		if latest == nil || latest.ExpiryTime < item.ExpiryTime {
			latest = item
		}
	}
	if latest != nil {
		return latest.LatestSuccessfulOrderId
	}
	return sub.LatestOrderId
}

// playSalesRenewalOrder is whether the order is a renewal's: Play numbers
// each renewal's order after the first with a ".." suffix
// (GPA.1234-...-12345..0). After a free trial, "..0" is the first charge.
func playSalesRenewalOrder(sub *PlaySubscription) bool {
	return strings.Contains(playSalesOrderId(sub), "..")
}

// A day shorter than the shortest paid period, a 28-day February month. A
// window that moves the expiry by less than this past the last charged window
// was not charged, and a purchase's first window shorter than this is a free
// trial. Every free trial sold is 14 days. A free period of this length or
// more, should one be sold, posts its start as a trial only when Play names
// the phase, and its first charge as a renewal.
const playShortestPaidPeriod = model.PlayShortestPaidPeriod

// Play's shortest free trial is three days. A first window shorter than this
// (a license tester's minutes, or a window ended early) is not a trial.
const playShortestTrial = 2 * 24 * time.Hour

// playCredit is what a Play window was: for the credit gate, which grants
// nothing for a window Play did not charge (playCreditWindowInTx), and for the
// sales notice.
type playCredit int

const (
	// the purchase's first window, charged
	playCreditNew playCredit = iota
	// the purchase's first window, a free trial: nothing was charged
	playCreditTrial
	// the first charged window after the free trial
	playCreditAfterTrial
	// a later charged window
	playCreditRenewal
	// a window Play moved out without a new charge. Before nearly every
	// renewal Play moves the expiry out by a day while the renewal's charge
	// is pending: 368 of the Play windows credited by 2026-11-08 were such a
	// day. The window is not credited: it moves the entitlement's end, and
	// grants no data (owner, 2026-11-21).
	playCreditNotCharged
)

// playWindowHasTrialLength is whether a window from the purchase's start to
// expiry is shorter than any paid period and long enough for a trial.
func playWindowHasTrialLength(startTime time.Time, expiryTime time.Time) bool {
	length := expiryTime.Sub(startTime)
	return playShortestTrial <= length && length < playShortestPaidPeriod
}

// playFirstWindowIsTrial is whether the purchase's first credited window is a
// free trial: the phase Play names, else a window shorter than any paid
// period on the purchase's own first order, continuing no other purchase.
func playFirstWindowIsTrial(sub *PlaySubscription, productId string, startTime time.Time, maxExpiryTime time.Time) bool {
	for _, item := range sub.LineItems {
		if item != nil && (item.ProductId == productId || productId == "") && item.OfferPhase.reported() {
			return item.OfferPhase.freeTrial()
		}
	}
	return sub.LinkedPurchaseToken == "" &&
		!playSalesRenewalOrder(sub) &&
		playWindowHasTrialLength(startTime, maxExpiryTime)
}

// classifyPlayCredit is what the window through maxExpiryTime is.
// earlierExpiries are the expiries of the purchase's earlier credits, oldest
// first (playEarlierCreditExpiriesInTx). A purchase's first window is always
// charged or a trial. A later window is charged when it moves the expiry at
// least playShortestPaidPeriod past the last charged window's. Measuring from
// the last charged window, not the last credited one, keeps a renewal that
// follows Play's extra days: a February renewal lands 27 days after the first
// of them, and less after any later one. It also reads the extra days the
// gate credited before it held them, which the history still holds, as not
// charged.
func classifyPlayCredit(
	sub *PlaySubscription,
	productId string,
	startTime time.Time,
	maxExpiryTime time.Time,
	earlierExpiries []time.Time,
) playCredit {
	if len(earlierExpiries) == 0 {
		switch {
		case playFirstWindowIsTrial(sub, productId, startTime, maxExpiryTime):
			return playCreditTrial
		case playSalesRenewalOrder(sub):
			// the first window this server credited is a renewal's
			return playCreditRenewal
		default:
			return playCreditNew
		}
	}
	lastCharged := earlierExpiries[0]
	// a purchase that replaces another (an upgrade or downgrade) starts with
	// a prorated window, never a trial
	afterTrial := sub.LinkedPurchaseToken == "" && playWindowHasTrialLength(startTime, earlierExpiries[0])
	for _, expiryTime := range earlierExpiries[1:] {
		if playShortestPaidPeriod <= expiryTime.Sub(lastCharged) {
			lastCharged = expiryTime
			afterTrial = false
		}
	}
	switch {
	case maxExpiryTime.Sub(lastCharged) < playShortestPaidPeriod:
		return playCreditNotCharged
	case afterTrial:
		return playCreditAfterTrial
	default:
		return playCreditRenewal
	}
}

// playEarlierCreditExpiriesInTx is the expiry of each earlier credit of the
// network's purchase, oldest first. A UR Pro purchase's are its renewal rows
// (model.GetPlayPurchaseCreditEndTimesInTx), which nothing prunes; its
// balances are no history, since retention deletes them 7 days after they
// end. A data plan writes no renewal row, so its are its data balances
// (model.GetPlayPurchaseDataCreditEndTimesInTx). Both end
// SubscriptionGracePeriod past the store's expiry. The credit gate decides by
// this history whether Play charged the window, so a read that fails credits
// nothing: the read runs under its own savepoint, which leaves the credit's
// transaction usable, and its error goes back to the caller, which retries.
func playEarlierCreditExpiriesInTx(tx server.PgTx, ctx context.Context, networkId server.Id, purchaseToken string, supporter bool) (expiries []time.Time, returnErr error) {
	server.RaisePgResult(tx.Exec(ctx, `SAVEPOINT play_credit_history`))
	if r := server.HandleError(func() {
		var endTimes []time.Time
		if supporter {
			endTimes = model.GetPlayPurchaseCreditEndTimesInTx(tx, ctx, networkId, purchaseToken)
		} else {
			endTimes = model.GetPlayPurchaseDataCreditEndTimesInTx(tx, ctx, networkId, purchaseToken)
		}
		for _, endTime := range endTimes {
			expiries = append(expiries, endTime.Add(-SubscriptionGracePeriod))
		}
	}); r != nil {
		server.RaisePgResult(tx.Exec(ctx, `ROLLBACK TO SAVEPOINT play_credit_history`))
		return nil, fmt.Errorf("the Play purchase's credit history could not be read: %v", r)
	}
	server.RaisePgResult(tx.Exec(ctx, `RELEASE SAVEPOINT play_credit_history`))
	return expiries, nil
}

// playSalesRecurringPrice is a line item's recurring price as Play reports
// it (a Money: currency code, whole units and nano units), or "".
func playSalesRecurringPrice(item *PlaySubscriptionPurchaseLineItem) string {
	if item == nil || item.AutoRenewingPlan == nil || len(item.AutoRenewingPlan.RecurringPrice) == 0 {
		return ""
	}
	var money struct {
		CurrencyCode string          `json:"currencyCode"`
		Units        json.RawMessage `json:"units"`
		Nanos        int64           `json:"nanos"`
	}
	if json.Unmarshal(item.AutoRenewingPlan.RecurringPrice, &money) != nil {
		return ""
	}
	currency := model.SalesCurrencyCode(money.CurrencyCode)
	if currency == "" || money.Nanos < 0 || 1_000_000_000 <= money.Nanos {
		return ""
	}
	unitsText := strings.Trim(string(money.Units), `"`)
	if unitsText == "" {
		unitsText = "0"
	}
	units, err := strconv.ParseInt(unitsText, 10, 64)
	if err != nil || units < 0 {
		return ""
	}
	value := new(big.Int).Mul(big.NewInt(units), big.NewInt(1_000_000_000))
	value.Add(value, big.NewInt(money.Nanos))
	return model.SalesAmount(value, 9, currency)
}

var playSalesOfferIdPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// playSalesAmount is the purchase's recurring price as Google Play reports
// it, which leaves out tax and discounts; else the configured list price.
// Play does not report the charged amount here. A first charge names the
// offer the purchase was made under, whose discount may apply to it.
func playSalesAmount(sub *PlaySubscription, sku *Sku, productId string, firstCharge bool) string {
	for _, item := range sub.LineItems {
		if item != nil && (item.ProductId == productId || productId == "") {
			if price := playSalesRecurringPrice(item); price != "" {
				note := "Google Play list price, before tax and discounts"
				if firstCharge && item.OfferDetails != nil && playSalesOfferIdPattern.MatchString(item.OfferDetails.OfferId) {
					note += "; offer " + item.OfferDetails.OfferId
				}
				return price + " (" + note + ")"
			}
		}
	}
	return salesConfiguredUsdAmount(sku.PriceAmountUsd, "Google Play")
}

// playSalesNotice is the notice of a credited Play purchase window: a sale,
// a trial's start, or nil for a window Play moved out without a charge (which
// the credit gate no longer credits).
func playSalesNotice(
	playSubscriptionRenewal *PlaySubscriptionRenewalArgs,
	sub *PlaySubscription,
	sku *Sku,
	maxExpiryTime time.Time,
	credit playCredit,
) *model.SalesPaymentNotice {
	if credit == playCreditNotCharged {
		return nil
	}
	productId := playSubscriptionRenewal.SubscriptionId
	notice := &model.SalesPaymentNotice{
		RecordKey: fmt.Sprintf("play_purchase/%s/%d", playSubscriptionRenewal.PurchaseToken, maxExpiryTime.Unix()),
		NetworkId: &playSubscriptionRenewal.NetworkId,
		Method:    "Google Play",
	}
	if sku.Supporter {
		// the base plan names the plan: the product id ("supporter") sells both
		notice.Item = model.SalesProItem(playPlanForSubscription(sub, productId))
	} else {
		notice.Item = model.SalesDataItem(sku.BalanceByteCount())
	}
	switch credit {
	case playCreditTrial:
		notice.Trial = true
		notice.Kind = model.SalesPaymentKindNew
		notice.Amount = model.SalesFreeTrialAmount(maxExpiryTime)
	case playCreditAfterTrial:
		notice.Kind = model.SalesPaymentKindAfterTrial
		notice.Amount = playSalesAmount(sub, sku, productId, true)
	case playCreditRenewal:
		notice.Kind = model.SalesPaymentKindRenewal
		notice.Amount = playSalesAmount(sub, sku, productId, false)
	default:
		notice.Kind = model.SalesPaymentKindNew
		notice.Amount = playSalesAmount(sub, sku, productId, true)
	}
	return notice
}

// ----- x402 -----

// x402SalesNetworkName is the chain an x402 payment settled on.
func x402SalesNetworkName(network string) string {
	switch network {
	case X402NetworkBase:
		return "Base"
	case X402NetworkSolana:
		return "Solana"
	}
	return ""
}

// x402SalesNotice is the notice of a granted x402 purchase. The agent paid
// exactly the quoted price, in USDC (usdToAtomic of the sku's price).
func x402SalesNotice(networkId server.Id, sku *X402Sku, settleResponse *X402SettleResponse) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "x402/" + settleResponse.Transaction,
		NetworkId: &networkId,
		Kind:      model.SalesPaymentKindOneTime,
		Amount:    "not reported",
		Method:    "x402 USDC",
	}
	switch {
	case sku.Pro:
		notice.Item = model.SalesProItem(model.PlanMonthly)
	case x402AgentSku(sku):
		notice.Item = x402AgentSkuSalesItem(sku)
	default:
		notice.Item = model.SalesDataItem(sku.ByteCount)
	}
	if atomic, ok := new(big.Int).SetString(usdToAtomic(sku.PriceUsd), 10); ok && 0 < sku.PriceUsd {
		notice.Amount = model.SalesAmount(atomic, UsdcDecimals, "USDC")
	}
	if name := x402SalesNetworkName(settleResponse.Network); name != "" {
		notice.Method = "x402 USDC on " + name
	}
	return notice
}

// ----- solana pay -----

// solanaSalesAmount is the USDC the transfer carried, as the chain reported it.
func solanaSalesAmount(tokenAmountUsd float64) string {
	if !(0 < tokenAmountUsd) || math.IsInf(tokenAmountUsd, 0) {
		return "not reported"
	}
	return strconv.FormatFloat(tokenAmountUsd, 'f', -1, 64) + " USDC"
}

// solanaSalesNotice is the notice of a credited Solana Pay intent: a plan or,
// from the buy-data page, a data pack. showsRefundCode: its client showed the
// refund code, so the payment is unlinked once final.
func solanaSalesNotice(
	paymentSearchResult *model.PaymentIntentSearchResult,
	tokenAmountUsd float64,
	byteCount model.ByteCount,
	showsRefundCode bool,
) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "solana_intent/" + paymentSearchResult.PaymentReference,
		Kind:      model.SalesPaymentKindOneTime,
		Amount:    solanaSalesAmount(tokenAmountUsd),
		Method:    "USDC on Solana (Solana Pay)",
	}
	if showsRefundCode {
		// no network: the payment is unlinked from the account it paid for
		// once final, and the channel keeps what it is posted (owner,
		// 2026-12-10)
		notice.Unlinked = true
	} else {
		notice.NetworkId = paymentSearchResult.NetworkId
	}
	switch {
	case 0 < byteCount:
		notice.Item = model.SalesDataItem(byteCount)
	case paymentSearchResult.SubscriptionPlan == model.SolanaPlanMonthly:
		notice.Item = model.SalesProItem(model.PlanMonthly)
	case paymentSearchResult.SubscriptionPlan == model.SolanaPlanYearlyOnboarding:
		notice.Item = model.SalesProItem(model.PlanYearly)
		notice.Kind = "one-time, welcome offer"
	default:
		// an intent from before the plan was recorded is a year
		notice.Item = model.SalesProItem(model.PlanYearly)
	}
	return notice
}

// ----- crypto invoices -----

// cryptoSalesSymbol is the coin's ticker for the quoted amount; every coin of
// the rail (cryptoPayAssets) has one, and a test holds them to it.
func cryptoSalesSymbol(asset string) string {
	switch asset {
	case model.CryptoAssetXmr:
		return "XMR"
	case model.CryptoAssetZec:
		return "ZEC"
	case model.CryptoAssetUsdcSolana:
		return "USDC"
	case model.CryptoAssetTao:
		return "TAO"
	case model.CryptoAssetBtc:
		return "BTC"
	case model.CryptoAssetEth:
		return "ETH"
	case model.CryptoAssetSol:
		return "SOL"
	}
	return ""
}

// cryptoSalesMethod names the coin the notice was paid with, as
// docs/CRYPTO-PAY-API.md names it.
func cryptoSalesMethod(asset string) string {
	switch asset {
	case model.CryptoAssetXmr:
		return "Monero"
	case model.CryptoAssetZec:
		return "Zcash (shielded)"
	case model.CryptoAssetUsdcSolana:
		return "USDC on Solana (crypto invoice)"
	case model.CryptoAssetTao:
		return "TAO"
	case model.CryptoAssetBtc:
		return "Bitcoin"
	case model.CryptoAssetEth:
		return "ETH"
	case model.CryptoAssetSol:
		return "native SOL"
	}
	return "crypto"
}

// cryptoSalesNotice is the notice of a credited crypto invoice: the amount it
// was quoted in its coin, and the USD value the credit recorded.
// showsRefundCode: its client showed the refund code, so the payment is
// unlinked once final.
func cryptoSalesNotice(intent *model.CryptoPaymentIntent, credit *cryptoCredit, plan bool, byteCount model.ByteCount, showsRefundCode bool) *model.SalesPaymentNotice {
	notice := &model.SalesPaymentNotice{
		RecordKey: "crypto_intent/" + intent.IntentId.String(),
		Kind:      model.SalesPaymentKindOneTime,
		Method:    cryptoSalesMethod(intent.Asset),
	}
	if showsRefundCode {
		// no network: the invoice is unlinked from the account it paid for
		// once final, and the channel keeps what it is posted (owner,
		// 2026-12-10). A data code bought without one has none to name
		notice.Unlinked = intent.Delivery != model.CryptoDeliveryCode
	} else {
		notice.NetworkId = intent.NetworkId
	}
	switch {
	case plan && intent.Item == model.SolanaPlanYearlyOnboarding:
		notice.Item = model.SalesProItem(model.PlanYearly)
		notice.Kind = "one-time, welcome offer"
	case plan:
		notice.Item = model.SalesProItem(planForProductId(intent.Item))
	default:
		notice.Item = model.SalesDataItem(byteCount)
	}
	usd := salesNanoCentsUsd(credit.usdNanoCents)
	if symbol := cryptoSalesSymbol(intent.Asset); symbol != "" && 0 < intent.AmountAtomic {
		notice.Amount = fmt.Sprintf(
			"%s %s invoice (credited as %s)",
			cryptoFormatAtomic(intent.AmountAtomic, cryptoAssetDecimals(intent.Asset)),
			symbol,
			usd,
		)
	} else {
		notice.Amount = fmt.Sprintf("credited as %s", usd)
	}
	if credit.late {
		notice.Amount += ", paid late"
	}
	return notice
}
