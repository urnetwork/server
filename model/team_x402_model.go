package model

// The Team plan bought by x402, on the second pass's Team (sidecar DESIGN-MCP.md
// §51.6, §51.8; AGENTS-HANDOFF.md item 1; D-AG-9, D-AG-10; CO-150, CO-156;
// Q-AG-14, "Same prices over x402 (Recommended)"; DESIGN.md 20.9).
//
// A Team month is the Team plan's included seats for 30 days at UI-16's price
// (pro.yml's team.price_usd.base, which covers team.included_seats), and a
// further seat is one more seat for 30 days at team.price_usd.seat. Bought by
// x402 it is prepaid: a fixed period with no Stripe subscription, so no
// team_subscription row, no post-paid credit line and no usage billing. The
// agent buys the next month itself: a month bought while one is live starts
// where the live chain ends. RefreshTeamTransferBalances renews only Teams
// with a live team_subscription, so it never extends an x402 month.
//
//	month    a subscription_renewal of SubscriptionTypeTeam and market x402,
//	         its transaction the settlement's, beside the Stripe Team's own
//	         renewals, and the period's team grant with no credit line and no
//	         grace past its end (AddTeamPrepaidGrantInTx), so NetworkTierOf
//	         answers team for exactly the month, and Pro's readers see Pro
//	seat     a subscription_renewal of SubscriptionTypeTeamSeat and market x402
//	         for 30 days, only while a month is live; GET /network/team-settings
//	         counts it among the paid seats while no card subscription is live
//	convert  the first month of an agent-only network that is not a Team yet
//	         converts it in place, as team-create does (network_team_model.go's
//	         convertNetworkToTeamWritesInTx), with the agent's account its first
//	         Owner, the role that holds billing, in the grant's transaction. A
//	         network with a person becomes a Team only by its owner's own
//	         signed-in team-create, so its x402 month needs a Team already
//	refused  a Team whose card subscription is live: its subscription renews it
//	lapse    at the end the network returns to its earlier plan: starts answer
//	         team_required, and a running MCP enclave runs on for 24 hours
//	         (TeamPlan.EnclaveMayRun), each call answering 402 with the Team sku
//	notice   from three days before the chain's end, TeamPlan.RenewNotice names
//	         the date and the sku, for each call's result
//
// Server main sells the skus (track A's controller/x402_agent_skus.go on
// feat/agents-accounts-1218) and, with no Team there, marks a month with its
// own team_x402_period table. The exported names here are main's, so at the
// forward merge main's x402 controller calls these and its own model file
// gives way to this one. Whether a network is agent-only is main's network_agent
// table, which this branch does not have: teamX402AgentOnlyInTx reads false
// here until the merge wires it (main's network_agent_model.go), and tests set
// it.
//
// Nothing here runs unless the binary links MG6, whose network_team,
// transfer_balance.tier and team_subscription it reads.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// The x402 sku ids of the Team plan (main's x402_agent_skus.go sells them).
const (
	TeamX402SkuMonth = "team_1month"
	TeamX402SkuSeat  = "team_seat_1month"
)

// A further seat's month, bought by x402, as subscription_renewal records it.
// Only the Team's x402 seats use it: a card Team's seats are its subscription's
// quantity (DESIGN.md 20.9).
const SubscriptionTypeTeamSeat = "team_seat"

// One Team month, or one seat's month.
const TeamX402PeriodDuration = 30 * 24 * time.Hour

// From this long before a Team month ends, each call's result names the date
// and the sku (§51.8).
const TeamRenewNoticeBefore = 3 * 24 * time.Hour

// How long a running MCP enclave runs on after an x402 Team month lapses, each
// call answering 402 with the Team sku (§51.8, proposed by the designer).
const TeamLapseEnclaveGrace = 24 * time.Hour

var (
	// A seat's month needs a live Team month.
	ErrTeamX402NotLive = errors.New("A further seat needs a live Team month: buy team_1month first.")
	// A network with a person becomes a Team by its owner's own team-create.
	ErrTeamX402NotTeam = errors.New("This network is not a Team yet. Its owner makes it one at ur.io, and then the Team month can be bought.")
	// A Team billed by card renews by its subscription.
	ErrTeamX402CardSubscription = errors.New("This Team pays by card, and its subscription renews it, so no Team month was sold.")
	// An agent-only network whose account already holds a membership, or whose
	// network has no account, cannot be converted.
	ErrTeamX402NotConvertible = errors.New("This network cannot become a Team.")
)

// The Team plan's prices, from pro.yml's team block (ProTeamConfig).
type TeamX402Prices struct {
	// the month's price, which covers IncludedSeats
	MonthUsd      float64
	SeatUsd       float64
	IncludedSeats int
}

// Whether the Team skus are for sale: a priced month and at least one seat.
func (self *TeamX402Prices) Priced() bool {
	return self != nil && 0 < self.MonthUsd && 0 < self.SeatUsd && 0 < self.IncludedSeats
}

var teamX402PricesInstance *TeamX402Prices

// The Team plan's prices: pro.yml's team.price_usd.base and .seat and
// team.included_seats, the numbers the card subscription sells at.
func GetTeamX402Prices() *TeamX402Prices {
	if teamX402PricesInstance != nil {
		return teamX402PricesInstance
	}
	team := Pro().Team
	return &TeamX402Prices{
		MonthUsd:      team.PriceBaseUsd,
		SeatUsd:       team.PriceSeatUsd,
		IncludedSeats: int(team.IncludedSeats),
	}
}

// Sets the prices for a test, returning the restore.
func Testing_SetTeamX402Prices(prices *TeamX402Prices) func() {
	previous := teamX402PricesInstance
	teamX402PricesInstance = prices
	return func() { teamX402PricesInstance = previous }
}

// Whether the network is agent-only: its account an agent's, no person
// attached (§51.5, §51.6). nil reads false. See the file header.
var teamX402AgentOnlyInTx func(ctx context.Context, tx server.PgTx, networkId server.Id) bool

// Sets whether networks are agent-only for a test, returning the restore.
func Testing_SetTeamX402AgentOnly(agentOnly func(ctx context.Context, tx server.PgTx, networkId server.Id) bool) func() {
	previous := teamX402AgentOnlyInTx
	teamX402AgentOnlyInTx = agentOnly
	return func() { teamX402AgentOnlyInTx = previous }
}

func teamX402AgentOnly(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	return teamX402AgentOnlyInTx != nil && teamX402AgentOnlyInTx(ctx, tx, networkId)
}

// team_x402_period.kind on main; here which renewal type a period is.
const (
	TeamX402KindMonth = 1
	TeamX402KindSeat  = 2
)

// One x402 month or seat's month.
type teamX402Period struct {
	transactionId string
	kind          int
	seats         int
	startTime     time.Time
	endTime       time.Time
}

// The renewal notice from three days before the end.
type TeamRenewNotice struct {
	EndTime time.Time `json:"end_time"`
	SkuId   string    `json:"sku_id"`
}

// A network's Team plan as x402 bought it.
type TeamPlan struct {
	Live bool `json:"live"`
	// the market that bought the live month: "x402"
	Market string `json:"market,omitempty"`
	// the seats paid now: the month's included seats and every live seat
	Seats int `json:"seats"`
	// the live month's start, and where the chain of prepaid months ends
	StartTime *time.Time `json:"start_time,omitempty"`
	EndTime   *time.Time `json:"end_time,omitempty"`
	// set from TeamRenewNoticeBefore before EndTime
	RenewNotice *TeamRenewNotice `json:"renew_notice,omitempty"`
	// after a lapse: when the last month ended, and until when a running MCP
	// enclave runs on answering 402 with the Team sku
	LapsedTime        *time.Time `json:"lapsed_time,omitempty"`
	LapseGraceEndTime *time.Time `json:"lapse_grace_end_time,omitempty"`
}

// Whether a running MCP enclave may keep running at now: a live month, or the
// lapse's 24 hours.
func (self *TeamPlan) EnclaveMayRun(now time.Time) bool {
	if self == nil {
		return false
	}
	if self.Live {
		return true
	}
	return self.LapseGraceEndTime != nil && now.Before(*self.LapseGraceEndTime)
}

// The plan the periods give at now. Pure.
func teamPlanFromPeriods(periods []*teamX402Period, now time.Time) *TeamPlan {
	plan := &TeamPlan{}
	var live *teamX402Period
	var lastMonthEnd *time.Time
	for _, period := range periods {
		if period.kind != TeamX402KindMonth {
			continue
		}
		if lastMonthEnd == nil || lastMonthEnd.Before(period.endTime) {
			end := period.endTime
			lastMonthEnd = &end
		}
		if !now.Before(period.startTime) && now.Before(period.endTime) {
			live = period
		}
	}
	if live == nil {
		if lastMonthEnd != nil && !now.Before(*lastMonthEnd) && now.Before(lastMonthEnd.Add(TeamLapseEnclaveGrace)) {
			lapsed := *lastMonthEnd
			graceEnd := lapsed.Add(TeamLapseEnclaveGrace)
			plan.LapsedTime = &lapsed
			plan.LapseGraceEndTime = &graceEnd
		}
		return plan
	}
	plan.Live = true
	plan.Market = SubscriptionMarketX402
	start := live.startTime
	plan.StartTime = &start
	// the chain: months bought ahead start where the one before ends
	chainEnd := live.endTime
	for extended := true; extended; {
		extended = false
		for _, period := range periods {
			if period.kind == TeamX402KindMonth && !chainEnd.Before(period.startTime) && chainEnd.Before(period.endTime) {
				chainEnd = period.endTime
				extended = true
			}
		}
	}
	plan.EndTime = &chainEnd
	plan.Seats = live.seats
	for _, period := range periods {
		if period.kind == TeamX402KindSeat && !now.Before(period.startTime) && now.Before(period.endTime) {
			plan.Seats += period.seats
		}
	}
	if !now.Before(chainEnd.Add(-TeamRenewNoticeBefore)) {
		plan.RenewNotice = &TeamRenewNotice{EndTime: chainEnd, SkuId: TeamX402SkuMonth}
	}
	return plan
}

// The network's x402 months and seats that end at or after since.
func getTeamX402PeriodsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, since time.Time) (periods []*teamX402Period) {
	result, err := query.Query(
		ctx,
		`
			SELECT
				COALESCE(renewal.transaction_id, ''),
				renewal.subscription_type,
				renewal.start_time,
				renewal.end_time,
				-- a month with no seats of its own was bought before seats were sold
				COALESCE(team_seat.seat_count, CASE WHEN renewal.subscription_type = $3 THEN $6 ELSE 1 END)
			FROM subscription_renewal renewal
			LEFT JOIN team_seat ON
				team_seat.market = renewal.market AND
				team_seat.subscription_ref = renewal.transaction_id AND
				team_seat.network_id = renewal.network_id
			WHERE
				renewal.network_id = $1 AND
				renewal.market = $2 AND
				renewal.subscription_type IN ($3, $4) AND
				$5 <= renewal.end_time
			ORDER BY renewal.start_time, renewal.transaction_id
		`,
		networkId,
		SubscriptionMarketX402,
		SubscriptionTypeTeam,
		SubscriptionTypeTeamSeat,
		since,
		int(teamFixedIncludedSeats),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			period := &teamX402Period{}
			var subscriptionType string
			server.Raise(result.Scan(&period.transactionId, &subscriptionType, &period.startTime, &period.endTime, &period.seats))
			period.startTime = period.startTime.UTC()
			period.endTime = period.endTime.UTC()
			if subscriptionType == SubscriptionTypeTeam {
				period.kind = TeamX402KindMonth
			} else {
				period.kind = TeamX402KindSeat
			}
			periods = append(periods, period)
		}
	})
	return
}

// The network's Team plan as x402 bought it, at now: the interface for the MCP
// enclave's create (team_required unless the tier is team), its lapse
// (EnclaveMayRun) and each call's renewal notice (RenewNotice). A Team billed
// by card reads not Live here; its tier says it is a Team.
func GetTeamPlan(ctx context.Context, networkId server.Id, now time.Time) (plan *TeamPlan) {
	server.Db(ctx, func(conn server.PgConn) {
		plan = teamPlanFromPeriods(getTeamX402PeriodsWithQuery(ctx, conn, networkId, now.Add(-TeamLapseEnclaveGrace)), now)
	})
	return
}

func getTeamPlanInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) *TeamPlan {
	return teamPlanFromPeriods(getTeamX402PeriodsWithQuery(ctx, tx, networkId, now.Add(-TeamLapseEnclaveGrace)), now)
}

// Makes the network a Team for its first x402 month, in tx: nil when it is one
// already; converted in place when it is agent-only (the file header);
// otherwise ErrTeamX402NotTeam. A Team whose card subscription is live is
// refused ErrTeamX402CardSubscription.
func teamX402RequireTeamInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) error {
	if !server.SidecarMg6Linked() {
		return ErrTeamGrantUnavailable
	}
	if LockTeamBillingInTx(ctx, tx, networkId) {
		if GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil {
			return ErrTeamX402CardSubscription
		}
		return nil
	}
	if !teamX402AgentOnly(ctx, tx, networkId) {
		return ErrTeamX402NotTeam
	}
	// the network, locked against a concurrent conversion, rename or deletion
	var adminUserId *server.Id
	found := false
	result, err := tx.Query(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1 FOR UPDATE`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&adminUserId))
			found = true
		}
	})
	switch {
	case !found:
		return ErrPaymentNetworkNotFound
	case getNetworkTeamWithQuery(ctx, tx, networkId) != nil:
		// made a Team between the lock and here
		return nil
	case adminUserId == nil:
		return ErrTeamX402NotConvertible
	case getNetworkMemberWithQuery(ctx, tx, *adminUserId) != nil:
		// the agent's account holds a membership already
		return ErrTeamX402NotConvertible
	}
	userId := *adminUserId
	member, recordErr := convertNetworkToTeamWritesInTx(ctx, tx, networkId, userId)
	if recordErr != nil {
		return recordErr
	}
	// the agent's own act, through its payment: no session names an actor
	teamEvent := &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorSystem,
		Action:     AdminEventActionTeamCreate,
		TargetKind: AdminEventTargetNetwork,
		TargetId:   &networkId,
		Result:     AdminEventResultOk,
	}
	addAdminEventInTxAt(ctx, tx, teamEvent, now)
	memberEvent := &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorSystem,
		Action:     AdminEventActionMemberAdd,
		TargetKind: AdminEventTargetMember,
		TargetId:   &member.MemberId,
		Result:     AdminEventResultOk,
	}
	addAdminEventInTxAt(ctx, tx, memberEvent, now)
	return nil
}

// Grants one Team month bought by x402 in tx, which holds the network's
// payment lock and the settle transaction's: the network made a Team where it
// is an agent-only one, the month from now, or from where the live chain ends,
// for TeamX402PeriodDuration, its renewal and its team grant with no credit
// line. The caller refreshes the tier after commit (UpdateProNetwork). prices
// names the seats sold; the grant reads the Team's data from pro.yml. Returns
// the window.
func GrantTeamX402MonthInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	prices *TeamX402Prices,
	netRevenue NanoCents,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	if err := teamX402RequireTeamInTx(ctx, tx, networkId, now); err != nil {
		return time.Time{}, time.Time{}, err
	}
	plan := getTeamPlanInTx(ctx, tx, networkId, now)
	startTime = now.UTC()
	if plan.Live && plan.EndTime != nil {
		startTime = *plan.EndTime
	}
	endTime = startTime.Add(TeamX402PeriodDuration)
	paidEndTime := endTime
	if err := AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeTeam,
		StartTime:          startTime,
		EndTime:            endTime,
		NetRevenue:         netRevenue,
		SubscriptionMarket: SubscriptionMarketX402,
		TransactionId:      transactionId,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		return time.Time{}, time.Time{}, err
	}
	seat := teamX402SeatOf(networkId, transactionId, int64(max(prices.IncludedSeats, 1)), startTime, endTime)
	seat.BaseSeatCount = seat.SeatCount
	if err := PutTeamSeatInTx(ctx, tx, seat); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if _, _, err := GrantTeamSeatMonthInTx(ctx, tx, seat, netRevenue, startTime); err != nil {
		return time.Time{}, time.Time{}, err
	}
	return startTime, endTime, nil
}

// Grants one further seat for TeamX402PeriodDuration from now, in tx. Refused
// ErrTeamX402NotLive without a live x402 Team month (checked before payment
// too), and ErrTeamX402CardSubscription for a Team billed by card, whose seats
// are bought on ur.io.
func GrantTeamX402SeatInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	if !server.SidecarMg6Linked() {
		return time.Time{}, time.Time{}, ErrTeamGrantUnavailable
	}
	if LockTeamBillingInTx(ctx, tx, networkId) && GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil {
		return time.Time{}, time.Time{}, ErrTeamX402CardSubscription
	}
	if !getTeamPlanInTx(ctx, tx, networkId, now).Live {
		return time.Time{}, time.Time{}, ErrTeamX402NotLive
	}
	// at the database's microsecond, so the probe below compares what it stores
	startTime = now.UTC().Truncate(time.Microsecond)
	// the renewal's key holds no transaction: two seats bought in the same
	// microsecond take neighboring ones, so neither overwrites the other
	for {
		var taken bool
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM subscription_renewal
					WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND start_time = $4
				)
			`,
			networkId,
			SubscriptionTypeTeamSeat,
			SubscriptionMarketX402,
			startTime,
		).Scan(&taken))
		if !taken {
			break
		}
		startTime = startTime.Add(time.Microsecond)
	}
	endTime = startTime.Add(TeamX402PeriodDuration)
	paidEndTime := endTime
	if err := AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeTeamSeat,
		StartTime:          startTime,
		EndTime:            endTime,
		SubscriptionMarket: SubscriptionMarketX402,
		TransactionId:      transactionId,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		return time.Time{}, time.Time{}, err
	}
	seat := teamX402SeatOf(networkId, transactionId, 1, startTime, endTime)
	if err := PutTeamSeatInTx(ctx, tx, seat); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if Pro().Team.SeatQuota(teamSeatQuotaData) {
		if _, _, err := GrantTeamSeatMonthInTx(ctx, tx, seat, 0, startTime); err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	return startTime, endTime, nil
}

// The seats a settlement bought for exactly [startTime, endTime).
func teamX402SeatOf(networkId server.Id, transactionId string, seatCount int64, startTime time.Time, endTime time.Time) *TeamSeat {
	return &TeamSeat{
		Market:          SubscriptionMarketX402,
		SubscriptionRef: transactionId,
		NetworkId:       networkId,
		SeatCount:       seatCount,
		NextSeatCount:   seatCount,
		StartTime:       startTime,
		PeriodStartTime: startTime,
		PeriodEndTime:   endTime,
		EndTime:         &endTime,
	}
}
