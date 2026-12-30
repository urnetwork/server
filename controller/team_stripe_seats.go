package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/glog"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// POST /network/team-seats-quote and POST /network/team-seats: a Team adds seats and removes them
// (DESIGN.md 20.9; owner decisions 922, 930, 934), the Owner's or a Billing admin's by the role
// gate.
//
//	add      charged at once, prorated to the period's end, whoever bills the first seats. The quote
//	         is Stripe's own preview, and the change names what it said, so what a person approved is
//	         what is charged. Stripe changes nothing when the charge fails (error_if_incomplete)
//	remove   the quantity falls at Stripe at once with no proration, and the seat stays until the
//	         period it was paid for ends: the next invoice is lower, and nothing is given back. A
//	         seat added again before that costs nothing
//	last     where Stripe bills further seats alone, removing them all ends its subscription with
//	         the period
//
// A change names the seats it was made from (from_seats), so of two people who add a seat at the
// same moment the second is asked to look again, and neither's click is lost or charged twice. One
// change a Team runs at a time: its team_seat_change row is written before Stripe is asked, and one
// a crash left behind is finished from what Stripe holds.
//
// Stripe's quantity is the truth of the seats it bills. Every path reads it the same way
// (stripeSyncTeamSeats): the answer to a change, customer.subscription.updated, and a change made
// in Stripe's own dashboard.

// Tunables of the seat changes.
type TeamSeatsSettings struct {
	// Bounds each request to Stripe.
	StripeTimeout time.Duration
	// How long an unfinished change holds the Team's seats before the next one finishes it. Longer
	// than StripeTimeout, so no live change is taken over.
	ChangeTimeout time.Duration
	// How long a quote stands. Stripe prorates by the second, and charges at the quote's own.
	QuoteTimeout time.Duration
}

func DefaultTeamSeatsSettings() *TeamSeatsSettings {
	return &TeamSeatsSettings{
		StripeTimeout: 30 * time.Second,
		ChangeTimeout: 2 * time.Minute,
		QuoteTimeout:  30 * time.Minute,
	}
}

// Replaceable only by tests.
var teamSeatsSettingsFunc = DefaultTeamSeatsSettings
var teamSeatsNow = server.NowUtc

// Why a seat change was refused, beside TeamCheckoutErrorCode* and PurchaseErrorCode*.
const (
	// the seats changed since the caller read them: read them again
	TeamSeatsErrorCodeChanged = "seats_changed"
	// another change is running
	TeamSeatsErrorCodeBusy = "seats_busy"
	// Stripe bills no seat of the team yet: POST /network/team-checkout sells the first
	TeamSeatsErrorCodeCheckoutRequired = "checkout_required"
	// members hold the seats: min_seats says how many must stay
	TeamSeatsErrorCodeInUse = "seats_in_use"
	// the card was refused; nothing changed
	TeamSeatsErrorCodePaymentFailed = "payment_failed"
	// the quote is too old, or the amount is no longer what it said
	TeamSeatsErrorCodeQuoteExpired = "quote_expired"
	// the plan was made before seats were sold: they follow its members
	TeamSeatsErrorCodeFixed = "seats_fixed"
	// a payment is open, so nothing is added until it is made
	TeamSeatsErrorCodePaymentDue = "payment_due"
)

type TeamSeatsQuoteArgs struct {
	// the seats the team is to have in all, those a store bills among them
	Seats int64 `json:"seats"`
}

type TeamSeatsQuote struct {
	// the seats now and those of the next period, as this quote was made from
	FromSeats     int64 `json:"from_seats"`
	FromNextSeats int64 `json:"from_next_seats"`
	Seats         int64 `json:"seats"`
	// what is charged now, in all, in the currency's minor unit; 0 for a removal and for a
	// seat already paid for
	AmountNow int64  `json:"amount_now"`
	Currency  string `json:"currency"`
	// the second Stripe prorates from, which the change names again
	ProrationTime int64 `json:"proration_time,omitempty"`
	// when the seats of the next period begin, and what further seats cost from then on, before
	// tax, a term
	RenewTime time.Time `json:"renew_time"`
	Term      string    `json:"term"`
}

type TeamSeatsQuoteResult struct {
	Quote *TeamSeatsQuote    `json:"quote,omitempty"`
	Error *TeamCheckoutError `json:"error,omitempty"`
}

type TeamSeatsArgs struct {
	Seats int64 `json:"seats"`
	// the quote's own words
	FromSeats     int64  `json:"from_seats"`
	FromNextSeats int64  `json:"from_next_seats"`
	AmountNow     int64  `json:"amount_now"`
	Currency      string `json:"currency"`
	ProrationTime int64  `json:"proration_time,omitempty"`
}

type TeamSeatsResult struct {
	// the seats paid for now, and those of the next period
	Seats     int64 `json:"seats,omitempty"`
	NextSeats int64 `json:"next_seats,omitempty"`
	// how many who waited have a seat now
	AdmittedCount int                `json:"admitted_count,omitempty"`
	Error         *TeamCheckoutError `json:"error,omitempty"`
}

// A change as the Team's rows and Stripe's subscription allow it.
type teamSeatsPlan struct {
	networkId server.Id
	// the seats every market bills now and next, none of a plan that ends among the next
	seats     int64
	nextSeats int64
	// the seats the next period has if every plan renews, and those that need no charge in this one: the
	// paid ones, and those whose payment went back, which Stripe charges with the next period
	billedSeats  int64
	chargedSeats int64
	// Stripe's own row, and the seats others bill
	stripe      *model.TeamSeat
	otherSeats  int64
	usedSeats   int64
	stripeSeats int64
}

func teamSeatsRefusal(code string, message string) *TeamCheckoutError {
	return &TeamCheckoutError{Code: code, Message: message}
}

// Reads what a change to seats would start from, or why there can be none. Under the caller's
// transaction, so a change reads what it claims.
func teamSeatsPlanInTx(ctx context.Context, tx server.PgTx, networkId server.Id, seats int64, now time.Time) (*teamSeatsPlan, *TeamCheckoutError) {
	if model.GetNetworkTeamInTx(ctx, tx, networkId) == nil {
		return nil, teamSeatsRefusal(TeamCheckoutErrorCodeNotTeam, "Create a team before buying a team plan.")
	}
	plan := &teamSeatsPlan{networkId: networkId}
	for _, seat := range model.LiveTeamSeatsWithQuery(ctx, tx, networkId, now) {
		plan.seats += seat.SeatCount
		if seat.Market == model.SubscriptionMarketStripe && seat.EndTime == nil {
			plan.stripe = seat
			plan.nextSeats += seat.RenewedSeatCount()
			plan.billedSeats += seat.NextSeatCount
			plan.chargedSeats += seat.ChargedSeatCount()
			continue
		}
		plan.otherSeats += seat.SeatCount
	}
	plan.nextSeats += plan.otherSeats
	plan.billedSeats += plan.otherSeats
	plan.chargedSeats += plan.otherSeats
	teamSeats := model.TeamSeatsInTx(ctx, tx, networkId, now)
	plan.usedSeats = teamSeats.Used
	switch {
	case teamSeats.Fixed:
		return nil, teamSeatsRefusal(TeamSeatsErrorCodeFixed, "This plan's seats follow its members.")
	case plan.stripe == nil:
		return nil, teamSeatsRefusal(TeamSeatsErrorCodeCheckoutRequired, "Buy the first of these seats at the checkout.")
	case model.TeamSeatMaxCount() < seats:
		return nil, teamSeatsRefusal(TeamCheckoutErrorCodeSeatsTooMany, fmt.Sprintf("A team can buy up to %d seats here. Write to us for more.", model.TeamSeatMaxCount()))
	}
	// the first price's seats go only with the plan
	if least := plan.otherSeats + plan.stripe.BaseSeatCount; seats < least {
		return nil, &TeamCheckoutError{
			Code:     TeamCheckoutErrorCodeSeatsTooFew,
			Message:  fmt.Sprintf("The plan has at least %d seats.", least),
			MinSeats: least,
		}
	}
	if seats < plan.billedSeats {
		// a removal: no member loses a seat, also not in a plan that ends, which can be renewed at Stripe
		if seats < plan.usedSeats {
			return nil, &TeamCheckoutError{
				Code:     TeamSeatsErrorCodeInUse,
				Message:  fmt.Sprintf("%d people hold a seat. Remove a person first, or keep %d seats.", plan.usedSeats, plan.usedSeats),
				MinSeats: plan.usedSeats,
			}
		}
	} else if periodEnded := !now.Before(plan.stripe.PeriodEndTime); plan.chargedSeats < seats || periodEnded && plan.nextSeats < seats {
		if model.HasOpenStripeInvoicePaymentFailureInTx(ctx, tx, networkId) {
			return nil, teamSeatsRefusal(TeamSeatsErrorCodePaymentDue, "The last payment failed. Pay it first, then add seats.")
		}
		if periodEnded {
			// Stripe bills the next period already, and the job opens it here within minutes. Until then
			// the seats of the last one would count as paid for, and come back free
			return nil, teamSeatsRefusal(TeamSeatsErrorCodeBusy, "The next period is just beginning. Try again in a few minutes.")
		}
	}
	plan.stripeSeats = seats - plan.otherSeats
	return plan, nil
}

// The subscription's further seats at Stripe: its seat item, nil for none, and the price a new one
// takes.
func stripeTeamSeatItem(sub *stripeDunningSubscription, year bool) (item *stripeDunningSubscriptionItem, priceId string) {
	prices := stripeTeamPrices()
	for _, held := range sub.Items.Data {
		if held != nil && prices.seat(held.Price.Id) {
			return held, held.Price.Id
		}
	}
	if year {
		return nil, prices.SeatYear
	}
	return nil, prices.SeatMonth
}

// The further seats the item bills: none where every one was removed, since Stripe keeps no item of
// quantity 0.
func stripeTeamSeatItemQuantity(item *stripeDunningSubscriptionItem) int64 {
	if item == nil {
		return 0
	}
	return item.Quantity
}

// The seats Stripe bills in the subscription, as its items say.
func stripeTeamSubscriptionSeats(sub *stripeDunningSubscription, baseSeatCount int64) (seatCount int64) {
	prices := stripeTeamPrices()
	for _, item := range sub.Items.Data {
		if item == nil {
			continue
		}
		switch {
		case prices.seat(item.Price.Id):
			seatCount += item.Quantity
		case item.Price.Id != prices.Base && prices.base(item.Price.Id):
			if baseSeatCount <= 0 {
				baseSeatCount = model.Pro().Team.IncludedSeats
			}
			seatCount += baseSeatCount
		}
	}
	return
}

// Whether a Stripe error says that the payment was refused, rather than that Stripe could not be
// asked.
func stripePaymentRefused(err error) bool {
	var stripeErr *stripe.Error
	return errors.As(err, &stripeErr) && (stripeErr.HTTPStatusCode == http.StatusPaymentRequired || stripeErr.Type == stripe.ErrorTypeCard)
}

// Whether a Stripe error says that Stripe refused the request, for the card or for anything else, and
// so changed nothing. A conflict doesn't: the same request may be running still.
func stripeRequestRefused(err error) bool {
	var stripeErr *stripe.Error
	return stripePaymentRefused(err) || errors.As(err, &stripeErr) &&
		400 <= stripeErr.HTTPStatusCode && stripeErr.HTTPStatusCode < 500 && stripeErr.HTTPStatusCode != http.StatusConflict
}

// POST /network/team-seats-quote: what a change of the seats costs now.
func TeamSeatsQuoteOf(args *TeamSeatsQuoteArgs, clientSession *session.ClientSession) (*TeamSeatsQuoteResult, error) {
	return model.RunAdminCommandOnce(clientSession, teamSeatsNow().UTC(), func() (*TeamSeatsQuoteResult, error) {
		return quoteTeamSeats(args, clientSession)
	})
}

func quoteTeamSeats(args *TeamSeatsQuoteArgs, clientSession *session.ClientSession) (*TeamSeatsQuoteResult, error) {
	networkId, err := teamSeatsCaller(clientSession)
	if err != nil {
		return nil, err
	}
	settings := teamSeatsSettingsFunc()
	now := teamSeatsNow().UTC()
	var plan *teamSeatsPlan
	var refusal *TeamCheckoutError
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		plan, refusal = teamSeatsPlanInTx(clientSession.Ctx, tx, networkId, args.Seats, now)
	}, server.TxReadCommitted)
	if refusal != nil {
		return &TeamSeatsQuoteResult{Error: refusal}, nil
	}
	quote := &TeamSeatsQuote{
		FromSeats:     plan.seats,
		FromNextSeats: plan.nextSeats,
		Seats:         args.Seats,
		Currency:      string(stripe.CurrencyUSD),
		RenewTime:     plan.stripe.PeriodEndTime,
		Term:          TeamTermMonth,
	}
	if plan.stripe.YearTerm {
		quote.Term = TeamTermYear
	}
	if args.Seats <= plan.chargedSeats {
		return &TeamSeatsQuoteResult{Quote: quote}, nil
	}
	quote.ProrationTime = now.Unix()
	stripeCtx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	amount, currency, err := stripeTeamSeatsPreview(stripeCtx, plan, quote.ProrationTime)
	if err != nil {
		glog.Errorf("[stripe][team]seats of network %s: no quote: %s\n", networkId, err)
		if errors.Is(err, errTeamSeatPriceMismatch) {
			return &TeamSeatsQuoteResult{Error: teamSeatsRefusal(PurchaseErrorCodePlanUnavailable, teamCheckoutNotConfiguredMessage)}, nil
		}
		return &TeamSeatsQuoteResult{Error: teamSeatsRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)}, nil
	}
	quote.AmountNow, quote.Currency = amount, currency
	return &TeamSeatsQuoteResult{Quote: quote}, nil
}

// The configured price of a further seat is not what pro.yml sells it for.
var errTeamSeatPriceMismatch = errors.New("the price of a further seat is not pro.yml's")

// What Stripe would charge now for the plan's seats, from prorationTime to the period's end.
func stripeTeamSeatsPreview(ctx context.Context, plan *teamSeatsPlan, prorationTime int64) (amount int64, currency string, err error) {
	sub, err := stripeDunningFetchSubscription(ctx, plan.stripe.SubscriptionRef, stripeDunningSettingsFunc())
	if err != nil {
		return 0, "", err
	}
	item, priceId := stripeTeamSeatItem(sub, plan.stripe.YearTerm)
	if priceId == "" {
		return 0, "", errors.New("no price for a further seat is configured")
	}
	itemParams := &stripe.InvoiceCreatePreviewSubscriptionDetailsItemParams{
		// a seat removed before is paid for to the period's end: only those past the paid cost
		Quantity: stripe.Int64(plan.stripeSeats - plan.stripe.BaseSeatCount),
	}
	if item != nil {
		itemParams.ID = stripe.String(item.Id)
	} else {
		// the first further seat of the subscription: never sold at an amount pro.yml does not name. One it
		// holds already keeps the price it was sold at
		mismatch, err := stripeTeamVerifyPrices(ctx, stripeApiToken(), []*stripeTeamCheckoutItem{{item: stripeTeamItemSeat, priceId: priceId}}, &model.Pro().Team, plan.stripe.YearTerm)
		if err != nil {
			return 0, "", err
		}
		if mismatch != "" {
			return 0, "", fmt.Errorf("%w: %s", errTeamSeatPriceMismatch, mismatch)
		}
		itemParams.Price = stripe.String(priceId)
	}
	params := &stripe.InvoiceCreatePreviewParams{
		Subscription: stripe.String(sub.Id),
		SubscriptionDetails: &stripe.InvoiceCreatePreviewSubscriptionDetailsParams{
			Items:             []*stripe.InvoiceCreatePreviewSubscriptionDetailsItemParams{itemParams},
			ProrationBehavior: stripe.String("always_invoice"),
			ProrationDate:     stripe.Int64(prorationTime),
		},
	}
	params.Context = ctx
	preview, err := stripeClient().Invoices.CreatePreview(params)
	if err != nil {
		return 0, "", err
	}
	paidQuantity := plan.stripe.ChargedSeatCount() - plan.stripe.BaseSeatCount
	heldQuantity := stripeTeamSeatItemQuantity(item)
	if heldQuantity < paidQuantity {
		// Stripe's quantity already is the next period's, so its preview counts seats that are paid
		// for: the share of the new ones is what the change will charge
		added := plan.stripeSeats - plan.stripe.ChargedSeatCount()
		counted := plan.stripeSeats - plan.stripe.BaseSeatCount - heldQuantity
		return (preview.Total*added + counted/2) / counted, string(preview.Currency), nil
	}
	return preview.Total, string(preview.Currency), nil
}

const teamSeatsPersonMessage = "A person's network sign-in is required."

// The network whose seats a person reads, prices or changes: by their own sign-in, or by one command
// of `ur admin team`. A seat is charged to the card on file at once, so an API key, which may be an
// agent's, and a connected app's token reach none of it, whatever their scopes.
func teamSeatsCaller(clientSession *session.ClientSession) (networkId server.Id, err error) {
	if !server.SidecarMg6Linked() {
		return server.Id{}, fmt.Errorf("%d %s", http.StatusServiceUnavailable, teamCheckoutUnavailableMessage)
	}
	byJwt := clientSession.ByJwt
	// the router refuses client tokens on this Network route; this holds without it
	if byJwt == nil || byJwt.ClientId != nil {
		return server.Id{}, fmt.Errorf("%d %s", http.StatusForbidden, teamCheckoutClientMessage)
	}
	if clientSession.ApiKeyAuthenticated || byJwt.ApiKeyId != nil || clientSession.OauthClient != nil ||
		clientSession.UnsignedIdentity && clientSession.AdminCommand == nil {
		return server.Id{}, fmt.Errorf("%d %s", http.StatusForbidden, teamSeatsPersonMessage)
	}
	return byJwt.NetworkId, nil
}

// POST /network/team-seats: makes the change a quote described. An admin token's body names the seats
// and the amount the person agreed to, and is spent before Stripe is asked, so it charges once.
func TeamSeatsChange(args *TeamSeatsArgs, clientSession *session.ClientSession) (*TeamSeatsResult, error) {
	return model.RunAdminCommandOnce(clientSession, teamSeatsNow().UTC(), func() (*TeamSeatsResult, error) {
		return changeTeamSeats(args, clientSession)
	})
}

func changeTeamSeats(args *TeamSeatsArgs, clientSession *session.ClientSession) (*TeamSeatsResult, error) {
	networkId, err := teamSeatsCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	settings := teamSeatsSettingsFunc()
	now := teamSeatsNow().UTC()
	refuse := func(refusal *TeamCheckoutError) (*TeamSeatsResult, error) {
		return &TeamSeatsResult{Error: refusal}, nil
	}

	// a change a crash left behind is finished from what Stripe holds, before this one starts
	if stale := model.GetStaleTeamSeatChange(ctx, networkId, now.Add(-settings.ChangeTimeout)); stale != nil {
		if err := stripeFinishTeamSeatChange(ctx, stale, settings, now); err != nil {
			glog.Errorf("[stripe][team]seats of network %s: an earlier change could not be finished: %s\n", networkId, err)
			return refuse(teamSeatsRefusal(TeamSeatsErrorCodeBusy, "Another change of the seats isn't finished yet. Try again in a minute."))
		}
	}

	var plan *teamSeatsPlan
	var refusal *TeamCheckoutError
	var change *model.TeamSeatChange
	var waited []*model.WaitingTeamMember
	server.Tx(ctx, func(tx server.PgTx) {
		plan, refusal, change, waited = nil, nil, nil, nil
		if !model.LockTeamBillingInTx(ctx, tx, networkId) {
			refusal = teamSeatsRefusal(TeamCheckoutErrorCodeNotTeam, "Create a team before buying a team plan.")
			return
		}
		if plan, refusal = teamSeatsPlanInTx(ctx, tx, networkId, args.Seats, now); refusal != nil {
			return
		}
		if plan.seats != args.FromSeats || plan.nextSeats != args.FromNextSeats {
			refusal = teamSeatsRefusal(TeamSeatsErrorCodeChanged, "The seats have changed since you looked. Look again.")
			return
		}
		if args.Seats == plan.billedSeats {
			return
		}
		change = &model.TeamSeatChange{
			ChangeId:        server.NewId(),
			NetworkId:       networkId,
			SubscriptionRef: plan.stripe.SubscriptionRef,
			FromSeatCount:   plan.stripe.NextSeatCount,
			ToSeatCount:     plan.stripeSeats,
			UserId:          clientSession.ByJwt.UserId,
			CreateTime:      now,
		}
		if !model.AddTeamSeatChangeInTx(ctx, tx, change) {
			change = nil
			refusal = teamSeatsRefusal(TeamSeatsErrorCodeBusy, "Another change of the seats is running. Try again in a minute.")
			return
		}
		waited = model.ListWaitingTeamMembersInTx(ctx, tx, networkId)
	}, server.TxReadCommitted)
	if refusal != nil {
		return refuse(refusal)
	}
	if change == nil {
		// the seats are as asked for already
		return &TeamSeatsResult{Seats: plan.seats, NextSeats: plan.nextSeats}, nil
	}
	// from here on the change is the team's, not its request's: what Stripe did is written down whether or
	// not the person still waits for the answer. StripeTimeout bounds each step
	ctx = context.WithoutCancel(ctx)
	// a change that Stripe refused, or was never asked for, is over at once; one whose answer was
	// lost stays open for the next caller to finish
	release := func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.FinishTeamSeatChangeInTx(ctx, tx, change.ChangeId, teamSeatsNow().UTC())
		}, server.TxReadCommitted)
	}

	stripeCtx, cancel := context.WithTimeout(ctx, settings.StripeTimeout)
	defer cancel()
	sub, err := stripeDunningFetchSubscription(stripeCtx, plan.stripe.SubscriptionRef, stripeDunningSettingsFunc())
	if err != nil {
		release()
		glog.Errorf("[stripe][team]seats of network %s: %s\n", networkId, err)
		return refuse(teamSeatsRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage))
	}
	if !stripeTeamMarked(sub.Metadata) || sub.Metadata[stripeMetadataNetworkId] != networkId.String() || stripeSubscriptionTerminal(sub.Status) {
		release()
		return refuse(teamSeatsRefusal(TeamSeatsErrorCodeChanged, "The seats have changed since you looked. Look again."))
	}

	if 0 < plan.stripe.BaseSeatCount {
		// a change made at Stripe itself can be on its way here
		change.FromSeatCount = stripeTeamSubscriptionSeats(sub, plan.stripe.BaseSeatCount)
	}

	if plan.chargedSeats < args.Seats {
		// the person approved this amount, at this second
		quotedAt := time.Unix(args.ProrationTime, 0)
		if args.ProrationTime <= 0 || now.Before(quotedAt.Add(-time.Minute)) || quotedAt.Add(settings.QuoteTimeout).Before(now) || !plan.stripe.PeriodStartTime.Before(quotedAt.Add(time.Second)) {
			release()
			return refuse(teamSeatsRefusal(TeamSeatsErrorCodeQuoteExpired, "The price is no longer current. Look again."))
		}
		amount, currency, err := stripeTeamSeatsPreview(stripeCtx, plan, args.ProrationTime)
		if err != nil {
			release()
			glog.Errorf("[stripe][team]seats of network %s: %s\n", networkId, err)
			return refuse(teamSeatsRefusal(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage))
		}
		if amount != args.AmountNow || currency != args.Currency {
			release()
			return refuse(teamSeatsRefusal(TeamSeatsErrorCodeQuoteExpired, "The price is no longer current. Look again."))
		}
	}

	setErr := stripeSetTeamSeats(stripeCtx, plan, change, sub, args.ProrationTime)
	if setErr != nil {
		if stripePaymentRefused(setErr) {
			// Stripe changed nothing past the seats already paid for
			if syncErr := stripeFinishTeamSeatChange(ctx, change, settings, now); syncErr != nil {
				glog.Errorf("[stripe][team]seats of network %s after a refused payment: %s\n", networkId, syncErr)
			}
			return refuse(teamSeatsRefusal(TeamSeatsErrorCodePaymentFailed, "The payment didn't go through, so nothing was changed. Check the card and try again."))
		}
		glog.Errorf("[stripe][team]seats of network %s: the change is not confirmed: %s\n", networkId, setErr)
	}
	if err := stripeFinishTeamSeatChange(ctx, change, settings, now); err != nil {
		// Stripe's webhook, or the next change, finishes it
		glog.Errorf("[stripe][team]seats of network %s: %s\n", networkId, err)
		return refuse(teamSeatsRefusal(TeamSeatsErrorCodeBusy, "The change isn't confirmed yet. Look again in a minute."))
	}

	result := &TeamSeatsResult{}
	billedSeats, chargedSeats := int64(0), int64(0)
	server.Tx(ctx, func(tx server.PgTx) {
		result.Seats, result.NextSeats = 0, 0
		billedSeats, chargedSeats = 0, 0
		for _, seat := range model.LiveTeamSeatsWithQuery(ctx, tx, networkId, teamSeatsNow().UTC()) {
			result.Seats += seat.SeatCount
			chargedSeats += seat.ChargedSeatCount()
			if seat.Market == model.SubscriptionMarketStripe && seat.EndTime == nil {
				result.NextSeats += seat.RenewedSeatCount()
				billedSeats += seat.NextSeatCount
			} else {
				result.NextSeats += seat.SeatCount
				billedSeats += seat.SeatCount
			}
		}
		// also those whom Stripe's webhook let in before this change was written down
		result.AdmittedCount = model.CountSeatedTeamMembersInTx(ctx, tx, networkId, waited)
	}, server.TxReadCommitted)
	if setErr != nil && billedSeats != args.Seats {
		// Stripe didn't make the change
		return refuse(teamSeatsRefusal(TeamSeatsErrorCodeChanged, "The change didn't go through. Look at the seats again."))
	}
	if plan.chargedSeats < args.Seats && chargedSeats < args.Seats {
		// Stripe answered with no error, and holds other seats than asked for
		return refuse(teamSeatsRefusal(TeamSeatsErrorCodeChanged, "The seats have changed since you looked. Look again."))
	}
	return result, nil
}

// Asks Stripe for the plan's seats. Seats that are paid for already, removed earlier in this period,
// come back with no charge; those past them are charged at once from prorationTime, and Stripe
// changes nothing when that fails. Each request's key names the change and its step, so a repeat
// charges once.
func stripeSetTeamSeats(ctx context.Context, plan *teamSeatsPlan, change *model.TeamSeatChange, sub *stripeDunningSubscription, prorationTime int64) error {
	stripeApi := stripeClient()
	base := plan.stripe.BaseSeatCount
	item, priceId := stripeTeamSeatItem(sub, plan.stripe.YearTerm)
	if priceId == "" {
		return errors.New("no price for a further seat is configured")
	}
	update := func(step string, quantity int64, charge bool) error {
		params := &stripe.SubscriptionParams{}
		params.Context = ctx
		params.SetIdempotencyKey("team-seats/" + change.ChangeId.String() + "/" + step)
		if quantity == 0 && base == 0 {
			// Stripe bills nothing but these seats: its subscription ends with the period
			params.CancelAtPeriodEnd = stripe.Bool(true)
		} else {
			itemParams := &stripe.SubscriptionItemsParams{}
			if item != nil {
				itemParams.ID = stripe.String(item.Id)
			}
			if quantity == 0 {
				if item == nil {
					return nil
				}
				itemParams.Deleted = stripe.Bool(true)
			} else {
				itemParams.Quantity = stripe.Int64(quantity)
				if item == nil {
					itemParams.Price = stripe.String(priceId)
				}
			}
			params.Items = []*stripe.SubscriptionItemsParams{itemParams}
			if sub.CancelAtPeriodEnd && base == 0 {
				params.CancelAtPeriodEnd = stripe.Bool(false)
			}
			params.ProrationBehavior = stripe.String("none")
			if charge {
				params.ProrationBehavior = stripe.String("always_invoice")
				params.ProrationDate = stripe.Int64(prorationTime)
				params.PaymentBehavior = stripe.String("error_if_incomplete")
			}
		}
		updated, err := stripeApi.Subscriptions.Update(sub.Id, params)
		if err != nil {
			return err
		}
		if updated.ID != sub.Id {
			return errors.New("Stripe answered with another subscription")
		}
		if item == nil && updated.Items != nil {
			for _, held := range updated.Items.Data {
				if held != nil && held.Price != nil && held.Price.ID == priceId {
					item = &stripeDunningSubscriptionItem{Id: held.ID, Quantity: held.Quantity}
				}
			}
		}
		return nil
	}

	paid := plan.stripe.ChargedSeatCount() - base
	wanted := plan.stripeSeats - base
	if wanted <= paid {
		return update("set", wanted, false)
	}
	held := stripeTeamSeatItemQuantity(item)
	if sub.CancelAtPeriodEnd && base == 0 {
		// it ends with the period
		held = 0
	}
	if held < paid {
		if err := update("paid", paid, false); err != nil {
			return err
		}
	}
	err := update("add", wanted, true)
	if held < paid && stripeRequestRefused(err) {
		// the seats removed before stay removed, or the next period would charge for them
		if undoErr := update("undo", held, false); undoErr != nil {
			return fmt.Errorf("the seats removed before are back after a refused change (%v): %v", err, undoErr)
		}
	}
	return err
}

// Writes what Stripe holds after a change, and ends it. An error leaves the change open. The admin log
// has it first: only an open change is finished again, and its event is recorded once.
func stripeFinishTeamSeatChange(ctx context.Context, change *model.TeamSeatChange, settings *TeamSeatsSettings, now time.Time) error {
	readCtx, cancel := context.WithTimeout(ctx, settings.StripeTimeout)
	defer cancel()
	sub, err := stripeDunningFetchSubscription(readCtx, change.SubscriptionRef, stripeDunningSettingsFunc())
	if err != nil {
		return err
	}
	if stripeTeamSeatChangeMade(ctx, sub, change) {
		model.AddBillingSeatsEvent(ctx, change)
	}
	_, err = stripeSyncTeamSeatsInConn(nil, ctx, change.NetworkId, sub, change, now)
	return err
}

// Whether Stripe holds the seats that the change asked for.
func stripeTeamSeatChangeMade(ctx context.Context, sub *stripeDunningSubscription, change *model.TeamSeatChange) bool {
	if stripeSubscriptionTerminal(sub.Status) {
		return false
	}
	var seat *model.TeamSeat
	server.Tx(ctx, func(tx server.PgTx) {
		seat = model.GetTeamSeatInTx(ctx, tx, model.SubscriptionMarketStripe, sub.Id)
	}, server.TxReadCommitted)
	if seat == nil || seat.NetworkId != change.NetworkId {
		return false
	}
	if seat.BaseSeatCount == 0 && sub.CancelAtPeriodEnd {
		// seats alone that end keep their quantity: every one is removed, and none is kept
		return change.ToSeatCount == 0
	}
	return stripeTeamSubscriptionSeats(sub, seat.BaseSeatCount) == change.ToSeatCount
}

// Brings the Team's seats to what the subscription bills at Stripe: more than were charged for are
// paid now, since Stripe raises a quantity only once its charge went through, and add their share
// of this month's data; fewer are the next period's, also in a plan that is to end with this one,
// which Stripe can still renew. Seats whose payment went back stay ended while Stripe bills them
// (model.EndTeamCardPaymentInTx); once it doesn't, they can be bought again. change, when there is one, ends with it. A
// subscription with no seats row, whose first invoice is not credited yet, changes nothing.
// connOwner is the reconciliation run's session, which holds its lock; nil takes one of the pool.
func stripeSyncTeamSeatsInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, sub *stripeDunningSubscription, change *model.TeamSeatChange, now time.Time) (changed bool, _ error) {
	if stripeSubscriptionTerminal(sub.Status) {
		// customer.subscription.deleted ends it (team_stripe_events.go)
		if change != nil {
			server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
				model.FinishTeamSeatChangeInTx(ctx, tx, change.ChangeId, now)
			}, server.TxReadCommitted)
		}
		return false, nil
	}
	var returnErr error
	if r := server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			changed = false
			if returnErr = model.LockPaymentNetworkInTx(tx, ctx, networkId); returnErr != nil {
				return
			}
			if !model.LockTeamBillingInTx(ctx, tx, networkId) {
				return
			}
			if change != nil {
				model.FinishTeamSeatChangeInTx(ctx, tx, change.ChangeId, now)
			}
			seat := model.GetTeamSeatInTx(ctx, tx, model.SubscriptionMarketStripe, sub.Id)
			if seat == nil || seat.NetworkId != networkId || seat.EndTime != nil {
				return
			}
			seatCount := stripeTeamSubscriptionSeats(sub, seat.BaseSeatCount)
			renews := !sub.CancelAtPeriodEnd
			nextSeatCount := seatCount
			if !renews && seat.BaseSeatCount == 0 {
				// seats alone end by it: every one is removed
				nextSeatCount = 0
			}
			added := max(0, seatCount-seat.ChargedSeatCount())
			refunded := min(seat.RefundedSeatCount, max(0, seatCount-seat.SeatCount))
			if added == 0 && refunded == seat.RefundedSeatCount && seat.NextSeatCount == nextSeatCount && seat.Renews == renews {
				return
			}
			seat.SeatCount += added
			seat.RefundedSeatCount = refunded
			seat.NextSeatCount = nextSeatCount
			seat.Renews = renews
			server.Raise(model.PutTeamSeatInTx(ctx, tx, seat))
			server.Raise(model.GrantAddedTeamSeatsInTx(ctx, tx, seat, server.NewId().String(), added, now))
			// also with nothing added: a removed seat that is kept takes a join again
			model.AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now)
			changed = true
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return false, fmt.Errorf("the seats of team subscription %s: %v", sub.Id, r)
	}
	if errors.Is(returnErr, model.ErrPaymentNetworkNotFound) {
		return false, nil
	}
	if returnErr != nil {
		return false, returnErr
	}
	if changed {
		model.UpdateProNetworkInConn(connOwner, ctx, networkId)
		clearSubscriptionDetailsCached(ctx, networkId)
	}
	return changed, nil
}

// customer.subscription.updated of a Team subscription: its seats, or whether it renews, changed at
// Stripe, by this server or in Stripe's own pages. The current state, read from Stripe, decides. An
// error means Stripe delivers the event again.
func stripeHandleTeamSubscriptionUpdated(object json.RawMessage, clientSession *session.ClientSession) error {
	var updated struct {
		Id       string            `json:"id"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(object, &updated); err != nil {
		glog.Warningf("[stripe][team]could not parse the updated subscription: %s\n", err)
		return nil
	}
	if updated.Id == "" || !stripeTeamMarked(updated.Metadata) {
		return nil
	}
	ctx := clientSession.Ctx
	if !server.SidecarMg6Linked() {
		return errors.New("a team subscription's change: this binary does not link MG6")
	}
	sub, err := stripeDunningFetchSubscription(ctx, updated.Id, stripeDunningSettingsFunc())
	if err != nil {
		return err
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if !stripeTeamMarked(sub.Metadata) || err != nil {
		glog.Errorf("[stripe][team]a subscription changed and names no team\n")
		return nil
	}
	_, err = stripeSyncTeamSeatsInConn(nil, ctx, networkId, sub, nil, teamSeatsNow().UTC())
	return err
}
