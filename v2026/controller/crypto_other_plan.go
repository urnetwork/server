package controller

// A plan paid with a coin, with gamma or by card while another plan renews
// (owner, 2026-12-22): the payment is always taken and credited, then the server
// turns the other plan's renewal off where it can, and the balance says what
// became of it, for a banner in every app (SubscriptionBalanceResult's
// CryptoOtherPlan, CardOtherPlan and GammaOtherPlan, by what was paid).
//
// The credit schedules TurnOffOtherRenewals (a coin) or TurnOffRenewalsBesidePlan
// (gamma, a card) in its own transaction, so nothing here runs for an invoice nobody
// paid, and nothing here can undo a credit. The task asks each store of the
// network for its other plans (two card plans can both be paid, too:
// cardPlansBesideBought), and turns off:
//
//   - Stripe: a paid plan or a free trial ends with its period
//     (cancel_at_period_end). One whose payment failed is canceled at once, as
//     the customer's own cancel does (stripeSetSubscriptionCancelAtPeriodEnd):
//     its open invoice would still be collected, and its period was never paid.
//     Then that invoice is voided, since its page would still take a payment. One
//     that is paid before that is credited after the plan just bought
//     (stripeCreditInvoicePaidInTx).
//   - Google Play: subscriptionsv2.cancel with USER_REQUESTED_STOP_RENEWALS. The
//     customer keeps what is paid and can restore the plan in Google Play.
//   - Gamma: the account's automatic renewal.
//   - App Store: only the customer can. The App Store Server API has no cancel;
//     the Advanced Commerce API has one, for subscriptions made with it.
//
// Only a Pro subscription of the same network is touched. A data pack, a gift, a
// coin term, a Team month and a family member's copy renew nothing, and are never
// asked about.
//
// A plan that still renews, in the App Store or after a failed attempt, is asked
// about again until it no longer renews. A plan the customer turns back on, or
// buys after the payment, is theirs: it is not turned off for that payment. What
// a check learned travels in its successor's arguments.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// How long the balance says that a renewal was turned off.
const cryptoOtherPlanTurnedOffTtl = 30 * 24 * time.Hour

// How long the balance says that a plan still renews without a new check: more
// than the longest wait between two checks.
const cryptoOtherPlanRenewsTtl = 4 * otherRenewalCheckMax

// The wait before the next check grows with the credit's age: a quarter of it,
// within these bounds. A renewal the server failed to turn off is tried at least
// hourly, since the store may charge at any time.
const otherRenewalCheckMin = 1 * time.Minute
const otherRenewalCheckMax = 6 * time.Hour
const otherRenewalRetryMax = 1 * time.Hour

// A failed attempt is retried this long before the customer is asked to cancel.
const otherRenewalAskAfter = 10 * time.Minute

// A renewal the server can't turn off for this long is recorded for an operator.
const otherRenewalReportAfter = 1 * time.Hour

// The page of ur.io where a card plan is managed.
const stripeManageSubscriptionUrl = "https://ur.io/app/subscription"

// CryptoOtherPlan is the network's other plan that renewed when a plan was
// credited (SubscriptionBalanceResult's CryptoOtherPlan, CardOtherPlan and
// GammaOtherPlan).
type CryptoOtherPlan struct {
	// stripe | apple | google | gamma
	Store string `json:"store"`
	// the other plan is a free trial
	Trial bool `json:"trial"`
	// true: the server turned its renewal off for this payment. false: it still
	// renews, and the customer has to cancel it at ManageUrl
	RenewalOff bool `json:"renewal_off"`
	// when the payment was credited; the same for every answer about it
	CreditTime time.Time `json:"credit_time"`
	// when the other plan's paid time or trial ends, and its next charge while
	// it renews
	EndTime time.Time `json:"end_time"`
	// where the customer manages the other plan
	ManageUrl string `json:"manage_url"`
}

// otherPlan is a plan as its store described it, and what the server did.
type otherPlan struct {
	Store string `json:"store"`
	// the store's handle: a Stripe subscription, an App Store transaction, a
	// Google Play purchase token, "gamma" for the account
	PlanId    string    `json:"plan_id"`
	Trial     bool      `json:"trial"`
	EndTime   time.Time `json:"end_time"`
	ManageUrl string    `json:"manage_url"`
	// the server turned the renewal off
	RenewalOff bool `json:"renewal_off"`
	// the customer turned it on again since: it stays on
	Resumed bool `json:"resumed,omitempty"`
	// the last attempt to turn it off failed
	Failing bool `json:"failing,omitempty"`
	// a card plan that is ended, with an invoice that could not be voided yet
	InvoiceOpen bool `json:"invoice_open,omitempty"`

	// a card plan's: whether it is canceled; the end of the last window that was
	// credited from it and is not over, zero for none; and whether Stripe is
	// retrying its renewal
	over        bool
	creditedEnd time.Time
	retrying    bool
	// what the store says now
	renews bool
	// turns the renewal off; nil when only the customer can
	turnOff func(ctx context.Context) error
}

type TurnOffOtherRenewalsArgs struct {
	NetworkId server.Id `json:"network_id"`
	// when the plan was credited
	CreditTime time.Time `json:"credit_time"`
	// what the check before this one learned
	Plans []*otherPlan `json:"plans,omitempty"`
	// the stores the checks before this one have read. A plan of theirs that is
	// not in Plans was bought, or turned on again, after the credit
	ReadStores []string `json:"read_stores,omitempty"`
}

type TurnOffOtherRenewalsResult struct {
	Plans      []*otherPlan `json:"plans,omitempty"`
	ReadStores []string     `json:"read_stores,omitempty"`
	// a plan still renews, or a store could not be asked: check again after this
	// long; 0 for done
	Again time.Duration `json:"again,omitempty"`
}

// scheduleTurnOffOtherRenewalsInTx runs with the credit of a coin plan, in its
// transaction: one task per credit.
func scheduleTurnOffOtherRenewalsInTx(tx server.PgTx, clientSession *session.ClientSession, networkId server.Id, creditTime time.Time) {
	scheduleTurnOffOtherRenewalsAt(tx, clientSession, &TurnOffOtherRenewalsArgs{
		NetworkId:  networkId,
		CreditTime: creditTime.UTC().Truncate(time.Microsecond),
	}, server.NowUtc())
}

func scheduleTurnOffOtherRenewalsAt(tx server.PgTx, clientSession *session.ClientSession, args *TurnOffOtherRenewalsArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		TurnOffOtherRenewals,
		args,
		clientSession,
		task.RunOnce("turn_off_other_renewals", args.NetworkId, args.CreditTime.UnixMicro()),
		task.RunAt(runAt),
		task.MaxTime(5*time.Minute),
	)
}

// TurnOffRenewalsBesidePlanArgs are TurnOffOtherRenewals' for a plan of a store
// that renews itself.
type TurnOffRenewalsBesidePlanArgs struct {
	TurnOffOtherRenewalsArgs
	// the store the plan was bought in, whose own renewal stays on
	BoughtStore string `json:"bought_store"`
}

// scheduleTurnOffRenewalsBesidePlanInTx is scheduleTurnOffOtherRenewalsInTx for
// a plan of boughtStore. It is a task of its own because a worker of the version
// before it would turn off the plan just bought.
func scheduleTurnOffRenewalsBesidePlanInTx(tx server.PgTx, clientSession *session.ClientSession, networkId server.Id, boughtStore string, creditTime time.Time) {
	scheduleTurnOffRenewalsBesidePlanAt(tx, clientSession, &TurnOffRenewalsBesidePlanArgs{
		TurnOffOtherRenewalsArgs: TurnOffOtherRenewalsArgs{
			NetworkId:  networkId,
			CreditTime: creditTime.UTC().Truncate(time.Microsecond),
		},
		BoughtStore: boughtStore,
	}, server.NowUtc())
}

func scheduleTurnOffRenewalsBesidePlanAt(tx server.PgTx, clientSession *session.ClientSession, args *TurnOffRenewalsBesidePlanArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		TurnOffRenewalsBesidePlan,
		args,
		clientSession,
		task.RunOnce("turn_off_renewals_beside_plan", args.NetworkId, args.BoughtStore, args.CreditTime.UnixMicro()),
		task.RunAt(runAt),
		task.MaxTime(5*time.Minute),
	)
}

// TurnOffOtherRenewals turns off the renewal of the network's other plans after a
// coin plan was credited, and publishes the banner's data. Safe to run again: a
// plan that doesn't renew is left alone.
func TurnOffOtherRenewals(args *TurnOffOtherRenewalsArgs, clientSession *session.ClientSession) (*TurnOffOtherRenewalsResult, error) {
	return turnOffOtherRenewals(clientSession.Ctx, args, "")
}

// TurnOffRenewalsBesidePlan is TurnOffOtherRenewals after a plan of
// args.BoughtStore was credited.
func TurnOffRenewalsBesidePlan(args *TurnOffRenewalsBesidePlanArgs, clientSession *session.ClientSession) (*TurnOffOtherRenewalsResult, error) {
	if args.BoughtStore == model.SubscriptionMarketStripe && len(args.ReadStores) == 0 {
		// the first check after the payment
		stripeCloseProCheckouts(clientSession.Ctx, args.NetworkId, args.CreditTime)
	}
	return turnOffOtherRenewals(clientSession.Ctx, &args.TurnOffOtherRenewalsArgs, args.BoughtStore)
}

// boughtStore is "" for a coin plan.
func turnOffOtherRenewals(ctx context.Context, args *TurnOffOtherRenewalsArgs, boughtStore string) (*TurnOffOtherRenewalsResult, error) {
	networkId := args.NetworkId
	now := server.NowUtc()
	age := now.Sub(args.CreditTime)

	known := map[string]*otherPlan{}
	for _, plan := range args.Plans {
		known[plan.Store+" "+plan.PlanId] = plan
	}
	found, read, unread := readOtherPlans(ctx, networkId, boughtStore)

	result := &TurnOffOtherRenewalsResult{ReadStores: slices.Clone(args.ReadStores)}
	for _, store := range read {
		if !slices.Contains(result.ReadStores, store) {
			result.ReadStores = append(result.ReadStores, store)
		}
	}
	left := false
	failedStores := map[string]bool{}
	for _, plan := range found {
		before := known[plan.Store+" "+plan.PlanId]
		switch {
		case before != nil && before.RenewalOff && !before.InvoiceOpen:
			if plan.renews && !before.Resumed {
				before.Resumed = true
				otherPlanRenewalChanged(ctx, networkId, plan.Store, plan.PlanId, true)
			}
			result.Plans = append(result.Plans, before)
			continue
		case !plan.renews && (before == nil || !before.InvoiceOpen && !(before.Failing && plan.over)):
			// over, or canceled by the customer. A card plan that is over since
			// an attempt that failed may still have an invoice to void
			continue
		case plan.turnOff == nil:
			left = true
			if before == nil {
				cryptoPayOtherRenewals.WithLabelValues(plan.Store, "left_to_customer").Inc()
			}
		case before == nil && slices.Contains(args.ReadStores, plan.Store):
			// bought, or turned on again, since the payment
			continue
		default:
			// a card plan that fails takes several calls
			turnOffCtx, cancel := context.WithTimeout(ctx, 3*subscriptionStoreLookupTimeout)
			err := plan.turnOff(turnOffCtx)
			cancel()
			if err != nil {
				glog.Infof("[cryptopay]could not turn off the %s renewal of network %s: %s\n", plan.Store, networkId, err)
				cryptoPayOtherRenewals.WithLabelValues(plan.Store, "failed").Inc()
				plan.InvoiceOpen = errors.Is(err, errStripeInvoiceNotVoided)
				plan.RenewalOff = plan.InvoiceOpen
				plan.Failing = !plan.InvoiceOpen
				failedStores[plan.Store] = true
			} else {
				glog.Infof("[cryptopay]turned off the %s renewal of network %s after a payment for another plan\n", plan.Store, networkId)
				cryptoPayOtherRenewals.WithLabelValues(plan.Store, "turned_off").Inc()
				plan.RenewalOff = true
			}
		}
		result.Plans = append(result.Plans, plan)
	}
	for store, err := range unread {
		glog.Infof("[cryptopay]could not read the %s plans of network %s: %s\n", store, networkId, err)
		cryptoPayOtherRenewals.WithLabelValues(store, "failed").Inc()
		failedStores[store] = true
		// the last known answer stands
		for _, plan := range args.Plans {
			if plan.Store == store && !containsOtherPlan(result.Plans, plan) {
				result.Plans = append(result.Plans, plan)
			}
		}
	}

	publishOtherPlan(ctx, networkId, boughtStore, otherPlanToShow(result.Plans, args.CreditTime, age))

	if otherRenewalReportAfter <= age {
		for store := range failedStores {
			reportRenewalLeftOn(ctx, networkId, store, args.CreditTime)
		}
	}

	// a plan that is over, or whose payment left the chain, ends the checks
	if (left || 0 < len(failedStores)) && boughtPlanRuns(ctx, networkId, boughtStore, now) {
		longest := otherRenewalCheckMax
		if 0 < len(failedStores) {
			longest = otherRenewalRetryMax
		}
		result.Again = min(max(age/4, otherRenewalCheckMin), longest)
	}
	return result, nil
}

// reportRenewalLeftOn records for an operator, once per day and store, that the
// store may charge for days another payment pays for. It raises when it can't:
// the task runs again.
func reportRenewalLeftOn(ctx context.Context, networkId server.Id, store string, creditTime time.Time) {
	_, err := model.AddPaymentReconciliationEventOnce(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     store,
		NetworkId: &networkId,
		Action:    model.PaymentReconcileActionOtherRenewalLeftOn,
		// the day only: an invoice that is unlinked keeps no more
		Evidence: fmt.Sprintf("%s/%s", networkId, creditTime.UTC().Format(time.DateOnly)),
	})
	server.Raise(err)
}

// TurnOffOtherRenewalsPost schedules the next check.
func TurnOffOtherRenewalsPost(
	args *TurnOffOtherRenewalsArgs,
	result *TurnOffOtherRenewalsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if 0 < result.Again {
		scheduleTurnOffOtherRenewalsAt(tx, clientSession, args.next(result), server.NowUtc().Add(result.Again))
	}
	return nil
}

// TurnOffRenewalsBesidePlanPost schedules the next check.
func TurnOffRenewalsBesidePlanPost(
	args *TurnOffRenewalsBesidePlanArgs,
	result *TurnOffOtherRenewalsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if 0 < result.Again {
		scheduleTurnOffRenewalsBesidePlanAt(tx, clientSession, &TurnOffRenewalsBesidePlanArgs{
			TurnOffOtherRenewalsArgs: *args.next(result),
			BoughtStore:              args.BoughtStore,
		}, server.NowUtc().Add(result.Again))
	}
	return nil
}

// The arguments of the check after the one that had self and answered result.
func (self *TurnOffOtherRenewalsArgs) next(result *TurnOffOtherRenewalsResult) *TurnOffOtherRenewalsArgs {
	return &TurnOffOtherRenewalsArgs{
		NetworkId:  self.NetworkId,
		CreditTime: self.CreditTime,
		Plans:      result.Plans,
		ReadStores: result.ReadStores,
	}
}

// Whether a plan the network bought in the store runs at now, or waits for its
// start; "" for a coin plan.
func boughtPlanRuns(ctx context.Context, networkId server.Id, boughtStore string, now time.Time) bool {
	markets := []string{boughtStore}
	if boughtStore == "" {
		markets = model.SubscriptionOneTimeCryptoMarkets
	}
	_, _, _, ok := model.GetLatestOneTimeSubscriptionRenewal(ctx, networkId, markets, now)
	return ok
}

func containsOtherPlan(plans []*otherPlan, plan *otherPlan) bool {
	for _, other := range plans {
		if other.Store == plan.Store && other.PlanId == plan.PlanId {
			return true
		}
	}
	return false
}

// The plan the banner names: one that still renews before one that was turned
// off, the one that charges next first. nil for none. A failed attempt is
// retried for a while before the customer is asked to cancel.
func otherPlanToShow(plans []*otherPlan, creditTime time.Time, age time.Duration) *publishedOtherPlan {
	var show *otherPlan
	for _, plan := range plans {
		if plan.Resumed || !plan.RenewalOff && plan.Failing && age < otherRenewalAskAfter {
			continue
		}
		if show == nil ||
			show.RenewalOff && !plan.RenewalOff ||
			show.RenewalOff == plan.RenewalOff && plan.EndTime.Before(show.EndTime) {
			show = plan
		}
	}
	if show == nil {
		return nil
	}
	return &publishedOtherPlan{
		CryptoOtherPlan: CryptoOtherPlan{
			Store:      show.Store,
			Trial:      show.Trial,
			RenewalOff: show.RenewalOff,
			CreditTime: creditTime,
			EndTime:    show.EndTime,
			ManageUrl:  show.ManageUrl,
		},
		PlanId: show.PlanId,
	}
}

// ----- the stores -----

// readOtherPlans asks every store that has a recurring Pro plan of the network on
// file, one that waits for its start included. The plan bought in boughtStore is
// left out. The stores that answered are in read, one that can't be asked is in
// unread, by their names.
func readOtherPlans(ctx context.Context, networkId server.Id, boughtStore string) (plans []*otherPlan, read []string, unread map[string]error) {
	unread = map[string]error{}
	now := server.NowUtc()
	renewals := map[model.SubscriptionMarket][]*model.ActiveSubscriptionRenewal{}
	for _, renewal := range model.GetOpenSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter, now) {
		renewals[renewal.Market] = append(renewals[renewal.Market], renewal)
	}
	for _, market := range []model.SubscriptionMarket{model.SubscriptionMarketStripe, model.SubscriptionMarketGoogle, model.SubscriptionMarketApple} {
		// a failed renewal is retried after the last paid window ended; a card
		// plan's is, too, beside the one just bought
		if market != model.SubscriptionMarketStripe && 0 < len(renewals[market]) {
			continue
		}
		if ended := model.GetLastEndedSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, market, now); ended != nil {
			renewals[market] = append(renewals[market], ended)
		}
	}
	for _, store := range []struct {
		name string
		read func(context.Context, server.Id, []*model.ActiveSubscriptionRenewal) ([]*otherPlan, error)
	}{
		{model.SubscriptionMarketStripe, stripeOtherPlans},
		{model.SubscriptionMarketGoogle, playOtherPlans},
		{model.SubscriptionMarketGamma, gammaOtherPlans},
		{model.SubscriptionMarketApple, appleOtherPlans},
	} {
		if store.name == boughtStore && boughtStore != model.SubscriptionMarketStripe {
			// the account has one plan there
			continue
		}
		storePlans, err := store.read(ctx, networkId, renewals[store.name])
		if store.name == boughtStore {
			storePlans = cardPlansBesideBought(storePlans)
		}
		if err != nil {
			unread[store.name] = err
		} else {
			read = append(read, store.name)
		}
		for _, plan := range storePlans {
			plan.Store = store.name
			if !containsOtherPlan(plans, plan) {
				plans = append(plans, plan)
			}
		}
	}
	return plans, read, unread
}

// cardPlansBesideBought is the card plans to turn off after another one was
// credited. The one credited last goes on: its days start after all the others, so
// its window ends last and its next charge comes after every paid day. Two that were
// paid together agree on it, whichever check runs first. A failed renewal that was
// paid after another plan was gives way to that plan (renewal.PlanEndTime). One that is
// not credited yet is left to its own credit, unless it is an old one whose renewal
// failed, or one that is over, which may still have an invoice to void.
func cardPlansBesideBought(plans []*otherPlan) []*otherPlan {
	var bought *otherPlan
	for _, plan := range plans {
		if !plan.creditedEnd.IsZero() && (bought == nil || bought.creditedEnd.Before(plan.creditedEnd)) {
			bought = plan
		}
	}
	return slices.DeleteFunc(plans, func(plan *otherPlan) bool {
		return bought == nil || plan.PlanId == bought.PlanId || plan.creditedEnd.IsZero() && !plan.retrying && !plan.over
	})
}

// The network's Pro subscriptions at Stripe: those of its customer, and those
// behind its windows, since a web checkout makes a customer of its own.
func stripeOtherPlans(ctx context.Context, networkId server.Id, renewals []*model.ActiveSubscriptionRenewal) ([]*otherPlan, error) {
	subs := []*stripeCustomerSubscription{}
	var readErr error
	if customerId := model.GetStripeCustomerIdForNetwork(ctx, networkId); customerId != "" {
		lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
		customerSubs, err := stripeListCustomerSubscriptions(lookupCtx, customerId)
		cancel()
		if err != nil {
			readErr = err
		}
		subs = append(subs, customerSubs...)
	}
	creditedEnds := map[string]time.Time{}
	for _, renewal := range renewals {
		if renewal.TransactionId == "" {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
		sub, err := stripeSubscriptionFromInvoice(lookupCtx, renewal.TransactionId)
		cancel()
		if stripeInvoiceBillsNoSubscription(err) {
			continue
		}
		if err != nil {
			readErr = err
			continue
		}
		subs = append(subs, sub)
		if creditedEnds[sub.Id].Before(renewal.PlanEndTime) && server.NowUtc().Before(renewal.EndTime) {
			creditedEnds[sub.Id] = renewal.PlanEndTime
		}
	}

	plans := []*otherPlan{}
	for _, sub := range subs {
		if !stripeSubscriptionIsProOf(sub, networkId) {
			continue
		}
		plan := &otherPlan{
			PlanId:    sub.Id,
			Trial:     sub.Status == "trialing" && stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) == "",
			ManageUrl: stripeManageSubscriptionUrl,
			renews:    stripeSubscriptionRenews(sub),
			turnOff: func(ctx context.Context) error {
				return stripeTurnOffRenewal(ctx, networkId, sub)
			},
			over:        sub.Status == stripeSubscriptionStatusCanceled,
			creditedEnd: creditedEnds[sub.Id],
			retrying:    sub.Status == stripeSubscriptionStatusPastDue,
		}
		if end := sub.periodEnd(); end != nil {
			plan.EndTime = *end
		}
		plans = append(plans, plan)
	}
	return plans, readErr
}

// Whether the subscription is a Pro plan of the network: not one made for another
// network, and not a product stripe.yml sells as something else.
func stripeSubscriptionIsProOf(sub *stripeCustomerSubscription, networkId server.Id) bool {
	if of := sub.Metadata[stripeMetadataNetworkId]; of != "" && of != networkId.String() {
		return false
	}
	for _, item := range sub.Items.Data {
		if sku, ok := stripeSkusFunc()[stripeIdFromRaw(item.Price.Product)]; ok && !sku.Supporter {
			return false
		}
	}
	return true
}

// Whether Stripe will charge the subscription again: live or being retried, and
// not canceled for the end of its period. A payment sheet the customer left
// without a card, or whose card was refused, never charges.
func stripeSubscriptionRenews(sub *stripeCustomerSubscription) bool {
	if sub.Status == stripeSubscriptionStatusPastDue {
		// canceled for the period's end or not, its open invoice is collected
		return true
	}
	if !stripeSubscriptionBilling(sub.Status) || sub.endsWithPeriod() {
		return false
	}
	return sub.Metadata[stripeMetadataPaymentSheet] != stripePaymentSheetPending ||
		stripeIdFromRaw(sub.DefaultPaymentMethod) != "" && !stripeCardCheckRefusedStamp(sub.Metadata[stripeMetadataCardCheck])
}

// Whether the subscription is canceled for the end of its period, or for a date
// within it.
func (self *stripeCustomerSubscription) endsWithPeriod() bool {
	end := self.periodEnd()
	return self.CancelAtPeriodEnd || self.CancelAt != 0 && end != nil && self.CancelAt <= end.Unix()
}

// stripeTurnOffRenewal's error for a plan that is ended, with an invoice that a
// customer can still pay. Its next run voids that one.
var errStripeInvoiceNotVoided = errors.New("an unpaid invoice of an ended subscription is not voided")

func stripeTurnOffRenewal(ctx context.Context, networkId server.Id, sub *stripeCustomerSubscription) error {
	switch sub.Status {
	case stripeSubscriptionStatusCanceled:
		return stripeVoidUnpaidInvoices(ctx, sub.Id)
	case stripeSubscriptionStatusPastDue:
		if _, err := stripeCancelSubscriptionNow(ctx, sub.Id); err != nil {
			return err
		}
	default:
		updated, err := stripeSetCancelAtPeriodEnd(ctx, sub.Id, true)
		if err != nil {
			return err
		}
		if updated == nil || !updated.CancelAtPeriodEnd {
			return fmt.Errorf("Stripe did not confirm the end of subscription %s", sub.Id)
		}
	}
	model.RecordAccountChange(ctx, networkId, model.AccountChangeTrail{
		Change:    model.AccountChangeSubscriptionCanceled,
		SubjectId: sub.Id,
	})
	clearSubscriptionDetailsCached(ctx, networkId)
	if sub.Status == stripeSubscriptionStatusPastDue {
		return stripeVoidUnpaidInvoices(ctx, sub.Id)
	}
	return nil
}

// stripeVoidUnpaidInvoices voids the invoices of an ended subscription that a
// customer could still pay on Stripe's page. Stripe collects none of them any more.
func stripeVoidUnpaidInvoices(ctx context.Context, subscriptionId string) error {
	invoices, err := stripeListSubscriptionInvoices(ctx, subscriptionId)
	if err != nil {
		return fmt.Errorf("%w: %w", errStripeInvoiceNotVoided, err)
	}
	for _, invoice := range invoices {
		if invoice.Status != "open" && invoice.Status != "uncollectible" {
			continue
		}
		voided, err := stripeClient().Invoices.VoidInvoice(invoice.Id, &stripe.InvoiceVoidInvoiceParams{Params: stripe.Params{Context: ctx}})
		if err != nil {
			return fmt.Errorf("%w: invoice %s: %w", errStripeInvoiceNotVoided, invoice.Id, err)
		}
		if voided.Status != stripe.InvoiceStatusVoid {
			return fmt.Errorf("%w: Stripe did not confirm it for invoice %s", errStripeInvoiceNotVoided, invoice.Id)
		}
	}
	return nil
}

// Whether the error of stripeSubscriptionFromInvoice is Stripe's answer that no
// subscription stands behind the invoice, and not a failed read.
func stripeInvoiceBillsNoSubscription(err error) bool {
	var statusErr *server.HttpStatusError
	return errors.Is(err, errStripeInvoiceNoSubscription) ||
		errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

func playOtherPlans(ctx context.Context, networkId server.Id, renewals []*model.ActiveSubscriptionRenewal) ([]*otherPlan, error) {
	plans := []*otherPlan{}
	seen := map[string]bool{"": true}
	var readErr error
	for _, renewal := range renewals {
		purchaseToken := renewal.PurchaseToken
		if seen[purchaseToken] {
			continue
		}
		seen[purchaseToken] = true
		lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
		sub, err := playGetSubscription(lookupCtx, playPackageNameFunc(), purchaseToken)
		cancel()
		var statusErr *server.HttpStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusGone {
			continue
		}
		if err != nil {
			readErr = err
			continue
		}
		state := playSubscriptionState(sub)
		plan := &otherPlan{
			PlanId:    purchaseToken,
			Trial:     state.Trial != nil,
			ManageUrl: playSubscriptionManageUrl(playPackageNameFunc(), state.ProductId),
			renews:    playSubscriptionRenews(sub),
			turnOff: func(ctx context.Context) error {
				if err := playCancelSubscription(ctx, purchaseToken, playCancellationTypeUserStopRenewals); err != nil {
					return err
				}
				clearSubscriptionDetailsCached(ctx, networkId)
				return nil
			},
		}
		if plan.ManageUrl == "" {
			plan.ManageUrl = googleManageSubscriptionsUrl
		}
		if state.EndTime != nil {
			plan.EndTime = *state.EndTime
		}
		plans = append(plans, plan)
	}
	return plans, readErr
}

func gammaOtherPlans(ctx context.Context, networkId server.Id, renewals []*model.ActiveSubscriptionRenewal) ([]*otherPlan, error) {
	account := model.GetGammaAccount(ctx, networkId)
	if account == nil || len(renewals) == 0 {
		return nil, nil
	}
	return []*otherPlan{{
		PlanId:    model.SubscriptionMarketGamma,
		EndTime:   renewals[0].EndTime.Add(-manualPaymentGracePeriod),
		ManageUrl: gammaManageUrl,
		renews:    gammaAccountRenews(account),
		turnOff: func(ctx context.Context) error {
			off := false
			model.SetGammaAccountSettings(ctx, networkId, &model.GammaAccountSettings{AutoRenew: &off}, server.NowUtc())
			clearSubscriptionDetailsCached(ctx, networkId)
			return nil
		},
	}}, nil
}

// An App Store subscription can only be canceled by the customer. One whose
// renewal the App Store left out counts as renewing, and so does one whose failed
// renewal the App Store tries again.
func appleOtherPlans(ctx context.Context, networkId server.Id, renewals []*model.ActiveSubscriptionRenewal) ([]*otherPlan, error) {
	plans := []*otherPlan{}
	var readErr error
	for _, renewal := range renewals {
		state, err := lookupSubscriptionStoreState(ctx, model.SubscriptionMarketApple, renewal, "", &subscriptionStoreLookups)
		if appleTransactionIdNotFound(err) {
			continue
		}
		if err == nil && state == nil {
			err = errors.New("the App Store named no state")
		}
		if err != nil {
			readErr = err
			continue
		}
		plan := &otherPlan{
			PlanId:    renewal.TransactionId,
			Trial:     state.Trial != nil,
			EndTime:   renewal.EndTime,
			ManageUrl: appleManageSubscriptionsUrl,
			renews:    state.AutoRenew == nil || *state.AutoRenew || state.BillingRetry,
		}
		if state.EndTime != nil {
			plan.EndTime = *state.EndTime
		}
		plans = append(plans, plan)
	}
	return plans, readErr
}

// ----- the balance's answer -----

// What is stored for the balance's answer.
type publishedOtherPlan struct {
	CryptoOtherPlan
	// otherPlan.PlanId, not part of the answer; "" from a version without it
	PlanId string `json:"plan_id,omitempty"`
}

// What was paid for has an answer of its own: the apps name it. boughtStore is ""
// for a coin plan.
func otherPlanKey(networkId server.Id, boughtStore string) string {
	switch boughtStore {
	case model.SubscriptionMarketStripe:
		return fmt.Sprintf("card_other_plan:%s", networkId)
	case model.SubscriptionMarketGamma:
		return fmt.Sprintf("gamma_other_plan:%s", networkId)
	default:
		return fmt.Sprintf("crypto_other_plan:%s", networkId)
	}
}

// publishOtherPlan sets what the balance says. nil takes back a plan that
// renewed, and leaves an earlier "turned off" to its own end.
func publishOtherPlan(ctx context.Context, networkId server.Id, boughtStore string, plan *publishedOtherPlan) {
	if plan == nil {
		if published := getOtherPlan(ctx, networkId, boughtStore); published != nil && !published.RenewalOff {
			clearOtherPlan(ctx, networkId, boughtStore)
		}
		return
	}
	ttl := cryptoOtherPlanRenewsTtl
	if plan.RenewalOff {
		ttl = plan.CreditTime.Add(cryptoOtherPlanTurnedOffTtl).Sub(server.NowUtc())
		if ttl <= 0 {
			clearOtherPlan(ctx, networkId, boughtStore)
			return
		}
	}
	value, err := json.Marshal(plan)
	server.Raise(err)
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(ctx, otherPlanKey(networkId, boughtStore), value, ttl).Err())
	})
}

func clearOtherPlan(ctx context.Context, networkId server.Id, boughtStore string) {
	server.Redis(ctx, func(r server.RedisClient) {
		r.Del(ctx, otherPlanKey(networkId, boughtStore))
	})
}

// shownOtherPlan is getOtherPlan while the plan that was paid runs or waits.
func shownOtherPlan(ctx context.Context, networkId server.Id, boughtStore string, now time.Time) *CryptoOtherPlan {
	plan := getOtherPlan(ctx, networkId, boughtStore)
	if plan == nil || !boughtPlanRuns(ctx, networkId, boughtStore, now) || boughtCardPlanFails(ctx, networkId, boughtStore, plan) {
		return nil
	}
	return &plan.CryptoOtherPlan
}

// Whether a payment of the card plan that goes on fails while the banner names
// another card plan. The balance then says only that (payment_past_due): apps hide
// a failed payment for as long as another card plan is named.
func boughtCardPlanFails(ctx context.Context, networkId server.Id, boughtStore string, plan *publishedOtherPlan) bool {
	if boughtStore != model.SubscriptionMarketStripe || plan.Store != boughtStore {
		return false
	}
	failure := model.GetOpenStripeInvoicePaymentFailure(ctx, networkId, stripeDunningNow().Add(-stripeDunningSettingsFunc().PastDueNoticeMaxAge))
	return failure != nil && failure.SubscriptionId != plan.PlanId
}

// getOtherPlan is what was published, nil for nothing.
func getOtherPlan(ctx context.Context, networkId server.Id, boughtStore string) (plan *publishedOtherPlan) {
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, otherPlanKey(networkId, boughtStore)).Bytes()
		if err != nil {
			return
		}
		published := &publishedOtherPlan{}
		if json.Unmarshal(value, published) == nil {
			plan = published
		}
	})
	return
}

// otherPlanRenewalChanged takes the banner back at once when a store, or the
// customer's own switch, says what it no longer says: a plan the customer had to
// cancel is canceled, or one that was turned off renews again. planId is
// otherPlan.PlanId, for a card plan: another one of the network says nothing about
// the banner's. "" for a store with one plan.
func otherPlanRenewalChanged(ctx context.Context, networkId server.Id, store string, planId string, renews bool) {
	for _, boughtStore := range []string{"", model.SubscriptionMarketStripe, model.SubscriptionMarketGamma} {
		plan := getOtherPlan(ctx, networkId, boughtStore)
		if plan == nil || plan.Store != store || plan.RenewalOff != renews {
			continue
		}
		if planId != "" && plan.PlanId != "" && plan.PlanId != planId {
			continue
		}
		clearOtherPlan(ctx, networkId, boughtStore)
	}
}

// otherPlanStripeUpdated is otherPlanRenewalChanged for Stripe's
// customer.subscription.updated: the billing portal changes a card plan without
// this server.
func otherPlanStripeUpdated(object json.RawMessage, clientSession *session.ClientSession) {
	sub := &stripeCustomerSubscription{}
	if err := json.Unmarshal(object, sub); err != nil {
		glog.Warningf("[stripe]could not parse an updated subscription: %s\n", err)
		return
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		// another product's subscription in the account
		return
	}
	otherPlanRenewalChanged(clientSession.Ctx, networkId, model.SubscriptionMarketStripe, sub.Id, stripeSubscriptionRenews(sub))
}
