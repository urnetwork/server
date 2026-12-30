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
// controller/x402_agent_skus.go sells the skus. Whether a network is agent-only
// is its network_agent row (network_agent_model.go); tests set it.
//
// All of this needs MG6, whose network_team, transfer_balance.tier and
// team_subscription it reads. A binary that does not link MG6 has no Team: there
// a month is marked by its own team_x402_period row, and grants the Pro
// entitlement and Pro's data for its window, as Team includes Pro's caps
// (grantTeamX402MonthBeforeTeamsInTx). A month bought that way stays a live month
// to its end once MG6 is linked, on a network that never becomes a Team too:
// GetTeamPlan reads both, and it takes further seats as it did. A month or a
// seat paid before MG6 was linked and granted after it gives the same
// (GrantSettledTeamX402MonthInTx, GrantSettledTeamX402SeatInTx).

import (
	"context"
	"errors"
	"slices"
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
// attached (§51.5, §51.6). See the file header.
var teamX402AgentOnlyInTx func(ctx context.Context, tx server.PgTx, networkId server.Id) bool = func(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	return getNetworkAgentWithQuery(ctx, tx, networkId).AgentOnly()
}

// Sets whether networks are agent-only for a test, returning the restore.
func Testing_SetTeamX402AgentOnly(agentOnly func(ctx context.Context, tx server.PgTx, networkId server.Id) bool) func() {
	previous := teamX402AgentOnlyInTx
	teamX402AgentOnlyInTx = agentOnly
	return func() { teamX402AgentOnlyInTx = previous }
}

func teamX402AgentOnly(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	return teamX402AgentOnlyInTx != nil && teamX402AgentOnlyInTx(ctx, tx, networkId)
}

// team_x402_period.kind, and which renewal type a period of a Team is.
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

// The network's x402 months and seats that end at or after since, by their
// start: what a binary without MG6 sold, and with MG6 a Team's own.
func getTeamX402PeriodsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, since time.Time) []*teamX402Period {
	periods := getTeamX402PeriodRowsWithQuery(ctx, query, networkId, since)
	if server.SidecarMg6Linked() {
		periods = append(periods, getTeamX402RenewalPeriodsWithQuery(ctx, query, networkId, since)...)
		slices.SortStableFunc(periods, func(a *teamX402Period, b *teamX402Period) int {
			return a.startTime.Compare(b.startTime)
		})
	}
	return periods
}

// The months and seats of team_x402_period (the file header).
func getTeamX402PeriodRowsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, since time.Time) (periods []*teamX402Period) {
	result, err := query.Query(
		ctx,
		`
			SELECT transaction_id, kind, seats, start_time, end_time
			FROM team_x402_period
			WHERE network_id = $1 AND $2 <= end_time
			ORDER BY start_time, transaction_id
		`,
		networkId,
		since,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			period := &teamX402Period{}
			server.Raise(result.Scan(&period.transactionId, &period.kind, &period.seats, &period.startTime, &period.endTime))
			period.startTime = period.startTime.UTC()
			period.endTime = period.endTime.UTC()
			periods = append(periods, period)
		}
	})
	return
}

func addTeamX402PeriodInTx(ctx context.Context, tx server.PgTx, networkId server.Id, period *teamX402Period) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO team_x402_period (transaction_id, network_id, kind, seats, start_time, end_time)
			VALUES ($1, $2, $3, $4, $5, $6)
		`,
		period.transactionId,
		networkId,
		period.kind,
		period.seats,
		period.startTime,
		period.endTime,
	))
}

// The months and seats of a Team, as subscription_renewal records them.
func getTeamX402RenewalPeriodsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, since time.Time) (periods []*teamX402Period) {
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

// Refuses a Team month or a further seat that its grant would refuse after the
// payment settled, so it is asked before any payment: a network with a person
// that is no Team yet, a Team whose card subscription renews it, and a seat with
// no live month (the file header).
func CheckTeamX402Purchase(ctx context.Context, networkId server.Id, seat bool, now time.Time) (returnErr error) {
	if seat && !GetTeamPlan(ctx, networkId, now).Live {
		return ErrTeamX402NotLive
	}
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		if getNetworkTeamWithQuery(ctx, tx, networkId) != nil {
			if GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil {
				returnErr = ErrTeamX402CardSubscription
			}
			return
		}
		if seat {
			return
		}
		if !teamX402AgentOnly(ctx, tx, networkId) {
			returnErr = ErrTeamX402NotTeam
			return
		}
		var adminUserId *server.Id
		result, err := tx.Query(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&adminUserId))
			}
		})
		if adminUserId == nil || getNetworkMemberWithQuery(ctx, tx, *adminUserId) != nil {
			returnErr = ErrTeamX402NotConvertible
		}
	}, server.TxReadCommitted)
	return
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
// line. The paid Pro days that the month covers come after it
// (team_pro_days_model.go). The caller refreshes the tier after commit
// (UpdateProNetwork). prices names the seats sold; the grant reads the Team's
// data from pro.yml. Returns the window.
func GrantTeamX402MonthInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	prices *TeamX402Prices,
	netRevenue NanoCents,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	if !server.SidecarMg6Linked() {
		return grantTeamX402MonthBeforeTeamsInTx(ctx, tx, networkId, transactionId, prices, netRevenue, now)
	}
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
	// the seats it bought let in who waits for one
	AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now)
	return startTime, endTime, nil
}

// A Team month where the binary links no Team (the file header): the month's own
// row, the Pro renewal and Pro's data for the same window. It starts at now, or where
// the live chain ends, in a second no other x402 month has (X402MonthStartInTx). The
// paid Pro days that the month covers are added after everything the network has paid
// for.
func grantTeamX402MonthBeforeTeamsInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	prices *TeamX402Prices,
	netRevenue NanoCents,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	plan := getTeamPlanInTx(ctx, tx, networkId, now)
	startTime = now
	if plan.Live && plan.EndTime != nil {
		startTime = *plan.EndTime
	}
	startTime = X402MonthStartInTx(tx, ctx, networkId, startTime, TeamX402PeriodDuration)
	endTime = startTime.Add(TeamX402PeriodDuration)
	addTeamX402PeriodInTx(ctx, tx, networkId, &teamX402Period{
		transactionId: transactionId,
		kind:          TeamX402KindMonth,
		seats:         prices.IncludedSeats,
		startTime:     startTime,
		endTime:       endTime,
	})
	paidEndTime := endTime
	if err := AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            endTime,
		NetRevenue:         netRevenue,
		SubscriptionMarket: SubscriptionMarketX402,
		TransactionId:      transactionId,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if data := Pro().DataAmount(true); 0 < data {
		if err := AddProTransferBalanceInTx(tx, ctx, networkId, data, startTime, endTime); err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	GiveBackStoreOverlapInTx(tx, ctx, networkId, SubscriptionMarketX402, startTime, endTime, now)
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
	if !LockTeamBillingInTx(ctx, tx, networkId) {
		// no Team, or none here yet: the live month was bought before Teams
		return grantTeamX402SeatBeforeTeamsInTx(ctx, tx, networkId, transactionId, now)
	}
	if GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil {
		return time.Time{}, time.Time{}, ErrTeamX402CardSubscription
	}
	if !getTeamPlanInTx(ctx, tx, networkId, now).Live {
		return time.Time{}, time.Time{}, ErrTeamX402NotLive
	}
	startTime = TeamSeatRenewalStartInTx(ctx, tx, networkId, SubscriptionMarketX402, now)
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
	// the seat it bought lets in who waits for one
	AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now)
	return startTime, endTime, nil
}

// A further seat as a binary without MG6 sells it: one more seat of the live
// month, by its own team_x402_period row.
func grantTeamX402SeatBeforeTeamsInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	if !getTeamPlanInTx(ctx, tx, networkId, now).Live {
		return time.Time{}, time.Time{}, ErrTeamX402NotLive
	}
	startTime = now
	endTime = now.Add(TeamX402PeriodDuration)
	addTeamX402PeriodInTx(ctx, tx, networkId, &teamX402Period{
		transactionId: transactionId,
		kind:          TeamX402KindSeat,
		seats:         1,
		startTime:     startTime,
		endTime:       endTime,
	})
	return startTime, endTime, nil
}

// Whether a settled payment's Team month or seat is refused for what the network
// is. CheckTeamX402Purchase refuses these before any payment, so a settled one was
// paid before MG6 was linked, or the network changed while it was paid.
func teamX402RefusesNetwork(err error) bool {
	return errors.Is(err, ErrTeamX402NotTeam) || errors.Is(err, ErrTeamX402NotConvertible) || errors.Is(err, ErrTeamX402CardSubscription)
}

// Grants a Team month whose payment has settled. Where the Team's grant refuses the
// network, the month gives what one bought before Teams gives, so nobody pays for
// nothing.
func GrantSettledTeamX402MonthInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	prices *TeamX402Prices,
	netRevenue NanoCents,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	startTime, endTime, returnErr = GrantTeamX402MonthInTx(ctx, tx, networkId, transactionId, prices, netRevenue, now)
	if teamX402RefusesNetwork(returnErr) {
		return grantTeamX402MonthBeforeTeamsInTx(ctx, tx, networkId, transactionId, prices, netRevenue, now)
	}
	return
}

// Grants a further seat whose payment has settled, as GrantSettledTeamX402MonthInTx.
func GrantSettledTeamX402SeatInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	transactionId string,
	now time.Time,
) (startTime time.Time, endTime time.Time, returnErr error) {
	startTime, endTime, returnErr = GrantTeamX402SeatInTx(ctx, tx, networkId, transactionId, now)
	if teamX402RefusesNetwork(returnErr) {
		return grantTeamX402SeatBeforeTeamsInTx(ctx, tx, networkId, transactionId, now)
	}
	return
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
