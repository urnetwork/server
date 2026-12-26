package model

// The days of a store plan that the network had paid for already in another way
// are given back, so that nobody pays for a day twice.
//
// A plan paid by card, with a coin or with gamma starts where the paid days end
// (pro_paid_cover_model.go). An App Store or Google Play period can't: the store
// charges for it at its own start, and again at its end. So the credit of each
// charged period gives its overlap back: the part of the period that another
// paid window covers is added, once, after everything the network has paid for.
//
// The days added are a make-good (payment_make_good_slide_model.go): a manual
// supporter renewal with no revenue, after the network's latest paid end, that
// slides up when a window before it ends early. Its transaction id names the
// store's period, so a period is given back once however often the store reports
// it, and the end of any window finds the days that no longer stand. An upgrade
// at the store starts the new period inside the old one: the days that the old
// one gave back are not given back again.
//
// Only days somebody paid for count, on both sides (proRenewalRow.paidFor): a free
// trial, a free grant, a grace period and a billing hold give nothing and take
// nothing. A plan that waits for its start covers no day before it. A store
// period that is refunded or revoked gives its days back up, and when the other
// plan is cut short, what remains is its overlap up to the cut
// (trimStoreOverlapsInTx).

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The days given back for a store's period:
// makegood:store:<market>:<unix start>:<unix paid end>.
const storeOverlapTransactionPrefix = makeGoodTransactionPrefix + "store:"

// A shorter overlap is a store's clock and another's not agreeing on the second.
const storeOverlapMin = time.Minute

func storeOverlapTransactionId(market SubscriptionMarket, startTime time.Time, paidEndTime time.Time) string {
	return fmt.Sprintf("%s%s:%d:%d", storeOverlapTransactionPrefix, market, startTime.Unix(), paidEndTime.Unix())
}

func parseStoreOverlapTransactionId(transactionId string) (market SubscriptionMarket, startTime time.Time, paidEndTime time.Time, ok bool) {
	name, found := strings.CutPrefix(transactionId, storeOverlapTransactionPrefix)
	parts := strings.Split(name, ":")
	if !found || len(parts) != 3 {
		return
	}
	start, startErr := strconv.ParseInt(parts[1], 10, 64)
	paidEnd, paidEndErr := strconv.ParseInt(parts[2], 10, 64)
	if startErr != nil || paidEndErr != nil {
		return
	}
	return parts[0], time.Unix(start, 0).UTC(), time.Unix(paidEnd, 0).UTC(), true
}

// GiveBackStoreOverlapInTx gives back the days of a store's charged period, from
// startTime to paidEndTime, that the network had paid for in another way, and
// returns how much. The credit calls it after it added the period's renewal, in
// the same ReadCommitted transaction, and never for a free trial or a test
// purchase. 0 when nothing overlaps, or the period was given back before.
func GiveBackStoreOverlapInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	startTime time.Time,
	paidEndTime time.Time,
	now time.Time,
) (added time.Duration) {
	if !startTime.Before(paidEndTime) || !isReadCommittedInTx(tx, ctx) {
		return 0
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	rows := readProRenewalRowsInTx(tx, ctx, networkId, startTime)
	for _, row := range rows {
		givenMarket, givenStartTime, givenPaidEndTime, given := parseStoreOverlapTransactionId(row.transactionId)
		if !given || givenMarket != market {
			continue
		}
		if givenPaidEndTime.Unix() == paidEndTime.Unix() {
			return 0
		}
		if !startTime.Before(givenStartTime) && startTime.Before(givenPaidEndTime) {
			// upgraded within that period
			startTime = givenPaidEndTime
		}
	}
	transactionId := storeOverlapTransactionId(market, startTime, paidEndTime)
	overlap := paidOverlap(rows, market, transactionId, startTime, paidEndTime)
	if overlap < storeOverlapMin {
		return 0
	}
	addStartTime := paidProCoverEnd(rows, nil, now)
	addEndTime := addStartTime.Add(overlap)
	server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          addStartTime,
		EndTime:            addEndTime,
		SubscriptionMarket: SubscriptionMarketManual,
		TransactionId:      transactionId,
		PaidEndTime:        &addEndTime,
	}))
	// the days start now when the period was credited after it ended
	grantProCycleInTx(tx, ctx, networkId, now)
	glog.Infof("[sub]network %s: %s of a %s period were paid for already and are added from %s\n", networkId, overlap, market, addStartTime.UTC().Format(time.RFC3339))
	return overlap
}

// trimStoreOverlapsInTx takes back, after a window of the network ended early,
// the days given back that no longer stand and haven't started: all of a
// refunded or revoked store period's, and of the others what is more than their
// overlap now. The end calls it, under the network's locks, before it slides the
// make-goods up. The earliest start of a window it changed; nil for none.
//
// returned are the paid ends of App Store periods whose payment went back though
// they were over, so that no end cut them (RevokeAppleOverlapInTx).
func trimStoreOverlapsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time, returned ...time.Time) (changedFrom *time.Time) {
	after := now
	given := false
	for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
		if _, startTime, _, ok := parseStoreOverlapTransactionId(row.transactionId); ok && now.Before(row.startTime) {
			given = true
			after = server.MinTime(after, startTime)
		}
	}
	if !given {
		return nil
	}
	rows := readProRenewalRowsInTx(tx, ctx, networkId, after)
	for i := 0; i < len(rows); i += 1 {
		row := rows[i]
		market, startTime, paidEndTime, ok := parseStoreOverlapTransactionId(row.transactionId)
		if !ok || !now.Before(row.startTime) {
			continue
		}
		overlap := time.Duration(0)
		wentBack := market == SubscriptionMarketApple && slices.ContainsFunc(returned, func(returnedEndTime time.Time) bool {
			return returnedEndTime.Unix() == paidEndTime.Unix()
		})
		if !wentBack && storePeriodStands(rows, market, paidEndTime) {
			overlap = paidOverlap(rows, market, row.transactionId, startTime, paidEndTime)
		}
		if row.endTime.Sub(row.startTime) < overlap+storeOverlapMin {
			continue
		}
		if changedFrom == nil || row.startTime.Before(*changedFrom) {
			changedFrom = &row.startTime
		}
		if overlap < storeOverlapMin {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					DELETE FROM subscription_renewal
					WHERE
						network_id = $1 AND
						subscription_type = $2 AND
						market = $3 AND
						transaction_id = $4
				`,
				networkId,
				SubscriptionTypeSupporter,
				SubscriptionMarketManual,
				row.transactionId,
			))
			rows = slices.Delete(rows, i, i+1)
			i -= 1
		} else {
			endTime := row.startTime.Add(overlap)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE subscription_renewal
					SET
						end_time = $5,
						paid_end_time = $5
					WHERE
						network_id = $1 AND
						subscription_type = $2 AND
						market = $3 AND
						transaction_id = $4
				`,
				networkId,
				SubscriptionTypeSupporter,
				SubscriptionMarketManual,
				row.transactionId,
				endTime,
			))
			rows[i].endTime = endTime
			rows[i].paidEndTime = &endTime
		}
		glog.Infof("[sub]network %s: of the days given back for a %s period, %s remain\n", networkId, market, max(0, overlap))
	}
	return
}

// slideMakeGoodsAfterEndInTx slides the network's make-goods up after an end cut
// one of its windows (payment_make_good_slide_model.go). The days given back that
// the end leaves without ground go first, and what is behind them moves up too.
func slideMakeGoodsAfterEndInTx(tx server.PgTx, ctx context.Context, networkId server.Id, makeGoodStackedAfter map[server.Id]time.Time, now time.Time) {
	stackedAfter, stacked := makeGoodStackedAfter[networkId]
	if !stacked {
		return
	}
	if changedFrom := trimStoreOverlapsInTx(tx, ctx, networkId, now); changedFrom != nil {
		stackedAfter = server.MinTime(stackedAfter, *changedFrom)
	}
	slideStackedMakeGoodsInTx(tx, ctx, networkId, stackedAfter, now)
}

// Whether the store's period is still paid for: its renewal is there, and nothing
// cut it before its paid end.
func storePeriodStands(rows []proRenewalRow, market SubscriptionMarket, paidEndTime time.Time) bool {
	return slices.ContainsFunc(rows, func(row proRenewalRow) bool {
		return row.market == market &&
			row.paidFor() &&
			row.paidEndTime != nil &&
			row.paidEndTime.Unix() == paidEndTime.Unix() &&
			!row.endTime.Before(*row.paidEndTime)
	})
}

// How much of [startTime, endTime) the rows of every other market pay for, each
// moment once. The store's own rows are left out, and the days given back for
// this period (transactionId).
func paidOverlap(rows []proRenewalRow, market SubscriptionMarket, transactionId string, startTime time.Time, endTime time.Time) (overlap time.Duration) {
	type window struct {
		row         proRenewalRow
		startTime   time.Time
		paidEndTime time.Time
	}
	windows := []window{}
	for _, row := range rows {
		if paidEndTime, paid := row.paidEnd(); paid && row.market != market && row.transactionId != transactionId {
			windows = append(windows, window{row: row, startTime: row.startTime, paidEndTime: paidEndTime})
		}
	}
	slices.SortStableFunc(windows, func(a window, b window) int {
		return a.paidEndTime.Compare(b.paidEndTime)
	})
	// a Google Play row starts at the purchase's first start: its own period
	// starts where the period before it ended (proPaidPeriods), a trial's
	// too
	playEndTimes := map[string]time.Time{}
	paidWindows := []window{}
	for _, w := range windows {
		if w.row.market == SubscriptionMarketGoogle && w.row.purchaseToken != "" {
			if previousEndTime, ok := playEndTimes[w.row.purchaseToken]; ok && w.startTime.Before(previousEndTime) {
				w.startTime = previousEndTime
			}
			playEndTimes[w.row.purchaseToken] = w.paidEndTime
			if w.paidEndTime.Sub(w.startTime) < PlayShortestPaidPeriod && !w.row.playPaidRest() {
				continue
			}
		}
		if w.row.paidFor() {
			paidWindows = append(paidWindows, w)
		}
	}
	slices.SortStableFunc(paidWindows, func(a window, b window) int {
		return a.startTime.Compare(b.startTime)
	})
	coveredTo := startTime
	for _, w := range paidWindows {
		from := server.MaxTime(coveredTo, w.startTime)
		to := server.MinTime(w.paidEndTime, endTime)
		if from.Before(to) {
			overlap += to.Sub(from)
			coveredTo = to
		}
	}
	return
}

// RevokeAppleOverlapInTx takes back the days given back for an App Store
// transaction whose payment was refunded or revoked, for a period that is over
// too: the end has nothing left to cut then (endReconciledEntitlementInTx does
// this for the periods it cuts). Days that already run stay.
func RevokeAppleOverlapInTx(tx server.PgTx, ctx context.Context, transactionId string, now time.Time) {
	for networkId, returned := range applePaidEndTimesInTx(tx, ctx, transactionId) {
		if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
			// the network was removed
			continue
		}
		lockProGrantCycleInTx(tx, ctx, networkId)
		if changedFrom := trimStoreOverlapsInTx(tx, ctx, networkId, now, returned...); changedFrom != nil {
			slideStackedMakeGoodsInTx(tx, ctx, networkId, *changedFrom, now)
		}
	}
}

// The ends of the transaction's paid periods, by network.
func applePaidEndTimesInTx(tx server.PgTx, ctx context.Context, transactionId string) (paidEndTimes map[server.Id][]time.Time) {
	paidEndTimes = map[server.Id][]time.Time{}
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id, paid_end_time
			FROM subscription_renewal
			WHERE
				subscription_type = $1 AND
				market = $2 AND
				transaction_id = $3 AND
				paid_end_time IS NOT NULL
		`,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		transactionId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			var paidEndTime time.Time
			server.Raise(result.Scan(&networkId, &paidEndTime))
			paidEndTimes[networkId] = append(paidEndTimes[networkId], paidEndTime)
		}
	})
	return
}

// giveBackRestoredStoreOverlapInTx gives back the overlap of a store period whose
// refund was reversed: the refund took it back.
func giveBackRestoredStoreOverlapInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string, now time.Time) {
	for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
		if row.market == market && row.transactionId == transactionId && row.paidEndTime != nil && row.paidFor() {
			GiveBackStoreOverlapInTx(tx, ctx, networkId, market, row.startTime, *row.paidEndTime, now)
		}
	}
}
