package model

// A Team whose included seats a store bills (DESIGN.md 20.5's Becoming Team, 20.9's Seats on GitHub's model; owner
// decisions 911, 922, 930; PAY-6). The App Store and Google Play sell the plan's included seats as one subscription, by
// the month or the year, on the store's market as Pro's is. A paid period is
//
//	a renewal   of SubscriptionTypeTeam and the store's market, by the store's id of the payment, which credits it once
//	            whichever of the app's report and the store's notice comes first, and which a refund ends
//	its grants  the Team's data for each month of the period, with no credit line: a Team the stores alone bill has no
//	            Stripe subscription, so no overage, and its data stops at what it holds. Each carries the payment's name
//	            as its purchase token, so a refund ends exactly those
//
// The network must be a Team already, by its owner's team-create: a store's payment never converts one. Further seats
// are bought at ur.io whatever bills the included ones (team_seat_model.go). controller/team_store.go calls this with
// what each store's own answer says.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

var (
	// The network the store's purchase names is no Team.
	ErrTeamStoreNotTeam = errors.New("This network is not a Team yet. Its owner makes it one first.")
	// The store gave the payment's money back before it was credited here.
	ErrTeamStoreRefunded = errors.New("The store refunded this Team payment.")
	// The purchase names no period this server credits.
	ErrTeamStorePeriod = errors.New("The store's Team period is not one this server credits.")
)

// One period of a store's Team subscription.
type TeamStorePeriod struct {
	NetworkId server.Id
	Market    SubscriptionMarket
	// The store's id of the payment: the App Store's transaction, Google Play's order.
	PaymentId string
	// Google Play's purchase token, "" for the App Store.
	PurchaseToken string
	StartTime     time.Time
	// The end of what was paid. The Team stands a grace past it, as Pro does.
	PaidEndTime time.Time
	NetRevenue  NanoCents
}

// The market's renewals of a store's Team.
func teamStoreMarkets() []SubscriptionMarket {
	return []SubscriptionMarket{SubscriptionMarketApple, SubscriptionMarketGoogle}
}

// The name the payment's grants carry as their purchase token. No store's own token has its shape.
func teamStoreGrantToken(market SubscriptionMarket, paymentId string) string {
	return "team/" + string(market) + "/" + paymentId
}

// One month of a paid period, and its grant's end.
type teamStoreMonth struct {
	startTime time.Time
	endTime   time.Time
}

// The months of [startTime, paidEndTime), each ending where the next starts and the last grace past the end: the
// Team's data is a month's (§20.4), so a year is twelve grants. A period of under a month and a half is one.
func teamStoreMonths(startTime time.Time, paidEndTime time.Time, grace time.Duration) []*teamStoreMonth {
	const month = 365 * 24 * time.Hour / 12
	count := max(int((paidEndTime.Sub(startTime)+month/2)/month), 1)
	months := []*teamStoreMonth{}
	for i := range count {
		months = append(months, &teamStoreMonth{
			startTime: startTime.Add(paidEndTime.Sub(startTime) / time.Duration(count) * time.Duration(i)),
			endTime:   startTime.Add(paidEndTime.Sub(startTime) / time.Duration(count) * time.Duration(i+1)),
		})
	}
	months[count-1].endTime = paidEndTime.Add(grace)
	return months
}

// The renewal rows of the payment, a hold of it included, that end after now.
type teamStoreRenewal struct {
	startTime   time.Time
	endTime     time.Time
	paidEndTime *time.Time
}

func teamStoreRenewalsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, market SubscriptionMarket, paymentId string) []*teamStoreRenewal {
	renewals := []*teamStoreRenewal{}
	rows, err := tx.Query(ctx, `
		SELECT start_time, end_time, paid_end_time
		FROM subscription_renewal
		WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4
		ORDER BY start_time, end_time
		FOR UPDATE
	`, networkId, SubscriptionTypeTeam, market, paymentId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			renewal := &teamStoreRenewal{}
			server.Raise(rows.Scan(&renewal.startTime, &renewal.endTime, &renewal.paidEndTime))
			renewals = append(renewals, renewal)
		}
	})
	return renewals
}

func setTeamStoreRenewalEndInTx(ctx context.Context, tx server.PgTx, networkId server.Id, market SubscriptionMarket, paymentId string, renewal *teamStoreRenewal, endTime time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE subscription_renewal SET end_time = $7
		WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4 AND start_time = $5 AND end_time = $6
	`, networkId, SubscriptionTypeTeam, market, paymentId, renewal.startTime, renewal.endTime, endTime.UTC()))
}

// Locks the payment's network as a Team's billing is, or says that it is gone or no Team.
func lockTeamStoreInTx(ctx context.Context, tx server.PgTx, networkId server.Id) error {
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		return err
	}
	if !LockTeamBillingInTx(ctx, tx, networkId) {
		return ErrTeamStoreNotTeam
	}
	return nil
}

// Credits the paid period once, letting in the joins that waited for its seats. added is false for a payment credited
// before, one a refund ended included, and for a period that is over. ErrTeamStoreNotTeam credits nothing, so the
// app's report or the store's notice comes again. ErrTeamStoreRefunded credits nothing for good: an app can still hold
// the claims the store signed before it gave the money back.
func AddTeamStorePeriod(ctx context.Context, period *TeamStorePeriod, now time.Time) (added bool, returnErr error) {
	return AddTeamStorePeriodInConn(nil, ctx, period, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func AddTeamStorePeriodInConn(connOwner server.PgConn, ctx context.Context, period *TeamStorePeriod, now time.Time) (added bool, returnErr error) {
	return addTeamStorePeriodInConn(connOwner, ctx, period, false, now)
}

// AddTeamStorePeriodInConn, where reversed is that the store took back a refund of the payment.
func addTeamStorePeriodInConn(connOwner server.PgConn, ctx context.Context, period *TeamStorePeriod, reversed bool, now time.Time) (added bool, returnErr error) {
	if !server.SidecarMg6Linked() {
		return false, ErrTeamGrantUnavailable
	}
	if period.PaymentId == "" || !period.StartTime.Before(period.PaidEndTime) || period.NetRevenue < 0 {
		return false, ErrTeamStorePeriod
	}
	now = now.UTC()
	grace, _ := grantGrace(GrantKindTeam)
	endTime := period.PaidEndTime.UTC().Add(grace)
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		added = false
		if returnErr = lockTeamStoreInTx(ctx, tx, period.NetworkId); returnErr != nil {
			return
		}
		if !now.Before(endTime) {
			// a late notice of a period that ended entitles nobody
			return
		}
		for _, renewal := range teamStoreRenewalsInTx(ctx, tx, period.NetworkId, period.Market, period.PaymentId) {
			if renewal.paidEndTime != nil {
				return
			}
		}
		// read with the network's billing held, so a refund on file later finds this credit and ends it
		if !reversed && teamStoreRefundedInTx(ctx, tx, period.Market, period.PaymentId) {
			returnErr = ErrTeamStoreRefunded
			return
		}
		paidEndTime := period.PaidEndTime.UTC()
		server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
			NetworkId:          period.NetworkId,
			SubscriptionType:   SubscriptionTypeTeam,
			StartTime:          period.StartTime.UTC(),
			EndTime:            endTime,
			NetRevenue:         period.NetRevenue,
			SubscriptionMarket: period.Market,
			TransactionId:      period.PaymentId,
			PurchaseToken:      period.PurchaseToken,
			PaidEndTime:        &paidEndTime,
		}))
		months := teamStoreMonths(period.StartTime.UTC(), paidEndTime, grace)
		for _, month := range months {
			addTeamStoreGrantInTx(ctx, tx, period, month, len(months))
		}
		SettleTeamSeatsInTx(ctx, tx, period.NetworkId, now)
		added = true
	}, server.TxReadCommitted)
	if added {
		UpdateProNetworkInConn(connOwner, ctx, period.NetworkId)
		glog.Infof("[quota][team]%s %s Team period to %s\n", period.NetworkId, period.Market, period.PaidEndTime.UTC().Format(time.RFC3339))
	}
	return
}

// Grants the Team one of the period's monthCount months under the payment's name. The renewal and its grants stand
// together or not at all, so an error raises.
func addTeamStoreGrantInTx(ctx context.Context, tx server.PgTx, period *TeamStorePeriod, month *teamStoreMonth, monthCount int) {
	grant, err := AddTeamPrepaidGrantInTx(ctx, tx, period.NetworkId, month.startTime, month.endTime, period.NetRevenue/NanoCents(monthCount))
	server.Raise(err)
	setTeamGrantTokenInTx(ctx, tx, grant.GrantBalanceId, teamStoreGrantToken(period.Market, period.PaymentId))
}

// Keeps the Team, and the seats its base includes, until holdEndTime while the store retries the payment of the period
// after this one: the tier and no data, since nothing was paid. held is false when the payment stands that long
// already, when a refund ended it, and when it was never credited.
func HoldTeamStorePeriod(ctx context.Context, period *TeamStorePeriod, holdEndTime time.Time, now time.Time) (held bool, returnErr error) {
	if !server.SidecarMg6Linked() {
		return false, ErrTeamGrantUnavailable
	}
	now = now.UTC()
	grace, _ := grantGrace(GrantKindTeam)
	endTime := holdEndTime.UTC().Add(grace)
	server.Tx(ctx, func(tx server.PgTx) {
		held = false
		if returnErr = lockTeamStoreInTx(ctx, tx, period.NetworkId); returnErr != nil {
			return
		}
		credited := false
		for _, renewal := range teamStoreRenewalsInTx(ctx, tx, period.NetworkId, period.Market, period.PaymentId) {
			if renewal.paidEndTime != nil {
				if renewal.endTime.Before(*renewal.paidEndTime) {
					return
				}
				credited = true
			}
			if !renewal.endTime.Before(endTime) {
				return
			}
		}
		if !credited || !now.Before(endTime) {
			return
		}
		server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
			NetworkId:          period.NetworkId,
			SubscriptionType:   SubscriptionTypeTeam,
			StartTime:          now,
			EndTime:            endTime,
			SubscriptionMarket: period.Market,
			TransactionId:      period.PaymentId,
			PurchaseToken:      period.PurchaseToken,
		}))
		grant, err := AddTeamKeepGrantInTx(ctx, tx, period.NetworkId, now, endTime)
		server.Raise(err)
		setTeamGrantTokenInTx(ctx, tx, grant.GrantBalanceId, teamStoreGrantToken(period.Market, period.PaymentId))
		held = true
	}, server.TxReadCommitted)
	if held {
		UpdateProNetwork(ctx, period.NetworkId)
		glog.Infof("[quota][team]%s %s keeps the Team to %s while it retries the payment\n", period.NetworkId, period.Market, endTime.Format(time.RFC3339))
	}
	return
}

// Puts on file, once, that the store gave the payment's money back, whether or not it was credited yet and whichever
// network it was for, nil where none is known: a refund can overtake the notice or the report of its payment, and none
// credits it after (AddTeamStorePeriod). Pro's record of a voided Google Play order is the same event
// (play_voided_order_model.go). The caller records it before it ends what the payment gave.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func AddTeamStoreRefundInConn(connOwner server.PgConn, ctx context.Context, market SubscriptionMarket, paymentId string, networkId *server.Id, reason string) (added bool) {
	if !server.SidecarMg6Linked() || paymentId == "" {
		return false
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		added = AddPaymentReconciliationEventOnceInTx(tx, ctx, &PaymentReconciliationEvent{
			RunId: server.NewId(), Store: market, NetworkId: networkId, Action: PaymentReconcileActionRefunded, Evidence: paymentId,
			Details: map[string]any{"reason": reason, "leg": "team"},
		})
	}, server.TxReadCommitted)
	return
}

// Whether AddTeamStoreRefundInConn put the payment's refund on file.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func TeamStorePaymentRefundedInConn(connOwner server.PgConn, ctx context.Context, market SubscriptionMarket, paymentId string) (refunded bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		refunded = teamStoreRefundedInTx(ctx, conn, market, paymentId)
	})
	return
}

func teamStoreRefundedInTx(ctx context.Context, tx server.PgCanQuery, market SubscriptionMarket, paymentId string) (refunded bool) {
	scanTeamSeatRow(ctx, tx, `
		SELECT EXISTS (
			SELECT 1 FROM payment_reconciliation_event
			WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
		)
	`, []any{market, PaymentReconcileActionRefunded, paymentId}, &refunded)
	return
}

// Runs change in the one transaction that may claim the grants a payment gave, which is never tried again by itself. One
// that finds them in use answers an error, and the store sends its notice again.
func changeTeamStoreInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, change func(tx server.PgTx) error) (returnErr error) {
	if r := server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			if returnErr = lockTeamStoreInTx(ctx, tx, networkId); returnErr == nil {
				returnErr = change(tx)
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return fmt.Errorf("a store's Team payment for network %s: %v", networkId, r)
	}
	return
}

// Ends, at now, what the store's payment gave the network: a refund, or access the store took back. The Team keeps
// what another market pays for. ended is false for a payment never credited, or ended already.
func EndTeamStorePayment(ctx context.Context, networkId server.Id, market SubscriptionMarket, paymentId string, now time.Time) (ended bool, returnErr error) {
	return EndTeamStorePaymentInConn(nil, ctx, networkId, market, paymentId, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func EndTeamStorePaymentInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, market SubscriptionMarket, paymentId string, now time.Time) (ended bool, returnErr error) {
	if !server.SidecarMg6Linked() || paymentId == "" {
		return false, nil
	}
	now = now.UTC()
	returnErr = changeTeamStoreInConn(connOwner, ctx, networkId, func(tx server.PgTx) error {
		for i, renewal := range teamStoreRenewalsInTx(ctx, tx, networkId, market, paymentId) {
			if !now.Before(renewal.endTime) {
				continue
			}
			// a row's end is of its key: each ends a microsecond apart
			setTeamStoreRenewalEndInTx(ctx, tx, networkId, market, paymentId, renewal, now.Add(-time.Duration(i)*time.Microsecond))
			ended = true
		}
		endTeamBalancesInTx(ctx, tx, networkId, teamBalanceIdsInTx(ctx, tx, `
			SELECT balance_id FROM transfer_balance
			WHERE network_id = $1 AND purchase_token = $2 AND $3 < end_time
			ORDER BY balance_id
		`, networkId, teamStoreGrantToken(market, paymentId), now), now)
		return nil
	})
	if returnErr != nil {
		return false, returnErr
	}
	if ended {
		UpdateProNetworkInConn(connOwner, ctx, networkId)
		glog.Infof("[quota][team]%s %s Team payment ended\n", networkId, market)
	}
	return
}

// Gives back what EndTeamStorePayment ended, for a store that reversed its refund: the period and each month's grant
// to the ends they had, with the data they had left. Retention deletes a grant some days after the refund ended it, and
// what it had left with it, so a month that is not over is granted whole where none of its own stands. A payment never
// credited is credited here.
func RestoreTeamStorePayment(ctx context.Context, period *TeamStorePeriod, now time.Time) (restored bool, returnErr error) {
	return RestoreTeamStorePaymentInConn(nil, ctx, period, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func RestoreTeamStorePaymentInConn(connOwner server.PgConn, ctx context.Context, period *TeamStorePeriod, now time.Time) (restored bool, returnErr error) {
	if restored, returnErr = addTeamStorePeriodInConn(connOwner, ctx, period, true, now); restored || returnErr != nil {
		return
	}
	now = now.UTC()
	grace, _ := grantGrace(GrantKindTeam)
	endTime := period.PaidEndTime.UTC().Add(grace)
	returnErr = changeTeamStoreInConn(connOwner, ctx, period.NetworkId, func(tx server.PgTx) error {
		if !now.Before(endTime) {
			return nil
		}
		for _, renewal := range teamStoreRenewalsInTx(ctx, tx, period.NetworkId, period.Market, period.PaymentId) {
			if renewal.paidEndTime != nil && renewal.endTime.Before(endTime) {
				setTeamStoreRenewalEndInTx(ctx, tx, period.NetworkId, period.Market, period.PaymentId, renewal, endTime)
				restored = true
			}
		}
		if !restored {
			return nil
		}
		// a transaction claims grants once, so every month's together
		months := teamStoreMonths(period.StartTime.UTC(), period.PaidEndTime.UTC(), grace)
		monthBalanceIds := make([][]server.Id, len(months))
		balanceIds := []server.Id{}
		for i, month := range months {
			monthBalanceIds[i] = teamBalanceIdsInTx(ctx, tx, `
				SELECT balance_id FROM transfer_balance
				WHERE network_id = $1 AND purchase_token = $2 AND start_time = $3 AND end_time < $4 AND $5 < $4
				ORDER BY balance_id
			`, period.NetworkId, teamStoreGrantToken(period.Market, period.PaymentId), month.startTime, month.endTime, now)
			balanceIds = append(balanceIds, monthBalanceIds[i]...)
		}
		if 0 < len(balanceIds) {
			ownTeamBalancesInTx(ctx, tx, balanceIds)
		}
		for i, month := range months {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE balance_id = ANY($1::uuid[])`, monthBalanceIds[i], month.endTime))
			if now.Before(month.endTime) && len(teamBalanceIdsInTx(ctx, tx, `
				SELECT balance_id FROM transfer_balance WHERE network_id = $1 AND purchase_token = $2 AND start_time = $3
			`, period.NetworkId, teamStoreGrantToken(period.Market, period.PaymentId), month.startTime)) == 0 {
				addTeamStoreGrantInTx(ctx, tx, period, month, len(months))
			}
		}
		SettleTeamSeatsInTx(ctx, tx, period.NetworkId, now)
		return nil
	})
	if returnErr != nil {
		return false, returnErr
	}
	if restored {
		UpdateProNetworkInConn(connOwner, ctx, period.NetworkId)
		glog.Infof("[quota][team]%s %s Team payment restored\n", period.NetworkId, period.Market)
	}
	return
}

// The network a store's Team payment was credited to, or nil.
func TeamStorePaymentNetworkId(ctx context.Context, market SubscriptionMarket, paymentId string) (networkId *server.Id) {
	return LiveTeamStorePaymentNetworkIdInConn(nil, ctx, market, paymentId, time.Time{})
}

// The network that holds what a store's Team payment gave past now, or nil. It is read by the grants' token, which has
// an index; the renewals have none a payment is found by.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func LiveTeamStorePaymentNetworkIdInConn(connOwner server.PgConn, ctx context.Context, market SubscriptionMarket, paymentId string, now time.Time) (networkId *server.Id) {
	if !server.SidecarMg6Linked() || paymentId == "" {
		return nil
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT network_id FROM transfer_balance WHERE purchase_token = $1 AND $2 < end_time LIMIT 1`,
			teamStoreGrantToken(market, paymentId), now.UTC())
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&networkId))
			}
		})
	})
	return
}

// Whether networkId was ever credited the store's payment, whatever ended it since. The renewal stands for good, where
// the grants LiveTeamStorePaymentNetworkIdInConn reads are deleted a while past their end.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func TeamStorePaymentCreditedInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, market SubscriptionMarket, paymentId string) (credited bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		scanTeamSeatRow(ctx, conn, `
			SELECT EXISTS (
				SELECT 1 FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4 AND paid_end_time IS NOT NULL
			)
		`, []any{networkId, SubscriptionTypeTeam, market, paymentId}, &credited)
	})
	return
}

// Whether a store bills the Team's included seats at now.
func TeamStoreLiveWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) (live bool) {
	if !server.SidecarMg6Linked() {
		return false
	}
	scanTeamSeatRow(ctx, query, `
		SELECT EXISTS (
			SELECT 1 FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = ANY($3::varchar[]) AND start_time <= $4 AND $4 < end_time
		)
	`, []any{networkId, SubscriptionTypeTeam, teamStoreMarkets(), now.UTC()}, &live)
	return
}

// TeamStoreLiveWithQuery on a session of its own.
func TeamStoreLive(ctx context.Context, networkId server.Id, now time.Time) (live bool) {
	server.Db(ctx, func(conn server.PgConn) {
		live = TeamStoreLiveWithQuery(ctx, conn, networkId, now)
	})
	return
}
