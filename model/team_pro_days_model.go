package model

// The Pro days that run out under a Team come after it (owner decision 1635; DESIGN.md 20.9).
//
// A Team month bought by x402 starts at its payment, beside whatever Pro the network has paid for:
// a gift year, a month by x402, a term paid with a coin, a store's plan that goes on renewing. Those
// days would pass unused, since the Team includes Pro. A Team sold by card or by a store has the same
// beside what the Team is not credited for in money (team_pro_credit_model.go). So the Pro days that a
// Team's period covers are added, once, after everything the network has paid for and after the Team's
// end.
//
// The days are a make-good (payment_make_good_slide_model.go): a manual supporter renewal with no
// revenue. How many there are is counted from the renewals each time one of them changes
// (settleTeamProDaysInTx), and once an hour:
//
//	owed       the paid Pro days inside the Team's periods, each once
//	delivered  the days added that neither a Team nor another payment covers
//
// So a further Team month over days that were added puts them after that month as well, a refund of
// another payment takes none of them, and the refund of the Pro payment takes those that it gave: they
// are no longer owed. A Team period that is refunded covers nothing after its end.
//
// A Pro payment counts for nothing once it went back whole, also when its period was over by then
// (setProPaymentReturnedInTx). A period that ended early for another reason counts to its end, and a
// plan that the Team replaced counts to there: Stripe's proration, or the store's, gave back the rest.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

const (
	// Audited for a network with a Team: a Pro payment went back whole, and it came back. The evidence is
	// the payment's transaction id, or Play's purchase token.
	PaymentReconcileActionProPaymentReturned = "pro_payment_returned"
	PaymentReconcileActionProPaymentRepaid   = "pro_payment_repaid"
)

const teamProDaysSource = "team"

// Fewer are the time between a Team's start and the credit of the Pro it replaces.
const teamProDaysMin = time.Hour

func isTeamProDays(transactionId string) bool {
	return strings.HasPrefix(transactionId, makeGoodTransactionPrefix+teamProDaysSource+":")
}

// ----- spans -----

type proSpan struct {
	startTime time.Time
	endTime   time.Time
}

// In order, each moment once.
func mergeProSpans(spans ...proSpan) (merged []proSpan) {
	spans = slices.Clone(spans)
	slices.SortFunc(spans, func(a proSpan, b proSpan) int {
		return a.startTime.Compare(b.startTime)
	})
	for _, span := range spans {
		if !span.startTime.Before(span.endTime) {
			continue
		}
		if last := len(merged) - 1; 0 <= last && !merged[last].endTime.Before(span.startTime) {
			merged[last].endTime = server.MaxTime(merged[last].endTime, span.endTime)
		} else {
			merged = append(merged, span)
		}
	}
	return
}

// What merged leaves of the span, in order.
func (self proSpan) without(merged []proSpan) (left []proSpan) {
	startTime := self.startTime
	for _, span := range merged {
		if !startTime.Before(span.endTime) {
			continue
		}
		if !span.startTime.Before(self.endTime) {
			break
		}
		if startTime.Before(span.startTime) {
			left = append(left, proSpan{startTime: startTime, endTime: span.startTime})
		}
		startTime = span.endTime
	}
	if startTime.Before(self.endTime) {
		left = append(left, proSpan{startTime: startTime, endTime: self.endTime})
	}
	return
}

func proSpansLength(spans []proSpan) (length time.Duration) {
	for _, span := range spans {
		length += span.endTime.Sub(span.startTime)
	}
	return
}

// ----- the Team's periods -----

type teamProPeriod struct {
	proSpan
	market SubscriptionMarket
}

// Whether the network ever was a paid Team, which most aren't.
func hasTeamProPeriodInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (has bool) {
	if !server.SidecarMg6Linked() {
		return false
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2
			)
		`,
		networkId,
		SubscriptionTypeTeam,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&has))
		}
	})
	return
}

// Every period the network's Team was paid for, oldest first, without its grace and only as far as it
// ran. A card period's refund cuts its row. A store's leaves it: it ends the seats, or stands on file
// where the subscription's seats are of a later period.
func teamProPeriodsInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (periods []teamProPeriod) {
	result, err := tx.Query(
		ctx,
		`
			SELECT
				COALESCE(renewal.market, ''),
				renewal.start_time,
				LEAST(
					renewal.end_time,
					renewal.paid_end_time,
					seat.end_time,
					CASE WHEN seat.network_id IS NULL AND renewal.market IN ($3, $4) THEN (
						SELECT MIN(event.event_time)
						FROM payment_reconciliation_event event
						WHERE
							event.store = renewal.market AND
							event.evidence = renewal.transaction_id AND
							`+refundStandsSql+`
					) END
				) AS paid_to_time
			FROM subscription_renewal renewal
			LEFT JOIN team_seat seat ON
				seat.network_id = renewal.network_id AND
				seat.market = renewal.market AND
				seat.period_start_time = renewal.start_time AND
				seat.market IN ($3, $4)
			WHERE
				renewal.network_id = $1 AND
				renewal.subscription_type = $2
			ORDER BY renewal.start_time, renewal.end_time
		`,
		networkId,
		SubscriptionTypeTeam,
		SubscriptionMarketApple,
		SubscriptionMarketGoogle,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			period := teamProPeriod{}
			server.Raise(result.Scan(&period.market, &period.startTime, &period.endTime))
			if period.startTime.Before(period.endTime) {
				periods = append(periods, period)
			}
		}
	})
	return
}

func teamProSpans(periods []teamProPeriod) []proSpan {
	spans := []proSpan{}
	for _, period := range periods {
		spans = append(spans, period.proSpan)
	}
	return mergeProSpans(spans...)
}

// The Team's periods as windows that make-goods stay behind.
func teamProCoverRowsInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (coverRows []proRenewalRow) {
	if !hasTeamProPeriodInTx(tx, ctx, networkId) {
		return
	}
	for _, span := range teamProSpans(teamProPeriodsInTx(tx, ctx, networkId)) {
		coverRows = append(coverRows, proRenewalRow{
			startTime:   span.startTime,
			endTime:     span.endTime,
			paidEndTime: &span.endTime,
		})
	}
	return
}

// ----- the Pro payments that stand -----

// Notes that the whole Pro payment went back, or came back again, for a network with a Team: its period
// can be over, and then no end cuts it. changed is false where that is on file. The caller settles the
// days after it.
func setProPaymentReturnedInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, evidence string, returned bool) (changed bool) {
	if evidence == "" || !hasTeamProPeriodInTx(tx, ctx, networkId) {
		return false
	}
	record := proPaymentRecord{market: market, evidence: evidence}
	records, _ := proPaymentRecordsInTx(tx, ctx, []SubscriptionMarket{market}, []string{evidence})
	if records[record] == returned {
		return false
	}
	action := PaymentReconcileActionProPaymentReturned
	if !returned {
		action = PaymentReconcileActionProPaymentRepaid
	}
	server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, &PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     market,
		NetworkId: &networkId,
		Action:    action,
		Evidence:  evidence,
	}))
	return true
}

// RepayProPaymentInTx notes that a Pro payment which had gone back whole is ours again, whatever became
// of its window, and settles the days after a Team. repaid is false where nothing had noted it gone; else
// the caller refreshes the Pro cache after the commit.
func RepayProPaymentInTx(tx server.PgTx, ctx context.Context, networkId server.Id, market SubscriptionMarket, evidence string, now time.Time) (repaid bool) {
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		// the network was removed
		return false
	}
	if repaid = setProPaymentReturnedInTx(tx, ctx, networkId, market, evidence, false); repaid {
		settleTeamProDaysInTx(tx, ctx, networkId, now)
	}
	return
}

// A payment as its events name it.
type proPaymentRecord struct {
	market   SubscriptionMarket
	evidence string
}

// Of the payments, those that went back whole, and when a Team was credited for the rest of one.
func proPaymentRecordsInTx(tx server.PgTx, ctx context.Context, markets []SubscriptionMarket, evidence []string) (returned map[proPaymentRecord]bool, creditedTimes map[proPaymentRecord]time.Time) {
	returned = map[proPaymentRecord]bool{}
	creditedTimes = map[proPaymentRecord]time.Time{}
	if len(evidence) == 0 {
		return
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT store, action, evidence, COALESCE(details, '')
			FROM payment_reconciliation_event
			WHERE
				store = ANY($1::varchar[]) AND
				action = ANY($2::varchar[]) AND
				evidence = ANY($3::varchar[]) AND
				NOT dry_run
			ORDER BY event_time
		`,
		markets,
		[]string{
			PaymentReconcileActionProPaymentReturned,
			PaymentReconcileActionProPaymentRepaid,
			// a coin's and gamma's
			PaymentReconcileActionRefundedRenewal,
			PaymentReconcileActionTeamProCredited,
		},
		evidence,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var record proPaymentRecord
			var action, details string
			server.Raise(result.Scan(&record.market, &action, &record.evidence, &details))
			if action != PaymentReconcileActionTeamProCredited {
				returned[record] = action != PaymentReconcileActionProPaymentRepaid
				continue
			}
			var credit struct {
				CreditedTime *time.Time `json:"credited_time"`
			}
			if json.Unmarshal([]byte(details), &credit) == nil && credit.CreditedTime != nil {
				creditedTimes[record] = credit.CreditedTime.UTC()
			}
		}
	})
	return
}

// The rows as far as their payments stand beside the Team's periods.
func standingProRowsInTx(tx server.PgTx, ctx context.Context, rows []proRenewalRow, periods []teamProPeriod) (standingRows []proRenewalRow) {
	recordOf := func(row proRenewalRow) proPaymentRecord {
		if row.market == SubscriptionMarketGoogle && row.purchaseToken != "" {
			return proPaymentRecord{market: row.market, evidence: row.purchaseToken}
		}
		return proPaymentRecord{market: row.market, evidence: row.transactionId}
	}
	// the time that the row's period was without its window, a refund or a dispute that was taken back
	shutOf := func(row proRenewalRow) *storeShut {
		if row.paidEndTime == nil {
			return nil
		}
		for _, given := range rows {
			market, startTime, paidEndTime, ok := parseStoreOverlapTransactionId(given.transactionId)
			if ok && market == row.market && startTime.Unix() == row.startTime.Unix() && paidEndTime.Unix() == row.paidEndTime.Unix() {
				if shut := storeOverlapTransactionShut(given.transactionId); shut != nil {
					return shut
				}
			}
		}
		return nil
	}
	markets := []SubscriptionMarket{}
	evidence := []string{}
	for _, row := range rows {
		if record := recordOf(row); record.evidence != "" {
			markets = append(markets, record.market)
			evidence = append(evidence, record.evidence)
		}
	}
	slices.Sort(markets)
	slices.Sort(evidence)
	returned, creditedTimes := proPaymentRecordsInTx(tx, ctx, slices.Compact(markets), slices.Compact(evidence))
	for _, row := range rows {
		record := recordOf(row)
		cut := row.paidEndTime != nil && row.endTime.Before(*row.paidEndTime)
		switch row.market {
		case SubscriptionMarketGift:
			// only the end of a payment that went back cuts a gift year
			if cut {
				continue
			}
		case SubscriptionMarketGoogle:
			// the token names every period of the purchase, and the refund is of the one that it cut
			if cut && returned[record] {
				continue
			}
		default:
			if returned[record] {
				continue
			}
		}
		if creditedTime, credited := creditedTimes[record]; credited {
			row = row.paidUntil(creditedTime)
		}
		if row.market == SubscriptionMarketApple || row.market == SubscriptionMarketGoogle {
			for _, period := range periods {
				if period.market == row.market && !period.startTime.Before(row.startTime) {
					// the store sold the Team in the plan's place
					row = row.paidUntil(period.startTime)
				}
			}
		}
		row = row.paidWhole()
		if shut := shutOf(row); shut != nil {
			// that time is given back already (giveBackStorePeriodInTx)
			rest := row
			rest.startTime = server.MaxTime(row.startTime, shut.endTime)
			standingRows = append(standingRows, rest)
			row = row.paidUntil(shut.startTime)
		}
		standingRows = append(standingRows, row)
	}
	return
}

// The row with nothing paid for after endTime.
func (self proRenewalRow) paidUntil(endTime time.Time) proRenewalRow {
	if paidEndTime, paid := self.paidEnd(); !paid || !endTime.Before(paidEndTime) {
		return self
	}
	if self.paidEndTime == nil {
		self.paidEndTime = &endTime
	}
	self.endTime = endTime
	return self
}

// The row of a Google Play period that was charged for and ended early, so that it doesn't read as a
// trial for its length (proRenewalRow.paidFor).
func (self proRenewalRow) paidWhole() proRenewalRow {
	if self.market != SubscriptionMarketGoogle || self.paidEndTime == nil || !self.endTime.Before(*self.paidEndTime) {
		return self
	}
	whole := self
	whole.endTime = *self.paidEndTime
	if whole.paidFor() {
		self.netRevenue = 0
		self.transactionId = playPaidRestTransactionId
	}
	return self
}

// AddTeamProSubscriptionCreditInConn notes that Stripe takes back at now what is left of the network's
// card Pro and credits a Team for it: the rest of its period, whose window stays, is paid back in money.
// Once a period. Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func AddTeamProSubscriptionCreditInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, now time.Time) (returnErr error) {
	now = now.UTC()
	if r := server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
				// the network was removed
				return
			}
			var last *proRenewalRow
			for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
				if row.market == SubscriptionMarketStripe && row.transactionId != "" && (last == nil || last.endTime.Before(row.endTime)) {
					last = &row
				}
			}
			if last == nil {
				return
			}
			AddPaymentReconciliationEventOnceInTx(tx, ctx, &PaymentReconciliationEvent{
				RunId:     server.NewId(),
				Store:     SubscriptionMarketStripe,
				NetworkId: &networkId,
				Action:    PaymentReconcileActionTeamProCredited,
				Evidence:  last.transactionId,
				Details:   map[string]any{"credited_time": now},
			})
			settleTeamProDaysInTx(tx, ctx, networkId, now)
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return errors.New("the credit of the Pro a team took over was not written")
	}
	return nil
}

// ----- the days -----

// settleTeamProDaysInTx adds the Pro days that a Team's periods used up and that are not added yet, and
// takes back what is no longer owed of those that didn't run yet. Every writer of a Pro or a Team
// renewal calls it after its change, in its ReadCommitted transaction; it changes nothing the second
// time. ended is whether days that ran ended now, and the caller refreshes the Pro cache after the
// commit then.
func settleTeamProDaysInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) (ended bool) {
	if !server.SidecarMg6Linked() || !isReadCommittedInTx(tx, ctx) || !hasTeamProPeriodInTx(tx, ctx, networkId) {
		return false
	}
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		// the network was removed
		return false
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	periods := teamProPeriodsInTx(tx, ctx, networkId)
	addedRows := []proRenewalRow{}
	otherRows := []proRenewalRow{}
	for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, time.Time{}) {
		if isTeamProDays(row.transactionId) {
			addedRows = append(addedRows, row)
		} else {
			otherRows = append(otherRows, row)
		}
	}
	teamSpans := teamProSpans(periods)
	paidSpans := mergeProSpans(paidProWindows(standingProRowsInTx(tx, ctx, otherRows, periods), nil)...)
	owed := time.Duration(0)
	for _, span := range paidSpans {
		owed += span.endTime.Sub(span.startTime) - proSpansLength(span.without(teamSpans))
	}

	var changedFrom *time.Time
	change := func(startTime time.Time) {
		if changedFrom == nil || startTime.Before(*changedFrom) {
			changedFrom = &startTime
		}
	}
	coveredSpans := mergeProSpans(append(slices.Clone(teamSpans), paidSpans...)...)
	delivered := time.Duration(0)
	keptRows := []proRenewalRow{}
	keptSpans := [][]proSpan{}
	for _, row := range addedRows {
		spans := proSpan{startTime: row.startTime, endTime: row.endTime}.without(coveredSpans)
		if now.Before(row.startTime) {
			change(row.startTime)
			if len(spans) == 0 {
				// all of it is covered by what came since: it goes after that
				removeTeamProDaysInTx(tx, ctx, networkId, row)
				continue
			}
		}
		delivered += proSpansLength(spans)
		coveredSpans = mergeProSpans(append(coveredSpans, spans...)...)
		keptRows = append(keptRows, row)
		keptSpans = append(keptSpans, spans)
	}

	if teamProDaysMin <= owed-delivered {
		startTime := paidProCoverEnd(append(slices.Clone(otherRows), keptRows...), nil, now)
		startTime = server.MaxTime(startTime, teamSpans[len(teamSpans)-1].endTime)
		endTime := startTime.Add(owed - delivered)
		server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            endTime,
			SubscriptionMarket: SubscriptionMarketManual,
			TransactionId:      MakeGoodTransactionId(teamProDaysSource, server.NewId()),
			PaidEndTime:        &endTime,
		}))
		if !now.Before(startTime) {
			grantProCycleInTx(tx, ctx, networkId, now)
		}
		glog.Infof("[sub]network %s: %s of Pro that a team's period covered are added from %s\n", networkId, owed-delivered, startTime.UTC().Format(time.RFC3339))
	}

	endedTransactionId := ""
	if excess := delivered - owed; teamProDaysMin <= excess {
		glog.Infof("[sub]network %s: %s of the Pro days added after a team are no longer paid for\n", networkId, excess)
		for i := len(keptRows) - 1; 0 <= i && 0 < excess; i -= 1 {
			row := keptRows[i]
			endTime := row.endTime
			left := proSpansLength(keptSpans[i])
			for j := len(keptSpans[i]) - 1; 0 <= j && 0 < excess; j -= 1 {
				span := keptSpans[i][j]
				taken := min(excess, span.endTime.Sub(server.MaxTime(span.startTime, now)))
				if taken <= 0 {
					break
				}
				endTime = span.endTime.Add(-taken)
				excess -= taken
				left -= taken
			}
			switch {
			case endTime.Equal(row.endTime):
			case now.Before(row.startTime) && left <= 0:
				removeTeamProDaysInTx(tx, ctx, networkId, row)
				change(row.startTime)
			case !now.Before(endTime):
				// they run: their cycle's data ends with them
				endedTransactionId = row.transactionId
				change(now)
			default:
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
				change(row.startTime)
			}
		}
	}
	if endedTransactionId != "" {
		ended = 0 < len(endReconciledEntitlementInTx(tx, ctx, &networkId, SubscriptionMarketManual, []string{endedTransactionId}, "", now))
	}
	if changedFrom != nil {
		// a period that was cut left a gap before the days that wait
		slideStackedMakeGoodsInTx(tx, ctx, networkId, *changedFrom, now)
	}
	return
}

func removeTeamProDaysInTx(tx server.PgTx, ctx context.Context, networkId server.Id, row proRenewalRow) {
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
}

// How long after a Team period's end the hourly run still settles it.
const settleTeamProDaysHistory = 7 * 24 * time.Hour

// settleTeamProDays is the hourly run over the networks with Pro beside a Team: for a change that no
// writer settled, such as two payments credited at once.
func settleTeamProDays(ctx context.Context, now time.Time) {
	if !server.SidecarMg6Linked() {
		return
	}
	networkIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		networkIds = []server.Id{}
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT team.network_id
				FROM subscription_renewal team
				INNER JOIN subscription_renewal pro ON
					pro.network_id = team.network_id AND
					pro.subscription_type = $2 AND
					team.start_time < pro.end_time AND
					pro.start_time < team.end_time
				WHERE
					team.subscription_type = $1 AND
					$3 < team.end_time
			`,
			SubscriptionTypeTeam,
			SubscriptionTypeSupporter,
			now.Add(-settleTeamProDaysHistory),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	for _, networkId := range networkIds {
		ended := false
		server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				ended = settleTeamProDaysInTx(tx, ctx, networkId, now)
			}, server.TxReadCommitted, server.OptNoRetry())
		}, func(err error) {
			// the next run tries again
			glog.Errorf("[sub]could not settle the Pro days beside the team of network %s: %s\n", networkId, err)
		})
		if ended {
			UpdateProNetwork(ctx, networkId)
		}
	}
}
