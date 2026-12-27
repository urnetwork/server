package model

// A Team's bought seats (DESIGN.md 20.5's Seats, 20.9's Seats on GitHub's model; owner decisions 911, 922, 929, 930;
// PAY-6). A seat is bought, never counted: a Team holds what it paid for, and a join past that waits.
//
//	paid     the included seats of each market whose base the Team pays, the App Store's, Google Play's, Stripe's or
//	         x402's month, and every further seat: Stripe's, paid to its period's end, and x402's months
//	renews   the paid seats that stay past the period: a removed seat stays paid until the period ends, and no new
//	         join takes it
//	used     the members that hold a seat: every one but those whose role is Auditor or Billing admin. A role is the
//	         mirrored one, or the invitation's until the config repo signs one. A pending member holds none
//	waits    the joins no seat was free for: the membership is there and pending, so it reaches nothing (§7.6's
//	         state), and it is let in, oldest first, once a seat is bought or freed (SettleTeamSeatsInTx)
//
// A Team no market ever billed, or one granted by hand with market manual (§20.5's Invoicing), is held to no number; so
// is one in a binary or an environment that sells no seats. A Team whose every subscription lapsed holds no paid
// seat: it keeps its people and takes no join until one is paid again. A role that takes a seat where the member's took
// none needs a free one, and api refuses the statement before it is sequenced (team_seat_role_model.go). What the config
// repo holds is mirrored whatever the seats: a signed role is never overruled here. A Team over its seats, by an x402
// seat that ended or one it stopped paying for, takes no join and no such role until it buys or frees them.
//
// What a Team's seats are and who waits change under one lock, the Team's network_team row, whose version every change
// moves: two joins never take one seat, whatever isolation their transactions run at.
//
// Further seats are bought by order: a quote names the seats and Stripe's own amount, prorated to the period's end, and
// an Owner or a Billing admin approves that quote, by its id, once (controller/team_seat_controller.go). A removal is an
// order too. One order of a network is at Stripe at a time, and what Stripe then holds ends it, from whichever answer
// comes first: the request's, the invoice's event or the reconciler's.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The refusal key of a join, a member's role, a purchase or a removal that the Team's seats do not allow (§20.7's Sentences).
const TeamSeatLimitKey = "team_seats"

// Tunables of bought seats.
type TeamSeatSettings struct {
	// How long a quote may be approved: 15 minutes. Its amount is prorated to when it was made.
	QuoteTimeout time.Duration
	// The most seats one order adds: 100, so that a slip of the hand is no thousand-seat charge.
	OrderSeatMaxCount int64
	// The most waiting joins one answer lists: 100. Past it the answer says more.
	WaitReadLimit int
	// How long an unapproved quote's row is kept: a day.
	QuoteRetention time.Duration
}

// The defaults, a fresh value each call.
func DefaultTeamSeatSettings() *TeamSeatSettings {
	return &TeamSeatSettings{
		QuoteTimeout:      15 * time.Minute,
		OrderSeatMaxCount: 100,
		WaitReadLimit:     100,
		QuoteRetention:    24 * time.Hour,
	}
}

// A Team's seats at one time.
type TeamSeats struct {
	// Whether the Team is held to the seats it bought, none after its subscriptions lapsed. False for a Team granted by
	// hand.
	Bounded bool
	// The seats the paid bases include, and the further seats, paid now.
	IncludedCount int64
	FurtherCount  int64
	// The further seats that stay past the period's end, x402's counted while they last.
	FurtherRenewCount int64
	// The members that hold one.
	UsedCount int64
}

// The seats paid now.
func (self *TeamSeats) PaidCount() int64 {
	return self.IncludedCount + self.FurtherCount
}

// The seats that stay past the period's end.
func (self *TeamSeats) RenewCount() int64 {
	return self.IncludedCount + self.FurtherRenewCount
}

// Whether a join may take a seat now: one that stays and that nobody holds.
func (self *TeamSeats) Open() bool {
	return !self.Bounded || self.UsedCount < self.RenewCount()
}

// Whether a member of the role takes a seat.
func TeamSeatRole(role NetworkMemberRole) bool {
	return !slices.Contains(teamSeatExcludedRoles, role)
}

// The roles that may approve a seat, in §7.5's order: what a waiting join is told, and never a person's name.
func TeamSeatApproverRoles() []NetworkMemberRole {
	roles := []NetworkMemberRole{}
	for _, role := range []NetworkMemberRole{
		NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin,
		NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
	} {
		if role.Permits(RolePermissionBilling) {
			roles = append(roles, role)
		}
	}
	return roles
}

// Orders every change of the Team's seats and its waiting joins, moving the row's version so that a transaction whose
// snapshot is older fails and runs again instead of counting seats as they were. False for a network that is no Team.
func lockTeamSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = sso_required WHERE network_id = $1`, networkId))
	return tag.RowsAffected() == 1
}

// Reads the statement's one row into dest.
func scanTeamSeatRow(ctx context.Context, query server.PgCanQuery, sql string, args []any, dest ...any) {
	rows, err := query.Query(ctx, sql, args...)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(dest...))
		}
	})
}

// The Team's seats at now. A binary that does not link the seats answers none bought and no bound.
func GetTeamSeatsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) *TeamSeats {
	seats := &TeamSeats{}
	if !server.SidecarTeamSeatLinked() {
		return seats
	}
	now = now.UTC()
	excludedRoles := make([]string, 0, len(teamSeatExcludedRoles))
	for _, role := range teamSeatExcludedRoles {
		excludedRoles = append(excludedRoles, string(role))
	}
	scanTeamSeatRow(ctx, query, `
		SELECT COUNT(*)
		FROM network_member
		WHERE network_id = $1 AND NOT pending AND NOT (COALESCE(invited_role, role) = ANY($2::varchar[]))
	`, []any{networkId, excludedRoles}, &seats.UsedCount)

	included := max(Pro().Team.IncludedSeats, 0)
	markets := []string{}
	rows, err := query.Query(ctx, `
		SELECT DISTINCT market
		FROM subscription_renewal
		WHERE network_id = $1 AND subscription_type = $2 AND market = ANY($3::varchar[]) AND start_time <= $4 AND $4 < end_time
	`, networkId, SubscriptionTypeTeam, append(teamStoreMarkets(), SubscriptionMarketStripe), now)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var market string
			server.Raise(rows.Scan(&market))
			markets = append(markets, market)
		}
	})
	if !slices.Contains(markets, SubscriptionMarketStripe) && GetLiveTeamSubscriptionWithQuery(ctx, query, networkId) != nil {
		// between a period's end and its invoice's payment, and through Stripe's retries
		markets = append(markets, SubscriptionMarketStripe)
	}
	seats.IncludedCount = int64(len(markets)) * included
	if plan := teamPlanFromPeriods(getTeamX402PeriodsWithQuery(ctx, query, networkId, now.Add(-TeamLapseEnclaveGrace)), now); plan.Live {
		// x402's month and each live seat, whose months end of themselves
		month := min(included, int64(plan.Seats))
		seats.IncludedCount += month
		seats.FurtherCount += int64(plan.Seats) - month
		seats.FurtherRenewCount += int64(plan.Seats) - month
	}
	var further, furtherRenew int64
	scanTeamSeatRow(ctx, query, `
		SELECT
			COALESCE(SUM(CASE WHEN $2 < period_end_time THEN seat_count ELSE renew_seat_count END), 0)::bigint,
			COALESCE(SUM(renew_seat_count), 0)::bigint
		FROM team_seat_subscription
		WHERE network_id = $1
	`, []any{networkId, now}, &further, &furtherRenew)
	seats.FurtherCount += further
	seats.FurtherRenewCount += furtherRenew
	// a Team that stopped paying is not one that never had to: else whoever waits walks in when the last period ends
	seats.Bounded = 0 < included && (0 < seats.PaidCount() || teamSeatsLapsedWithQuery(ctx, query, networkId, now))
	return seats
}

// Whether a Team with no seat paid now had to pay for them: a market billed it before, and no grant made by hand stands.
func teamSeatsLapsedWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) (lapsed bool) {
	scanTeamSeatRow(ctx, query, `
		SELECT
			(
				EXISTS (SELECT 1 FROM subscription_renewal WHERE network_id = $1 AND subscription_type = ANY($2::varchar[]) AND market <> $3) OR
				EXISTS (SELECT 1 FROM team_subscription WHERE network_id = $1) OR
				EXISTS (SELECT 1 FROM team_seat_subscription WHERE network_id = $1)
			) AND NOT EXISTS (
				SELECT 1 FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $4 AND market = $3 AND start_time <= $5 AND $5 < end_time
			)
	`, []any{networkId, []string{SubscriptionTypeTeam, SubscriptionTypeTeamSeat}, SubscriptionMarketManual, SubscriptionTypeTeam, now}, &lapsed)
	return
}

// The start a payment for seats is on file with: startTime, at the database's microsecond, or the next that no other
// payment of the market has. A renewal's key names no payment, so two seats bought at one time would else be one row, and
// the second's revenue would take the first's place. The caller's transaction holds the network's payments.
func TeamSeatRenewalStartInTx(ctx context.Context, tx server.PgTx, networkId server.Id, market SubscriptionMarket, startTime time.Time) time.Time {
	startTime = startTime.UTC().Truncate(time.Microsecond)
	for {
		var taken bool
		server.Raise(tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND start_time = $4
			)
		`, networkId, SubscriptionTypeTeamSeat, market, startTime).Scan(&taken))
		if !taken {
			return startTime
		}
		startTime = startTime.Add(time.Microsecond)
	}
}

// The Team's seats at now.
func GetTeamSeats(ctx context.Context, networkId server.Id, now time.Time) (seats *TeamSeats) {
	server.Tx(ctx, func(tx server.PgTx) {
		seats = GetTeamSeatsWithQuery(ctx, tx, networkId, now)
	}, server.TxReadCommitted)
	return
}

// Whether a join in the role is let in now, in the join's own transaction, which holds the Team's seats from here to
// its commit: true for a role that takes no seat, and for a seat that is free.
func teamSeatOpenInTx(ctx context.Context, tx server.PgTx, networkId server.Id, role NetworkMemberRole, now time.Time) bool {
	if !server.SidecarTeamSeatLinked() || !TeamSeatRole(role) {
		return true
	}
	if !lockTeamSeatsInTx(ctx, tx, networkId) {
		return true
	}
	return GetTeamSeatsWithQuery(ctx, tx, networkId, now).Open()
}

// Records the role a member's invitation named, until the config repo signs one (clearInvitedRoleInTx).
func setInvitedRoleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, role NetworkMemberRole) {
	if !server.SidecarTeamSeatLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET invited_role = $3 WHERE network_id = $1 AND member_id = $2`,
		networkId, memberId, string(role)))
}

// Records that the pending member's join waits for a seat. admitted is that nothing else keeps it out: an admin
// invited the person. A wait that stands keeps its place, and an admission is never taken back.
func addTeamSeatWaitInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, admitted bool, inviterUserId *server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO team_seat_wait (member_id, network_id, admitted, inviter_user_id, create_time)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (member_id) DO UPDATE SET
			admitted = team_seat_wait.admitted OR EXCLUDED.admitted,
			inviter_user_id = COALESCE(EXCLUDED.inviter_user_id, team_seat_wait.inviter_user_id)
	`, memberId, networkId, admitted, inviterUserId, now.UTC()))
}

// Records that nobody waits by the member's row any more: a seat was free for the invitation it accepted.
func endTeamSeatWaitInTx(ctx context.Context, tx server.PgTx, memberId server.Id) {
	if !server.SidecarTeamSeatLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM team_seat_wait WHERE member_id = $1`, memberId))
}

// Notes a first IdP sign-in that finds every seat taken, so the Team's Owners and Billing admins see that it needs one
// (§20.9). The seat alone lets nobody in: an admin's device still admits and invites the person (§7.6).
func noteIdpTeamSeatWaitInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, now time.Time) {
	if !server.SidecarTeamSeatLinked() || !lockTeamSeatsInTx(ctx, tx, networkId) {
		return
	}
	if !GetTeamSeatsWithQuery(ctx, tx, networkId, now).Open() {
		addTeamSeatWaitInTx(ctx, tx, networkId, memberId, false, nil, now)
	}
}

// Lets in the joins that wait while a seat is free, oldest first, in the transaction that freed or bought one, and
// answers whom it let in. A wait whose role takes no seat goes at once; one an admin has not invited stops waiting for
// a seat and stays pending. A member whose row another transaction holds is left to that transaction's own settling.
func SettleTeamSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) (letInMemberIds []server.Id) {
	if !server.SidecarTeamSeatLinked() || !lockTeamSeatsInTx(ctx, tx, networkId) {
		return nil
	}
	type wait struct {
		memberId server.Id
		admitted bool
		role     NetworkMemberRole
	}
	waits := []*wait{}
	rows, err := tx.Query(ctx, `
		SELECT w.member_id, w.admitted, COALESCE(m.invited_role, m.role)
		FROM team_seat_wait w
		INNER JOIN network_member m ON m.member_id = w.member_id
		WHERE w.network_id = $1
		ORDER BY w.create_time, w.member_id
		FOR UPDATE SKIP LOCKED
	`, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			next := &wait{}
			var role string
			server.Raise(rows.Scan(&next.memberId, &next.admitted, &role))
			next.role = NetworkMemberRole(role)
			waits = append(waits, next)
		}
	})
	if len(waits) == 0 {
		return nil
	}
	seats := GetTeamSeatsWithQuery(ctx, tx, networkId, now)
	for _, next := range waits {
		takesSeat := TeamSeatRole(next.role)
		if takesSeat && !seats.Open() {
			continue
		}
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM team_seat_wait WHERE member_id = $1`, next.memberId))
		if !next.admitted {
			continue
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET pending = false WHERE member_id = $1`, next.memberId))
		letInMemberIds = append(letInMemberIds, next.memberId)
		if takesSeat {
			seats.UsedCount += 1
		}
	}
	if 0 < len(letInMemberIds) {
		glog.Infof("[quota][team]%s seats: %d waiting join(s) let in\n", networkId, len(letInMemberIds))
	}
	return letInMemberIds
}

// SettleTeamSeatsInTx in a transaction of its own, for a change that commits elsewhere.
func SettleTeamSeats(ctx context.Context, networkId server.Id, now time.Time) (letInMemberIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		letInMemberIds = SettleTeamSeatsInTx(ctx, tx, networkId, now)
	}, server.TxReadCommitted)
	return
}

// ----- the further seats Stripe bills -----

// The further seats of one Stripe subscription, as team_seat_subscription holds them.
type TeamSeatSubscription struct {
	NetworkId      server.Id
	SubscriptionId string
	// Stripe's id of the seats' item, nil until the subscription has one.
	ItemId *string
	// Paid to PeriodEndTime, and what renews then.
	SeatCount      int64
	RenewSeatCount int64
	PeriodEndTime  time.Time
	// It sells further seats alone: a store bills the included ones, or did.
	SeatsOnly bool
	EndTime   *time.Time
}

// What Stripe says of a subscription's further seats: its quantity now, and the seats a paid invoice names, if one does.
type TeamSeatReading struct {
	NetworkId      server.Id
	SubscriptionId string
	ItemId         string
	// The item's quantity, what renews.
	Quantity int64
	// Seats an invoice of the period billed, or 0 for a reading with no invoice.
	PaidSeatCount int64
	PeriodEndTime time.Time
	// The subscription sells further seats alone.
	SeatsOnly bool
	// Stripe holds it paid, or its period's invoice not due yet.
	Current bool
}

// The network's row for the subscription, or nil.
func GetTeamSeatSubscriptionInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subscriptionId string) (subscription *TeamSeatSubscription) {
	if !server.SidecarTeamSeatLinked() {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT item_id, seat_count, renew_seat_count, period_end_time, seats_only, end_time
		FROM team_seat_subscription
		WHERE network_id = $1 AND subscription_id = $2
	`, networkId, subscriptionId)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			subscription = &TeamSeatSubscription{NetworkId: networkId, SubscriptionId: subscriptionId}
			server.Raise(rows.Scan(&subscription.ItemId, &subscription.SeatCount, &subscription.RenewSeatCount, &subscription.PeriodEndTime,
				&subscription.SeatsOnly, &subscription.EndTime))
			subscription.PeriodEndTime = subscription.PeriodEndTime.UTC()
		}
	})
	return
}

// Records Stripe's reading: a later period starts with the quantity that renewed into it, and within one the paid
// seats only grow, since a removed seat stays paid to the period's end. A reading of an earlier period changes nothing,
// and neither does one of a subscription that ended.
// It ends the pending order whose quantity Stripe holds; seats a pending removal takes away never come back meanwhile.
// The caller settles the waits after (SettleTeamSeatsInTx).
func RecordTeamSeatReadingInTx(ctx context.Context, tx server.PgTx, reading *TeamSeatReading, now time.Time) {
	if !server.SidecarTeamSeatLinked() || reading.PeriodEndTime.IsZero() || !lockTeamSeatsInTx(ctx, tx, reading.NetworkId) {
		return
	}
	quantity := max(reading.Quantity, 0)
	paid := max(quantity, reading.PaidSeatCount)
	if order := getPendingTeamSeatOrderWithQuery(ctx, tx, reading.NetworkId); order != nil && order.SubscriptionId == reading.SubscriptionId {
		if quantity == order.ToSeatCount {
			endTeamSeatOrderInTx(ctx, tx, order, TeamSeatOrderDone, now)
		} else if order.Removes() {
			quantity = min(quantity, order.ToSeatCount)
		}
	}
	var itemId *string
	if reading.ItemId != "" {
		itemId = &reading.ItemId
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO team_seat_subscription (network_id, subscription_id, item_id, seat_count, renew_seat_count, period_end_time, update_time, seats_only)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (network_id, subscription_id) DO UPDATE SET
			item_id = COALESCE(EXCLUDED.item_id, team_seat_subscription.item_id),
			seat_count = CASE
				WHEN team_seat_subscription.period_end_time < EXCLUDED.period_end_time THEN EXCLUDED.seat_count
				ELSE GREATEST(team_seat_subscription.seat_count, EXCLUDED.seat_count)
			END,
			renew_seat_count = EXCLUDED.renew_seat_count,
			period_end_time = EXCLUDED.period_end_time,
			update_time = EXCLUDED.update_time
		WHERE team_seat_subscription.period_end_time <= EXCLUDED.period_end_time AND team_seat_subscription.end_time IS NULL
	`, reading.NetworkId, reading.SubscriptionId, itemId, paid, quantity, reading.PeriodEndTime.UTC(), now.UTC(), reading.SeatsOnly))
}

// The Stripe subscription that sells the network's further seats.
type TeamSeatContract struct {
	SubscriptionId string
	// It sells further seats alone.
	SeatsOnly bool
}

// Where the network's further seats are bought, or, with removeSeatCount past zero, where that many renew and can be
// removed: the Team's own subscription first, then the one that sells the most seats alone. nil for a Team with none:
// one that a store alone bills buys its first further seat by a checkout.
func GetTeamSeatContractWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, removeSeatCount int64) *TeamSeatContract {
	if !server.SidecarTeamSeatLinked() {
		return nil
	}
	contracts := []*TeamSeatContract{}
	if live := GetLiveTeamSubscriptionWithQuery(ctx, query, networkId); live != nil {
		contracts = append(contracts, &TeamSeatContract{SubscriptionId: live.SubscriptionId})
	}
	renews := map[string]int64{}
	rows, err := query.Query(ctx, `
		SELECT subscription_id, seats_only, renew_seat_count
		FROM team_seat_subscription
		WHERE network_id = $1 AND end_time IS NULL
		ORDER BY renew_seat_count DESC, subscription_id
	`, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			contract := &TeamSeatContract{}
			var renewSeatCount int64
			server.Raise(rows.Scan(&contract.SubscriptionId, &contract.SeatsOnly, &renewSeatCount))
			renews[contract.SubscriptionId] = renewSeatCount
			if contract.SeatsOnly {
				contracts = append(contracts, contract)
			}
		}
	})
	for _, contract := range contracts {
		if 0 < removeSeatCount && removeSeatCount <= renews[contract.SubscriptionId] {
			return contract
		}
	}
	if len(contracts) == 0 {
		return nil
	}
	return contracts[0]
}

// GetTeamSeatContractWithQuery on a session of its own.
func GetTeamSeatContract(ctx context.Context, networkId server.Id, removeSeatCount int64) (contract *TeamSeatContract) {
	server.Db(ctx, func(conn server.PgConn) {
		contract = GetTeamSeatContractWithQuery(ctx, conn, networkId, removeSeatCount)
	})
	return
}

// Keeps the network a Team for the period its seats alone are paid, a grace past the end as the base's periods have
// (§20.9: Stripe's seats keep the Team where the store's subscription lapses). Each further seat costs what the
// included ones do together, so a period that no market's base covers as it is paid for carries the Team's data, and
// one a base covers carries none, since the base's own grant does. Once a period of the subscription.
func KeepTeamOnSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subscriptionId string, startTime time.Time, endTime time.Time, netRevenue NanoCents, now time.Time) (kept bool) {
	token := fmt.Sprintf("%s%d", teamSeatsGrantTokenPrefix(subscriptionId), endTime.Unix())
	if 0 < len(teamBalanceIdsInTx(ctx, tx, `SELECT balance_id FROM transfer_balance WHERE network_id = $1 AND purchase_token = $2`, networkId, token)) {
		return false
	}
	grace, _ := grantGrace(GrantKindTeam)
	endTime = endTime.UTC().Add(grace)
	if !now.Before(endTime) {
		return false
	}
	var grant *TeamGrant
	var err error
	if 0 < GetTeamSeatsWithQuery(ctx, tx, networkId, now).IncludedCount {
		grant, err = AddTeamKeepGrantInTx(ctx, tx, networkId, startTime, endTime)
	} else {
		grant, err = AddTeamPrepaidGrantInTx(ctx, tx, networkId, startTime, endTime, netRevenue)
	}
	server.Raise(err)
	setTeamGrantTokenInTx(ctx, tx, grant.GrantBalanceId, token)
	return true
}

// The start of the purchase token of every grant the subscription's seats keep the Team by.
func teamSeatsGrantTokenPrefix(subscriptionId string) string {
	return "team/seats/" + subscriptionId + "/"
}

// Keeps the network a Team, with no data, a grace at a time while a period of the seats' subscription has begun and its
// invoice, which Stripe finalizes up to 72 h later, is not paid yet. held is false while a grant of its seats stands
// for half a grace more, and where they never kept the Team.
func holdTeamOnSeatsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subscriptionId string, now time.Time) (held bool) {
	grace, _ := grantGrace(GrantKindTeam)
	var endTime *time.Time
	scanTeamSeatRow(ctx, tx, `
		SELECT MAX(end_time) FROM transfer_balance WHERE network_id = $1 AND starts_with(purchase_token, $2)
	`, []any{networkId, teamSeatsGrantTokenPrefix(subscriptionId)}, &endTime)
	if endTime == nil || now.Add(grace/2).Before(*endTime) {
		return false
	}
	grant, err := AddTeamKeepGrantInTx(ctx, tx, networkId, now, now.Add(grace))
	server.Raise(err)
	setTeamGrantTokenInTx(ctx, tx, grant.GrantBalanceId, teamSeatsGrantTokenPrefix(subscriptionId)+"due")
	return true
}

// The live subscriptions that sell further seats alone, a page after the last one read, for the hourly reconciler.
func ListLiveTeamSeatsOnlyInConn(connOwner server.PgConn, ctx context.Context, after *TeamSeatSubscription, limit int) []*TeamSeatSubscription {
	subscriptions := []*TeamSeatSubscription{}
	if !server.SidecarTeamSeatLinked() {
		return subscriptions
	}
	if after == nil {
		after = &TeamSeatSubscription{}
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT network_id, subscription_id, seat_count, renew_seat_count, period_end_time
			FROM team_seat_subscription
			WHERE seats_only AND end_time IS NULL AND ($1::uuid, $2::varchar) < (network_id, subscription_id)
			ORDER BY network_id, subscription_id
			LIMIT $3
		`, after.NetworkId, after.SubscriptionId, limit)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				subscription := &TeamSeatSubscription{SeatsOnly: true}
				server.Raise(rows.Scan(&subscription.NetworkId, &subscription.SubscriptionId, &subscription.SeatCount, &subscription.RenewSeatCount, &subscription.PeriodEndTime))
				subscriptions = append(subscriptions, subscription)
			}
		})
	})
	return subscriptions
}

// Begins an order that removes seats: it takes them out of what renews before Stripe is asked to, so no join takes a
// seat that is going. No order when the members that hold a seat need it, when the Team's renewing seats are not the
// renewCount the caller read, or while another order is at Stripe.
func BeginTeamSeatRemoval(ctx context.Context, networkId server.Id, subscriptionId string, userId server.Id, seatCount int64, renewCount int64, now time.Time) (seats *TeamSeats, order *TeamSeatOrder) {
	now = now.UTC()
	server.Tx(ctx, func(tx server.PgTx) {
		seats, order = &TeamSeats{}, nil
		if !server.SidecarTeamSeatLinked() || !lockTeamSeatsInTx(ctx, tx, networkId) {
			return
		}
		seats = GetTeamSeatsWithQuery(ctx, tx, networkId, now)
		held := GetTeamSeatSubscriptionInTx(ctx, tx, networkId, subscriptionId)
		if seatCount <= 0 || held == nil || held.RenewSeatCount < seatCount || seats.RenewCount() != renewCount ||
			seats.RenewCount()-seatCount < seats.UsedCount || getPendingTeamSeatOrderWithQuery(ctx, tx, networkId) != nil {
			return
		}
		order = &TeamSeatOrder{
			OrderId:        server.NewId(),
			NetworkId:      networkId,
			SubscriptionId: subscriptionId,
			QuoteUserId:    userId,
			ApproveUserId:  &userId,
			FromSeatCount:  held.RenewSeatCount,
			ToSeatCount:    held.RenewSeatCount - seatCount,
			PaidSeatCount:  held.SeatCount,
			ProrationTime:  now,
			PeriodEndTime:  held.PeriodEndTime,
			State:          TeamSeatOrderPending,
			CreateTime:     now,
			UpdateTime:     now,
		}
		addTeamSeatOrderInTx(ctx, tx, order)
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE team_seat_subscription SET renew_seat_count = $3, update_time = $4
			WHERE network_id = $1 AND subscription_id = $2
		`, networkId, subscriptionId, order.ToSeatCount, now))
	}, server.TxReadCommitted)
	return
}

// Ends the subscription's further seats: none renews, and those paid stay to the period's end, as the base's grant
// does (EndTeamSubscriptionInTx). ended is false where it holds none, or they ended already.
func endTeamSeatSubscriptionInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subscriptionId string, now time.Time) (ended bool) {
	if !server.SidecarTeamSeatLinked() {
		return false
	}
	tag := server.RaisePgResult(tx.Exec(ctx, `
		UPDATE team_seat_subscription SET renew_seat_count = 0, end_time = $3, update_time = $3
		WHERE network_id = $1 AND subscription_id = $2 AND end_time IS NULL
	`, networkId, subscriptionId, now.UTC()))
	return 0 < tag.RowsAffected()
}

// ----- orders -----

// What became of an order.
type TeamSeatOrderState string

const (
	// awaiting an approval
	TeamSeatOrderQuoted TeamSeatOrderState = "quoted"
	// approved and at Stripe
	TeamSeatOrderPending TeamSeatOrderState = "pending"
	// Stripe holds its quantity: the seats are the Team's, or those removed stop renewing
	TeamSeatOrderDone TeamSeatOrderState = "done"
	// Stripe refused it, or never held its quantity: nothing was bought or removed
	TeamSeatOrderDeclined TeamSeatOrderState = "declined"
	// the seats changed, or the quote's time passed, before an approval
	TeamSeatOrderStale TeamSeatOrderState = "stale"
)

// One quote of further seats, or one removal, and what became of it, as team_seat_order holds it.
type TeamSeatOrder struct {
	OrderId        server.Id
	NetworkId      server.Id
	SubscriptionId string
	QuoteUserId    server.Id
	ApproveUserId  *server.Id
	// Stripe's quantity before and after.
	FromSeatCount int64
	ToSeatCount   int64
	// The further seats already paid to the period's end when it was quoted: an order within them charges nothing.
	PaidSeatCount int64
	// What Stripe charges at the approval, in cents.
	AmountCents   int64
	ProrationTime time.Time
	PeriodEndTime time.Time
	State         TeamSeatOrderState
	CreateTime    time.Time
	// When its state last changed.
	UpdateTime time.Time
}

// The columns scanTeamSeatOrder reads and addTeamSeatOrderInTx writes, in their order.
const teamSeatOrderColumns = `order_id, network_id, subscription_id, quote_user_id, approve_user_id, from_seat_count,
	to_seat_count, paid_seat_count, amount_cents, proration_time, period_end_time, state, create_time, update_time`

// One row of teamSeatOrderColumns, its times in UTC.
func scanTeamSeatOrder(rows server.PgResult) *TeamSeatOrder {
	order := &TeamSeatOrder{}
	var state string
	server.Raise(rows.Scan(&order.OrderId, &order.NetworkId, &order.SubscriptionId, &order.QuoteUserId, &order.ApproveUserId,
		&order.FromSeatCount, &order.ToSeatCount, &order.PaidSeatCount, &order.AmountCents, &order.ProrationTime,
		&order.PeriodEndTime, &state, &order.CreateTime, &order.UpdateTime))
	order.State = TeamSeatOrderState(state)
	order.ProrationTime, order.PeriodEndTime = order.ProrationTime.UTC(), order.PeriodEndTime.UTC()
	order.CreateTime, order.UpdateTime = order.CreateTime.UTC(), order.UpdateTime.UTC()
	return order
}

// Whether the order buys nothing new: it keeps seats already paid to the period's end.
func (self *TeamSeatOrder) Keeps() bool {
	return self.ToSeatCount <= self.PaidSeatCount
}

// Whether the order takes seats out of what renews.
func (self *TeamSeatOrder) Removes() bool {
	return self.ToSeatCount < self.FromSeatCount
}

// Stores a new order, last changed when it was made.
func addTeamSeatOrderInTx(ctx context.Context, tx server.PgTx, order *TeamSeatOrder) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO team_seat_order (`+teamSeatOrderColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)
	`, order.OrderId, order.NetworkId, order.SubscriptionId, order.QuoteUserId, order.ApproveUserId, order.FromSeatCount,
		order.ToSeatCount, order.PaidSeatCount, order.AmountCents, order.ProrationTime.UTC(), order.PeriodEndTime.UTC(),
		string(order.State), order.CreateTime.UTC()))
}

// Records a quote, clearing the network's old ones that nobody approved.
func AddTeamSeatQuote(ctx context.Context, order *TeamSeatOrder, retention time.Duration) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			DELETE FROM team_seat_order
			WHERE network_id = $1 AND state IN ('quoted', 'stale') AND create_time < $2
		`, order.NetworkId, order.CreateTime.UTC().Add(-retention)))
		addTeamSeatOrderInTx(ctx, tx, order)
	}, server.TxReadCommitted)
}

// The network's order at Stripe as query reads it, nil for none. A network has one at most.
func getPendingTeamSeatOrderWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) (order *TeamSeatOrder) {
	rows, err := query.Query(ctx, `SELECT `+teamSeatOrderColumns+` FROM team_seat_order WHERE network_id = $1 AND state = 'pending'`, networkId)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			order = scanTeamSeatOrder(rows)
		}
	})
	return
}

// The network's order at Stripe, or nil.
func GetPendingTeamSeatOrder(ctx context.Context, networkId server.Id) (order *TeamSeatOrder) {
	server.Db(ctx, func(conn server.PgConn) {
		order = getPendingTeamSeatOrderWithQuery(ctx, conn, networkId)
	})
	return
}

// Why an approval was not taken to Stripe.
var (
	// the network holds no such quote
	ErrTeamSeatOrderNotFound = errors.New("No such seat quote.")
	// the quote's time passed, or the Team's seats or subscription changed since
	ErrTeamSeatOrderStale = errors.New("The seats changed since the quote.")
	// another order of the network is at Stripe
	ErrTeamSeatOrderBusy = errors.New("Another seat purchase of this team is being charged.")
)

// Takes the quote to Stripe for the approving user: it becomes the network's one pending order. An order that is
// pending already is answered as it is, so an approval whose answer was lost is asked again, and so is one that is done
// or was declined. A removal is no quote. One transaction decides, under the Team's lock.
func BeginTeamSeatOrder(ctx context.Context, networkId server.Id, orderId server.Id, approveUserId server.Id, quoteTimeout time.Duration, now time.Time) (order *TeamSeatOrder, returnErr error) {
	now = now.UTC()
	server.Tx(ctx, func(tx server.PgTx) {
		order, returnErr = nil, nil
		if !lockTeamSeatsInTx(ctx, tx, networkId) {
			returnErr = ErrTeamSeatOrderNotFound
			return
		}
		rows, err := tx.Query(ctx, `SELECT `+teamSeatOrderColumns+` FROM team_seat_order WHERE network_id = $1 AND order_id = $2 FOR UPDATE`, networkId, orderId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				order = scanTeamSeatOrder(rows)
			}
		})
		switch {
		case order == nil || order.Removes():
			order, returnErr = nil, ErrTeamSeatOrderNotFound
			return
		case order.State == TeamSeatOrderStale:
			returnErr = ErrTeamSeatOrderStale
			return
		case order.State != TeamSeatOrderQuoted:
			return
		}
		contract := GetTeamSeatContractWithQuery(ctx, tx, networkId, 0)
		held := GetTeamSeatSubscriptionInTx(ctx, tx, networkId, order.SubscriptionId)
		current := contract != nil && contract.SubscriptionId == order.SubscriptionId && held != nil &&
			held.RenewSeatCount == order.FromSeatCount && held.SeatCount == order.PaidSeatCount &&
			held.PeriodEndTime.Equal(order.PeriodEndTime) && now.Before(order.PeriodEndTime) &&
			now.Before(order.CreateTime.Add(quoteTimeout))
		if !current {
			setTeamSeatOrderStateInTx(ctx, tx, order, TeamSeatOrderStale, now)
			returnErr = ErrTeamSeatOrderStale
			return
		}
		if getPendingTeamSeatOrderWithQuery(ctx, tx, networkId) != nil {
			returnErr = ErrTeamSeatOrderBusy
			return
		}
		order.ApproveUserId = &approveUserId
		setTeamSeatOrderStateInTx(ctx, tx, order, TeamSeatOrderPending, now)
	}, server.TxReadCommitted)
	return
}

// Moves the order to state and stores who approved it. The caller holds the Team's seats.
func setTeamSeatOrderStateInTx(ctx context.Context, tx server.PgTx, order *TeamSeatOrder, state TeamSeatOrderState, now time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE team_seat_order SET state = $3, approve_user_id = $4, update_time = $5
		WHERE network_id = $1 AND order_id = $2
	`, order.NetworkId, order.OrderId, string(state), order.ApproveUserId, now.UTC()))
	order.State, order.UpdateTime = state, now.UTC()
}

// The admin events of seats bought and removed.
const (
	AdminEventActionBillingSeats       = "billing.seats"
	AdminEventActionBillingSeatsRemove = "billing.seats_remove"
	AdminEventTargetSeatOrder          = "seat_order"
)

// Ends the order, in the caller's transaction, which holds the Team's seats. A done one is in the network's admin log
// as its approver's act. One no longer pending changes nothing, so every answer about it may come.
func endTeamSeatOrderInTx(ctx context.Context, tx server.PgTx, order *TeamSeatOrder, state TeamSeatOrderState, now time.Time) {
	tag := server.RaisePgResult(tx.Exec(ctx, `
		UPDATE team_seat_order SET state = $3, update_time = $4
		WHERE network_id = $1 AND order_id = $2 AND state = 'pending'
	`, order.NetworkId, order.OrderId, string(state), now.UTC()))
	if tag.RowsAffected() == 0 || state != TeamSeatOrderDone {
		return
	}
	action := AdminEventActionBillingSeats
	if order.Removes() {
		action = AdminEventActionBillingSeatsRemove
	}
	orderId := order.OrderId
	addAdminEventInTxAt(ctx, tx, &AdminEvent{
		NetworkId:  order.NetworkId,
		ActorKind:  AdminEventActorUser,
		ActorId:    order.ApproveUserId,
		Action:     action,
		TargetKind: AdminEventTargetSeatOrder,
		TargetId:   &orderId,
		Result:     AdminEventResultOk,
	}, now)
}

// Ends a pending order that Stripe refused or never held: nothing was bought or removed. The caller records Stripe's
// reading after a removal, whose seats this alone does not give back.
func DeclineTeamSeatOrder(ctx context.Context, order *TeamSeatOrder, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		if lockTeamSeatsInTx(ctx, tx, order.NetworkId) {
			endTeamSeatOrderInTx(ctx, tx, order, TeamSeatOrderDeclined, now)
		}
	}, server.TxReadCommitted)
}

// Records what Stripe holds in a transaction of its own (RecordTeamSeatReadingInTx) and lets in the joins that wait.
// Answers whom it let in.
func RecordTeamSeatReading(ctx context.Context, reading *TeamSeatReading, now time.Time) (letInMemberIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		RecordTeamSeatReadingInTx(ctx, tx, reading, now)
		letInMemberIds = SettleTeamSeatsInTx(ctx, tx, reading.NetworkId, now)
	}, server.TxReadCommitted)
	return
}

// Records what Stripe holds and ends an order whose answer was lost: it is done where Stripe holds its quantity, and it
// changed nothing where Stripe does not once pendingTimeout has passed. busy is an order still under way, which leaves
// everything as it is. Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func ReconcileTeamSeatsInConn(connOwner server.PgConn, ctx context.Context, reading *TeamSeatReading, pendingTimeout time.Duration, now time.Time) (busy bool) {
	if !server.SidecarTeamSeatLinked() {
		return false
	}
	held := false
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		busy, held = false, false
		if !lockTeamSeatsInTx(ctx, tx, reading.NetworkId) {
			return
		}
		// with every seat removed nothing is due, and a subscription of $0 keeps no Team
		if reading.SeatsOnly && reading.Current && 0 < reading.Quantity && now.Before(reading.PeriodEndTime) {
			held = holdTeamOnSeatsInTx(ctx, tx, reading.NetworkId, reading.SubscriptionId, now)
		}
		order := getPendingTeamSeatOrderWithQuery(ctx, tx, reading.NetworkId)
		if order != nil && (order.SubscriptionId != reading.SubscriptionId || order.ToSeatCount != reading.Quantity) {
			if now.Before(order.UpdateTime.Add(pendingTimeout)) {
				busy = true
				return
			}
			endTeamSeatOrderInTx(ctx, tx, order, TeamSeatOrderDeclined, now)
		}
		RecordTeamSeatReadingInTx(ctx, tx, reading, now)
		SettleTeamSeatsInTx(ctx, tx, reading.NetworkId, now)
	}, server.TxReadCommitted)
	if held {
		UpdateProNetworkInConn(connOwner, ctx, reading.NetworkId)
	}
	return
}

// ----- what the routes read -----

// The refusals of the seat routes, fixed text naming no id.
const (
	TeamSeatRefusedMessage        = "Only the team's Owners, Admins and Billing admins may read its seats."
	TeamSeatBillingRefusedMessage = "Only an Owner or a Billing admin of the team may buy or remove its seats."
)

// A person signed in to a Team on the team tier, and what its role may do with seats.
type TeamSeatCaller struct {
	NetworkId server.Id
	UserId    server.Id
	// It sees the Team's members.
	Members bool
	// It buys and removes seats.
	Billing bool
}

// The session's person in its Team. Refused 403 for a client token, an API key, an admin or OAuth token, a pending
// member and a role with neither permission, and 402 outside the team tier.
func GetTeamSeatCaller(clientSession *session.ClientSession) (*TeamSeatCaller, error) {
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	networkId := clientSession.ByJwt.NetworkId
	if err := requireTeamTierOf(NetworkTierOf(clientSession.Ctx, networkId)); err != nil {
		return nil, err
	}
	caller := &TeamSeatCaller{NetworkId: networkId, UserId: clientSession.ByJwt.UserId}
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		caller.Members = teamCallerPermitsWithQuery(clientSession.Ctx, conn, clientSession, RolePermissionMembers)
		caller.Billing = teamCallerPermitsWithQuery(clientSession.Ctx, conn, clientSession, RolePermissionBilling)
	})
	if !caller.Members && !caller.Billing {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, TeamSeatRefusedMessage)
	}
	return caller, nil
}

// One join that waits for a seat.
type TeamSeatWaitState struct {
	MemberId server.Id `json:"member_id"`
	Email    *string   `json:"email,omitempty"`
	// Who invited the person, whose app asks for the seat; none for a sign-in through the identity provider.
	InviterUserId *server.Id `json:"inviter_user_id,omitempty"`
	// An admin still admits and invites the person once a seat is free (§7.6).
	NeedsAdmission bool      `json:"needs_admission,omitempty"`
	CreateTime     time.Time `json:"create_time"`
}

// A Team's seats as its Owners, Admins and Billing admins read them.
type TeamSeatsState struct {
	// The seats paid now, and those of them that renew.
	Paid   int64 `json:"paid"`
	Renews int64 `json:"renews"`
	// The members holding one. Past Paid, no join is let in until seats are bought or freed.
	Used int64 `json:"used"`
	// The seats the bases include and the further ones, of Paid.
	Included int64 `json:"included"`
	Further  int64 `json:"further"`
	// The end of the period the further seats are paid to.
	PeriodEndTime *time.Time `json:"period_end_time,omitempty"`
	// The joins that wait, and who they are, oldest first, for a caller that sees the Team's members.
	WaitingCount int64                `json:"waiting_count"`
	Waiting      []*TeamSeatWaitState `json:"waiting,omitempty"`
	MoreWaiting  bool                 `json:"more_waiting,omitempty"`
}

// The Team's seats and waiting joins, as the caller may read them.
func GetTeamSeatsState(ctx context.Context, caller *TeamSeatCaller, settings *TeamSeatSettings, now time.Time) (state *TeamSeatsState) {
	limit := max(settings.WaitReadLimit, 1)
	server.Tx(ctx, func(tx server.PgTx) {
		seats := GetTeamSeatsWithQuery(ctx, tx, caller.NetworkId, now)
		state = &TeamSeatsState{
			Paid: seats.PaidCount(), Renews: seats.RenewCount(), Used: seats.UsedCount, Included: seats.IncludedCount, Further: seats.FurtherCount,
		}
		server.Raise(tx.QueryRow(ctx, `SELECT MAX(period_end_time) FROM team_seat_subscription WHERE network_id = $1 AND 0 < seat_count AND $2 < period_end_time`,
			caller.NetworkId, now.UTC()).Scan(&state.PeriodEndTime))
		server.Raise(tx.QueryRow(ctx, `SELECT COUNT(*) FROM team_seat_wait WHERE network_id = $1`, caller.NetworkId).Scan(&state.WaitingCount))
		if !caller.Members {
			return
		}
		rows, err := tx.Query(ctx, `
			SELECT w.member_id, m.email, w.inviter_user_id, NOT w.admitted, w.create_time
			FROM team_seat_wait w
			INNER JOIN network_member m ON m.member_id = w.member_id
			WHERE w.network_id = $1
			ORDER BY w.create_time, w.member_id
			LIMIT $2
		`, caller.NetworkId, limit+1)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				wait := &TeamSeatWaitState{}
				server.Raise(rows.Scan(&wait.MemberId, &wait.Email, &wait.InviterUserId, &wait.NeedsAdmission, &wait.CreateTime))
				if limit <= len(state.Waiting) {
					state.MoreWaiting = true
					continue
				}
				state.Waiting = append(state.Waiting, wait)
			}
		})
	}, server.TxReadCommitted)
	return
}

// The network's row for the subscription, or nil.
func GetTeamSeatSubscription(ctx context.Context, networkId server.Id, subscriptionId string) (subscription *TeamSeatSubscription) {
	server.Tx(ctx, func(tx server.PgTx) {
		subscription = GetTeamSeatSubscriptionInTx(ctx, tx, networkId, subscriptionId)
	}, server.TxReadCommitted)
	return
}
