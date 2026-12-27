package controller

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// GET /network/team-billing: what the page that sells a Team (DESIGN-UI.md A4) and the seats of its
// admins' pages (TM1 to TM3) are drawn from. A network that is no Team yet reads the offers alone;
// the Owner or a Billing admin of a Team reads its plan too, by the role gate.
//
// It carries what can be bought and where, never a price an app should show where a store names its
// own: the prices here are Stripe's, for ur.io, the desktop apps and ur. An offer that is not there
// is not for sale, and the page says so.

func init() {
	// `ur admin team` runs these by a one-command admin token, each spent once
	// (model.RunAdminCommandOnce). Making the network a team is no such command: that is the owner's
	// own signed-in act (model/network_team_model.go)
	session.RegisterAdminCommandRoute(http.MethodGet, "/network/team-billing")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/team-checkout")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/team-seats-quote")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/team-seats")
}

type NetworkTeamBillingResult struct {
	// the network is a team
	Team bool `json:"team"`
	// what bills it now, oldest first; none for a Team with no plan
	Subscriptions []*NetworkTeamSubscription `json:"subscriptions"`
	Seats         *NetworkTeamBillingSeats   `json:"seats,omitempty"`
	// the last payment failed: nothing is added until it is made
	PaymentDue bool `json:"payment_due,omitempty"`
	// what can be bought now; absent while the plan isn't for sale
	Offer *NetworkTeamOffer `json:"offer,omitempty"`
	// what each paid seat adds to the storage with us that no credit pays for, all seats together
	// (owner decision 1341); absent while seats add none
	SeatStorageByteCount int64 `json:"seat_storage_byte_count,omitempty"`
	// why there is no offer, where it is for this network alone: own_storage, its own devices hold its log
	// (model.NetworkPlanSaleCheck). A store's purchase starts from the offer too, so none is taken
	NotForSale string `json:"not_for_sale,omitempty"`
	// beside own_storage, a device can move the network's log and files here (network_log_move_controller.go): the offer
	// then says what the Team costs once they are here, and no purchase is taken before
	Move bool `json:"move,omitempty"`
	// each Pro that runs, and what becomes of it when the Team is bought
	Pro []*NetworkTeamPro `json:"pro,omitempty"`
}

type NetworkTeamSubscription struct {
	// stripe, apple, google or x402
	Market string `json:"market"`
	// month or year
	Term  string `json:"term"`
	Seats int64  `json:"seats"`
	// the seats of the next period, 0 when it does not renew
	NextSeats int64     `json:"next_seats"`
	Renews    bool      `json:"renews"`
	EndTime   time.Time `json:"period_end_time"`
	// Stripe ended it, and only its paid time runs on: a plan can be bought again already (TeamCheckout)
	Ended bool `json:"ended,omitempty"`
	// transfer past the pool is billed, rather than stopped
	Metered bool `json:"metered,omitempty"`
}

type NetworkTeamBillingSeats struct {
	Paid int64 `json:"paid"`
	Used int64 `json:"used"`
	// how many wait for a seat
	Waiting int64 `json:"waiting"`
	// the seats of the next period
	Next int64 `json:"next"`
	// the fewest seats a removal can leave
	Least int64 `json:"least"`
	// the most a team can buy here
	Most int64 `json:"most"`
	// the plan is from before seats were sold: they follow its members
	Fixed bool `json:"fixed,omitempty"`
	// the storage with us that the seats paid now include, without credit
	StorageByteCount int64 `json:"storage_byte_count"`
	// who waits, the longest first
	WaitingMembers []*model.WaitingTeamMember `json:"waiting_members,omitempty"`
}

type NetworkTeamOffer struct {
	// the seats the first price buys together
	FirstSeats int64 `json:"first_seats"`
	// Stripe's, which no tax is added to; a term with no price is not for sale
	Web []*NetworkTeamWebOffer `json:"web,omitempty"`
	// the stores' products, whose prices the store names
	StoreProducts []*NetworkTeamStoreOffer `json:"store_products,omitempty"`
}

type NetworkTeamWebOffer struct {
	Term string `json:"term"`
	// the first seats together, and each further one
	FirstSeatsUsd float64 `json:"first_seats_usd"`
	SeatUsd       float64 `json:"seat_usd"`
	// what a TiB past the pool costs; absent when transfer stops at the pool
	TransferOverageUsdPerTib *float64 `json:"transfer_overage_usd_per_tib,omitempty"`
}

type NetworkTeamStoreOffer struct {
	ProductId string `json:"product_id"`
	Term      string `json:"term"`
	Seats     int64  `json:"seats"`
}

type NetworkTeamPro struct {
	Market string `json:"market"`
	// what its unused time is worth on the Team's next invoice, when the Team is bought on ur.io;
	// absent where Stripe counts it
	CreditUsd *float64 `json:"credit_usd,omitempty"`
	// it goes on until the person ends it in the store's own settings
	PersonEnds bool `json:"person_ends,omitempty"`
}

func teamTermOf(year bool) string {
	if year {
		return TeamTermYear
	}
	return TeamTermMonth
}

// What is for sale to a network whose first seats a store bills or nobody does: no offer without a
// price in the config, a way to charge it, and the seats' caps. checkoutOpen is whether the server
// takes a Team's payment on ur.io yet (TeamCheckout), so a term listed is one that can be bought.
func networkTeamOfferOf(config *model.ProTeamConfig, prices StripeTeamPrices, checkoutOpen bool) *NetworkTeamOffer {
	if config.IncludedSeats <= 0 || len(config.SeatQuotas) == 0 {
		return nil
	}
	offer := &NetworkTeamOffer{FirstSeats: config.IncludedSeats}
	for _, term := range []struct {
		year                 bool
		seatsId, seatId      string
		firstPrice, onePrice float64
	}{
		{false, prices.SeatsMonth, prices.SeatMonth, config.PriceBaseUsd, config.PriceSeatUsd},
		{true, prices.SeatsYear, prices.SeatYear, config.PriceBaseYearUsd, config.PriceSeatYearUsd},
	} {
		// as the checkout sells it (stripeTeamCheckoutItems)
		overageUsd, overage := config.OverageTransferTibUsd()
		overage = overage && !term.year
		if !checkoutOpen || term.seatsId == "" || term.seatId == "" || term.firstPrice <= 0 || term.onePrice <= 0 || overage && prices.TransferOverage == "" {
			continue
		}
		web := &NetworkTeamWebOffer{Term: teamTermOf(term.year), FirstSeatsUsd: term.firstPrice, SeatUsd: term.onePrice}
		if overage {
			web.TransferOverageUsdPerTib = &overageUsd
		}
		offer.Web = append(offer.Web, web)
	}
	for _, product := range sidecar.TeamStoreProducts() {
		if product.SeatCount != config.IncludedSeats || config.PriceBaseUsd <= 0 || product.Year && config.PriceBaseYearUsd <= 0 {
			// the store would sell other seats than the plan has
			continue
		}
		offer.StoreProducts = append(offer.StoreProducts, &NetworkTeamStoreOffer{ProductId: product.ProductId, Term: teamTermOf(product.Year), Seats: product.SeatCount})
	}
	if len(offer.Web) == 0 && len(offer.StoreProducts) == 0 {
		return nil
	}
	return offer
}

func GetNetworkTeamBilling(clientSession *session.ClientSession) (*NetworkTeamBillingResult, error) {
	return model.RunAdminCommandOnce(clientSession, teamSeatsNow().UTC(), func() (*NetworkTeamBillingResult, error) {
		return readNetworkTeamBilling(clientSession)
	})
}

func readNetworkTeamBilling(clientSession *session.ClientSession) (*NetworkTeamBillingResult, error) {
	networkId, err := teamSeatsCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	now := teamSeatsNow().UTC()
	config := &model.Pro().Team
	result := &NetworkTeamBillingResult{Offer: networkTeamOfferOf(config, stripeTeamPrices(), model.EscrowDrawOrderOpenForCredit()), SeatStorageByteCount: model.Pro().TeamSeatStorageByteCount()}
	server.Tx(ctx, func(tx server.PgTx) {
		result.Subscriptions = []*NetworkTeamSubscription{}
		result.Seats = nil
		if result.Team = model.GetNetworkTeamInTx(ctx, tx, networkId) != nil; !result.Team {
			return
		}
		teamSeats := model.TeamSeatsInTx(ctx, tx, networkId, now)
		seats := &NetworkTeamBillingSeats{
			Paid:           max(teamSeats.Paid, 0),
			Used:           teamSeats.Used,
			Waiting:        teamSeats.Waiting,
			Most:           model.TeamSeatMaxCount(),
			Fixed:          teamSeats.Fixed,
			WaitingMembers: model.ListWaitingTeamMembersInTx(ctx, tx, networkId),
		}
		planSeats := seats.Paid
		if seats.Fixed && 0 < seats.Paid {
			planSeats = model.TeamSeatsFixed
		}
		seats.StorageByteCount = max(0, model.Pro().TeamTierFor(planSeats).Sidecar.Limit("storage"))
		result.Seats = seats
		for _, seat := range model.LiveTeamSeatsWithQuery(ctx, tx, networkId, now) {
			subscription := &NetworkTeamSubscription{
				Market:    string(seat.Market),
				Term:      teamTermOf(seat.YearTerm),
				Seats:     seat.SeatCount,
				NextSeats: seat.RenewedSeatCount(),
				Renews:    seat.Renews,
				EndTime:   seat.PeriodEndTime,
				Metered:   seat.Market == model.SubscriptionMarketStripe && !seat.YearTerm && 0 < seat.BaseSeatCount,
			}
			if seat.Market == model.SubscriptionMarketStripe && seat.EndTime != nil {
				// a chargeback that was won can come back before Stripe has ended the subscription
				paid := model.GetTeamSubscriptionInTx(ctx, tx, networkId, seat.SubscriptionRef)
				subscription.Ended = paid == nil || paid.EndTime != nil
			}
			seats.Next += subscription.NextSeats
			seats.Least += seat.BaseSeatCount
			result.Subscriptions = append(result.Subscriptions, subscription)
		}
		seats.Least = max(seats.Least, seats.Used)
		result.PaymentDue = model.HasOpenStripeInvoicePaymentFailureInTx(ctx, tx, networkId)
	}, server.TxReadCommitted)
	if !result.hasFirstSeats() {
		result.Pro = networkTeamProOf(ctx, networkId, now)
		if err := model.NetworkPlanSaleCheck(ctx, networkId, model.NetworkPlanSaleTeam); errors.Is(err, model.ErrNetworkPlanSaleOwnStorage) {
			result.NotForSale = model.NetworkPlanSaleRefusalOwnStorage
			if result.Move = model.NetworkLogMoveOpen(); !result.Move {
				result.Offer = nil
			}
		} else if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// Whether something bills the Team's first seats already, so that no Pro is taken over any more.
func (self *NetworkTeamBillingResult) hasFirstSeats() bool {
	return slices.ContainsFunc(self.Subscriptions, func(subscription *NetworkTeamSubscription) bool { return !subscription.Ended }) ||
		self.Seats != nil && self.Seats.Fixed && 0 < self.Seats.Paid
}

func networkTeamProOf(ctx context.Context, networkId server.Id, now time.Time) (pros []*NetworkTeamPro) {
	for _, market := range model.GetActiveSubscriptionRenewalMarkets(ctx, networkId, model.SubscriptionTypeSupporter) {
		if market == model.SubscriptionMarketStripe {
			pros = append(pros, &NetworkTeamPro{Market: string(market)})
		}
	}
	for _, purchase := range model.GetTeamProPurchases(ctx, networkId, now) {
		creditUsd := float64(purchase.UnusedCents(now)) / 100
		pros = append(pros, &NetworkTeamPro{
			Market:     string(purchase.Market),
			CreditUsd:  &creditUsd,
			PersonEnds: purchase.Market == model.SubscriptionMarketApple,
		})
	}
	return
}
