package controller

// ComputePlayStore (DESIGN-COMPUTE §9.5, §9.11, §9.12, §14.3, §48.5, §48.6, D-BAL-8, D-TIER-2, D-TIER-12, D-TIER-18;
// BAL-M12-10): Google Play's compute.* products, the three compute tiers, subscriptions in URnetwork Pro's own
// subscription, whose purchases reach the server two ways, each read back from the Android Publisher API before
// anything is credited, so neither the app's report nor a push is trusted for what was bought:
//
//	the app's report   POST api/subscription/verify-play-purchase with a compute.* product (VerifyPlayPurchase routes
//	                   it here after its rate limit): a subscription read through subscriptionsv2, each period credited
//	                   its tier's month's grant once by its own order id and then acknowledged; a pending purchase
//	                   answers pending, which the app reports again; no compute product is a one-time product (§48.7)
//	the RTDNs          PlayWebhook routes compute's here: subscriptionNotification (SUBSCRIPTION_PURCHASED,
//	                   SUBSCRIPTION_RENEWED, SUBSCRIPTION_RECOVERED and SUBSCRIPTION_RESTARTED credit the period whose
//	                   order they name; SUBSCRIPTION_REVOKED reverses it), voidedPurchaseNotification, which reverses
//	                   the lot of a compute order, and a oneTimeProductNotification of the family, acknowledged
//	Pro                each credited period, and each report of one, grants Pro for the period through Pro's cycle
//	                   chain (computeStoreGrantPro, market compute_tier), once by its order id; a revoked or voided
//	                   period's Pro ends with its lot
//	the plan           each period's credit, and every other subscription notification (cancelled, on hold, in grace,
//	                   paused, expired, revoked), reported to auto-renew by its purchase token as subscriptionsv2 answers
//	                   it (sidecar/controller's ComputeMonthlyStoreReport): its plan, whether Play bills it again and the
//	                   token it replaced, so GET api/compute/auto-renew shows it and a deletion cancels it
//	                   (compute_store_close.go); beside a plan another store bills, one of the two is moved past the
//	                   other's paid days (compute_plan_stores.go)
//
// A subscription is credited by each period's order id, never its purchase token, which renewals share: a key on the
// token would credit a subscription once ever. A replacement (its linkedPurchaseToken), an upgrade Play prorates to the
// billing date it keeps, grants the two tiers' difference for the rest of that month (ComputeTierRestOfMonth); one that
// begins a month of its own, the new tier's grant less the old tier's for the part of its period Play gives back
// (computeStorePlanChange); the old subscription is read from subscriptionsv2 by the linked token; one replacing Pro's
// subscription, whose product is none of compute's, grants the whole.
//
// The network is the one the obfuscated account id names, which the app sets at purchase, as a subscription payment id
// or a plain network id, as Pro's purchases resolve it. A purchase naming none binds as Pro's do (play_purchase_binding,
// by its token, a replacement inheriting its linked token's binding): to the network whose app reports it first, a
// notification of one no report has bound waiting for that report. A network that is gone credits nothing and its order
// is refunded through Play's orders API. Play names no account, so its purchases count to the network alone for the
// limits (§9.11). A license tester's purchase credits only where the settings say so, since no money moves.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The Play compute paths' settings.
type ComputePlayStoreSettings struct {
	// Credit a license tester's purchase (purchaseType test, or a subscription's testPurchase): false, since no money
	// moves; a staging env whose test app adds credit in the sandbox sets it (§19's M12a exit).
	TestCredit bool
	// How much short of a calendar month Play may end a month paid whole. A replacement that ends shorter than this
	// after a month from its start keeps the billing date of the plan it replaced; one within it does too where that
	// plan's billing date is the nearer one, as when two tiers are bought in one sitting.
	MonthDriftMax time.Duration
	// How many plans back a replaced plan's month is looked for: 8. Each replaced the one before it within one month,
	// keeping its billing date; past them the month is taken for a calendar one.
	ReplacedPlanMaxCount int
}

// The defaults, the only place one is set.
func DefaultComputePlayStoreSettings() *ComputePlayStoreSettings {
	return &ComputePlayStoreSettings{
		TestCredit:           false,
		MonthDriftMax:        time.Minute,
		ReplacedPlanMaxCount: 8,
	}
}

// Where the paths reach the Android Publisher API. A field left nil takes the process's own, which Pro's hermetic
// tests replace: playPublisherApiBaseUrl, playPackageNameFunc and playAuthorizationFunc (play_api.go's cached token).
type ComputePlayApi struct {
	BaseUrl     func() string
	PackageName func() string
	AuthHeader  func(ctx context.Context, header http.Header)
}

// Google Play's compute paths (see the file header). Safe for concurrent use.
type ComputePlayStore struct {
	settings *ComputePlayStoreSettings
	deps     ComputeStoreDeps
	api      ComputePlayApi
}

// The paths over settings, deps and api, nil taking the defaults and the process's own.
func NewComputePlayStore(settings *ComputePlayStoreSettings, deps *ComputeStoreDeps, api *ComputePlayApi) *ComputePlayStore {
	if settings == nil {
		settings = DefaultComputePlayStoreSettings()
	}
	self := &ComputePlayStore{settings: settings, deps: computeStoreDepsOf(deps)}
	if api != nil {
		self.api = *api
	}
	if self.api.BaseUrl == nil {
		self.api.BaseUrl = func() string { return playPublisherApiBaseUrl }
	}
	if self.api.PackageName == nil {
		self.api.PackageName = func() string { return playPackageNameFunc() }
	}
	if self.api.AuthHeader == nil {
		self.api.AuthHeader = computePlayAuthHeader
	}
	return self
}

// The process's Authorization header for a compute Play call: Pro's cached access token (playAuthorizationFunc). A
// failed fetch sends no header, which Play answers 401, an error the caller returns.
func computePlayAuthHeader(ctx context.Context, header http.Header) {
	if authorization, err := playAuthorizationFunc(ctx); err == nil {
		header.Set("Authorization", authorization)
	}
}

// The process's paths, which the verify route and the RTDN webhook share. Replaceable only by the hermetic tests;
// production never mutates it.
var computePlayStoreProcess = sync.OnceValue(func() *ComputePlayStore {
	return NewComputePlayStore(nil, nil, nil)
})

// Play's words the paths read: identifiers of its API.
const (
	computePlayAcknowledged   = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	computePlayStateActive    = "SUBSCRIPTION_STATE_ACTIVE"
	computePlayStatePending   = "SUBSCRIPTION_STATE_PENDING"
	computePlayStateGrace     = "SUBSCRIPTION_STATE_IN_GRACE_PERIOD"
	computePlayStateCancelled = "SUBSCRIPTION_STATE_CANCELED"
	computePlayStateOnHold    = "SUBSCRIPTION_STATE_ON_HOLD"
	computePlayStatePaused    = "SUBSCRIPTION_STATE_PAUSED"
	computePlayStateExpired   = "SUBSCRIPTION_STATE_EXPIRED"
	// A pending purchase the buyer cancelled before paying.
	computePlayStatePendingCancelled = "SUBSCRIPTION_STATE_PENDING_PURCHASE_CANCELED"
	// RTDN's types: a subscription recovered, renewed, purchased, restarted or revoked.
	computePlaySubscriptionRecovered  = 1
	computePlaySubscriptionRenewed    = 2
	computePlaySubscriptionPurchased  = 4
	computePlaySubscriptionRestarted  = 7
	computePlaySubscriptionRevoked    = 12
	computePlayVoidedSubscriptionType = 1
	// What a binding made by a compute purchase records as its offer: an identifier.
	computePlayBindingOffer = "compute"
)

// subscriptionsv2's answer, the fields the paths read beside Pro's PlaySubscription.
type computePlaySubscription struct {
	PlaySubscription
	TestPurchase *struct{} `json:"testPurchase,omitempty"`
	// Its version as read, which a change made of it names (compute_plan_stores.go).
	Etag string `json:"etag,omitempty"`
}

// The RTDN message beside a subscription's and a voided purchase's
// (PlayRtdnMessage).
type PlayOneTimeProductNotification struct {
	Version          string `json:"version"`
	NotificationType int    `json:"notificationType"`
	PurchaseToken    string `json:"purchaseToken"`
	Sku              string `json:"sku"`
}

// The publisher url of path under the app's package.
func (self *ComputePlayStore) url(path string) string {
	return fmt.Sprintf("%s/androidpublisher/v3/applications/%s/%s", self.api.BaseUrl(), url.PathEscape(self.api.PackageName()), path)
}

// A store answer that names no such purchase: Play's 400, 404 and 410.
func computePlayGone(err error) bool {
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	switch statusErr.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

// A subscription as subscriptionsv2 holds it, the plan in force its first item (compute_store_play_renewal.go).
func (self *ComputePlayStore) subscription(ctx context.Context, purchaseToken string) (*computePlaySubscription, error) {
	sub, err := server.HttpGetRequireStatusOk[*computePlaySubscription](
		ctx,
		self.url(fmt.Sprintf("purchases/subscriptionsv2/tokens/%s", url.PathEscape(purchaseToken))),
		func(header http.Header) { self.api.AuthHeader(ctx, header) },
		server.ResponseJsonObject[*computePlaySubscription],
	)
	if err != nil {
		return nil, err
	}
	sub.inForceFirst()
	return sub, nil
}

// A POST to path with no body, answered 2xx.
func (self *ComputePlayStore) post(ctx context.Context, path string) error {
	_, err := server.HttpPostRawRequireStatusOk(ctx, self.url(path), []byte{}, func(header http.Header) { self.api.AuthHeader(ctx, header) })
	return err
}

// Acknowledges a subscription's purchase, unless Play holds it acknowledged.
func (self *ComputePlayStore) acknowledge(ctx context.Context, productId string, purchaseToken string, sub *computePlaySubscription) error {
	if sub.AcknowledgementState == computePlayAcknowledged {
		return nil
	}
	if err := self.post(ctx, fmt.Sprintf("purchases/subscriptions/%s/tokens/%s:acknowledge", url.PathEscape(productId), url.PathEscape(purchaseToken))); err != nil {
		return fmt.Errorf("compute play: the acknowledge of %s: %w", productId, err)
	}
	return nil
}

// Refunds orderId through Play's orders API, revoking what it bought: a gone network's purchase.
func (self *ComputePlayStore) refund(ctx context.Context, orderId string) error {
	if err := self.post(ctx, fmt.Sprintf("orders/%s:refund?revoke=true", url.PathEscape(orderId))); err != nil {
		return fmt.Errorf("compute play: the refund of %s: %w", orderId, err)
	}
	return nil
}

// An obfuscated account id that is no id: asking again changes nothing.
var errComputePlayNoNetwork = errors.New("compute play: an obfuscated account id that names no network")

// The network an obfuscated account id names, a subscription payment id or a plain network id; nil where it names
// none; errComputePlayNoNetwork where it names one that is not an id. Any other error is a lookup that failed, which
// says nothing about the purchase and is tried again.
func computePlayNamedNetworkId(ctx context.Context, obfuscatedAccountId string) (*server.Id, error) {
	if obfuscatedAccountId == "" {
		return nil, nil
	}
	named, err := server.ParseId(obfuscatedAccountId)
	if err != nil {
		return nil, errComputePlayNoNetwork
	}
	var networkId server.Id
	var noPaymentErr error
	var returnErr error
	server.HandleError(func() {
		networkId, noPaymentErr = model.SubscriptionGetNetworkIdForPaymentIdInConn(nil, ctx, named)
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return nil, returnErr
	}
	if noPaymentErr != nil {
		// the obfuscated account id is a plain network id
		networkId = named
	}
	return &networkId, nil
}

// The network purchaseToken is bound to, its linked token's binding inherited; nil where none is.
func computePlayBoundNetworkId(ctx context.Context, purchaseToken string, linkedPurchaseToken string) (*server.Id, error) {
	var bound *server.Id
	var returnErr error
	server.HandleError(func() {
		if networkId, ok := model.ResolvePlayPurchaseBinding(ctx, purchaseToken, linkedPurchaseToken, true); ok {
			bound = &networkId
		}
	}, func(err error) {
		returnErr = err
	})
	return bound, returnErr
}

// Binds purchaseToken to networkId where nothing bound it, and answers the network it is bound to: the first report's.
func computePlayBind(ctx context.Context, purchaseToken string, networkId server.Id) (*server.Id, error) {
	var bound *server.Id
	var returnErr error
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.BindPlayPurchaseInTx(tx, ctx, purchaseToken, purchaseToken, networkId, computePlayBindingOffer)
			if boundNetworkId, _, ok := model.GetPlayPurchaseBindingInTx(tx, ctx, purchaseToken); ok {
				bound = &boundNetworkId
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return bound, returnErr
}

// The network a purchase is for: the obfuscated account id's, else the binding's, else, for a report, the reporting
// network, which the report binds. nil for a notification nothing names yet.
func (self *ComputePlayStore) networkOf(ctx context.Context, obfuscatedAccountId string, purchaseToken string, linkedPurchaseToken string, reporter *server.Id) (*server.Id, error) {
	networkId, err := computePlayNamedNetworkId(ctx, obfuscatedAccountId)
	if err != nil || networkId != nil {
		return networkId, err
	}
	if networkId, err = computePlayBoundNetworkId(ctx, purchaseToken, linkedPurchaseToken); err != nil || networkId != nil {
		return networkId, err
	}
	if reporter == nil {
		return nil, nil
	}
	return computePlayBind(ctx, purchaseToken, *reporter)
}

// What a credit of a Play purchase came to.
type computePlayOutcome struct {
	status string
	// processed: this call credited
	credited bool
	// beside wrong_network: the network it belongs to was credited for it
	held bool
}

// A gone network's purchase: refunded through Play, and recorded for support where the refund fails.
func (self *ComputePlayStore) gone(ctx context.Context, orderId string, networkId *server.Id) (*computePlayOutcome, error) {
	if err := self.refund(ctx, orderId); err != nil {
		computeStoreRecordUnowned(ctx, model.SubscriptionMarketGoogle, orderId, "destination_deleted_refund_failed", networkId)
		return nil, err
	}
	return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
}

// The order a subscription's current period was paid by: its line item's latest successful order, else the latest
// order.
func computePlayPeriodOrderId(sub *computePlaySubscription) string {
	if 0 < len(sub.LineItems) && sub.LineItems[0] != nil && sub.LineItems[0].LatestSuccessfulOrderId != "" {
		return sub.LineItems[0].LatestSuccessfulOrderId
	}
	return sub.LatestOrderId
}

// What a subscription's current period credits: its tier's month's grant, or, for a replacement's first period, the
// difference from the tier its linked token held (see the file header).
func (self *ComputePlayStore) periodGrant(ctx context.Context, product *sidecar.ComputeStoreProduct, sub *computePlaySubscription, orderId string) (int64, error) {
	env := self.deps.Env()
	full, err := computeStoreTierGrant(env, ctx, &self.deps, product)
	if err != nil {
		return 0, err
	}
	if sub.LinkedPurchaseToken == "" || computePlayRenewalOrder(orderId) || sub.replacedAtRenewal() {
		return full, nil
	}
	start, err := time.Parse(time.RFC3339, sub.StartTime)
	if err != nil {
		return 0, fmt.Errorf("compute play: the replacement's start: %w", err)
	}
	old, err := self.subscription(ctx, sub.LinkedPurchaseToken)
	if computePlayGone(err) {
		return full, nil
	}
	if err != nil {
		return 0, err
	}
	if len(old.LineItems) == 0 || old.LineItems[0] == nil {
		return full, nil
	}
	oldProduct, ok := sidecar.ComputeStoreProductOf(self.deps.products, old.LineItems[0].ProductId)
	if !ok {
		// Pro's subscription, or no tier sold: nothing of a grant to give back
		return full, nil
	}
	oldEnd, err := old.LineItems[0].ParseExpiryTime()
	if err != nil {
		return 0, fmt.Errorf("compute play: the replaced plan's expiry: %w", err)
	}
	oldGrant, err := computeStoreTierGrant(env, ctx, &self.deps, oldProduct)
	if err != nil {
		return 0, err
	}
	end, err := sub.LineItems[0].ParseExpiryTime()
	if err != nil {
		return 0, fmt.Errorf("compute play: the replacement's expiry: %w", err)
	}
	billedStart, err := self.billedStart(ctx, old, start, end)
	if err != nil {
		return 0, err
	}
	if monthStart, kept := computePlayKeptMonth(billedStart, start, end, self.settings.MonthDriftMax); kept {
		// Play keeps the old plan's billing date and charges the prices' difference up to it (CHARGE_PRORATED_PRICE,
		// the app's mode between two tiers): the credits are that part's too, whatever the old plan's expiry now says
		return sidecarcontroller.ComputeTierRestOfMonth(full, oldGrant, int64(end.Sub(monthStart)), int64(end.Sub(start))), nil
	}
	billedStart, err = self.billedStart(ctx, old, start, oldEnd)
	if err != nil {
		return 0, err
	}
	monthStart, _ := computePlayBilledMonth(billedStart, oldEnd, self.settings.MonthDriftMax)
	return computeStorePlanChange(full, oldGrant, monthStart, oldEnd, start), nil
}

// The start of the plan whose billing date end is: old's own, or, where old replaced another within a month and kept
// that one's date, the start of the one it replaced, which Play is asked for. Two cases need it: a month that ends on a
// short month's last day, which may have begun on a later day than its end's, and an end within MonthDriftMax of old's
// own billing date but not on it, since old may have replaced another in the same sitting. Any other month begins a month
// before its end. start, the replacement's, where Play does not say when old began.
func (self *ComputePlayStore) billedStart(ctx context.Context, old *computePlaySubscription, start time.Time, end time.Time) (time.Time, error) {
	oldStart, err := time.Parse(time.RFC3339, old.StartTime)
	if err != nil {
		// only the replacement's own dates tell
		return start, nil
	}
	end = end.UTC()
	_, billed := computePlayBilledMonth(oldStart, end, self.settings.MonthDriftMax)
	if !billed && (31 <= end.Day() || end.AddDate(0, 0, 1).Day() != 1) {
		return oldStart, nil
	}
	// the plan whose billing date is the nearest to end, the later of two as near
	nearestStart, nearest, found := oldStart, time.Duration(0), false
	plan, planStart := old, oldStart
	for replacedCount := 0; ; replacedCount += 1 {
		_, apart := computePlayNearestMonth(planStart, end)
		if found && nearest <= apart {
			return nearestStart, nil
		}
		if apart <= self.settings.MonthDriftMax {
			nearestStart, nearest, found = planStart, apart, true
		}
		if found && nearest == 0 || plan.LinkedPurchaseToken == "" || self.settings.ReplacedPlanMaxCount <= replacedCount {
			return nearestStart, nil
		}
		plan, err = self.subscription(ctx, plan.LinkedPurchaseToken)
		if computePlayGone(err) {
			return nearestStart, nil
		}
		if err != nil {
			return time.Time{}, err
		}
		planStart, err = time.Parse(time.RFC3339, plan.StartTime)
		if err != nil {
			return nearestStart, nil
		}
	}
}

// anchor and whole months, the day kept inside the month it falls in, as a store bills: a month from January 31 ends on
// February 28 or 29, never on a day of March, and begins there when read back from March 31.
func computePlayMonths(anchor time.Time, months int) time.Time {
	anchor = anchor.UTC()
	year, month, day := anchor.Date()
	first := time.Date(year, month+time.Month(months), 1, anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
	return first.AddDate(0, 0, min(day, first.AddDate(0, 1, -1).Day())-1)
}

// Whether a replacement's first period, start to end, keeps the billing date of the plan it replaced, which began at
// oldStart, and when the month it is the rest of began. One that ends a month from its start, short of it by driftMax at
// most, is a month paid whole; unless a month counted from the replaced plan's start ends nearer, that plan's own billing
// date, as when it was replaced within the minute it was bought.
func computePlayKeptMonth(oldStart time.Time, start time.Time, end time.Time, driftMax time.Duration) (time.Time, bool) {
	short := computePlayMonths(start, 1).Sub(end)
	if short <= 0 {
		return time.Time{}, false
	}
	monthStart, apart := computePlayNearestMonth(oldStart, end)
	if short <= driftMax && short <= apart {
		return time.Time{}, false
	}
	if driftMax < apart {
		// the replaced plan had replaced another within a month itself, and kept the billing date of that one
		monthStart = computePlayMonths(end, -1)
	}
	return monthStart, true
}

// The start of the month, of those counted from anchor, that ends nearest to end, and how far apart the two ends are.
func computePlayNearestMonth(anchor time.Time, end time.Time) (monthStart time.Time, apart time.Duration) {
	anchor, end = anchor.UTC(), end.UTC()
	months := (end.Year()-anchor.Year())*12 + int(end.Month()) - int(anchor.Month())
	for count := months - 1; count <= months+1; count += 1 {
		if off := computePlayMonths(anchor, count).Sub(end).Abs(); monthStart.IsZero() || off < apart {
			monthStart, apart = computePlayMonths(anchor, count-1), off
		}
	}
	return
}

// The start of the month that ends at end, and whether end is a billing date of a plan that began at anchor, within
// driftMax: the month is that plan's then, and a calendar one otherwise.
func computePlayBilledMonth(anchor time.Time, end time.Time, driftMax time.Duration) (monthStart time.Time, billed bool) {
	monthStart, apart := computePlayNearestMonth(anchor, end)
	if driftMax < apart {
		return computePlayMonths(end, -1), false
	}
	return monthStart, true
}

// The paid period of sub's current line item: from a month before its expiry, or the subscription's start where that
// is later, to its expiry.
func computePlayPaidPeriod(sub *computePlaySubscription) (time.Time, time.Time, error) {
	paidEnd, err := sub.LineItems[0].ParseExpiryTime()
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("compute play: the period's expiry: %w", err)
	}
	start := computePlayMonths(paidEnd, -1)
	if subscriptionStart, err := time.Parse(time.RFC3339, sub.StartTime); err == nil && start.Before(subscriptionStart) && subscriptionStart.Before(paidEnd) {
		start = subscriptionStart
	}
	return start, paidEnd, nil
}

// Whether orderId is a renewal's: Play suffixes a subscription's renewal orders with ..<n>.
func computePlayRenewalOrder(orderId string) bool {
	for i := 0; i+1 < len(orderId); i += 1 {
		if orderId[i] == '.' && orderId[i+1] == '.' {
			return true
		}
	}
	return false
}

// Credits a subscription's current period, then acknowledges the purchase (see the file header). reporter is the
// reporting network, nil for a notification.
func (self *ComputePlayStore) period(ctx context.Context, purchaseToken string, reporter *server.Id) (*computePlayOutcome, error) {
	sub, err := self.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(sub.LineItems) == 0 || sub.LineItems[0] == nil {
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	product, ok := sidecar.ComputeStoreProductOf(self.deps.products, sub.LineItems[0].ProductId)
	if !ok || !product.Monthly {
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	switch sub.SubscriptionState {
	case computePlayStateActive, computePlayStateCancelled:
		// a cancelled subscription keeps the period it paid for
	case computePlayStatePending, computePlayStateGrace:
		return &computePlayOutcome{status: VerifyPurchaseStatusPending}, nil
	default:
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	if sub.TestPurchase != nil && !self.settings.TestCredit {
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	paid, err := self.paidBy(ctx, sub)
	if err != nil {
		return nil, err
	}
	orderId := computePlayPeriodOrderId(paid)
	if orderId == "" {
		return &computePlayOutcome{status: VerifyPurchaseStatusPending}, nil
	}
	networkId, err := self.networkOf(ctx, computePlayAccountIdOf(sub), purchaseToken, sub.LinkedPurchaseToken, reporter)
	if errors.Is(err, errComputePlayNoNetwork) {
		return &computePlayOutcome{status: VerifyPurchaseStatusInvalid}, nil
	}
	if err != nil {
		return nil, err
	}
	if networkId == nil {
		return nil, errors.New("compute play: a subscription no account id or binding names")
	}
	if reporter != nil && *networkId != *reporter {
		held, err := ComputeStoreHeld(self.deps.Env(), ctx, &self.deps, sidecarmodel.ComputeMarketGooglePlay, orderId, *networkId)
		if err != nil {
			return nil, err
		}
		if !held {
			exists, err := self.deps.NetworkExists(ctx, *networkId)
			if err != nil {
				return nil, err
			}
			if !exists {
				// refunded by whoever reports it, as by its notification
				return self.gone(ctx, orderId, networkId)
			}
		}
		return &computePlayOutcome{status: VerifyPurchaseStatusWrongNetwork, held: held}, nil
	}
	amount, err := self.periodGrant(ctx, product, paid, orderId)
	if err != nil {
		return nil, err
	}
	answer, err := ComputeStoreCredit(self.deps.Env(), ctx, &self.deps, &ComputeStorePurchase{
		Market:        sidecarmodel.ComputeMarketGooglePlay,
		NetworkId:     *networkId,
		MarketRef:     orderId,
		Product:       product,
		AmountNanoUsd: amount,
	})
	if err != nil {
		return nil, err
	}
	if answer.Gone {
		return self.gone(ctx, orderId, networkId)
	}
	// the period's Pro, after its grant, once by its order id
	periodStart, paidEnd, err := computePlayPaidPeriod(paid)
	if err != nil {
		return nil, err
	}
	if sub.TestPurchase == nil {
		setBilledRegion(ctx, *networkId, periodStart, sub.RegionCode)
	}
	err = computeStoreGrantPro(ctx, &self.deps, &ComputeTierProPeriod{
		NetworkId: *networkId, Tier: product.Tier, StartTime: periodStart, PaidEndTime: paidEnd,
		TransactionId: orderId, PurchaseToken: purchaseToken,
	})
	if err != nil {
		return nil, err
	}
	if err := self.acknowledge(ctx, product.ProductId, purchaseToken, sub); err != nil {
		return nil, err
	}
	// after the grant, so an error here has the report or the RTDN come again, the grant then credited already
	if err := self.reportPlan(ctx, *networkId, purchaseToken, sub, product); err != nil {
		return nil, err
	}
	if answer.Credited {
		return &computePlayOutcome{status: VerifyPurchaseStatusCredited, credited: true}, nil
	}
	return &computePlayOutcome{status: VerifyPurchaseStatusAlreadyCredited}, nil
}

// The account id a subscription's purchase names, the external one over the obfuscated one, as Pro's purchases read it;
// "" for none.
func computePlayAccountIdOf(sub *computePlaySubscription) string {
	if sub.ExternalAccountIdentifiers == nil {
		return ""
	}
	if sub.ExternalAccountIdentifiers.ExternalAccountId != "" {
		return sub.ExternalAccountIdentifiers.ExternalAccountId
	}
	return sub.ExternalAccountIdentifiers.ObfuscatedExternalAccountId
}

// Reports sub, purchaseToken's subscription, to auto-renew as networkId's monthly plan (sidecar/controller's
// ComputeMonthlyStoreReport): by its purchase token, with the plan its line item holds, whether Play bills it again
// (playSubscriptionRenews, as the deletion's cancellation reads it) and the subscription it replaced, its linked token,
// so a replacement moves the plan's row along its chain.
func (self *ComputePlayStore) reportPlan(ctx context.Context, networkId server.Id, purchaseToken string, sub *computePlaySubscription, product *sidecar.ComputeStoreProduct) error {
	renews := playSubscriptionRenews(&sub.PlaySubscription)
	report := &sidecarcontroller.ComputeStoreSubscriptionReport{
		NetworkId: networkId, Market: sidecarmodel.ComputeMarketGooglePlay, StoreRef: purchaseToken, ReplacesStoreRef: sub.LinkedPurchaseToken,
		NextTier: self.renewsAs(sub, product).Tier, Renews: renews, State: computePlayTierState(sub.SubscriptionState, renews),
	}
	if report.State != sidecarmodel.ComputeTierStateEnded && sub.SubscriptionState != computePlayStatePending {
		// the period its line item paid for; a pending purchase has paid none
		paid, err := self.paidBy(ctx, sub)
		if err != nil {
			return err
		}
		if start, paidEnd, err := computePlayPaidPeriod(paid); err == nil {
			report.Tier, report.PeriodStart, report.PeriodEnd = product.Tier, start, paidEnd
		}
	}
	answer, err := sidecarcontroller.ComputeMonthlyStoreReport(self.deps.Env(), ctx, self.deps.Ledger, report)
	if err != nil {
		return fmt.Errorf("compute play: the plan's report: %w", err)
	}
	if answer.Concurrent {
		glog.Infof("[compute]play: a Play compute subscription of %s stands beside another plan of it, the network's: %v\n", networkId, answer.Recorded)
	}
	return nil
}

// A compute subscription's state as subscriptionsv2 holds it (§48.17): in grace or on hold, Play's billing retry;
// cancelled, or paused (a reading: §48.17 names no paused state, and a paused subscription keeps its paid period and
// bills nothing until it resumes), ending at its period's end; expired, revoked or its pending purchase cancelled,
// ended; else active while it renews and ending where it does not.
func computePlayTierState(subscriptionState string, renews bool) sidecarmodel.ComputeTierState {
	switch subscriptionState {
	case computePlayStateGrace, computePlayStateOnHold:
		return sidecarmodel.ComputeTierStateRetry
	case computePlayStateCancelled, computePlayStatePaused:
		return sidecarmodel.ComputeTierStateEnding
	case computePlayStateExpired, computePlayStatePendingCancelled:
		return sidecarmodel.ComputeTierStateEnded
	}
	if renews {
		return sidecarmodel.ComputeTierStateActive
	}
	return sidecarmodel.ComputeTierStateEnding
}

// A subscription's change of renewal (cancelled, on hold, in grace, paused, expired and the like), reported to
// auto-renew as Play holds it; one gone from Play, of no compute plan, naming no network, or that another one took the
// place of is not recorded.
func (self *ComputePlayStore) status(ctx context.Context, purchaseToken string) error {
	if !self.deps.Active() {
		return errComputeStoreInactive
	}
	sub, err := self.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return self.statusOf(ctx, purchaseToken, sub)
}

// status's report of sub, purchaseToken's subscription as just read.
func (self *ComputePlayStore) statusOf(ctx context.Context, purchaseToken string, sub *computePlaySubscription) error {
	if len(sub.LineItems) == 0 || sub.LineItems[0] == nil {
		return nil
	}
	product, ok := sidecar.ComputeStoreProductOf(self.deps.products, sub.LineItems[0].ProductId)
	if !ok || !product.Monthly || (sub.TestPurchase != nil && !self.settings.TestCredit) {
		return nil
	}
	if sub.CanceledStateContext != nil && sub.CanceledStateContext.ReplacementCancellation != nil {
		// over since a change of plan made another token. Play tells of this one first, and the network would have no plan
		// until it tells of the other, whose report moves the plan to it
		return nil
	}
	networkId, err := self.networkOf(ctx, computePlayAccountIdOf(sub), purchaseToken, sub.LinkedPurchaseToken, nil)
	if errors.Is(err, errComputePlayNoNetwork) {
		glog.Infof("[compute]play subscription status: %s\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	if networkId == nil {
		// no report has bound it: its first grant reports it
		return nil
	}
	return self.reportPlan(ctx, *networkId, purchaseToken, sub, product)
}

// The app's report of a compute purchase (see the file header), from clientSession's network.
func (self *ComputePlayStore) VerifyPurchase(args *VerifyPlayPurchaseArgs, clientSession *session.ClientSession) (*VerifyStorePurchaseResult, error) {
	product, ok := sidecar.ComputeStoreProductOf(self.deps.products, args.ProductId)
	if !ok {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if !product.Monthly {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	reporter := clientSession.ByJwt.NetworkId
	outcome, err := self.period(clientSession.Ctx, args.PurchaseToken, &reporter)
	if err != nil {
		return nil, err
	}
	if outcome.status == VerifyPurchaseStatusWrongNetwork {
		return verifyWrongNetworkResult(outcome.held), nil
	}
	result := verifyStatusResult(outcome.status)
	computeStoreReported(clientSession, &self.deps, result, sidecarmodel.ComputeMarketGooglePlay, args.PurchaseToken)
	return result, nil
}

// A compute RTDN, PlayWebhook's: handled is false for a message of none of compute's products, which goes on to
// Pro's paths.
func (self *ComputePlayStore) Rtdn(ctx context.Context, message *PlayRtdnMessage) (handled bool, returnErr error) {
	switch {
	case message.OneTimeProductNotification != nil:
		notification := message.OneTimeProductNotification
		product, ok := sidecar.ComputeStoreProductOf(self.deps.products, notification.Sku)
		if !ok {
			return sidecar.ComputeStoreProductFamilyOf(notification.Sku), nil
		}
		// every compute product is a subscription: a one-time notice of one is no purchase of ours to credit
		glog.Infof("[compute]play: a one-time notice of the subscription %s, acknowledged\n", product.ProductId)
		return true, nil
	case message.SubscriptionNotification != nil:
		notification := message.SubscriptionNotification
		if !sidecar.ComputeStoreProductFamilyOf(notification.SubscriptionId) {
			return false, nil
		}
		switch notification.NotificationType {
		case computePlaySubscriptionPurchased, computePlaySubscriptionRenewed, computePlaySubscriptionRecovered, computePlaySubscriptionRestarted:
			_, err := self.period(ctx, notification.PurchaseToken, nil)
			return true, err
		case computePlaySubscriptionRevoked:
			return true, self.revoked(ctx, notification.PurchaseToken)
		}
		return true, self.status(ctx, notification.PurchaseToken)
	case message.VoidedPurchaseNotification != nil:
		notification := message.VoidedPurchaseNotification
		if notification.OrderId == "" || !self.deps.Active() {
			return false, nil
		}
		lot, err := self.lotOf(ctx, notification.OrderId)
		if err != nil {
			return true, err
		}
		if lot == nil {
			// no compute lot: Pro's, or a compute order never credited
			return false, nil
		}
		if _, err := ComputeStoreReverse(self.deps.Env(), ctx, &self.deps, sidecarmodel.ComputeMarketGooglePlay, notification.OrderId); err != nil {
			return true, err
		}
		return true, computeStoreEndPro(ctx, notification.OrderId)
	}
	return false, nil
}

// A revoked subscription: the lot of the order of its current period reversed.
func (self *ComputePlayStore) revoked(ctx context.Context, purchaseToken string) error {
	sub, err := self.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		glog.Infof("[compute]play revoked subscription is gone from the store; its voided purchase reverses it\n")
		return nil
	}
	if err != nil {
		return err
	}
	paid, err := self.paidBy(ctx, sub)
	if err != nil {
		return err
	}
	orderId := computePlayPeriodOrderId(paid)
	if orderId == "" {
		return nil
	}
	if _, err := ComputeStoreReverse(self.deps.Env(), ctx, &self.deps, sidecarmodel.ComputeMarketGooglePlay, orderId); err != nil {
		return err
	}
	if err := computeStoreEndPro(ctx, orderId); err != nil {
		return err
	}
	// a revoked subscription renews nothing more
	return self.statusOf(ctx, purchaseToken, sub)
}

// The ledger's Play lot of orderId, nil where none was credited.
func (self *ComputePlayStore) lotOf(ctx context.Context, orderId string) (*sidecarmodel.ComputeLot, error) {
	env := self.deps.Env()
	db, err := env.Db()
	if err != nil {
		return nil, err
	}
	var lot *sidecarmodel.ComputeLot
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		lot, err = sidecarmodel.ComputeLotByMarketRefInTx(env, ctx, tx, sidecarmodel.ComputeMarketGooglePlay, orderId, false)
		return err
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	return lot, err
}
