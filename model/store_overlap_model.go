package model

// The days of a store plan, of a card plan that renews, or of a month paid by x402,
// that the network had paid for already in another way are given back, so that nobody
// pays for a day twice.
//
// A plan paid by card, with a coin or with gamma starts where the paid days end
// (pro_paid_cover_model.go). An App Store or Google Play period can't: the store
// charges for it at its own start, and again at its end. Nor can the renewal of a
// card plan that runs: Stripe charges for it where the period before it ended, also
// when days given back or a gift year start there. And an x402 month starts at its
// payment, since whoever pays one needs its plan and its data at once (a Team month
// bought beside a live one starts where that ends). So the credit of each such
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
//
// A refund or a dispute shuts a period: its window ends then. When the money comes
// back, the window does too while the period runs, and the time it was shut is given
// back the same way, with the period's overlap (storeShut).

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The days given back for a store's period, a card plan's, or an x402 month:
// makegood:store:<market>:<unix start>:<unix paid end>, and for a period that was
// shut also :<unix shut>:<unix back>.
const storeOverlapTransactionPrefix = makeGoodTransactionPrefix + "store:"

// A shorter overlap is a store's clock and another's not agreeing on the second.
const storeOverlapMin = time.Minute

// The part of a period without its window: from the refund or the dispute that ended
// it to the time its money came back, or to its paid end.
type storeShut struct {
	startTime time.Time
	endTime   time.Time
}

func storeOverlapTransactionId(market SubscriptionMarket, startTime time.Time, paidEndTime time.Time, shut *storeShut) string {
	transactionId := fmt.Sprintf("%s%s:%d:%d", storeOverlapTransactionPrefix, market, startTime.Unix(), paidEndTime.Unix())
	if shut != nil {
		transactionId += fmt.Sprintf(":%d:%d", shut.startTime.Unix(), shut.endTime.Unix())
	}
	return transactionId
}

func parseStoreOverlapTransactionId(transactionId string) (market SubscriptionMarket, startTime time.Time, paidEndTime time.Time, ok bool) {
	market, times, ok := storeOverlapTransactionTimes(transactionId)
	if !ok {
		return
	}
	return market, times[0], times[1], true
}

// The time the period of the days given back was shut; nil when it wasn't.
func storeOverlapTransactionShut(transactionId string) *storeShut {
	_, times, ok := storeOverlapTransactionTimes(transactionId)
	if !ok || len(times) != 4 {
		return nil
	}
	return &storeShut{startTime: times[2], endTime: times[3]}
}

// The market and the 2 or 4 times that the transaction id names.
func storeOverlapTransactionTimes(transactionId string) (market SubscriptionMarket, times []time.Time, ok bool) {
	name, found := strings.CutPrefix(transactionId, storeOverlapTransactionPrefix)
	parts := strings.Split(name, ":")
	if !found || len(parts) != 3 && len(parts) != 5 {
		return
	}
	for _, part := range parts[1:] {
		unix, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return
		}
		times = append(times, time.Unix(unix, 0).UTC())
	}
	return parts[0], times, true
}

// GiveBackStoreOverlapInTx gives back the days of a store's charged period, of one a
// card plan renewed for, or of an x402 month, from startTime to paidEndTime, that the
// network had paid for in another way, and returns how much. The credit calls it
// after it added the period's renewal, in the same ReadCommitted transaction, and
// never for a free trial or a test purchase. 0 when nothing overlaps, or the period
// was given back before.
func GiveBackStoreOverlapInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	startTime time.Time,
	paidEndTime time.Time,
	now time.Time,
) (added time.Duration) {
	return giveBackStorePeriodInTx(tx, ctx, networkId, market, startTime, paidEndTime, nil, 0, now)
}

// X402MonthStartInTx is when a month that the network pays for by x402 starts: at
// startTime, or, when another x402 month of it ends in the same second as this one
// would, in the last second before it that is free. The days a month gives back are
// known by the second its period ends in, and a program can pay for two months at
// once: each needs a second of its own. It is an earlier second, not a later one, so
// that the month runs once its payment is answered, and a Team month paid next
// follows it. The month's credit calls it before it writes the month, in the same
// ReadCommitted transaction; the network's lock it takes holds the network's other
// x402 credits back until that commits.
func X402MonthStartInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	startTime time.Time,
	month time.Duration,
) time.Time {
	if !isReadCommittedInTx(tx, ctx) {
		return startTime
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	paidEnds := map[int64]bool{}
	result, err := tx.Query(
		ctx,
		`
			SELECT paid_end_time
			FROM subscription_renewal
			WHERE
				network_id = $1 AND
				subscription_type = $2 AND
				market = $3 AND
				$4 < paid_end_time
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketX402,
		startTime,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var paidEndTime time.Time
			server.Raise(result.Scan(&paidEndTime))
			paidEnds[paidEndTime.Unix()] = true
		}
	})
	for paidEnds[startTime.Add(month).Unix()] {
		startTime = startTime.Add(-time.Second)
	}
	return startTime
}

// giveBackStorePeriodInTx is GiveBackStoreOverlapInTx for a period that can have been
// shut: it gives that time back as well, less what comes back otherwise (returned).
func giveBackStorePeriodInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	startTime time.Time,
	paidEndTime time.Time,
	shut *storeShut,
	returned time.Duration,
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
		if market != SubscriptionMarketX402 && !startTime.Before(givenStartTime) && startTime.Before(givenPaidEndTime) {
			// upgraded within that period
			startTime = givenPaidEndTime
		}
	}
	transactionId := storeOverlapTransactionId(market, startTime, paidEndTime, shut)
	added = storePeriodOwed(rows, market, transactionId, startTime, paidEndTime, shut) - returned
	if added < storeOverlapMin {
		return 0
	}
	addStartTime := paidProCoverEnd(rows, nil, now)
	addEndTime := addStartTime.Add(added)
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
	glog.Infof("[sub]network %s: %s of a %s period were paid for already or shut and are added from %s\n", networkId, added, market, addStartTime.UTC().Format(time.RFC3339))
	return added
}

// storePeriodOwed is how much of the period, paid for up to paidTo, the network has to
// get back: all of the time it was shut, and of the rest what other windows pay for.
func storePeriodOwed(rows []proRenewalRow, market SubscriptionMarket, transactionId string, startTime time.Time, paidTo time.Time, shut *storeShut) (owed time.Duration) {
	if shut == nil {
		return paidOverlap(rows, market, transactionId, startTime, paidTo)
	}
	owed = paidOverlap(rows, market, transactionId, startTime, server.MinTime(shut.startTime, paidTo))
	if shut.startTime.Before(paidTo) {
		owed += server.MinTime(shut.endTime, paidTo).Sub(shut.startTime)
	}
	if shut.endTime.Before(paidTo) {
		owed += paidOverlap(rows, market, transactionId, shut.endTime, paidTo)
	}
	return
}

// trimStoreOverlapsInTx takes back, after a window of the network ended early,
// the days given back that no longer stand and haven't started: all of a
// refunded or revoked store period's, and of the others what is more than their
// overlap now. The end calls it, under the network's locks, before it slides the
// make-goods up. The earliest start of a window it changed; nil for none.
//
// returned are the network's periods whose payment went back, or a part of it,
// though no end cut them: a refund of a period that was over (RevokeStoreOverlapInTx),
// and a change to another plan (GiveUpStoreOverlapInTx).
func trimStoreOverlapsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time, returned ...storePeriod) (changedFrom *time.Time) {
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
		shut := storeOverlapTransactionShut(row.transactionId)
		// a period that was over when its money came back stands with its window cut
		if shut != nil && !shut.endTime.Before(paidEndTime) || storePeriodStands(rows, market, paidEndTime) {
			paidTo := paidEndTime
			for _, period := range returned {
				if period.market == market && period.paidEndTime.Unix() == paidEndTime.Unix() {
					paidTo = period.paidTo
				}
			}
			overlap = storePeriodOwed(rows, market, row.transactionId, startTime, paidTo, shut)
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
// this period (transactionId). Of x402's rows only the month itself is left out:
// another one is a payment of its own, no renewal. The Pro days added after a Team are
// left out too: what covers them puts them after itself (settleTeamProDaysInTx).
func paidOverlap(rows []proRenewalRow, market SubscriptionMarket, transactionId string, startTime time.Time, endTime time.Time) (overlap time.Duration) {
	_, _, periodPaidEndTime, _ := parseStoreOverlapTransactionId(transactionId)
	paidWindows := paidProWindows(rows, func(row proRenewalRow, paidEndTime time.Time) bool {
		own := row.market == market && (market != SubscriptionMarketX402 || paidEndTime.Unix() == periodPaidEndTime.Unix())
		return !own && row.transactionId != transactionId && !isTeamProDays(row.transactionId)
	})
	coveredTo := startTime
	for _, w := range paidWindows {
		from := server.MaxTime(coveredTo, w.startTime)
		to := server.MinTime(w.endTime, endTime)
		if from.Before(to) {
			overlap += to.Sub(from)
			coveredTo = to
		}
	}
	return
}

// The windows that the rows pay for, by start; only those of rows that counts wants, nil
// for all.
func paidProWindows(rows []proRenewalRow, counts func(row proRenewalRow, paidEndTime time.Time) bool) (paidWindows []proSpan) {
	type window struct {
		row         proRenewalRow
		startTime   time.Time
		paidEndTime time.Time
	}
	windows := []window{}
	for _, row := range rows {
		if paidEndTime, paid := row.paidEnd(); paid && (counts == nil || counts(row, paidEndTime)) {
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
			paidWindows = append(paidWindows, proSpan{startTime: w.startTime, endTime: w.paidEndTime})
		}
	}
	slices.SortStableFunc(paidWindows, func(a proSpan, b proSpan) int {
		return a.startTime.Compare(b.startTime)
	})
	return
}

// RevokeStoreOverlapInTx takes back the days given back for the periods a store
// transaction paid for (an App Store transaction, a Stripe invoice) when its payment
// was refunded, disputed or revoked, for a period that is over too: the end has
// nothing left to cut then (endReconciledEntitlementInTx does this for the periods it
// cuts). Days that already run stay, but not those of a period that was shut: they are
// the period itself, and end now. A transaction a goodwill marker keeps past now
// keeps them all, as it keeps its window. It returns the networks whose running days
// ended; the caller refreshes their Pro cache after the commit.
func RevokeStoreOverlapInTx(tx server.PgTx, ctx context.Context, market SubscriptionMarket, transactionId string, now time.Time) (endedNetworkIds []server.Id) {
	returned := map[server.Id][]storePeriod{}
	for _, period := range storePeriodsInTx(tx, ctx, market, transactionId) {
		period.paidTo = period.startTime
		returned[period.networkId] = append(returned[period.networkId], period)
	}
	if len(returned) == 0 || paymentGoodwillKeptTransactionIdsInTx(tx, ctx, market, nil, []string{transactionId}, now)[transactionId] {
		return
	}
	for networkId, periods := range returned {
		if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
			// the network was removed
			continue
		}
		lockProGrantCycleInTx(tx, ctx, networkId)
		if changedFrom := trimStoreOverlapsInTx(tx, ctx, networkId, now, periods...); changedFrom != nil {
			slideStackedMakeGoodsInTx(tx, ctx, networkId, *changedFrom, now)
		}
		setProPaymentReturnedInTx(tx, ctx, networkId, market, transactionId, true)
		if settleTeamProDaysInTx(tx, ctx, networkId, now) {
			endedNetworkIds = append(endedNetworkIds, networkId)
		}
		for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
			givenMarket, _, paidEndTime, _ := parseStoreOverlapTransactionId(row.transactionId)
			if storeOverlapTransactionShut(row.transactionId) == nil || givenMarket != market || now.Before(row.startTime) {
				continue
			}
			if slices.ContainsFunc(periods, func(period storePeriod) bool { return period.paidEndTime.Unix() == paidEndTime.Unix() }) {
				endedNetworkIds = append(endedNetworkIds, endReconciledEntitlementInTx(tx, ctx, &networkId, SubscriptionMarketManual, []string{row.transactionId}, "", now)...)
			}
		}
	}
	return
}

// GiveUpStoreOverlapInTx takes back, of the days given back for the period `given`,
// those for its unused days: the payment of a change to another plan took them off
// its price, so they are no longer paid for twice. What the period covered until the
// change stays. The caller holds the network's payment lock.
func GiveUpStoreOverlapInTx(tx server.PgTx, ctx context.Context, networkId server.Id, given *ProPeriodGivenBack, now time.Time) {
	lockProGrantCycleInTx(tx, ctx, networkId)
	changedFrom := trimStoreOverlapsInTx(tx, ctx, networkId, now, storePeriod{
		networkId:   networkId,
		market:      given.Market,
		paidEndTime: given.PaidEndTime,
		paidTo:      given.StartTime,
	})
	if changedFrom != nil {
		slideStackedMakeGoodsInTx(tx, ctx, networkId, *changedFrom, now)
	}
}

// storeOverlapRowsBeside is the network's rows as GiveUpStoreOverlapInTx leaves them,
// for a reader that asks before the change is paid: the days given back for the period
// `given` without its unused ones, and the make-goods behind them slid up. `rows` reach
// back to that period's start.
func storeOverlapRowsBeside(rows []proRenewalRow, given *ProPeriodGivenBack, now time.Time) []proRenewalRow {
	for i, row := range rows {
		market, startTime, paidEndTime, ok := parseStoreOverlapTransactionId(row.transactionId)
		if !ok || !now.Before(row.startTime) || market != given.Market || paidEndTime.Unix() != given.PaidEndTime.Unix() {
			continue
		}
		overlap := storePeriodOwed(rows, market, row.transactionId, startTime, given.StartTime, storeOverlapTransactionShut(row.transactionId))
		if row.endTime.Sub(row.startTime) < overlap+storeOverlapMin {
			return rows
		}
		rows = slices.Clone(rows)
		if overlap < storeOverlapMin {
			rows = slices.Delete(rows, i, i+1)
		} else {
			endTime := row.startTime.Add(overlap)
			rows[i].endTime = endTime
			rows[i].paidEndTime = &endTime
		}
		stackedRows, coverRows := stackedMakeGoods(rows, row.startTime, now)
		for _, makeGood := range stackedRows {
			slidRow, _ := slidMakeGood(makeGood, coverRows, now)
			coverRows = append(coverRows, slidRow)
		}
		return coverRows
	}
	return rows
}

// GiveBackStoreOverlapAgainInTx gives back the overlap of the transaction's periods
// on the network after its refund was reversed or its dispute was won: the refund or
// the dispute took it back, for a period that is over too (RevokeStoreOverlapInTx). A
// period that is still cut gives nothing, and one whose days are there gives nothing
// twice.
func GiveBackStoreOverlapAgainInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string, now time.Time) (added time.Duration) {
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		// the network was removed
		return 0
	}
	setProPaymentReturnedInTx(tx, ctx, networkId, market, transactionId, false)
	for _, period := range storePeriodsInTx(tx, ctx, market, transactionId) {
		if period.networkId == networkId && storePeriodStands(readProRenewalRowsInTx(tx, ctx, networkId, period.startTime), market, period.paidEndTime) {
			added += GiveBackStoreOverlapInTx(tx, ctx, networkId, market, period.startTime, period.paidEndTime, now)
		}
	}
	settleTeamProDaysInTx(tx, ctx, networkId, now)
	return
}

// GiveBackEndedStorePeriodInTx gives back a period whose money came back after its paid
// end: the time from the end of its window, by a refund or a dispute, to its paid end,
// and its overlap before. The caller has established that the refund or the dispute
// ended the window, and refreshes the Pro cache after the commit when days were added.
// paidEndTime is the period's paid end for a row from before paid_end_time; the row gets
// it, so that a later refund finds the days. 0 while the period runs, when its window
// wasn't cut before the paid end, or for a network that was removed.
//
// A period that runs, or waits, is given back this way too when the customer bought the
// store's plan again since its window ended: the server cancels a card plan whose payment
// went back (controller/stripe_refund_cancel.go). A window beside the new plan's would
// lose the days that both pay for.
func GiveBackEndedStorePeriodInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	paidEndTime time.Time,
	now time.Time,
) (added time.Duration) {
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		// the network was removed
		return 0
	}
	rows := readProRenewalRowsInTx(tx, ctx, networkId, time.Time{})
	var period *proRenewalRow
	for _, row := range rows {
		if row.market == market && row.transactionId == transactionId && row.paidFor() && (period == nil || period.endTime.Before(row.endTime)) {
			period = &row
		}
	}
	if period == nil {
		return 0
	}
	if period.paidEndTime != nil {
		paidEndTime = *period.paidEndTime
	}
	backTime := now
	if storePlanBoughtAgain(rows, period, paidEndTime) {
		backTime = server.MaxTime(now, paidEndTime)
	}
	shut := newStoreShut(period.startTime, paidEndTime, period.endTime, backTime)
	if shut == nil || backTime.Before(paidEndTime) {
		return 0
	}
	setProPaymentReturnedInTx(tx, ctx, networkId, market, transactionId, false)
	setStorePeriodPaidEndInTx(tx, ctx, networkId, market, transactionId, period.startTime, paidEndTime)
	added = giveBackStorePeriodInTx(tx, ctx, networkId, market, period.startTime, paidEndTime, shut, 0, now)
	settleTeamProDaysInTx(tx, ctx, networkId, now)
	return
}

// Whether another payment to the period's store, for a plan bought after the period's
// window ended, pays for days before the period's paid end.
func storePlanBoughtAgain(rows []proRenewalRow, period *proRenewalRow, paidEndTime time.Time) bool {
	return slices.ContainsFunc(rows, func(row proRenewalRow) bool {
		_, paid := row.paidEnd()
		return paid &&
			row.paidFor() &&
			row.market == period.market &&
			row.transactionId != period.transactionId &&
			!row.startTime.Before(period.endTime) &&
			row.startTime.Before(paidEndTime)
	})
}

// setStorePeriodPaidEndInTx gives a period from before paid_end_time its paid end: the
// days given back for it are found by it (storePeriodsInTx, storePeriodStands).
func setStorePeriodPaidEndInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string, startTime time.Time, paidEndTime time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE subscription_renewal
			SET paid_end_time = $6
			WHERE
				network_id = $1 AND
				subscription_type = $2 AND
				market = $3 AND
				transaction_id = $4 AND
				start_time = $5 AND
				paid_end_time IS NULL
		`,
		networkId,
		SubscriptionTypeSupporter,
		market,
		transactionId,
		startTime,
		paidEndTime.UTC(),
	))
}

// settleRestoredStorePeriodInTx puts right what stands beside a period whose window came
// back at now, after a refund or a dispute had cut it at cutTime. The make-goods that
// slid up to the cut go behind the window again, whole
// (restackMakeGoodsAfterRestoreInTx). The time the period was shut is given back, less
// what such a make-good covered of it, which comes back with the make-good; and so is
// the period's overlap, which went with the payment.
func settleRestoredStorePeriodInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	startTime time.Time,
	paidEndTime time.Time,
	cutTime time.Time,
	now time.Time,
) {
	shut := newStoreShut(startTime, paidEndTime, cutTime, now)
	returned := time.Duration(0)
	if shut != nil {
		coveredTo := shut.startTime
		for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, cutTime) {
			if row.market != SubscriptionMarketManual || row.startTime.Before(cutTime) {
				continue
			}
			makeGoodEndTime := row.endTime
			if paidEndTime, paid := row.paidEnd(); paid {
				makeGoodEndTime = paidEndTime
			}
			from := server.MaxTime(coveredTo, row.startTime)
			to := server.MinTime(makeGoodEndTime, shut.endTime)
			if from.Before(to) {
				returned += to.Sub(from)
				coveredTo = to
			}
		}
	}
	setProPaymentReturnedInTx(tx, ctx, networkId, market, transactionId, false)
	restackMakeGoodsAfterRestoreInTx(tx, ctx, networkId, cutTime)
	if shut == nil {
		GiveBackStoreOverlapAgainInTx(tx, ctx, networkId, market, transactionId, now)
	} else {
		setStorePeriodPaidEndInTx(tx, ctx, networkId, market, transactionId, startTime, paidEndTime)
		giveBackStorePeriodInTx(tx, ctx, networkId, market, startTime, paidEndTime, shut, returned, now)
		settleTeamProDaysInTx(tx, ctx, networkId, now)
	}
}

// The time a period was shut whose window ended at cutTime and whose money came back
// at backTime; nil for less than storeOverlapMin.
func newStoreShut(startTime time.Time, paidEndTime time.Time, cutTime time.Time, backTime time.Time) *storeShut {
	shut := &storeShut{
		startTime: server.MaxTime(startTime, cutTime),
		endTime:   server.MinTime(paidEndTime, backTime),
	}
	if shut.endTime.Sub(shut.startTime) < storeOverlapMin {
		return nil
	}
	return shut
}

// A period a store transaction paid for.
type storePeriod struct {
	networkId   server.Id
	market      SubscriptionMarket
	startTime   time.Time
	paidEndTime time.Time
	// where the days still paid for end, once its payment went back or a part of it
	paidTo time.Time
}

// The periods the transaction paid for, on every network that has one.
func storePeriodsInTx(tx server.PgTx, ctx context.Context, market SubscriptionMarket, transactionId string) (periods []storePeriod) {
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id, start_time, paid_end_time
			FROM subscription_renewal
			WHERE
				subscription_type = $1 AND
				market = $2 AND
				transaction_id = $3 AND
				paid_end_time IS NOT NULL
			ORDER BY start_time, paid_end_time
		`,
		SubscriptionTypeSupporter,
		market,
		transactionId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			period := storePeriod{market: market}
			server.Raise(result.Scan(&period.networkId, &period.startTime, &period.paidEndTime))
			periods = append(periods, period)
		}
	})
	return
}
