package controller

// ComputeAppleStore (DESIGN-COMPUTE §9.5, §9.11, §9.12, §14.3, §48.5, §48.6, D-BAL-8, D-TIER-2, D-TIER-12, D-TIER-18;
// BAL-M12-09): the App Store's compute.* products, the three compute tiers in URnetwork Pro's subscription group, whose
// purchases reach the server two ways, each already verified against Apple's pinned roots before any claim here is
// read:
//
//	the app's report     POST api/subscription/verify-apple-transaction (VerifyAppleTransactionClaims routes a
//	                     compute.* product here): the transaction credited once by its transaction id, and only then
//	                     answered credited or already_credited, the terminal answers on which the app calls finish();
//	                     an error answers no status, so the app reports it again at its next launch and nothing is
//	                     credited twice
//	the notifications    ProcessAppleNotification routes a compute.* product here: SUBSCRIBED and DID_RENEW (a
//	                     month's grant under its own transaction id), DID_CHANGE_RENEWAL_PREF with UPGRADE (an upgrade
//	                     taking effect at once, from Pro or a lower tier), each credited once, whichever of it and the
//	                     app's report comes first; REFUND and REVOKE reversing the transaction's lot and ending its
//	                     period's Pro, and on file from then on, so a notice Apple sends again and a report of claims
//	                     signed before the refund credit nothing after it; REFUND_REVERSED crediting a transaction
//	                     whose refund came before anything credited it, and giving no other back; every other type
//	                     acknowledged, since a downgrade takes effect at the next renewal, whose DID_RENEW grants it;
//	                     no compute product is a consumable (§48.7)
//	Pro                  each credited period, and each report of one, grants Pro for the period through Pro's cycle
//	                     chain (computeStoreGrantPro, market compute_tier), once by its transaction id, so the tier
//	                     includes Pro as D-TIER-2 has it
//	the plan             each grant of a subscription, and DID_CHANGE_RENEWAL_PREF's downgrade, DID_CHANGE_RENEWAL_STATUS,
//	                     DID_FAIL_TO_RENEW, GRACE_PERIOD_EXPIRED and EXPIRED, reported to auto-renew by its original
//	                     transaction id (sidecar/controller's ComputeMonthlyStoreReport): the plan that renews next and
//	                     whether it renews, as the renewal info says, so GET api/compute/auto-renew shows it and a
//	                     closure finds it (compute_store_close.go); the app's report credits its month and records
//	                     the period it paid for as the network's tier, and leaves auto-renew to the notification,
//	                     which carries the renewal info
//
// The network is the one the transaction's appAccountToken names, which the app sets to the network id at purchase. A
// purchase that names none, such as an offer code redeemed in the store, binds as Pro's offer codes bind
// (apple_offer_code_binding, keyed on the original transaction id, so its renewals and plan changes follow the
// chain): to the network whose app reports it first, and a notification of one no report has bound waits for the
// report, answering an error so Apple sends it again. A report from another network than the token names is
// wrong_network and credits nothing, held once the network it names was credited, so the app finishes no transaction
// the server does not hold yet. A network that is gone credits nothing: only Apple refunds, so the payment is recorded for support.
//
// The payer is the keyed hash of the transaction's appTransactionId, one Apple Account in the app (§9.11); the store
// took the money before the payer was known, so the purchase is credited whatever the limits say, and flagged past
// one. A transaction is credited by its transaction id alone, never its original transaction id, which renewals
// share. A period credits its tier's month's grant (computeStoreTierGrant). An upgrade grants the new tier's grant less
// the old tier's for the part of its period Apple's prorated refund gives back (computeStorePlanChange), the old
// transaction read from the App Store's history of the subscription; an upgrade from Pro, whose products are none of
// compute's, finds no tier it replaces and grants the whole; four changes in one sitting grant about the largest tier's
// grant. A family-shared transaction
// is not its holder's purchase and credits nothing; a sandbox one (TestFlight, App Review) credits only where the
// settings say so, since no money moved.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The App Store compute paths' settings.
type ComputeAppleStoreSettings struct {
	// Credit a sandbox purchase (TestFlight, App Review, a sandbox tester): false, since no money moves and a credit
	// would be compute for free; a staging env whose test app adds credit in the sandbox sets it (§19's M12a exit).
	SandboxCredit bool
	// The most pages of a subscription's history a plan change reads to find the transaction it replaces: 4, past a
	// month's renewals and a sitting's changes. A reading: §9.5 names no figure.
	HistoryPageMaxCount int
}

// The defaults, the only place one is set.
func DefaultComputeAppleStoreSettings() *ComputeAppleStoreSettings {
	return &ComputeAppleStoreSettings{
		SandboxCredit:       false,
		HistoryPageMaxCount: 4,
	}
}

// The App Store's record of one subscription's transactions, read by a plan change (§9.5).
type ComputeAppleTransactions interface {
	// The transactions of the subscription transactionId belongs to, newest first, each as the claims of an
	// authenticated pull from Apple, in the environment the transaction names.
	History(ctx context.Context, environment string, transactionId string, pageMaxCount int) ([]map[string]any, error)
}

// The App Store's compute paths (see the file header). Safe for concurrent use.
type ComputeAppleStore struct {
	settings     *ComputeAppleStoreSettings
	deps         ComputeStoreDeps
	transactions ComputeAppleTransactions
}

// The paths over settings, deps and transactions, nil taking the defaults, the process's own and the App Store Server
// API's history.
func NewComputeAppleStore(settings *ComputeAppleStoreSettings, deps *ComputeStoreDeps, transactions ComputeAppleTransactions) *ComputeAppleStore {
	if settings == nil {
		settings = DefaultComputeAppleStoreSettings()
	}
	if transactions == nil {
		transactions = computeAppleServerTransactions{}
	}
	return &ComputeAppleStore{settings: settings, deps: computeStoreDepsOf(deps), transactions: transactions}
}

// The process's paths, which the verify route and the notification webhook share. Replaceable only by the hermetic
// tests; production never mutates it.
var computeAppleStoreProcess = sync.OnceValue(func() *ComputeAppleStore {
	return NewComputeAppleStore(nil, nil, nil)
})

// The App Store's words the paths read: identifiers of its API.
const (
	computeAppleTypeConsumable   = "Consumable"
	computeAppleTypeSubscription = "Auto-Renewable Subscription"
	computeAppleOwnershipShared  = "FAMILY_SHARED"
	computeAppleReasonRenewal    = "RENEWAL"
	computeAppleSubtypeUpgrade   = "UPGRADE"
	// What a binding made by a compute purchase records as its offer: an identifier.
	computeAppleBindingOffer = "compute"
)

// One compute transaction as its verified claims name it.
type computeAppleTransaction struct {
	transactionId         string
	originalTransactionId string
	product               *sidecar.ComputeStoreProduct
	// The network the appAccountToken names; nil where it names none.
	networkId *server.Id
	// One Apple Account in the app: the payer (§9.11); empty where the claims carry none.
	appTransactionId string
	purchaseTime     time.Time
	// A subscription's period end; zero for a consumable.
	expiresTime       time.Time
	revoked           bool
	sandbox           bool
	shared            bool
	transactionReason string
	environment       string
	// The storefront the claims name, whose country the payment came from.
	storefront string
}

// A transaction whose account token is no network's id: paid, and nobody's to credit.
var errAppleStoreNoNetwork = errors.New("apple store: an account token that names no network")

// Records, for support, a payment of the transaction that no network can be credited for: destination_unresolved where
// nothing names one, destination_deleted where it is gone. Nothing for one that took no money of its own.
func (self *computeAppleTransaction) recordUnowned(ctx context.Context, reason string, networkId *server.Id) {
	if self.shared || self.revoked || self.sandbox {
		return
	}
	computeStoreRecordUnowned(ctx, model.SubscriptionMarketApple, self.transactionId, reason, networkId)
}

// How long a payment that names no network, an offer code's redeemed in the store or a purchase begun there, waits for
// an app to report it, and so to bind it to the network signed in there, before support hears of it: a day. Apple sends
// the notification again for longer than that, and a later report is still credited.
const appleStoreUnreportedAge = 24 * time.Hour

// Notes a crediting notification of a transaction that nothing names a network for yet.
func (self *computeAppleTransaction) unreported(ctx context.Context, now time.Time) {
	if appleStoreUnreportedAge <= now.Sub(self.purchaseTime) {
		self.recordUnowned(ctx, "destination_unresolved", nil)
	}
}

// What the report of another network than networkId, the transaction's own, is answered: wrong_network, with whether
// the server holds the purchase for its own, which lets the app finish it with the store. One whose own network is gone
// is held by nobody ever: it is recorded for support as that network's own report was, and answered as such, so the app
// finishes it and its person reads to ask support.
func (self *computeAppleTransaction) anothersReport(ctx context.Context, networkId server.Id, held bool, networkExists func(ctx context.Context, networkId server.Id) (bool, error)) (*VerifyStorePurchaseResult, error) {
	if !held {
		exists, err := networkExists(ctx, networkId)
		if err != nil {
			return nil, err
		}
		if !exists {
			self.recordUnowned(ctx, "destination_deleted", &networkId)
			return NewVerifyStorePurchaseInvalid(), nil
		}
	}
	return verifyWrongNetworkResult(held), nil
}

// The compute transaction claims name, refused where they are not one of the compute products whole. With
// errAppleStoreNoNetwork the transaction is answered too, whole but for its network.
func (self *ComputeAppleStore) transactionOf(claims map[string]any) (*computeAppleTransaction, error) {
	transaction := &computeAppleTransaction{}
	transaction.transactionId, _ = appleControllerStringClaim(claims, "transactionId")
	if transaction.transactionId == "" || 128 < len(transaction.transactionId) {
		return nil, errors.New("compute apple: no transaction id")
	}
	transaction.originalTransactionId, _ = appleControllerStringClaim(claims, "originalTransactionId")
	if transaction.originalTransactionId == "" {
		transaction.originalTransactionId = transaction.transactionId
	}
	if 128 < len(transaction.originalTransactionId) {
		return nil, errors.New("compute apple: an original transaction id past its bound")
	}
	productId, _ := appleControllerStringClaim(claims, "productId")
	product, ok := sidecar.ComputeStoreProductOf(self.deps.products, productId)
	if !ok {
		return nil, fmt.Errorf("compute apple: %q is no compute product sold", productId)
	}
	transaction.product = product
	if kind, ok := appleControllerStringClaim(claims, "type"); ok {
		if (kind == computeAppleTypeConsumable) == product.Monthly || (kind == computeAppleTypeSubscription) != product.Monthly {
			return nil, fmt.Errorf("compute apple: a %s product of type %q", productId, kind)
		}
	}
	namesNoNetwork := false
	if token, _ := appleControllerStringClaim(claims, "appAccountToken"); token != "" {
		networkId, err := server.ParseId(token)
		if namesNoNetwork = err != nil || networkId == (server.Id{}); !namesNoNetwork {
			transaction.networkId = &networkId
		}
	}
	transaction.appTransactionId, _ = appleControllerStringClaim(claims, "appTransactionId")
	purchaseMillis, ok := appleControllerInt64Claim(claims, "purchaseDate")
	if !ok || purchaseMillis <= 0 {
		return nil, errors.New("compute apple: no purchase date")
	}
	transaction.purchaseTime = time.UnixMilli(purchaseMillis).UTC()
	if product.Monthly {
		expiresMillis, ok := appleControllerInt64Claim(claims, "expiresDate")
		if !ok || expiresMillis <= purchaseMillis {
			return nil, errors.New("compute apple: a subscription with no period")
		}
		transaction.expiresTime = time.UnixMilli(expiresMillis).UTC()
	}
	if revocationMillis, ok := appleControllerInt64Claim(claims, "revocationDate"); ok && 0 < revocationMillis {
		transaction.revoked = true
	}
	transaction.environment, _ = appleControllerStringClaim(claims, "environment")
	transaction.sandbox = transaction.environment == appleEnvironmentSandbox
	ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType")
	transaction.shared = ownership == computeAppleOwnershipShared
	transaction.transactionReason, _ = appleControllerStringClaim(claims, "transactionReason")
	transaction.storefront, _ = appleControllerStringClaim(claims, "storefront")
	if namesNoNetwork {
		return transaction, errAppleStoreNoNetwork
	}
	return transaction, nil
}

// What transaction credits: its tier's month's grant, or an upgrade's difference (see the file header).
func (self *ComputeAppleStore) grant(ctx context.Context, transaction *computeAppleTransaction) (int64, error) {
	env := self.deps.Env()
	full, err := computeStoreTierGrant(env, ctx, &self.deps, transaction.product)
	if err != nil {
		return 0, err
	}
	if transaction.transactionReason == computeAppleReasonRenewal || transaction.originalTransactionId == transaction.transactionId {
		// a renewal, or the subscription's first purchase: no tier it replaces
		return full, nil
	}
	history, err := self.transactions.History(ctx, transaction.environment, transaction.transactionId, self.settings.HistoryPageMaxCount)
	if err != nil {
		return 0, fmt.Errorf("compute apple: the subscription's history: %w", err)
	}
	var previous *computeAppleTransaction
	for _, claims := range history {
		other, err := self.transactionOf(claims)
		if err != nil || other.transactionId == transaction.transactionId || !other.product.Monthly || !other.purchaseTime.Before(transaction.purchaseTime) {
			continue
		}
		if previous == nil || previous.purchaseTime.Before(other.purchaseTime) {
			previous = other
		}
	}
	if previous == nil {
		return full, nil
	}
	previousGrant, err := computeStoreTierGrant(env, ctx, &self.deps, previous.product)
	if err != nil {
		return 0, err
	}
	return computeStorePlanChange(full, previousGrant, previous.purchaseTime, previous.expiresTime, transaction.purchaseTime), nil
}

// The payer's keyed hash of transaction's appTransactionId; nil where it names none or the host holds no key, the
// purchase then counting to its network alone.
func (self *ComputeAppleStore) payer(transaction *computeAppleTransaction) ([]byte, error) {
	if transaction.appTransactionId == "" {
		return nil, nil
	}
	hash, err := sidecarcontroller.ComputePayerHash(self.deps.Secrets(), sidecarcontroller.ComputePayerAppStoreAccount, transaction.appTransactionId)
	if errors.Is(err, sidecarcontroller.ErrComputeLedgerSecretsUnset) {
		return nil, nil
	}
	return hash, err
}

// What the database holds of a transaction: whether its refund is on file (reverse), and the lot credited for it, whose
// network is nil for none.
func computeAppleOnFile(ctx context.Context, transactionId string) (refunded bool, credited *server.Id, reversed bool, returnErr error) {
	server.HandleError(func() {
		refunded = model.TeamStorePaymentRefundedInConn(nil, ctx, model.SubscriptionMarketApple, transactionId)
		credited, reversed = computeStoreLotInConn(nil, ctx, sidecarmodel.ComputeMarketAppStore, transactionId)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Credits transaction to networkId. A refund on file with no lot standing refuses it: its claims were signed before the
// money went back, as a notice's that Apple sends again are, and a report's that a device kept. current says that they
// are not, since the App Store answered them for the transaction now, or took the refund back.
func (self *ComputeAppleStore) credit(ctx context.Context, transaction *computeAppleTransaction, networkId server.Id, current bool) (*ComputeStoreCreditAnswer, error) {
	refunded, credited, reversed, err := computeAppleOnFile(ctx, transaction.transactionId)
	if err != nil {
		return nil, err
	}
	if refunded && !current && (credited == nil || reversed) {
		return &ComputeStoreCreditAnswer{Refunded: true}, nil
	}
	amount, err := self.grant(ctx, transaction)
	if err != nil {
		return nil, err
	}
	payerHash, err := self.payer(transaction)
	if err != nil {
		return nil, err
	}
	answer, err := ComputeStoreCredit(self.deps.Env(), ctx, &self.deps, &ComputeStorePurchase{
		Market:        sidecarmodel.ComputeMarketAppStore,
		NetworkId:     networkId,
		MarketRef:     transaction.transactionId,
		Product:       transaction.product,
		AmountNanoUsd: amount,
		PayerHash:     payerHash,
		Period: &sidecarcontroller.ComputeTierChange{
			NetworkId: networkId, Market: sidecarmodel.ComputeMarketAppStore, MarketRef: transaction.originalTransactionId,
			Tier: transaction.product.Tier, PeriodStart: transaction.purchaseTime, PeriodEnd: transaction.expiresTime,
			State: sidecarmodel.ComputeTierStateActive,
		},
	})
	if err != nil || answer.Gone {
		return answer, err
	}
	if answer.Credited && !refunded {
		// a refund that came since the look above found no lot to reverse
		if refunded, _, _, err = computeAppleOnFile(ctx, transaction.transactionId); err != nil {
			return nil, err
		}
		if refunded {
			return &ComputeStoreCreditAnswer{Refunded: true}, self.reverse(ctx, transaction)
		}
	}
	if !transaction.sandbox && !transaction.shared {
		setBilledRegion(ctx, networkId, transaction.purchaseTime, model.CountryCodeFromStorefront(transaction.storefront))
	}
	// the period's Pro, after its grant, once by its transaction id: a replay that finds the grant credited still
	// grants a Pro an earlier attempt failed to write
	err = computeStoreGrantPro(ctx, &self.deps, &ComputeTierProPeriod{
		NetworkId: networkId, Tier: transaction.product.Tier, StartTime: transaction.purchaseTime,
		PaidEndTime: transaction.expiresTime, TransactionId: transaction.transactionId,
		PurchaseToken: transaction.originalTransactionId,
	})
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// Reverses a refunded or revoked transaction's lot and ends its period's Pro, and its tier where compute_tier holds
// that period (sidecar/controller's ComputeTierChanged): a refund of an earlier period leaves the tier as it stands. The
// refund is on file first, once, whether or not anything was credited: it can overtake the notice and the report of its
// purchase, and credit refuses them then. A Team's refund is the same event (model.AddTeamStoreRefundInConn).
func (self *ComputeAppleStore) reverse(ctx context.Context, transaction *computeAppleTransaction) error {
	if _, err := model.AddPaymentReconciliationEventOnce(ctx, &model.PaymentReconciliationEvent{
		RunId: server.NewId(), Store: model.SubscriptionMarketApple, NetworkId: transaction.networkId,
		Action: model.PaymentReconcileActionRefunded, Evidence: transaction.transactionId, Details: map[string]any{"leg": "compute"},
	}); err != nil {
		return fmt.Errorf("compute apple: a refund could not be put on file: %w", err)
	}
	if _, err := ComputeStoreReverse(self.deps.Env(), ctx, &self.deps, sidecarmodel.ComputeMarketAppStore, transaction.transactionId); err != nil {
		return err
	}
	if err := computeStoreEndPro(ctx, transaction.transactionId); err != nil {
		return err
	}
	if !transaction.product.Monthly || !self.deps.Active() {
		return nil
	}
	networkId := transaction.networkId
	if networkId == nil {
		bound, err := computeAppleBoundNetworkId(ctx, transaction.originalTransactionId)
		if err != nil || bound == nil {
			return err
		}
		networkId = bound
	}
	return sidecarcontroller.ComputeTierChanged(self.deps.Env(), ctx, self.deps.Ledger, &sidecarcontroller.ComputeTierChange{
		NetworkId: *networkId, Market: sidecarmodel.ComputeMarketAppStore, MarketRef: transaction.originalTransactionId,
		Tier: transaction.product.Tier, PeriodStart: transaction.purchaseTime, PeriodEnd: transaction.expiresTime,
		State: sidecarmodel.ComputeTierStateEnded,
	})
}

// The network transaction's original transaction id is bound to, read alone.
func computeAppleBoundNetworkId(ctx context.Context, originalTransactionId string) (*server.Id, error) {
	var bound *server.Id
	var returnErr error
	server.HandleError(func() {
		if networkId, ok := model.GetAppleOfferCodeBindingNetworkId(ctx, originalTransactionId); ok {
			bound = &networkId
		}
	}, func(err error) {
		returnErr = err
	})
	return bound, returnErr
}

// Binds transaction's subscription or consumable to networkId where nothing bound it, and answers the network it is
// bound to: the first report's.
func computeAppleBind(ctx context.Context, transaction *computeAppleTransaction, networkId server.Id) (*server.Id, error) {
	return appleBindTransaction(ctx, transaction.originalTransactionId, transaction.transactionId, networkId, computeAppleBindingOffer)
}

// computeAppleBind of a transaction by its ids, under the offer's name.
func appleBindTransaction(ctx context.Context, originalTransactionId string, transactionId string, networkId server.Id, offer string) (*server.Id, error) {
	var bound *server.Id
	var returnErr error
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.BindAppleOfferCodeTransactionInTx(tx, ctx, originalTransactionId, transactionId, networkId, offer)
			if boundNetworkId, ok := model.GetAppleOfferCodeBindingNetworkIdInTx(tx, ctx, originalTransactionId); ok {
				bound = &boundNetworkId
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return bound, returnErr
}

// The app's report of a compute transaction (see the file header), from sessionNetworkId.
func (self *ComputeAppleStore) VerifyTransaction(ctx context.Context, claims map[string]any, sessionNetworkId server.Id) (*VerifyStorePurchaseResult, error) {
	return self.verifyTransaction(ctx, claims, sessionNetworkId, false)
}

// VerifyTransaction, of claims that are the transaction's current ones where current says so (credit).
func (self *ComputeAppleStore) verifyTransaction(ctx context.Context, claims map[string]any, sessionNetworkId server.Id, current bool) (*VerifyStorePurchaseResult, error) {
	transaction, err := self.transactionOf(claims)
	if err != nil {
		glog.Infof("[compute]verify apple transaction: %s\n", err)
		if errors.Is(err, errAppleStoreNoNetwork) {
			transaction.recordUnowned(ctx, "destination_unresolved", nil)
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if transaction.shared || (transaction.sandbox && !self.settings.SandboxCredit) {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if transaction.revoked {
		// refunded or revoked: its lot, where one stands, is reversed with its Pro, and the report never credits
		if err := self.reverse(ctx, transaction); err != nil {
			return nil, err
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	networkId := transaction.networkId
	if networkId == nil {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return nil, err
		}
		if networkId == nil {
			if networkId, err = computeAppleBind(ctx, transaction, sessionNetworkId); err != nil {
				return nil, err
			}
		}
	}
	if networkId == nil {
		// the bind answers who holds the purchase, the reporter or an earlier one, so there is always one
		return nil, errAppleAccountTokenInvalid
	}
	if *networkId != sessionNetworkId {
		held, err := ComputeStoreHeld(self.deps.Env(), ctx, &self.deps, sidecarmodel.ComputeMarketAppStore, transaction.transactionId, *networkId)
		if err != nil {
			return nil, err
		}
		return transaction.anothersReport(ctx, *networkId, held, self.deps.NetworkExists)
	}
	answer, err := self.credit(ctx, transaction, *networkId, current)
	if err != nil {
		return nil, err
	}
	switch {
	case answer.Refunded:
		return NewVerifyStorePurchaseInvalid(), nil
	case answer.Gone:
		computeStoreRecordUnowned(ctx, model.SubscriptionMarketApple, transaction.transactionId, "destination_deleted", networkId)
		return NewVerifyStorePurchaseInvalid(), nil
	case answer.Credited:
		return verifyStatusResult(VerifyPurchaseStatusCredited), nil
	}
	return verifyStatusResult(VerifyPurchaseStatusAlreadyCredited), nil
}

// Settles a transaction from the claims the App Store answers for it now, where the reconciler found that its notice
// was lost (payment_reconcile_apple_products.go), as the app's report of it would: credited to the network it names or
// is bound to, or reversed where it was refunded. changed is that this call did it; a refund of one never credited is put
// on file and changes nothing. A purchase that names no network and that no report has bound yet waits for one, on file
// for support.
func (self *ComputeAppleStore) Reconcile(ctx context.Context, claims map[string]any) (networkId *server.Id, changed bool, returnErr error) {
	transaction, err := self.transactionOf(claims)
	if err != nil {
		return nil, false, err
	}
	if networkId = transaction.networkId; networkId == nil {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return nil, false, err
		}
	}
	if transaction.revoked {
		_, credited, _, err := computeAppleOnFile(ctx, transaction.transactionId)
		if err != nil {
			return networkId, false, err
		}
		return networkId, credited != nil, self.reverse(ctx, transaction)
	}
	if networkId == nil {
		computeStoreRecordUnowned(ctx, model.SubscriptionMarketApple, transaction.transactionId, "destination_unresolved", nil)
		return nil, false, nil
	}
	result, err := self.verifyTransaction(ctx, claims, *networkId, true)
	if err != nil {
		return networkId, false, err
	}
	return networkId, result.Status == VerifyPurchaseStatusCredited, nil
}

// The app's report from clientSession (VerifyTransaction), and with it the device the plan is then changed on.
func (self *ComputeAppleStore) VerifyReport(clientSession *session.ClientSession, claims map[string]any) (*VerifyStorePurchaseResult, error) {
	result, err := self.VerifyTransaction(clientSession.Ctx, claims, clientSession.ByJwt.NetworkId)
	if err != nil {
		return nil, err
	}
	if transaction, err := self.transactionOf(claims); err == nil {
		computeStoreReported(clientSession, &self.deps, result, sidecarmodel.ComputeMarketAppStore, transaction.originalTransactionId)
	}
	return result, nil
}

// A notification of a compute product (see the file header). processed is true only where this call credited.
func (self *ComputeAppleStore) Notification(ctx context.Context, notification AppleNotificationDecodedPayload) (bool, error) {
	credits := false
	// a change of the plan or of its renewal alone, reported to auto-renew and crediting nothing
	plan := false
	// Apple took a refund back
	returned := false
	switch notification.NotificationType {
	case "SUBSCRIBED", "DID_RENEW":
		credits = true
	case "DID_CHANGE_RENEWAL_PREF":
		// an upgrade takes effect at once; a downgrade at the next renewal, whose DID_RENEW grants it, and is reported
		// now as the plan that renews next
		if notification.Subtype == computeAppleSubtypeUpgrade {
			credits = true
		} else {
			plan = true
		}
	case "DID_CHANGE_RENEWAL_STATUS", "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED", "EXPIRED":
		plan = true
	case "REFUND_REVERSED":
		credits, returned = true, true
	case "REFUND", "REVOKE":
	default:
		return false, nil
	}
	if notification.TransactionInfo == nil {
		return false, errors.New("compute apple: a notification with no verified transaction")
	}
	transaction, err := self.transactionOf(notification.TransactionInfo)
	if err != nil {
		if credits && errors.Is(err, errAppleStoreNoNetwork) {
			transaction.recordUnowned(ctx, "destination_unresolved", nil)
		}
		return false, err
	}
	if !credits && !plan {
		return false, self.reverse(ctx, transaction)
	}
	if transaction.shared || transaction.revoked || (transaction.sandbox && !self.settings.SandboxCredit) {
		return false, nil
	}
	if plan && !transaction.product.Monthly {
		return false, nil
	}
	networkId := transaction.networkId
	if networkId == nil {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return false, err
		}
		if networkId == nil {
			if plan {
				// a plan no report has bound yet: its first grant reports it
				return false, nil
			}
			// nothing names its network until the app's report binds it: Apple sends it again
			transaction.unreported(ctx, server.NowUtc())
			return false, errAppleAccountTokenInvalid
		}
	}
	if plan {
		return false, self.reportPlan(ctx, transaction, *networkId, notification)
	}
	if returned {
		_, credited, _, err := computeAppleOnFile(ctx, transaction.transactionId)
		if err != nil || credited != nil {
			// a lot the refund reversed stays reversed (§9.12)
			return false, err
		}
		if !server.NowUtc().Before(transaction.expiresTime) {
			// paid for and never had, and a month that is over gives nothing
			computeStoreRecordUnowned(ctx, model.SubscriptionMarketApple, transaction.transactionId, appleHistoryPeriodEndedReason, networkId)
			return false, nil
		}
	}
	answer, err := self.credit(ctx, transaction, *networkId, returned)
	if err != nil {
		return false, err
	}
	if answer.Refunded {
		// the purchase's own notice, sent again after its refund
		return false, nil
	}
	if answer.Gone {
		computeStoreRecordUnowned(ctx, model.SubscriptionMarketApple, transaction.transactionId, "destination_deleted", networkId)
		return false, nil
	}
	if transaction.product.Monthly {
		// after the grant, so an error here has Apple send it again, the grant then credited already
		if err := self.reportPlan(ctx, transaction, *networkId, notification); err != nil {
			return false, err
		}
	}
	return answer.Credited, nil
}

// Reports transaction's subscription to auto-renew as networkId's monthly plan (sidecar/controller's
// ComputeMonthlyStoreReport): by its original transaction id, the plan that renews next, the renewal info's
// autoRenewProductId where that names a compute subscription, and whether it renews, which the renewal info's
// autoRenewStatus says, an expiry renewing nothing. Renewal info absent or silent leaves it renewing, a grant's plan
// being one that just billed. Beside it, the tier transaction's period paid for, that period, and the subscription's
// state for compute_tier (computeAppleTierState); an expiry names no period, since it ends the subscription whichever
// period it last paid.
func (self *ComputeAppleStore) reportPlan(ctx context.Context, transaction *computeAppleTransaction, networkId server.Id, notification AppleNotificationDecodedPayload) error {
	next := transaction.product.Tier
	renews := true
	if notification.RenewalInfo != nil {
		if productId, _ := appleControllerStringClaim(notification.RenewalInfo, "autoRenewProductId"); productId != "" {
			if product, ok := sidecar.ComputeStoreProductOf(self.deps.products, productId); ok {
				next = product.Tier
			}
		}
		if status, ok := appleControllerInt64Claim(notification.RenewalInfo, "autoRenewStatus"); ok && status == 0 {
			renews = false
		}
	}
	if notification.NotificationType == "EXPIRED" {
		renews = false
	}
	report := &sidecarcontroller.ComputeStoreSubscriptionReport{
		NetworkId: networkId, Market: sidecarmodel.ComputeMarketAppStore, StoreRef: transaction.originalTransactionId, NextTier: next, Renews: renews,
		State: computeAppleTierState(notification.NotificationType, renews),
	}
	if report.State != sidecarmodel.ComputeTierStateEnded {
		report.Tier, report.PeriodStart, report.PeriodEnd = transaction.product.Tier, transaction.purchaseTime, transaction.expiresTime
	}
	answer, err := sidecarcontroller.ComputeMonthlyStoreReport(self.deps.Env(), ctx, self.deps.Ledger, report)
	if err != nil {
		return fmt.Errorf("compute apple: the plan's report: %w", err)
	}
	if answer.Concurrent {
		glog.Infof("[compute]apple: an App Store compute subscription of %s stands beside another plan of it, the network's: %v\n", networkId, answer.Recorded)
	}
	return nil
}

// A compute subscription's state as an App Store notification of it says (§48.17): in the billing retry after a failed
// renewal, with or without its grace period; ended at its expiry; else active while it renews, and ending at its
// period's end once its holder turned renewal off.
func computeAppleTierState(notificationType string, renews bool) sidecarmodel.ComputeTierState {
	switch notificationType {
	case "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED":
		return sidecarmodel.ComputeTierStateRetry
	case "EXPIRED":
		return sidecarmodel.ComputeTierStateEnded
	}
	if renews {
		return sidecarmodel.ComputeTierStateActive
	}
	return sidecarmodel.ComputeTierStateEnding
}

// Whether a verified notification is of a compute product: its transaction's product, else its renewal's.
func computeAppleNotificationOf(notification AppleNotificationDecodedPayload) bool {
	productId, _ := appleControllerStringClaim(notification.TransactionInfo, "productId")
	if productId == "" {
		productId, _ = appleControllerStringClaim(notification.RenewalInfo, "autoRenewProductId")
	}
	return sidecar.ComputeStoreProductFamilyOf(productId)
}

// The App Store Server API's history (v2), an authenticated pull with the reconciler's credentials: the
// subscription's auto-renewable transactions, newest first, at most pageMaxCount pages.
type computeAppleServerTransactions struct{}

// The history API's answer.
type computeAppleHistoryPage struct {
	SignedTransactions []string `json:"signedTransactions"`
	Revision           string   `json:"revision"`
	HasMore            bool     `json:"hasMore"`
}

func (computeAppleServerTransactions) History(ctx context.Context, environment string, transactionId string, pageMaxCount int) ([]map[string]any, error) {
	baseUrl := appleAppStoreServerApiBaseUrl
	if environment == appleEnvironmentSandbox {
		baseUrl = appleAppStoreServerApiSandboxBaseUrl
	}
	claimsList := []map[string]any{}
	revision := ""
	for page := 0; page < pageMaxCount; page += 1 {
		query := url.Values{}
		query.Set("productType", "AUTO_RENEWABLE")
		query.Set("sort", "DESCENDING")
		if revision != "" {
			query.Set("revision", revision)
		}
		historyUrl := fmt.Sprintf("%s/inApps/v2/history/%s?%s", baseUrl, url.PathEscape(transactionId), query.Encode())
		answer, err := server.HttpGetRequireStatusOk[*computeAppleHistoryPage](
			ctx,
			historyUrl,
			func(header http.Header) {
				appleServerApiAuthHeaderFunc(ctx, header)
			},
			server.ResponseJsonObject[*computeAppleHistoryPage],
		)
		if err != nil {
			return nil, err
		}
		for _, signed := range answer.SignedTransactions {
			claims, err := appleDecodeJwsPayload(signed)
			if err != nil {
				return nil, err
			}
			claimsList = append(claimsList, claims)
		}
		if !answer.HasMore || answer.Revision == "" {
			break
		}
		revision = answer.Revision
	}
	return claimsList, nil
}
