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

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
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
	rows := readProRenewalRowsInTx(tx, ctx, networkId, now)
	isStacked := func(row proRenewalRow) bool {
		return row.market == SubscriptionMarketManual &&
			now.Before(row.startTime) &&
			!row.startTime.Before(stackedAfter) &&
			row.startTime.Before(row.endTime)
	}
	// the paid windows that may cover the gap: every open row but the stacked
	// make-goods, which join as each takes its place
	coverRows := []proRenewalRow{}
	stackedRows := []proRenewalRow{}
	for _, row := range rows {
		if isStacked(row) {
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

	for _, makeGood := range stackedRows {
		// the end of the cover before it, never before now
		coverEndTime := now
		for _, cover := range coverRows {
			if !cover.startTime.Before(makeGood.startTime) {
				continue
			}
			if paidEndTime, paid := cover.paidEnd(); paid && coverEndTime.Before(paidEndTime) {
				coverEndTime = paidEndTime
			}
		}
		if !coverEndTime.Before(makeGood.startTime) {
			// no gap before it
			coverRows = append(coverRows, makeGood)
			continue
		}

		delta := makeGood.startTime.Sub(coverEndTime)
		slidRow := makeGood
		slidRow.startTime = coverEndTime
		slidRow.endTime = makeGood.endTime.Add(-delta)
		if makeGood.paidEndTime != nil {
			paidEndTime := makeGood.paidEndTime.Add(-delta)
			slidRow.paidEndTime = &paidEndTime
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
