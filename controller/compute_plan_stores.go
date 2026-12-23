package controller

// The stores' side of a compute plan bought where another store already bills one (DESIGN-COMPUTE §48.6; "Paying is
// always easy", 2026-12-22): sidecar/controller's ComputePlanStores, which compute_auto_renew's ComputeOtherPlanRun
// calls each minute for what is due (sidecar/controller/compute_other_plan.go). Every call reads the subscription first
// and asks its store for a state, so one repeated after a crash changes nothing.
//
//	StopRenewal   the other plan's renewal off, its paid period kept: Stripe's cancel_at_period_end, one whose last
//	              payment failed cancelled at once, since it has no paid day left; Google Play's cancel as its user asks
//	              it, which they can undo in Play; the App Store lets only its holder, whom the device helps
//	MoveNextBill  the network's plan's next bill moved past the other plan's paid days, charging nothing:
//	                Stripe       a trial until then, unprorated, whose invoice of nothing is no renewal (monthlyPaid)
//	                Google Play  subscriptionsv2's defer, by a day at the least. Play defers no plan whose renewal is
//	                             off: its Pro alone lasts longer
//	                App Store    Extend a Subscription Renewal Date, in whole days, 90 at the most a call. Apple allows a
//	                             customer two extensions in 365 days; past them its answer is a failed call, which is
//	                             tried again and alarms
//	ExtendPro     the Pro of the plan's last paid period made as long (ComputeTierExtendPro)
//
// A plan that billed again before its bill was moved is not moved from there: the answer names the bill that stands, and
// the days are owed from it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/stripe/stripe-go/v85"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// What the stores take (QD-702).
type ComputePlanStoreSettings struct {
	// How far a store's time may be from the ledger's and be the same one: a minute, past a store's rounding.
	TimeTolerance time.Duration
	// The least Google Play defers by, a day, and the most the App Store extends by in one call, 90 days; none turns
	// its extensions off, and each move is then its alarm's, for support to make.
	PlayDeferMinTime       time.Duration
	AppleExtendMaxDayCount int64
}

// The defaults, the only place one is set.
func DefaultComputePlanStoreSettings() *ComputePlanStoreSettings {
	return &ComputePlanStoreSettings{
		TimeTolerance:          1 * time.Minute,
		PlayDeferMinTime:       24 * time.Hour,
		AppleExtendMaxDayCount: 90,
	}
}

// The App Store Server API's words the extension names.
const (
	// "The renewal-date extension is for customer satisfaction."
	computeAppleExtendReasonSatisfaction = 1
	computeAppleStatusActive             = 1
	// Play's words for a cancel its user asked for, which they can undo.
	playCancellationTypeUserStopRenewals = "USER_REQUESTED_STOP_RENEWALS"
)

// The stores' subscriptions (see the file header). Safe for concurrent use.
type ComputeServerPlanStores struct {
	settings *ComputePlanStoreSettings
	stripe   *ComputeServerStripe
	play     *ComputePlayStore
	// The App Store's statuses of a transaction's customer, and its Extend a Subscription Renewal Date.
	appleStatuses func(ctx context.Context, transactionId string) (*appleSubscriptionStatusesResponse, error)
	appleExtend   func(ctx context.Context, originalTransactionId string, sandbox bool, request *appleExtendRenewalDateRequest) (*appleExtendRenewalDateResponse, error)
}

var _ sidecarcontroller.ComputePlanStores = (*ComputeServerPlanStores)(nil)

// The stores over settings, stripe and play, nil taking the defaults and the process's own, and the App Store Server
// API.
func NewComputeServerPlanStores(settings *ComputePlanStoreSettings, stripe *ComputeServerStripe, play *ComputePlayStore) *ComputeServerPlanStores {
	if settings == nil {
		settings = DefaultComputePlanStoreSettings()
	}
	if stripe == nil {
		stripe = computeStripeProcess()
	}
	if play == nil {
		play = computePlayStoreProcess()
	}
	return &ComputeServerPlanStores{
		settings: settings, stripe: stripe, play: play,
		appleStatuses: computeAppleSubscriptionStatuses, appleExtend: appleExtendRenewalDate,
	}
}

// See sidecarcontroller.ComputePlanStores (and the file header).
func (self *ComputeServerPlanStores) StopRenewal(ctx context.Context, market sidecarmodel.ComputeMarket, marketRef string) (sidecarmodel.ComputeOtherPlanStop, error) {
	switch market {
	case sidecarmodel.ComputeMarketStripe:
		return sidecarmodel.ComputeOtherPlanStopDone, self.stripe.stopRenewal(ctx, marketRef)
	case sidecarmodel.ComputeMarketGooglePlay:
		return sidecarmodel.ComputeOtherPlanStopDone, self.play.stopRenewal(ctx, marketRef)
	case sidecarmodel.ComputeMarketAppStore:
		return sidecarmodel.ComputeOtherPlanStopHolder, nil
	}
	return 0, fmt.Errorf("compute plan stores: %s sells no plan", market)
}

// See sidecarcontroller.ComputePlanStores (and the file header).
func (self *ComputeServerPlanStores) MoveNextBill(ctx context.Context, move *sidecarcontroller.ComputePlanMove) (*sidecarcontroller.ComputePlanMoveAnswer, error) {
	if move.MarketRef == "" || !move.From.Before(move.To) {
		return nil, errors.New("compute plan stores: a move names its subscription and a later time")
	}
	switch move.Market {
	case sidecarmodel.ComputeMarketStripe:
		return self.stripeMove(ctx, move)
	case sidecarmodel.ComputeMarketGooglePlay:
		return self.playMove(ctx, move)
	case sidecarmodel.ComputeMarketAppStore:
		return self.appleMove(ctx, move)
	}
	return nil, fmt.Errorf("compute plan stores: %s sells no plan", move.Market)
}

// See sidecarcontroller.ComputePlanStores.
func (self *ComputeServerPlanStores) ExtendPro(ctx context.Context, networkId operator.Id, marketRef string, tier sidecar.ComputeTier, end time.Time) error {
	_, err := ComputeTierExtendPro(ctx, self.stripe.deps.TierPro, networkId, tier, marketRef, end)
	return err
}

// Whether a and b are one time within the settings' tolerance.
func (self *ComputeServerPlanStores) same(a time.Time, b time.Time) bool {
	return a.Sub(b).Abs() <= self.settings.TimeTolerance
}

// Turns a Stripe subscription's renewal off (see the file header): one cancelled, gone or off already is no error.
func (self *ComputeServerStripe) stopRenewal(ctx context.Context, subscriptionId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: the other plan %s: %w", subscriptionId, err)
	}
	switch subscription.Status {
	case stripe.SubscriptionStatusCanceled, stripe.SubscriptionStatusIncompleteExpired:
		return nil
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing:
	default:
		// unpaid: no paid day is left to keep, and Stripe would try the payment again
		return self.CancelSubscription(ctx, subscriptionId)
	}
	if subscription.CancelAtPeriodEnd || subscription.CancelAt != 0 {
		return nil
	}
	_, err = client.V1Subscriptions.Update(ctx, subscriptionId, &stripe.SubscriptionUpdateParams{CancelAtPeriodEnd: stripe.Bool(true)})
	if err != nil && !computeStripeGone(err) {
		return fmt.Errorf("compute stripe: the other plan %s's renewal: %w", subscriptionId, err)
	}
	return nil
}

// The paid period a Stripe subscription is in, by its one item.
func computeStripeSubscriptionPeriod(subscription *stripe.Subscription) (time.Time, time.Time, error) {
	if subscription.Items == nil || len(subscription.Items.Data) != 1 || subscription.Items.Data[0] == nil || subscription.Items.Data[0].CurrentPeriodEnd <= 0 {
		return time.Time{}, time.Time{}, fmt.Errorf("compute stripe: the plan %s names no period", subscription.ID)
	}
	item := subscription.Items.Data[0]
	return time.Unix(item.CurrentPeriodStart, 0).UTC(), time.Unix(item.CurrentPeriodEnd, 0).UTC(), nil
}

// MoveNextBill at Stripe (see the file header).
func (self *ComputeServerPlanStores) stripeMove(ctx context.Context, move *sidecarcontroller.ComputePlanMove) (*sidecarcontroller.ComputePlanMoveAnswer, error) {
	client, err := self.stripe.client()
	if err != nil {
		return nil, err
	}
	subscription, err := client.V1Subscriptions.Retrieve(ctx, move.MarketRef, nil)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the plan %s: %w", move.MarketRef, err)
	}
	if subscription.Status != stripe.SubscriptionStatusActive && subscription.Status != stripe.SubscriptionStatusTrialing {
		return nil, fmt.Errorf("compute stripe: the plan %s is %s, and moves no bill", move.MarketRef, subscription.Status)
	}
	start, end, err := computeStripeSubscriptionPeriod(subscription)
	if err != nil {
		return nil, err
	}
	// a period that began when the old one ended is a new bill's
	billed := !start.Before(move.From.Add(-self.settings.TimeTolerance))
	switch {
	case !billed && self.same(end, move.To):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end, Moved: true}, nil
	case billed || !self.same(end, move.From):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end}, nil
	}
	params := &stripe.SubscriptionUpdateParams{
		TrialEnd:          stripe.Int64(move.To.Unix()),
		ProrationBehavior: stripe.String(computeStripeProrationNone),
	}
	params.SetIdempotencyKey(fmt.Sprintf("compute_plan_move_%s_%d_%d", move.MarketRef, move.From.Unix(), move.To.Unix()))
	if _, err := client.V1Subscriptions.Update(ctx, move.MarketRef, params); err != nil {
		return nil, fmt.Errorf("compute stripe: the plan %s's next bill: %w", move.MarketRef, err)
	}
	return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: time.Unix(move.To.Unix(), 0).UTC(), Moved: true}, nil
}

// Whether err is Play's answer that the purchase no longer exists.
func computePlayEnded(err error) bool {
	var statusErr *server.HttpStatusError
	return errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusNotFound || statusErr.StatusCode == http.StatusGone)
}

// Turns a Play subscription's renewal off as its user would (see the file header): one that renews no more, or is gone
// from Play, is no error.
func (self *ComputePlayStore) stopRenewal(ctx context.Context, purchaseToken string) error {
	sub, err := self.subscription(ctx, purchaseToken)
	if computePlayEnded(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute play: the other plan: %w", err)
	}
	if !playSubscriptionRenews(&sub.PlaySubscription) {
		return nil
	}
	_, err = computePlayPostJson[[]byte](self, ctx, computePlaySubscriptionPath(purchaseToken)+":cancel", &playCancelSubscriptionRequest{
		CancellationContext: &playCancellationContext{CancellationType: playCancellationTypeUserStopRenewals},
	}, playApiRawBody)
	if err != nil {
		return fmt.Errorf("compute play: the other plan's renewal: %w", err)
	}
	return nil
}

// A subscription's path under subscriptionsv2.
func computePlaySubscriptionPath(purchaseToken string) string {
	return "purchases/subscriptionsv2/tokens/" + url.PathEscape(purchaseToken)
}

// A POST of requestBody as JSON to path, answered 2xx.
func computePlayPostJson[R any](self *ComputePlayStore, ctx context.Context, path string, requestBody any, responseCallback server.ResponseCallback[R]) (R, error) {
	return server.HttpPostRequireStatusOk(ctx, self.url(path), requestBody, func(header http.Header) { self.api.AuthHeader(ctx, header) }, responseCallback)
}

// subscriptionsv2's defer: the subscription as last read, by its etag, and how much later it bills.
type computePlayDeferRequest struct {
	DeferralContext *computePlayDeferralContext `json:"deferralContext"`
}

type computePlayDeferralContext struct {
	Etag string `json:"etag"`
	// In seconds, as "3600s".
	DeferDuration string `json:"deferDuration"`
}

// The new expiry of each of a deferred subscription's items.
type computePlayDeferResponse struct {
	ItemExpiryTimeDetails []*struct {
		ProductId  string `json:"productId"`
		ExpiryTime string `json:"expiryTime"`
	} `json:"itemExpiryTimeDetails"`
}

// MoveNextBill at Google Play (see the file header).
func (self *ComputeServerPlanStores) playMove(ctx context.Context, move *sidecarcontroller.ComputePlanMove) (*sidecarcontroller.ComputePlanMoveAnswer, error) {
	sub, err := self.play.subscription(ctx, move.MarketRef)
	if err != nil {
		return nil, fmt.Errorf("compute play: the plan: %w", err)
	}
	if len(sub.LineItems) == 0 || sub.LineItems[0] == nil {
		return nil, errors.New("compute play: the plan names no product")
	}
	end, err := sub.LineItems[0].ParseExpiryTime()
	if err != nil {
		return nil, fmt.Errorf("compute play: the plan's expiry: %w", err)
	}
	end = end.UTC()
	wait := max(move.To.Sub(move.From), self.settings.PlayDeferMinTime)
	switch {
	case self.same(end, move.From.Add(wait)):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end, Moved: true}, nil
	case !self.same(end, move.From):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end}, nil
	case !playSubscriptionRenews(&sub.PlaySubscription):
		// Play defers no bill that will not come: Pro lasts as long all the same, by our own record
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: move.To.UTC(), Moved: true}, nil
	case sub.SubscriptionState != computePlayStateActive:
		return nil, fmt.Errorf("compute play: a plan in %s defers no bill", sub.SubscriptionState)
	}
	answer, err := computePlayPostJson(self.play, ctx, computePlaySubscriptionPath(move.MarketRef)+":defer", &computePlayDeferRequest{
		DeferralContext: &computePlayDeferralContext{Etag: sub.Etag, DeferDuration: fmt.Sprintf("%ds", int64(wait/time.Second))},
	}, server.ResponseJsonObject[*computePlayDeferResponse])
	if err != nil {
		return nil, fmt.Errorf("compute play: the plan's next bill: %w", err)
	}
	next := end.Add(wait)
	for _, item := range answer.ItemExpiryTimeDetails {
		if item == nil || item.ProductId != sub.LineItems[0].ProductId {
			continue
		}
		if expiry, err := time.Parse(time.RFC3339, item.ExpiryTime); err == nil {
			next = expiry.UTC()
		}
	}
	return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: next, Moved: true}, nil
}

// Apple's ExtendRenewalDateRequest.
type appleExtendRenewalDateRequest struct {
	ExtendByDays     int64 `json:"extendByDays"`
	ExtendReasonCode int   `json:"extendReasonCode"`
	// The same on every try of one extension.
	RequestIdentifier string `json:"requestIdentifier"`
}

// Apple's ExtendRenewalDateResponse: when the subscription expires now.
type appleExtendRenewalDateResponse struct {
	EffectiveDate         int64  `json:"effectiveDate"`
	OriginalTransactionId string `json:"originalTransactionId"`
	Success               bool   `json:"success"`
}

// Calls the App Store Server API's Extend a Subscription Renewal Date.
func appleExtendRenewalDate(ctx context.Context, originalTransactionId string, sandbox bool, request *appleExtendRenewalDateRequest) (*appleExtendRenewalDateResponse, error) {
	baseUrl := appleAppStoreServerApiBaseUrl
	if sandbox {
		baseUrl = appleAppStoreServerApiSandboxBaseUrl
	}
	return server.HttpPutRequireStatusOk(
		ctx,
		fmt.Sprintf("%s/inApps/v1/subscriptions/extend/%s", baseUrl, url.PathEscape(originalTransactionId)),
		request,
		func(header http.Header) { appleServerApiAuthHeaderFunc(ctx, header) },
		server.ResponseJsonObject[*appleExtendRenewalDateResponse],
	)
}

// The last transaction of the subscription originalTransactionId names, as the App Store holds it: its status, its
// claims and its period. An error where the App Store names none.
func (self *ComputeServerPlanStores) appleSubscription(ctx context.Context, originalTransactionId string) (int, map[string]any, time.Time, time.Time, error) {
	statuses, err := self.appleStatuses(ctx, originalTransactionId)
	if err == nil {
		err = validateAppleSubscriptionStatuses(statuses)
	}
	if err != nil {
		return 0, nil, time.Time{}, time.Time{}, fmt.Errorf("compute apple: the plan: %w", err)
	}
	for _, group := range statuses.Data {
		for _, transaction := range group.LastTransactions {
			if transaction.OriginalTransactionId != originalTransactionId {
				continue
			}
			claims, err := appleDecodeJwsPayload(transaction.SignedTransactionInfo)
			if err != nil {
				return 0, nil, time.Time{}, time.Time{}, fmt.Errorf("compute apple: the plan's transaction: %w", err)
			}
			startMillis, startOk := appleControllerInt64Claim(claims, "purchaseDate")
			endMillis, endOk := appleControllerInt64Claim(claims, "expiresDate")
			if !startOk || !endOk {
				return 0, nil, time.Time{}, time.Time{}, errors.New("compute apple: the plan names no period")
			}
			return transaction.Status, claims, time.UnixMilli(startMillis).UTC(), time.UnixMilli(endMillis).UTC(), nil
		}
	}
	return 0, nil, time.Time{}, time.Time{}, errors.New("compute apple: the App Store names no such plan")
}

// MoveNextBill at the App Store (see the file header).
func (self *ComputeServerPlanStores) appleMove(ctx context.Context, move *sidecarcontroller.ComputePlanMove) (*sidecarcontroller.ComputePlanMoveAnswer, error) {
	if self.settings.AppleExtendMaxDayCount <= 0 {
		return nil, errors.New("compute apple: extensions are off")
	}
	status, claims, start, end, err := self.appleSubscription(ctx, move.MarketRef)
	if err != nil {
		return nil, err
	}
	day := 24 * time.Hour
	dayCount := min(int64((move.To.Sub(move.From)+day-1)/day), self.settings.AppleExtendMaxDayCount)
	to := move.From.Add(time.Duration(dayCount) * day)
	billed := !start.Before(move.From.Add(-self.settings.TimeTolerance))
	switch {
	case !billed && self.same(end, to):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end, Moved: true}, nil
	case billed || !self.same(end, move.From):
		return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: end}, nil
	case status != computeAppleStatusActive:
		return nil, fmt.Errorf("compute apple: a plan in status %d extends no renewal", status)
	}
	environment, _ := appleControllerStringClaim(claims, "environment")
	identifier := sha256.Sum256([]byte(fmt.Sprintf("compute_plan_move/%s/%d/%d", move.MarketRef, move.From.Unix(), dayCount)))
	answer, err := self.appleExtend(ctx, move.MarketRef, environment == appleEnvironmentSandbox, &appleExtendRenewalDateRequest{
		ExtendByDays: dayCount, ExtendReasonCode: computeAppleExtendReasonSatisfaction, RequestIdentifier: hex.EncodeToString(identifier[:]),
	})
	if err != nil {
		return nil, fmt.Errorf("compute apple: the plan's next bill: %w", err)
	}
	if !answer.Success {
		return nil, errors.New("compute apple: the App Store did not extend the plan")
	}
	next := to
	if 0 < answer.EffectiveDate {
		next = time.UnixMilli(answer.EffectiveDate).UTC()
	}
	return &sidecarcontroller.ComputePlanMoveAnswer{NextBillTime: next, Moved: true}, nil
}
