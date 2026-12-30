package model

// The Team plan bought by x402 (sidecar DESIGN-MCP.md §51.6, §51.8;
// AGENTS-HANDOFF.md item 1; D-AG-9, D-AG-10; CO-150, CO-156; Q-AG-14, "Same
// prices over x402 (Recommended)").
//
// A Team month is the Team plan's included seats for 30 days at UI-16's price
// (DESIGN §20.9: the first three seats $10 a month together), and a further
// seat is one more seat for 30 days at a seat's price ($10). Bought by x402 it
// is prepaid: a fixed period with no subscription, so no post-paid credit line
// and no usage billing; transfer past the allowance draws data packs, compute
// draws prepaid credit. The agent buys the next month itself: a month bought
// while one is live starts where the live chain ends.
//
// The prices are pro.yml's team block, the keys server's sidecar branch reads
// for Team's Stripe subscription (model/pro_sidecar.go there): team.price_usd.
// base, team.price_usd.seat and team.included_seats. pro.yml is the one place a
// price lives; with no team block the Team skus are not for sale.
//
// The network marked Team. Server main has no Team yet: server's sidecar
// branch converts a network in place (network_team; DESIGN-SECOND-PASS.md
// entry 30 item 7) and marks the tier on its grant balance (transfer_balance.
// tier 'team', AddTeamGrantInTx). Until that merges, a live team_x402_period is
// the mark (GetTeamPlan), and the month also grants the Pro entitlement and
// Pro's data for its window, as Team includes Pro's caps. At the merge the
// month's grant becomes AddTeamGrantInTx's team grant without its credit line,
// after the in-place conversion, with the agent's account its first Owner and
// Billing admin (§51.6).

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The x402 sku ids of the Team plan.
const (
	TeamX402SkuMonth = "team_1month"
	TeamX402SkuSeat  = "team_seat_1month"
)

// team_x402_period.kind
const (
	TeamX402KindMonth = 1
	TeamX402KindSeat  = 2
)

// One Team month, or one seat's month.
const TeamX402PeriodDuration = 30 * 24 * time.Hour

// From this long before a Team month ends, each call's result names the date
// and the sku (§51.8).
const TeamRenewNoticeBefore = 3 * 24 * time.Hour

// How long a running MCP enclave runs on after an x402 Team month lapses, each
// call answering 402 with the Team sku (§51.8, proposed by the designer).
const TeamLapseEnclaveGrace = 24 * time.Hour

// A seat's month needs a live Team month.
var ErrTeamX402NotLive = errors.New("A further seat needs a live Team month: buy team_1month first.")

// The Team plan's prices, from pro.yml's team block.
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

type teamX402ProYaml struct {
	Team struct {
		PriceUsd struct {
			Base float64 `yaml:"base"`
			Seat float64 `yaml:"seat"`
		} `yaml:"price_usd"`
		IncludedSeats int `yaml:"included_seats"`
	} `yaml:"team"`
}

var teamX402PricesConfig = sync.OnceValue(func() *TeamX402Prices {
	resource, err := server.Config.SimpleResource("pro.yml")
	if err != nil {
		return &TeamX402Prices{}
	}
	var y teamX402ProYaml
	var parseErr error
	server.HandleError(func() {
		resource.UnmarshalYaml(&y)
	}, func(err error) {
		parseErr = err
	})
	if parseErr != nil {
		glog.Errorf("[team]pro.yml's team block is unusable, so the Team skus are not for sale: %s\n", parseErr)
		return &TeamX402Prices{}
	}
	return &TeamX402Prices{
		MonthUsd:      y.Team.PriceUsd.Base,
		SeatUsd:       y.Team.PriceUsd.Seat,
		IncludedSeats: y.Team.IncludedSeats,
	}
})

var teamX402PricesInstance *TeamX402Prices

// The Team plan's prices.
func GetTeamX402Prices() *TeamX402Prices {
	if teamX402PricesInstance != nil {
		return teamX402PricesInstance
	}
	return teamX402PricesConfig()
}

// Sets the prices for a test, returning the restore.
func Testing_SetTeamX402Prices(prices *TeamX402Prices) func() {
	previous := teamX402PricesInstance
	teamX402PricesInstance = prices
	return func() { teamX402PricesInstance = previous }
}

// One row of team_x402_period.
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

// A network's Team plan as x402 bought it. Live is the mark that the network
// is a Team on server main (see the file header).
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

func getTeamX402PeriodsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, since time.Time) (periods []*teamX402Period) {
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

// The network's Team plan at now. The interface for track C's enclave_create
// (`team_required` unless Live), its lapse (EnclaveMayRun) and each call's
// renewal notice (RenewNotice).
func GetTeamPlan(ctx context.Context, networkId server.Id, now time.Time) (plan *TeamPlan) {
	server.Db(ctx, func(conn server.PgConn) {
		plan = teamPlanFromPeriods(getTeamX402PeriodsWithQuery(ctx, conn, networkId, now.Add(-TeamLapseEnclaveGrace)), now)
	})
	return
}

func getTeamPlanInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) *TeamPlan {
	return teamPlanFromPeriods(getTeamX402PeriodsWithQuery(ctx, tx, networkId, now.Add(-TeamLapseEnclaveGrace)), now)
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

// Grants one Team month bought by x402 in tx, which holds the network's
// payment lock and the settle transaction's: the month starts at now, or where
// the live chain ends, in a second no other x402 month has (X402MonthStartInTx),
// and runs TeamX402PeriodDuration. It writes the Pro
// renewal and Pro's data for the same window (see the file header), and adds the
// paid Pro days that the month covers after everything the network has paid for.
// Returns the window.
func GrantTeamX402MonthInTx(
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
// without a live Team month (checked before payment too, X402 pre-settle).
func GrantTeamX402SeatInTx(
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
