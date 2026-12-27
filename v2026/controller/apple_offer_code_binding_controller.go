package controller

// App Store transactions without an appAccountToken (UPGRADE.md A1). A
// purchase made through the app's own purchase call names its network in the
// token. One made in Apple's sheets or in the App Store carries none: an offer
// code redeemed through AppStore.presentOfferCodeRedeemSheet or an
// apps.apple.com/redeem link, and the subscription that sheet sells when the
// code cannot be used. Nothing in such a transaction names a network, so its
// subscription (original transaction id) is bound to one, once:
//
//   - only through the authenticated verify endpoint, for the network whose
//     signed-in app reports Apple's signed transaction (verified against the
//     pinned Apple roots, this app's bundle and an accepted environment in
//     api/handlers before any claim reaches here);
//   - an offer-code purchase (offerType 3) made under the welcome offer binds
//     through it and redeems it: its offerIdentifier names the welcome offer
//     (the configured reference name, or the code the network was issued),
//     the network was issued a welcome offer with an App Store code and has
//     not redeemed it, and the purchase happened while the offer was
//     unexpired. The welcome offer codes are issued by this server, one per
//     network (model.IssueOnboardingOffer);
//   - an offer-code purchase outside those rules that Apple charged (a price,
//     not refunded) is bound to the reporting network and credited, and
//     redeems nothing (owner 2026-12-08, "Yes, credit every paid one"): the
//     rules decide what we offer, never whether a charge delivers. A code
//     redeemed after the offer expired was charged and refused. A free code
//     outside the rules stays refused; the paid renewal it turns into is not
//     an offer code and binds as the next rule says;
//   - any other purchase is bound to the reporting network (owner 2026-12-08,
//     "bind via signed-in check"): customers whose code could not be used
//     bought the plain yearly trial in Apple's sheet, and its trial and the
//     paid year it converts to were refused;
//   - never a family member's copy (inAppOwnershipType FAMILY_SHARED), which
//     is a family grant of its own (apple_family_grant_controller.go), and
//     never a transaction Apple refunded or revoked;
//   - only when the subscription is not bound yet.
//
// The binding, the offer redemption and the credit (through the
// apple_subscription_transaction ledger gate) commit together or not at all.
// Renewals of a bound subscription resolve to the same network, in the verify
// endpoint, the notification webhook and the reconciler. A subscription bound
// to another network stays that network's: the report answers wrong_network
// and is recorded once for support (bound_to_another_network), unless the
// bound account is deleted, or is a guest nobody can reach, and the move rules
// move the subscription to the reporting account
// (apple_subscription_move_controller.go). There is no binding by email or any
// other guess.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// appleOfferCodeIssueSkew allows for clock skew between Apple's purchaseDate
// and our issued_at.
const appleOfferCodeIssueSkew = 5 * time.Minute

// appleOfferCodeBindingTx is the transactional state the binding rules read and
// write. The production implementation is one db transaction; tests use a fake.
type appleOfferCodeBindingTx interface {
	// BoundNetworkId is the network the original transaction id is bound to
	BoundNetworkId(originalTransactionId string) (server.Id, bool)
	// NetworkExists locks the network row for the rest of the tx
	NetworkExists(networkId server.Id) bool
	// OfferForUpdate reads the network's welcome offer and locks it
	OfferForUpdate(networkId server.Id) *model.OnboardingOffer
	// Bind records originalTransactionId -> networkId with the offer
	// identifier that bound it; false if already bound
	Bind(transaction *validatedAppleTransaction, networkId server.Id, offerIdentifier string) bool
	// RedeemOffer stamps the offer redeemed on apple at `at`; false if it was
	// not eligible at `at`
	RedeemOffer(networkId server.Id, at time.Time) bool
	// Credit is appleCreditSubscriptionTransactionInTx
	Credit(transaction *validatedAppleTransaction) bool
	// CreditedNetworkId is the network the ledger credited the transaction to
	CreditedNetworkId(transactionId string) (server.Id, bool)
	// MovedTo is the subscription's move, nil when it never moved
	MovedTo(originalTransactionId string) *model.StorePurchaseMove
}

type appleOfferCodeBindingResult struct {
	status string
	// reason is why a report was refused (logged)
	reason string
	// boundNetworkId is the network the subscription is bound to, with status
	// wrong_network: another one, or the session network after the subscription
	// moved away from it. The caller applies the move rules
	boundNetworkId *server.Id
	// commit is false when the tx must roll back (nothing may persist)
	commit bool
	err    error
}

func appleOfferCodeRefused(reason string) appleOfferCodeBindingResult {
	return appleOfferCodeBindingResult{status: VerifyPurchaseStatusInvalid, reason: reason}
}

// appleOfferIdentifierMatches: the transaction's offerIdentifier names the
// welcome offer, by the offer code's reference name or by the code the network
// was issued.
func appleOfferIdentifierMatches(offerIdentifier string, referenceName string, offer *model.OnboardingOffer) bool {
	offerIdentifier = strings.TrimSpace(offerIdentifier)
	if offerIdentifier == "" {
		return false
	}
	if name := strings.TrimSpace(referenceName); name != "" && strings.EqualFold(offerIdentifier, name) {
		return true
	}
	if offer != nil && offer.AppleOfferCode != nil {
		if code := strings.TrimSpace(*offer.AppleOfferCode); code != "" && strings.EqualFold(offerIdentifier, code) {
			return true
		}
	}
	return false
}

// appleBindUnboundTransaction applies the binding rules to a verified
// transaction that carries no appAccountToken, reported by sessionNetworkId.
// On a credit the transaction's networkId is the session network. A
// subscription bound to another network answers wrong_network with
// boundNetworkId; the caller applies the move rules after this tx.
func appleBindUnboundTransaction(
	store appleOfferCodeBindingTx,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	referenceName string,
) appleOfferCodeBindingResult {
	if !transaction.unboundAccountToken || transaction.originalTransactionId == "" {
		return appleOfferCodeRefused("not an unbound transaction")
	}
	if !store.NetworkExists(sessionNetworkId) {
		return appleOfferCodeBindingResult{err: errors.New("session network does not exist")}
	}

	if boundNetworkId, ok := store.BoundNetworkId(transaction.originalTransactionId); ok {
		if boundNetworkId != sessionNetworkId {
			return appleOfferCodeBindingResult{
				status:         VerifyPurchaseStatusWrongNetwork,
				reason:         "subscription is bound to another network",
				boundNetworkId: &boundNetworkId,
			}
		}
		if move := store.MovedTo(transaction.originalTransactionId); move != nil &&
			move.FromNetworkId == sessionNetworkId && move.ToNetworkId != sessionNetworkId {
			// a guest that is opened again after a restore moved its
			// subscription: the move rules decide, as for a token
			return appleOfferCodeBindingResult{
				status:         VerifyPurchaseStatusWrongNetwork,
				reason:         "subscription moved to another network",
				boundNetworkId: &boundNetworkId,
			}
		}
		// a renewal (or a repeated report) of a subscription bound to this
		// network: the ledger gate decides credited vs already_credited
		transaction.networkId = sessionNetworkId
		return appleBoundCredit(store, transaction)
	}

	// A family member's copy (inAppOwnershipType FAMILY_SHARED) is not a
	// purchase: the organizer pays once. It carries the organizer's price, so
	// its credit would record a second sale with its revenue and a paying
	// subscriber in every read of the ledger's price (revenue, founder, trial
	// and win-back), and the App Store cannot set an account token on it
	// either. The verify endpoint grants it as a family grant before these
	// rules (apple_family_grant_controller.go); here it is refused. A
	// transaction Apple refunded or revoked binds nothing.
	if transaction.familyShared {
		return appleOfferCodeRefused("a family member's shared access is not a purchase")
	}
	if transaction.revoked {
		return appleOfferCodeRefused("Apple refunded or revoked the purchase")
	}
	if transaction.offerType == appleOfferTypeOfferCode {
		return appleBindOfferCodeRedemption(store, transaction, sessionNetworkId, referenceName)
	}
	return appleBindSignedInPurchase(store, transaction, sessionNetworkId, model.AppleBindingSignedInReport)
}

// appleWelcomeOfferRefusal is why an offer-code redemption is not one of the
// welcome offer the session network was issued, "" when it is: the offer
// names an App Store code, the transaction's offerIdentifier names the offer,
// the offer is unredeemed, and Apple's purchaseDate falls inside the offer's
// window (the signed date, not the time of the report: a report can be
// retried days after the purchase).
func appleWelcomeOfferRefusal(
	offer *model.OnboardingOffer,
	transaction *validatedAppleTransaction,
	referenceName string,
) string {
	switch {
	case offer == nil:
		return "network was never issued a welcome offer"
	case offer.AppleOfferCode == nil || strings.TrimSpace(*offer.AppleOfferCode) == "":
		return "network was never issued an App Store offer code"
	case !appleOfferIdentifierMatches(transaction.offerIdentifier, referenceName, offer):
		return "offer code is not the welcome offer"
	case offer.RedeemedAt != nil:
		return "welcome offer already redeemed"
	case !transaction.purchaseTime.Before(offer.ExpiresAt):
		return "welcome offer expired before the purchase"
	case transaction.purchaseTime.Before(offer.IssuedAt.Add(-appleOfferCodeIssueSkew)):
		return "purchase predates the welcome offer"
	}
	return ""
}

// appleBindOfferCodeRedemption binds an offer-code redemption. One under the
// welcome offer the session network was issued binds through it, redeems the
// offer and credits the transaction. Any other that Apple charged binds to the
// session network and is credited like a purchase reported by the signed-in
// app, redeeming nothing (owner 2026-12-08, "Yes, credit every paid one"). A
// free one outside the welcome offer's rules stays refused: nothing was
// charged.
//
// Either way a transaction the ledger credited to another network stays that
// network's (wrong_network), and one credited to the session network before
// any binding (a credit by hand from the store's record) binds and answers
// already_credited, so its renewals resolve.
func appleBindOfferCodeRedemption(
	store appleOfferCodeBindingTx,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	referenceName string,
) appleOfferCodeBindingResult {
	offer := store.OfferForUpdate(sessionNetworkId)
	if refusal := appleWelcomeOfferRefusal(offer, transaction, referenceName); refusal != "" {
		if transaction.priceMilliunits <= 0 {
			return appleOfferCodeRefused(refusal)
		}
		return appleBindSignedInPurchase(store, transaction, sessionNetworkId, model.AppleBindingChargedOfferCode)
	}

	if creditedNetworkId, credited := store.CreditedNetworkId(transaction.transactionId); credited && creditedNetworkId != sessionNetworkId {
		return appleOfferCodeBindingResult{
			status: VerifyPurchaseStatusWrongNetwork,
			reason: "transaction is credited to another network",
		}
	}
	if !store.Bind(transaction, sessionNetworkId, transaction.offerIdentifier) {
		return appleOfferCodeRefused("subscription is already bound")
	}
	if !store.RedeemOffer(sessionNetworkId, transaction.purchaseTime) {
		// roll back the binding
		return appleOfferCodeRefused("welcome offer could not be redeemed")
	}
	transaction.networkId = sessionNetworkId
	return appleBoundCredit(store, transaction)
}

// appleBindSignedInPurchase binds a purchase to sessionNetworkId, the network
// whose signed-in app reported it, and credits it (owner 2026-12-08: "Server
// accepts a purchase without the account token when the signed-in app
// reports it with a valid Apple receipt"): one that is not an offer-code
// redemption, and an offer-code redemption Apple charged outside the welcome
// offer's rules (owner 2026-12-08, "Yes, credit every paid one").
// bindingIdentifier names which (model.AppleBindingSignedInReport,
// model.AppleBindingChargedOfferCode). The caller has refused a family
// member's copy and a refunded or revoked transaction.
//
// A transaction the ledger already credited to another network stays that
// network's (wrong_network); one credited to the session network, or a paid
// window the handler before the ledger credited, binds and answers
// already_credited.
func appleBindSignedInPurchase(
	store appleOfferCodeBindingTx,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	bindingIdentifier string,
) appleOfferCodeBindingResult {
	if creditedNetworkId, credited := store.CreditedNetworkId(transaction.transactionId); credited && creditedNetworkId != sessionNetworkId {
		return appleOfferCodeBindingResult{
			status: VerifyPurchaseStatusWrongNetwork,
			reason: "transaction is credited to another network",
		}
	}
	if !store.Bind(transaction, sessionNetworkId, bindingIdentifier) {
		return appleOfferCodeRefused("subscription is already bound")
	}
	transaction.networkId = sessionNetworkId
	return appleBoundCredit(store, transaction)
}

// appleBoundCredit credits the transaction of a bound subscription, and answers what
// the ledger gate decided. One the gate knows as refunded is refused, and binds
// nothing.
func appleBoundCredit(store appleOfferCodeBindingTx, transaction *validatedAppleTransaction) appleOfferCodeBindingResult {
	if store.Credit(transaction) {
		return appleOfferCodeBindingResult{status: VerifyPurchaseStatusCredited, commit: true}
	}
	if transaction.revoked {
		return appleOfferCodeRefused("Apple refunded or revoked the purchase")
	}
	return appleOfferCodeBindingResult{status: VerifyPurchaseStatusAlreadyCredited, commit: true}
}

// ----- db implementation -----

type appleOfferCodeBindingDbTx struct {
	tx  server.PgTx
	ctx context.Context
}

func (self *appleOfferCodeBindingDbTx) BoundNetworkId(originalTransactionId string) (server.Id, bool) {
	return model.GetAppleOfferCodeBindingNetworkIdInTx(self.tx, self.ctx, originalTransactionId)
}

func (self *appleOfferCodeBindingDbTx) NetworkExists(networkId server.Id) bool {
	return appleNetworkExistsInTx(self.tx, self.ctx, networkId)
}

func (self *appleOfferCodeBindingDbTx) OfferForUpdate(networkId server.Id) *model.OnboardingOffer {
	return model.GetOnboardingOfferForUpdateInTx(self.tx, self.ctx, networkId)
}

func (self *appleOfferCodeBindingDbTx) Bind(transaction *validatedAppleTransaction, networkId server.Id, offerIdentifier string) bool {
	return model.BindAppleOfferCodeTransactionInTx(
		self.tx,
		self.ctx,
		transaction.originalTransactionId,
		transaction.transactionId,
		networkId,
		offerIdentifier,
	)
}

func (self *appleOfferCodeBindingDbTx) RedeemOffer(networkId server.Id, at time.Time) bool {
	return model.RedeemOnboardingOfferInTx(self.tx, self.ctx, networkId, model.OnboardingStoreApple, at)
}

func (self *appleOfferCodeBindingDbTx) Credit(transaction *validatedAppleTransaction) bool {
	// the ledger row's notification_uuid is only a provenance pointer; a
	// client report has no notification
	return appleCreditSubscriptionTransactionInTx(self.tx, self.ctx, server.NewId(), transaction)
}

func (self *appleOfferCodeBindingDbTx) CreditedNetworkId(transactionId string) (server.Id, bool) {
	return model.GetAppleTransactionNetworkIdInTx(self.tx, self.ctx, transactionId)
}

func (self *appleOfferCodeBindingDbTx) MovedTo(originalTransactionId string) *model.StorePurchaseMove {
	return model.GetAppleSubscriptionMoveInTx(self.tx, self.ctx, originalTransactionId)
}

type appleOfferCodeBindingRollback struct{}

// appleOfferCodeBindingRunFunc runs the rules in one transaction, rolled back
// unless the result says commit. Tests replace it with a fake store.
var appleOfferCodeBindingRunFunc = func(
	ctx context.Context,
	callback func(store appleOfferCodeBindingTx) appleOfferCodeBindingResult,
) (result appleOfferCodeBindingResult) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(appleOfferCodeBindingRollback); ok {
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		result = callback(&appleOfferCodeBindingDbTx{tx: tx, ctx: ctx})
		if !result.commit {
			// a panic is the tx helper's rollback path
			panic(appleOfferCodeBindingRollback{})
		}
	})
	return
}

var appleOfferReferenceNameFunc = func() string {
	return model.Onboarding().Offer.Apple.ReferenceName()
}

// appleOfferCodeProRefreshFunc runs once a binding's credit has committed.
// The binding's tx is RepeatableRead, where a concurrent report of the same
// purchase is run again and answers already_credited; the period's Pro cycle
// is not granted at that isolation (model.GrantProCycleInTx). So it is granted
// here, in a tx of its own: a subscriber has the plan's data when the report is
// answered, not at the next hourly sweep, which still grants a cycle this could
// not. Tests replace it.
var appleOfferCodeProRefreshFunc = func(ctx context.Context, networkId server.Id) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
				// deleted since the credit
				return
			}
			model.GrantProCycleInTx(tx, ctx, networkId)
		}, server.TxReadCommitted)
	}, func(err error) {
		glog.Errorf("[sub]bound App Store credit of network %s: could not grant the Pro cycle, leaving it to the sweep: %v\n", networkId, err)
	})
	model.UpdateProNetwork(ctx, networkId)
}

// verifyAppleUnboundTransaction is the verify endpoint's path for a
// transaction without an appAccountToken.
func verifyAppleUnboundTransaction(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
) (*VerifyStorePurchaseResult, error) {
	referenceName := appleOfferReferenceNameFunc()
	result := appleOfferCodeBindingRunFunc(ctx, func(store appleOfferCodeBindingTx) appleOfferCodeBindingResult {
		return appleBindUnboundTransaction(store, transaction, sessionNetworkId, referenceName)
	})
	if result.err != nil {
		return nil, result.err
	}
	if result.boundNetworkId != nil {
		return verifyAppleBoundTransactionForAnotherNetwork(ctx, transaction, sessionNetworkId, *result.boundNetworkId)
	}
	if !result.commit || (result.status != VerifyPurchaseStatusCredited && result.status != VerifyPurchaseStatusAlreadyCredited) {
		glog.Infof(
			"[sub]verify apple transaction %s without an account token (original %s, offer type %d %q) for network %s refused: %s\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			transaction.offerType,
			transaction.offerIdentifier,
			sessionNetworkId,
			result.reason,
		)
		if result.status == VerifyPurchaseStatusWrongNetwork {
			return verifyStatusResult(VerifyPurchaseStatusWrongNetwork), nil
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if result.status == VerifyPurchaseStatusCredited {
		glog.Infof(
			"[sub]verify apple transaction %s without an account token (original %s, offer type %d %q) credited to network %s\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			transaction.offerType,
			transaction.offerIdentifier,
			sessionNetworkId,
		)
		appleOfferCodeProRefreshFunc(ctx, sessionNetworkId)
	}
	expiryTime := transaction.expiresTime
	return &VerifyStorePurchaseResult{Status: result.status, ExpiryTime: &expiryTime}, nil
}

// verifyAppleBoundTransactionForAnotherNetwork answers a report from
// sessionNetworkId of a subscription bound to boundNetworkId: the move rules
// of the purchase of an account that is gone, with the binding naming the
// network the way a token does (verifyAppleTransactionForAnotherNetwork), and
// wrong_network, recorded once for support, when they refuse. The two networks
// are the same after the subscription moved away from it.
func verifyAppleBoundTransactionForAnotherNetwork(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	boundNetworkId server.Id,
) (*VerifyStorePurchaseResult, error) {
	transaction.networkId = boundNetworkId
	result, err := verifyAppleTransactionForAnotherNetwork(ctx, transaction, sessionNetworkId)
	if err != nil {
		return nil, err
	}
	if result.Status == VerifyPurchaseStatusWrongNetwork && boundNetworkId != sessionNetworkId {
		appleRecordBoundToAnotherNetwork(ctx, transaction, sessionNetworkId, boundNetworkId)
	}
	return result, nil
}

// appleRecordBoundToAnotherNetwork records, once per transaction, a verified
// App Store transaction that sessionNetworkId reported while its
// subscription is bound to boundNetworkId (bound_to_another_network): the
// customer is signed in to another account than the one the subscription
// belongs to. Nothing is credited and nothing picks an owner; the record is
// for support, beside the customer's question. A transaction the ledger
// credits (to the bound network) drops out of the monitor's count. Never
// fails the caller.
func appleRecordBoundToAnotherNetwork(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	boundNetworkId server.Id,
) {
	details := map[string]any{
		"reason":               "bound_to_another_network",
		"leg":                  "verify",
		"bound_network":        boundNetworkId.String(),
		"original_transaction": transaction.originalTransactionId,
		"product":              transaction.productId,
		"purchase_date":        transaction.purchaseTime.UTC().Format(time.RFC3339),
		"expires_date":         transaction.expiresTime.UTC().Format(time.RFC3339),
	}
	added, err := appleRecordUnownedTransactionFunc(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketApple,
		NetworkId: &sessionNetworkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  transaction.transactionId,
		Details:   details,
	})
	if err != nil {
		glog.Errorf("[apple]transaction %s: could not record the report of another network's subscription: %s\n", transaction.transactionId, err)
		return
	}
	if added {
		glog.Infof(
			"[apple]transaction %s (original %s) of the subscription bound to network %s was reported by network %s; recorded for support as credit_unfulfillable\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			boundNetworkId,
			sessionNetworkId,
		)
	}
}

// appleOfferCodeBindingLookupFunc resolves a bound original transaction id.
// Tests replace it.
var appleOfferCodeBindingLookupFunc = func(connOwner server.PgConn, ctx context.Context, originalTransactionId string) (server.Id, bool) {
	return model.GetAppleOfferCodeBindingNetworkIdInConn(connOwner, ctx, originalTransactionId)
}

// validateAppleTransactionBound is validateAppleTransaction for the paths that
// cannot bind (the notification webhook, the reconciler): a transaction
// without an appAccountToken resolves to the network its subscription was
// bound to, and is invalid when it was never bound. A transaction whose
// appAccountToken or binding names a network its subscription moved from
// resolves to the network it moved to (apple_subscription_move_controller.go).
func validateAppleTransactionBound(
	ctx context.Context,
	notification AppleNotificationDecodedPayload,
	allowedProductIds []string,
	requireEntitlementFields bool,
) (*validatedAppleTransaction, error) {
	return validateAppleTransactionBoundInConn(nil, ctx, notification, allowedProductIds, requireEntitlementFields)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func validateAppleTransactionBoundInConn(connOwner server.PgConn,
	ctx context.Context,
	notification AppleNotificationDecodedPayload,
	allowedProductIds []string,
	requireEntitlementFields bool,
) (*validatedAppleTransaction, error) {
	transaction, err := validateAppleTransactionAccount(notification, allowedProductIds, requireEntitlementFields, true)
	if err != nil {
		return nil, err
	}
	if transaction.unboundAccountToken {
		networkId, ok := appleOfferCodeBindingLookupFunc(connOwner, ctx, transaction.originalTransactionId)
		if !ok {
			return nil, errAppleAccountTokenInvalid
		}
		transaction.networkId = networkId
	}
	resolveAppleSubscriptionMove(connOwner, ctx, transaction)
	return transaction, nil
}
