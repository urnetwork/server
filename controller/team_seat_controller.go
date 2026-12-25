package controller

// A Team's bought seats at its routes and at Stripe (DESIGN.md 20.9's Seats on GitHub's model, 20.14; owner decisions
// 911, 929; PAY-6). model/team_seat_model.go holds what is paid, held and waiting.
//
//	GET  /network/team-seats          the seats and the joins that wait: an Owner, an Admin or a Billing admin. Who
//	                                  waits is named to the roles that see the Team's members; a Billing admin reads
//	                                  how many wait
//	POST /network/team-seat-quote     {seats}: what that many further seats cost now, prorated to the period's end by
//	                                  Stripe's own preview, and what they add to each renewal. It charges nothing
//	POST /network/team-seat-approve   {order_id}: buys the quote. Stripe charges at once; a refused card buys nothing.
//	                                  An approval whose answer was lost is sent again, and charges once
//	POST /network/team-seat-remove    {seats, renews}: lowers what renews at the period's end, with no refund. The
//	                                  seats stay paid until then and go to no new join
//	POST /network/team-seat-checkout  {seats}: the first further seats of a Team whose included ones a store bills, at
//	                                  a Stripe checkout (team_seat_checkout.go)
//
// The last four ask the billing role (RolePermissionBilling: an Owner or a Billing admin) at the route's gate and
// again here, of a person signed in: no API key and no client token buys a seat.
//
// Further seats are one licensed item of the Team's Stripe subscription, at team.price_usd.seat, whose quantity is the
// seats that renew. Adding sets the quantity with an invoice at once (proration_behavior always_invoice,
// payment_behavior error_if_incomplete, so a card that fails changes nothing); removing sets it with no proration. An
// order's Stripe idempotency key is its id, and one order of a network is at Stripe at a time, so two people who
// approve at once buy what each read or are told that the seats changed.
//
// A Team granted by hand has no seat to buy, and x402's Teams buy theirs by x402 (model/team_x402_model.go). The
// yearly prices of §20.4 are read and not sold: a yearly base cannot share a subscription with the monthly overage
// meter. Each refuses with its reason.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v85"
	stripeinvoice "github.com/stripe/stripe-go/v85/invoice"
	stripesub "github.com/stripe/stripe-go/v85/subscription"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of the seat routes.
type TeamSeatControllerSettings struct {
	// Bounds one request's Stripe reads and its one write.
	StripeTimeout time.Duration
	// How long an order whose answer was lost stays pending before Stripe's quantity decides it: 2 minutes. No write of
	// it begins in the last StripeTimeout of them, so none is still under way then.
	PendingTimeout time.Duration
	// Bounds recording what Stripe answered to an order, whose person may have left by then: 5 seconds. Past it the
	// order waits for its approval sent again, the invoice's event or the reconciler.
	RecordTimeout time.Duration
	Seats         *model.TeamSeatSettings
}

// The defaults, the only place one is set.
func DefaultTeamSeatControllerSettings() *TeamSeatControllerSettings {
	return &TeamSeatControllerSettings{
		StripeTimeout:  15 * time.Second,
		PendingTimeout: 2 * time.Minute,
		RecordTimeout:  5 * time.Second,
		Seats:          model.DefaultTeamSeatSettings(),
	}
}

// The settings and the clock the seat routes run with. Replaceable only by tests.
var teamSeatSettingsFunc = DefaultTeamSeatControllerSettings
var teamSeatNow = server.NowUtc

// Why a seat route refused, beside the PurchaseErrorCode* it shares with the checkouts.
const (
	// this Team buys no seat here
	TeamSeatErrorCodeNotSold = "seats_not_sold"
	// no Stripe subscription has the Team's further seats yet: a checkout sells the first
	TeamSeatErrorCodeCheckout = "seats_checkout"
	// the seats, or the quote's amount, are not what the caller read: read them again
	TeamSeatErrorCodeChanged = "seats_changed"
	// another seat purchase of the Team is being charged
	TeamSeatErrorCodeBusy = "seats_busy"
	// people hold the seats that would go
	TeamSeatErrorCodeHeld = "seats_held"
	// some of the seats asked for are paid already and some are not: keep the paid ones first
	TeamSeatErrorCodeKeepFirst = "seats_keep_first"
	// the Team's last invoice is unpaid
	TeamSeatErrorCodePaymentDue = "payment_due"
	// the quote is not one of this Team
	TeamSeatErrorCodeNoQuote = "no_quote"
)

// A seat route's refusal, as its answer carries it.
type TeamSeatError struct {
	// a TeamSeatErrorCode* or a PurchaseErrorCode*
	Code    string `json:"code"`
	Message string `json:"message"`
}

// A refusal of its code and text.
func teamSeatError(code string, message string) *TeamSeatError {
	return &TeamSeatError{Code: code, Message: message}
}

// The refusals' fixed text, which names no id.
const teamSeatNotSoldMessage = "This team's plan has no seats to add here."
const teamSeatCheckoutMessage = "A store bills this team's first seats. Buy its first further seat at ur.io's checkout."
const teamSeatChangedMessage = "The team's seats changed. Read them again."
const teamSeatStripeMessage = "The payment service did not answer. Try again."

// ----- what Stripe holds -----

// The subscription's further seats as Stripe's raw answer gives them, or nil where it lists no items.
func teamSeatReadingOf(networkId server.Id, sub *stripeDunningSubscription, seatPriceId string, basePriceId string) *model.TeamSeatReading {
	if sub == nil || sub.Items == nil || seatPriceId == "" {
		return nil
	}
	reading := &model.TeamSeatReading{NetworkId: networkId, SubscriptionId: sub.Id, SeatsOnly: stripeTeamSeatsOnly(sub.Metadata),
		Current: sub.Status == "active" || sub.Status == "trialing"}
	periodEnd := sub.CurrentPeriodEnd
	for _, item := range sub.Items.Data {
		if item == nil || item.Price == nil {
			continue
		}
		switch item.Price.Id {
		case seatPriceId:
			reading.ItemId, reading.Quantity = item.Id, item.Quantity
			periodEnd = max(periodEnd, item.CurrentPeriodEnd)
		case basePriceId:
			periodEnd = max(periodEnd, item.CurrentPeriodEnd)
		}
	}
	if periodEnd <= 0 {
		return nil
	}
	reading.PeriodEndTime = time.Unix(periodEnd, 0).UTC()
	return reading
}

// The reading a paid invoice records: the subscription's quantity now, and the seats the invoice billed for the same
// period. An invoice of an older period says nothing of this one's.
func teamSeatReadingOfInvoice(credit *stripeInvoiceCredit, sub *stripeDunningSubscription) *model.TeamSeatReading {
	prices := stripeTeamPrices()
	reading := teamSeatReadingOf(credit.networkId, sub, prices.Seats, prices.Base)
	if reading != nil && credit.team != nil && credit.team.seatPeriodEnd.Equal(reading.PeriodEndTime) {
		reading.PaidSeatCount = credit.team.seatCount
	}
	return reading
}

// The same of stripe-go's subscription.
func teamSeatReadingOfSubscription(networkId server.Id, sub *stripe.Subscription) *model.TeamSeatReading {
	raw := &stripeDunningSubscription{Id: sub.ID, Status: string(sub.Status), Metadata: sub.Metadata, Items: &stripeSubscriptionItems{}}
	if sub.Items != nil {
		for _, item := range sub.Items.Data {
			if item == nil || item.Price == nil {
				continue
			}
			raw.Items.Data = append(raw.Items.Data, &stripeSubscriptionItem{
				Id: item.ID, Price: &StripeLineItemProduct{Id: item.Price.ID}, Quantity: item.Quantity, CurrentPeriodEnd: item.CurrentPeriodEnd,
			})
		}
	}
	prices := stripeTeamPrices()
	return teamSeatReadingOf(networkId, raw, prices.Seats, prices.Base)
}

// The hourly reconciler's part (reconcileStripeTeamSubscriptions), on its connection: a seat whose approval, removal or
// invoice event was lost.
func teamSeatReconcileInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, sub *stripeDunningSubscription, now time.Time) {
	prices := stripeTeamPrices()
	if reading := teamSeatReadingOf(networkId, sub, prices.Seats, prices.Base); reading != nil {
		model.ReconcileTeamSeatsInConn(connOwner, ctx, reading, teamSeatSettingsFunc().PendingTimeout, now)
	}
}

// ----- the caller -----

// The signed-in person's standing in a Team on the team tier: 503 without the seats' group, 403 for a credential that
// is no person's own and for a role that neither manages members nor pays, 402 outside the tier.
func teamSeatCaller(clientSession *session.ClientSession) (*model.TeamSeatCaller, error) {
	if !server.SidecarTeamSeatLinked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, teamCheckoutUnavailableMessage)
	}
	return model.GetTeamSeatCaller(clientSession)
}

// teamSeatCaller of a person who may buy and remove seats, 403 for any other role.
func teamSeatPayer(clientSession *session.ClientSession) (*model.TeamSeatCaller, error) {
	caller, err := teamSeatCaller(clientSession)
	if err == nil && !caller.Billing {
		err = fmt.Errorf("%d %s", http.StatusForbidden, model.TeamSeatBillingRefusedMessage)
	}
	return caller, err
}

// ----- GET /network/team-seats -----

// The Team's seats as the caller's role reads them.
type GetNetworkTeamSeatsResult struct {
	Seats *model.TeamSeatsState `json:"seats"`
	// What one further seat costs, in USD a month, and whether this Team can buy one here now.
	SeatUsd float64 `json:"seat_usd,omitempty"`
	Sold    bool    `json:"sold"`
	// The next one is bought at a checkout (team-seat-checkout), not by a quote's approval: a store bills the Team's
	// included seats, and no Stripe subscription has further ones yet.
	Checkout bool `json:"checkout,omitempty"`
	// The caller may approve a seat.
	MayApprove bool `json:"may_approve"`
	// The roles that may.
	ApproverRoles []model.NetworkMemberRole `json:"approver_roles"`
}

// GET /network/team-seats. It reads Postgres alone, and asks Stripe nothing.
func GetNetworkTeamSeats(clientSession *session.ClientSession) (*GetNetworkTeamSeatsResult, error) {
	caller, err := teamSeatCaller(clientSession)
	if err != nil {
		return nil, err
	}
	config := &model.Pro().Team
	result := &GetNetworkTeamSeatsResult{
		Seats:         model.GetTeamSeatsState(clientSession.Ctx, caller, teamSeatSettingsFunc().Seats, teamSeatNow()),
		SeatUsd:       config.PriceSeatUsd,
		MayApprove:    caller.Billing,
		ApproverRoles: model.TeamSeatApproverRoles(),
	}
	if 0 < config.PriceSeatUsd && stripeTeamPrices().Seats != "" {
		result.Sold = model.GetTeamSeatContract(clientSession.Ctx, caller.NetworkId, 0) != nil
		if !result.Sold {
			result.Checkout = model.TeamStoreLive(clientSession.Ctx, caller.NetworkId, teamSeatNow())
			result.Sold = result.Checkout
		}
	}
	return result, nil
}

// ----- POST /network/team-seat-quote -----

// How Stripe charges a change of quantity: at once, prorated, only if the card pays; or with no proration.
const (
	teamSeatProrationInvoice = "always_invoice"
	teamSeatProrationNone    = "none"
	teamSeatPaymentOrNothing = "error_if_incomplete"
)

// What a person asks the price of.
type QuoteTeamSeatsArgs struct {
	// The further seats to add, 1 or more.
	Seats int64 `json:"seats"`
}

// A quote, or why there is none.
type QuoteTeamSeatsResult struct {
	// What an approval names, and until when it may.
	OrderId    *server.Id `json:"order_id,omitempty"`
	ExpireTime *time.Time `json:"expire_time,omitempty"`
	Seats      int64      `json:"seats,omitempty"`
	// Charged at the approval, in US cents, tax included, prorated to PeriodEndTime; 0 for seats already paid to it.
	AmountCents int64 `json:"amount_cents"`
	// What they add to each renewal after it, in US cents.
	RenewCents    int64          `json:"renew_cents"`
	PeriodEndTime *time.Time     `json:"period_end_time,omitempty"`
	Error         *TeamSeatError `json:"error,omitempty"`
}

// The Stripe subscription the Team's further seats are bought on, or, with removeSeatCount past zero, removed from, and
// its seats as Stripe holds them now, recorded here; or why a seat cannot be bought or removed now.
func teamSeatStripeState(ctx context.Context, networkId server.Id, removeSeatCount int64, settings *TeamSeatControllerSettings) (*stripe.Subscription, *model.TeamSeatReading, *TeamSeatError) {
	contract := model.GetTeamSeatContract(ctx, networkId, removeSeatCount)
	if contract == nil {
		if model.TeamStoreLive(ctx, networkId, teamSeatNow()) {
			return nil, nil, teamSeatError(TeamSeatErrorCodeCheckout, teamSeatCheckoutMessage)
		}
		return nil, nil, teamSeatError(TeamSeatErrorCodeNotSold, teamSeatNotSoldMessage)
	}
	sub, reading, refusal := teamSeatReadStripe(ctx, networkId, contract.SubscriptionId)
	if refusal != nil {
		return nil, nil, refusal
	}
	if model.ReconcileTeamSeatsInConn(nil, ctx, reading, settings.PendingTimeout, teamSeatNow()) {
		return nil, nil, teamSeatError(TeamSeatErrorCodeBusy, model.ErrTeamSeatOrderBusy.Error())
	}
	return sub, reading, nil
}

// Why no further seat is sold: pro.yml or stripe.yml has no price for one, or Stripe's amount is not pro.yml's, which is
// never sold.
func teamSeatPriceRefusal(ctx context.Context) *TeamSeatError {
	config := &model.Pro().Team
	seatPriceId := stripeTeamPrices().Seats
	if config.PriceSeatUsd <= 0 || seatPriceId == "" {
		glog.Errorf("[stripe][team]no seat price configured\n")
		return teamSeatError(PurchaseErrorCodePlanUnavailable, teamSeatNotSoldMessage)
	}
	mismatch, err := stripeTeamVerifyPrices(ctx, stripeApiToken(), []*stripeTeamCheckoutItem{{item: stripeTeamItemSeats, priceId: seatPriceId}}, config)
	if err != nil {
		glog.Errorf("[stripe][team]seats: could not read the seat price: %s\n", err)
		return teamSeatError(PurchaseErrorCodeStartFailed, teamSeatStripeMessage)
	}
	if mismatch != "" {
		glog.Errorf("[stripe][team]seats refused: %s\n", mismatch)
		return teamSeatError(PurchaseErrorCodePlanUnavailable, teamSeatNotSoldMessage)
	}
	return nil
}

// This process's Stripe API for a Team's seats, whose refusals hold nothing of the payer once they are printed. One of a
// card can name its holder, so stripe-go's own log, which writes a refusal itself, is off here.
func teamSeatStripeBackend() stripe.Backend {
	backend := stripe.GetBackend(stripe.APIBackend)
	if shared, ok := backend.(*stripe.BackendImplementation); ok {
		silent := *shared
		silent.LeveledLogger = &stripe.LeveledLogger{Level: stripe.LevelNull}
		backend = &silent
	}
	return &computeStripeBackend{Backend: backend}
}

// The Team's subscription at Stripe and its seats, or why neither can be read or changed now. refusal is start_failed
// where Stripe did not answer, and says nothing of the subscription then.
func teamSeatReadStripe(ctx context.Context, networkId server.Id, subscriptionId string) (*stripe.Subscription, *model.TeamSeatReading, *TeamSeatError) {
	params := &stripe.SubscriptionParams{}
	params.Context = ctx
	client := stripesub.Client{B: teamSeatStripeBackend(), Key: stripeApiToken()}
	sub, err := client.Get(subscriptionId, params)
	if err != nil || sub.ID != subscriptionId || !stripeTeamMarked(sub.Metadata) || sub.Metadata[stripeMetadataNetworkId] != networkId.String() {
		glog.Errorf("[stripe][team]seats: could not read the subscription of network %s: %v\n", networkId, err)
		return nil, nil, teamSeatError(PurchaseErrorCodeStartFailed, teamSeatStripeMessage)
	}
	switch sub.Status {
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing:
	case stripe.SubscriptionStatusPastDue, stripe.SubscriptionStatusUnpaid, stripe.SubscriptionStatusIncomplete:
		return nil, nil, teamSeatError(TeamSeatErrorCodePaymentDue, "The team's last payment did not go through. Update the payment method at ur.io first.")
	default:
		return nil, nil, teamSeatError(TeamSeatErrorCodeNotSold, teamSeatNotSoldMessage)
	}
	reading := teamSeatReadingOfSubscription(networkId, sub)
	if reading == nil {
		glog.Errorf("[stripe][team]seats: the subscription of network %s names no period\n", networkId)
		return nil, nil, teamSeatError(PurchaseErrorCodeStartFailed, teamSeatStripeMessage)
	}
	return sub, reading, nil
}

// The route's answer (see the file header). A refusal is a 200 with Error, and so are the next two routes'.
func QuoteTeamSeats(args *QuoteTeamSeatsArgs, clientSession *session.ClientSession) (*QuoteTeamSeatsResult, error) {
	caller, err := teamSeatPayer(clientSession)
	if err != nil {
		return nil, err
	}
	refuse := func(refusal *TeamSeatError) (*QuoteTeamSeatsResult, error) {
		return &QuoteTeamSeatsResult{Error: refusal}, nil
	}
	settings := teamSeatSettingsFunc()
	if args.Seats < 1 || settings.Seats.OrderSeatMaxCount < args.Seats {
		return refuse(teamSeatError(PurchaseErrorCodeInvalidRequest, fmt.Sprintf("Add 1 to %d seats at a time.", settings.Seats.OrderSeatMaxCount)))
	}
	ctx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	sub, reading, refusal := teamSeatStripeState(ctx, caller.NetworkId, 0, settings)
	if refusal == nil {
		refusal = teamSeatPriceRefusal(ctx)
	}
	if refusal != nil {
		return refuse(refusal)
	}
	held := model.GetTeamSeatSubscription(ctx, caller.NetworkId, sub.ID)
	if held == nil {
		return refuse(teamSeatError(TeamSeatErrorCodeChanged, teamSeatChangedMessage))
	}
	now := teamSeatNow().UTC().Truncate(time.Second)
	order := &model.TeamSeatOrder{
		OrderId:        server.NewId(),
		NetworkId:      caller.NetworkId,
		SubscriptionId: sub.ID,
		QuoteUserId:    caller.UserId,
		FromSeatCount:  held.RenewSeatCount,
		ToSeatCount:    held.RenewSeatCount + args.Seats,
		PaidSeatCount:  held.SeatCount,
		ProrationTime:  now,
		PeriodEndTime:  held.PeriodEndTime,
		State:          model.TeamSeatOrderQuoted,
		CreateTime:     now,
	}
	if keep := held.SeatCount - held.RenewSeatCount; 0 < keep && keep < args.Seats {
		return refuse(teamSeatError(TeamSeatErrorCodeKeepFirst, fmt.Sprintf(
			"%d removed seat(s) are paid until %s. Keep those first, at no charge, then add more.", keep, held.PeriodEndTime.Format(time.DateOnly))))
	}
	if !order.Keeps() {
		item := &stripe.InvoiceCreatePreviewSubscriptionDetailsItemParams{Quantity: stripe.Int64(order.ToSeatCount)}
		if reading.ItemId != "" {
			item.ID = stripe.String(reading.ItemId)
		} else {
			item.Price = stripe.String(stripeTeamPrices().Seats)
		}
		params := &stripe.InvoiceCreatePreviewParams{
			Subscription: stripe.String(sub.ID),
			SubscriptionDetails: &stripe.InvoiceCreatePreviewSubscriptionDetailsParams{
				Items:             []*stripe.InvoiceCreatePreviewSubscriptionDetailsItemParams{item},
				ProrationBehavior: stripe.String(teamSeatProrationInvoice),
				ProrationDate:     stripe.Int64(order.ProrationTime.Unix()),
			},
		}
		params.Context = ctx
		client := stripeinvoice.Client{B: teamSeatStripeBackend(), Key: stripeApiToken()}
		preview, err := client.CreatePreview(params)
		if err != nil || preview.Currency != stripe.CurrencyUSD || preview.Total < 0 {
			glog.Errorf("[stripe][team]seats: could not preview a seat of network %s: %v\n", caller.NetworkId, err)
			return refuse(teamSeatError(PurchaseErrorCodeStartFailed, teamSeatStripeMessage))
		}
		order.AmountCents = preview.Total
	}
	model.AddTeamSeatQuote(ctx, order, settings.Seats.QuoteRetention)
	expireTime := now.Add(settings.Seats.QuoteTimeout)
	return &QuoteTeamSeatsResult{
		OrderId:       &order.OrderId,
		ExpireTime:    &expireTime,
		Seats:         args.Seats,
		AmountCents:   order.AmountCents,
		RenewCents:    int64(model.Pro().Team.PriceSeatUsd*100+0.5) * args.Seats,
		PeriodEndTime: &order.PeriodEndTime,
	}, nil
}

// ----- POST /network/team-seat-approve -----

// The approval of a quote.
type ApproveTeamSeatsArgs struct {
	// The quote the person read.
	OrderId server.Id `json:"order_id"`
}

// What the approval bought, or why nothing.
type ApproveTeamSeatsResult struct {
	// The seats are the Team's.
	Paid bool `json:"paid"`
	// The Team's seats after it, and how many waiting joins it let in.
	Seats      *model.TeamSeatsState `json:"seats,omitempty"`
	LetInCount int                   `json:"let_in_count,omitempty"`
	Error      *TeamSeatError        `json:"error,omitempty"`
}

// The route's answer. The same approval sent again finds the order as its first copy left it, so it charges nothing twice,
// and what Stripe did is recorded even where the person who approved is gone by then.
func ApproveTeamSeats(args *ApproveTeamSeatsArgs, clientSession *session.ClientSession) (*ApproveTeamSeatsResult, error) {
	caller, err := teamSeatPayer(clientSession)
	if err != nil {
		return nil, err
	}
	settings := teamSeatSettingsFunc()
	refuse := func(refusal *TeamSeatError) (*ApproveTeamSeatsResult, error) {
		return &ApproveTeamSeatsResult{Error: refusal}, nil
	}
	paid := func(letInCount int) (*ApproveTeamSeatsResult, error) {
		return &ApproveTeamSeatsResult{
			Paid:       true,
			Seats:      model.GetTeamSeatsState(clientSession.Ctx, caller, settings.Seats, teamSeatNow()),
			LetInCount: letInCount,
		}, nil
	}
	changed := teamSeatError(TeamSeatErrorCodeChanged, "The seats or the price changed since the quote. Ask for a new one.")
	declined := teamSeatError(PurchaseErrorCodeCardDeclined, "The payment did not go through, so no seat was added.")
	unknown := teamSeatError(PurchaseErrorCodeStartFailed, "The payment service did not confirm the seats. Approve again to check: they are charged once.")

	order, err := model.BeginTeamSeatOrder(clientSession.Ctx, caller.NetworkId, args.OrderId, caller.UserId, settings.Seats.QuoteTimeout, teamSeatNow())
	switch {
	case errors.Is(err, model.ErrTeamSeatOrderNotFound):
		return refuse(teamSeatError(TeamSeatErrorCodeNoQuote, err.Error()))
	case errors.Is(err, model.ErrTeamSeatOrderStale):
		return refuse(changed)
	case errors.Is(err, model.ErrTeamSeatOrderBusy):
		return refuse(teamSeatError(TeamSeatErrorCodeBusy, err.Error()))
	case err != nil:
		return nil, err
	case order.State == model.TeamSeatOrderDone:
		return paid(0)
	case order.State == model.TeamSeatOrderDeclined:
		return refuse(declined)
	}

	// Stripe's quantity first: this approval may be the second of an order whose answer was lost
	ctx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	sub, reading, refusal := teamSeatReadStripe(ctx, order.NetworkId, order.SubscriptionId)
	switch {
	case refusal != nil && refusal.Code == PurchaseErrorCodeStartFailed:
		return refuse(unknown)
	case refusal != nil:
		model.DeclineTeamSeatOrder(clientSession.Ctx, order, teamSeatNow())
		return refuse(refusal)
	case reading.Quantity == order.ToSeatCount:
		return paid(len(model.RecordTeamSeatReading(clientSession.Ctx, reading, teamSeatNow())))
	case reading.Quantity != order.FromSeatCount || !teamSeatNow().Before(order.UpdateTime.Add(settings.PendingTimeout)):
		model.DeclineTeamSeatOrder(clientSession.Ctx, order, teamSeatNow())
		model.RecordTeamSeatReading(clientSession.Ctx, reading, teamSeatNow())
		return refuse(changed)
	case !teamSeatNow().Before(order.UpdateTime.Add(settings.PendingTimeout - settings.StripeTimeout)):
		// a write begun now could reach Stripe after its quantity decided the order, and charge for one that is over
		return refuse(unknown)
	}
	sub, err = teamSeatSetQuantity(ctx, order, reading.ItemId)
	recordCtx, endRecord := teamSeatRecordContext(clientSession, settings)
	defer endRecord()
	if err != nil {
		stripeErr, refused := teamSeatRefusal(err)
		if !refused {
			// Stripe may have charged: the order stays pending, and this approval sent again, the invoice's event or
			// the reconciler finds which
			glog.Errorf("[stripe][team]seat order %s of network %s has no answer\n", order.OrderId, order.NetworkId)
			return refuse(unknown)
		}
		model.DeclineTeamSeatOrder(recordCtx, order, teamSeatNow())
		glog.Infof("[stripe][team]seat order %s of network %s refused (%d %s)\n", order.OrderId, order.NetworkId, stripeErr.HTTPStatusCode, stripeErr.Code)
		return refuse(declined)
	}
	reading = teamSeatReadingOfSubscription(order.NetworkId, sub)
	if reading == nil || reading.Quantity != order.ToSeatCount {
		glog.Errorf("[stripe][team]seat order %s of network %s: Stripe's answer is not the order's\n", order.OrderId, order.NetworkId)
		return refuse(unknown)
	}
	letInMemberIds := model.RecordTeamSeatReading(recordCtx, reading, teamSeatNow())
	glog.Infof("[stripe][team]network %s has %d further seat(s)\n", order.NetworkId, order.ToSeatCount)
	return paid(len(letInMemberIds))
}

// Whether Stripe's error says that the order changed nothing: a refusal of its own, and neither a request of the same
// key still running, a limit nor a key used before.
func teamSeatRefusal(err error) (stripeErr *stripe.Error, refused bool) {
	if !errors.As(err, &stripeErr) || stripeErr.Type == stripe.ErrorTypeIdempotency {
		return stripeErr, false
	}
	switch stripeErr.HTTPStatusCode {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return stripeErr, true
	}
	return stripeErr, false
}

// The time what Stripe answered to an order has to be recorded in, whether or not the person who sent it still waits: a
// charged seat is the Team's, and a refused order is over.
func teamSeatRecordContext(clientSession *session.ClientSession, settings *TeamSeatControllerSettings) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(clientSession.Ctx), settings.RecordTimeout)
}

// Sets the seats' quantity at Stripe to the order's, under the order's own idempotency key: new seats are charged at
// once, prorated as they were quoted, and seats kept or removed cost and refund nothing. itemId is the seats' item, or
// empty where the subscription has none yet. Once begun, the write is the order's and not the request's: it ends at
// ctx's deadline, and not with the connection of a person who left.
func teamSeatSetQuantity(ctx context.Context, order *model.TeamSeatOrder, itemId string) (*stripe.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	writeCtx := context.WithoutCancel(ctx)
	if deadline, bounded := ctx.Deadline(); bounded {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithDeadline(writeCtx, deadline)
		defer cancel()
	}
	item := &stripe.SubscriptionItemsParams{Quantity: stripe.Int64(order.ToSeatCount)}
	if itemId != "" {
		item.ID = stripe.String(itemId)
	} else {
		item.Price = stripe.String(stripeTeamPrices().Seats)
	}
	params := &stripe.SubscriptionParams{
		Items:             []*stripe.SubscriptionItemsParams{item},
		ProrationBehavior: stripe.String(teamSeatProrationNone),
	}
	if !order.Keeps() {
		params.ProrationBehavior = stripe.String(teamSeatProrationInvoice)
		params.ProrationDate = stripe.Int64(order.ProrationTime.Unix())
		params.PaymentBehavior = stripe.String(teamSeatPaymentOrNothing)
	}
	params.Context = writeCtx
	params.SetIdempotencyKey("team-seat/" + order.OrderId.String())
	client := stripesub.Client{B: teamSeatStripeBackend(), Key: stripeApiToken()}
	sub, err := client.Update(order.SubscriptionId, params)
	if err == nil && sub.ID != order.SubscriptionId {
		err = errors.New("Stripe answered another subscription")
	}
	return sub, err
}

// ----- POST /network/team-seat-remove -----

// Which seats stop renewing.
type RemoveTeamSeatsArgs struct {
	// The further seats that stop renewing, 1 or more.
	Seats int64 `json:"seats"`
	// The renewing seats the person read (TeamSeatsState.Renews), so a repeated request removes nothing twice.
	Renews int64 `json:"renews"`
}

// Whether they do, and the Team's seats after it.
type RemoveTeamSeatsResult struct {
	Removed bool                  `json:"removed"`
	Seats   *model.TeamSeatsState `json:"seats,omitempty"`
	Error   *TeamSeatError        `json:"error,omitempty"`
}

// The route's answer. A copy of a removal that was made reads other renewing seats than its person did, and removes none.
func RemoveTeamSeats(args *RemoveTeamSeatsArgs, clientSession *session.ClientSession) (*RemoveTeamSeatsResult, error) {
	caller, err := teamSeatPayer(clientSession)
	if err != nil {
		return nil, err
	}
	refuse := func(refusal *TeamSeatError) (*RemoveTeamSeatsResult, error) {
		return &RemoveTeamSeatsResult{Error: refusal}, nil
	}
	if args.Seats < 1 {
		return refuse(teamSeatError(PurchaseErrorCodeInvalidRequest, "Remove 1 seat or more."))
	}
	settings := teamSeatSettingsFunc()
	ctx, cancel := context.WithTimeout(clientSession.Ctx, settings.StripeTimeout)
	defer cancel()
	_, reading, refusal := teamSeatStripeState(ctx, caller.NetworkId, args.Seats, settings)
	if refusal != nil {
		return refuse(refusal)
	}
	if reading.Quantity < args.Seats {
		return refuse(teamSeatError(PurchaseErrorCodeInvalidRequest, fmt.Sprintf("The team has %d further seat(s) to remove.", reading.Quantity)))
	}
	seats, order := model.BeginTeamSeatRemoval(ctx, caller.NetworkId, reading.SubscriptionId, caller.UserId, args.Seats, args.Renews, teamSeatNow())
	switch {
	case order != nil:
	case seats.RenewCount() != args.Renews:
		return refuse(teamSeatError(TeamSeatErrorCodeChanged, teamSeatChangedMessage))
	case seats.RenewCount()-args.Seats < seats.UsedCount:
		return refuse(teamSeatError(TeamSeatErrorCodeHeld, sidecar.LimitSentence(&sidecar.QuotaRefusal{
			LimitKey: model.TeamSeatLimitKey, Limit: seats.RenewCount(), Used: seats.UsedCount,
		})+" Remove a person first."))
	default:
		return refuse(teamSeatError(TeamSeatErrorCodeBusy, model.ErrTeamSeatOrderBusy.Error()))
	}
	sub, err := teamSeatSetQuantity(ctx, order, reading.ItemId)
	recordCtx, endRecord := teamSeatRecordContext(clientSession, settings)
	defer endRecord()
	if err != nil {
		glog.Errorf("[stripe][team]seats: could not lower the seats of network %s\n", caller.NetworkId)
		if _, refused := teamSeatRefusal(err); refused {
			// nothing changed at Stripe, so what renewed still does
			model.DeclineTeamSeatOrder(recordCtx, order, teamSeatNow())
			model.RecordTeamSeatReading(recordCtx, reading, teamSeatNow())
		}
		return refuse(teamSeatError(PurchaseErrorCodeStartFailed, teamSeatStripeMessage))
	}
	if after := teamSeatReadingOfSubscription(caller.NetworkId, sub); after != nil {
		model.RecordTeamSeatReading(recordCtx, after, teamSeatNow())
	}
	glog.Infof("[stripe][team]network %s keeps %d further seat(s) at its renewal\n", caller.NetworkId, order.ToSeatCount)
	return &RemoveTeamSeatsResult{
		Removed: true,
		Seats:   model.GetTeamSeatsState(clientSession.Ctx, caller, settings.Seats, teamSeatNow()),
	}, nil
}
