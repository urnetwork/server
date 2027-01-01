package controller

// Hourly payment reconciliation -- the lost-webhook safety net (UPGRADE.md §8).
//
// Every crediting path is webhook-only, so a lost webhook is a lost credit and
// an unhandled revocation is a free subscription. The reconciler pulls payment
// truth from each store and repairs the server's subscription state in BOTH
// directions:
//
//   - store paid, server missing  -> credit, THROUGH the same idempotent gates
//     the webhooks use (the stripe_invoice ledger, the
//     apple_subscription_transaction ledger, the Play overlap re-check under
//     the purchase-token advisory lock, the Solana intent one-shot). The
//     Reconcile credits have no separate write path, so a reconcile credit
//     racing a late webhook for the same event produces exactly one credit.
//   - store affirmatively confirms an exact, already-credited renewal whose
//     Pro metadata is missing -> add one idempotent, zero-byte/zero-revenue Pro
//     marker for that renewal window after rechecking its live local owner.
//   - store says the entitlement is ALREADY over (refunded, revoked, expired
//     and the end-of-period task missed it) -> end it at now. The cancelled ≠
//     expired rule: a cancel-at-period-end with time remaining, or a Stripe
//     cancel inside a paid period that gave no money back, is paid-through
//     and is NEVER ended -- we never claw back paid-through time.
//
// Every repair is a payment_reconciliation_event row; a run that repairs
// nothing writes only a heartbeat. Missing store credentials (local/test envs)
// skip that store with a skipped_store row, never fail. Per-leg API budgets
// (payment_reconcile_budget.go) and panic isolation keep one broken store, or
// one leg of a store, from starving the others.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// paymentReconcileWindow is how far back the server-side renewal iteration
// reaches: rows active now or ended within the window are where a missed
// renewal or a missed revocation hides.
const paymentReconcileWindow = 48 * time.Hour

// How far back the App Store and Play legs re-check a subscription whose last
// credited window has already ended is the run's
// PaymentReconcileSettings.LapsedWindow.

// The store API budgets and the rows read per query are the run's
// PaymentReconcileSettings (payment_reconcile_budget.go).

// appleUnknownToStoreRetryRuns bounds the retry for a renewal whose
// transaction no App Store environment the deployment accepts knows
// (TransactionIdNotFoundError from production and, where apple.yml accepts
// Sandbox, from the sandbox). The answer is retried as a status error, which
// keeps the watermark in place, so a transaction the API briefly does not
// know is not written off. Once it has persisted through this many runs
// within appleUnknownToStoreRetryLookback (about a day of hourly runs), the
// renewal is recorded once as unknown_to_store and is no longer a store
// error. On Main one pre-ledger renewal, keyed on an appTransactionId neither
// environment knows, held the App Store watermark on every run from
// 2026-10-09. Replaceable by tests.
var appleUnknownToStoreRetryRuns = 24

// appleUnknownToStoreRetryLookback is how far back the runs that spent the
// retry are counted.
const appleUnknownToStoreRetryLookback = 7 * 24 * time.Hour

// appleUnknownToStoreReason marks the status errors that spend the retry.
const appleUnknownToStoreReason = "transaction_not_found"

// paymentReconcileSolanaFinalityGrace: only re-verify on-chain payments
// credited at least this long ago, so a just-credited transaction is never
// judged missing while the chain (or Helius' index) catches up.
const paymentReconcileSolanaFinalityGrace = 1 * time.Hour

// ----- store credential presence (skip-and-log seams) -----
//
// Local/test envs carry no store credentials; a store without credentials is
// skipped with a skipped_store audit row. Replaceable only by hermetic tests
// (the S5 Play seam pattern); production never mutates these.

// simpleResourceNonblankString requires the selected YAML value to be an
// actual string scalar. Typed YAML decoding deliberately coerces numeric
// scalars into strings, which is unsafe for credential-presence checks.
func simpleResourceNonblankString(resource *server.SimpleResource, path ...string) bool {
	_, err := simpleResourceNonblankStringValue(resource, path...)
	return err == nil
}

func stripeReconcileCredentialsPresent() bool {
	resource, err := server.Vault.SimpleResource("stripe.yml")
	if err != nil {
		return false
	}
	return simpleResourceNonblankString(resource, "api", "token")
}

var stripeReconcileHasCredentials = stripeReconcileCredentialsPresent

var appleReconcileHasCredentials = func() bool {
	return appleReconcileCredentialsFunc() != nil
}

func playReconcileCredentialsPresent() bool {
	resource, err := server.Vault.SimpleResource("google.yml")
	if err != nil {
		return false
	}
	if !simpleResourceNonblankString(resource, "webhook", "package_name") ||
		!simpleResourceNonblankString(resource, "oauth", "client_id") ||
		!simpleResourceNonblankString(resource, "oauth", "client_secret") ||
		!simpleResourceNonblankString(resource, "oauth", "refresh_token") {
		return false
	}
	var credentials struct {
		Webhook struct {
			PackageName string `yaml:"package_name"`
		} `yaml:"webhook"`
		OAuth struct {
			ClientId     string `yaml:"client_id"`
			ClientSecret string `yaml:"client_secret"`
			RefreshToken string `yaml:"refresh_token"`
		} `yaml:"oauth"`
	}
	if err := resource.UnmarshalYamlE(&credentials); err != nil ||
		strings.TrimSpace(credentials.Webhook.PackageName) == "" ||
		strings.TrimSpace(credentials.OAuth.ClientId) == "" ||
		strings.TrimSpace(credentials.OAuth.ClientSecret) == "" ||
		strings.TrimSpace(credentials.OAuth.RefreshToken) == "" {
		return false
	}
	resource, err = server.Config.SimpleResource("play.yml")
	if err != nil {
		return false
	}
	var skus Skus
	return resource.UnmarshalYamlE(&skus) == nil && 0 < len(skus.Skus)
}

var playReconcileHasCredentials = playReconcileCredentialsPresent

func solanaReconcileCredentialsPresent() bool {
	resource, err := server.Vault.SimpleResource("helius.yml")
	if err != nil {
		return false
	}
	return simpleResourceNonblankString(resource, "helius", "api_key")
}

var solanaReconcileHasCredentials = solanaReconcileCredentialsPresent

// The x402 leg reads only our own settled_not_granted and settlement_pending
// events, retries the grant locally, and reads a pending settlement's
// transaction through the crypto rails' chain sources (x402_chain.go); it
// needs no store credentials, so it always runs.
var x402ReconcileHasCredentials = func() bool {
	return true
}

// The Monero and Zcash legs always run: their first leg reads only our own
// receipts, and the legs that ask the wallet daemon run when its vault file is
// there (a coin that was never on has nothing for them to check).
var moneroReconcileHasCredentials = func() bool {
	return true
}

var zcashReconcileHasCredentials = func() bool {
	return true
}

// The TAO, Bitcoin and ETH legs always run, like Monero's and Zcash's: the
// first reads only our receipts, and the chain legs run when the coin's
// chain source is in the vault.
var cryptoRailReconcileHasCredentials = func() bool {
	return true
}

// ----- apple App Store Server API client -----

// The only genuinely new credential reconciliation needs: App Store Server
// API client credentials, from vault/<env>/apple.yml --
// app_store_server_api_key_id, issuer_id, private_key (the .p8 contents).
// bundle_id, product_ids and environments are read from the existing
// app_store_notifications block.
type appleServerApiCredentials struct {
	KeyId      string
	IssuerId   string
	PrivateKey string
	BundleId   string
	ProductIds []string
	// The App Store environments ("Production", "Sandbox") whose notifications
	// this deployment accepts and credits: the same list the webhook verifier
	// enforces.
	Environments []string
}

// allowsEnvironment reports whether this deployment accepts the App Store
// environment's notifications, so its renewals can name that environment's
// transactions.
func (self *appleServerApiCredentials) allowsEnvironment(environment string) bool {
	return slices.Contains(self.Environments, environment)
}

func appleReconcileCredentialsFromVault() *appleServerApiCredentials {
	resource, err := server.Vault.SimpleResource("apple.yml")
	if err != nil {
		return nil
	}
	if !simpleResourceNonblankString(resource, "app_store_server_api_key_id") ||
		!simpleResourceNonblankString(resource, "issuer_id") ||
		!simpleResourceNonblankString(resource, "private_key") ||
		!simpleResourceNonblankString(resource, "app_store_notifications", "bundle_id") {
		return nil
	}
	var config struct {
		KeyId                 string `yaml:"app_store_server_api_key_id"`
		IssuerId              string `yaml:"issuer_id"`
		PrivateKey            string `yaml:"private_key"`
		AppStoreNotifications *struct {
			BundleId     string   `yaml:"bundle_id"`
			ProductIds   []string `yaml:"product_ids"`
			Environments []string `yaml:"environments"`
		} `yaml:"app_store_notifications"`
	}
	if err := resource.UnmarshalYamlE(&config); err != nil ||
		strings.TrimSpace(config.KeyId) == "" || strings.TrimSpace(config.IssuerId) == "" || strings.TrimSpace(config.PrivateKey) == "" ||
		config.AppStoreNotifications == nil || strings.TrimSpace(config.AppStoreNotifications.BundleId) == "" {
		return nil
	}
	return &appleServerApiCredentials{
		KeyId:        config.KeyId,
		IssuerId:     config.IssuerId,
		PrivateKey:   config.PrivateKey,
		BundleId:     config.AppStoreNotifications.BundleId,
		ProductIds:   config.AppStoreNotifications.ProductIds,
		Environments: config.AppStoreNotifications.Environments,
	}
}

var appleReconcileCredentialsFunc = appleReconcileCredentialsFromVault

// replaceable by tests standing up a fake App Store Server API
var appleAppStoreServerApiBaseUrl = "https://api.storekit.itunes.apple.com"

// The sandbox App Store Server API, which holds TestFlight and App Review
// purchases. The same API key signs requests to both environments.
// Replaceable by tests standing up a fake.
var appleAppStoreServerApiSandboxBaseUrl = "https://api.storekit-sandbox.itunes.apple.com"

// The App Store environment names in notifications, signed transactions and
// apple.yml app_store_notifications.environments.
const appleEnvironmentProduction = "Production"
const appleEnvironmentSandbox = "Sandbox"

// Apple's TransactionIdNotFoundError. Production answers it for a transaction
// id that belongs to the sandbox environment, which only the sandbox API
// knows.
const appleTransactionIdNotFoundErrorCode = 4040010

// appleTransactionIdNotFound reports whether err is Apple's 404
// TransactionIdNotFoundError. Every other failure, including a 404 with a
// different error code or a body that is not Apple's error object, is not.
func appleTransactionIdNotFound(err error) bool {
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
		return false
	}
	var apiError struct {
		ErrorCode int64 `json:"errorCode"`
	}
	if json.Unmarshal([]byte(statusErr.ResponseBody), &apiError) != nil {
		return false
	}
	return apiError.ErrorCode == appleTransactionIdNotFoundErrorCode
}

// appleGetSubscriptionStatuses calls Get All Subscription Statuses for the
// transaction in the environment that baseUrl names.
func appleGetSubscriptionStatuses(
	ctx context.Context,
	baseUrl string,
	transactionId string,
) (*appleSubscriptionStatusesResponse, error) {
	statusesUrl := fmt.Sprintf(
		"%s/inApps/v1/subscriptions/%s",
		baseUrl,
		url.PathEscape(transactionId),
	)
	return server.HttpGetRequireStatusOk[*appleSubscriptionStatusesResponse](
		ctx,
		statusesUrl,
		func(header http.Header) {
			appleServerApiAuthHeaderFunc(ctx, header)
		},
		server.ResponseJsonObject[*appleSubscriptionStatusesResponse],
	)
}

// appleServerApiAuthHeaderFunc signs the ES256 client JWT the App Store
// Server API requires. On signing failure the header is simply absent and
// Apple answers 401, which surfaces as an error event. Replaceable by tests.
var appleServerApiAuthHeaderFunc = func(ctx context.Context, header http.Header) {
	creds := appleReconcileCredentialsFunc()
	if creds == nil {
		return
	}
	token, err := appleServerApiToken(creds)
	if err != nil {
		glog.Errorf("[reconcile]apple server api token: %s\n", err)
		return
	}
	header.Add("Authorization", fmt.Sprintf("Bearer %s", token))
}

func appleServerApiToken(creds *appleServerApiCredentials) (string, error) {
	// .p8 files are PKCS8 EC keys; ParseECPrivateKeyFromPEM handles both the
	// SEC1 and PKCS8 encodings
	key, err := gojwt.ParseECPrivateKeyFromPEM([]byte(creds.PrivateKey))
	if err != nil {
		return "", fmt.Errorf("parse App Store private key: %w", err)
	}

	now := server.NowUtc()
	token := gojwt.NewWithClaims(gojwt.SigningMethodES256, gojwt.MapClaims{
		"iss": creds.IssuerId,
		"iat": now.Unix(),
		"exp": now.Add(30 * time.Minute).Unix(),
		"aud": "appstoreconnect-v1",
		"bid": creds.BundleId,
	})
	token.Header["kid"] = creds.KeyId
	return token.SignedString(key)
}

// App Store Server API "Get All Subscription Statuses" response shapes.
// https://developer.apple.com/documentation/appstoreserverapi/get_all_subscription_statuses
type appleSubscriptionStatusesResponse struct {
	Data []*appleSubscriptionGroup `json:"data"`
}

type appleSubscriptionGroup struct {
	SubscriptionGroupIdentifier string                  `json:"subscriptionGroupIdentifier"`
	LastTransactions            []*appleLastTransaction `json:"lastTransactions"`
}

// the App Store subscription statuses
// 1 active, 2 expired, 3 billing retry (expired, retrying), 4 billing grace
// period (still entitled), 5 revoked
type appleLastTransaction struct {
	Status                int    `json:"status"`
	OriginalTransactionId string `json:"originalTransactionId"`
	SignedTransactionInfo string `json:"signedTransactionInfo"`
	// the renewal info JWS: autoRenewStatus (the customer's auto-renew switch),
	// autoRenewProductId, expirationIntent. Read by the subscription details.
	SignedRenewalInfo string `json:"signedRenewalInfo"`
}

// Only documented provider statuses can authorize an entitlement decision.
// Validate the complete response before selecting an entitled transaction, so
// an earlier valid row cannot hide a malformed later group. Empty lists retain
// their existing no-conclusion behavior.
func validateAppleSubscriptionStatuses(statuses *appleSubscriptionStatusesResponse) error {
	if statuses == nil {
		return errors.New("missing App Store subscription statuses")
	}
	for _, group := range statuses.Data {
		if group == nil {
			return errors.New("missing App Store subscription status group")
		}
		for _, transaction := range group.LastTransactions {
			if transaction == nil {
				return errors.New("missing App Store subscription transaction status")
			}
			switch transaction.Status {
			case 1, 2, 3, 4, 5:
			default:
				return fmt.Errorf("unsupported App Store subscription status %d", transaction.Status)
			}
		}
	}
	return nil
}

func (self *appleLastTransaction) entitled() bool {
	return self.Status == 1 || self.Status == 4
}

// appleDecodeJwsPayload decodes a JWS payload WITHOUT verifying the signature.
// This is only ever used on responses fetched directly from Apple's App Store
// Server API over TLS with our client credentials -- an authenticated pull,
// unlike webhook pushes (which arrive unauthenticated and go through the full
// pinned-root verifier in api/handlers).
func appleDecodeJwsPayload(jws string) (map[string]any, error) {
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed JWS")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// ----- stripe API shapes (raw HTTP, via the stripeApiBaseUrl seam) -----

type stripeReconcileSubscription struct {
	Id                  string            `json:"id"`
	Status              string            `json:"status"`
	CancelAtPeriodEnd   bool              `json:"cancel_at_period_end"`
	Metadata            map[string]string `json:"metadata"`
	CancellationDetails struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
}

// Stripe's cancellation_details.reason for a cancel someone asked for: the
// customer in the billing portal, or an operator in the Dashboard or the API.
// Stripe's own cancels say payment_failed or payment_disputed.
const stripeCancellationReasonRequested = "cancellation_requested"

// stripeSubscriptionOver applies the cancelled ≠ expired rule to a Stripe
// subscription status: only statuses after which Stripe bills nothing more.
// cancel_at_period_end with status "active" is paid-through time and is never
// acted on, and neither is a cancel inside the paid period that gave no money
// back (stripeCancelLeavesPaidPeriod).
func stripeSubscriptionOver(status string) bool {
	switch status {
	case "canceled", "incomplete_expired", "unpaid":
		return true
	}
	return false
}

// stripeSubscriptionEntitled names the states where Stripe affirmatively says
// the current subscription period is entitled. past_due remains conservative:
// it may still be collecting, but it is not an authoritative active/granted
// verdict from which to reconstruct missing entitlement metadata.
func stripeSubscriptionEntitled(status string) bool {
	switch status {
	case "active", "trialing":
		return true
	}
	return false
}

type stripeReconcileInvoiceExpanded struct {
	Id     string `json:"id"`
	Status string `json:"status"`
	// in the currency's minor unit; 0 for a trial or a fully discounted invoice
	AmountPaid int64 `json:"amount_paid"`
	// the id of the charge that paid it. API versions from 2025-03-31 no longer
	// name it here.
	Charge       json.RawMessage              `json:"charge"`
	Lines        *StripeLineItems             `json:"lines"`
	Subscription *stripeReconcileSubscription `json:"subscription"`
}

// The charge that paid a renewal's invoice.
type stripeReconcileCharge struct {
	Id             string `json:"id"`
	Status         string `json:"status"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	Refunded       bool   `json:"refunded"`
	Disputed       bool   `json:"disputed"`
}

// Whether the charge still holds all the money it took: it succeeded, none of
// it was refunded, and it was never disputed. Stripe keeps the invoice "paid"
// through a refund or a dispute, so only the charge can tell. An inquiry or a
// dispute the merchant won still marks it disputed.
func (self *stripeReconcileCharge) keptWholePayment() bool {
	return self.Status == "succeeded" &&
		0 < self.Amount &&
		self.AmountRefunded == 0 &&
		!self.Refunded &&
		!self.Disputed
}

// Whether the window a canceled subscription's invoice paid for may still be
// running on paid time: someone asked for the cancel (not Stripe, for a failed
// or disputed payment), the invoice took payment (stripeInvoiceTookPayment), and
// its paid period, which ends at paidPeriodEnd, has not ended. A cancel stops
// the renewals; it gives no money back. The invoice's charge decides the rest
// (keptWholePayment).
func stripeCancelLeavesPaidPeriod(
	invoice *stripeReconcileInvoiceExpanded,
	paidPeriodEnd time.Time,
	now time.Time,
) bool {
	return invoice != nil &&
		stripeInvoiceTookPayment(invoice.Status, invoice.AmountPaid) &&
		invoice.Subscription != nil &&
		invoice.Subscription.Status == "canceled" &&
		invoice.Subscription.CancellationDetails.Reason == stripeCancellationReasonRequested &&
		now.Before(paidPeriodEnd)
}

// Whether the window an invoice paid for keeps the manual-payment grace that
// its end already carries: Stripe gave up on the subscription's renewal (the
// final action kept it unpaid, or canceled it for payment_failed), and the
// invoice took payment, as for a requested cancel's paid period
// (stripeCancelLeavesPaidPeriod). A window no payment paid for (a trial) has no
// manual-payment grace to keep: it ends when Stripe gives up (owner,
// 2026-11-13). A refund or a dispute of the payment ends the window through its
// own webhook.
func stripeNonPaymentLeavesManualPaymentGrace(invoice *stripeReconcileInvoiceExpanded) bool {
	if invoice == nil || invoice.Subscription == nil {
		return false
	}
	gaveUp := invoice.Subscription.Status == "unpaid" ||
		(invoice.Subscription.Status == "canceled" &&
			invoice.Subscription.CancellationDetails.Reason == stripeCancellationReasonPaymentFailed)
	return gaveUp && stripeInvoiceTookPayment(invoice.Status, invoice.AmountPaid)
}

// Reads the charge that paid a renewal's invoice.
func stripeReconcileFetchCharge(ctx context.Context, chargeId string) (*stripeReconcileCharge, error) {
	charge, err := server.HttpGetRequireStatusOk[*stripeReconcileCharge](
		ctx,
		fmt.Sprintf("%s/v1/charges/%s", stripeApiBaseUrl, url.PathEscape(chargeId)),
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeReconcileCharge],
	)
	if err != nil {
		return nil, err
	}
	if charge == nil || charge.Id != chargeId {
		return nil, fmt.Errorf("charge %s: Stripe returned another or a malformed charge", chargeId)
	}
	return charge, nil
}

type stripeReconcileInvoiceList struct {
	Data    []*StripeEventInvoiceObject `json:"data"`
	HasMore bool                        `json:"has_more"`
}

// The Stripe event type of a paid invoice, as the webhook and GET /v1/events
// name it.
const stripeEventTypeInvoicePaid = "invoice.paid"

// An invoice.paid event as GET /v1/events lists it: data.object is the
// invoice as it was when paid.
type stripeReconcileInvoicePaidEvent struct {
	Id   string `json:"id"`
	Type string `json:"type"`
	Data *struct {
		Object *StripeEventInvoiceObject `json:"object"`
	} `json:"data"`
}

type stripeReconcileInvoicePaidEventList struct {
	Data    []*stripeReconcileInvoicePaidEvent `json:"data"`
	HasMore bool                               `json:"has_more"`
}

// The invoice of an invoice.paid event when it was made before passSince, so
// the listing of the paid invoices made since passSince does not show it; nil
// for any other event. An invoice that names no creation time is returned:
// reading a credited invoice again costs only its ledger read.
func (self *stripeReconcileInvoicePaidEvent) lateInvoice(passSince time.Time) *StripeEventInvoiceObject {
	if self.Type != stripeEventTypeInvoicePaid || self.Data == nil || self.Data.Object == nil {
		return nil
	}
	invoice := self.Data.Object
	if invoice.Id == "" {
		return nil
	}
	if 0 < invoice.Created && passSince.Unix() <= invoice.Created {
		return nil
	}
	return invoice
}

// ----- solana (Helius RPC) -----

// solanaRpcUrlFunc returns the Helius RPC endpoint (with the api key from
// vault helius.yml). Replaceable by tests.
var solanaRpcUrlFunc = func() string {
	apiKey := heliusConfig()["api_key"].(string)
	return fmt.Sprintf("https://mainnet.helius-rpc.com/?api-key=%s", apiKey)
}

type solanaSignatureStatusesResponse struct {
	Result struct {
		Value []*struct {
			Slot               int64   `json:"slot"`
			Err                any     `json:"err"`
			ConfirmationStatus *string `json:"confirmationStatus"`
		} `json:"value"`
	} `json:"result"`
}

// ----- run orchestration -----

// PaymentReconcileRunOptions selects how a reconcile pass runs. The zero
// value (or nil) is the hourly task's behavior: every store, repairs
// applied.
type PaymentReconcileRunOptions struct {
	// DryRun audits without repairing: every store API READ happens for real,
	// but every write is suppressed -- no credit, no ended entitlement, no
	// Pro-metadata repair, unfulfilled-record clearing, and no watermark
	// advance (a dry run must not eat the incremental window a later real run
	// needs). Each suppressed repair is recorded as a would_credit / would_end /
	// would_repair_entitlement audit event with the same evidence and details
	// the real repair would carry, tagged dry_run.
	DryRun bool
	// Stores limits the pass to the named stores (model.PaymentReconcileStores);
	// empty runs all of them. Filtered-out stores are untouched entirely: no
	// events, no watermark.
	Stores []string
	// The Solana store's receiver leg (solana_receiver_sweep.go); nil runs
	// it with DefaultSolanaReceiverSweepSettings.
	SolanaReceiverSweepSettings *SolanaReceiverSweepSettings
	// The Solana store's amount leg (solana_unfulfilled_amount_match.go); nil
	// runs it with DefaultSolanaUnfulfilledAmountMatchSettings.
	SolanaUnfulfilledAmountMatchSettings *SolanaUnfulfilledAmountMatchSettings
	// The Solana store's reference leg (solana_unfulfilled_reference_match.go);
	// nil runs it with DefaultSolanaUnfulfilledReferenceSettings.
	SolanaUnfulfilledReferenceSettings *SolanaUnfulfilledReferenceSettings
	// The legs' budgets and the run's time budget
	// (payment_reconcile_budget.go); nil runs with
	// DefaultPaymentReconcileSettings.
	Settings *PaymentReconcileSettings

	// the clock the run's start (its now) and its time budget are read on;
	// nil reads server.NowUtc. Set only by tests, to run hourly runs back to
	// back.
	clock func() time.Time
}

// PaymentReconcileStoreResult is one store's tally for the run. In a dry run,
// the action counts describe the corresponding would_* events.
type PaymentReconcileStoreResult struct {
	Examined             int `json:"examined"`
	Credited             int `json:"credited"`
	Ended                int `json:"ended"`
	EntitlementsRepaired int `json:"entitlements_repaired"`
	Errors               int `json:"errors"`
	// Sandbox counts examined App Store renewals that only the sandbox
	// environment knows (TestFlight and App Review purchases).
	Sandbox int `json:"sandbox,omitempty"`
	// UnknownToStore counts examined App Store renewals whose transaction no
	// accepted environment knows, past the bounded retry (unknown_to_store).
	UnknownToStore int `json:"unknown_to_store,omitempty"`
	// examined Stripe renewals whose subscription was canceled inside a paid
	// period nothing was refunded or disputed from, kept to the period's end
	CanceledPaidThrough int `json:"canceled_paid_through,omitempty"`
	// card gift orders whose check failed (payment_reconcile_gift.go): in the
	// run's errors, not in Errors, so one order's failure never holds the
	// store's watermark, which belongs to the invoice listing
	GiftCheckoutErrors int `json:"gift_checkout_errors,omitempty"`
	// Play data plans whose missing renewal poll was scheduled again
	// (poll_rearmed, or would_rearm_poll in a dry run)
	PollsRearmed int `json:"polls_rearmed,omitempty"`
	// won Stripe disputes whose close the webhook missed, processed by the
	// won-dispute pass (payment_reconcile_stripe_dispute_won.go), and those of
	// them whose clawback's take came back
	DisputesWon      int  `json:"disputes_won,omitempty"`
	DisputesRestored int  `json:"disputes_restored,omitempty"`
	Skipped          bool `json:"skipped,omitempty"`
	BudgetExhausted  bool `json:"budget_exhausted,omitempty"`
}

type PaymentReconcileRunResult struct {
	RunId  server.Id `json:"run_id"`
	DryRun bool      `json:"dry_run,omitempty"`
	// In a dry run, the action counts describe the corresponding would_* events.
	Credited             int                                     `json:"credited"`
	Ended                int                                     `json:"ended"`
	EntitlementsRepaired int                                     `json:"entitlements_repaired"`
	Errors               int                                     `json:"errors"`
	SkippedStores        []string                                `json:"skipped_stores,omitempty"`
	StoreResults         map[string]*PaymentReconcileStoreResult `json:"store_results,omitempty"`

	// what the run leaves to the compute ledger, settled once its lock is
	// released (payment_reconcile_apple_products.go)
	appleCompute []*appleHistoryComputeTransaction
	// and the compute orders Google Play voided
	// (payment_reconcile_play_voided.go)
	playCompute []*playVoidedComputeOrder
	// and the Stripe payments of compute credit that went back
	// (team_stripe_refund.go)
	stripeCompute []*stripeComputeReversal
}

type paymentReconcileRun struct {
	clientSession *session.ClientSession
	connOwner     server.PgConn
	runId         server.Id
	now           time.Time
	dryRun        bool
	// the Solana receiver leg's tunables; nil reads the defaults
	solanaReceiverSweepSettings *SolanaReceiverSweepSettings
	// the Solana amount leg's tunables; nil reads the defaults
	solanaUnfulfilledAmountMatchSettings *SolanaUnfulfilledAmountMatchSettings
	// the Solana reference leg's tunables; nil reads the defaults
	solanaUnfulfilledReferenceSettings *SolanaUnfulfilledReferenceSettings
	// the legs' budgets and the time budget; nil reads the defaults
	// (runSettings)
	settings *PaymentReconcileSettings
	// past it no leg spends a store call; zero sets none
	deadline time.Time
	// the clock deadline is read on; nil reads server.NowUtc
	clock func() time.Time

	// the leg currently reconciling, with its own budget
	// (payment_reconcile_budget.go); nil for a run built by a test, whose
	// store spends budget alone
	leg *paymentReconcileLeg
	// remaining store API budget of the current leg
	budget int
	// how long the run has waited for store call retries, all stores together
	// (payment_reconcile_retry.go)
	retryDelay time.Duration
	// the pace the Solana legs read their chain source at (solanaRpcPace); nil
	// before the first read
	solanaPace *cryptoRpcPace
	// per store, the errors that hold its watermark (countStoreError)
	watermarkErrors map[string]int
	// per store, the time its watermark advances to when not the run's start
	watermarkTimes map[string]time.Time

	credited             int
	ended                int
	entitlementsRepaired int
	errors               int
	skipped              []string
	// per-store detail folded into the heartbeat row
	storeDetails map[string]map[string]any
	// per-store tallies for the run result (the CLI summary)
	storeResults map[string]*PaymentReconcileStoreResult
	// the App Store's compute transactions the run found unsettled
	// (payment_reconcile_apple_products.go)
	appleCompute []*appleHistoryComputeTransaction
	// the compute orders Google Play voided whose lots stand
	// (payment_reconcile_play_voided.go)
	playCompute []*playVoidedComputeOrder
	// the reversed Stripe payments of invoices that billed compute credit
	// (team_stripe_refund.go)
	stripeCompute []*stripeComputeReversal
}

func paymentReconcileStoreCanAdvanceWatermark(complete bool, dryRun bool, errorsBefore int, errorsAfter int) bool {
	return complete && !dryRun && errorsAfter == errorsBefore
}

var addPaymentReconciliationEvent = model.AddPaymentReconciliationEventInConn

// paymentReconcilePurchaseFault, when set, runs at the start of each
// purchase's reconcile step (a Play purchase, an open Stripe renewal, an App
// Store subscription) with the store and the purchase's evidence. Set only by
// tests, to fault one purchase; production never sets it.
var paymentReconcilePurchaseFault func(store string, evidence string)

// isolatePurchase runs one purchase's reconcile step so that a panic in it is
// that purchase's error, not its leg's. The panic is recorded as the
// purchase's error event, which holds the store's watermark like any error,
// and the leg goes on to its next purchase. Without it a panic unwound the
// whole store at its top-level recover: the purchases after it went
// unexamined, and a paged leg wrote no checkpoint past it, so every later run
// stopped at the same purchase. A panic inside a transaction has already
// rolled it back (server.TxInConn), so the run's connection is idle again.
// The step's own result passes through (false: the budget ran out); a
// recovered panic returns true.
func (self *paymentReconcileRun) isolatePurchase(
	store string,
	networkId *server.Id,
	evidence string,
	step func() bool,
) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			// the evidence names a customer's purchase: it goes in the audit
			// row only, never the log
			glog.Errorf("[reconcile]%s: a purchase's step panicked: %v\n", store, r)
			self.record(
				store,
				model.PaymentReconcileActionError,
				networkId,
				evidence,
				map[string]any{"panic": fmt.Sprintf("%v", r), "scope": "purchase"},
			)
			ok = true
		}
	}()
	return step()
}

// paymentReconcileEventNetwork is the network a reconcile event names: none
// on a crypto rail's store (model.CryptoPaymentReconcileStores). A crypto
// payment whose refund code was shown is unlinked from the account it paid
// for once final (model/crypto_payment_refund_model.go), so the rail's audit
// rows name the payment, by their evidence, and never the network, whichever
// payment it is: an invoice or intent still linked names it, until it is
// final or for the 30 days any other payment stays linked, and an unlinked
// one does not.
func paymentReconcileEventNetwork(store string, networkId *server.Id) *server.Id {
	if slices.Contains(model.CryptoPaymentReconcileStores, store) {
		return nil
	}
	return networkId
}

func (self *paymentReconcileRun) record(
	store string,
	action string,
	networkId *server.Id,
	evidence string,
	details map[string]any,
) bool {
	networkId = paymentReconcileEventNetwork(store, networkId)
	switch action {
	case model.PaymentReconcileActionCredited, model.PaymentReconcileActionWouldCredit:
		self.credited += 1
		self.storeResult(store).Credited += 1
	case model.PaymentReconcileActionEnded, model.PaymentReconcileActionWouldEnd:
		self.ended += 1
		self.storeResult(store).Ended += 1
	case model.PaymentReconcileActionEntitlementRepaired, model.PaymentReconcileActionWouldRepairEntitlement:
		self.entitlementsRepaired += 1
		self.storeResult(store).EntitlementsRepaired += 1
	case model.PaymentReconcileActionError:
		self.countStoreError(store)
	case model.PaymentReconcileActionSkippedStore:
		self.skipped = append(self.skipped, store)
		self.storeResult(store).Skipped = true
	case model.PaymentReconcileActionPollRearmed, model.PaymentReconcileActionWouldRearmPoll:
		self.storeResult(store).PollsRearmed += 1
	}
	if err := addPaymentReconciliationEvent(self.connOwner, self.clientSession.Ctx, &model.PaymentReconciliationEvent{
		RunId:     self.runId,
		Store:     store,
		NetworkId: networkId,
		Action:    action,
		Evidence:  evidence,
		Details:   details,
		DryRun:    self.dryRun,
	}); err != nil {
		// the audit trail must never turn a completed repair into a failed run
		glog.Errorf("[reconcile]could not record %s/%s event: %s\n", store, action, err)
		return false
	}
	return true
}

// recordCreditUnfulfillable is the narrow exception to record's best-effort
// contract, for the x402 leg, whose record resolves the settled_not_granted
// event it was written for, so each payment is recorded once. This event is
// the only durable handle for a paid purchase whose destination is deleted or
// unresolved. If it is not persisted, count a store error so the watermark
// stays fixed and the next run retries it. Completed credits/ends/metadata
// repairs retain their existing best-effort audit behavior: their durable
// business writes must not be re-executed merely because the secondary audit
// insert failed.
func (self *paymentReconcileRun) recordCreditUnfulfillable(store string, evidence string, reason string) {
	if !self.record(
		store,
		model.PaymentReconcileActionCreditUnfulfillable,
		nil,
		evidence,
		map[string]any{"reason": reason, "leg": "credit"},
	) {
		self.countStoreError(store)
	}
}

// recordStripeCreditUnfulfillable records a paid Stripe invoice the credit
// leg cannot credit (details must carry "reason": destination_deleted,
// destination_unresolved, or credit_error once its bounded retry is spent),
// with the store identities support needs to place the payment. It is a
// disposition, written once per invoice like recordCreditUnfulfillableOnce:
// a later pass that lists the invoice again (the listing's overlap) adds
// nothing. Before, every pass that listed it wrote another row.
//
// It is the narrow exception to record's best-effort contract: the event is
// the only durable handle for the payment, so a write that fails counts a
// store error, the watermark stays fixed and the next pass writes it.
// Completed credits, ends and metadata repairs keep their best-effort audit:
// their durable business writes must not be re-executed merely because the
// secondary audit insert failed. A dry run writes its dry_run row on every
// pass, and counts the same error when that write fails.
func (self *paymentReconcileRun) recordStripeCreditUnfulfillable(evidence string, details map[string]any) {
	store := model.SubscriptionMarketStripe
	details["leg"] = "credit"
	if self.dryRun {
		if !self.record(store, model.PaymentReconcileActionCreditUnfulfillable, nil, evidence, details) {
			self.countStoreError(store)
		}
		return
	}
	self.recordOnce(store, model.PaymentReconcileActionCreditUnfulfillable, nil, evidence, details)
}

var addPaymentReconciliationEventOnce = model.AddPaymentReconciliationEventOnceInConn

// recordCreditUnfulfillableOnce records a paid store purchase whose owner the
// reconciler cannot establish (details must carry "reason"). The reconciler
// never guesses an owner; the event is the durable handle the owner acts on.
// It is a disposition, not a per-run failure, so it is written once per store
// object: later runs that see the same purchase add nothing. A dry run writes
// its dry_run row like every dry-run event.
func (self *paymentReconcileRun) recordCreditUnfulfillableOnce(
	store string,
	networkId *server.Id,
	evidence string,
	details map[string]any,
) {
	details["leg"] = "credit"
	self.recordOnce(store, model.PaymentReconcileActionCreditUnfulfillable, networkId, evidence, details)
}

// recordOnce writes a terminal disposition (credit_unfulfillable,
// unknown_to_store, a Bitcoin credit that left the chain) once per store
// object: later runs that see the same object add nothing. A dry run writes
// its dry_run row like every dry-run event. recorded = false when the row
// could not be written (a store error, so the next run writes it); a caller
// that moves the object out of later runs' sight does so only once it is
// recorded.
func (self *paymentReconcileRun) recordOnce(
	store string,
	action string,
	networkId *server.Id,
	evidence string,
	details map[string]any,
) (recorded bool) {
	networkId = paymentReconcileEventNetwork(store, networkId)
	if self.dryRun {
		return self.record(store, action, networkId, evidence, details)
	}
	if _, err := addPaymentReconciliationEventOnce(self.connOwner, self.clientSession.Ctx, &model.PaymentReconciliationEvent{
		RunId:     self.runId,
		Store:     store,
		NetworkId: networkId,
		Action:    action,
		Evidence:  evidence,
		Details:   details,
	}); err != nil {
		// the only durable handle was not written: count a store error so the
		// run shows it and the next run writes it
		glog.Errorf("[reconcile]could not record %s/%s event: %s\n", store, action, err)
		self.countStoreError(store)
		return false
	}
	return true
}

// The reason of a Stripe invoice's credit errors, which spend its bounded
// retry, and of the credit_unfulfillable disposition the retry ends in
// (stripeCreditErrorRetrySpent).
const stripeCreditErrorReason = "credit_error"

// Terminal destination exceptions retain durable disposition evidence, once
// per invoice. Every other failure (provider, schema, local persistence, a
// malformed or conflicting destination) is an error that holds the
// watermark, so the next pass retries the invoice, until the invoice's
// bounded retry is spent (stripeCreditErrorRetrySpent).
func (self *paymentReconcileRun) recordStripeCreditError(invoice *StripeEventInvoiceObject, err error) {
	evidence := invoice.Id
	var unresolved *stripeInvoiceDestinationUnresolvedError
	switch {
	case errors.Is(err, model.ErrPaymentNetworkNotFound):
		self.recordStripeCreditUnfulfillable(evidence, map[string]any{"reason": "destination_deleted"})
	case errors.As(err, &unresolved):
		// a paid invoice that names no network (S11: no customer-email guess)
		details := unresolved.details()
		details["amount_total"] = invoice.Total
		details["currency"] = invoice.Currency
		self.recordStripeCreditUnfulfillable(evidence, details)
	case errors.Is(err, errStripeInvoiceDestinationUnresolved):
		self.recordStripeCreditUnfulfillable(evidence, map[string]any{"reason": "destination_unresolved"})
	default:
		details := map[string]any{
			"error":  err.Error(),
			"leg":    "credit",
			"reason": stripeCreditErrorReason,
		}
		if self.stripeCreditErrorRetrySpent(invoice, details) {
			return
		}
		self.record(
			model.SubscriptionMarketStripe,
			model.PaymentReconcileActionError,
			nil,
			evidence,
			details,
		)
	}
}

// stripeCreditErrorRetrySpent applies the bounded retry to a paid invoice whose
// credit failed with an error (details: the error event's), as appleUnknownToStore
// does to an App Store renewal the store does not know. Within the retry
// (PaymentReconcileSettings.StripeCreditErrorRetryRuns runs within
// StripeCreditErrorRetryLookback) it returns false, and the caller records the
// error, which holds the watermark: the next pass lists the invoice again, so a
// failure that clears is credited as usual. On the run that spends the last
// retry, and on every run once the invoice's disposition is recorded, it
// records credit_unfulfillable (credit_error, with the last error) once and
// returns true: the invoice is no longer a store error, and the watermark
// moves past it.
//
// Before, an invoice whose credit failed on every pass, such as one whose
// subscription names a malformed network id or whose checkout sessions name
// two networks, held the watermark forever: every later pass listed a longer
// window, and the store's errors never cleared. A credit_unfulfillable
// already recorded for the invoice, for any reason, is its disposition.
// Nothing is credited from it; support credits the invoice once its
// destination is fixed (the invoice.paid webhook resent from Stripe).
func (self *paymentReconcileRun) stripeCreditErrorRetrySpent(
	invoice *StripeEventInvoiceObject,
	details map[string]any,
) bool {
	settings := self.runSettings()
	// the runs that spent the retry: within the lookback, or all of them
	since := time.Time{}
	if 0 < settings.StripeCreditErrorRetryLookback {
		since = self.now.Add(-settings.StripeCreditErrorRetryLookback)
	}
	recorded, errorRuns := model.GetPaymentReconcileRetryInConn(
		self.connOwner,
		self.clientSession.Ctx,
		model.SubscriptionMarketStripe,
		invoice.Id,
		model.PaymentReconcileActionCreditUnfulfillable,
		stripeCreditErrorReason,
		since,
	)
	// this run's failure is one more attempt
	if !recorded && errorRuns+1 < settings.StripeCreditErrorRetryRuns {
		return false
	}
	if !recorded {
		disposition := map[string]any{
			"reason":       stripeCreditErrorReason,
			"error":        details["error"],
			"error_runs":   errorRuns + 1,
			"amount_total": invoice.Total,
			"currency":     invoice.Currency,
		}
		self.recordStripeCreditUnfulfillable(invoice.Id, disposition)
	}
	return true
}

// spend takes one unit of the current leg's API budget. false means the budget
// is exhausted, or the run's time budget has passed: stop the leg's work for
// this run (its next run continues where its checkpoint or the watermark left
// off). The store's other legs keep their own budgets.
func (self *paymentReconcileRun) spend(store string) bool {
	deadline := self.pastDeadline()
	if self.budget <= 0 || deadline {
		detail := self.storeDetail(store)
		detail["budget_exhausted"] = true
		self.storeResult(store).BudgetExhausted = true
		if self.leg != nil {
			self.leg.exhausted = true
			if deadline {
				self.leg.deadline = true
			}
		}
		return false
	}
	self.budget -= 1
	return true
}

// examine counts one store object considered this run (a listed invoice, a
// renewal row, a purchase token, an unfulfilled payment, a credited
// signature): the denominator an audit reads the repair counts against.
func (self *paymentReconcileRun) examine(store string) {
	summary := self.storeResult(store)
	summary.Examined += 1
	self.storeDetail(store)["examined"] = summary.Examined
}

// countSandbox counts one examined store object that only the store's sandbox
// environment knows. The count is folded into the heartbeat row, so these
// renewals stay visible without an audit row each run.
func (self *paymentReconcileRun) countSandbox(store string) {
	summary := self.storeResult(store)
	summary.Sandbox += 1
	self.storeDetail(store)["sandbox"] = summary.Sandbox
}

// countUnknownToStore counts one examined store object the store does not
// know, past the bounded retry. The count is folded into the heartbeat row,
// so the object stays visible every run after its one unknown_to_store row.
func (self *paymentReconcileRun) countUnknownToStore(store string) {
	summary := self.storeResult(store)
	summary.UnknownToStore += 1
	self.storeDetail(store)[model.PaymentReconcileActionUnknownToStore] = summary.UnknownToStore
}

// Counts one examined renewal kept on the paid time of a canceled
// subscription. A kept window writes no event of its own, so the count is
// folded into the heartbeat row.
func (self *paymentReconcileRun) countCanceledPaidThrough(store string) {
	summary := self.storeResult(store)
	summary.CanceledPaidThrough += 1
	self.storeDetail(store)["canceled_paid_through"] = summary.CanceledPaidThrough
}

// creditAction names the audit action for a credit repair: the real action,
// or its would_ dry-run form.
func (self *paymentReconcileRun) creditAction() string {
	if self.dryRun {
		return model.PaymentReconcileActionWouldCredit
	}
	return model.PaymentReconcileActionCredited
}

func (self *paymentReconcileRun) repairEntitlement(
	store string,
	renewal *model.ReconcileSubscriptionRenewal,
	evidence string,
	details map[string]any,
) {
	repaired, err := model.RepairReconciledProEntitlementInConn(self.connOwner,
		self.clientSession.Ctx,
		store,
		renewal,
		self.now,
		self.dryRun,
	)
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			&renewal.NetworkId,
			evidence,
			map[string]any{"error": err.Error(), "leg": "entitlement_repair"},
		)
		return
	}
	if !repaired {
		return
	}
	action := model.PaymentReconcileActionEntitlementRepaired
	if self.dryRun {
		action = model.PaymentReconcileActionWouldRepairEntitlement
	}
	self.record(store, action, &renewal.NetworkId, evidence, details)
}

// paymentReconcileEndScope names the one store object the store reported
// over: the transactions it paid with (Stripe invoice ids, App Store
// transaction ids, Solana references) or its Play purchase token. An end
// touches only the renewals that object paid for; a network's other
// subscriptions in the same market keep their paid windows.
type paymentReconcileEndScope struct {
	transactionIds []string
	purchaseToken  string
}

// end applies the "store says it is already over" repair to exactly the
// scoped store object -- or, in a dry run, records the would_end without
// touching anything. Callers apply the cancelled ≠ expired rule and the
// end_time > now check BEFORE calling, so a would_end names exactly the
// entitlement a real run would have ended.
func (self *paymentReconcileRun) end(
	store string,
	networkId server.Id,
	scope paymentReconcileEndScope,
	evidence string,
	details map[string]any,
) {
	// the audit row names exactly what the end touched
	if 0 < len(scope.transactionIds) {
		details["transaction_ids"] = scope.transactionIds
	}
	if self.dryRun {
		self.record(store, model.PaymentReconcileActionWouldEnd, &networkId, evidence, details)
		return
	}
	var ended bool
	var err error
	if scope.purchaseToken != "" {
		ended, err = model.EndReconciledEntitlementForNetworkPurchaseTokenInConn(self.connOwner, self.clientSession.Ctx, networkId, store, scope.purchaseToken, self.now)
	} else {
		ended, err = model.EndReconciledEntitlementForNetworkTransactionsInConn(self.connOwner, self.clientSession.Ctx, networkId, store, scope.transactionIds, self.now)
	}
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			&networkId,
			evidence,
			map[string]any{"error": err.Error(), "leg": "end"},
		)
		return
	}
	if ended {
		self.record(store, model.PaymentReconcileActionEnded, &networkId, evidence, details)
	}
}

func (self *paymentReconcileRun) storeResult(store string) *PaymentReconcileStoreResult {
	summary, ok := self.storeResults[store]
	if !ok {
		summary = &PaymentReconcileStoreResult{}
		self.storeResults[store] = summary
	}
	return summary
}

func (self *paymentReconcileRun) storeDetail(store string) map[string]any {
	detail, ok := self.storeDetails[store]
	if !ok {
		detail = map[string]any{}
		self.storeDetails[store] = detail
	}
	return detail
}

// sinceWatermark is where the store's incremental listing starts: the stored
// watermark (backed off one hour so boundary objects are never missed -- the
// crediting gates absorb the overlap), or the full reconcile window on the
// first run.
func (self *paymentReconcileRun) sinceWatermark(store string) time.Time {
	if watermark, ok := model.GetPaymentReconcileWatermarkInConn(self.connOwner, self.clientSession.Ctx, store); ok {
		return watermark.Add(-1 * time.Hour)
	}
	return self.now.Add(-paymentReconcileWindow)
}

// ErrPaymentReconcileRunInProgress: another real reconcile run holds the
// run-level advisory lock. The task system treats the error like any task
// failure and reschedules with backoff; a CLI caller reports it and exits.
var ErrPaymentReconcileRunInProgress = errors.New("another payment reconciliation run is in progress")

// paymentReconcileRunLockKey names the run-level advisory lock every real
// (non-dry) run holds for its whole duration. The task system's
// RunOnce("payment_reconciliation") serializes task-scheduled runs against
// each other, but a manual bringyourctl run is outside the task system: this
// lock is what makes CLI-vs-task interleaving impossible regardless of entry
// point.
const paymentReconcileRunLockKey = "payment_reconciliation_run"

// RunPaymentReconciliation is one reconcile pass over every store with
// the default options (the hourly task's entry point). Always returns a
// result: a store failing (or panicking) is recorded and the other stores
// still run.
func RunPaymentReconciliation(clientSession *session.ClientSession) (*PaymentReconcileRunResult, error) {
	return RunPaymentReconciliationWithOptions(clientSession, nil)
}

// RunPaymentReconciliationWithOptions is RunPaymentReconciliation with
// dry-run and store selection (the bringyourctl entry point). nil options =
// defaults.
func RunPaymentReconciliationWithOptions(
	clientSession *session.ClientSession,
	options *PaymentReconcileRunOptions,
) (*PaymentReconcileRunResult, error) {
	if options == nil {
		options = &PaymentReconcileRunOptions{}
	}

	if options.DryRun {
		// a dry run writes nothing, so it cannot interleave harmfully with a
		// real run: it runs lock-free (an audit can run while the task does)
		return runPaymentReconciliation(nil, clientSession, options), nil
	}

	// One real run at a time across all entry points: a session-level
	// advisory lock held on a direct connection for the run's whole duration
	// (the run spans many transactions and store API calls, so a tx-scoped
	// lock cannot cover it). Try-lock: a second caller reports busy instead
	// of queueing. OptNoRetry pins the callback to a single attempt -- the
	// pool must never re-run a completed reconcile pass on a dropped
	// connection. Every model operation reuses this session for its sequential
	// transactions. Retaining the lock while acquiring another PostgreSQL
	// connection can exhaust the pool before any reconciliation write starts.
	var result *PaymentReconcileRunResult
	locked := false
	server.MaintenanceDb(clientSession.Ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			clientSession.Ctx,
			`SELECT pg_try_advisory_lock(hashtextextended($1, 0))`,
			paymentReconcileRunLockKey,
		).Scan(&locked))
		if !locked {
			return
		}
		defer func() {
			// the connection returns to the pool, so the session lock must be
			// released explicitly -- and with a context that survives the
			// run's cancellation, or the lock would ride the pooled
			// connection and block every later run
			unlockCtx, unlockCancel := context.WithTimeout(
				context.WithoutCancel(clientSession.Ctx),
				15*time.Second,
			)
			defer unlockCancel()
			if _, err := conn.Exec(
				unlockCtx,
				`SELECT pg_advisory_unlock(hashtextextended($1, 0))`,
				paymentReconcileRunLockKey,
			); err != nil {
				// close the connection so the backend session (and with it
				// the lock) dies instead of returning to the pool locked
				glog.Errorf("[reconcile]could not release the run lock; closing the connection: %s\n", err)
				conn.Hijack().Close(unlockCtx)
			}
		}()
		result = runPaymentReconciliation(conn, clientSession, options)
	}, server.OptNoRetry())
	if !locked {
		return nil, ErrPaymentReconcileRunInProgress
	}
	// the run's lock and session are released: compute credits invoices the
	// run credited or took back get their lots now (crypto_pay_compute.go),
	// and so do x402 compute credits payments settled but not credited
	// (x402_compute.go), the agents' compute credit still waiting
	// (x402_compute_credit_ledger.go), the App Store's compute tiers whose
	// notices were lost (payment_reconcile_apple_products.go), the compute
	// orders Google Play voided (payment_reconcile_play_voided.go), and the
	// Stripe payments of compute credit that went back (team_stripe_refund.go)
	CryptoComputeLotSweep(clientSession.Ctx)
	X402ComputeLotSweep(clientSession.Ctx)
	X402ComputeCreditDrain(clientSession.Ctx)
	appleHistoryComputeSettle(clientSession.Ctx, result.RunId, result.appleCompute)
	playVoidedComputeSettle(clientSession.Ctx, result.RunId, result.playCompute)
	stripeComputeReversalSettle(clientSession, result.RunId, result.stripeCompute)
	return result, nil
}

// paymentReconcileStoreLeg is one store's pass of a reconciliation run.
type paymentReconcileStoreLeg struct {
	store          string
	hasCredentials func() bool
	// reconcile returns complete = false when it stopped early (budget);
	// the watermark only advances on a complete, error-free pass. A store
	// with its own legs (paymentReconcileStoreOwnLegs) begins each of them;
	// any other store's pass is the one leg paymentReconcileLegAll.
	reconcile func(run *paymentReconcileRun, since time.Time) (complete bool, err error)
}

// paymentReconcileStoreLegs are the stores' legs, one per
// model.PaymentReconcileStores entry in its order (a test holds them to it),
// made for each run.
func paymentReconcileStoreLegs() []paymentReconcileStoreLeg {
	return []paymentReconcileStoreLeg{
		{store: model.SubscriptionMarketStripe, hasCredentials: stripeReconcileHasCredentials, reconcile: reconcileStripe},
		{store: model.SubscriptionMarketApple, hasCredentials: appleReconcileHasCredentials, reconcile: reconcileApple},
		{store: model.SubscriptionMarketGoogle, hasCredentials: playReconcileHasCredentials, reconcile: reconcilePlay},
		{store: model.SubscriptionMarketSolana, hasCredentials: solanaReconcileHasCredentials, reconcile: reconcileSolana},
		{store: model.SubscriptionMarketX402, hasCredentials: x402ReconcileHasCredentials, reconcile: reconcileX402},
		{store: model.SubscriptionMarketMonero, hasCredentials: moneroReconcileHasCredentials, reconcile: reconcileMonero},
		{store: model.SubscriptionMarketZcash, hasCredentials: zcashReconcileHasCredentials, reconcile: reconcileZcash},
		{store: model.SubscriptionMarketBittensor, hasCredentials: cryptoRailReconcileHasCredentials, reconcile: reconcileBittensor},
		{store: model.SubscriptionMarketBitcoin, hasCredentials: cryptoRailReconcileHasCredentials, reconcile: reconcileBitcoin},
		{store: model.SubscriptionMarketEthereum, hasCredentials: cryptoRailReconcileHasCredentials, reconcile: reconcileEthereum},
	}
}

func runPaymentReconciliation(
	connOwner server.PgConn,
	clientSession *session.ClientSession,
	options *PaymentReconcileRunOptions,
) *PaymentReconcileRunResult {
	now := server.NowUtc()
	if options.clock != nil {
		now = options.clock()
	}
	run := &paymentReconcileRun{
		clientSession:                        clientSession,
		connOwner:                            connOwner,
		runId:                                server.NewId(),
		now:                                  now,
		dryRun:                               options.DryRun,
		solanaReceiverSweepSettings:          options.SolanaReceiverSweepSettings,
		solanaUnfulfilledAmountMatchSettings: options.SolanaUnfulfilledAmountMatchSettings,
		solanaUnfulfilledReferenceSettings:   options.SolanaUnfulfilledReferenceSettings,
		settings:                             options.Settings,
		clock:                                options.clock,
		storeDetails:                         map[string]map[string]any{},
		storeResults:                         map[string]*PaymentReconcileStoreResult{},
	}
	if run.solanaReceiverSweepSettings == nil {
		run.solanaReceiverSweepSettings = DefaultSolanaReceiverSweepSettings()
	}
	if run.solanaUnfulfilledAmountMatchSettings == nil {
		run.solanaUnfulfilledAmountMatchSettings = DefaultSolanaUnfulfilledAmountMatchSettings()
	}
	if run.solanaUnfulfilledReferenceSettings == nil {
		run.solanaUnfulfilledReferenceSettings = DefaultSolanaUnfulfilledReferenceSettings()
	}
	if runTimeBudget := run.runSettings().RunTimeBudget; 0 < runTimeBudget {
		run.deadline = run.now.Add(runTimeBudget)
	}

	stores := paymentReconcileStoreLegs()
	if 0 < len(options.Stores) {
		selected := map[string]bool{}
		for _, store := range options.Stores {
			selected[store] = true
		}
		stores = slices.DeleteFunc(stores, func(storeReconcile paymentReconcileStoreLeg) bool {
			return !selected[storeReconcile.store]
		})
	}

	for _, storeReconcile := range stores {
		if !storeReconcile.hasCredentials() {
			glog.Infof("[reconcile]%s: no credentials in this env; skipping\n", storeReconcile.store)
			run.record(
				storeReconcile.store,
				model.PaymentReconcileActionSkippedStore,
				nil,
				"",
				map[string]any{"reason": "missing_credentials"},
			)
			continue
		}

		since := run.sinceWatermark(storeReconcile.store)
		watermarkErrorsBefore := run.watermarkErrorCount(storeReconcile.store)
		if _, ownLegs := paymentReconcileStoreOwnLegs[storeReconcile.store]; !ownLegs {
			run.beginLeg(storeReconcile.store, paymentReconcileLegAll, true)
		} else {
			// the store begins each of its legs; a spend before the first one
			// has no budget
			run.endLeg()
			run.budget = 0
		}

		// one store's failure -- error or panic -- never stops the others
		func() {
			defer func() {
				if r := recover(); r != nil {
					glog.Errorf("[reconcile]%s: panic: %v\n", storeReconcile.store, r)
					run.record(
						storeReconcile.store,
						model.PaymentReconcileActionError,
						nil,
						"",
						map[string]any{"panic": fmt.Sprintf("%v", r)},
					)
				}
			}()
			// the store's last leg, or the leg a panic left
			defer run.endLeg()

			complete, err := storeReconcile.reconcile(run, since)
			// a store's returned error is recorded after its legs end, so it
			// holds the watermark whichever leg returned it
			run.endLeg()
			if err != nil {
				glog.Errorf("[reconcile]%s: %s\n", storeReconcile.store, err)
				run.record(
					storeReconcile.store,
					model.PaymentReconcileActionError,
					nil,
					"",
					map[string]any{"error": err.Error()},
				)
			} else if paymentReconcileStoreCanAdvanceWatermark(
				complete,
				run.dryRun,
				watermarkErrorsBefore,
				run.watermarkErrorCount(storeReconcile.store),
			) {
				// the next run's listing starts here (minus the overlap
				// backoff); a dry run never advances the watermark -- the
				// un-eaten window is what the later real run reconciles
				if err := model.SetPaymentReconcileWatermarkInConn(connOwner, clientSession.Ctx, storeReconcile.store, run.completedWatermarkTime(storeReconcile.store)); err != nil {
					glog.Errorf("[reconcile]%s: could not advance watermark: %s\n", storeReconcile.store, err)
				}
			}
		}()
	}
	if !run.dryRun {
		observePaidTwice(clientSession.Ctx, connOwner)
		paymentReconcileRunTimestamp.Set(float64(server.NowUtc().Unix()))
	}

	// every run leaves a heartbeat -- a run that repaired nothing writes ONLY
	// this row, and a missing heartbeat is how an operator sees the task died
	heartbeatDetails := map[string]any{
		"credited":              run.credited,
		"ended":                 run.ended,
		"entitlements_repaired": run.entitlementsRepaired,
		"errors":                run.errors,
	}
	if run.dryRun {
		heartbeatDetails["dry_run"] = true
	}
	if 0 < len(run.skipped) {
		heartbeatDetails["skipped_stores"] = run.skipped
	}
	if 0 < len(run.storeDetails) {
		heartbeatDetails["stores"] = run.storeDetails
	}
	run.record(
		model.PaymentReconcileStoreAll,
		model.PaymentReconcileActionHeartbeat,
		nil,
		"",
		heartbeatDetails,
	)

	return &PaymentReconcileRunResult{
		RunId:                run.runId,
		DryRun:               run.dryRun,
		Credited:             run.credited,
		Ended:                run.ended,
		EntitlementsRepaired: run.entitlementsRepaired,
		Errors:               run.errors,
		SkippedStores:        run.skipped,
		StoreResults:         run.storeResults,
		appleCompute:         run.appleCompute,
		playCompute:          run.playCompute,
		stripeCompute:        run.stripeCompute,
	}
}

// ----- stripe -----
//
// decision table (observed store state -> action):
//
//	paid subscription invoice since watermark, not in stripe_invoice ledger -> credit
//	    (through stripeHandleInvoicePaid, gated by the ledger)
//	invoice made before the watermark and paid since (its invoice.paid
//	    event), not in the ledger                                              -> credit
//	    (the same path; a Smart Retry, a bank debit, a manual payment)
//	its payment refunded in full, or disputed with the funds withdrawn,
//	    before the credit (refund_unmatched in the stripe_refund ledger)       -> nothing
//	    the credit is withheld, recorded once (credit_withheld); a partial
//	    refund credits
//	deleted or unresolved destination                                         -> nothing
//	    recorded once (credit_unfulfillable)
//	any other credit failure                                                  -> error
//	    which holds the watermark, so the next pass retries it; past its
//	    bounded retry, recorded once (credit_unfulfillable, credit_error)
//	subscription status canceled / incomplete_expired / unpaid, renewal active -> end
//	    that invoice's renewal only (every open renewal is checked against its
//	    own invoice's subscription; a network's other subscriptions keep theirs)
//	canceled on request inside the invoice's paid period, its charge neither
//	    refunded nor disputed                                                  -> nothing
//	    until the paid period ends, then end (a cancel gives no money back,
//	    and the manual-payment grace is for renewals that may yet be paid)
//	over, inside the invoice's paid period, which a won dispute gave back      -> nothing
//	    until the paid period ends, then end (the server cancels the
//	    subscription with the chargeback, stripe_refund_cancel.go)
//	unpaid, or canceled for payment_failed, exact paid window whose invoice
//	    took payment                                                           -> nothing
//	    through the manual-payment grace
//	unpaid, or canceled for payment_failed, a window no payment paid for (a
//	    trial)                                                                 -> end
//	    (owner, 2026-11-13: no grace for a network that never paid)
//	past_due (or another state short of active) on a window no payment paid
//	    for, a day past its period                                             -> end
//	    (the free period's grace, subscription_stripe_grace.go)
//	a refund or a dispute of an invoice's charge no webhook processed          -> end
//	    that invoice's window (a full refund, a dispute with the funds
//	    withdrawn), through the webhook's gate; a partial refund ends nothing
//	    (the refund leg, payment_reconcile_stripe_refunds.go)
//	status active + cancel_at_period_end (time remaining)                      -> nothing
//	a card gift order still pending whose Checkout session is paid             -> fulfil
//	    (through stripeFulfillGiftCheckoutInConn, the webhook's path; the gift
//	    leg, payment_reconcile_gift.go, has the gift rows of this table)
//	anything else                                                              -> nothing
//
// Four legs, each with its own budget (payment_reconcile_budget.go): the gift
// orders, the invoice listing, the refunds and disputes no webhook processed
// (payment_reconcile_stripe_refunds.go) and the open renewals, so none of them
// runs the others out of calls. The store's watermark is the listing's: it advances to
// a listing pass's start once the pass completes with no error in it, whatever
// the other legs did, so a gift order or an open renewal that keeps failing
// never holds it (their failures are still the store's errors). The listing
// and the renewals leave checkpoints, and each run continues them where the
// last one stopped.
func reconcileStripe(run *paymentReconcileRun, since time.Time) (bool, error) {
	store := model.SubscriptionMarketStripe

	// the gift leg: card gift orders still pending whose Checkout session
	// Stripe says is paid, a missed checkout.session.completed
	// (payment_reconcile_gift.go). It keeps its own call cap, and an order's
	// failure never holds the watermark.
	run.beginLeg(store, paymentReconcileLegGiftCheckouts, false)
	reconcileStripeGiftCheckouts(run)

	// leg 1: store-side listing -- paid invoices created, or paid, since the
	// watermark whose credit never landed (the lost invoice.paid repair)
	run.beginLeg(store, paymentReconcileLegInvoices, true)
	listingComplete := run.reconcileStripeInvoices(since)

	// the refund leg: refunds and disputes no webhook processed, each through
	// the webhook's gate (payment_reconcile_stripe_refunds.go). Before the
	// renewals, so a long renewal cycle never runs it out of the run's time.
	// It keeps its own window, so its failures never hold the watermark.
	run.beginLeg(store, paymentReconcileLegRefunds, false)
	run.reconcileStripeRefunds()

	// leg 2: server-side -- for every open renewal, does Stripe agree the
	// subscription that paid for it is still alive?
	run.beginLeg(store, paymentReconcileLegRenewals, false)
	run.reconcileStripeRenewals()
	// leg 3, on the renewals' budget: a Team subscription whose
	// customer.subscription.deleted was lost (team_stripe_events.go). As with
	// the renewals, its failures never hold the watermark.
	if _, err := reconcileStripeTeamSubscriptions(run); err != nil {
		run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{"leg": "team_subscriptions", "error": err.Error()})
	}
	run.endLeg()

	return listingComplete, nil
}

// The invoice listing's checkpoint. PassStart is set while a pass is in
// progress: a run left it before it listed every paid invoice created since
// PassSince and every invoice.paid event since PassSince.
type stripeInvoicesCheckpoint struct {
	// the pass's window starts here (created at or after)
	PassSince *time.Time `json:"pass_since,omitempty"`
	// when the pass began: the watermark it advances to once complete
	PassStart *time.Time `json:"pass_start,omitempty"`
	// the last invoice the pass handled; "" when it handled none yet
	StartingAfter string `json:"starting_after,omitempty"`
	// the pass listed every paid invoice of its window and reads the
	// invoice.paid events
	InvoicesDone bool `json:"invoices_done,omitempty"`
	// the last invoice.paid event the pass handled; "" when it handled none
	// yet
	EventsAfter string `json:"events_after,omitempty"`
	// the pass's errors so far: a pass with any completes without moving the
	// watermark, so the next pass lists its window again
	PassErrors int `json:"pass_errors,omitempty"`
	// the run's invoices examined, for the operator
	Examined int `json:"examined"`
	// the run completed a pass
	Complete bool `json:"complete,omitempty"`
}

// reconcileStripeInvoices is the listing leg, whose pass reads two listings
// over its window, newest first, and credits each paid invoice through the
// webhook's path when its credit never landed:
//
//   - the paid invoices created since the watermark;
//   - the invoice.paid events since the watermark, for the invoices created
//     before it: an invoice paid well after it was made (a Smart Retry, a
//     bank debit that clears days later, a manual payment inside the
//     manual-payment grace). Stripe lists invoices by when they were made, so
//     once the watermark passed an invoice's creation the first listing never
//     showed it again: its lost invoice.paid credited nothing, the renewal
//     leg checks only credited invoices, and the dunning sweep resolves a paid
//     invoice without crediting it. Stripe keeps 30 days of events. An
//     invoice made inside the window is the first listing's, and its event
//     is passed over.
//
// A pass the budget cuts short is continued by the next run from the leg's
// checkpoint, over the same window after the last invoice or event handled;
// before, every run started again at the newest invoice, and from 2026-12-03
// spent its whole budget on the last day's held trial invoices without
// reaching the rest. true when the run completed a pass with no error in it:
// the watermark advances to the pass's start, so the invoices made or paid
// while it ran are in the next pass.
func (self *paymentReconcileRun) reconcileStripeInvoices(since time.Time) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe

	passSince := since
	passStart := self.now
	passErrors := 0
	startingAfter := ""
	invoicesDone := false
	eventsAfter := ""
	checkpoint := &stripeInvoicesCheckpoint{}
	resumed := self.readCheckpoint(store, paymentReconcileLegInvoices, checkpoint) &&
		checkpoint.PassSince != nil && checkpoint.PassStart != nil
	if resumed {
		// a pass a run left: the same window, after the last invoice or event
		// it handled
		passSince = *checkpoint.PassSince
		passStart = *checkpoint.PassStart
		passErrors = checkpoint.PassErrors
		startingAfter = checkpoint.StartingAfter
		invoicesDone = checkpoint.InvoicesDone
		eventsAfter = checkpoint.EventsAfter
	}
	examinedBefore := self.storeResult(store).Examined
	errorsBefore := self.watermarkErrorCount(store)
	// a page Stripe did not serve: listed again by the next run, so not an
	// error of the pass
	listErrors := 0
	complete := false
	restart := false
	// where the pass continues: the last invoice it handled
	lastHandled := startingAfter

	// reads one page of a listing (listName), after the object id after; ok
	// false when the page was not served: an error recorded, or the budget
	// spent
	listPage := func(listName string, after string, read func() (any, error)) (any, bool) {
		if !self.spend(store) {
			return nil, false
		}
		// a transient failure is sent once more (payment_reconcile_retry.go)
		page, err := paymentReconcileStoreCall(self, store, read)
		if err != nil {
			glog.Errorf("[reconcile]%s: list %s: %s\n", store, listName, err)
			self.record(
				store,
				model.PaymentReconcileActionError,
				nil,
				"",
				map[string]any{"error": fmt.Sprintf("list %s: %s", listName, err), "leg": "list"},
			)
			listErrors += 1
			var statusErr *server.HttpStatusError
			if after != "" && errors.As(err, &statusErr) &&
				400 <= statusErr.StatusCode && statusErr.StatusCode < 500 &&
				statusErr.StatusCode != http.StatusTooManyRequests {
				// Stripe refuses to list after the checkpoint's object: the
				// next run begins the pass again rather than ask the same
				restart = true
			}
			return nil, false
		}
		return page, true
	}

	func() {
		for !invoicesDone {
			listUrl := fmt.Sprintf(
				"%s/v1/invoices?%s",
				stripeApiBaseUrl,
				url.Values{
					"status":       []string{"paid"},
					"created[gte]": []string{fmt.Sprintf("%d", passSince.Unix())},
					"limit":        []string{"100"},
				}.Encode(),
			)
			if lastHandled != "" {
				listUrl = fmt.Sprintf("%s&starting_after=%s", listUrl, url.QueryEscape(lastHandled))
			}
			page, ok := listPage("invoices", lastHandled, func() (any, error) {
				return server.HttpGetRequireStatusOk[*stripeReconcileInvoiceList](
					ctx,
					listUrl,
					stripeAuthHeader,
					server.ResponseJsonObject[*stripeReconcileInvoiceList],
				)
			})
			if !ok {
				return
			}
			invoiceList := page.(*stripeReconcileInvoiceList)

			for _, invoice := range invoiceList.Data {
				if invoice.Id == "" {
					continue
				}
				if !self.isolatePurchase(store, nil, invoice.Id, func() bool {
					return self.reconcileStripeInvoice(invoice)
				}) {
					// out of budget before the invoice was done: the next run
					// starts at it
					return
				}
				lastHandled = invoice.Id
			}

			if !invoiceList.HasMore || len(invoiceList.Data) == 0 {
				invoicesDone = true
			}
		}

		for {
			listUrl := fmt.Sprintf(
				"%s/v1/events?%s",
				stripeApiBaseUrl,
				url.Values{
					"type":         []string{stripeEventTypeInvoicePaid},
					"created[gte]": []string{fmt.Sprintf("%d", passSince.Unix())},
					"limit":        []string{"100"},
				}.Encode(),
			)
			if eventsAfter != "" {
				listUrl = fmt.Sprintf("%s&starting_after=%s", listUrl, url.QueryEscape(eventsAfter))
			}
			page, ok := listPage("invoice.paid events", eventsAfter, func() (any, error) {
				return server.HttpGetRequireStatusOk[*stripeReconcileInvoicePaidEventList](
					ctx,
					listUrl,
					stripeAuthHeader,
					server.ResponseJsonObject[*stripeReconcileInvoicePaidEventList],
				)
			})
			if !ok {
				return
			}
			eventList := page.(*stripeReconcileInvoicePaidEventList)

			for _, event := range eventList.Data {
				if event == nil || event.Id == "" {
					continue
				}
				if invoice := event.lateInvoice(passSince); invoice != nil {
					if !self.isolatePurchase(store, nil, invoice.Id, func() bool {
						return self.reconcileStripeInvoice(invoice)
					}) {
						// out of budget before the invoice was done: the next
						// run starts at its event
						return
					}
				}
				eventsAfter = event.Id
			}

			if !eventList.HasMore || len(eventList.Data) == 0 {
				complete = true
				return
			}
		}
	}()

	passErrors += self.watermarkErrorCount(store) - errorsBefore - listErrors
	next := &stripeInvoicesCheckpoint{
		Examined: self.storeResult(store).Examined - examinedBefore,
		Complete: complete,
	}
	if !complete && !restart {
		next.PassSince = &passSince
		next.PassStart = &passStart
		next.StartingAfter = lastHandled
		next.InvoicesDone = invoicesDone
		next.EventsAfter = eventsAfter
		next.PassErrors = passErrors
	}
	// a run that begins and completes its pass leaves nothing to continue,
	// and a checkpoint that says so is already the latest
	if resumed || next.PassStart != nil {
		self.writeCheckpoint(store, paymentReconcileLegInvoices, next)
	}
	self.publishPagedLeg(store, paymentReconcileLegInvoices, passStart, -1)

	if complete && passErrors == 0 {
		self.setCompletedWatermarkTime(store, passStart)
		return true
	}
	return false
}

// reconcileStripeInvoice examines one listed paid invoice and credits it through
// the webhook's path when its credit never landed. false when the budget ran
// out before the invoice was done: nothing of it was acted on.
func (self *paymentReconcileRun) reconcileStripeInvoice(invoice *StripeEventInvoiceObject) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe

	self.examine(store)
	if _, credited := model.GetStripeInvoiceNetworkIdInConn(self.connOwner, ctx, invoice.Id); credited {
		// the webhook already handled this one
		return true
	}
	if stripeReconcileTrialInvoiceTooOld(invoice, self.now) {
		// a $0 invoice over a day old: its webhook, its report and the
		// abandoned-sheet sweep have had it, and a held one is never
		// settled into the ledger, so it is not read again every run
		return true
	}
	if !self.spend(store) {
		return false
	}
	if invoice.Total == 0 {
		// a trial's $0 invoice is credited here only as invoice.paid
		// would: never while its payment sheet waits on the card, and
		// never for a trial refused for its card
		// (subscription_stripe_card_check.go). Before this, the repair
		// credited every abandoned sheet's trial. Only invoices the
		// ledger does not hold reach this, so a window already credited
		// stays as it is (the owner, 2026-11-16: "ok just let them run
		// out"). Its two reads (the invoice, its subscription) are
		// spent from the budget.
		for range 2 {
			if !self.spend(store) {
				return false
			}
		}
		held, err := stripeReconcileTrialInvoiceHeld(invoice, self.clientSession, self.now, self.dryRun)
		if err != nil {
			self.recordStripeCreditError(invoice, err)
			return true
		}
		if held {
			return true
		}
	}
	if self.dryRun {
		credit, err := stripeResolveInvoiceCredit(invoice.Id, self.clientSession)
		if err != nil {
			self.recordStripeCreditError(invoice, err)
			return true
		}
		if credit == nil {
			// a non-subscription invoice -- the real run would do nothing
			return true
		}
		if !model.NetworkExistsInConn(self.connOwner, ctx, credit.networkId) {
			// Match the real credit's lifecycle-lock refusal without
			// consuming its ledger or pretending a different destination
			// would receive the paid invoice.
			self.recordStripeCreditUnfulfillable(invoice.Id, map[string]any{"reason": "destination_deleted"})
			return true
		}
		if reversal := model.GetStripeInvoiceReversalInConn(self.connOwner, ctx, invoice.Id); reversal != nil {
			// the real credit is withheld: its payment went back before it
			// (stripeCreditInvoicePaidInTx)
			self.record(
				store,
				model.PaymentReconcileActionCreditWithheld,
				&credit.networkId,
				invoice.Id,
				map[string]any{
					"reason":   stripeCreditWithheldReasonPaymentReversed,
					"reversal": reversal.ReversalId,
					"charge":   reversal.ChargeId,
				},
			)
			return true
		}
		if credit.team != nil && server.SidecarMg6Linked() {
			// a second live Team subscription of the network is refused, as
			// the real credit refuses it (team_stripe_duplicate.go)
			duplicate, complete, err := stripeTeamDryRunInvoice(self, credit)
			if !complete {
				return false
			}
			if err != nil {
				self.recordStripeCreditError(invoice, err)
				return true
			}
			if duplicate {
				self.recordCreditUnfulfillableOnce(store, &credit.networkId, invoice.Id, map[string]any{
					"reason": model.PaymentReconcileActionDuplicateTeamSubscription, "subscription": credit.subscriptionId,
				})
				return true
			}
		}
		self.record(
			store,
			model.PaymentReconcileActionWouldCredit,
			&credit.networkId,
			invoice.Id,
			map[string]any{
				"total":        invoice.Total,
				"subscription": credit.subscriptionId,
			},
		)
		return true
	}
	// the repair IS the webhook path: same network resolution, same
	// stripe_invoice ledger gate, so a racing late webhook delivery for
	// the same invoice credits exactly once between the two of them
	if _, err := stripeHandleInvoicePaidInConn(self.connOwner, invoice, self.clientSession); err != nil {
		self.recordStripeCreditError(invoice, err)
		return true
	}
	if networkId, credited := model.GetStripeInvoiceNetworkIdInConn(self.connOwner, ctx, invoice.Id); credited {
		self.record(
			store,
			model.PaymentReconcileActionCredited,
			&networkId,
			invoice.Id,
			map[string]any{"total": invoice.Total},
		)
	}
	// not credited and no error: a non-subscription invoice, or a credit the
	// credit path withheld and recorded (its payment went back) -- nothing to
	// do
	return true
}

// The open-renewal leg's checkpoint. CycleStart is set while a cycle is in
// progress: a run left it before it examined every open renewal.
type stripeRenewalsCheckpoint struct {
	// the last (network, invoice) pair the cycle examined; none when it
	// examined none yet
	AfterNetworkId     *server.Id `json:"after_network_id,omitempty"`
	AfterTransactionId string     `json:"after_transaction_id,omitempty"`
	// when the cycle began
	CycleStart *time.Time `json:"cycle_start,omitempty"`
	// the run's renewals examined, and the pairs the cycle has left after it,
	// for the operator
	Examined int `json:"examined"`
	Backlog  int `json:"backlog"`
	// the run completed a cycle
	Complete bool `json:"complete,omitempty"`
}

// reconcileStripeRenewals is the open-renewal leg: for every open renewal, does
// Stripe agree the subscription that paid for it is still alive? Each renewal
// is checked against its own invoice: a network can hold several
// subscriptions at once, and one subscription's end must never close
// another's paid window. An invoice can also sit on more than one network (a
// subscription moved by support), so each network's renewal is checked on its
// own.
//
// A cycle walks every open (network, invoice) pair in order, and a run the
// budget cuts short leaves a checkpoint where the next run continues. Before,
// every run read the renewals latest-ending first and stopped where the budget
// ran out, so the windows ending soonest (the trials) were reached last, and
// once the listing spent the whole budget, never.
func (self *paymentReconcileRun) reconcileStripeRenewals() {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe

	cursor := model.ReconcileStripeRenewalCursor{}
	cycleStart := self.now
	checkpoint := &stripeRenewalsCheckpoint{}
	resumed := self.readCheckpoint(store, paymentReconcileLegRenewals, checkpoint) && checkpoint.CycleStart != nil
	if resumed {
		// a cycle a run left, after the last pair it examined
		cycleStart = *checkpoint.CycleStart
		if checkpoint.AfterNetworkId != nil && checkpoint.AfterTransactionId != "" {
			cursor = model.ReconcileStripeRenewalCursor{
				NetworkId:     *checkpoint.AfterNetworkId,
				TransactionId: checkpoint.AfterTransactionId,
			}
		}
	}
	examinedBefore := self.storeResult(store).Examined
	pageSize := max(self.runSettings().RowLimit, 1)
	complete := false

	func() {
		for {
			renewals := model.GetReconcileStripeRenewalPageInConn(self.connOwner, ctx, self.now, cursor, pageSize)
			for _, renewal := range renewals {
				if !self.spend(store) {
					// out of budget: the next run starts at this pair
					return
				}
				self.examine(store)
				if !self.isolatePurchase(store, &renewal.NetworkId, renewal.TransactionId, func() bool {
					return self.reconcileStripeRenewal(renewal)
				}) {
					return
				}
				cursor = model.ReconcileStripeRenewalCursor{
					NetworkId:     renewal.NetworkId,
					TransactionId: renewal.TransactionId,
				}
			}
			if len(renewals) < pageSize {
				complete = true
				return
			}
		}
	}()

	next := &stripeRenewalsCheckpoint{
		Examined: self.storeResult(store).Examined - examinedBefore,
		Complete: complete,
	}
	if !complete {
		next.CycleStart = &cycleStart
		if !cursor.IsStart() {
			next.AfterNetworkId = &cursor.NetworkId
			next.AfterTransactionId = cursor.TransactionId
		}
		next.Backlog = model.CountReconcileStripeRenewalsAfterInConn(self.connOwner, ctx, self.now, cursor)
	}
	// a run that begins and completes its cycle leaves nothing to continue,
	// and a checkpoint that says so is already the latest
	if resumed || !complete {
		self.writeCheckpoint(store, paymentReconcileLegRenewals, next)
	}
	self.publishPagedLeg(store, paymentReconcileLegRenewals, cycleStart, next.Backlog)
}

// reconcileStripeRenewal checks one open renewal against the subscription of
// the invoice that paid for it (the decision table above), its invoice read
// already spent. false when the budget ran out before the renewal was done:
// nothing of it was acted on.
func (self *paymentReconcileRun) reconcileStripeRenewal(renewal *model.ReconcileSubscriptionRenewal) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, renewal.TransactionId)
	}

	invoiceUrl := fmt.Sprintf(
		"%s/v1/invoices/%s?expand[]=subscription",
		stripeApiBaseUrl,
		renewal.TransactionId,
	)
	// a transient failure is sent once more (payment_reconcile_retry.go)
	fullInvoice, err := paymentReconcileStoreCall(self, store, func() (*stripeReconcileInvoiceExpanded, error) {
		return server.HttpGetRequireStatusOk[*stripeReconcileInvoiceExpanded](
			ctx,
			invoiceUrl,
			func(header http.Header) {
				header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
			},
			server.ResponseJsonObject[*stripeReconcileInvoiceExpanded],
		)
	})
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			&renewal.NetworkId,
			renewal.TransactionId,
			map[string]any{"error": err.Error(), "leg": "status"},
		)
		return true
	}
	if fullInvoice.Subscription == nil {
		return true
	}
	paidPeriodEnd, paidWindow := stripeRenewalPaidPeriodEndInConn(self.connOwner, ctx, renewal, fullInvoice)
	// Preserve a verified paid window through manual-payment grace even
	// if Stripe marks the renewal unpaid or auto-cancels it early. A
	// customer-requested cancellation is not a payment failure, and a
	// window no payment paid for has no manual-payment grace.
	if paidWindow && stripeNonPaymentLeavesManualPaymentGrace(fullInvoice) {
		return true
	}
	tookPayment := stripeInvoiceTookPayment(fullInvoice.Status, fullInvoice.AmountPaid)
	if stripeSubscriptionOver(fullInvoice.Subscription.Status) {
		details := map[string]any{
			"subscription_status": fullInvoice.Subscription.Status,
			"took_payment":        tookPayment,
		}
		if reason := fullInvoice.Subscription.CancellationDetails.Reason; reason != "" {
			details["cancellation_reason"] = reason
		}
		// A won dispute gave the paid period back, and its charge stays marked
		// disputed at Stripe, so our own record of it decides.
		if paidWindow && self.now.Before(paidPeriodEnd) &&
			model.StripePaymentWonBackInConn(self.connOwner, ctx, renewal.NetworkId, renewal.TransactionId) {
			self.countCanceledPaidThrough(store)
			details["paid_period_end"] = paidPeriodEnd.UTC().Format(time.RFC3339)
			details["dispute_won"] = true
			self.repairEntitlement(store, renewal, fullInvoice.Subscription.Id, details)
			return true
		}
		// A cancel inside the paid period keeps the window this invoice
		// paid for until the period ends, unless its charge gave money back.
		// A refund or dispute also ends it through its own webhook.
		if paidWindow && stripeCancelLeavesPaidPeriod(fullInvoice, paidPeriodEnd, self.now) {
			details["paid_period_end"] = paidPeriodEnd.UTC().Format(time.RFC3339)
			// with no charge named, what came back can't be read: end, as before
			if chargeId := stripeIdFromRaw(fullInvoice.Charge); chargeId != "" {
				if !self.spend(store) {
					return false
				}
				// a transient failure is sent once more (payment_reconcile_retry.go)
				charge, err := paymentReconcileStoreCall(self, store, func() (*stripeReconcileCharge, error) {
					return stripeReconcileFetchCharge(ctx, chargeId)
				})
				if err != nil {
					// as for an invoice that can't be read: nothing ends this run
					self.record(
						store,
						model.PaymentReconcileActionError,
						&renewal.NetworkId,
						renewal.TransactionId,
						map[string]any{"error": err.Error(), "leg": "charge", "charge": chargeId},
					)
					return true
				}
				if charge.keptWholePayment() {
					self.countCanceledPaidThrough(store)
					// the paid window is confirmed, so its Pro metadata is
					// repaired as an active subscription's is
					self.repairEntitlement(store, renewal, fullInvoice.Subscription.Id, details)
					return true
				}
				details["charge"] = charge.Id
				details["charge_amount_refunded"] = charge.AmountRefunded
				details["charge_disputed"] = charge.Disputed
			}
		}
		// only the window this invoice paid for; the subscription's other
		// open invoices are checked on their own
		self.end(
			store,
			renewal.NetworkId,
			paymentReconcileEndScope{transactionIds: []string{renewal.TransactionId}},
			fullInvoice.Subscription.Id,
			details,
		)
	} else if stripeSubscriptionEntitled(fullInvoice.Subscription.Status) {
		if paidWindow {
			self.repairEntitlement(
				store,
				renewal,
				fullInvoice.Subscription.Id,
				map[string]any{"subscription_status": fullInvoice.Subscription.Status},
			)
		}
	} else if paidWindow && !tookPayment &&
		!self.now.Before(paidPeriodEnd.Add(stripeGraceSettingsFunc().periodGrace(false))) {
		// Stripe still retries the first charge after a period no payment
		// paid for (past_due): the window gets the free period's grace, as
		// one credited now does. A window credited before that carried the
		// 30-day manual-payment grace (subscription_stripe_grace.go).
		self.end(
			store,
			renewal.NetworkId,
			paymentReconcileEndScope{transactionIds: []string{renewal.TransactionId}},
			fullInvoice.Subscription.Id,
			map[string]any{
				"subscription_status": fullInvoice.Subscription.Status,
				"took_payment":        tookPayment,
				"paid_period_end":     paidPeriodEnd.UTC().Format(time.RFC3339),
			},
		)
	}
	return true
}

// The end of the paid period the invoice bills, when the renewal is exactly the
// window the invoice's credit wrote on this network: the invoice's own ledger
// network, the subscription's network metadata, and a subscription line whose
// period starts the window and either ends the period the credit recorded
// (paid_end_time), or ends the window with a grace a credit wrote. A period that
// waited for Pro paid for before it starts later, with the line's length, and
// ends where the credit recorded. paidWindow false otherwise. Reuse the caller's
// PostgreSQL session; nil selects the outer acquisition boundary.
func stripeRenewalPaidPeriodEndInConn(connOwner server.PgConn,
	ctx context.Context,
	renewal *model.ReconcileSubscriptionRenewal,
	invoice *stripeReconcileInvoiceExpanded,
) (paidPeriodEnd time.Time, paidWindow bool) {
	if invoice == nil || invoice.Subscription == nil || invoice.Id != renewal.TransactionId {
		return time.Time{}, false
	}
	ledgerNetworkId, credited := model.GetStripeInvoiceNetworkIdInConn(connOwner, ctx, renewal.TransactionId)
	if !credited || ledgerNetworkId != renewal.NetworkId {
		return time.Time{}, false
	}
	metadataNetwork := invoice.Subscription.Metadata["network_id"]
	if metadataNetwork != "" {
		metadataNetworkId, err := server.ParseId(metadataNetwork)
		if err != nil || metadataNetworkId != renewal.NetworkId {
			return time.Time{}, false
		}
	} else {
		// Legacy subscriptions predate immutable provider metadata. The exact
		// stripe_invoice ledger remains the committed credit owner.
	}
	if invoice.Lines == nil {
		return time.Time{}, false
	}
	for _, line := range invoice.Lines.Data {
		if line == nil || line.Type != "subscription" || line.Period == nil {
			continue
		}
		if line.Subscription != nil && *line.Subscription != invoice.Subscription.Id {
			continue
		}
		periodStart := time.Unix(line.Period.Start, 0)
		periodEnd := time.Unix(line.Period.End, 0)
		if periodStart.Before(renewal.StartTime) && renewal.PaidEndTime != nil &&
			renewal.PaidEndTime.Sub(renewal.StartTime) == periodEnd.Sub(periodStart) {
			return *renewal.PaidEndTime, true
		}
		if !renewal.StartTime.Equal(periodStart) {
			continue
		}
		// The recorded period matches whatever grace the window runs
		// (stripeGraceSettings). The end alone matches a window with the 30-day
		// manual-payment grace, or with the 24-hour window of the oldest paid
		// invoices and of a free period, as before paid_end_time was recorded.
		if (renewal.PaidEndTime != nil && renewal.PaidEndTime.Equal(periodEnd)) ||
			renewal.EndTime.Equal(periodEnd.Add(manualPaymentGracePeriod)) ||
			renewal.EndTime.Equal(periodEnd.Add(SubscriptionGracePeriod)) {
			return periodEnd, true
		}
	}
	return time.Time{}, false
}

// ----- apple -----
//
// decision table (App Store subscription status -> action):
//
//	1 active / 4 grace, latest transaction not in the ledger -> credit (through
//	    the apple_subscription_transaction gate)
//	4 grace                                                  -> also hold Pro to
//	    the renewal info's gracePeriodExpiresDate, with no revenue and no bytes
//	    (appleHoldGraceEntitlementInTx); 2 or 3 after it ends the hold
//	2 expired / 3 billing retry / 5 revoked, renewal active  -> end
//	    that renewal's paid window only (with its pre-ledger twin row); the
//	    network's other App Store subscriptions keep theirs
//	5 revoked, any group, whatever the others say             -> end that
//	    transaction's own open window on the network (refunded, or revoked
//	    from Family Sharing), unless it was upgraded; a network holds one
//	    window per subscription group, and an entitled group must not keep a
//	    refunded one open
//	1 active with auto-renew off (cancel at period end)      -> nothing (status
//	    stays 1 until expiry; the rule falls out of the status itself)
//	production 4040010, the sandbox knows the transaction    -> nothing (a
//	    TestFlight or App Review purchase; counted as sandbox, not an error)
//	4040010 from every accepted environment                  -> status error,
//	    retried; once it persists through appleUnknownToStoreRetryRuns runs ->
//	    unknown_to_store, recorded once and counted on the heartbeat; not an
//	    error, and nothing is credited or ended from it
//
// Subscriptions whose last credited window ended up to
// PaymentReconcileSettings.LapsedWindow ago are checked too; a lapsed row is
// only ever credited, never ended. A transaction the pre-ledger handler already
// credited is never credited again (appleCreditSubscriptionTransactionInTx).
//
// A deployment whose apple.yml app_store_notifications.environments lists
// Sandbox credits TestFlight and App Review purchases from their
// notifications, so its renewals can name sandbox transactions. Production
// answers 4040010 for those. The sandbox answer only establishes the
// environment: a sandbox purchase moves no money, so the reconciler credits,
// ends and repairs nothing from sandbox state. Only an answer the sandbox
// gives counts; a sandbox failure remains a status error, which keeps the
// watermark in place, and so does a sandbox miss until the bounded retry for
// a transaction no accepted environment knows is spent.
//
// The listing ignores since: every run examines each network's latest
// renewal in the lapsed window, so the watermark only records a complete,
// error-free pass.
func reconcileApple(run *paymentReconcileRun, since time.Time) (bool, error) {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketApple

	creds := appleReconcileCredentialsFunc()
	if creds == nil {
		return false, errors.New("apple credentials disappeared mid-run")
	}

	// the leg of each network's latest renewal, which holds the watermark
	run.beginLeg(store, paymentReconcileLegAll, true)
	renewalsComplete := func() bool {
		// lapsed subscriptions too: a renewal the store charged but nothing
		// credited stays visible after the last credited window ends
		renewals := model.GetReconcileSubscriptionRenewalsInConn(run.connOwner,
			ctx,
			store,
			run.now.Add(-run.runSettings().LapsedWindow),
			run.runSettings().RowLimit,
		)
		seenNetworkIds := map[server.Id]bool{}
		for _, renewal := range renewals {
			if seenNetworkIds[renewal.NetworkId] {
				continue
			}
			seenNetworkIds[renewal.NetworkId] = true
			if renewal.TransactionId == "" {
				continue
			}
			if !run.isolatePurchase(store, &renewal.NetworkId, renewal.TransactionId, func() bool {
				return run.reconcileAppleRenewal(creds, renewals, renewal)
			}) {
				return false
			}
		}
		return true
	}()

	// every sale the App Store notified, which a network with no App Store
	// renewal of ours, or a period refused and since ended, can't show above
	run.beginLeg(store, paymentReconcileLegHistory, false)
	run.reconcileAppleHistory(creds)

	return renewalsComplete, nil
}

// reconcileAppleRenewal checks one network's latest App Store renewal against
// the store (the decision table above). false when the budget ran out before
// the renewal was done.
func (run *paymentReconcileRun) reconcileAppleRenewal(
	creds *appleServerApiCredentials,
	renewals []*model.ReconcileSubscriptionRenewal,
	renewal *model.ReconcileSubscriptionRenewal,
) bool {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketApple
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, renewal.TransactionId)
	}
	run.examine(store)
	if !run.spend(store) {
		return false
	}

	// a transient failure is sent once more (payment_reconcile_retry.go)
	statuses, err := paymentReconcileStoreCall(run, store, func() (*appleSubscriptionStatusesResponse, error) {
		return appleGetSubscriptionStatuses(ctx, appleAppStoreServerApiBaseUrl, renewal.TransactionId)
	})
	// every environment the deployment accepts answered
	// TransactionIdNotFoundError
	unknownToStore := false
	if appleTransactionIdNotFound(err) && creds.allowsEnvironment(appleEnvironmentSandbox) {
		// the sandbox lookup is a second store API call
		if !run.spend(store) {
			return false
		}
		sandboxStatuses, sandboxErr := paymentReconcileStoreCall(run, store, func() (*appleSubscriptionStatusesResponse, error) {
			return appleGetSubscriptionStatuses(ctx, appleAppStoreServerApiSandboxBaseUrl, renewal.TransactionId)
		})
		if sandboxErr == nil {
			sandboxErr = validateAppleSubscriptionStatuses(sandboxStatuses)
		}
		if sandboxErr == nil {
			run.countSandbox(store)
			return true
		}
		unknownToStore = appleTransactionIdNotFound(sandboxErr)
		err = fmt.Errorf("App Store sandbox: %w", sandboxErr)
	} else if appleTransactionIdNotFound(err) {
		// without Sandbox notifications no sandbox transaction was
		// credited, so production is the only environment to ask
		unknownToStore = true
	} else if err == nil {
		err = validateAppleSubscriptionStatuses(statuses)
	}
	if err != nil {
		details := map[string]any{"error": err.Error(), "leg": "status"}
		if unknownToStore {
			if run.appleUnknownToStore(creds, renewal) {
				return true
			}
			details["reason"] = appleUnknownToStoreReason
		}
		run.record(
			store,
			model.PaymentReconcileActionError,
			&renewal.NetworkId,
			renewal.TransactionId,
			details,
		)
		return true
	}

	// across all groups, the subscription is entitled if ANY last
	// transaction is active or in grace
	var entitledTransaction *appleLastTransaction
	anyTransaction := false
	lastStatus := 0
	for _, group := range statuses.Data {
		for _, lastTransaction := range group.LastTransactions {
			anyTransaction = true
			lastStatus = lastTransaction.Status
			if lastTransaction.entitled() {
				entitledTransaction = lastTransaction
				break
			}
		}
		if entitledTransaction != nil {
			break
		}
	}
	if !anyTransaction {
		// nothing to conclude either way
		return true
	}

	// a refunded or revoked transaction ends its own window first, whichever
	// direction the subscription takes below
	revokedWindowIds := run.appleEndRevokedWindows(store, renewals, renewal, statuses)

	if entitledTransaction != nil {
		// credit direction: the store's latest entitled transaction may be a
		// renewal whose notification never arrived
		claims, err := appleDecodeJwsPayload(entitledTransaction.SignedTransactionInfo)
		if err != nil {
			run.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				renewal.TransactionId,
				map[string]any{"error": err.Error(), "leg": "decode"},
			)
			return true
		}
		transaction, err := validateAppleTransactionBoundInConn(run.connOwner,
			ctx,
			AppleNotificationDecodedPayload{
				SignedDate:      run.now.UnixMilli(),
				TransactionInfo: claims,
			},
			creds.ProductIds,
			true,
		)
		if err != nil {
			entitledTransactionId, _ := appleControllerStringClaim(claims, "transactionId")
			if errors.Is(err, errAppleAccountTokenInvalid) && entitledTransactionId != "" {
				// entitled and paid, but nothing names its network (no
				// account token and no offer-code binding): never credit
				// the renewal row's network on a guess
				run.recordCreditUnfulfillableOnce(
					store,
					&renewal.NetworkId,
					entitledTransactionId,
					map[string]any{"reason": "destination_unresolved", "status": entitledTransaction.Status},
				)
				return true
			}
			run.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				renewal.TransactionId,
				map[string]any{"error": err.Error(), "leg": "validate"},
			)
			return true
		}
		transactionId := transaction.transactionId
		ledgerNetworkId, transactionCredited := model.GetAppleTransactionNetworkIdInConn(run.connOwner, ctx, transactionId)
		if transactionCredited {
			if ledgerNetworkId == renewal.NetworkId && appleRenewalMatchesTransaction(renewal, transaction) {
				run.repairEntitlement(
					store,
					renewal,
					transactionId,
					map[string]any{"status": entitledTransaction.Status},
				)
			}
			if ledgerNetworkId == renewal.NetworkId && transaction.networkId == renewal.NetworkId {
				run.appleHoldGrace(store, transaction, entitledTransaction)
			}
			return true
		}
		credited, networkId, err := appleReconcileCreditTransactionInConn(run.connOwner, ctx, claims, creds.ProductIds, run.dryRun)
		if errors.Is(err, errAppleAccountNetworkMissing) {
			// the paid transaction belongs to a deleted network: never move
			// it to the renewal row's network on a guess
			run.recordCreditUnfulfillableOnce(
				store,
				&networkId,
				transactionId,
				map[string]any{"reason": "destination_deleted", "status": entitledTransaction.Status},
			)
			return true
		}
		if err != nil {
			run.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				transactionId,
				map[string]any{"error": err.Error(), "leg": "credit"},
			)
			return true
		}
		if credited {
			run.record(
				store,
				run.creditAction(),
				&networkId,
				transactionId,
				map[string]any{"status": entitledTransaction.Status},
			)
		} else if appleRenewalMatchesTransaction(renewal, transaction) {
			// A concurrent notification may have inserted the transaction
			// ledger after the fast check. Its normal credit creates Pro; if it
			// did not, the same exact-window repair remains idempotent.
			run.repairEntitlement(
				store,
				renewal,
				transactionId,
				map[string]any{"status": entitledTransaction.Status},
			)
		}
		return true
	}

	// end direction: the store says the entitlement is already over --
	// for the paid window this renewal's transaction belongs to, never the
	// network's other App Store subscriptions. A window ended above as
	// revoked is not ended twice
	if renewal.EndTime.After(run.now) && !revokedWindowIds[renewal.TransactionId] {
		run.end(
			store,
			renewal.NetworkId,
			paymentReconcileEndScope{transactionIds: appleWindowTransactionIds(renewals, renewal)},
			renewal.TransactionId,
			map[string]any{"status": lastStatus},
		)
	}
	return true
}

// appleEndRevokedWindows ends, on the renewal's network, the open window of
// each transaction the store reports revoked (status 5), with its pre-ledger
// twin row, unless the transaction was upgraded: an upgraded subscription goes
// on as another transaction. The end records the status, which a later
// REFUND_REVERSED reads (model.AppleRefundEndedEntitlementInTx). It returns the
// transaction ids of the windows it ended, or would end in a dry run.
func (run *paymentReconcileRun) appleEndRevokedWindows(
	store string,
	renewals []*model.ReconcileSubscriptionRenewal,
	renewal *model.ReconcileSubscriptionRenewal,
	statuses *appleSubscriptionStatusesResponse,
) map[string]bool {
	ended := map[string]bool{}
	for _, group := range statuses.Data {
		for _, lastTransaction := range group.LastTransactions {
			if lastTransaction.Status != appleStatusRevoked {
				continue
			}
			claims, err := appleDecodeJwsPayload(lastTransaction.SignedTransactionInfo)
			if err != nil {
				run.record(
					store,
					model.PaymentReconcileActionError,
					&renewal.NetworkId,
					renewal.TransactionId,
					map[string]any{"error": err.Error(), "leg": "decode"},
				)
				continue
			}
			transactionId, _ := appleControllerStringClaim(claims, "transactionId")
			if transactionId == "" || ended[transactionId] {
				continue
			}
			if upgraded, _ := claims["isUpgraded"].(bool); upgraded {
				continue
			}
			window := run.appleOpenWindowOfClaims(renewals, renewal.NetworkId, transactionId, claims)
			if window == nil {
				continue
			}
			windowIds := appleWindowTransactionIds(renewals, window)
			run.end(
				store,
				renewal.NetworkId,
				paymentReconcileEndScope{transactionIds: windowIds},
				transactionId,
				map[string]any{"status": lastTransaction.Status},
			)
			for _, windowId := range windowIds {
				ended[windowId] = true
			}
		}
	}
	return ended
}

// The network's latest renewal of the transaction still open at now, or nil.
func appleOpenWindow(
	renewals []*model.ReconcileSubscriptionRenewal,
	networkId server.Id,
	transactionId string,
	now time.Time,
) *model.ReconcileSubscriptionRenewal {
	var window *model.ReconcileSubscriptionRenewal
	for _, renewal := range renewals {
		if renewal.NetworkId != networkId || renewal.TransactionId != transactionId || !renewal.EndTime.After(now) {
			continue
		}
		if window == nil || renewal.EndTime.After(window.EndTime) {
			window = renewal
		}
	}
	return window
}

// The network's open window that the claims' transaction paid for: the one that names
// it, or the one the handler from before the ledger credited, which names the app
// transaction and ends within the second before the transaction's own end
// (model.HasPreLedgerAppleRenewalInTx). nil when neither is open.
func (self *paymentReconcileRun) appleOpenWindowOfClaims(
	renewals []*model.ReconcileSubscriptionRenewal,
	networkId server.Id,
	transactionId string,
	claims map[string]any,
) *model.ReconcileSubscriptionRenewal {
	if window := appleOpenWindow(renewals, networkId, transactionId, self.now); window != nil {
		return window
	}
	expiresMillis, ok := appleControllerInt64Claim(claims, "expiresDate")
	if !ok {
		return nil
	}
	endTime := time.UnixMilli(expiresMillis).Add(SubscriptionGracePeriod)
	for _, renewal := range renewals {
		if renewal.NetworkId != networkId || renewal.TransactionId == "" || !renewal.EndTime.After(self.now) ||
			!renewal.EndTime.After(endTime.Add(-time.Second)) || renewal.EndTime.After(endTime) {
			continue
		}
		if _, ledger := model.GetAppleTransactionNetworkIdInConn(self.connOwner, self.clientSession.Ctx, renewal.TransactionId); !ledger {
			return renewal
		}
	}
	return nil
}

// Holds Pro through the billing grace period the store reports for the
// transaction (status 4), for a grace its notification missed
// (appleHoldGraceEntitlementInTx). A dry run holds nothing, and renewal info
// without a grace date holds nothing.
func (self *paymentReconcileRun) appleHoldGrace(
	store string,
	transaction *validatedAppleTransaction,
	lastTransaction *appleLastTransaction,
) {
	if self.dryRun || lastTransaction.Status != appleStatusBillingGrace {
		return
	}
	renewalClaims, err := appleDecodeJwsPayload(lastTransaction.SignedRenewalInfo)
	if err != nil {
		glog.Infof("[sub]reconcile: apple grace for transaction %s has no readable renewal info: %v\n", transaction.transactionId, err)
		return
	}
	graceExpires, ok := appleGracePeriodExpires(renewalClaims)
	if !ok {
		return
	}
	ctx := self.clientSession.Ctx
	held := false
	var holdErr error
	server.HandleError(func() {
		server.TxInConn(ctx, self.connOwner, func(tx server.PgTx) {
			held, holdErr = appleHoldGraceEntitlementInTx(tx, ctx, transaction, graceExpires, self.now)
		}, server.TxReadCommitted)
	}, func(err error) {
		held = false
		holdErr = err
	})
	if holdErr != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			&transaction.networkId,
			transaction.transactionId,
			map[string]any{"error": holdErr.Error(), "leg": "grace"},
		)
		return
	}
	if held {
		model.UpdateProNetworkInConn(self.connOwner, ctx, transaction.networkId)
		self.record(
			store,
			model.PaymentReconcileActionEntitlementRepaired,
			&transaction.networkId,
			transaction.transactionId,
			map[string]any{
				"status":               lastTransaction.Status,
				"grace_period_expires": graceExpires.Format(time.RFC3339),
			},
		)
	}
}

// appleUnknownToStore applies the bounded retry to a renewal whose transaction
// no App Store environment the deployment accepts knows. Within the bound it
// returns false, and the caller records a status error carrying
// appleUnknownToStoreReason: the watermark stays and the run spends one
// retry. On the run that spends the last retry, and on every run once the
// disposition is recorded, it records unknown_to_store once, counts the
// renewal on the heartbeat and returns true: the renewal is no longer a store
// error. Nothing is credited or ended from the store's answer, and the next
// run asks the store again, so an answer the store gives later is reconciled
// as usual.
func (self *paymentReconcileRun) appleUnknownToStore(
	creds *appleServerApiCredentials,
	renewal *model.ReconcileSubscriptionRenewal,
) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	recorded, errorRuns := model.GetPaymentReconcileUnknownToStoreInConn(self.connOwner,
		ctx,
		store,
		renewal.TransactionId,
		appleUnknownToStoreReason,
		self.now.Add(-appleUnknownToStoreRetryLookback),
	)
	// this run's answer is one more attempt
	if !recorded && errorRuns+1 < appleUnknownToStoreRetryRuns {
		return false
	}
	self.countUnknownToStore(store)
	if !recorded {
		environments := []string{appleEnvironmentProduction}
		if creds.allowsEnvironment(appleEnvironmentSandbox) {
			environments = append(environments, appleEnvironmentSandbox)
		}
		// a renewal credited before the transaction ledger names the
		// appTransactionId its notification carried; a ledger renewal names
		// a transaction the verified claims named
		_, ledger := model.GetAppleTransactionNetworkIdInConn(self.connOwner, ctx, renewal.TransactionId)
		self.recordOnce(
			store,
			model.PaymentReconcileActionUnknownToStore,
			&renewal.NetworkId,
			renewal.TransactionId,
			map[string]any{
				"leg":          "status",
				"reason":       appleUnknownToStoreReason,
				"environments": environments,
				"ledger":       ledger,
			},
		)
	}
	return true
}

// appleWindowTransactionIds names the renewals that hold the renewal's paid
// window on its network: the renewal itself and, for a window the pre-ledger
// notification handler also credited, that handler's row keyed on the app
// transaction id, whose end lies within a second of the ledger row's
// (HasPreLedgerAppleRenewalInTx). Ending one without the other would leave
// the window's second renewal and Pro balance open.
func appleWindowTransactionIds(
	renewals []*model.ReconcileSubscriptionRenewal,
	renewal *model.ReconcileSubscriptionRenewal,
) []string {
	transactionIds := []string{renewal.TransactionId}
	for _, other := range renewals {
		if other.NetworkId != renewal.NetworkId ||
			other.TransactionId == "" ||
			slices.Contains(transactionIds, other.TransactionId) {
			continue
		}
		if delta := other.EndTime.Sub(renewal.EndTime); -time.Second < delta && delta < time.Second {
			transactionIds = append(transactionIds, other.TransactionId)
		}
	}
	return transactionIds
}

func appleRenewalMatchesTransaction(
	renewal *model.ReconcileSubscriptionRenewal,
	transaction *validatedAppleTransaction,
) bool {
	return renewal.NetworkId == transaction.networkId &&
		renewal.TransactionId == transaction.transactionId &&
		renewal.StartTime.Equal(transaction.purchaseTime) &&
		renewal.EndTime.Equal(transaction.expiresTime.Add(SubscriptionGracePeriod))
}

// appleReconcileCreditTransaction validates the store-reported transaction
// claims with the SAME validator the webhook path uses and credits through
// the apple_subscription_transaction gate -- ProcessAppleNotification's
// crediting shape, sans the notification ledger (there is no notification;
// the ledger row's notification_uuid is a fresh provenance id). dryRun runs
// the identical validation and network-exists reads but suppresses the
// credit: credited = true then means "would credit".
func appleReconcileCreditTransaction(
	ctx context.Context,
	transactionClaims map[string]any,
	allowedProductIds []string,
	dryRun bool,
) (credited bool, networkId server.Id, returnErr error) {
	return appleReconcileCreditTransactionInConn(nil, ctx, transactionClaims, allowedProductIds, dryRun)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func appleReconcileCreditTransactionInConn(connOwner server.PgConn,
	ctx context.Context,
	transactionClaims map[string]any,
	allowedProductIds []string,
	dryRun bool,
) (credited bool, networkId server.Id, returnErr error) {
	notification := AppleNotificationDecodedPayload{
		SignedDate:      server.NowUtc().UnixMilli(),
		TransactionInfo: transactionClaims,
	}
	transaction, err := validateAppleTransactionBoundInConn(connOwner, ctx, notification, allowedProductIds, true)
	if err != nil {
		return false, server.Id{}, err
	}
	networkId = transaction.networkId

	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		if !appleNetworkExistsInTx(tx, ctx, transaction.networkId) {
			returnErr = errAppleAccountNetworkMissing
			return
		}
		if dryRun {
			// the credit gate's own read: a window the pre-ledger handler
			// already credited would not be credited again
			credited = !appleTransactionCreditedBeforeLedgerInTx(tx, ctx, transaction)
			return
		}
		credited = appleCreditSubscriptionTransactionInTx(tx, ctx, server.NewId(), transaction)
	}, server.TxReadCommitted)
	if returnErr != nil {
		return false, networkId, returnErr
	}

	if credited && !dryRun {
		model.UpdateProNetworkInConn(connOwner, ctx, networkId)
	}
	return credited, networkId, nil
}

// ----- google -----
//
// decision table (Play subscriptionsv2 state -> action):
//
//	ACTIVE, or CANCELED with expiry in the future (cancel at period end,
//	    paid through) -> run the existing PlaySubscriptionRenewal credit path
//	    (advisory lock + in-tx overlap re-check); Renewed = a missed renewal
//	    repaired. Never ended.
//	EXPIRED / PENDING_PURCHASE_CANCELED / 410 Gone, renewal active -> end
//	CANCELED with expiry passed, renewal active                    -> end
//	GRACE, no hold yet -> run the same path, which holds Pro through the grace
//	    period (playHoldGraceEntitlementInTx): no revenue, no bytes
//	PAUSED / ON_HOLD / PENDING                                     -> nothing
//	an order Play voided (a refund, a chargeback) that paid for the open
//	    window -> end, and never credit that window again (the refund leg,
//	    payment_reconcile_play_voided.go)
//
// Purchases whose last credited window ended up to
// PaymentReconcileSettings.LapsedWindow ago are checked too; a lapsed row is
// only ever credited, never ended.
//
// Three legs, each with its own budget (payment_reconcile_budget.go): the data
// plans (reconcilePlayDataPlans), the orders Play voided (reconcilePlayVoided,
// with its own window), and the purchases with a renewal row, whose cycle
// continues from its checkpoint when a run's budget runs out. The watermark
// advances when the data plans and a cycle are complete with no error in them.
func reconcilePlay(run *paymentReconcileRun, since time.Time) (bool, error) {
	store := model.SubscriptionMarketGoogle
	packageName := playPackageNameFunc()

	run.beginLeg(store, paymentReconcileLegDataPlans, true)
	dataPlansComplete := reconcilePlayDataPlans(run, packageName)

	// the refund leg: orders Play voided, which end the window they paid for
	// (payment_reconcile_play_voided.go). It keeps its own window, so its
	// failures never hold the watermark.
	run.beginLeg(store, paymentReconcileLegRefunds, false)
	run.reconcilePlayVoided(packageName)

	run.beginLeg(store, paymentReconcileLegRenewals, true)
	renewalsComplete := run.reconcilePlayRenewals(packageName)
	run.endLeg()

	return dataPlansComplete && renewalsComplete, nil
}

// The Play renewal leg's checkpoint. CycleStart is set while a cycle is in
// progress: a run left it before it examined every purchase.
type playRenewalsCheckpoint struct {
	// the last purchase token the cycle examined; "" when it examined none yet
	AfterPurchaseToken string `json:"after_purchase_token,omitempty"`
	// when the cycle began
	CycleStart *time.Time `json:"cycle_start,omitempty"`
	// the cycle's errors so far: a cycle with any completes without moving the
	// watermark
	CycleErrors int `json:"cycle_errors,omitempty"`
	// the run's purchases examined, and the purchases the cycle has left after
	// it, for the operator
	Examined int `json:"examined"`
	Backlog  int `json:"backlog"`
	// the run completed a cycle
	Complete bool `json:"complete,omitempty"`
}

// reconcilePlayRenewals is the renewal leg: each purchase with a window in the
// lapsed window, read from Play once per cycle. A cycle walks the purchases in
// token order, and a run the budget cuts short leaves a checkpoint where the
// next run continues. Before, every run read them latest-ending first and
// stopped where the budget ran out, from 2026-11-14 at about 250 of some 660
// purchases, so the lapsed purchases and the open ones ending soonest were
// never read. true when the run completed a cycle with no error in it.
func (self *paymentReconcileRun) reconcilePlayRenewals(packageName string) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketGoogle

	afterPurchaseToken := ""
	cycleStart := self.now
	cycleErrors := 0
	checkpoint := &playRenewalsCheckpoint{}
	resumed := self.readCheckpoint(store, paymentReconcileLegRenewals, checkpoint) && checkpoint.CycleStart != nil
	if resumed {
		// a cycle a run left, after the last purchase it examined
		afterPurchaseToken = checkpoint.AfterPurchaseToken
		cycleStart = *checkpoint.CycleStart
		cycleErrors = checkpoint.CycleErrors
	}
	examinedBefore := self.storeResult(store).Examined
	errorsBefore := self.watermarkErrorCount(store)
	// lapsed purchases too: an account-hold recovery or a renewal whose RTDN
	// and scheduled poll both missed stays visible after the window ends
	minEndTime := self.now.Add(-self.runSettings().LapsedWindow)
	pageSize := max(self.runSettings().RowLimit, 1)
	complete := false

	func() {
		for {
			renewals := model.GetReconcilePlayRenewalPageInConn(self.connOwner, ctx, minEndTime, afterPurchaseToken, pageSize)
			for _, renewal := range renewals {
				if !self.spend(store) {
					// out of budget: the next run starts at this purchase
					return
				}
				self.examine(store)
				if !self.isolatePurchase(store, &renewal.NetworkId, renewal.PurchaseToken, func() bool {
					return self.reconcilePlayRenewal(packageName, renewal)
				}) {
					return
				}
				afterPurchaseToken = renewal.PurchaseToken
			}
			if len(renewals) < pageSize {
				complete = true
				return
			}
		}
	}()

	cycleErrors += self.watermarkErrorCount(store) - errorsBefore
	next := &playRenewalsCheckpoint{
		Examined: self.storeResult(store).Examined - examinedBefore,
		Complete: complete,
	}
	if !complete {
		next.AfterPurchaseToken = afterPurchaseToken
		next.CycleStart = &cycleStart
		next.CycleErrors = cycleErrors
		next.Backlog = model.CountReconcilePlayRenewalsAfterInConn(self.connOwner, ctx, minEndTime, afterPurchaseToken)
	}
	// a run that begins and completes its cycle leaves nothing to continue,
	// and a checkpoint that says so is already the latest
	if resumed || !complete {
		self.writeCheckpoint(store, paymentReconcileLegRenewals, next)
	}
	self.publishPagedLeg(store, paymentReconcileLegRenewals, cycleStart, next.Backlog)
	return complete && cycleErrors == 0
}

// reconcilePlayRenewal reads one purchase from Play and acts on it (the
// decision table above), its read already spent. false when the budget ran
// out before the purchase was done.
func (self *paymentReconcileRun) reconcilePlayRenewal(packageName string, renewal *model.ReconcileSubscriptionRenewal) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketGoogle
	purchaseToken := renewal.PurchaseToken
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, purchaseToken)
	}

	// a transient failure is sent once more (payment_reconcile_retry.go)
	sub, err := paymentReconcileStoreCall(self, store, func() (*PlaySubscription, error) {
		return playGetSubscription(ctx, packageName, purchaseToken)
	})
	if err != nil {
		if v, ok := err.(*server.HttpStatusError); ok && v.StatusCode == 410 {
			// the purchase is gone from the store entirely
			if renewal.EndTime.After(self.now) {
				self.end(store, renewal.NetworkId, paymentReconcileEndScope{purchaseToken: purchaseToken}, purchaseToken, map[string]any{"subscription_state": "GONE"})
			}
			return true
		}
		self.record(
			store,
			model.PaymentReconcileActionError,
			&renewal.NetworkId,
			purchaseToken,
			map[string]any{"error": err.Error(), "leg": "status"},
		)
		return true
	}
	if len(sub.LineItems) == 0 {
		return true
	}
	// the purchase's last row can be one of an account it moved from, when it moved
	// with no window open: what is repaired and recorded is the account's it is on
	renewal.NetworkId = playFollowMoveFunc(self.connOwner, ctx, purchaseToken, sub, renewal.NetworkId, !self.dryRun)

	maxExpiryTime := sub.LineItems[0].RequireExpiryTime()
	for _, item := range sub.LineItems[1:] {
		if maxExpiryTime.Before(item.RequireExpiryTime()) {
			maxExpiryTime = item.RequireExpiryTime()
		}
	}

	over := false
	switch sub.SubscriptionState {
	case "SUBSCRIPTION_STATE_EXPIRED", "SUBSCRIPTION_STATE_PENDING_PURCHASE_CANCELED":
		over = true
	case "SUBSCRIPTION_STATE_CANCELED":
		// cancelled ≠ expired: a cancel with paid-through time remaining
		// keeps its entitlement until expiry
		over = !maxExpiryTime.After(self.now)
	}

	if over {
		if renewal.EndTime.After(self.now) {
			self.end(store, renewal.NetworkId, paymentReconcileEndScope{purchaseToken: purchaseToken}, purchaseToken, map[string]any{"subscription_state": sub.SubscriptionState})
		}
		return true
	}

	// a grace period whose notification and poll both missed it. A purchase
	// without an account link that is bound elsewhere is left to its owner.
	if sub.SubscriptionState == "SUBSCRIPTION_STATE_IN_GRACE_PERIOD" && !self.dryRun &&
		!playUnlinkedBoundElsewhereInConn(self.connOwner, self.clientSession, sub, renewal) {
		if !self.spend(store) {
			return false
		}
		// the path reads the purchase again before it writes anything, so a
		// transient failure of that read is sent once more
		// (payment_reconcile_retry.go)
		result, err := paymentReconcileStoreCall(self, store, func() (*PlaySubscriptionRenewalResult, error) {
			return PlaySubscriptionRenewalInConn(self.connOwner,
				&PlaySubscriptionRenewalArgs{
					NetworkId:      renewal.NetworkId,
					PackageName:    packageName,
					SubscriptionId: sub.LineItems[0].ProductId,
					PurchaseToken:  purchaseToken,
				},
				self.clientSession,
			)
		})
		if err != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{"error": err.Error(), "leg": "grace"},
			)
		} else if result.GraceHeld {
			self.record(
				store,
				model.PaymentReconcileActionEntitlementRepaired,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{
					"subscription_state": sub.SubscriptionState,
					"expiry_time":        result.ExpiryTime.UTC().Format(time.RFC3339),
				},
			)
		}
		return true
	}

	// not over: a CANCELED purchase here is paid through maxExpiryTime and
	// its period is entitled exactly like an active one
	if sub.SubscriptionState == "SUBSCRIPTION_STATE_ACTIVE" || sub.SubscriptionState == "SUBSCRIPTION_STATE_CANCELED" {
		if playUnlinkedBoundElsewhereInConn(self.connOwner, self.clientSession, sub, renewal) {
			// a purchase without an account link is bound to a different
			// network than this renewal row: never credit the row's
			// network, and never pick one -- record it once for the owner
			self.recordCreditUnfulfillableOnce(
				store,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{
					"reason":             "bound_to_another_network",
					"subscription_state": sub.SubscriptionState,
					"expiry_time":        maxExpiryTime.UTC().Format(time.RFC3339),
				},
			)
			return true
		}
		repairMatches, matchErr := playRenewalMatchesSubscriptionInConn(self.connOwner,
			self.clientSession,
			renewal,
			sub,
			maxExpiryTime,
		)
		if matchErr != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{"error": matchErr.Error(), "leg": "validate"},
			)
			return true
		}
		if self.dryRun {
			// the renewal path's overlap gate, read-only: an existing
			// balance overlapping this expiry means the real run would
			// no-op, otherwise it would credit the renewal
			if _, err := model.GetOverlappingTransferBalanceInConn(self.connOwner, ctx, purchaseToken, maxExpiryTime); err != nil {
				self.record(
					store,
					model.PaymentReconcileActionWouldCredit,
					&renewal.NetworkId,
					purchaseToken,
					map[string]any{"expiry_time": maxExpiryTime.UTC().Format(time.RFC3339)},
				)
			} else if repairMatches {
				self.repairEntitlement(
					store,
					renewal,
					purchaseToken,
					map[string]any{"subscription_state": sub.SubscriptionState},
				)
			}
			return true
		}
		// credit direction: run the existing renewal path -- it re-fetches,
		// takes the purchase-token advisory lock, and re-checks the overlap
		// inside the credit tx, so a racing RTDN delivery credits exactly once
		if !self.spend(store) {
			return false
		}
		// the path reads the purchase again before it writes anything, and
		// credits under the purchase's lock after its overlap re-check, so a
		// transient failure of that read is sent once more
		// (payment_reconcile_retry.go). Before, a 503 there was the run's
		// store error, though the leg's own read had been retried.
		result, err := paymentReconcileStoreCall(self, store, func() (*PlaySubscriptionRenewalResult, error) {
			return PlaySubscriptionRenewalInConn(self.connOwner,
				&PlaySubscriptionRenewalArgs{
					NetworkId:      renewal.NetworkId,
					PackageName:    packageName,
					SubscriptionId: sub.LineItems[0].ProductId,
					PurchaseToken:  purchaseToken,
				},
				self.clientSession,
			)
		})
		if err != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{"error": err.Error(), "leg": "credit"},
			)
			return true
		}
		if result.Renewed {
			self.record(
				store,
				model.PaymentReconcileActionCredited,
				&renewal.NetworkId,
				purchaseToken,
				map[string]any{"expiry_time": result.ExpiryTime.UTC().Format(time.RFC3339)},
			)
		} else if repairMatches {
			self.repairEntitlement(
				store,
				renewal,
				purchaseToken,
				map[string]any{"subscription_state": sub.SubscriptionState},
			)
		}
	}
	return true
}

// reconcilePlayDataPlans keeps every active Google Play data plan polled. A
// data plan (a Play product that credits data only) writes no renewal row, so
// the renewal loop never sees it: its renewals are credited only by its store
// notification and by its renewal poll. A notification can be lost, and a poll
// chain could end (the race fixed in PlaySubscriptionRenewalPost: a
// notification credit merged into a poll that then stopped), and then nothing
// credited the next renewal. While the store's notifications were refused in
// October 2026, a data plan's renewal went uncredited that way.
//
// Each data plan with a data window open now and no renewal poll pending
// (model.GetActivePlayDataPlansInConn, task.PendingRunOnceKeysInConn) is read
// from Play. One Play still reports paid, on a product play.yml credits as
// data, gets its poll back at the expiry Play reports, as the notification
// schedules it. The poll credits what Play charged when it runs; this leg
// credits nothing. One Play reports over (expired, cancelled past its expiry,
// or gone) gets no poll, and its data window runs out on its own. A dry run
// records would_rearm_poll instead. false when the store API budget ran out.
func reconcilePlayDataPlans(run *paymentReconcileRun, packageName string) bool {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketGoogle

	plans := model.GetActivePlayDataPlansInConn(run.connOwner, ctx, run.now, run.runSettings().RowLimit)
	if len(plans) == 0 {
		return true
	}
	keys := make([]string, len(plans))
	for i, plan := range plans {
		keys[i] = playRenewalPollRunOnce(plan.PurchaseToken).String()
	}
	pending := task.PendingRunOnceKeysInConn(run.connOwner, ctx, keys)

	for i, plan := range plans {
		if pending[keys[i]] {
			continue
		}
		if !run.isolatePurchase(store, &plan.NetworkId, plan.PurchaseToken, func() bool {
			run.examine(store)
			if !run.spend(store) {
				return false
			}

			// a transient failure is sent once more (payment_reconcile_retry.go)
			sub, err := paymentReconcileStoreCall(run, store, func() (*PlaySubscription, error) {
				return playGetSubscription(ctx, packageName, plan.PurchaseToken)
			})
			if err != nil {
				if v, ok := err.(*server.HttpStatusError); ok && v.StatusCode == 410 {
					// gone from the store: nothing left to poll
					return true
				}
				run.record(
					store,
					model.PaymentReconcileActionError,
					&plan.NetworkId,
					plan.PurchaseToken,
					map[string]any{"error": err.Error(), "leg": "data_plan_status"},
				)
				return true
			}
			if len(sub.LineItems) == 0 {
				return true
			}

			minExpiryTime := sub.LineItems[0].RequireExpiryTime()
			maxExpiryTime := minExpiryTime
			for _, item := range sub.LineItems[1:] {
				expiryTime := item.RequireExpiryTime()
				if expiryTime.Before(minExpiryTime) {
					minExpiryTime = expiryTime
				}
				if maxExpiryTime.Before(expiryTime) {
					maxExpiryTime = expiryTime
				}
			}
			switch sub.SubscriptionState {
			case "SUBSCRIPTION_STATE_EXPIRED", "SUBSCRIPTION_STATE_PENDING_PURCHASE_CANCELED":
				return true
			case "SUBSCRIPTION_STATE_CANCELED":
				if !maxExpiryTime.After(run.now) {
					return true
				}
			}
			// the product names the plan's data, and only a data plan this server
			// credits is polled: UR Pro has its own loop
			productId := sub.LineItems[0].ProductId
			if sku, ok := playSkusFunc()[productId]; !ok || sku.Supporter {
				return true
			}

			details := map[string]any{
				"subscription_id":    productId,
				"subscription_state": sub.SubscriptionState,
				"expiry_time":        minExpiryTime.UTC().Format(time.RFC3339),
			}
			if run.dryRun {
				run.record(store, model.PaymentReconcileActionWouldRearmPoll, &plan.NetworkId, plan.PurchaseToken, details)
				return true
			}
			server.TxInConn(ctx, run.connOwner, func(tx server.PgTx) {
				SchedulePlaySubscriptionRenewal(run.clientSession, tx, &PlaySubscriptionRenewalArgs{
					NetworkId:      plan.NetworkId,
					PackageName:    packageName,
					SubscriptionId: productId,
					PurchaseToken:  plan.PurchaseToken,
					CheckTime:      minExpiryTime,
				})
			})
			run.record(store, model.PaymentReconcileActionPollRearmed, &plan.NetworkId, plan.PurchaseToken, details)
			return true
		}) {
			return false
		}
	}
	return true
}

// playUnlinkedBoundElsewhere: the purchase carries no account identifiers
// and its binding names a network other than the renewal row's. A purchase
// that was never bound keeps the row's network (rows credited before the
// binding existed).
func playUnlinkedBoundElsewhere(
	clientSession *session.ClientSession,
	subscription *PlaySubscription,
	renewal *model.ReconcileSubscriptionRenewal,
) bool {
	return playUnlinkedBoundElsewhereInConn(nil, clientSession, subscription, renewal)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func playUnlinkedBoundElsewhereInConn(connOwner server.PgConn,
	clientSession *session.ClientSession,
	subscription *PlaySubscription,
	renewal *model.ReconcileSubscriptionRenewal,
) bool {
	linkedNetworkId, validLink := playLinkedNetworkIdInConn(connOwner, clientSession, subscription)
	if !validLink || linkedNetworkId != nil {
		return false
	}
	networkId, bound := playPurchaseBindingLookupFunc(connOwner, clientSession.Ctx, renewal.PurchaseToken, subscription.LinkedPurchaseToken, false)
	return bound && playFollowMoveFunc(connOwner, clientSession.Ctx, renewal.PurchaseToken, subscription, networkId, false) != renewal.NetworkId
}

func playRenewalMatchesSubscription(
	clientSession *session.ClientSession,
	renewal *model.ReconcileSubscriptionRenewal,
	subscription *PlaySubscription,
	maxExpiryTime time.Time,
) (bool, error) {
	return playRenewalMatchesSubscriptionInConn(nil, clientSession, renewal, subscription, maxExpiryTime)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func playRenewalMatchesSubscriptionInConn(connOwner server.PgConn,
	clientSession *session.ClientSession,
	renewal *model.ReconcileSubscriptionRenewal,
	subscription *PlaySubscription,
	maxExpiryTime time.Time,
) (bool, error) {
	startTime, err := subscription.ParseStartTime()
	if err != nil {
		return false, err
	}
	if len(subscription.LineItems) == 0 {
		return false, nil
	}
	sku, ok := playSkusFunc()[subscription.LineItems[0].ProductId]
	if !ok || !sku.Supporter {
		return false, nil
	}
	// the account link, or for a purchase without one the binding the verify
	// endpoint made (read-only: a reconcile pass never writes a binding)
	linkedNetworkId, validLink := playResolveNetworkIdInConn(connOwner, clientSession, subscription, renewal.PurchaseToken, false)
	if !validLink || linkedNetworkId == nil {
		return false, nil
	}
	return *linkedNetworkId == renewal.NetworkId &&
		renewal.StartTime.Equal(startTime) &&
		renewal.EndTime.Equal(maxExpiryTime.Add(SubscriptionGracePeriod)), nil
}

// ----- solana -----
//
// decision table:
//
//	recorded no_intent payment whose reference NOW resolves to an open intent,
//	    not short of its quote by more than the shortfall allowed
//	    (crypto_pay_shortfall.go) -> credit (through the intent one-shot),
//	    newest records first; shorter -> left, with a match note
//	recorded no_intent payment already credited elsewhere -> clear the record
//	recorded no_intent payment past the memo grace whose exact amount names
//	    one intent, as a payment without a memo is matched, its network not
//	    credited again since -> credit (through the intent one-shot), clear
//	    the record; anything else stays recorded, its note saying why
//
//	each record, credited payment, receiver transaction and reference
//	signature is its own step: a panic in one is its error event, and the
//	leg goes on (a receiver transaction's stops the receiver leg, which reads
//	it again next run)
//	active renewal whose credited tx signature is NOT on-chain (per Helius,
//	    full-history lookup, credited > 1h and < unlink_after ago) -> end
//	underpaid records -> left for the operator (still underpaid)
//	USDC transfer into a receiver, older than MinAge, at least DustUsd,
//	    that no record names -> the webhook's decision: credit through an
//	    intent's one-shot when one matches, else recorded once (no_intent)
//
//	a chain read that failed transiently is sent once more
//	    (payment_reconcile_retry.go); a read that fails anyway is its leg's
//	    error event, and the legs after it still run: the verify leg's
//	    failure never keeps the receiver, chain and native SOL legs from
//	    running, nor the chain leg's the native SOL leg
func reconcileSolana(run *paymentReconcileRun, since time.Time) (bool, error) {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketSolana

	// leg 1, the reference leg: a recorded payment whose reference now
	// resolves to an open intent is credited, newest records first
	// (solana_unfulfilled_reference_match.go). The DB sweep costs no store API
	// budget.
	reconcileSolanaUnfulfilledByReference(run)

	// the amount leg: a recorded payment whose memo matched no intent, past
	// the memo grace, matched by its exact amount as a payment without a memo
	// is (solana_unfulfilled_amount_match.go). It reads the chain only for a
	// record whose amount names one intent that can take the credit.
	reconcileSolanaUnfulfilledByAmount(run)

	// leg 2: verify credited payments still exist on-chain. A signature that
	// Helius' full-history lookup cannot find means the credited transaction
	// never landed (dropped or rolled back) -- entitlement without payment.
	//
	// Only payments still linked are verified, within unlink_after: a payment
	// whose refund code was shown is unlinked once final, a minute after its
	// credit (model.CryptoPaymentFinality), so a payment that leaves the chain
	// before then is still ended; after, its renewal no longer names the
	// intent, nor the intent its network, and its credit stands, as every
	// unlinked credit does. Any other payment stays linked for unlink_after,
	// as before refund codes, and is verified as before.
	linkedSince := run.now.Add(-cryptoPayConfigFunc().UnlinkAfter)
	renewals := model.GetReconcileSubscriptionRenewalsInConn(run.connOwner,
		ctx,
		store,
		run.now.Add(-paymentReconcileWindow),
		run.runSettings().RowLimit,
	)
	type verifyTarget struct {
		renewal   *model.ReconcileSubscriptionRenewal
		signature string
	}
	targets := []*verifyTarget{}
	signatures := []string{}
	for _, renewal := range renewals {
		if !renewal.EndTime.After(run.now) {
			continue
		}
		// past the retention window: unlinked, or about to be
		if renewal.StartTime.Before(linkedSince) {
			continue
		}
		if renewal.TransactionId == "" {
			continue
		}
		intentNetworkId, signature, ok := model.GetSolanaPaymentIntentCompletionInConn(run.connOwner, ctx, renewal.TransactionId)
		if !ok || intentNetworkId != renewal.NetworkId {
			continue
		}
		// the payment's own time: a term that waits for paid days starts later
		creditTime := model.GetRenewalCreditTimeInConn(run.connOwner, ctx, store, renewal)
		if creditTime.Before(linkedSince) {
			continue
		}
		// only re-verify well past finality, so a fresh credit is never judged
		// missing while the index catches up
		if creditTime.After(run.now.Add(-paymentReconcileSolanaFinalityGrace)) {
			continue
		}
		run.examine(store)
		targets = append(targets, &verifyTarget{renewal: renewal, signature: signature})
		signatures = append(signatures, signature)
	}

	// getSignatureStatuses takes up to 256 signatures per call
	for start := 0; start < len(targets); start += 256 {
		end := min(start+256, len(targets))
		if !run.spend(store) {
			return false, nil
		}

		// a transient failure is sent once more (payment_reconcile_retry.go),
		// at the pace of the legs after it (crypto_rpc_pace.go)
		statuses, err := paymentReconcileStoreCall(run, store, func() (*solanaSignatureStatusesResponse, error) {
			var response *solanaSignatureStatusesResponse
			err := run.solanaRpcPace().do(ctx, "getSignatureStatuses", func() error {
				var err error
				response, err = server.HttpPostRequireStatusOk(
					ctx,
					solanaRpcUrlFunc(),
					map[string]any{
						"jsonrpc": "2.0",
						"id":      1,
						"method":  "getSignatureStatuses",
						"params": []any{
							signatures[start:end],
							map[string]any{"searchTransactionHistory": true},
						},
					},
					server.NoCustomHeaders,
					server.ResponseJsonObject[*solanaSignatureStatusesResponse],
				)
				return cryptoRpcHttpRefusal("getSignatureStatuses", err)
			})
			return response, err
		})
		if err == nil && len(statuses.Result.Value) != end-start {
			err = fmt.Errorf(
				"answered %d statuses for %d signatures",
				len(statuses.Result.Value), end-start,
			)
		}
		if err != nil {
			// the leg's own error event: the receiver, chain and native SOL
			// legs still run, and the next run verifies these again
			glog.Errorf("[reconcile]%s: the verify leg: getSignatureStatuses: %s\n", store, err)
			run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{
				"error": fmt.Sprintf("getSignatureStatuses: %s", err),
				"leg":   "verify",
			})
			break
		}

		for i, status := range statuses.Result.Value {
			target := targets[start+i]
			// each credited payment is its own step: a panic in one is its
			// error event, and the leg goes on
			run.isolatePurchase(store, &target.renewal.NetworkId, target.signature, func() bool {
				if paymentReconcilePurchaseFault != nil {
					paymentReconcilePurchaseFault(store, target.signature)
				}
				if status != nil {
					// The exact credited payment is present in authoritative chain
					// history. Only a successful confirmed/finalized execution is a
					// positive payment verdict from which to reconstruct metadata.
					if solanaStatusConfirmsPayment(status.Err, status.ConfirmationStatus) {
						run.repairEntitlement(
							store,
							target.renewal,
							target.signature,
							map[string]any{"confirmation_status": status.ConfirmationStatus},
						)
					}
					return true
				}
				// only the purchase this vanished transaction paid for
				run.end(
					store,
					target.renewal.NetworkId,
					paymentReconcileEndScope{transactionIds: []string{target.renewal.TransactionId}},
					target.signature,
					map[string]any{
						"reason":    "tx_signature_not_found_on_chain",
						"reference": target.renewal.TransactionId,
					},
				)
				return true
			})
		}
	}

	// the receiver leg: every USDC transfer into our receivers, once, from
	// the chain (solana_receiver_sweep.go). A payment no intent names any
	// more (its delivery lost after the intent was swept) is recorded for an
	// operator, never credited off the record. It keeps its own cursors and
	// call cap, so it runs before leg 3 can spend the budget.
	reconcileSolanaReceivers(run)

	// leg 3: the chain itself, for every open USDC intent's reference: a
	// payment whose Helius delivery was lost is found and credited through the
	// webhook's own decision (mmm/BTCPAY.md §17.3, closing the gap of §2.5)
	if complete, err := reconcileSolanaChainReferences(run); err != nil {
		// the leg's own error event: the native SOL leg still runs, and the
		// next run reads the chain again
		glog.Errorf("[reconcile]%s: the chain leg: %s\n", store, err)
		run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{
			"error": err.Error(),
			"leg":   solanaChainLegName,
		})
	} else if !complete {
		return false, nil
	}

	// leg 4: native SOL invoices, on the rail's own legs (credited from the
	// chain by the scanner; this re-judges held receipts and re-verifies
	// credits) under the solana store
	return reconcileCryptoAsset(run, model.CryptoAssetSol)
}

func solanaStatusConfirmsPayment(statusErr any, confirmationStatus *string) bool {
	if statusErr != nil || confirmationStatus == nil {
		return false
	}
	return *confirmationStatus == "confirmed" || *confirmationStatus == "finalized"
}

// ----- x402 -----
//
// decision table (our settled_not_granted events -> action):
//
//	unresolved, settle tx already granted       -> already_credited (resolves)
//	unresolved, not granted                     -> grant (idempotent on the settle tx) -> credited,
//	                                               booked in Stripe
//	unresolved, network deleted                 -> credit_unfulfillable (resolves)
//	unresolved, grant fails otherwise           -> error (retried next run)
//
// There is no store to pull from: the facilitator already settled, so the
// truth is our own record of the settle transaction (S9). Then our
// settlement_pending events, whose transactions the chain decides
// (payment_reconcile_x402_pending.go).
//
// The purchase books a payment in Stripe only once it granted it, so a grant
// the reconciler makes is booked here, the same way (x402RecordStripePayment:
// bookkeeping only, a failure logged and never propagated).

var (
	x402ListUnresolvedSettledNotGranted = func(connOwner server.PgConn, ctx context.Context, limit int) []*model.PaymentReconciliationEvent {
		return model.GetUnresolvedSettledNotGrantedEventsInConn(connOwner, ctx, model.SubscriptionMarketX402, limit)
	}
	x402ReconcileTransactionGranted = x402TransactionGrantedInConn
)

func reconcileX402(run *paymentReconcileRun, since time.Time) (bool, error) {
	store := model.SubscriptionMarketX402
	ctx := run.clientSession.Ctx

	// The regular worker has a pinned connection. Recover receipts before
	// reading its queue, including a process stop just after confirmation.
	if run.connOwner != nil && !run.dryRun {
		settings := run.runSettings()
		if model.RecoverAgentPaymentsInConn(run.connOwner, ctx, run.now.Add(-settings.X402SettlementPendingDelay), settings.RowLimit) {
			run.storeDetail(store)["agent_payment_awaiting_receipt"] = true
		}
	}
	events := x402ListUnresolvedSettledNotGranted(run.connOwner, ctx, run.runSettings().RowLimit)
	for _, event := range events {
		if x402ComputeEvent(event) {
			// the compute ledger takes connections of its own, which the
			// run's pinned session may not: X402ComputeLotSweep credits it
			// after the run releases its lock (x402_compute.go)
			continue
		}
		if !run.spend(store) {
			return false, nil
		}
		run.examine(store)

		transaction := event.Evidence
		if event.NetworkId == nil {
			run.recordCreditUnfulfillable(store, transaction, "destination_unresolved")
			continue
		}
		networkId := *event.NetworkId

		sku, network, err := x402SkuFromSettledNotGrantedDetails(event.Details)
		if err != nil {
			run.record(store, model.PaymentReconcileActionError, &networkId, transaction, map[string]any{
				"error": err.Error(),
				"leg":   "credit",
			})
			continue
		}
		details := map[string]any{
			"sku_id":  sku.SkuId,
			"network": network,
			"leg":     "credit",
		}

		if x402ReconcileTransactionGranted(run.connOwner, ctx, networkId, transaction) {
			run.record(store, model.PaymentReconcileActionAlreadyCredited, &networkId, transaction, details)
			continue
		}
		if run.dryRun {
			run.record(store, model.PaymentReconcileActionWouldCredit, &networkId, transaction, details)
			continue
		}

		settleResponse := &X402SettleResponse{
			Success:     true,
			Transaction: transaction,
			Network:     network,
		}
		err = x402ReconcileGrant(run, networkId, sku, settleResponse)
		switch {
		case errors.Is(err, model.ErrPaymentNetworkNotFound):
			run.recordCreditUnfulfillable(store, transaction, "destination_deleted")
		case errors.Is(err, errX402SettleTransactionUsed):
			// granted to another network already: one payment buys once
			run.recordCreditUnfulfillable(store, transaction, x402ReconcileGrantedElsewhereReason)
		case err != nil:
			run.record(store, model.PaymentReconcileActionError, &networkId, transaction, map[string]any{
				"error": err.Error(),
				"leg":   "credit",
			})
		default:
			run.record(store, model.PaymentReconcileActionCredited, &networkId, transaction, details)
			x402ReconcileRecordStripePayment(ctx, sku, network, x402ReconcileAmount(event.Details, sku), settleResponse)
		}
	}

	// the settlement_pending events, on the rest of the leg's budget
	return reconcileX402SettlementPending(run), nil
}

// ----- monero and zcash (crypto_pay_*.go) -----
//
// decision table (per coin; mmm/ZCASH-CONTRACT.md §3.9):
//
//	receipt in review as short, its invoice now covered (a top-up arrived)
//	    -> credit through the one credit (the scanner does this too; this is
//	       the safety net), after the scanner's sanctions screen for a coin
//	       whose senders the chain names: a hold is the scanner's hold, and
//	       senders that cannot be read now wait for a later run
//	credited receipt at final depth (or credited long ago and never final)
//	    that the daemon no longer shows with the same output and amount,
//	    from a wallet that passed its identity check, whose scanner is
//	    current and within max_lag_blocks of a known network height, and
//	    that is the final depth past the receipt (mmm/ZCASH-CONTRACT.md §3.13.2)
//	    -> orphaned; when its invoice is no longer covered by its other
//	       receipts, end what the credit granted, take the credit back and
//	       hold the receipt for review (orphaned), so `bringyourctl crypto
//	       credit` can grant it again. More than
//	       PaymentReconcileSettings.CryptoMaxOrphansPerRun at once ends none:
//	       an error for an operator (a rebuilt or resyncing wallet looks like
//	       that).
//	       A coin whose credits stand over a reorg (Bitcoin,
//	       cryptoWalletKeepsCredits) ends none: its transaction is recorded
//	       once for an operator (an error event, written once), and its
//	       receipts are marked orphaned, out of the re-verification
//	    otherwise -> skipped and retried next run (an error when the wallet
//	       cannot be trusted at all)
//	the daemon's incoming total over a day of final blocks differs from our
//	    receipts' -> error (ledger): an output the scanner missed, for example
//	    beyond the Monero lookahead
//
// The first leg needs no daemon but to screen a coin whose senders the chain
// names (without one, such a coin's review is left uncredited). The others
// run when the coin's vault file is there; with none, credited receipts
// awaiting re-verification are an error (they cannot be checked), and nothing
// else is to be done.

// A credited receipt not stamped final this long after the scanner last saw
// it is re-checked anyway: a credited transaction that left the chain stops
// being reported, so it would never reach final depth.
const cryptoReconcileStaleCredit = 2 * time.Hour

// Blocks in a day, per coin: the ledger leg's window.
func cryptoBlocksPerDay(assetConfig *CryptoPayAssetConfig, asset string, height int64) int64 {
	switch asset {
	case model.CryptoAssetXmr:
		// 2-minute blocks
		return 720
	case model.CryptoAssetZec:
		if 0 < assetConfig.Nu7ActivationHeight && assetConfig.Nu7ActivationHeight <= height {
			// 25-second blocks after NU7
			return 3456
		}
		// 75-second blocks
		return 1152
	}
	return 0
}

func reconcileMonero(run *paymentReconcileRun, since time.Time) (bool, error) {
	return reconcileCryptoAsset(run, model.CryptoAssetXmr)
}

func reconcileZcash(run *paymentReconcileRun, since time.Time) (bool, error) {
	return reconcileCryptoAsset(run, model.CryptoAssetZec)
}

func reconcileBittensor(run *paymentReconcileRun, since time.Time) (bool, error) {
	return reconcileCryptoAsset(run, model.CryptoAssetTao)
}

func reconcileBitcoin(run *paymentReconcileRun, since time.Time) (bool, error) {
	return reconcileCryptoAsset(run, model.CryptoAssetBtc)
}

func reconcileEthereum(run *paymentReconcileRun, since time.Time) (bool, error) {
	return reconcileCryptoAsset(run, model.CryptoAssetEth)
}

func reconcileCryptoAsset(run *paymentReconcileRun, asset string) (bool, error) {
	// the chain readers' own reads run on the run's session (cryptoWithSession)
	ctx := cryptoWithSession(run.clientSession.Ctx, run.connOwner)
	store := cryptoAssetMarket(asset)
	config := cryptoPayConfigFunc()
	policy := cryptoIntentPolicyFor(config, asset)
	// the coin's chain source: leg 1's screen and leg 2's re-verification
	// read it. Building it calls nothing
	wallet, _, walletErr := cryptoWalletForAsset(config, asset)

	// leg 1: receipts held as short whose invoice is now covered. A coin whose
	// senders the chain names is screened first, as the scanner screens it
	// (crypto_pay_screen.go): clean is credited; a match, or a sender that
	// cannot be screened, is held for review instead (the scanner's hold);
	// senders that cannot be read now, or no chain source to read them from,
	// leave the invoice uncredited until a later run or scan. A dry run
	// screens without holding, and records would_credit only for a clean one
	screened := slices.Contains(cryptoPayScreenedAssets, asset)
	review := model.ListCryptoPaymentReceiptsByStateInConn(
		run.connOwner,
		ctx,
		asset,
		[]string{model.CryptoReceiptStateReview},
		run.runSettings().RowLimit,
	)
	intentIds := []server.Id{}
	seenIntents := map[server.Id]bool{}
	for _, receipt := range review {
		if receipt.IntentId == nil || !cryptoReceiptCounts(receipt) || seenIntents[*receipt.IntentId] {
			continue
		}
		seenIntents[*receipt.IntentId] = true
		intentIds = append(intentIds, *receipt.IntentId)
	}
	for _, intentId := range intentIds {
		run.examine(store)
		intent := model.GetCryptoPaymentIntentInConn(run.connOwner, ctx, intentId)
		if intent == nil || intent.CreditedAt != nil || intent.VoidedAt != nil {
			continue
		}
		receipts := model.GetCryptoPaymentReceiptsForIntentInConn(run.connOwner, ctx, intentId)
		view := cryptoEvaluateIntent(intent, receipts, policy, run.now)
		if view.Action != cryptoIntentActionCredit {
			continue
		}
		if screened {
			if walletErr != nil {
				// never credited unscreened
				continue
			}
			// the screen reads the chain source: a store call of the run's
			// budget, as each of leg 2's
			if !run.spend(store) {
				return false, nil
			}
			var outcome cryptoScreenOutcome
			if run.dryRun {
				outcome, _, _ = cryptoScreenReceipts(ctx, asset, wallet, view.CreditReceipts)
			} else {
				outcome = cryptoScreenCreditInConn(run.connOwner, ctx, asset, intentId, wallet, view.CreditReceipts)
			}
			if outcome != cryptoScreenClean {
				continue
			}
		}
		details := map[string]any{"intent_id": intentId.String(), "leg": "credit", "reason": "review_cleared"}
		if run.dryRun {
			run.record(store, model.PaymentReconcileActionWouldCredit, intent.NetworkId, intentId.String(), details)
			continue
		}
		credited, err := cryptoCreditIntentInConn(run.connOwner, run.clientSession, intent, &cryptoCredit{
			usdNanoCents: view.CreditUsd,
			receipts:     view.CreditReceipts,
			receiptUsd:   view.ReceiptUsdValue,
			late:         view.Late,
		})
		if err != nil {
			run.record(store, model.PaymentReconcileActionError, intent.NetworkId, intentId.String(), map[string]any{
				"error": err.Error(),
				"leg":   "credit",
			})
			continue
		}
		if credited {
			run.record(store, model.PaymentReconcileActionCredited, intent.NetworkId, intentId.String(), details)
		}
	}

	toVerify := model.ListCryptoPaymentReceiptsToVerifyInConn(
		run.connOwner,
		ctx,
		asset,
		run.now.Add(-paymentReconcileWindow),
		run.now.Add(-cryptoReconcileStaleCredit),
		run.runSettings().RowLimit,
	)
	if walletErr != nil {
		if len(toVerify) == 0 {
			return true, nil
		}
		return false, fmt.Errorf("%d credited %s receipts await re-verification, but the wallet daemon is not configured", len(toVerify), asset)
	}

	// leg 2: credited receipts must still be on the chain, by the word of a
	// wallet that can be trusted to know. A reader of final transactions only
	// (TAO's finalized blocks, SOL's finalized commitment) credited nothing
	// that can leave the chain, so it is not asked again
	irreversible := false
	if final, ok := wallet.(cryptoWalletIrreversible); ok {
		irreversible = final.Irreversible()
	}
	if 0 < len(toVerify) && !irreversible {
		cursor := model.GetCryptoScanCursorInConn(run.connOwner, ctx, asset)
		refused := ""
		// the check reads the daemon (its network, a pool address): a store
		// call of the leg's, and a read that failed transiently is sent once
		// more (payment_reconcile_retry.go)
		if !run.spend(store) {
			return false, nil
		}
		_, checkErr := paymentReconcileStoreCall(run, store, func() (bool, error) {
			return true, cryptoCheckWallet(ctx, run.connOwner, asset, wallet)
		})
		if checkErr != nil {
			refused = "the wallet check failed: " + checkErr.Error()
		} else if !cryptoCursorFresh(cursor, config, run.now) {
			refused = "the scanner is not current"
		} else if cursor.WalletHeight == nil || cursor.NetworkHeight == nil ||
			!cryptoWalletCaughtUp(config, asset, *cursor.WalletHeight, *cursor.NetworkHeight) {
			refused = "the wallet has not caught up with a known network height"
		}
		if refused != "" {
			run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{
				"error":    fmt.Sprintf("%d credited receipts not re-verified: %s", len(toVerify), refused),
				"leg":      "verify",
				"receipts": len(toVerify),
			})
		} else if !cryptoReconcileVerify(run, config, asset, store, wallet, policy, toVerify, *cursor.WalletHeight) {
			return false, nil
		}
	}

	// leg 3: the daemon's incoming total over a day of final blocks equals our
	// receipts', whenever the daemon is configured (sold or not) and its
	// scanner current: a scanner that is behind has not recorded what the
	// daemon shows (cryptoReconcileLedger checks).
	if !run.spend(store) {
		return false, nil
	}
	if err := cryptoReconcileLedger(run, config, asset, store, wallet); err != nil {
		run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{
			"error": err.Error(),
			"leg":   "ledger",
		})
	}
	return true, nil
}

// cryptoReconcileVerify is leg 2 on a wallet already found trustworthy:
// every credited receipt's transaction must still show the same output and
// amount. A receipt the wallet does not show is gone only once the wallet is
// the final depth past it; more than the settings' CryptoMaxOrphansPerRun gone
// at once ends or marks none. complete = false when the run's budget ran out.
func cryptoReconcileVerify(
	run *paymentReconcileRun,
	config *CryptoPayConfig,
	asset string,
	store string,
	wallet cryptoWallet,
	policy *cryptoIntentPolicy,
	toVerify []*model.CryptoPaymentReceipt,
	walletHeight int64,
) (complete bool) {
	// a reader's own read of the pool (a present payment's addresses) runs on
	// the run's session (cryptoWithSession), never a second connection
	ctx := cryptoWithSession(run.clientSession.Ctx, run.connOwner)
	assetConfig := config.Asset(asset)
	byTx := map[string][]*model.CryptoPaymentReceipt{}
	txIds := []string{}
	for _, receipt := range toVerify {
		if _, ok := byTx[receipt.TxId]; !ok {
			txIds = append(txIds, receipt.TxId)
		}
		byTx[receipt.TxId] = append(byTx[receipt.TxId], receipt)
	}
	type vanished struct {
		receipt *model.CryptoPaymentReceipt
		reason  string
	}
	gone := []*vanished{}
	for _, txId := range txIds {
		if !run.spend(store) {
			return false
		}
		// a read that failed transiently is sent once more
		// (payment_reconcile_retry.go)
		var walletReceipts []*cryptoWalletReceipt
		found, err := paymentReconcileStoreCall(run, store, func() (bool, error) {
			receipts, found, err := wallet.Transaction(ctx, txId)
			walletReceipts = receipts
			return found, err
		})
		if err != nil {
			run.record(store, model.PaymentReconcileActionError, nil, txId, map[string]any{
				"error": err.Error(),
				"leg":   "verify",
			})
			continue
		}
		finalKeys := []model.CryptoPaymentReceiptKey{}
		for _, receipt := range byTx[txId] {
			run.examine(store)
			var present *cryptoWalletReceipt
			if found {
				for _, walletReceipt := range walletReceipts {
					if walletReceipt.OutputKey == receipt.OutputKey &&
						walletReceipt.AmountAtomic == uint64(receipt.AmountAtomic) &&
						0 < walletReceipt.BlockHeight {
						present = walletReceipt
					}
				}
			}
			if present != nil {
				if receipt.FinalAt == nil && assetConfig != nil &&
					assetConfig.FinalConfirmationsAt(int64(present.BlockHeight)) <= int64(present.Confirmations) {
					finalKeys = append(finalKeys, receipt.Key())
				}
				continue
			}
			if receipt.BlockHeight == nil || walletHeight < *receipt.BlockHeight+assetConfig.FinalConfirmationsAt(*receipt.BlockHeight) {
				// not yet the final depth behind the wallet: next run
				continue
			}
			reason := "tx_not_found"
			if found {
				reason = "output_changed"
			}
			gone = append(gone, &vanished{receipt: receipt, reason: reason})
		}
		if !run.dryRun {
			model.MarkCryptoPaymentReceiptsFinalInConn(run.connOwner, ctx, asset, finalKeys, run.now)
		}
	}
	if run.runSettings().CryptoMaxOrphansPerRun < len(gone) {

		run.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{
			"error": fmt.Sprintf(
				"%d credited receipts are no longer shown by the wallet at once; nothing was ended or marked. A rebuilt or resyncing wallet looks like this: check it, and act only on what really left the chain",
				len(gone),
			),
			"leg":      "verify",
			"receipts": len(gone),
		})
		glog.Errorf("[reconcile]%s: %d credited receipts vanished at once; ended none\n", store, len(gone))
		return true
	}
	if keeper, ok := wallet.(cryptoWalletKeepsCredits); ok && keeper.KeepsCredits() {
		// the coin's credits stand over a reorg (Bitcoin, mmm/BTCPAY.md
		// §16.7): nothing is ended or taken back. Each transaction the chain
		// no longer shows is recorded once, a disposition for an operator, who
		// checks the Coinbase account; then its receipts are marked orphaned,
		// out of the re-verification, so later runs neither report them again
		// nor hold the coin's watermark for them. One transaction may have
		// paid several invoices: its record names each
		goneTxIds := []string{}
		goneByTx := map[string][]*vanished{}
		for _, candidate := range gone {
			// A compute lot is reversed on every chain before unlink (§48.8).
			// Keep the wallet's disposition for all other purchases.
			if id := candidate.receipt.IntentId; id != nil {
				intent := model.GetCryptoPaymentIntentInConn(run.connOwner, ctx, *id)
				if intent != nil && intent.Item == CryptoItemComputeCredits {
					cryptoReconcileOrphan(run, asset, store, candidate.receipt, policy, candidate.reason)
					continue
				}
			}
			txId := candidate.receipt.TxId
			if _, ok := goneByTx[txId]; !ok {
				goneTxIds = append(goneTxIds, txId)
			}
			goneByTx[txId] = append(goneByTx[txId], candidate)
		}
		for _, txId := range goneTxIds {
			candidates := goneByTx[txId]
			intentIds := []string{}
			for _, candidate := range candidates {
				if candidate.receipt.IntentId != nil {
					intentIds = append(intentIds, candidate.receipt.IntentId.String())
				}
			}
			details := map[string]any{
				"error":  "a credited payment is no longer on the chain; its credit stands (credits are never taken back for this coin): check the Coinbase account",
				"leg":    "verify",
				"reason": candidates[0].reason,
			}
			if 0 < len(intentIds) {
				details["intent_id"] = intentIds[0]
			}
			if 1 < len(intentIds) {
				details["intent_ids"] = intentIds
			}
			if !run.recordOnce(store, model.PaymentReconcileActionError, nil, txId, details) {
				// not recorded: its receipts stay to be verified, and the next
				// run records them
				continue
			}
			if run.dryRun {
				continue
			}
			for _, candidate := range candidates {
				model.SetCryptoPaymentReceiptsStateInConn(
					run.connOwner,
					ctx,
					candidate.receipt.IntentId,
					[]model.CryptoPaymentReceiptKey{candidate.receipt.Key()},
					model.CryptoReceiptStateOrphaned,
					"",
				)
			}
			glog.Errorf("[reconcile]%s: a credited payment for invoices %v is no longer on the chain; its credit stands\n", store, intentIds)
		}
		return true
	}
	for _, candidate := range gone {
		cryptoReconcileOrphan(run, asset, store, candidate.receipt, policy, candidate.reason)
	}
	return true
}

// cryptoReconcileOrphan handles a credited receipt the daemon no longer
// shows. While the invoice's other credited receipts still cover the payment,
// the receipt is only marked orphaned; otherwise the credit's grant is ended
// at now and the receipt is held for review (orphaned).
func cryptoReconcileOrphan(
	run *paymentReconcileRun,
	asset string,
	store string,
	receipt *model.CryptoPaymentReceipt,
	policy *cryptoIntentPolicy,
	reason string,
) {
	ctx := run.clientSession.Ctx
	evidence := receipt.TxId
	if receipt.IntentId == nil {
		return
	}
	intent := model.GetCryptoPaymentIntentInConn(run.connOwner, ctx, *receipt.IntentId)
	if intent == nil || intent.CreditedAt == nil {
		return
	}
	details := map[string]any{
		"intent_id": intent.IntentId.String(),
		"leg":       "verify",
		"reason":    reason,
	}

	// what the other credited receipts still carry
	var remainingAtomic int64
	var remainingUsd model.NanoCents
	usdKnown := true
	for _, other := range model.GetCryptoPaymentReceiptsForIntentInConn(run.connOwner, ctx, intent.IntentId) {
		if other.Key() == receipt.Key() || other.State != model.CryptoReceiptStateCredited {
			continue
		}
		remainingAtomic += other.AmountAtomic
		if other.UsdValueNanoCents == nil {
			usdKnown = false
		} else {
			remainingUsd += *other.UsdValueNanoCents
		}
	}
	// as the credit judged them: the coins against the amount, or, for a late
	// payment, their value against what was credited
	covered := policy.shortfall.AcceptAtomic(intent.AmountAtomic, intent.PriceUsdNanoCents) <= remainingAtomic
	if usdKnown && intent.CreditedUsdNanoCents != nil && policy.shortfall.AcceptValueNanoCents(*intent.CreditedUsdNanoCents) <= remainingUsd {
		covered = true
	}

	if covered {
		if !run.dryRun {
			model.SetCryptoPaymentReceiptsStateInConn(run.connOwner, ctx, receipt.IntentId, []model.CryptoPaymentReceiptKey{receipt.Key()}, model.CryptoReceiptStateOrphaned, "")
		}
		return
	}
	if intent.UnlinkedAt != nil {
		// unlinked, once final when its refund code was shown
		// (model/crypto_payment_refund_model.go; decision 31), or 30 days on:
		// the reconcile does not follow an unlinked invoice to what it bought
		// (only the buyer's refund code finds what a payment unlinked with its
		// code bought), so the credit stands, as every Bitcoin credit does over
		// a reorg. A payment that leaves the chain before it is final is still
		// linked, and ended below. The transaction is recorded once, a disposition for an
		// operator, who checks the wallet; then the receipt is marked
		// orphaned, out of the re-verification, so later runs neither report
		// it again nor hold the coin's watermark for it
		details["error"] = "a credited payment is no longer on the chain; its credit stands: the invoice was unlinked from what it bought, so the reconcile ends nothing (check the wallet)"
		if !run.recordOnce(store, model.PaymentReconcileActionError, nil, evidence, details) || run.dryRun {
			return
		}
		model.SetCryptoPaymentReceiptsStateInConn(run.connOwner, ctx, receipt.IntentId, []model.CryptoPaymentReceiptKey{receipt.Key()}, model.CryptoReceiptStateOrphaned, "")
		glog.Errorf("[reconcile]%s: a credited payment of invoice %s is no longer on the chain; its credit stands\n", store, intent.IntentId)
		return
	}
	if run.dryRun {
		run.record(store, model.PaymentReconcileActionWouldEnd, intent.NetworkId, evidence, details)
		return
	}

	// a compute credits invoice's lot is reversed by the sweep after the run
	// (CryptoComputeLotSweep), which reads the credit taken back below: the
	// ledger takes connections of its own, which the run's pinned session
	// may not (crypto_pay_compute.go)

	market, transactionId := model.CryptoPaymentRenewalHandle(intent)
	plan := slices.Contains(cryptoPayKnownPlans, intent.Item)
	var endedNetworkIds []server.Id
	var endErr error
	server.HandleError(func() {
		server.TxInConn(ctx, run.connOwner, func(tx server.PgTx) {
			endedNetworkIds, _ = model.EndCryptoPaymentGrantInTx(tx, ctx, intent, market, transactionId, plan, run.now)
			model.SetCryptoPaymentReceiptsStateInTx(tx, ctx, receipt.IntentId, []model.CryptoPaymentReceiptKey{receipt.Key()}, model.CryptoReceiptStateReview, model.CryptoReviewReasonOrphaned)
			// the credit is taken back with what it granted: the invoice reads
			// review/orphaned, and `bringyourctl crypto credit` grants it again
			// if the payment turns out to be on the chain after all
			model.UncreditCryptoPaymentIntentInTx(tx, ctx, intent.IntentId)
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		endErr = err
	})
	if endErr != nil {
		run.record(store, model.PaymentReconcileActionError, intent.NetworkId, evidence, map[string]any{
			"error":     endErr.Error(),
			"leg":       "end",
			"intent_id": intent.IntentId.String(),
		})
		return
	}
	for _, networkId := range endedNetworkIds {
		model.UpdateProNetworkInConn(run.connOwner, ctx, networkId)
	}
	run.record(store, model.PaymentReconcileActionEnded, intent.NetworkId, evidence, details)
	glog.Infof("[reconcile]%s: invoice %s paid by a transaction that left the chain; its credit was ended\n", store, intent.IntentId)
}

// cryptoReconcileLedger compares the daemon's incoming total over the last
// day of final blocks with our receipts'.
func cryptoReconcileLedger(
	run *paymentReconcileRun,
	config *CryptoPayConfig,
	asset string,
	store string,
	wallet cryptoWallet,
) error {
	ctx := run.clientSession.Ctx
	assetConfig := config.Asset(asset)
	cursor := model.GetCryptoScanCursorInConn(run.connOwner, ctx, asset)
	if cursor == nil || cursor.LastSuccessAt == nil || cursor.WalletHeight == nil ||
		3*config.ScanIntervalFor(asset) < run.now.Sub(*cursor.LastSuccessAt) {
		// the scanner is behind; the quote path already stops selling
		return nil
	}
	walletTop := *cursor.WalletHeight
	// blocks at least the final depth deep: h <= top - final
	toHeight := walletTop - assetConfig.FinalConfirmationsAt(walletTop) + 1
	fromHeight := max(0, toHeight-cryptoBlocksPerDay(assetConfig, asset, toHeight))
	if toHeight <= fromHeight {
		return nil
	}
	// a read that failed transiently is sent once more
	// (payment_reconcile_retry.go): on 2026-12-09 a few of the Monero
	// daemon's reads a day failed in transport (EOF, a reset), each one the
	// run's store error
	var walletReceipts []*cryptoWalletReceipt
	_, err := paymentReconcileStoreCall(run, store, func() (uint64, error) {
		receipts, walletHeight, err := wallet.IncomingSince(ctx, uint64(fromHeight))
		walletReceipts = receipts
		return walletHeight, err
	})
	if err != nil {
		return err
	}
	var walletTotal int64
	walletCount := 0
	for _, walletReceipt := range walletReceipts {
		if fromHeight <= int64(walletReceipt.BlockHeight) && int64(walletReceipt.BlockHeight) < toHeight && 0 < walletReceipt.BlockHeight {
			walletTotal += int64(walletReceipt.AmountAtomic)
			walletCount += 1
		}
	}
	ourTotal, ourCount := model.SumCryptoPaymentReceiptsInConn(run.connOwner, ctx, asset, fromHeight, toHeight)
	run.storeDetail(store)["ledger"] = map[string]any{
		"from_height": fromHeight,
		"to_height":   toHeight,
		"receipts":    ourCount,
	}
	if walletTotal != ourTotal || walletCount != ourCount {
		return fmt.Errorf(
			"ledger mismatch over heights [%d, %d): the wallet shows %d receipts totalling %d atomic, we hold %d totalling %d",
			fromHeight, toHeight, walletCount, walletTotal, ourCount, ourTotal,
		)
	}
	return nil
}
