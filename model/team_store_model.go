package model

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// A Team whose first seats a store bills (DESIGN.md 20.9; owner decision 930): the App Store's or
// Google Play's subscription of the first price. A verified purchase or renewal writes the seats'
// row, one subscription_renewal of the Team, and the month's data; a year's later months are
// GrantDueTeamSeatMonths's. A store meters nothing, so there is no credit line, and transfer stops
// at the pool. The seats' row ends with the paid period and its grace unless the next renewal moves
// it on, so a lost event ends a Team at the right time by itself.
//
// Nothing here runs unless the binary links MG6.

// Refused: the network is not a Team yet. Its app makes it one first (POST /network/team-create)
// and reports the purchase again.
var ErrTeamStoreNotTeam = errors.New("The network is not a team.")

// How long a store's seats outlast their paid period: the store collects a renewal within the day
// around it and tells us after, and its own billing retry runs on beside it.
const TeamStoreSeatGrace = 24 * time.Hour

// One paid period of a store's Team subscription, verified with the store.
type TeamStorePeriod struct {
	NetworkId server.Id
	Market    SubscriptionMarket
	// the App Store's original transaction, or the SHA-256 of Play's purchase token
	SubscriptionRef string
	// Play's purchase token as the renewal keeps it; empty for the App Store
	PurchaseToken string
	// the transaction or order that paid for the period, new at each renewal
	TransactionId string
	ProductId     string
	SeatCount     int64
	YearTerm      bool
	StartTime     time.Time
	EndTime       time.Time
	// what it brought, less the store's fee
	NetRevenue NanoCents
	// the subscription renews, as far as the store says
	Renews bool
	// Renews is a guess, since the app's report of an App Store transaction doesn't say: a period
	// credited before keeps what the store last said
	RenewsUnknown bool
	// Play's token that this subscription replaces, as its SHA-256; empty for none
	ReplacesSubscriptionRef string
}

// Credits the period once by its transaction. credited is false for one that is credited already.
// ErrPaymentNetworkNotFound for a network that is gone, ErrTeamStoreNotTeam for one that is no Team.
// The tier is refreshed after the commit.
func CreditTeamStorePeriod(ctx context.Context, period *TeamStorePeriod, now time.Time) (credited bool, returnErr error) {
	if !server.SidecarMg6Linked() {
		return false, ErrTeamGrantUnavailable
	}
	now = now.UTC()
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			credited, returnErr = creditTeamStorePeriodInTx(ctx, tx, period, now)
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return false, errors.New("the store's team period was not written")
	}
	if returnErr != nil {
		return false, returnErr
	}
	if credited {
		UpdateProNetwork(ctx, period.NetworkId)
	}
	return
}

func creditTeamStorePeriodInTx(ctx context.Context, tx server.PgTx, period *TeamStorePeriod, now time.Time) (credited bool, returnErr error) {
	if err := LockPaymentNetworkInTx(tx, ctx, period.NetworkId); err != nil {
		return false, err
	}
	if !LockTeamBillingInTx(ctx, tx, period.NetworkId) {
		return false, ErrTeamStoreNotTeam
	}
	seat := GetTeamSeatInTx(ctx, tx, period.Market, period.SubscriptionRef)
	if seat != nil && seat.NetworkId != period.NetworkId {
		return false, errors.New("the store's subscription bills another team")
	}
	var known bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4
			)
		`,
		period.NetworkId,
		SubscriptionTypeTeam,
		period.Market,
		period.TransactionId,
	).Scan(&known))
	if known {
		if seat != nil && !period.RenewsUnknown && seat.Renews != period.Renews && seat.PeriodStartTime.Equal(period.StartTime.UTC()) {
			seat.Renews = period.Renews
			server.Raise(PutTeamSeatInTx(ctx, tx, seat))
		}
		return false, nil
	}
	start, end := period.StartTime.UTC(), period.EndTime.UTC()
	graceEndTime := end.Add(TeamStoreSeatGrace)
	if err := AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          period.NetworkId,
		SubscriptionType:   SubscriptionTypeTeam,
		StartTime:          start,
		EndTime:            graceEndTime,
		NetRevenue:         period.NetRevenue,
		PurchaseToken:      period.PurchaseToken,
		SubscriptionMarket: period.Market,
		TransactionId:      period.TransactionId,
		PaidEndTime:        &end,
	}); err != nil {
		return false, err
	}

	// what this period takes the place of: the same subscription's month when it became a year, or
	// the subscription that Play's new token replaces. The store gave its unused time back, so its
	// seats and its data go
	var replaced *TeamSeat
	if seat != nil && start.Before(seat.PeriodEndTime.Add(-time.Hour)) && seat.PeriodStartTime.Before(start) {
		held := *seat
		replaced = &held
	} else if period.ReplacesSubscriptionRef != "" && period.ReplacesSubscriptionRef != period.SubscriptionRef {
		if held := GetTeamSeatInTx(ctx, tx, period.Market, period.ReplacesSubscriptionRef); held != nil && held.NetworkId == period.NetworkId && now.Before(*heldEndTime(held, now)) {
			replaced = held
		}
	}
	if replaced != nil {
		endTeamSeatGrantsInTx(ctx, tx, replaced, now)
		if replaced.SubscriptionRef != period.SubscriptionRef {
			replaced.EndTime = &now
			replaced.Renews = false
			server.Raise(PutTeamSeatInTx(ctx, tx, replaced))
		}
	}

	if seat != nil && !seat.PeriodStartTime.Before(start) {
		// a period from before the running one, told late: its money is on file, and nothing moves
		return true, nil
	}
	if seat == nil {
		seat = &TeamSeat{
			Market:          period.Market,
			SubscriptionRef: period.SubscriptionRef,
			NetworkId:       period.NetworkId,
			StartTime:       start,
		}
	}
	productId := period.ProductId
	seat.ProductId = &productId
	seat.BaseSeatCount, seat.SeatCount, seat.NextSeatCount = period.SeatCount, period.SeatCount, period.SeatCount
	seat.YearTerm = period.YearTerm
	seat.Renews = period.Renews
	seat.PeriodStartTime, seat.PeriodEndTime = start, end
	seat.EndTime = &graceEndTime
	server.Raise(PutTeamSeatInTx(ctx, tx, seat))
	if _, _, err := GrantTeamSeatMonthInTx(ctx, tx, seat, period.NetRevenue, now); err != nil {
		return false, err
	}
	AdmitWaitingTeamMembersInTx(ctx, tx, period.NetworkId, now)
	return true, nil
}

func heldEndTime(seat *TeamSeat, now time.Time) *time.Time {
	if seat.EndTime == nil {
		later := now.Add(time.Hour)
		return &later
	}
	return seat.EndTime
}

// What a store said of a Team subscription's future.
type TeamStoreStatus struct {
	Market          SubscriptionMarket
	SubscriptionRef string
	Renews          bool
	// a renewal's payment failed, and the store tries again until RetryEndTime, zero where it names
	// none
	PaymentFailed bool
	RetryEndTime  time.Time
}

// Writes the subscription's future: whether it renews, and, for a failed payment, the notice to the
// Owners and Billing admins, once a period. A store's own grace, in which it still lets the person
// use what it sold, moves the seats' end and the running month's with it. A subscription with no
// seats yet changes nothing.
func SetTeamStoreStatus(ctx context.Context, status *TeamStoreStatus, now time.Time) {
	if !server.SidecarMg6Linked() {
		return
	}
	var networkId *server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		networkId = nil
		seat := GetTeamSeatInTx(ctx, tx, status.Market, status.SubscriptionRef)
		if seat == nil || !LockTeamBillingInTx(ctx, tx, seat.NetworkId) {
			return
		}
		if seat = GetTeamSeatInTx(ctx, tx, status.Market, status.SubscriptionRef); seat == nil || seat.EndTime == nil {
			return
		}
		seat.Renews = status.Renews
		if status.PaymentFailed && seat.EndTime.Before(status.RetryEndTime) && now.Before(*seat.EndTime) {
			// the month's grant follows, so its data and its tier last as long as the store's grace
			endTime := status.RetryEndTime.UTC()
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE transfer_balance
					SET end_time = $4
					FROM team_seat_grant
					WHERE
						team_seat_grant.network_id = $1 AND
						team_seat_grant.market = $2 AND
						team_seat_grant.subscription_ref = $3 AND
						transfer_balance.balance_id = team_seat_grant.balance_id AND
						transfer_balance.start_time <= $5 AND
						$5 < transfer_balance.end_time AND
						transfer_balance.end_time < $4
				`,
				seat.NetworkId,
				seat.Market,
				seat.SubscriptionRef,
				endTime,
				now.UTC(),
			))
			seat.EndTime = &endTime
		}
		server.Raise(PutTeamSeatInTx(ctx, tx, seat))
		if status.PaymentFailed {
			AddTeamStoreRenewalNoticeInTx(ctx, tx, seat, *seat.EndTime)
		}
		networkId = &seat.NetworkId
	}, server.TxReadCommitted)
	if networkId != nil {
		UpdateProNetwork(ctx, *networkId)
	}
}

// The Team and the paid period of a store's transaction, its end with the store's grace. It goes by
// the Teams the market bills, since no index of subscription_renewal finds a transaction by itself,
// and each voided payment of Play's asks this.
func teamStoreTransactionInTx(ctx context.Context, tx server.PgTx, market SubscriptionMarket, transactionId string) (networkId server.Id, startTime time.Time, endTime time.Time, found bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT renewal.network_id, renewal.start_time, renewal.end_time
			FROM team_seat
			INNER JOIN subscription_renewal renewal ON
				renewal.network_id = team_seat.network_id AND
				renewal.subscription_type = $1 AND
				renewal.market = team_seat.market AND
				renewal.transaction_id = $3
			WHERE team_seat.market = $2
			LIMIT 1
		`,
		SubscriptionTypeTeam,
		market,
		transactionId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkId, &startTime, &endTime))
			startTime, endTime = startTime.UTC(), endTime.UTC()
			found = true
		}
	})
	return
}

// Whether networkId's Team was credited for a store's transaction, now or before.
func TeamStoreTransactionHeld(ctx context.Context, market SubscriptionMarket, transactionId string, networkId server.Id) (held bool, returnErr error) {
	if !server.SidecarMg6Linked() || transactionId == "" {
		return false, nil
	}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1 FROM subscription_renewal
						WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4
					)
				`,
				networkId,
				SubscriptionTypeTeam,
				market,
				transactionId,
			).Scan(&held))
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// The store gave a transaction's payment back: the period it paid for, when that is the one that
// runs, ends now with its seats and its data. A refund of an earlier period ends nothing.
func RefundTeamStoreTransaction(ctx context.Context, market SubscriptionMarket, transactionId string, now time.Time) (found bool, returnErr error) {
	if !server.SidecarMg6Linked() || transactionId == "" {
		return false, nil
	}
	now = now.UTC()
	var networkId *server.Id
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			found, networkId, returnErr = false, nil, nil
			paidNetworkId, startTime, _, known := teamStoreTransactionInTx(ctx, tx, market, transactionId)
			if found = known; !found {
				return
			}
			if returnErr = LockPaymentNetworkInTx(tx, ctx, paidNetworkId); returnErr != nil {
				return
			}
			if !LockTeamBillingInTx(ctx, tx, paidNetworkId) {
				return
			}
			for _, seat := range LiveTeamSeatsWithQuery(ctx, tx, paidNetworkId, now) {
				if seat.Market == market && seat.PeriodStartTime.Equal(startTime.UTC()) {
					ended := RefundTeamSeatInTx(ctx, tx, seat, now)
					glog.Infof("[quota][team]%s store payment refunded, balances ended: %d\n", paidNetworkId, len(ended))
					networkId = &paidNetworkId
					// one ownership a transaction, and a transaction pays for one subscription
					return
				}
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return found, errors.New("the store's refund of a team period was not written")
	}
	if errors.Is(returnErr, ErrPaymentNetworkNotFound) {
		return found, nil
	}
	if returnErr == nil && networkId != nil {
		UpdateProNetwork(ctx, *networkId)
	}
	return
}

// The store took its refund of a transaction back, so the person has paid after all: the period that
// the refund ended runs again with its seats and the running month's data, as long as it is the one
// that runs. restored is false where no refund ended it here.
func RestoreTeamStoreTransaction(ctx context.Context, market SubscriptionMarket, transactionId string, renews bool, now time.Time) (restored bool, returnErr error) {
	if !server.SidecarMg6Linked() || transactionId == "" {
		return false, nil
	}
	now = now.UTC()
	var networkId server.Id
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			restored, returnErr = false, nil
			paidNetworkId, startTime, endTime, known := teamStoreTransactionInTx(ctx, tx, market, transactionId)
			if !known {
				return
			}
			networkId = paidNetworkId
			if returnErr = LockPaymentNetworkInTx(tx, ctx, networkId); returnErr != nil {
				return
			}
			if !LockTeamBillingInTx(ctx, tx, networkId) {
				return
			}
			for _, seat := range teamSeatsWithQuery(
				ctx,
				tx,
				`
					SELECT `+teamSeatColumns+`
					FROM team_seat
					WHERE network_id = $1 AND market = $2 AND period_start_time = $3 AND end_time < $4
				`,
				networkId,
				market,
				startTime,
				endTime,
			) {
				if restored = restoreTeamStoreSeatInTx(ctx, tx, seat, endTime, renews, now); restored {
					// a transaction pays for one subscription
					return
				}
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return false, errors.New("the store's reversed refund of a team period was not written")
	}
	if errors.Is(returnErr, ErrPaymentNetworkNotFound) {
		return false, nil
	}
	if returnErr == nil && restored {
		UpdateProNetwork(ctx, networkId)
	}
	return
}

// Gives the seats their end again and the running month's data its own. false outside the paid
// period. The caller holds the payment network's lock and the Team's.
func restoreTeamStoreSeatInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, endTime time.Time, renews bool, now time.Time) bool {
	monthStart, monthEnd, ok := teamSeatMonth(seat, now)
	if !ok {
		return false
	}
	seat.EndTime = &endTime
	seat.Renews = renews
	server.Raise(PutTeamSeatInTx(ctx, tx, seat))
	balanceIds := teamBalanceIdsInTx(
		ctx,
		tx,
		`
			SELECT balance_id
			FROM team_seat_grant
			WHERE network_id = $1 AND market = $2 AND subscription_ref = $3 AND grant_ref = $4
		`,
		seat.NetworkId,
		seat.Market,
		seat.SubscriptionRef,
		teamSeatMonthGrantRef(monthStart),
	)
	if 0 < len(balanceIds) {
		grace, _ := grantGrace(GrantKindTeam)
		ownTeamBalancesInTx(ctx, tx, balanceIds)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance
				SET end_time = $3
				WHERE network_id = $1 AND balance_id = ANY($2::uuid[]) AND end_time < $3
			`,
			seat.NetworkId,
			balanceIds,
			monthEnd.UTC().Add(grace),
		))
		endPaidNetworkDowngradeGraceInTx(ctx, tx, seat.NetworkId)
	} else {
		// a year's month that began while the refund stood
		_, _, err := GrantTeamSeatMonthInTx(ctx, tx, seat, teamSeatPeriodRevenueInTx(ctx, tx, seat), now)
		server.Raise(err)
	}
	AdmitWaitingTeamMembersInTx(ctx, tx, seat.NetworkId, now)
	glog.Infof("[quota][team]%s store refund reversed, the paid period runs again\n", seat.NetworkId)
	return true
}
