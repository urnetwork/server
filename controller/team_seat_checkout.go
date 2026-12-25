package controller

// The further seats of a Team whose included ones a store bills (DESIGN.md 20.9's Seats on GitHub's model; owner
// decisions 911, 922, 929; PAY-6). Such a Team has no Stripe subscription to add a seat to, so its first further seats
// are sold by a checkout, whose page is the approval: POST /network/team-seat-checkout {seats, ui_mode,
// redirect_on_completion}, an Owner's or a Billing admin's.
//
// The checkout makes a subscription that sells further seats alone, a licensed quantity at team.price_usd.seat, paid by
// the month from its payment. Its metadata carries the network, the Team's mark, so that no path takes it for Pro's,
// and the seats' own, so that none takes it for a second base. Its first paid invoice gives the seats and keeps the
// Team for the period (model.KeepTeamOnSeatsInTx), so the seats keep it where the store's subscription lapses. From
// then on its seats are quoted, approved and removed as any Team's are (team_seat_controller.go).
//
// Two people who check out at once each buy the seats their own page names, and the Team has both: a payment is never
// taken for seats not given. A checkout is refused while a paid one's invoice is still on its way, and one left open is
// answered again or ended before another opens, so a person's second try is no second purchase.

import (
	"context"
	"fmt"
	"strconv"

	"github.com/stripe/stripe-go/v85"
	stripecheckout "github.com/stripe/stripe-go/v85/checkout/session"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The mark of a subscription that sells a Team's further seats alone, beside the Team's own mark, and the seats a
// checkout sells, in the session's metadata.
const (
	stripeMetadataTeamSeatsOnly = "team_seats_only"
	stripeMetadataTeamSeats     = "team_seats"
)

// Whether the metadata is of a subscription, or a checkout, that sells a Team's further seats alone.
func stripeTeamSeatsOnly(metadata map[string]string) bool {
	return stripeTeamMarked(metadata) && metadata[stripeMetadataTeamSeatsOnly] == stripeTeamMark
}

// What a checkout answers while the payment of an earlier one is being confirmed.
const teamSeatConfirmingMessage = "A payment for this team's seats is being confirmed. Read the seats again."

// POST /network/team-seat-checkout's body.
type CheckoutTeamSeatsArgs struct {
	// The further seats to buy, 1 or more.
	Seats int64 `json:"seats"`
	// As POST /network/team-checkout takes them.
	UiMode               string `json:"ui_mode,omitempty"`
	RedirectOnCompletion string `json:"redirect_on_completion,omitempty"`
}

// POST /network/team-seat-checkout. Each refusal is a 200 with `error`, its code a
// TeamSeatErrorCode* or a PurchaseErrorCode*.
func CheckoutTeamSeats(args *CheckoutTeamSeatsArgs, clientSession *session.ClientSession) (*TeamCheckoutResult, error) {
	caller, err := teamSeatPayer(clientSession)
	if err != nil {
		return nil, err
	}
	networkId := caller.NetworkId
	settings := teamSeatSettingsFunc()
	if args.Seats < 1 || settings.Seats.OrderSeatMaxCount < args.Seats {
		return teamCheckoutRefusal(PurchaseErrorCodeInvalidRequest, fmt.Sprintf("Add 1 to %d seats at a time.", settings.Seats.OrderSeatMaxCount))
	}
	uiMode, ok := stripeCheckoutUiMode(args.UiMode)
	if !ok {
		return teamCheckoutRefusal(PurchaseErrorCodeInvalidRequest, "Unknown ui mode.")
	}
	redirectNever, ok := stripeCheckoutRedirectNever(uiMode, args.RedirectOnCompletion)
	if !ok {
		return teamCheckoutRefusal(PurchaseErrorCodeInvalidRequest, "redirect_on_completion \"never\" requires ui_mode \"embedded\".")
	}
	ctx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	if model.GetTeamSeatContract(ctx, networkId, 0) != nil {
		// bought meanwhile: from here on a seat is quoted and approved
		return teamCheckoutRefusal(TeamSeatErrorCodeChanged, teamSeatChangedMessage)
	}
	if !model.TeamStoreLive(ctx, networkId, teamSeatNow()) {
		return teamCheckoutRefusal(TeamSeatErrorCodeNotSold, teamSeatNotSoldMessage)
	}
	if refusal := teamSeatPriceRefusal(ctx); refusal != nil {
		return teamCheckoutRefusal(refusal.Code, refusal.Message)
	}

	metadata := map[string]string{
		stripeMetadataNetworkId:     networkId.String(),
		stripeMetadataTeam:          stripeTeamMark,
		stripeMetadataTeamSeatsOnly: stripeTeamMark,
	}
	params := &stripe.CheckoutSessionParams{}
	if !stripeCheckoutApplyUiMode(params, uiMode, redirectNever, stripeCheckoutUrls()) {
		glog.Errorf("[stripe][team]checkout urls are not configured for ui mode %s\n", uiMode)
		return teamCheckoutRefusal(PurchaseErrorCodeCheckoutUnavailable, "Checkout is not configured.")
	}
	failed := func(what string, err error) (*TeamCheckoutResult, error) {
		glog.Errorf("[stripe][team]seat checkout of network %s: %s: %v\n", networkId, what, computeStripeError(err))
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, teamSeatStripeMessage)
	}
	// a purchase another person of the Team paid, whose invoice has not come yet
	subs, err := stripeSearchNetworkSubscriptions(ctx, networkId)
	if err != nil {
		return failed("could not read the subscriptions", err)
	}
	for _, sub := range subs {
		if stripeTeamSeatsOnly(sub.Metadata) && !stripeSubscriptionTerminal(sub.Status) {
			return teamCheckoutRefusal(TeamSeatErrorCodeBusy, teamSeatConfirmingMessage)
		}
	}
	key := stripeApiToken()
	customerId, err := stripeCustomerIdForSessionWithKey(ctx, clientSession, key)
	if err != nil {
		return failed("could not read the customer", err)
	}
	checkouts := stripecheckout.Client{B: teamSeatStripeBackend(), Key: key}
	history := &stripe.CheckoutSessionListParams{Customer: stripe.String(customerId)}
	history.Context = ctx
	history.AddExpand("data.subscription")
	previousId := ""
	open := []*stripe.CheckoutSession{}
	sessions := checkouts.List(history)
	for sessions.Next() {
		previous := sessions.CheckoutSession()
		if !stripeTeamSeatsOnly(previous.Metadata) || previous.Metadata[stripeMetadataNetworkId] != networkId.String() {
			continue
		}
		if previousId == "" {
			previousId = previous.ID
		}
		switch previous.Status {
		case stripe.CheckoutSessionStatusOpen:
			open = append(open, previous)
		case stripe.CheckoutSessionStatusComplete:
			if previous.Subscription == nil || !stripeSubscriptionTerminal(string(previous.Subscription.Status)) {
				return teamCheckoutRefusal(TeamSeatErrorCodeBusy, teamSeatConfirmingMessage)
			}
		}
	}
	if sessions.Err() != nil {
		return failed("could not read the checkouts", sessions.Err())
	}
	seatCount := strconv.FormatInt(args.Seats, 10)
	answer := func(checkoutSession *stripe.CheckoutSession) (*TeamCheckoutResult, error) {
		result, err := teamCheckoutFromSession(ctx, checkouts, checkoutSession, uiMode, redirectNever)
		if err == nil && result.Error == nil {
			model.AddBillingCheckoutEvent(clientSession, checkoutSession.ID)
		}
		return result, err
	}
	for _, previous := range open {
		if previous.Metadata[stripeMetadataTeamSeats] == seatCount && stripeCheckoutSessionUiMode(previous) == uiMode &&
			(previous.RedirectOnCompletion == stripe.CheckoutSessionRedirectOnCompletionNever) == redirectNever {
			return answer(previous)
		}
		expireParams := &stripe.CheckoutSessionExpireParams{}
		expireParams.Context = ctx
		if _, err := checkouts.Expire(previous.ID, expireParams); err != nil {
			return failed("could not end the open checkout", err)
		}
	}

	params.Context = ctx
	params.Mode = stripe.String(string(stripe.CheckoutSessionModeSubscription))
	params.ExpiresAt = stripe.Int64(teamCheckoutNow().UTC().Add(teamCheckoutSettingsFunc().SessionTimeout).Unix())
	params.Customer = stripe.String(customerId)
	params.LineItems = []*stripe.CheckoutSessionLineItemParams{{
		Price: stripe.String(stripeTeamPrices().Seats), Quantity: stripe.Int64(args.Seats),
	}}
	params.SubscriptionData = &stripe.CheckoutSessionSubscriptionDataParams{
		BillingMode: &stripe.CheckoutSessionSubscriptionDataBillingModeParams{Type: stripeClassicBillingMode().Type},
		Metadata:    metadata,
	}
	// the network is in the metadata alone: a client reference would make this one of the base's checkouts
	params.Metadata = map[string]string{stripeMetadataTeamSeats: seatCount}
	for name, value := range metadata {
		params.Metadata[name] = value
	}
	// one successor to each checkout of the same seats: a lost answer opens no second one
	params.SetIdempotencyKey(fmt.Sprintf("team-seat-checkout/%s/%s/%s/%s/%s/%t", networkId, customerId, previousId, seatCount, uiMode, redirectNever))
	checkoutSession, err := checkouts.New(params)
	if err != nil {
		return failed("could not open a checkout", err)
	}
	glog.Infof("[stripe][team]seat checkout %s opened for network %s\n", checkoutSession.ID, networkId)
	return answer(checkoutSession)
}

// The reconciler's leg for the subscriptions that sell further seats alone: one Stripe shows ended is ended here, and
// a live one's seats are read again. false when the run's budget ran out first.
func reconcileStripeTeamSeatsOnly(run *paymentReconcileRun, pageCount int) (complete bool) {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketStripe
	var after *model.TeamSeatSubscription
	for {
		page := model.ListLiveTeamSeatsOnlyInConn(run.connOwner, ctx, after, pageCount)
		for _, seats := range page {
			run.examine(store)
			if !run.spend(store) {
				return false
			}
			networkId := seats.NetworkId
			fail := func(err error) {
				run.record(store, model.PaymentReconcileActionError, &networkId, seats.SubscriptionId, map[string]any{"error": err.Error(), "leg": "team_seats"})
			}
			sub, err := stripeDunningFetchSubscription(ctx, seats.SubscriptionId, stripeDunningSettingsFunc())
			if err != nil {
				fail(err)
				continue
			}
			if !stripeTeamSeatsOnly(sub.Metadata) || sub.Metadata[stripeMetadataNetworkId] != networkId.String() {
				fail(fmt.Errorf("the seats' subscription metadata differs"))
				continue
			}
			if !stripeSubscriptionTerminal(sub.Status) {
				if !run.dryRun {
					teamSeatReconcileInConn(run.connOwner, ctx, networkId, sub, run.now)
				}
				continue
			}
			details := map[string]any{"subscription_status": sub.Status, "leg": "team_seats"}
			if run.dryRun {
				run.record(store, model.PaymentReconcileActionWouldEnd, &networkId, seats.SubscriptionId, details)
				continue
			}
			ended, err := stripeEndTeamSubscriptionInConn(run.connOwner, ctx, networkId, seats.SubscriptionId, run.now)
			if err != nil {
				fail(err)
				continue
			}
			if ended {
				run.record(store, model.PaymentReconcileActionEnded, &networkId, seats.SubscriptionId, details)
			}
		}
		if len(page) < pageCount {
			return true
		}
		after = page[len(page)-1]
	}
}
