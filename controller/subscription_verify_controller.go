package controller

// Client purchase reporting -- the wave-2 half of the lost-webhook fix
// (UPGRADE.md §4 item 2). The app reports proof of purchase (the Play purchase
// token, the App Store transaction JWS) and the server verifies it with the
// store and credits through the SAME idempotency gates the webhooks and the
// payment reconciler use:
//
//   - play: PlaySubscriptionRenewal -- purchase-token advisory xact lock with
//     the overlap re-checked inside the credit tx, so a client report racing an
//     RTDN delivery or the scheduled renewal task credits exactly once.
//   - apple: appleCreditSubscriptionTransactionInTx -- the
//     apple_subscription_transaction ledger (ON CONFLICT DO NOTHING,
//     rows-affected checked) in the same tx as the credit, so a client report
//     racing a notification or a reconcile pass credits exactly once.
//
// The client contract (sdk PurchaseReportBackoffMillis doc): persist the proof,
// retry with backoff until a TERMINAL status (credited, already_credited,
// wrong_network, invalid), and only then acknowledge (android) / finish()
// (apple). pending and transport/store errors are retryable. Because
// acknowledge/finish happens only after a terminal answer, a lost webhook is no
// longer lost money -- the store keeps redelivering the proof to the client
// until the server has seen it.

import (
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Purchase verify statuses. credited, already_credited, wrong_network and
// invalid are TERMINAL: the client stops retrying and finalizes with the
// store. pending is retryable. Transport/store failures are non-2xx (no
// status), also retryable.
const (
	VerifyPurchaseStatusCredited        = "credited"
	VerifyPurchaseStatusAlreadyCredited = "already_credited"
	VerifyPurchaseStatusPending         = "pending"
	VerifyPurchaseStatusInvalid         = "invalid"
	VerifyPurchaseStatusWrongNetwork    = "wrong_network"
)

// VerifyPurchaseReasonAccountUsedLately is why a restore was refused when the purchase
// is on a guest account with no sign-in that was used in the last 30 days
// (model.UnreachableGuestIdleTime). If the person no longer has its device, a restore
// from VerifyStorePurchaseResult.RetryDay on moves the purchase to them.
const VerifyPurchaseReasonAccountUsedLately = "account_used_lately"

type VerifyStorePurchaseResult struct {
	Status     string     `json:"status"`
	ExpiryTime *time.Time `json:"expiry_time,omitempty"`
	// Why a wrong_network answer may change by itself
	// (VerifyPurchaseReasonAccountUsedLately), and the first day on which a new
	// report can move the purchase, YYYY-MM-DD: a calendar day that counts from its
	// first hour in every time zone. Both are empty on every other answer.
	Reason   string `json:"reason,omitempty"`
	RetryDay string `json:"retry_day,omitempty"`
	// Why the purchase will never credit, beside status invalid, when the app
	// has something to say about it: a Stripe trial whose card failed its
	// check when it was attached (PurchaseErrorCodeIncorrectCvc; the buyer
	// tries again with a new payment sheet or checkout), or an App Store
	// sandbox purchase for a network that is not an internal tester
	// (PurchaseErrorCodeSandboxPurchase; the app shows a neutral line). Added
	// after status; older clients ignore it and stop at invalid.
	Error *OnboardingError `json:"error,omitempty"`
	// The invoice a card purchase stands on (in_...), on a card payment
	// report's credited, already_credited or pending answer for the caller's
	// own network: the id the stripe_invoice ledger and the renewals key the
	// credit on, which the app's purchase events carry as their store_ref.
	// Empty on every other answer and from the other verify endpoints.
	InvoiceId string `json:"invoice_id,omitempty"`
	// Beside wrong_network, for a compute or a Team purchase: the network the
	// purchase belongs to was credited for it, so nothing waits for the store to
	// tell of it again and the app can finish with the store. Without it the
	// store's proof is all there is of the payment: the app leaves the purchase
	// open and reports it again. Older clients ignore it.
	Held bool `json:"held,omitempty"`

	// Beside status invalid and an error that says why the free trial did not
	// start (PurchaseErrorCodeTrialUsed): what the customer is asked, while the
	// question is open. POST /subscription/stripe/trial-answer takes the answer.
	TrialQuestion *StripeTrialQuestion `json:"trial_question,omitempty"`
}

func verifyStatusResult(status string) *VerifyStorePurchaseResult {
	return &VerifyStorePurchaseResult{Status: status}
}

// The answer to a report of another network's purchase, which held says that
// network was credited for.
func verifyWrongNetworkResult(held bool) *VerifyStorePurchaseResult {
	return &VerifyStorePurchaseResult{Status: VerifyPurchaseStatusWrongNetwork, Held: held}
}

// NewVerifyStorePurchaseInvalid is the terminal "this proof will never
// credit" answer, exported for the api/handlers apple JWS verification step.
func NewVerifyStorePurchaseInvalid() *VerifyStorePurchaseResult {
	return verifyStatusResult(VerifyPurchaseStatusInvalid)
}

// CheckVerifyPurchaseRateLimit applies the shared per-account budget for the
// purchase-verify endpoints (they trigger verify-with-store work an abuser
// could spin). Every attempt counts -- checked and recorded atomically -- so
// failed verifies burn budget too. Exported because the apple endpoint checks
// it in api/handlers BEFORE the JWS cryptographic verification.
func CheckVerifyPurchaseRateLimit(clientSession *session.ClientSession) error {
	if err := model.CheckAndRecordAccountActionRateLimit(
		clientSession.Ctx,
		clientSession.ByJwt.UserId,
		model.AccountActionVerifyStorePurchase,
		model.AccountActionVerifyStorePurchaseWindowLimit,
		model.AccountActionVerifyStorePurchaseWindow,
	); err != nil {
		return fmt.Errorf("429 %s", err.Error())
	}
	return nil
}

// ----- play -----

const maxPlayPurchaseTokenLength = 4 * 1024

// The Play verify endpoint's db-backed steps. Replaceable only by the tests
// that drive VerifyPlayPurchase without a database; production never mutates
// these.
var playVerifyRateLimitFunc = CheckVerifyPurchaseRateLimit
var playVerifyRenewalFunc = PlaySubscriptionRenewal
var playPaymentIdNetworkIdFunc = model.SubscriptionGetNetworkIdForPaymentIdInConn

type VerifyPlayPurchaseArgs struct {
	// PackageName defaults to (and must match) this app's package.
	PackageName string `json:"package_name,omitempty"`
	// ProductId is the sku the client believes it bought. When set it must
	// name one of the token's line items; the credited sku is always the
	// store's, never the client's.
	ProductId     string `json:"product_id"`
	PurchaseToken string `json:"purchase_token"`
}

// VerifyPlayPurchase verifies a client-reported Play purchase token with the
// Android Publisher API (subscriptionsv2) and credits it through
// PlaySubscriptionRenewal -- the same advisory-lock-gated path the RTDN
// webhook and the payment reconciler use, so this is idempotent against both.
//
// decision table (store state -> status):
//
//	token unknown / malformed (400, 404, 410)                    -> invalid
//	linked account (obfuscated/external id) != session network   -> wrong_network,
//	                                                                or the move rules
//	                                                                when that account
//	                                                                is gone
//	                                                                (play_purchase_move_controller.go):
//	                                                                credited /
//	                                                                already_credited /
//	                                                                pending
//	no account identifiers                                       -> the unlinked
//	                                                                binding rules:
//	                                                                bound to the
//	                                                                session network
//	                                                                (credited /
//	                                                                already_credited),
//	                                                                or as a linked
//	                                                                one when it is
//	                                                                bound to another
//	SUBSCRIPTION_STATE_PENDING / PAUSED / ON_HOLD / GRACE        -> pending (retry)
//	SUBSCRIPTION_STATE_ACTIVE, credit landed                     -> credited
//	SUBSCRIPTION_STATE_ACTIVE, balance already overlaps expiry   -> already_credited
//	CANCELED with paid time left (auto-renew off)                -> as ACTIVE
//	CANCELED past its expiry / EXPIRED /
//	PENDING_PURCHASE_CANCELED / other                            -> invalid
//	Google API failure                                           -> error (non-2xx, retry)
func VerifyPlayPurchase(
	verifyPlayPurchase *VerifyPlayPurchaseArgs,
	clientSession *session.ClientSession,
) (*VerifyStorePurchaseResult, error) {
	// cheap validation first, so malformed requests burn no rate-limit budget
	// and no store API calls
	purchaseToken := verifyPlayPurchase.PurchaseToken
	if purchaseToken == "" || maxPlayPurchaseTokenLength < len(purchaseToken) {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	packageName := playPackageNameFunc()
	if verifyPlayPurchase.PackageName != "" && verifyPlayPurchase.PackageName != packageName {
		return NewVerifyStorePurchaseInvalid(), nil
	}

	if err := playVerifyRateLimitFunc(clientSession); err != nil {
		return nil, err
	}

	// a compute.* product goes to compute's own path, a consumable through
	// purchases.products and a subscription through subscriptionsv2, routed by
	// product family before Pro's reads anything, so it never grants Pro
	// (compute_store_play.go)
	if sidecar.ComputeStoreProductFamilyOf(verifyPlayPurchase.ProductId) {
		return computePlayStoreProcess().VerifyPurchase(verifyPlayPurchase, clientSession)
	}
	// and a team.* product to the Team's (team_store.go)
	if sidecar.TeamStoreProductFamilyOf(verifyPlayPurchase.ProductId) {
		return teamPlayVerifyPurchase(verifyPlayPurchase, clientSession)
	}

	sub, err := playGetSubscription(clientSession.Ctx, packageName, purchaseToken)
	if err != nil {
		if v, ok := err.(*server.HttpStatusError); ok {
			switch v.StatusCode {
			// malformed token, unknown token, purchase gone: this proof will
			// never verify -- terminal
			case 400, 404, 410:
				return NewVerifyStorePurchaseInvalid(), nil
			}
		}
		// credentials/backend trouble on our side: retryable, non-2xx
		return nil, err
	}

	// the wrong-account case: the token's linked network (set by the app via
	// setObfuscatedAccountId at purchase-flow launch), or the network the purchase
	// moved to from there, must match the session network where present. The purchase
	// of another network moves here when that account is gone; otherwise that network
	// still gets its credit through the webhook/reconciler paths, and this session
	// just isn't it.
	linkedNetworkId, ok := playLinkedNetworkId(clientSession, sub)
	if !ok {
		// linkage present but unparseable: not a purchase launched by this app
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if linkedNetworkId != nil &&
		playFollowMoveFunc(nil, clientSession.Ctx, purchaseToken, sub, *linkedNetworkId, true) != clientSession.ByJwt.NetworkId {
		return verifyPlayPurchaseOfAnotherNetwork(clientSession, &playMovePurchase{
			packageName:   packageName,
			purchaseToken: purchaseToken,
			sub:           sub,
			networkId:     *linkedNetworkId,
		})
	}

	switch sub.SubscriptionState {
	case "SUBSCRIPTION_STATE_PENDING",
		"SUBSCRIPTION_STATE_PAUSED",
		"SUBSCRIPTION_STATE_ON_HOLD",
		"SUBSCRIPTION_STATE_IN_GRACE_PERIOD":
		// not entitled yet (or the credit path will not credit it yet), but the
		// state can still resolve to ACTIVE -- keep retrying, do NOT finalize
		return verifyStatusResult(VerifyPurchaseStatusPending), nil
	case "SUBSCRIPTION_STATE_ACTIVE":
		// fall through to credit
	case "SUBSCRIPTION_STATE_CANCELED":
		// cancelled is not expired: the paid period credits like an active one's;
		// with no paid time left it never credits -- terminal
		if !playPurchasePaid(sub, server.NowUtc()) {
			return NewVerifyStorePurchaseInvalid(), nil
		}
	default:
		// EXPIRED / PENDING_PURCHASE_CANCELED / unknown: this report will
		// never credit through this endpoint -- terminal
		return NewVerifyStorePurchaseInvalid(), nil
	}

	if len(sub.LineItems) == 0 {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	// the credited sku is the store's line item; a client-claimed product that
	// matches no line item marks the report inconsistent
	if verifyPlayPurchase.ProductId != "" {
		found := false
		for _, item := range sub.LineItems {
			if item.ProductId == verifyPlayPurchase.ProductId {
				found = true
				break
			}
		}
		if !found {
			return NewVerifyStorePurchaseInvalid(), nil
		}
	}

	if linkedNetworkId == nil {
		// no account identifiers: bought outside the app's billing flow (the
		// Play Store's own pages, a Play promo code). Bound, once, to the
		// network whose signed-in app reports it, and credited there
		// (play_purchase_binding_controller.go). One that is bound already is its
		// network's, or moves when that account is gone.
		purchase, ok := playBoundPurchase(clientSession, packageName, purchaseToken, sub)
		if !ok {
			return NewVerifyStorePurchaseInvalid(), nil
		}
		if purchase == nil {
			return verifyPlayUnlinkedPurchase(clientSession, packageName, purchaseToken, sub)
		}
		boundNetworkId := purchase.networkId
		ownerNetworkId := playFollowMoveFunc(nil, clientSession.Ctx, purchaseToken, sub, boundNetworkId, true)
		if ownerNetworkId != clientSession.ByJwt.NetworkId {
			result, err := verifyPlayPurchaseOfAnotherNetwork(clientSession, purchase)
			if err == nil && result.Status == VerifyPurchaseStatusWrongNetwork {
				playRecordBoundToAnotherNetwork(clientSession.Ctx, purchaseToken, sub, clientSession.ByJwt.NetworkId, ownerNetworkId)
			}
			return result, err
		}
		if boundNetworkId == clientSession.ByJwt.NetworkId {
			return verifyPlayUnlinkedPurchase(clientSession, packageName, purchaseToken, sub)
		}
		// it moved here before: credited as any purchase of this network's
	}

	// the credit path: re-fetches the subscription, takes the purchase-token
	// advisory lock, and re-checks the overlap inside the credit tx -- the
	// same gate the RTDN webhook and the reconciler go through
	renewalResult, err := playVerifyRenewalFunc(
		&PlaySubscriptionRenewalArgs{
			NetworkId:      clientSession.ByJwt.NetworkId,
			PackageName:    packageName,
			SubscriptionId: sub.LineItems[0].ProductId,
			PurchaseToken:  purchaseToken,
		},
		clientSession,
	)
	if err != nil {
		return nil, err
	}
	if renewalResult.Terminal || renewalResult.Canceled && !renewalResult.Renewed && !renewalResult.ExpiryTime.After(server.NowUtc()) {
		// the paid time is over (or the state flipped to expired between the
		// two fetches). A paid-through cancellation the credit gate found
		// already covered falls through to already_credited.
		return NewVerifyStorePurchaseInvalid(), nil
	}
	expiryTime := renewalResult.ExpiryTime
	result := &VerifyStorePurchaseResult{ExpiryTime: &expiryTime}
	if renewalResult.Renewed {
		result.Status = VerifyPurchaseStatusCredited
	} else {
		result.Status = VerifyPurchaseStatusAlreadyCredited
	}
	return result, nil
}

// playLinkedNetworkId resolves the network the purchase token was launched
// for, using the same resolution as PlayWebhook: the external account id, or
// the obfuscated external account id as a subscription payment id falling back
// to a plain network id. nil (with ok) when the token carries no linkage;
// ok=false when linkage is present but unparseable.
func playLinkedNetworkId(
	clientSession *session.ClientSession,
	sub *PlaySubscription,
) (*server.Id, bool) {
	return playLinkedNetworkIdInConn(nil, clientSession, sub)
}

// Resolve the account link without acquiring another PostgreSQL session.
func playLinkedNetworkIdInConn(connOwner server.PgConn, clientSession *session.ClientSession, sub *PlaySubscription) (*server.Id, bool) {
	return playNetworkIdForIdentifiersInConn(connOwner, clientSession, sub.ExternalAccountIdentifiers)
}

// playNetworkIdForIdentifiersInConn is the network account identifiers name:
// the external account id, or the obfuscated external account id as a
// subscription payment id falling back to a plain network id. nil (with ok)
// when they name none; ok=false when present but unparseable.
func playNetworkIdForIdentifiersInConn(connOwner server.PgConn, clientSession *session.ClientSession, identifiers *PlayExternalAccountIdentifiers) (*server.Id, bool) {
	if identifiers == nil {
		return nil, true
	}
	if identifiers.ExternalAccountId != "" {
		networkId, err := server.ParseId(identifiers.ExternalAccountId)
		if err != nil {
			return nil, false
		}
		return &networkId, true
	}
	if identifiers.ObfuscatedExternalAccountId != "" {
		networkIdOrSubscriptionPaymentId, err := server.ParseId(identifiers.ObfuscatedExternalAccountId)
		if err != nil {
			return nil, false
		}
		networkId, err := playPaymentIdNetworkIdFunc(connOwner, clientSession.Ctx, networkIdOrSubscriptionPaymentId)
		if err != nil {
			// the obfuscated account id is just a plain network id
			networkId = networkIdOrSubscriptionPaymentId
		}
		return &networkId, true
	}
	return nil, true
}

// ----- apple -----

// appleVerifyNowFunc is the verify endpoint's clock. Tests fix it.
var appleVerifyNowFunc = server.NowUtc

type VerifyAppleTransactionArgs struct {
	// SignedTransaction is the StoreKit transaction JWS
	// (Transaction.jwsRepresentation), verified in api/handlers with the full
	// pinned-root webhook verifier before this controller sees claims.
	SignedTransaction string `json:"signed_transaction"`
}

// VerifyAppleTransactionClaims takes ALREADY VERIFIED transaction claims (the
// api/handlers pinned-root verifier ran first -- a client-reported JWS is an
// unauthenticated-content push, so it gets webhook-grade verification, unlike
// the reconciler's authenticated TLS pulls from Apple), validates them with
// the same validator the notification webhook uses, requires appAccountToken
// == the session network, and credits through
// appleCreditSubscriptionTransactionInTx -- the apple_subscription_transaction
// ledger gate shared with ProcessAppleNotification and the reconciler, so this
// is idempotent against both.
//
// decision table (claims -> status):
//
//	validation fails (account token, product, dates, price) -> invalid
//	a sandbox purchase (TestFlight) and the session network
//	is not an internal tester (apple_sandbox_testers.go)    -> invalid, with
//	                                                           error code
//	                                                           sandbox_purchase
//	a family member's copy (FAMILY_SHARED)                  -> a family grant
//	                                                           to the session
//	                                                           network, never a
//	                                                           sale (credited /
//	                                                           already_credited
//	                                                           / wrong_network /
//	                                                           invalid;
//	                                                           apple_family_grant_controller.go)
//	no appAccountToken                                      -> the binding
//	                                                           rules: an offer
//	                                                           code through the
//	                                                           welcome offer,
//	                                                           or when Apple
//	                                                           charged it, any
//	                                                           other purchase
//	                                                           to the session
//	                                                           network
//	                                                           (credited /
//	                                                           already_credited
//	                                                           / wrong_network /
//	                                                           invalid;
//	                                                           apple_offer_code_binding_controller.go)
//	appAccountToken != session network                      -> wrong_network,
//	                                                           unless the move
//	                                                           rules move the
//	                                                           subscription of a
//	                                                           deleted account,
//	                                                           or of a guest
//	                                                           nobody can reach,
//	                                                           here (credited /
//	                                                           already_credited;
//	                                                           apple_subscription_move_controller.go)
//	appAccountToken == session network, and the subscription
//	moved from it to another account                        -> the same rules:
//	                                                           wrong_network
//	                                                           while that account
//	                                                           can be reached
//	refunded or revoked (a revocationDate, or a refund on
//	record that Apple didn't take back)                     -> invalid
//	upgraded (isUpgraded: it went on as another transaction) -> invalid
//	ledger insert landed                                    -> credited
//	transaction already in the ledger                       -> already_credited
//
// There is no apple pending: a client only holds a transaction JWS once the
// purchase completed (an Ask to Buy in progress has no transaction to report).
//
// A compute.* product goes to compute's own path (compute_store_apple.go),
// routed by product family before anything here reads the claims, so it never
// grants Pro and Pro's products never credit compute.
func VerifyAppleTransactionClaims(
	transactionClaims map[string]any,
	allowedProductIds []string,
	clientSession *session.ClientSession,
) (*VerifyStorePurchaseResult, error) {
	if productId, _ := appleControllerStringClaim(transactionClaims, "productId"); sidecar.ComputeStoreProductFamilyOf(productId) {
		return computeAppleStoreProcess().VerifyReport(clientSession, transactionClaims)
	}
	// and a team.* product to the Team's (team_store.go)
	if productId, _ := appleControllerStringClaim(transactionClaims, "productId"); sidecar.TeamStoreProductFamilyOf(productId) {
		return teamAppleVerifyTransaction(clientSession.Ctx, transactionClaims, clientSession.ByJwt.NetworkId)
	}
	// SignedDate here is only the "claims are being judged now" anchor for the
	// purchase-date plausibility window; the JWS's own signedDate was already
	// used by the handler for certificate-chain validity
	notification := AppleNotificationDecodedPayload{
		SignedDate:      appleVerifyNowFunc().UnixMilli(),
		TransactionInfo: transactionClaims,
	}
	transaction, err := validateAppleTransactionAccount(notification, allowedProductIds, true, true)
	if err != nil {
		glog.Infof("[sub]verify apple transaction: %s\n", err)
		return NewVerifyStorePurchaseInvalid(), nil
	}
	// every credit this report can make goes to the session network (its own
	// token, its binding, or a move to it), so that network decides a sandbox
	// purchase
	if appleSandboxCreditRefused(transaction, clientSession.ByJwt.NetworkId) {
		return appleSandboxPurchaseRefusal(), nil
	}
	if transaction.familyShared {
		// a family member's copy of the organizer's subscription: bound to the
		// session network and granted Pro as a family grant, never a sale
		// (owner 2026-12-08, "Give family members Pro";
		// apple_family_grant_controller.go)
		return verifyAppleFamilySharedTransaction(clientSession.Ctx, transaction, clientSession.ByJwt.NetworkId)
	}
	if transaction.unboundAccountToken {
		// no appAccountToken: bought in Apple's sheets or the App Store, and
		// bound to the session network by the binding rules
		// (apple_offer_code_binding_controller.go)
		return verifyAppleUnboundTransaction(clientSession.Ctx, transaction, clientSession.ByJwt.NetworkId)
	}

	if transaction.networkId != clientSession.ByJwt.NetworkId {
		// another account's purchase stays its own (wrong_network), unless
		// that account is gone and the subscription moves here
		return verifyAppleTransactionForAnotherNetwork(clientSession.Ctx, transaction, clientSession.ByJwt.NetworkId)
	}
	if transaction.revoked {
		// Apple refunded or revoked it: nothing to credit, and the refund's
		// end has run (the credit gate refuses it as well). The binding and
		// move rules above refuse it on their own paths
		glog.Infof("[sub]verify apple transaction %s: refunded or revoked\n", transaction.transactionId)
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if transaction.upgraded {
		// the subscription went on as another transaction, which is the one
		// to credit (the credit gate refuses this one as well)
		glog.Infof("[sub]verify apple transaction %s: upgraded\n", transaction.transactionId)
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if appleSubscriptionMovedAway(clientSession.Ctx, transaction, clientSession.ByJwt.NetworkId) {
		// a guest that is opened again after a restore moved its subscription:
		// the token still names it, and the account that holds the
		// subscription now keeps it while it can be reached
		return verifyAppleTransactionForAnotherNetwork(clientSession.Ctx, transaction, clientSession.ByJwt.NetworkId)
	}

	credited := false
	var creditErr error
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		credited = false
		creditErr = nil
		if !appleNetworkExistsInTx(tx, clientSession.Ctx, transaction.networkId) {
			creditErr = fmt.Errorf("session network does not exist")
			return
		}
		// the ledger row's notification_uuid column is only a provenance
		// pointer; a client report has no notification, so it gets a fresh id
		// (the reconciler does the same)
		credited = appleCreditSubscriptionTransactionInTx(tx, clientSession.Ctx, server.NewId(), transaction)
		// ReadCommitted, like the webhook's and the reconciler's credit: the
		// ledger gate is insert-then-check, and the period's Pro cycle grant
		// reads the chain after its lock (model.GrantProCycleInTx)
	}, server.TxReadCommitted)
	if creditErr != nil {
		return nil, creditErr
	}

	if credited {
		model.UpdateProNetwork(clientSession.Ctx, transaction.networkId)
	}
	if transaction.revoked {
		// the credit gate knows a refund these claims are older than
		glog.Infof("[sub]verify apple transaction %s: refunded since\n", transaction.transactionId)
		return NewVerifyStorePurchaseInvalid(), nil
	}

	expiryTime := transaction.expiresTime
	result := &VerifyStorePurchaseResult{ExpiryTime: &expiryTime}
	if credited {
		result.Status = VerifyPurchaseStatusCredited
	} else {
		result.Status = VerifyPurchaseStatusAlreadyCredited
	}
	return result, nil
}
