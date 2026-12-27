package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/stripe/stripe-go/v85"
	stripeclient "github.com/stripe/stripe-go/v85/client"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// POST /network/team-checkout: a team network buys the team tier (QUOTA-M6-02; DESIGN.md 20.5's
// Becoming Team, 20.9's Post-paid and its anchor row; R-QUOTA-1, R-QUOTA-6, D-QUOTA-8).
//
// One Stripe subscription per Team network, bought by the month or by the year (owner decisions 911,
// 922, 930), with one item per price:
//
//	seats             the first price: team.included_seats seats together, once. No item in a Team
//	                  whose first seats a store bills: Stripe then sells it further seats alone
//	seat              each further seat, its quantity the seats bought past those
//	transfer overage  metered (sum), a GiB at overage_usd.transfer_tib / 1024, by the month alone:
//	                  a Team paid by the year stops at its pool. No item while pro.yml holds no
//	                  price, so that overage is withheld (D-QUOTA-2)
//
// Storage is drawn from compute credits, and seats are never metered: they are bought up front and
// kept until removed (team_seats_controller.go).
//
// Stripe holds only the price ids, in config/<env>/stripe.yml's team_prices, never vault; the
// amounts are pro.yml's, and checkout reads each price back from Stripe and refuses one whose
// amount differs. An env with no team_prices refuses checkout and boots.
//
// The session expires an hour after it is made. By the month it anchors the billing cycle at the
// first 00:00:00 UTC after that (the pinned SDK's Checkout takes a timestamp, not
// billing_cycle_anchor_config), so every period after the first starts at 00:00:00 UTC and no UTC
// day, which is what the meter counts, spans two periods. The first period runs from the payment to
// the anchor. A year has no meter, so it starts with its payment. The subscription
// carries the network and the team mark in its metadata: a renewal invoice names no checkout
// session, so without the network a renewal resolves to no network, and without the mark the
// invoice would be credited as Pro's (team_stripe_events.go).
//
// Checkout opens only once this process has read the escrow_draw_order gate on for its reread
// (model.EscrowDrawOrderOpenForCredit), since the first invoice writes a team_credit line that
// every draw site must already order last (D-QUOTA-9). Invoicing above 25 seats is Later: such a
// team is granted by hand with market manual, and no route sells it.
//
// A network that converted into a team in place may still hold a Pro subscription (§20.5's
// Becoming Team; owner decisions 831, 854): its unused time is credited to the Team plan, each
// market's credit its track's. Stripe's is here. Checkout sells the Team subscription beside a Pro
// subscription Stripe still bills for the network, naming it in the Team subscription's metadata
// (stripeMetadataTeamProCredit), and the Team's first paid invoice ends it, Stripe crediting the
// period it has left to the customer's balance, which the Team's next invoice takes
// (stripeCreditTeamProSubscription), so an abandoned checkout leaves Pro as it was and the credit
// lands once, with the one cancellation. A Pro bought in a store, or paid once by crypto, is
// credited by team_pro_credit.go; one that Gamma renews from its deposit keeps Pro's refusal, which
// says how to turn that off.

// The price ids of the Team subscription's items, config/<env>/stripe.yml's team_prices:
//
//	team_prices:
//	  seats_month: price_...        # the first seats together
//	  seats_year: price_...
//	  seat_month: price_...         # each further seat
//	  seat_year: price_...
//	  transfer_overage: price_...
//	  base: price_...               # only where Teams were sold before the seats
//	  seats: price_...
type StripeTeamPrices struct {
	SeatsMonth      string `yaml:"seats_month"`
	SeatsYear       string `yaml:"seats_year"`
	SeatMonth       string `yaml:"seat_month"`
	SeatYear        string `yaml:"seat_year"`
	TransferOverage string `yaml:"transfer_overage"`
	// what a Team was sold with before its seats were bought up front: read on its invoices,
	// never sold again
	Base           string `yaml:"base"`
	Seats          string `yaml:"seats"`
	StorageOverage string `yaml:"storage_overage"`
}

// Whether priceId is a Team's first price: the one whose line dates the period an invoice buys,
// unless Stripe bills further seats alone.
func (self *StripeTeamPrices) base(priceId string) bool {
	return priceId != "" && (priceId == self.SeatsMonth || priceId == self.SeatsYear || priceId == self.Base)
}

// Whether priceId is a further seat's.
func (self *StripeTeamPrices) seat(priceId string) bool {
	return priceId != "" && (priceId == self.SeatMonth || priceId == self.SeatYear)
}

// Whether priceId bills by the year.
func (self *StripeTeamPrices) year(priceId string) bool {
	return priceId != "" && (priceId == self.SeatsYear || priceId == self.SeatYear)
}

// Whether priceId is any Team price.
func (self *StripeTeamPrices) any(priceId string) bool {
	return self.base(priceId) || self.seat(priceId) ||
		priceId != "" && (priceId == self.TransferOverage || priceId == self.Seats || priceId == self.StorageOverage)
}

// Optional, as stripeSubscriptionPrices is: an env with no config stripe.yml, or one with no
// team_prices, has no prices, and checkout refuses.
var stripeTeamPrices = sync.OnceValue(func() StripeTeamPrices {
	var c struct {
		TeamPrices StripeTeamPrices `yaml:"team_prices"`
	}
	if resource, err := server.Config.SimpleResource("stripe.yml"); err == nil {
		resource.UnmarshalYaml(&c)
	}
	return c.TeamPrices
})

// The mark of a Team subscription in its Stripe metadata, beside network_id.
const stripeMetadataTeam = "team"
const stripeTeamMark = "1"

// The Pro subscription a Team subscription credits, by id, in the Team subscription's metadata.
const stripeMetadataTeamProCredit = "pro_credit_subscription"

// Whether the metadata is a Team subscription's.
func stripeTeamMarked(metadata map[string]string) bool {
	return metadata[stripeMetadataTeam] == stripeTeamMark
}

// Whether a checkout sold a Team: it has the mark TeamCheckout gives its sessions, and the
// subscription whose invoices credit it. A marked one with no subscription has nothing that would
// credit it, so it is no Team's here, and its unknown products fail its fulfilment.
func stripeTeamCheckout(checkoutComplete *StripeEventCheckoutCompleteObject) bool {
	return stripeTeamMarked(checkoutComplete.Metadata) && checkoutComplete.Subscription != ""
}

// The items of a Team subscription.
type stripeTeamItem string

const (
	stripeTeamItemSeats           stripeTeamItem = "seats"
	stripeTeamItemSeat            stripeTeamItem = "seat"
	stripeTeamItemTransferOverage stripeTeamItem = "transfer_overage"
)

// Tunables of Team checkout.
type TeamCheckoutSettings struct {
	// How long a Checkout session stays open (expires_at). The anchor is the first 00:00:00 UTC
	// after it, so the subscription always starts before its anchor. Stripe takes 30 minutes to
	// 24 hours.
	SessionTimeout time.Duration
	// Bounds the Stripe reads and the session's creation.
	StripeTimeout time.Duration
}

func DefaultTeamCheckoutSettings() *TeamCheckoutSettings {
	return &TeamCheckoutSettings{
		SessionTimeout: 1 * time.Hour,
		StripeTimeout:  15 * time.Second,
	}
}

// The settings and the clock Team checkout runs with. Replaceable only by tests.
var teamCheckoutSettingsFunc = DefaultTeamCheckoutSettings
var teamCheckoutNow = server.NowUtc

// The terms a Team is sold for.
const (
	TeamTermMonth = "month"
	TeamTermYear  = "year"
)

// What an open checkout sells, in the session's metadata, so one for other terms is replaced.
const stripeMetadataTeamTerm = "team_term"
const stripeMetadataTeamSeats = "team_seats"

type TeamCheckoutArgs struct {
	// TeamTermMonth (default) or TeamTermYear
	Term string `json:"term,omitempty"`
	// the seats the team is to have in all, those a store bills among them; none reads as the
	// first price's, or one more than the store's
	Seats int64 `json:"seats,omitempty"`
	// "hosted" (default) or "embedded", as POST /stripe/create-checkout-session takes them
	UiMode string `json:"ui_mode,omitempty"`
	// "never" keeps an embedded checkout inline
	RedirectOnCompletion string `json:"redirect_on_completion,omitempty"`
}

// Why team-checkout refused, beside the PurchaseErrorCode* it shares with Pro's checkout.
const (
	// the network is not one POST /network/team-create made
	TeamCheckoutErrorCodeNotTeam = "not_team"
	// fewer seats than the first price has, or than the members who take one: min_seats says how
	// many it takes
	TeamCheckoutErrorCodeSeatsTooFew = "seats_too_few"
	// more seats than one team can buy itself
	TeamCheckoutErrorCodeSeatsTooMany = "seats_too_many"
	// the network's own devices hold its log, which a team needs here (model.NetworkPlanSaleCheck)
	TeamCheckoutErrorCodeOwnStorage = model.NetworkPlanSaleRefusalOwnStorage
)

type TeamCheckoutError struct {
	// TeamCheckoutErrorCodeNotTeam or a PurchaseErrorCode*
	Code    string `json:"code"`
	Message string `json:"message"`
	// the least seats the team can buy, with TeamCheckoutErrorCodeSeatsTooFew
	MinSeats int64 `json:"min_seats,omitempty"`
}

type TeamCheckoutResult struct {
	// which of the two shapes below is set
	UiMode string `json:"ui_mode,omitempty"`
	// hosted: Stripe's checkout url
	CheckoutUrl string `json:"checkout_url,omitempty"`
	// embedded: what Stripe.js mounts Embedded Checkout with
	ClientSecret   string `json:"client_secret,omitempty"`
	PublishableKey string `json:"publishable_key,omitempty"`
	SessionId      string `json:"session_id,omitempty"`

	// what is for sale and each Pro that runs, as GET /network/team-billing has them: ur says both
	// before it shows the checkout's address
	Offer *NetworkTeamOffer `json:"offer,omitempty"`
	Pro   []*NetworkTeamPro `json:"pro,omitempty"`

	Error *TeamCheckoutError `json:"error,omitempty"`
}

func teamCheckoutRefusal(code string, message string) (*TeamCheckoutResult, error) {
	return &TeamCheckoutResult{
		Error: &TeamCheckoutError{Code: code, Message: message},
	}, nil
}

const teamCheckoutUnavailableMessage = "Teams are not available."
const teamCheckoutClientMessage = "A client credential cannot buy a team plan."
const teamCheckoutNotOpenMessage = "Team checkout is not open yet."
const teamCheckoutNotConfiguredMessage = "The team plan is not available."
const teamCheckoutAlreadySubscribedMessage = "This team already has an active subscription, so no new payment was made."

// The first 00:00:00 UTC after expireTime, never expireTime itself: a session paid in its last
// second still starts before its anchor.
func teamCheckoutAnchorTime(expireTime time.Time) time.Time {
	expireTime = expireTime.UTC()
	return time.Date(expireTime.Year(), expireTime.Month(), expireTime.Day()+1, 0, 0, 0, 0, time.UTC)
}

// A Team subscription's item: its price id, and its quantity, 0 for a metered one, whose meter
// gives it.
type stripeTeamCheckoutItem struct {
	item     stripeTeamItem
	priceId  string
	quantity int64
}

// What a checkout sells: the term, and the seats of each price.
type stripeTeamOffer struct {
	year bool
	// the first price's seats, sold once, unless a store bills them
	base bool
	// the further seats
	seatCount int64
}

func (self *stripeTeamOffer) term() string {
	if self.year {
		return TeamTermYear
	}
	return TeamTermMonth
}

// The items a Team subscription is sold with now, or false when pro.yml or stripe.yml cannot
// sell one: a price either has not, or a priced overage with no price id. An overage pro.yml does
// not price has no item, so it is withheld, never sold at $0.
func stripeTeamCheckoutItems(prices StripeTeamPrices, config *model.ProTeamConfig, offer *stripeTeamOffer) ([]*stripeTeamCheckoutItem, bool) {
	if config.IncludedSeats <= 0 || !offer.base && offer.seatCount <= 0 || offer.seatCount < 0 {
		return nil, false
	}
	seatsUsd, seatUsd, seatsPriceId, seatPriceId := config.PriceBaseUsd, config.PriceSeatUsd, prices.SeatsMonth, prices.SeatMonth
	if offer.year {
		seatsUsd, seatUsd, seatsPriceId, seatPriceId = config.PriceBaseYearUsd, config.PriceSeatYearUsd, prices.SeatsYear, prices.SeatYear
	}
	// both prices, whatever this checkout holds: a team that starts must be able to grow
	if seatsUsd <= 0 || seatUsd <= 0 || seatsPriceId == "" || seatPriceId == "" {
		return nil, false
	}
	items := []*stripeTeamCheckoutItem{}
	if offer.base {
		items = append(items, &stripeTeamCheckoutItem{item: stripeTeamItemSeats, priceId: seatsPriceId, quantity: 1})
	}
	if 0 < offer.seatCount {
		items = append(items, &stripeTeamCheckoutItem{item: stripeTeamItemSeat, priceId: seatPriceId, quantity: offer.seatCount})
	}
	if _, ok := config.OverageTransferTibUsd(); ok && !offer.year {
		if prices.TransferOverage == "" {
			return nil, false
		}
		items = append(items, &stripeTeamCheckoutItem{item: stripeTeamItemTransferOverage, priceId: prices.TransferOverage})
	}
	// Storage is now drawn hourly from compute. The pay-as-you-go
	// meter attaches only after separate setup on the signed-in page.
	return items, true
}

// Whether a Stripe amount in cents, to 12 decimal places, is the amount pro.yml gives.
func stripeTeamAmountEqual(stripeCents float64, configCents float64) bool {
	return math.Abs(stripeCents-configCents) <= 1e-11+1e-9*math.Abs(configCents)
}

// Why the Stripe price is not the item pro.yml sells for the term, or "" when it is: a live USD
// price of the item's shape at pro.yml's amount.
func stripeTeamPriceMismatch(item stripeTeamItem, price *stripe.Price, config *model.ProTeamConfig, year bool) string {
	if price == nil {
		return "no price"
	}
	if !price.Active {
		return "the price is archived"
	}
	if price.Currency != stripe.CurrencyUSD {
		return fmt.Sprintf("the currency is %s", price.Currency)
	}
	interval := stripe.PriceRecurringIntervalMonth
	if year {
		interval = stripe.PriceRecurringIntervalYear
	}
	if price.Recurring == nil || price.Recurring.Interval != interval || price.Recurring.IntervalCount != 1 {
		return fmt.Sprintf("the price does not recur once a %s", interval)
	}
	if price.TransformQuantity != nil {
		return "the price transforms its quantity"
	}
	metered := price.Recurring.UsageType == stripe.PriceRecurringUsageTypeMetered
	perUnit := func(configCents float64) string {
		if price.BillingScheme != stripe.PriceBillingSchemePerUnit {
			return "the price is not per unit"
		}
		if !stripeTeamAmountEqual(price.UnitAmountDecimal, configCents) {
			return fmt.Sprintf("the amount is %v cents, pro.yml's is %v", price.UnitAmountDecimal, configCents)
		}
		return ""
	}
	switch item {
	case stripeTeamItemSeats, stripeTeamItemSeat:
		if metered {
			return "the price is metered: seats are bought up front"
		}
		usd := config.PriceBaseUsd
		switch {
		case item == stripeTeamItemSeats && year:
			usd = config.PriceBaseYearUsd
		case item == stripeTeamItemSeat && year:
			usd = config.PriceSeatYearUsd
		case item == stripeTeamItemSeat:
			usd = config.PriceSeatUsd
		}
		return perUnit(usd * 100)
	case stripeTeamItemTransferOverage:
		priceUsd, ok := config.OverageTransferTibUsd()
		if !ok {
			return "pro.yml does not price transfer overage"
		}
		if !metered || price.Recurring.Meter == "" {
			return "the transfer overage price is not metered"
		}
		// a GiB, the meter's unit
		return perUnit(priceUsd * 100 * float64(model.Gib) / float64(model.Tib))
	}
	return "an unknown item"
}

// Reads each item's price from Stripe and returns why the first that differs from pro.yml does,
// "" when none does. An error means Stripe could not be read.
func stripeTeamVerifyPrices(ctx context.Context, key string, items []*stripeTeamCheckoutItem, config *model.ProTeamConfig, year bool) (string, error) {
	stripeApi := stripeClientForToken(key)
	for _, item := range items {
		params := &stripe.PriceParams{}
		params.Context = ctx
		params.AddExpand("tiers")
		price, err := stripeApi.Prices.Get(item.priceId, params)
		if err != nil {
			return "", fmt.Errorf("price %s: %w", item.priceId, err)
		}
		if mismatch := stripeTeamPriceMismatch(item.item, price, config, year); mismatch != "" {
			return fmt.Sprintf("%s price %s: %s", item.item, item.priceId, mismatch), nil
		}
	}
	return "", nil
}

// Whether Stripe still bills the subscription behind the network's last Team renewal. False
// when it never had one. An error means Stripe could not say, and checkout refuses: a second
// subscription would bill the team twice.
func stripeTeamSubscriptionBilling(ctx context.Context, networkId server.Id) (bool, error) {
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
	if renewal == nil || renewal.TransactionId == "" {
		return false, nil
	}
	sub, err := stripeSubscriptionFromInvoice(ctx, renewal.TransactionId)
	if err != nil {
		return false, err
	}
	return stripeSubscriptionBilling(sub.Status), nil
}

// POST /network/team-checkout: a Stripe Checkout session for the caller's team network, the
// Owner's or a Billing admin's by the role gate (api/route_permission.go). Each refusal is a 200
// with `error`; 503 while the binary does not link MG6. `ur admin` reaches it with a token the person
// agreed to for this one body (model.RunAdminCommandOnce), and the money moves on Stripe's page.
func TeamCheckout(
	args *TeamCheckoutArgs,
	clientSession *session.ClientSession,
) (*TeamCheckoutResult, error) {
	return model.RunAdminCommandOnce(clientSession, teamCheckoutNow().UTC(), func() (*TeamCheckoutResult, error) {
		result, err := startTeamCheckout(args, clientSession)
		if err != nil || result.Error != nil {
			return result, err
		}
		// what the person should read before they pay, for a caller that asked for nothing else first
		networkId := clientSession.ByJwt.NetworkId
		result.Offer = networkTeamOfferOf(&model.Pro().Team, stripeTeamPrices(), true)
		result.Pro = networkTeamProOf(clientSession.Ctx, networkId, teamCheckoutNow().UTC())
		return result, nil
	})
}

func startTeamCheckout(args *TeamCheckoutArgs, clientSession *session.ClientSession) (*TeamCheckoutResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, teamCheckoutUnavailableMessage)
	}
	byJwt := clientSession.ByJwt
	// the router refuses client tokens on this Network route; this holds without it
	if byJwt == nil || byJwt.ClientId != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, teamCheckoutClientMessage)
	}
	networkId := byJwt.NetworkId
	settings := teamCheckoutSettingsFunc()

	uiMode, ok := stripeCheckoutUiMode(args.UiMode)
	if !ok {
		return teamCheckoutRefusal(PurchaseErrorCodeInvalidRequest, "Unknown ui mode.")
	}
	redirectNever, redirectOk := stripeCheckoutRedirectNever(uiMode, args.RedirectOnCompletion)
	if !redirectOk {
		return teamCheckoutRefusal(
			PurchaseErrorCodeInvalidRequest,
			"redirect_on_completion \"never\" requires ui_mode \"embedded\".",
		)
	}

	if model.GetNetworkTeam(clientSession.Ctx, networkId) == nil {
		return teamCheckoutRefusal(TeamCheckoutErrorCodeNotTeam, "Create a team before buying a team plan.")
	}
	if err := model.NetworkPlanSaleCheck(clientSession.Ctx, networkId, model.NetworkPlanSaleTeam); errors.Is(err, model.ErrNetworkPlanSaleOwnStorage) {
		glog.Infof("[stripe][team]checkout for network %s refused: its own devices hold its log\n", networkId)
		return teamCheckoutRefusal(TeamCheckoutErrorCodeOwnStorage, err.Error())
	} else if err != nil {
		glog.Errorf("[stripe][team]checkout for network %s: %s\n", networkId, err)
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}

	// the first invoice writes a team_credit line, which every draw site must already order last
	if !model.EscrowDrawOrderOpenForCredit() {
		glog.Infof("[stripe][team]checkout for network %s refused: the escrow_draw_order gate is not open\n", networkId)
		return teamCheckoutRefusal(PurchaseErrorCodeCheckoutUnavailable, teamCheckoutNotOpenMessage)
	}

	config := &model.Pro().Team
	offer, offerRefusal := teamCheckoutOffer(clientSession.Ctx, networkId, args, config)
	if offerRefusal != nil {
		return &TeamCheckoutResult{Error: offerRefusal}, nil
	}
	items, ok := stripeTeamCheckoutItems(stripeTeamPrices(), config, offer)
	if !ok {
		glog.Errorf("[stripe][team]no team prices configured\n")
		return teamCheckoutRefusal(PurchaseErrorCodePlanUnavailable, teamCheckoutNotConfiguredMessage)
	}

	params := &stripe.CheckoutSessionParams{
		// names the network to the first invoice, beside the subscription's metadata
		ClientReferenceID: stripe.String(networkId.String()),
	}
	// before any vault read, so an env with no Stripe config refuses
	if !stripeCheckoutApplyUiMode(params, uiMode, redirectNever, stripeCheckoutUrls()) {
		glog.Errorf("[stripe][team]checkout urls are not configured for ui mode %s\n", uiMode)
		return teamCheckoutRefusal(PurchaseErrorCodeCheckoutUnavailable, "Checkout is not configured.")
	}

	key := stripeApiToken()

	stripeCtx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	// a network already paying for Pro keeps Pro's refusal, a renewing plan paid with Gamma
	// included, but for the Stripe Pro subscription the Team credits (the file header), and one
	// Stripe still bills for Team is never sold a second subscription
	proCredit, refusal, err := stripeTeamProCredit(stripeCtx, clientSession)
	if err != nil {
		glog.Errorf("[stripe][team]checkout: could not read the Pro subscription of network %s: %s\n", networkId, err)
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again.")
	}
	if refusal != "" {
		glog.Infof("[stripe][team]checkout: network %s already has an active subscription\n", networkId)
		return teamCheckoutRefusal(PurchaseErrorCodeAlreadySubscribed, refusal)
	}
	billing, err := stripeTeamSubscriptionBilling(stripeCtx, networkId)
	if err != nil {
		glog.Errorf("[stripe][team]checkout: could not read the subscription of network %s: %s\n", networkId, err)
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again.")
	}
	if billing {
		glog.Infof("[stripe][team]checkout: network %s already has a team subscription\n", networkId)
		return teamCheckoutRefusal(PurchaseErrorCodeAlreadySubscribed, teamCheckoutAlreadySubscribedMessage)
	}

	mismatch, err := stripeTeamVerifyPrices(stripeCtx, key, items, config, offer.year)
	if err != nil {
		glog.Errorf("[stripe][team]checkout: could not read the team prices: %s\n", err)
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again.")
	}
	if mismatch != "" {
		// never sell at an amount pro.yml does not name
		glog.Errorf("[stripe][team]checkout refused: %s\n", mismatch)
		return teamCheckoutRefusal(PurchaseErrorCodePlanUnavailable, teamCheckoutNotConfiguredMessage)
	}

	customerId, err := stripeCustomerIdForSessionWithKey(stripeCtx, clientSession, key)
	if err != nil {
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	// A completed purchase can precede the webhook that writes its first renewal.
	stripeApi := stripeClientForToken(key)
	subParams := &stripe.SubscriptionListParams{Customer: stripe.String(customerId), Status: stripe.String("all")}
	subParams.Context = stripeCtx
	subs := stripeApi.Subscriptions.List(subParams)
	for subs.Next() {
		if proCredit != "" && subs.Subscription().ID == proCredit {
			// the Pro subscription the Team credits
			continue
		}
		if stripeSubscriptionBlocksNewPurchase(subs.Subscription()) {
			return teamCheckoutRefusal(PurchaseErrorCodeAlreadySubscribed, teamCheckoutAlreadySubscribedMessage)
		}
	}
	if subs.Err() != nil {
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	// who was first given a checkout is in the network's admin log (§7.11), one whose answer was lost included
	answer := func(checkoutSession *stripe.CheckoutSession) (*TeamCheckoutResult, error) {
		result, err := teamCheckoutFromSession(stripeCtx, stripeApi, checkoutSession, uiMode, redirectNever)
		if err == nil && result.Error == nil {
			model.AddBillingCheckoutEvent(clientSession, checkoutSession.ID)
		}
		return result, err
	}
	current, previousId, err := stripeTeamCheckoutHistory(stripeCtx, stripeApi, customerId, networkId)
	if err != nil {
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	if current != nil && stripeTeamSessionOtherOffer(current, offer) {
		// the person changed the term or the seats: the page they left open sells nothing any more
		expired, err := stripeExpireTeamCheckout(stripeCtx, stripeApi, current.ID)
		if err != nil || !expired {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		current, previousId = nil, current.ID
	}
	if current != nil {
		return answer(current)
	}
	if previousId == "" {
		// Early checkouts without an existing customer let Stripe assign one at
		// completion. Look across customers for the lifetime of those old sessions.
		recent := &stripe.CheckoutSessionListParams{CreatedRange: &stripe.RangeQueryParams{
			GreaterThanOrEqual: teamCheckoutNow().Add(-settings.SessionTimeout).Unix(),
		}}
		pending, _, err := stripeNetworkCheckoutSessions(stripeCtx, stripeApi, recent, networkId)
		if err != nil {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		if pending != nil && stripeTeamSessionOtherOffer(pending, offer) {
			// the next request finds it closed, as its customer's own, or finds none
			if _, err := stripeExpireTeamCheckout(stripeCtx, stripeApi, pending.ID); err != nil {
				return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
			}
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again.")
		}
		if pending != nil {
			return answer(pending)
		}
		// An older completed checkout may also be missing its first paid webhook.
		legacy, err := stripeSearchNetworkSubscriptions(stripeCtx, networkId)
		if err != nil {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		for _, candidate := range legacy {
			if !stripeTeamMarked(candidate.Metadata) || stripeSubscriptionTerminal(candidate.Status) {
				continue
			}
			sub, err := stripeDunningFetchSubscription(stripeCtx, candidate.Id, stripeDunningSettingsFunc())
			if err != nil || !stripeTeamMarked(sub.Metadata) || sub.Metadata[stripeMetadataNetworkId] != networkId.String() {
				return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
			}
			if !stripeSubscriptionTerminal(sub.Status) {
				return teamCheckoutRefusal(PurchaseErrorCodeAlreadySubscribed, teamCheckoutAlreadySubscribedMessage)
			}
		}
	}

	expireTime := teamCheckoutNow().UTC().Add(settings.SessionTimeout)
	anchorTime := teamCheckoutAnchorTime(expireTime)

	params.Context = stripeCtx
	params.Mode = stripe.String(string(stripe.CheckoutSessionModeSubscription))
	params.ExpiresAt = stripe.Int64(expireTime.Unix())
	params.Customer = stripe.String(customerId)
	params.Metadata = map[string]string{
		stripeMetadataTeam:      stripeTeamMark,
		stripeMetadataTeamTerm:  offer.term(),
		stripeMetadataTeamSeats: offer.seats(),
	}
	// One successor to each terminal session, across processes and time boundaries. A
	// late or ambiguous response cannot open a second payable checkout.
	params.SetIdempotencyKey("team-checkout/" + networkId.String() + "/" + previousId)
	for _, item := range items {
		lineItem := &stripe.CheckoutSessionLineItemParams{
			Price: stripe.String(item.priceId),
		}
		if 0 < item.quantity {
			lineItem.Quantity = stripe.Int64(item.quantity)
		}
		params.LineItems = append(params.LineItems, lineItem)
	}
	params.SubscriptionData = &stripe.CheckoutSessionSubscriptionDataParams{
		// as every subscription the server starts (stripeClassicBillingMode)
		BillingMode: &stripe.CheckoutSessionSubscriptionDataBillingModeParams{
			Type: stripeClassicBillingMode().Type,
		},
		Metadata: map[string]string{
			stripeMetadataNetworkId: networkId.String(),
			stripeMetadataTeam:      stripeTeamMark,
		},
	}
	if !offer.year {
		params.SubscriptionData.BillingCycleAnchor = stripe.Int64(anchorTime.Unix())
	}
	if proCredit != "" {
		params.SubscriptionData.Metadata[stripeMetadataTeamProCredit] = proCredit
	}

	checkoutSession, err := stripeApi.CheckoutSessions.New(params)
	if err != nil {
		// A concurrent request can have the same predecessor but different parameters.
		if pending, _, lookupErr := stripeTeamCheckoutHistory(stripeCtx, stripeApi, customerId, networkId); lookupErr == nil && pending != nil && !stripeTeamSessionOtherOffer(pending, offer) {
			return answer(pending)
		}
		glog.Errorf("[stripe][team]could not create a checkout session for network %s: %s\n", networkId, err)
		return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, "Could not start checkout. Please try again.")
	}
	glog.Infof(
		"[stripe][team]checkout session %s created for network %s (%s), %s seats by the %s\n",
		checkoutSession.ID, networkId, uiMode, offer.seats(), offer.term(),
	)

	return answer(checkoutSession)
}

// What a checkout asked for sells the team, or why it can't: the first price and the seats past it,
// or further seats alone where a store bills the first (owner decision 930). The team buys at least
// the seats its members take, so nobody who works in it loses one by the purchase.
func teamCheckoutOffer(ctx context.Context, networkId server.Id, args *TeamCheckoutArgs, config *model.ProTeamConfig) (*stripeTeamOffer, *TeamCheckoutError) {
	offer := &stripeTeamOffer{}
	switch args.Term {
	case "", TeamTermMonth:
	case TeamTermYear:
		offer.year = true
	default:
		return nil, &TeamCheckoutError{Code: PurchaseErrorCodeInvalidRequest, Message: "Unknown term."}
	}
	var storeSeatCount int64
	var usedSeatCount int64
	now := teamCheckoutNow()
	server.Tx(ctx, func(tx server.PgTx) {
		storeSeatCount = 0
		for _, seat := range model.LiveTeamSeatsWithQuery(ctx, tx, networkId, now) {
			if teamSeatStoreMarket(seat.Market) {
				storeSeatCount += seat.SeatCount
			}
		}
		seats := model.TeamSeatsInTx(ctx, tx, networkId, now)
		usedSeatCount = seats.Used
	}, server.TxReadCommitted)
	offer.base = storeSeatCount == 0
	firstSeatCount := config.IncludedSeats
	leastSeatCount := max(firstSeatCount, usedSeatCount)
	if !offer.base {
		firstSeatCount = storeSeatCount
		leastSeatCount = max(storeSeatCount+1, usedSeatCount)
	}
	seatCount := args.Seats
	if seatCount == 0 {
		seatCount = leastSeatCount
	}
	if seatCount < leastSeatCount {
		return nil, &TeamCheckoutError{
			Code:     TeamCheckoutErrorCodeSeatsTooFew,
			Message:  fmt.Sprintf("Your team needs at least %d seats.", leastSeatCount),
			MinSeats: leastSeatCount,
		}
	}
	if model.TeamSeatMaxCount() < seatCount {
		return nil, &TeamCheckoutError{
			Code:    TeamCheckoutErrorCodeSeatsTooMany,
			Message: fmt.Sprintf("A team can buy up to %d seats here. Write to us for more.", model.TeamSeatMaxCount()),
		}
	}
	offer.seatCount = seatCount - firstSeatCount
	return offer, nil
}

// Whether a store bills the seats: the App Store or Google Play, which sell the first price alone.
func teamSeatStoreMarket(market model.SubscriptionMarket) bool {
	return market == model.SubscriptionMarketApple || market == model.SubscriptionMarketGoogle
}

// The seats of the offer as a session's metadata names them: "base+<further>" or "<further>".
func (self *stripeTeamOffer) seats() string {
	further := strconv.FormatInt(self.seatCount, 10)
	if self.base {
		return "base+" + further
	}
	return further
}

// Whether an open session of the Team's sells another term or other seats than the offer. One of
// before the terms names neither, and sold what is sold no more.
func stripeTeamSessionOtherOffer(checkoutSession *stripe.CheckoutSession, offer *stripeTeamOffer) bool {
	return checkoutSession.Status == stripe.CheckoutSessionStatusOpen &&
		stripeTeamMarked(checkoutSession.Metadata) &&
		(checkoutSession.Metadata[stripeMetadataTeamTerm] != offer.term() || checkoutSession.Metadata[stripeMetadataTeamSeats] != offer.seats())
}

// Closes an open session, so that it can never be paid beside its successor. expired is false when
// Stripe says it is closed otherwise, by a payment that came first.
func stripeExpireTeamCheckout(ctx context.Context, stripeApi *stripeclient.API, sessionId string) (expired bool, err error) {
	params := &stripe.CheckoutSessionExpireParams{}
	params.Context = ctx
	checkoutSession, err := stripeApi.CheckoutSessions.Expire(sessionId, params)
	if err != nil {
		return false, err
	}
	return checkoutSession.Status == stripe.CheckoutSessionStatusExpired, nil
}

// A subscription checkout remains pending until Stripe closes it. For a completed
// checkout, only a terminal subscription permits a successor. Earlier builds set
// the network reference on subscription checkouts but only marked the subscription.
func stripeTeamCheckoutHistory(ctx context.Context, stripeApi *stripeclient.API, customerId string, networkId server.Id) (current *stripe.CheckoutSession, previousId string, err error) {
	return stripeNetworkCheckoutSessions(ctx, stripeApi, &stripe.CheckoutSessionListParams{Customer: stripe.String(customerId)}, networkId)
}

func stripeNetworkCheckoutSessions(ctx context.Context, stripeApi *stripeclient.API, params *stripe.CheckoutSessionListParams, networkId server.Id) (current *stripe.CheckoutSession, previousId string, err error) {
	params.Context = ctx
	params.AddExpand("data.subscription")
	sessions := stripeApi.CheckoutSessions.List(params)
	for sessions.Next() {
		s := sessions.CheckoutSession()
		if s.Mode != stripe.CheckoutSessionModeSubscription || s.ClientReferenceID != networkId.String() {
			continue
		}
		if previousId == "" && stripeTeamMarked(s.Metadata) {
			previousId = s.ID
		}
		switch s.Status {
		case stripe.CheckoutSessionStatusExpired:
		case stripe.CheckoutSessionStatusComplete:
			if s.Subscription == nil || !stripeSubscriptionTerminal(string(s.Subscription.Status)) {
				return s, previousId, nil
			}
		case stripe.CheckoutSessionStatusOpen:
			return s, previousId, nil
		default:
			return nil, "", fmt.Errorf("unknown checkout session status %q", s.Status)
		}
	}
	return nil, previousId, sessions.Err()
}

// The ui mode a checkout session was made in, as the routes name it
// (StripeUiModeHosted, StripeUiModeEmbedded). Stripe's API since stripe-go v85
// names them hosted_page and embedded_page, and a session made under the API
// before, hosted and embedded; a hosted session may leave it unset. Any other
// mode is none of the routes'.
func stripeCheckoutSessionUiMode(checkoutSession *stripe.CheckoutSession) string {
	switch checkoutSession.UIMode {
	case stripe.CheckoutSessionUIModeHostedPage, "hosted", "":
		return StripeUiModeHosted
	case stripe.CheckoutSessionUIModeEmbeddedPage, "embedded":
		return StripeUiModeEmbedded
	}
	return string(checkoutSession.UIMode)
}

// Returns an existing session only through its own UI, with its original redirect behavior.
func teamCheckoutFromSession(ctx context.Context, stripeApi *stripeclient.API, checkoutSession *stripe.CheckoutSession, uiMode string, redirectNever bool) (*TeamCheckoutResult, error) {
	if checkoutSession.Status == stripe.CheckoutSessionStatusOpen && stripeTeamMarked(checkoutSession.Metadata) && stripeCheckoutSessionUiMode(checkoutSession) == uiMode &&
		(uiMode == StripeUiModeHosted && checkoutSession.URL == "" || uiMode == StripeUiModeEmbedded && checkoutSession.ClientSecret == "") {
		params := &stripe.CheckoutSessionParams{}
		params.Context = ctx
		full, err := stripeApi.CheckoutSessions.Get(checkoutSession.ID, params)
		if err != nil || full.ID != checkoutSession.ID || full.ClientReferenceID != checkoutSession.ClientReferenceID {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		checkoutSession = full
	}
	if checkoutSession.Status == stripe.CheckoutSessionStatusComplete {
		return teamCheckoutRefusal(PurchaseErrorCodeAlreadySubscribed, teamCheckoutAlreadySubscribedMessage)
	}
	if checkoutSession.Status != stripe.CheckoutSessionStatusOpen || !stripeTeamMarked(checkoutSession.Metadata) ||
		stripeCheckoutSessionUiMode(checkoutSession) != uiMode || (checkoutSession.RedirectOnCompletion == stripe.CheckoutSessionRedirectOnCompletionNever) != redirectNever {
		return teamCheckoutRefusal(PurchaseErrorCodeCheckoutUnavailable, "A subscription checkout is already open. Complete it or wait for it to expire.")
	}
	result := &TeamCheckoutResult{
		UiMode:    uiMode,
		SessionId: checkoutSession.ID,
	}
	switch uiMode {
	case StripeUiModeEmbedded:
		if checkoutSession.ClientSecret == "" {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		result.ClientSecret = checkoutSession.ClientSecret
		result.PublishableKey = stripePublishableKey()
	case StripeUiModeHosted:
		if checkoutSession.URL == "" {
			return teamCheckoutRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
		}
		result.CheckoutUrl = checkoutSession.URL
	}
	return result, nil
}

// shown when the only thing in a Team checkout's way is the network's plan paid with Gamma, which
// renews from its deposit
const teamCheckoutGammaRenewsMessage = "Your Pro plan paid with Gamma renews from your Gamma deposit, so no new payment was made. To pay by card instead, turn its renewal off with POST /pay/gamma/settings and auto_renew false (see " + gammaManageUrl + "), then try again."

// Whether the network's active Pro markets hold a plan that renews by itself, which a Team
// checkout doesn't credit. Manual grants, x402 payments, gift years and the one-time crypto
// payments never renew; a plan paid with Gamma renews while its automatic renewal is on
// (gammaRenews). A new Pro purchase isn't refused for one (subscription_stripe_paid_ahead.go):
// it turns that renewal off and starts where the paid days end, which a Team doesn't.
func teamCheckoutRenewingPro(markets []model.SubscriptionMarket, gammaRenews bool) bool {
	return slices.ContainsFunc(markets, func(market model.SubscriptionMarket) bool {
		switch market {
		case model.SubscriptionMarketManual, model.SubscriptionMarketX402,
			model.SubscriptionMarketSolana, model.SubscriptionMarketMonero, model.SubscriptionMarketZcash,
			model.SubscriptionMarketBittensor, model.SubscriptionMarketBitcoin, model.SubscriptionMarketEthereum,
			model.SubscriptionMarketGift:
			return false
		case model.SubscriptionMarketGamma:
			return gammaRenews
		}
		return true
	})
}

// The Stripe Pro subscription the network's Team checkout credits (the file header), and its
// refusal where the network pays for Pro some other way: a renewing Pro of any market but Stripe and the stores,
// Gamma's renewing plan among them, refuses, and a Stripe Pro window whose subscription Stripe still bills
// is credited, its subscription's id answered. err is Stripe's failure to say.
func stripeTeamProCredit(ctx context.Context, clientSession *session.ClientSession) (proCredit string, refusal string, err error) {
	networkId := clientSession.ByJwt.NetworkId
	markets := model.GetActiveSubscriptionRenewalMarkets(ctx, networkId, model.SubscriptionTypeSupporter)
	others := slices.DeleteFunc(slices.Clone(markets), func(market model.SubscriptionMarket) bool {
		return market == model.SubscriptionMarketStripe || teamSeatStoreMarket(market)
	})
	gammaRenews := slices.Contains(others, model.SubscriptionMarketGamma) &&
		gammaAccountRenews(model.GetGammaAccount(ctx, networkId))
	if teamCheckoutRenewingPro(others, gammaRenews) {
		if gammaRenews && !teamCheckoutRenewingPro(others, false) {
			// the renewing plan paid with gamma is all that is in the way
			return "", teamCheckoutGammaRenewsMessage, nil
		}
		return "", stripeAlreadySubscribedMessage, nil
	}
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	if renewal == nil || renewal.TransactionId == "" {
		return "", "", nil
	}
	sub, err := stripeSubscriptionFromInvoice(ctx, renewal.TransactionId)
	if err != nil {
		return "", "", err
	}
	if !stripeSubscriptionBilling(sub.Status) || stripeTeamMarked(sub.Metadata) {
		// nothing renews, so nothing is left to credit
		return "", "", nil
	}
	return sub.Id, "", nil
}

// Ends the Pro subscription a Team subscription credits, once an invoice of the Team is paid (the
// file header): Stripe cancels it now and prorates the period it has left into a final invoice,
// whose credit goes to the customer's balance, which the customer's next invoice, the Team's, takes.
// A final invoice of proration items buys no Pro period, since a Pro credit reads a subscription
// line (stripeResolveInvoiceCredit). Idempotent: a Pro subscription that has ended, by this or
// otherwise, is left as it is, so the credit lands once whatever redelivers the Team's invoices.
// A subscription the metadata names that is a Team's, or names another network, is refused and
// nothing is canceled. An error leaves the Team's invoice to Stripe's redelivery.
func stripeCreditTeamProSubscription(ctx context.Context, networkId server.Id, teamSub *stripeDunningSubscription) error {
	proId := teamSub.Metadata[stripeMetadataTeamProCredit]
	if proId == "" {
		return nil
	}
	settings := stripeDunningSettingsFunc()
	pro, err := stripeDunningFetchSubscription(ctx, proId, settings)
	if err != nil {
		return fmt.Errorf("the Pro subscription team subscription %s credits: %w", teamSub.Id, err)
	}
	if proNetworkId, named := pro.Metadata[stripeMetadataNetworkId]; stripeTeamMarked(pro.Metadata) || named && proNetworkId != networkId.String() {
		return fmt.Errorf("team subscription %s credits %s, which is no Pro subscription of its network", teamSub.Id, proId)
	}
	if stripeSubscriptionTerminal(pro.Status) {
		return nil
	}
	cancelCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
	defer cancel()
	canceled, err := server.HttpDelete[*stripeCustomerSubscription](
		cancelCtx,
		fmt.Sprintf("%s/v1/subscriptions/%s?prorate=true&invoice_now=true", stripeApiBaseUrl, url.PathEscape(proId)),
		stripeAuthHeader,
		server.HttpResponseRequireStatusOk[*stripeCustomerSubscription](
			server.ResponseJsonObject[*stripeCustomerSubscription],
		),
	)
	if err != nil {
		return fmt.Errorf("the Pro subscription %s's cancellation: %w", proId, err)
	}
	if canceled == nil || canceled.Id != proId || canceled.Status != "canceled" {
		return fmt.Errorf("the Pro subscription %s's cancellation: Stripe did not confirm it", proId)
	}
	glog.Infof("[stripe][team]network %s's Pro subscription %s ended for its team, its unused time credited\n", networkId, proId)
	return nil
}
