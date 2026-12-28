package model

// Make-good years slide up to close the gap an early end leaves before them
// (owner, 2026-12-10: "Slide it to start now").
//
// bringyourctl upgrade-plan grants a make-good: a manual supporter renewal with
// no revenue, stacked to start at the network's paid Pro end, so it adds to
// what the network paid for. When a refund, dispute or revocation then ends
// that paid window early (endReconciledEntitlementInTx, the end every store's
// refund and revocation path takes), the make-good still began at the old paid
// end, and the network was out of Pro from the end until then.
//
// A make-good is stacked after an ended window when it is a manual supporter
// renewal on the same network that starts after now, at or after the window's
// original paid end (the earliest paid end of the rows the end cut, as they
// read before it: proRenewalRow.paidEnd), and the end leaves a gap before it:
// no other open paid window of the network runs to its start. It slides only
// to close that gap: to the latest paid end of the network's other open paid
// windows that start before it, and never before now, so it never overlaps
// another paid window. It keeps its length, its paid end and its grace, each
// the same distance from its start. A network's make-goods slide in start
// order, each after the ones before it, so a chain of them closes up. A paid
// window is a renewal row that pays for a period (proRenewalRow.paidEnd): a
// billing hold pays for none and covers nothing here.
//
// A stacked make-good has no balance of its own. Its Pro is its cycles' grants
// (pro_grant_cycle_model.go), each granted once its cycle is due, so one that
// has not started has none to move. The end has ended the cut window's running
// cycle with it, so the chain's head is the end, and a make-good slid to start
// at the end starts the chain's next cycle: it is granted in the same
// transaction (grantProCycleInTx), as upgrade-plan grants the cycle of a window
// that starts at once. A make-good that slides to start later gets its cycles
// as the chain reaches it.
//
// The slide is in the end's transaction, so the end and the slide commit
// together; the end's callers refresh the Pro cache of each network it ended.
//
// Every end that cuts a paid window short slides: the shared end core, the end
// of a refunded or lost-dispute gift year (endGiftRenewalsInTx), and the hourly
// re-base that moves queued gift years up after their cover ended early
// (RebaseQueuedGiftYears), which leaves a gap before a make-good stacked after
// them.
//
// A restore slides the other way, undoing the slide: the network gets the paid
// time back and the whole make-good after it, never the two over each other,
// and each month's grant once (paid means delivered, owner 2026-12-08). A
// won Stripe dispute (RestoreDisputedStripeEntitlementInTx), an App Store
// refund reversal (RestoreRefundedAppleEntitlementInTx) and a gift year put
// back (applyGiftYearRestoreInTx) give back a window an end cut at cutTime, and
// a make-good the end slid up now overlaps it. restackMakeGoodsAfterRestoreInTx
// moves each make-good that starts at or after the cut, and that the paid
// cover now overlaps, back after that cover, in start order, back to back,
// each keeping its length, paid end and grace. And the restore leaves the cycle
// grant of the cut window ended when a later cycle started since (the
// make-good's first, granted when it slid): the chain moved on, and that grant
// covers the month, so a second would grant it twice.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The earliest original paid end of the open supporter rows an end of the
// scope (endReconciledEntitlementInTx's) will cut, per network, read before the
// end changes them; only for networks that hold a make-good stacked after now,
// which the slide reads again after the end. The end's scope predicates, so
// the rows are the end's.
func makeGoodStackedAfterInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId *server.Id,
	market SubscriptionMarket,
	transactionIds []string,
	purchaseToken string,
	now time.Time,
) map[server.Id]time.Time {
	stackedAfter := map[server.Id]time.Time{}
	type cutRow struct {
		networkId   server.Id
		startTime   time.Time
		endTime     time.Time
		paidEndTime *time.Time
		market      SubscriptionMarket
	}
	cutRows := []*cutRow{}
	result, err := tx.Query(
		ctx,
		`
		SELECT
			renewal.network_id,
			renewal.start_time,
			renewal.end_time,
			renewal.paid_end_time,
			COALESCE(renewal.market, '')
		FROM subscription_renewal AS renewal
		WHERE renewal.subscription_type = $1
		  AND renewal.market = $2
		  AND renewal.end_time > $3
		  AND ($4::uuid IS NULL OR renewal.network_id = $4)
		  AND ($5::varchar[] IS NULL OR renewal.transaction_id = ANY($5))
		  AND ($6::varchar = '' OR renewal.purchase_token = $6)
		  AND EXISTS (
			SELECT 1 FROM subscription_renewal AS stacked
			WHERE stacked.network_id = renewal.network_id
			  AND stacked.subscription_type = $1
			  AND stacked.market = $7
			  AND $3 < stacked.start_time
			  AND stacked.start_time < stacked.end_time
		  )
		`,
		SubscriptionTypeSupporter,
		market,
		now,
		networkId,
		transactionIds,
		purchaseToken,
		SubscriptionMarketManual,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			cut := &cutRow{}
			server.Raise(result.Scan(
				&cut.networkId,
				&cut.startTime,
				&cut.endTime,
				&cut.paidEndTime,
				&cut.market,
			))
			cutRows = append(cutRows, cut)
		}
	})
	for _, cut := range cutRows {
		// the end of the period the row paid for, as it reads before the end:
		// its paid end, or for a row without one (written before
		// paid_end_time, or a hold) its end less its market's grace
		paidEndTime := cut.endTime.Add(-legacyRenewalGrace(cut.market, cut.startTime, cut.endTime))
		if cut.paidEndTime != nil {
			paidEndTime = server.MinTime(*cut.paidEndTime, cut.endTime)
		}
		if current, ok := stackedAfter[cut.networkId]; !ok || paidEndTime.Before(current) {
			stackedAfter[cut.networkId] = paidEndTime
		}
	}
	return stackedAfter
}

// The make-goods stacked after stackedAfter, oldest first, and the paid windows that
// may cover the gap before them: every other row. A make-good joins those as it takes
// its place.
func stackedMakeGoods(rows []proRenewalRow, stackedAfter time.Time, now time.Time) (stackedRows []proRenewalRow, coverRows []proRenewalRow) {
	for _, row := range rows {
		if row.market == SubscriptionMarketManual &&
			now.Before(row.startTime) &&
			!row.startTime.Before(stackedAfter) &&
			row.startTime.Before(row.endTime) {
			stackedRows = append(stackedRows, row)
		} else {
			coverRows = append(coverRows, row)
		}
	}
	slices.SortStableFunc(stackedRows, func(a proRenewalRow, b proRenewalRow) int {
		if c := a.startTime.Compare(b.startTime); c != 0 {
			return c
		}
		return a.endTime.Compare(b.endTime)
	})
	return
}

// The make-good with its start where the cover before it ends, never before now, and
// whether that is earlier than its place.
func slidMakeGood(makeGood proRenewalRow, coverRows []proRenewalRow, now time.Time) (slidRow proRenewalRow, slides bool) {
	coverEndTime := now
	for _, cover := range coverRows {
		if !cover.startTime.Before(makeGood.startTime) {
			continue
		}
		if paidEndTime, paid := cover.paidEnd(); paid && coverEndTime.Before(paidEndTime) {
			coverEndTime = paidEndTime
		}
	}
	slidRow = makeGood
	if !coverEndTime.Before(makeGood.startTime) {
		return slidRow, false
	}
	delta := makeGood.startTime.Sub(coverEndTime)
	slidRow.startTime = coverEndTime
	slidRow.endTime = makeGood.endTime.Add(-delta)
	if makeGood.paidEndTime != nil {
		paidEndTime := makeGood.paidEndTime.Add(-delta)
		slidRow.paidEndTime = &paidEndTime
	}
	return slidRow, true
}

// Slides the network's make-goods stacked after stackedAfter up to close the
// gap the end left before them (the file header), in the end's transaction,
// after the end. Returns how many slid; a make-good another writer changed
// since the read, or whose slid window another row already holds, keeps its
// place.
func slideStackedMakeGoodsInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	stackedAfter time.Time,
	now time.Time,
) (slid int) {
	stackedRows, coverRows := stackedMakeGoods(readProRenewalRowsInTx(tx, ctx, networkId, now), stackedAfter, now)
	if len(stackedRows) == 0 {
		return
	}
	// nor does one slide under a Team, which would use its days up (team_pro_days_model.go)
	coverRows = append(coverRows, teamProCoverRowsInTx(tx, ctx, networkId)...)
	for _, makeGood := range stackedRows {
		slidRow, slides := slidMakeGood(makeGood, coverRows, now)
		if !slides {
			// no gap before it
			coverRows = append(coverRows, makeGood)
			continue
		}
		// in start order, so a slid window is never another make-good's yet;
		// a row that already holds the slid window keeps this one in place
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE subscription_renewal AS renewal
			SET
				start_time = $6,
				end_time = $7,
				paid_end_time = $8
			WHERE renewal.network_id = $1
			  AND renewal.subscription_type = $2
			  AND renewal.market = $3
			  AND renewal.start_time = $4
			  AND renewal.end_time = $5
			  AND NOT EXISTS (
				SELECT 1 FROM subscription_renewal AS other
				WHERE other.network_id = $1
				  AND other.subscription_type = $2
				  AND other.market = $3
				  AND other.start_time = $6
				  AND other.end_time = $7
			  )
			`,
			networkId,
			SubscriptionTypeSupporter,
			SubscriptionMarketManual,
			makeGood.startTime,
			makeGood.endTime,
			slidRow.startTime,
			slidRow.endTime,
			slidRow.paidEndTime,
		))
		if tag.RowsAffected() != 1 {
			glog.Infof(
				"[sub]make-good of network %s from %s could not slide to %s; it keeps its place\n",
				networkId,
				makeGood.startTime.UTC().Format(time.RFC3339),
				slidRow.startTime.UTC().Format(time.RFC3339),
			)
			coverRows = append(coverRows, makeGood)
			continue
		}
		glog.Infof(
			"[sub]make-good of network %s slid from %s to %s (to %s with its grace), after an end at %s\n",
			networkId,
			makeGood.startTime.UTC().Format(time.RFC3339),
			slidRow.startTime.UTC().Format(time.RFC3339),
			slidRow.endTime.UTC().Format(time.RFC3339),
			now.UTC().Format(time.RFC3339),
		)
		slid += 1
		coverRows = append(coverRows, slidRow)
	}

	if 0 < slid {
		// the cycle a make-good slid to now starts: at another isolation the
		// sweep grants it within the hour
		grantProCycleInTx(tx, ctx, networkId, now)
	}
	return
}

// Slides the network's make-goods that a restored window now overlaps back
// after the paid cover they start inside (the file header), in the restore's
// transaction, after the restore. cutTime is when the end cut the window the
// restore gave back: a make-good the end slid up starts there or later, and
// one the network was granted while the window was cut starts later still. A
// make-good that starts before the cut was not stacked after the cut window,
// and keeps its place. Each make-good that starts inside the paid cover moves
// to the end of that cover: the latest paid end of the windows that start
// before it, extended by every window that starts before that end, and of the
// make-goods placed before it. It never moves earlier. Returns how many moved;
// a make-good another writer changed since the read, or whose moved window
// another row already holds, keeps its place.
//
// A make-good that moves keeps whatever cycle grant it was given when it slid
// up: the restore leaves the cut window's own grant ended then, and the chain
// continues from that grant's cycle on the restored window, so every month is
// granted once (RestoreDisputedStripeEntitlementInTx and the others).
func restackMakeGoodsAfterRestoreInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	cutTime time.Time,
) (moved int) {
	// the rows that end after the cut: every window that can cover a
	// make-good starting at or after it
	rows := readProRenewalRowsInTx(tx, ctx, networkId, cutTime)
	isMakeGood := func(row proRenewalRow) bool {
		return row.market == SubscriptionMarketManual &&
			!row.startTime.Before(cutTime) &&
			row.startTime.Before(row.endTime)
	}
	coverRows := []proRenewalRow{}
	makeGoods := []proRenewalRow{}
	for _, row := range rows {
		if isMakeGood(row) {
			makeGoods = append(makeGoods, row)
		} else {
			coverRows = append(coverRows, row)
		}
	}
	slices.SortStableFunc(makeGoods, func(a proRenewalRow, b proRenewalRow) int {
		if c := a.startTime.Compare(b.startTime); c != 0 {
			return c
		}
		return a.endTime.Compare(b.endTime)
	})

	placed := []proRenewalRow{}
	for _, makeGood := range makeGoods {
		// the end of the paid cover the make-good starts inside: the make-goods
		// placed before it, then the windows that start before the end found
		// so far and pay past it
		coverEndTime := makeGood.startTime
		for _, row := range placed {
			if paidEndTime, paid := row.paidEnd(); paid && coverEndTime.Before(paidEndTime) {
				coverEndTime = paidEndTime
			}
		}
		for extended := true; extended; {
			extended = false
			for _, cover := range coverRows {
				if !cover.startTime.Before(coverEndTime) {
					continue
				}
				if paidEndTime, paid := cover.paidEnd(); paid && coverEndTime.Before(paidEndTime) {
					coverEndTime = paidEndTime
					extended = true
				}
			}
		}
		if !makeGood.startTime.Before(coverEndTime) {
			// nothing overlaps it
			placed = append(placed, makeGood)
			continue
		}

		delta := coverEndTime.Sub(makeGood.startTime)
		movedRow := makeGood
		movedRow.startTime = coverEndTime
		movedRow.endTime = makeGood.endTime.Add(delta)
		if makeGood.paidEndTime != nil {
			paidEndTime := makeGood.paidEndTime.Add(delta)
			movedRow.paidEndTime = &paidEndTime
		}
		// in start order, back to back, so a moved window is never another
		// make-good's yet; a row that already holds it keeps this one in place
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE subscription_renewal AS renewal
			SET
				start_time = $6,
				end_time = $7,
				paid_end_time = $8
			WHERE renewal.network_id = $1
			  AND renewal.subscription_type = $2
			  AND renewal.market = $3
			  AND renewal.start_time = $4
			  AND renewal.end_time = $5
			  AND NOT EXISTS (
				SELECT 1 FROM subscription_renewal AS other
				WHERE other.network_id = $1
				  AND other.subscription_type = $2
				  AND other.market = $3
				  AND other.start_time = $6
				  AND other.end_time = $7
			  )
			`,
			networkId,
			SubscriptionTypeSupporter,
			SubscriptionMarketManual,
			makeGood.startTime,
			makeGood.endTime,
			movedRow.startTime,
			movedRow.endTime,
			movedRow.paidEndTime,
		))
		if tag.RowsAffected() != 1 {
			glog.Infof(
				"[sub]make-good of network %s from %s could not move back to %s after a restore; it keeps its place\n",
				networkId,
				makeGood.startTime.UTC().Format(time.RFC3339),
				movedRow.startTime.UTC().Format(time.RFC3339),
			)
			placed = append(placed, makeGood)
			continue
		}
		glog.Infof(
			"[sub]make-good of network %s moved back from %s to %s (to %s with its grace), after a restore of a window cut at %s\n",
			networkId,
			makeGood.startTime.UTC().Format(time.RFC3339),
			movedRow.startTime.UTC().Format(time.RFC3339),
			movedRow.endTime.UTC().Format(time.RFC3339),
			cutTime.UTC().Format(time.RFC3339),
		)
		moved += 1
		placed = append(placed, movedRow)
	}
	return
}

// The query clause, on a pro_grant_cycle row aliased cycle, that leaves the
// cycle grant of a window cut at the cycle's ended_time ended when a later
// cycle started since: the chain moved on (another subscription's cycle, or a
// make-good slid up to the cut, whose first cycle was granted then), and that
// grant covers the month, so restoring this one would grant it twice. The App
// Store refund reversal had it first (RestoreRefundedAppleEntitlementInTx).
const proCycleNotMovedOnSql = `
	NOT EXISTS (
		SELECT 1 FROM pro_grant_cycle AS later
		WHERE later.network_id = cycle.network_id
		  AND later.cycle_start_time > cycle.cycle_start_time
		  AND later.cycle_start_time >= cycle.ended_time
	)`
