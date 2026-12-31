package model

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// A Team's seats (DESIGN.md 20.4, 20.9; owner decisions 911, 922, 929, 930, 934, 1123): bought up
// front and kept until removed, as GitHub sells them.
//
//	paid     the sum of the Team's team_seat rows in window: a store's subscription of the first
//	         price's seats, Stripe's subscription of those or of further seats, or a month bought
//	         by x402. A seat removed at Stripe stays until the period it was paid for ends
//	used     each member whose role takes a seat and who doesn't wait for one. Auditor and Billing
//	         admin take none, and agents and tagged clients are no members
//	waiting  a member who joined while every paid seat was taken: no access, until a seat is
//	         added or one becomes free, the longest wait first
//	role     one that takes a seat, given to a member whose own takes none, needs a free one, and
//	         api refuses the change before it is sequenced (team_seat_role_model.go). What the
//	         config repo holds is mirrored whatever the seats: a signed role is never overruled,
//	         and a Team over its seats keeps everyone
//
// Each paid seat adds Pro's caps to the pool (ProConfig.TeamTierFor), the monthly transfer among
// them, which each subscription grants month by month over its own paid period. team_seat_grant
// holds one row per grant, so a renewal, the daily job and a redelivered event grant once.
//
// A Team with no team_seat row was made before seats were sold: TeamSeatsFixed. It keeps its
// price, its caps and its grants (team_balance_model.go), and nobody waits to join it.
//
// Nothing here runs unless the binary links MG6.

// The refusal key of a member's role that the Team's paid seats do not allow (§20.7's Sentences).
const TeamSeatLimitKey = "team_seats"

// The seats a Team made before seats were sold had in its base price. A fact of what was agreed
// with it, so no setting changes it.
const teamFixedIncludedSeats = int64(5)

// Settings of the seats.
type TeamSeatSettings struct {
	// The most seats one Team can buy. Stripe takes far larger quantities; past this a person
	// has mistyped, or should write to us.
	MaxSeats int64
	// The most Teams one run of GrantDueTeamSeatMonths writes a month for.
	MaxTeamsPerRun int
	// The most waiting members one call admits.
	MaxAdmitPerRun int
}

func DefaultTeamSeatSettings() *TeamSeatSettings {
	return &TeamSeatSettings{
		MaxSeats:       1000,
		MaxTeamsPerRun: 10000,
		MaxAdmitPerRun: 1000,
	}
}

var teamSeatSettings = DefaultTeamSeatSettings()

// What the owner of this process's seats settings reads.
func TeamSeatMaxCount() int64 {
	return teamSeatSettings.MaxSeats
}

// One subscription's seats, as team_seat holds them.
type TeamSeat struct {
	Market          SubscriptionMarket
	SubscriptionRef string
	NetworkId       server.Id
	// the store's product; nil where the market names none
	ProductId *string
	// the seats of the first price in this subscription: 0 for Stripe's further seats alone
	BaseSeatCount int64
	// the seats paid for in this period, and those that Stripe bills from the next one on: of a plan that
	// ends with this period, those it would renew with
	SeatCount     int64
	NextSeatCount int64
	// the seats of this period whose card payment went back (EndTeamCardPaymentInTx): no seats of the
	// Team's, though Stripe goes on billing them with the next period
	RefundedSeatCount int64
	// bought by the year
	YearTerm bool
	// the subscription renews at the period's end, as far as its market said
	Renews bool
	// the subscription's start, and the paid period
	StartTime       time.Time
	PeriodStartTime time.Time
	PeriodEndTime   time.Time
	// when the seats end: nil while Stripe renews them, else the paid period's end and its grace
	EndTime *time.Time
}

// The seats of the next period: none in a plan that ends with this one.
func (self *TeamSeat) RenewedSeatCount() int64 {
	if !self.Renews {
		return 0
	}
	return self.NextSeatCount
}

// The seats that were charged for in this period, given back since or not: Stripe charges for more
// than these alone.
func (self *TeamSeat) ChargedSeatCount() int64 {
	return self.SeatCount + self.RefundedSeatCount
}

const teamSeatColumns = `market, subscription_ref, network_id, product_id, base_seat_count, seat_count, next_seat_count, refunded_seat_count, year_term, renews, start_time, period_start_time, period_end_time, end_time`

func teamSeatsWithQuery(ctx context.Context, query server.PgCanQuery, sql string, args ...any) (seats []*TeamSeat) {
	result, err := query.Query(ctx, sql, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			seat := &TeamSeat{}
			server.Raise(result.Scan(
				&seat.Market,
				&seat.SubscriptionRef,
				&seat.NetworkId,
				&seat.ProductId,
				&seat.BaseSeatCount,
				&seat.SeatCount,
				&seat.NextSeatCount,
				&seat.RefundedSeatCount,
				&seat.YearTerm,
				&seat.Renews,
				&seat.StartTime,
				&seat.PeriodStartTime,
				&seat.PeriodEndTime,
				&seat.EndTime,
			))
			seat.StartTime = seat.StartTime.UTC()
			seat.PeriodStartTime = seat.PeriodStartTime.UTC()
			seat.PeriodEndTime = seat.PeriodEndTime.UTC()
			if seat.EndTime != nil {
				endTime := seat.EndTime.UTC()
				seat.EndTime = &endTime
			}
			seats = append(seats, seat)
		}
	})
	return
}

// The Team's rows in window at now, oldest first: what bills it now.
func LiveTeamSeatsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) []*TeamSeat {
	if !server.SidecarMg6Linked() {
		return nil
	}
	return teamSeatsWithQuery(
		ctx,
		query,
		`
			SELECT `+teamSeatColumns+`
			FROM team_seat
			WHERE network_id = $1 AND start_time <= $2 AND (end_time IS NULL OR $2 < end_time)
			ORDER BY start_time, market, subscription_ref
		`,
		networkId,
		now.UTC(),
	)
}

// The subscription's row, in window or not, or nil.
func GetTeamSeatInTx(ctx context.Context, tx server.PgTx, market SubscriptionMarket, subscriptionRef string) *TeamSeat {
	if !server.SidecarMg6Linked() {
		return nil
	}
	seats := teamSeatsWithQuery(
		ctx,
		tx,
		`SELECT `+teamSeatColumns+` FROM team_seat WHERE market = $1 AND subscription_ref = $2`,
		market,
		subscriptionRef,
	)
	if len(seats) == 0 {
		return nil
	}
	return seats[0]
}

// Writes the subscription's row as given, new or not. The caller holds the Team's billing lock
// (LockTeamBillingInTx) and has read the row under it.
func PutTeamSeatInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat) error {
	if !server.SidecarMg6Linked() {
		return ErrTeamGrantUnavailable
	}
	if seat.SeatCount < 1 || seat.NextSeatCount < 0 || seat.RefundedSeatCount < 0 || seat.BaseSeatCount < 0 || !seat.PeriodStartTime.Before(seat.PeriodEndTime) {
		return fmt.Errorf("Team seats need a paid period and at least one seat.")
	}
	var endTime *time.Time
	if seat.EndTime != nil {
		utc := seat.EndTime.UTC()
		endTime = &utc
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO team_seat (`+teamSeatColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (market, subscription_ref) DO UPDATE SET
				product_id = EXCLUDED.product_id,
				base_seat_count = EXCLUDED.base_seat_count,
				seat_count = EXCLUDED.seat_count,
				next_seat_count = EXCLUDED.next_seat_count,
				refunded_seat_count = EXCLUDED.refunded_seat_count,
				year_term = EXCLUDED.year_term,
				renews = EXCLUDED.renews,
				period_start_time = EXCLUDED.period_start_time,
				period_end_time = EXCLUDED.period_end_time,
				end_time = EXCLUDED.end_time
			WHERE team_seat.network_id = EXCLUDED.network_id
		`,
		seat.Market,
		seat.SubscriptionRef,
		seat.NetworkId,
		seat.ProductId,
		seat.BaseSeatCount,
		seat.SeatCount,
		seat.NextSeatCount,
		seat.RefundedSeatCount,
		seat.YearTerm,
		seat.Renews,
		seat.StartTime.UTC(),
		seat.PeriodStartTime.UTC(),
		seat.PeriodEndTime.UTC(),
		endTime,
	))
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("The subscription's seats belong to another network.")
	}
	return nil
}

// Removes the network's seat rows in its deletion transaction, the one way a row goes.
func removeNetworkTeamSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	for _, table := range []string{"team_seat", "team_seat_grant", "team_seat_change"} {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM `+table+` WHERE network_id = $1`, networkId))
	}
}

// The paid seats that a Team's caps count at now, TeamSeatsFixed for a Team made before seats were
// sold (paidTeamSeatCountSql).
func paidTeamSeatCountWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) int64 {
	if !server.SidecarMg6Linked() {
		return TeamSeatsFixed
	}
	seatCount := TeamSeatsFixed
	result, err := query.Query(ctx, `SELECT `+paidTeamSeatCountSql(`$1`, `$2`), networkId, now.UTC())
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&seatCount))
		}
	})
	return seatCount
}

// The paid seats of the Team that the SQL expression networkId names at now, a statement's argument,
// as the SQL of a bigint: TeamSeatsFixed for one made before seats were sold, which Stripe bills on
// its old terms or which has no seat at all. Between a subscription's end and the end of its last
// grant the last count stands, so a Team that still is one never reads as having no seat. Only in a
// binary that links MG6.
func paidTeamSeatCountSql(networkId string, now string) string {
	return fmt.Sprintf(`(CASE
		WHEN EXISTS (
			SELECT 1
			FROM team_subscription
			WHERE
				team_subscription.network_id = %[1]s AND
				team_subscription.end_time IS NULL AND
				NOT EXISTS (
					SELECT 1
					FROM team_seat
					WHERE team_seat.market = '%[3]s' AND team_seat.subscription_ref = team_subscription.subscription_id
				)
		) THEN %[4]d
		ELSE COALESCE(
			(
				SELECT SUM(team_seat.seat_count)::bigint
				FROM team_seat
				WHERE
					team_seat.network_id = %[1]s AND
					team_seat.start_time <= %[2]s AND
					(team_seat.end_time IS NULL OR %[2]s < team_seat.end_time)
			),
			(
				SELECT team_seat.seat_count::bigint
				FROM team_seat
				WHERE team_seat.network_id = %[1]s AND team_seat.start_time <= %[2]s
				ORDER BY team_seat.end_time DESC NULLS FIRST, team_seat.start_time DESC
				LIMIT 1
			),
			%[4]d
		)
	END)::bigint`, networkId, now, SubscriptionMarketStripe, TeamSeatsFixed)
}

// ----- who takes a seat -----

// The member's role as the seats read it: the one the invite named until the config repo gives one.
const teamSeatRoleSql = `COALESCE(network_member.invited_role, network_member.role)`

func teamSeatExcludedRoleNames() []string {
	names := make([]string, 0, len(teamSeatExcludedRoles))
	for _, role := range teamSeatExcludedRoles {
		names = append(names, string(role))
	}
	return names
}

// Whether a member with only this role takes a seat (owner decision 929).
func NetworkMemberRoleTakesSeat(role NetworkMemberRole) bool {
	return !slices.Contains(teamSeatExcludedRoles, role)
}

// The roles that may add a seat, in §7.5's order: what a waiting join is told, and never a person's
// name.
func TeamSeatApproverRoles() []NetworkMemberRole {
	roles := []NetworkMemberRole{}
	for _, role := range []NetworkMemberRole{
		NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin,
		NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
	} {
		if role.BuiltInPermits(RolePermissionBilling) {
			roles = append(roles, role)
		}
	}
	return roles
}

// LockTeamBillingInTx for a transaction that counts the Team's seats and gives them: it moves the
// row's version, so that one whose snapshot is older than another's join fails and runs again
// instead of giving the last seat twice. false for a network that is no Team.
func lockTeamSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	if !LockTeamBillingInTx(ctx, tx, networkId) {
		return false
	}
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = sso_required WHERE network_id = $1`, networkId))
	return true
}

// A Team's seats now.
type TeamSeats struct {
	// the seats paid for, 0 while no plan is live; a Team made before seats were sold has its base
	// price's, and Fixed
	Paid int64
	// those of Paid that were removed: paid for to the period's end, and none of the next one's
	Leaving int64
	// the members who hold one, and those who wait
	Used    int64
	Waiting int64
	// nobody waits, and no member adds a cost: the terms of a Team made before seats were sold
	Fixed bool
}

// Whether one more member can join without waiting. The longest wait comes first, so a person who
// joins while others wait, waits too.
func (self *TeamSeats) Free() bool {
	return self.Fixed || self.Waiting == 0 && 0 < self.open()
}

// The seats that a join can take: nobody is let in on one that was removed, since nobody pays for it
// once the period ends.
func (self *TeamSeats) open() int64 {
	return self.Paid - self.Leaving - self.Used
}

// The seats of the Team's rows at now that stop with their period. A plan that ends whole takes its
// Team with it, so its seats are as good as any until then, but for those removed before: were they
// given away, a plan renewed at Stripe after all would have more people than seats.
func leavingTeamSeatCountWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) (seatCount int64) {
	for _, seat := range LiveTeamSeatsWithQuery(ctx, query, networkId, now) {
		if seat.Market == SubscriptionMarketStripe {
			seatCount += max(0, seat.SeatCount-seat.NextSeatCount)
		}
	}
	return
}

// The Team's seats at now, by the source of truth.
func TeamSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) *TeamSeats {
	seats := &TeamSeats{}
	if !server.SidecarMg6Linked() {
		return seats
	}
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				COUNT(*) FILTER (WHERE seat_wait_time IS NULL),
				COUNT(*) FILTER (WHERE seat_wait_time IS NOT NULL)
			FROM network_member
			WHERE network_id = $1 AND NOT (`+teamSeatRoleSql+` = ANY($2::varchar[]))
		`,
		networkId,
		teamSeatExcludedRoleNames(),
	).Scan(&seats.Used, &seats.Waiting))
	paid := paidTeamSeatCountWithQuery(ctx, tx, networkId, now)
	switch _, tier := loadNetworkTierAtWithConn(ctx, tx, networkId, now); {
	case tier.tier != NetworkTierTeam:
		// no plan bills it now
	case paid == TeamSeatsFixed:
		seats.Fixed = true
		if GetLiveTeamSubscriptionWithQuery(ctx, tx, networkId) != nil || getTeamPlanInTx(ctx, tx, networkId, now).Live {
			seats.Paid = teamFixedIncludedSeats
		}
	default:
		seats.Paid = paid
		seats.Leaving = leavingTeamSeatCountWithQuery(ctx, tx, networkId, now)
	}
	return seats
}

// The Team's seats at now (TeamSeatsInTx).
func GetTeamSeats(ctx context.Context, networkId server.Id, now time.Time) (seats *TeamSeats) {
	server.Tx(ctx, func(tx server.PgTx) {
		seats = TeamSeatsInTx(ctx, tx, networkId, now)
	}, server.TxReadCommitted)
	return
}

// Adds a member who joins, by an invite or by the Team's IdP: at once when the role takes no seat
// or a seat is free, else waiting, with no access until AdmitWaitingTeamMembersInTx finds a seat.
// The Team's lock orders two joins for its last seat (lockTeamSeatsInTx).
func addJoiningTeamMemberInTx(ctx context.Context, tx server.PgTx, args *AddNetworkMemberArgs, invitedRole NetworkMemberRole, now time.Time) (member *NetworkMember, waiting bool, returnErr error) {
	if NetworkMemberRoleTakesSeat(invitedRole) {
		lockTeamSeatsInTx(ctx, tx, args.NetworkId)
		waiting = !TeamSeatsInTx(ctx, tx, args.NetworkId, now).Free()
	}
	joinArgs := *args
	joinArgs.Pending = args.Pending || waiting
	member, returnErr = AddNetworkMemberInTx(ctx, tx, &joinArgs)
	if returnErr != nil {
		return nil, false, returnErr
	}
	member.WaitingForSeat = waiting
	var waitTime *time.Time
	if waiting {
		utc := now.UTC()
		waitTime = &utc
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_member
			SET seat_wait_time = $3, seat_wait_pending = $4, invited_role = $5
			WHERE network_id = $1 AND member_id = $2
		`,
		member.NetworkId,
		member.MemberId,
		waitTime,
		waiting && args.Pending,
		string(invitedRole),
	))
	return member, waiting, nil
}

// One member whose wait ended.
type AdmittedTeamMember struct {
	NetworkId server.Id
	MemberId  server.Id
	UserId    server.Id
	Email     *string
	// an admin's device still has to admit it, as any member who came by the IdP
	Pending bool
}

// Gives the Team's free seats to those who wait, the longest wait first. A member who came by the
// IdP is as pending as its sign-in made it, and an admin's device admits it as any other. A rerun
// with no free seat changes nothing.
func AdmitWaitingTeamMembersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) (admitted []*AdmittedTeamMember) {
	if !server.SidecarMg6Linked() || !lockTeamSeatsInTx(ctx, tx, networkId) {
		return nil
	}
	seats := TeamSeatsInTx(ctx, tx, networkId, now)
	free := seats.open()
	if seats.Fixed {
		free = seats.Waiting
	}
	// a person whose role came to be one that takes no seat waits for nothing
	result, err := tx.Query(
		ctx,
		`
			WITH admitted AS (
				(
					SELECT member_id
					FROM network_member
					WHERE network_id = $1 AND seat_wait_time IS NOT NULL AND `+teamSeatRoleSql+` = ANY($2::varchar[])
				)
				UNION ALL
				(
					SELECT member_id
					FROM network_member
					WHERE network_id = $1 AND seat_wait_time IS NOT NULL AND NOT (`+teamSeatRoleSql+` = ANY($2::varchar[]))
					ORDER BY seat_wait_time, member_id
					LIMIT $3
				)
			)
			UPDATE network_member
			SET pending = seat_wait_pending, seat_wait_time = NULL, seat_wait_pending = false
			FROM admitted
			WHERE network_member.network_id = $1 AND network_member.member_id = admitted.member_id
			RETURNING network_member.member_id, network_member.user_id, network_member.email, network_member.pending
		`,
		networkId,
		teamSeatExcludedRoleNames(),
		min(max(free, 0), int64(teamSeatSettings.MaxAdmitPerRun)),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			member := &AdmittedTeamMember{NetworkId: networkId}
			server.Raise(result.Scan(&member.MemberId, &member.UserId, &member.Email, &member.Pending))
			admitted = append(admitted, member)
		}
	})
	for _, member := range admitted {
		addTeamSeatReadyNoticeInTx(ctx, tx, member)
	}
	if 0 < len(admitted) {
		glog.Infof("[team]%s seats given to those who waited: %d\n", networkId, len(admitted))
	}
	return
}

// How many of those who waited have a seat now, whichever change or event gave it to them.
func CountSeatedTeamMembersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, waited []*WaitingTeamMember) (count int) {
	if len(waited) == 0 {
		return 0
	}
	memberIds := []server.Id{}
	for _, member := range waited {
		memberIds = append(memberIds, member.MemberId)
	}
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT COUNT(*)
			FROM network_member
			WHERE network_id = $1 AND member_id = ANY($2) AND seat_wait_time IS NULL
		`,
		networkId,
		memberIds,
	).Scan(&count))
	return
}

// The Teams where somebody waits, for the job that gives seats a removed member or a changed role
// left free.
func ListTeamsWithWaitingMembers(ctx context.Context, after *server.Id, limit int) (networkIds []server.Id) {
	if !server.SidecarMg6Linked() || limit <= 0 {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT network_id
				FROM network_member
				WHERE seat_wait_time IS NOT NULL AND ($1::uuid IS NULL OR $1 < network_id)
				ORDER BY network_id
				LIMIT $2
			`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// ----- the grants -----

// The month of the seat's paid period that holds at: the whole period when it is bought by the
// month, else the period's start plus whole months, the last one ending with the period. A
// boundary that would leave a sliver of the period is skipped, as Pro's cycles skip it
// (proCycleEnd). ok is false outside the period.
func teamSeatMonth(seat *TeamSeat, at time.Time) (start time.Time, end time.Time, ok bool) {
	periodStart, periodEnd := seat.PeriodStartTime.UTC(), seat.PeriodEndTime.UTC()
	if at.Before(periodStart) || !at.Before(periodEnd) {
		return time.Time{}, time.Time{}, false
	}
	start = periodStart
	if !seat.YearTerm {
		return start, periodEnd, true
	}
	for months := 1; months <= proCycleMaxSteps; months++ {
		next := addProCycleMonths(periodStart, months)
		if periodEnd.Sub(next) < ProCycleMinDuration {
			return start, periodEnd, true
		}
		if at.Before(next) {
			return start, next, true
		}
		start = next
	}
	return time.Time{}, time.Time{}, false
}

// The part of Pro's monthly data that seatCount seats add over [start, end), a part of a month
// adding that part: a seat bought in the middle of a period, and Stripe's first period, which runs
// from the payment to the first 00:00 UTC.
func teamSeatData(config *ProConfig, seatCount int64, start time.Time, end time.Time) ByteCount {
	proData := config.Pro.Data
	if !config.Team.SeatQuota(teamSeatQuotaData) {
		// no pool by seats: Pro's data once, as every Team had it
		return proData
	}
	pool := pooledSeatLimit(proData, seatCount)
	month := addProCycleMonths(start, 1).Sub(start)
	length := end.Sub(start)
	// a billed month is as long as its month, 28 to 31 days, whichever its anchor's day makes it
	if 28*24*time.Hour <= length || month <= length {
		return pool
	}
	return ByteCount(math.Ceil(float64(pool) * float64(length) / float64(month)))
}

// Writes the data grant of seatCount seats over [start, end) and its grace under grantRef, once:
// written is false when the reference is there already.
func addTeamSeatGrantInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, grantRef string, seatCount int64, start time.Time, end time.Time, subsidyNetRevenue NanoCents) (balanceId server.Id, written bool, returnErr error) {
	config, err := teamGrantCheckInTx(ctx, tx, seat.NetworkId, start, end, subsidyNetRevenue)
	if err != nil {
		return server.Id{}, false, err
	}
	balanceId = server.NewId()
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO team_seat_grant (network_id, market, subscription_ref, grant_ref, balance_id, seat_count)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT DO NOTHING
		`,
		seat.NetworkId,
		seat.Market,
		seat.SubscriptionRef,
		grantRef,
		balanceId,
		seatCount,
	))
	if tag.RowsAffected() != 1 {
		return server.Id{}, false, nil
	}
	endTime := end.UTC()
	if seat.Market != SubscriptionMarketX402 {
		// a prepaid month ends when it ends (AddTeamPrepaidGrantInTx)
		grace, _ := grantGrace(GrantKindTeam)
		endTime = endTime.Add(grace)
	}
	insertTeamGrantBalanceInTx(ctx, tx, balanceId, seat.NetworkId, start.UTC(), endTime, teamSeatData(config, seatCount, start, end), subsidyNetRevenue)
	return balanceId, true, nil
}

// How a month's grant is named in team_seat_grant.
func teamSeatMonthGrantRef(start time.Time) string {
	return start.UTC().Format(time.RFC3339Nano)
}

// The part of a paid period's revenue that falls on length, to the nearest nano cent, where
// paidLength is the period's. In whole numbers: a float64 loses a nano cent also over the whole
// period.
func teamRevenueShare(netRevenue NanoCents, length time.Duration, paidLength time.Duration) NanoCents {
	if netRevenue <= 0 || length <= 0 || paidLength <= 0 {
		return 0
	}
	share := new(big.Int).Mul(big.NewInt(netRevenue), big.NewInt(int64(length)))
	share.Add(share, big.NewInt(int64(paidLength/2)))
	return share.Div(share, big.NewInt(int64(paidLength))).Int64()
}

// The revenue of the month from start to end of the seat's paid period: what falls on the period up
// to the month's end, less what falls on it up to the month's start. So the months of a period add
// up to its revenue.
func teamSeatMonthRevenue(seat *TeamSeat, periodNetRevenue NanoCents, start time.Time, end time.Time) NanoCents {
	paidLength := seat.PeriodEndTime.Sub(seat.PeriodStartTime)
	return teamRevenueShare(periodNetRevenue, end.Sub(seat.PeriodStartTime), paidLength) -
		teamRevenueShare(periodNetRevenue, start.Sub(seat.PeriodStartTime), paidLength)
}

// Grants the month of the seat's paid period that holds now, if it isn't yet, at the period's paid
// revenue for that month. written is false outside the period, too.
func GrantTeamSeatMonthInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, periodNetRevenue NanoCents, now time.Time) (grant *TeamGrant, written bool, returnErr error) {
	start, end, ok := teamSeatMonth(seat, now)
	if !ok {
		return nil, false, nil
	}
	subsidyNetRevenue := teamSeatMonthRevenue(seat, periodNetRevenue, start, end)
	balanceId, written, err := addTeamSeatGrantInTx(ctx, tx, seat, teamSeatMonthGrantRef(start), seat.SeatCount, start, end, subsidyNetRevenue)
	if err != nil || !written {
		return nil, false, err
	}
	grant = &TeamGrant{
		NetworkId:      seat.NetworkId,
		StartTime:      start,
		EndTime:        end,
		GrantBalanceId: balanceId,
		LineWithheld:   TeamCreditLineWithheldNoMeter,
	}
	if seat.Market == SubscriptionMarketStripe && !seat.YearTerm && !HasOpenStripeInvoicePaymentFailureInTx(ctx, tx, seat.NetworkId) {
		// Stripe meters the transfer past the pool in a Team paid by the month alone
		grace, _ := grantGrace(GrantKindTeam)
		grant.LineBalanceId, grant.LineWithheld = addTeamCreditLineInTx(ctx, tx, seat.NetworkId, start, end.Add(grace), Pro())
	}
	return grant, true, nil
}

// Grants what addedSeatCount seats, bought at now inside the seat's paid period, add for the rest
// of the running month. changeRef names the change, so its redelivery grants nothing.
func GrantAddedTeamSeatsInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, changeRef string, addedSeatCount int64, now time.Time) error {
	if addedSeatCount <= 0 {
		return nil
	}
	_, end, ok := teamSeatMonth(seat, now)
	if !ok {
		return nil
	}
	_, _, err := addTeamSeatGrantInTx(ctx, tx, seat, "seat:"+changeRef, addedSeatCount, now.UTC(), end, 0)
	return err
}

// Grants, for every Team whose paid period spans months, the month that now has begun: a year's
// second to twelfth month, whichever market sold it. Its first month is granted with its payment. A
// month granted already is never granted again. The tiers are refreshed after the commit.
func GrantDueTeamSeatMonths(ctx context.Context, now time.Time) (grants []*TeamGrant) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	now = now.UTC()
	var due []*TeamSeat
	server.Db(ctx, func(conn server.PgConn) {
		due = teamSeatsWithQuery(
			ctx,
			conn,
			`
				SELECT `+teamSeatColumns+`
				FROM team_seat
				WHERE
					year_term AND
					period_start_time <= $1 AND
					$1 < period_end_time AND
					(end_time IS NULL OR $1 < end_time)
				ORDER BY network_id, market, subscription_ref
				LIMIT $2
			`,
			now,
			teamSeatSettings.MaxTeamsPerRun,
		)
	})
	for _, candidate := range due {
		if r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				if !LockTeamBillingInTx(ctx, tx, candidate.NetworkId) {
					return
				}
				// read again under the lock: a refund or a renewal can have come between
				seat := GetTeamSeatInTx(ctx, tx, candidate.Market, candidate.SubscriptionRef)
				if seat == nil || seat.EndTime != nil && !now.Before(*seat.EndTime) {
					return
				}
				grant, written, err := GrantTeamSeatMonthInTx(ctx, tx, seat, teamSeatPeriodRevenueInTx(ctx, tx, seat), now)
				server.Raise(err)
				if written {
					grants = append(grants, grant)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
		}); r != nil {
			// the next run finds it again, inside the month's one-day grace
			glog.Errorf("[quota][team]%s month not granted: %v\n", candidate.NetworkId, r)
		}
	}
	networkIds := []server.Id{}
	for _, grant := range grants {
		networkIds = append(networkIds, grant.NetworkId)
	}
	UpdateProNetworks(ctx, networkIds...)
	return
}

// Opens, for every Team that Stripe renews, the month after its last paid period, once that has
// ended and while no failed payment is on file, before its invoice is paid: an invoice with a
// metered item stays open for 72 h. The seats of that month are the next period's, so a removed
// seat goes here. An unpaid Team gets this one month and then lapses, as RefreshTeamTransferBalances
// says for the Teams made before seats were sold.
func AdvanceTeamSeatPeriods(ctx context.Context, now time.Time) (grants []*TeamGrant) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	now = now.UTC()
	var ended []*TeamSeat
	server.Db(ctx, func(conn server.PgConn) {
		ended = teamSeatsWithQuery(
			ctx,
			conn,
			`
				SELECT `+teamSeatColumns+`
				FROM team_seat
				WHERE `+teamSeatAdvanceSql+`
				ORDER BY network_id, subscription_ref
				LIMIT $4
			`,
			now,
			SubscriptionMarketStripe,
			SubscriptionTypeTeam,
			teamSeatSettings.MaxTeamsPerRun,
		)
	})
	for _, candidate := range ended {
		if r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(LockPaymentNetworkInTx(tx, ctx, candidate.NetworkId))
				if !LockTeamBillingInTx(ctx, tx, candidate.NetworkId) {
					return
				}
				seats := teamSeatsWithQuery(
					ctx,
					tx,
					`SELECT `+teamSeatColumns+` FROM team_seat WHERE `+teamSeatAdvanceSql+` AND network_id = $4 AND subscription_ref = $5`,
					now,
					SubscriptionMarketStripe,
					SubscriptionTypeTeam,
					candidate.NetworkId,
					candidate.SubscriptionRef,
				)
				if len(seats) == 0 {
					// paid, failed or ended since the read above
					return
				}
				seat := seats[0]
				paid := teamSeatPeriodRevenueInTx(ctx, tx, seat)
				periodStart := seat.PeriodEndTime
				periodEnd := addProCycleMonths(periodStart, 1)
				if seat.YearTerm {
					// the month's share of the last year's, as each later month takes its own
					paid = teamRevenueShare(paid, periodEnd.Sub(periodStart), periodStart.Sub(seat.PeriodStartTime))
				} else {
					anchorDay := periodStart.Day()
					if subscription := GetTeamSubscriptionInTx(ctx, tx, seat.NetworkId, seat.SubscriptionRef); subscription != nil {
						anchorDay = subscription.AnchorTime.Day()
					}
					periodEnd = teamPeriodEnd(anchorDay, periodStart)
				}
				if !now.Before(periodEnd) {
					// a whole month passed with no paid renewal: the Team has lapsed
					return
				}
				seat.PeriodStartTime, seat.PeriodEndTime = periodStart, periodEnd
				seat.SeatCount, seat.RefundedSeatCount = max(seat.NextSeatCount, 1), 0
				server.Raise(PutTeamSeatInTx(ctx, tx, seat))
				grant, written, err := GrantTeamSeatMonthInTx(ctx, tx, seat, paid, now)
				server.Raise(err)
				if written {
					grants = append(grants, grant)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
		}); r != nil {
			// the next run finds it again, inside the last month's one-day grace
			glog.Errorf("[quota][team]%s next month not opened: %v\n", candidate.NetworkId, r)
		}
	}
	networkIds := []server.Id{}
	for _, grant := range grants {
		networkIds = append(networkIds, grant.NetworkId)
	}
	UpdateProNetworks(ctx, networkIds...)
	return
}

// Stripe's rows whose paid period ended by $1 and that renew: the period is a paid one, so the
// month opened ahead of its payment never opens another.
const teamSeatAdvanceSql = `
	team_seat.market = $2 AND
	team_seat.end_time IS NULL AND
	team_seat.renews AND
	team_seat.period_end_time <= $1 AND
	EXISTS (
		SELECT 1
		FROM subscription_renewal
		WHERE
			subscription_renewal.network_id = team_seat.network_id AND
			subscription_renewal.subscription_type = $3 AND
			subscription_renewal.market = team_seat.market AND
			subscription_renewal.end_time = team_seat.period_end_time
	) AND
	NOT EXISTS (
		SELECT 1
		FROM stripe_invoice_payment_failure failure
		WHERE
			failure.network_id = team_seat.network_id AND
			failure.resolve_time IS NULL
	)
`

// The start of the renewal that holds a payment for further seats: startTime at the database's
// microsecond, or the next one free. The renewal's key holds no transaction, so two payments of one
// moment would else be one row, with the revenue of the second alone. The caller holds the payment
// network's lock or the Team's.
func TeamSeatRenewalStartInTx(ctx context.Context, tx server.PgTx, networkId server.Id, market SubscriptionMarket, startTime time.Time) time.Time {
	startTime = startTime.UTC().Truncate(time.Microsecond)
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
			market,
			startTime,
		).Scan(&taken))
		if !taken {
			return startTime
		}
		startTime = startTime.Add(time.Microsecond)
	}
}

// What the seat's paid period brought, less fees: its renewal's revenue, and nothing once that payment
// went back, which ends the renewal before its period (EndTeamCardPaymentInTx).
func teamSeatPeriodRevenueInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat) (netRevenue NanoCents) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT COALESCE(MAX(net_revenue_nano_cents), 0)
			FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND start_time = $4 AND $5 <= end_time
		`,
		seat.NetworkId,
		SubscriptionTypeTeam,
		seat.Market,
		seat.PeriodStartTime,
		seat.PeriodEndTime,
	).Scan(&netRevenue))
	return
}

// The subscription renews no more: its seats stay to the end of what was paid and its one-day
// grace, or end at now when that has passed. The caller holds the Team's billing lock and refreshes
// the tier after its commit.
func EndTeamSeatInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, paidEndTime time.Time, now time.Time) {
	grace, _ := grantGrace(GrantKindTeam)
	endTime := paidEndTime.UTC().Add(grace)
	if endTime.Before(now) {
		endTime = now.UTC()
	}
	if seat.EndTime == nil || endTime.Before(*seat.EndTime) {
		seat.EndTime = &endTime
	}
	seat.Renews = false
	server.Raise(PutTeamSeatInTx(ctx, tx, seat))
}

// The subscription's payment was given back: its seats, and what it granted, end at now. The
// caller holds the payment network's lock and the Team's, and refreshes the tier after its commit.
func RefundTeamSeatInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, now time.Time) (endedBalanceIds []server.Id) {
	now = now.UTC()
	seat.EndTime = &now
	seat.Renews = false
	server.Raise(PutTeamSeatInTx(ctx, tx, seat))
	return endTeamSeatGrantsInTx(ctx, tx, seat, now)
}

// Ends at now every balance the subscription granted that has not ended.
func endTeamSeatGrantsInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, now time.Time) (endedBalanceIds []server.Id) {
	return endTeamBalancesInTx(ctx, tx, seat.NetworkId, teamBalanceIdsInTx(
		ctx,
		tx,
		`
			SELECT transfer_balance.balance_id
			FROM team_seat_grant
			INNER JOIN transfer_balance ON transfer_balance.balance_id = team_seat_grant.balance_id
			WHERE
				team_seat_grant.network_id = $1 AND
				team_seat_grant.market = $2 AND
				team_seat_grant.subscription_ref = $3 AND
				$4 < transfer_balance.end_time
			ORDER BY transfer_balance.balance_id
		`,
		seat.NetworkId,
		seat.Market,
		seat.SubscriptionRef,
		now,
	), now)
}

// ----- a change of the seats Stripe bills -----

// One change, as team_seat_change holds it.
type TeamSeatChange struct {
	ChangeId        server.Id
	NetworkId       server.Id
	SubscriptionRef string
	// the seats Stripe billed from the next period on, or for a plan that ends whole those it billed
	// last, and the seats asked for
	FromSeatCount int64
	ToSeatCount   int64
	// who asked for it
	UserId     server.Id
	CreateTime time.Time
}

// Claims the Team's seats for the change. added is false while another change is open. The caller
// holds the Team's billing lock.
func AddTeamSeatChangeInTx(ctx context.Context, tx server.PgTx, change *TeamSeatChange) (added bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO team_seat_change (change_id, network_id, subscription_ref, from_seat_count, to_seat_count, user_id, create_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT DO NOTHING
		`,
		change.ChangeId,
		change.NetworkId,
		change.SubscriptionRef,
		change.FromSeatCount,
		change.ToSeatCount,
		change.UserId,
		change.CreateTime.UTC(),
	))
	return tag.RowsAffected() == 1
}

// Ends the change, whatever came of it. One that ended already stays as it was.
func FinishTeamSeatChangeInTx(ctx context.Context, tx server.PgTx, changeId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE team_seat_change SET finish_time = $2 WHERE change_id = $1 AND finish_time IS NULL`,
		changeId,
		now.UTC(),
	))
}

// The network's open change from before openedBefore, nil for none: one whose caller is gone.
func GetStaleTeamSeatChange(ctx context.Context, networkId server.Id, openedBefore time.Time) (change *TeamSeatChange) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT change_id, network_id, subscription_ref, from_seat_count, to_seat_count, user_id, create_time
				FROM team_seat_change
				WHERE network_id = $1 AND finish_time IS NULL AND create_time < $2
			`,
			networkId,
			openedBefore.UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				change = &TeamSeatChange{}
				server.Raise(result.Scan(
					&change.ChangeId,
					&change.NetworkId,
					&change.SubscriptionRef,
					&change.FromSeatCount,
					&change.ToSeatCount,
					&change.UserId,
					&change.CreateTime,
				))
			}
		})
	})
	return
}

// One person who waits for a seat, as the Team's billing page lists it.
type WaitingTeamMember struct {
	MemberId server.Id `json:"member_id"`
	Email    *string   `json:"email,omitempty"`
	WaitTime time.Time `json:"wait_time"`
}

// Who waits for a seat, the longest wait first, at most MaxAdmitPerRun.
func ListWaitingTeamMembersInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (members []*WaitingTeamMember) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT member_id, email, seat_wait_time
			FROM network_member
			WHERE network_id = $1 AND seat_wait_time IS NOT NULL
			ORDER BY seat_wait_time, member_id
			LIMIT $2
		`,
		networkId,
		teamSeatSettings.MaxAdmitPerRun,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			member := &WaitingTeamMember{}
			server.Raise(result.Scan(&member.MemberId, &member.Email, &member.WaitTime))
			member.WaitTime = member.WaitTime.UTC()
			members = append(members, member)
		}
	})
	return
}
