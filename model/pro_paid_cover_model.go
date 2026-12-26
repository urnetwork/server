package model

// The Pro a network has paid for already, read by a credit that adds more of
// it, so that no day is paid for twice.
//
//   - A term paid with a coin or with gamma, and a card plan's first paid
//     period, start where the network's paid Pro ends (PaidProCoverEndInTx),
//     not at their payment. Before, a coin year
//     paid while a card plan ran started at once, and the days the two shared
//     were paid for twice. When the cover ends early, the hourly
//     RebaseQueuedGiftYears moves the waiting term up, as it does a gift year.
//   - A card subscription that starts while another one bills the network is
//     credited, and its credit records it for an operator
//     (OtherSubscriptionRunsInTx).
//
// Both read under the network's cycle grant lock, which every credit takes
// (GrantProCycleInTx): of two credits at once, the second reads the first's.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// PaidProCoverEndInTx is when the Pro the network has paid for at `now` ends:
// the latest paid end of its supporter renewals in every market, never before
// `now`. A renewal counts when somebody paid for its days (proRenewalRow.paidFor):
// it carries revenue, is a gift year, or gives back days that were paid for. A free
// trial, a free grant and a billing hold pay for no day, and delay nothing. Its
// grace doesn't count, since it
// pays for no day either, and the cycles are cut from paid periods. A term that
// waits for its start counts, so a second waits for the first.
//
// The caller's transaction is ReadCommitted; in any other it is `now`.
func PaidProCoverEndInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) time.Time {
	if !isReadCommittedInTx(tx, ctx) {
		return now
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	return paidProCoverEnd(readProRenewalRowsInTx(tx, ctx, networkId, now), nil, now)
}

// PaidProCoverEndBesideInTx is PaidProCoverEndInTx without the period `given`
// back: the payment being credited took its unused days off its price, so they
// are no longer paid for beside it. nil for none.
func PaidProCoverEndBesideInTx(tx server.PgTx, ctx context.Context, networkId server.Id, given *ProPeriodGivenBack, now time.Time) time.Time {
	if !isReadCommittedInTx(tx, ctx) {
		return now
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	return paidProCoverEndBeside(tx, ctx, networkId, given, now)
}

// ProPeriodGivenBack is a paid period of a market whose unused days another
// payment took off its price. The store names it by its end.
type ProPeriodGivenBack struct {
	Market SubscriptionMarket
	// where the unused days start
	StartTime time.Time
	// where the period, and they, end
	PaidEndTime time.Time
}

// GetPaidProCoverEnd is PaidProCoverEndInTx for a reader that credits nothing,
// without the lock. nil when nothing paid for runs past `now`.
func GetPaidProCoverEnd(ctx context.Context, networkId server.Id, now time.Time) *time.Time {
	return GetPaidProCoverEndBeside(ctx, networkId, nil, now)
}

// GetPaidProCoverEndBeside is PaidProCoverEndBesideInTx for such a reader.
func GetPaidProCoverEndBeside(ctx context.Context, networkId server.Id, given *ProPeriodGivenBack, now time.Time) *time.Time {
	end := now
	server.Tx(ctx, func(tx server.PgTx) {
		end = paidProCoverEndBeside(tx, ctx, networkId, given, now)
	}, server.TxReadCommitted)
	if !now.Before(end) {
		return nil
	}
	return &end
}

// paidProCoverEndBeside is paidProCoverEnd of the network's rows. The days given back
// for the period `given` count without its unused days (storeOverlapRowsBeside), which
// reads the rows from that period's start.
func paidProCoverEndBeside(tx server.PgTx, ctx context.Context, networkId server.Id, given *ProPeriodGivenBack, now time.Time) time.Time {
	rows := readProRenewalRowsInTx(tx, ctx, networkId, now)
	if given != nil {
		for _, row := range rows {
			if market, startTime, paidEndTime, ok := parseStoreOverlapTransactionId(row.transactionId); ok && startTime.Before(now) &&
				market == given.Market && paidEndTime.Unix() == given.PaidEndTime.Unix() {
				rows = storeOverlapRowsBeside(readProRenewalRowsInTx(tx, ctx, networkId, startTime), given, now)
				break
			}
		}
	}
	return paidProCoverEnd(rows, given, now)
}

func paidProCoverEnd(rows []proRenewalRow, given *ProPeriodGivenBack, now time.Time) time.Time {
	end := now
	for _, row := range rows {
		if !row.paidFor() {
			continue
		}
		paidEndTime, paid := row.paidEnd()
		if !paid || given != nil && row.market == given.Market && paidEndTime.Equal(given.PaidEndTime) {
			continue
		}
		if end.Before(paidEndTime) {
			end = paidEndTime
		}
	}
	return end
}

// paidProCoverRow is whether the row is paid Pro cover, the Pro that a gift year queues
// behind and that keeps a waiting term waiting: somebody paid for its days, and no end
// inverted it. An end sets end_time to the moment it ended, so a window ended early
// covers nothing after it. Its end counts with the grace, in which a subscription
// still retries a payment.
func paidProCoverRow(row proRenewalRow) bool {
	return row.paidFor() && row.startTime.Before(row.endTime)
}

// paidProCoverRuns is whether paid Pro cover runs at `at`.
func paidProCoverRuns(rows []proRenewalRow, at time.Time) bool {
	return slices.ContainsFunc(rows, func(row proRenewalRow) bool {
		return paidProCoverRow(row) && !at.Before(row.startTime) && at.Before(row.endTime)
	})
}

// OtherSubscriptionRunsInTx is whether a subscription of `market`, other than the
// one whose credit is `transactionId`, covers the network at `now`. A window
// counts to its paid end, a trial's included, and a billing hold to its end.
//
// The caller's transaction is ReadCommitted; in any other it is false.
func OtherSubscriptionRunsInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	now time.Time,
) (runs bool) {
	if !isReadCommittedInTx(tx, ctx) {
		return false
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal renewal
				WHERE
					renewal.network_id = $1 AND
					renewal.subscription_type = $2 AND
					renewal.market = $3 AND
					COALESCE(renewal.transaction_id, '') <> $4 AND
					renewal.start_time <= $5 AND
					$5 < `+proRenewalOpenEndSql("renewal")+`
			)
		`,
		networkId,
		SubscriptionTypeSupporter,
		market,
		transactionId,
		now,
	).Scan(&runs))
	return
}

// SubscriptionPeriodRuns is whether a period of a subscription of `market`, a free
// trial's included and its grace left out, covers the network at `now`. A row with
// no recorded paid end counts as none.
func SubscriptionPeriodRuns(ctx context.Context, networkId server.Id, market SubscriptionMarket, now time.Time) (runs bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM subscription_renewal
					WHERE
						network_id = $1 AND
						subscription_type = $2 AND
						market = $3 AND
						start_time <= $4 AND
						$4 < end_time AND
						$4 < paid_end_time
				)
			`,
			networkId,
			SubscriptionTypeSupporter,
			market,
			now,
		).Scan(&runs))
	})
	return
}

// ProTerm is the window one payment was credited with.
type ProTerm struct {
	StartTime time.Time
	// where the days paid for end
	PaidEndTime time.Time
	// with the grace
	EndTime time.Time
}

// GetProTerm is the window the payment `transactionId` of `market` was credited
// with, as it is now: a waiting one can have moved up, and one whose payment went
// back ends where it was ended. nil for none.
func GetProTerm(ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string) (term *ProTerm) {
	server.Tx(ctx, func(tx server.PgTx) {
		term = GetProTermInTx(tx, ctx, networkId, market, transactionId)
	}, server.TxReadCommitted)
	return
}

func GetProTermInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string) (term *ProTerm) {
	result, err := tx.Query(
		ctx,
		`
			SELECT start_time, COALESCE(paid_end_time, end_time), end_time
			FROM subscription_renewal
			WHERE
				network_id = $1 AND
				subscription_type = $2 AND
				market = $3 AND
				transaction_id = $4
			ORDER BY end_time DESC
			LIMIT 1
		`,
		networkId,
		SubscriptionTypeSupporter,
		market,
		transactionId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			term = &ProTerm{}
			server.Raise(result.Scan(&term.StartTime, &term.PaidEndTime, &term.EndTime))
		}
	})
	return
}

// The markets whose terms can wait for the network's paid Pro to end: gift
// years, terms paid with a coin or with gamma, and card plans.
var queuedProMarkets = slices.Concat([]string{SubscriptionMarketGift, SubscriptionMarketGamma, SubscriptionMarketStripe}, SubscriptionOneTimeCryptoMarkets)
