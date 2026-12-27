package model

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// A Team's card payment that goes back whole, by a refund or a bank's chargeback, ends what it paid for
// at once, as the App Store's and Google Play's do (owner decision 1603; DESIGN.md 20.9):
//
//	the period     the first plan's or a renewal's: its seats, their data and the credit lines. Seats
//	               added inside the period by a payment of their own stay, as Stripe's further seats do
//	               beside a store's plan; with none, the plan's row ends
//	added seats    those seats and what they added to this month's data; the plan's row ends with its
//	               last seat
//
// Stripe goes on billing the seats it holds. refunded_seat_count keeps them apart, so a sync with Stripe
// doesn't bring them back for nothing (stripeSyncTeamSeatsInConn), and the next paid invoice starts its
// period with all of them. Nobody loses a seat to a refund that leaves fewer seats than people: nobody
// else joins until there are enough. What was stored stays for the time a lapse gives.
//
// What was taken is kept with the reversal's event, so that a chargeback won later gives back the same
// (RestoreTeamCardPaymentInTx).

// One card payment of a Team's plan.
type TeamCardPayment struct {
	NetworkId server.Id
	InvoiceId string
	// it bought seats inside a period, not the period itself
	Added bool
	// its renewal's window
	StartTime time.Time
	EndTime   time.Time
	// the subscription and the seats it paid for, as the invoice says
	SubscriptionRef string
	SeatCount       int64
}

// The Team payment that credited the invoice, nil for none: an invoice that was not credited, that is
// not a Team's, or that bought no time, such as the last one of a subscription's metered usage.
func GetTeamCardPaymentWithQuery(ctx context.Context, query server.PgCanQuery, invoiceId string) (payment *TeamCardPayment) {
	if invoiceId == "" {
		return nil
	}
	result, err := query.Query(
		ctx,
		`
			SELECT renewal.network_id, renewal.subscription_type, renewal.start_time, renewal.end_time
			FROM stripe_invoice invoice
			INNER JOIN subscription_renewal renewal ON
				renewal.network_id = invoice.network_id AND
				renewal.transaction_id = invoice.invoice_id
			WHERE
				invoice.invoice_id = $1 AND
				renewal.market = $2 AND
				renewal.subscription_type IN ($3, $4)
			LIMIT 1
		`,
		invoiceId,
		SubscriptionMarketStripe,
		SubscriptionTypeTeam,
		SubscriptionTypeTeamSeat,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var subscriptionType SubscriptionType
			payment = &TeamCardPayment{InvoiceId: invoiceId}
			server.Raise(result.Scan(&payment.NetworkId, &subscriptionType, &payment.StartTime, &payment.EndTime))
			payment.Added = subscriptionType == SubscriptionTypeTeamSeat
			payment.StartTime, payment.EndTime = payment.StartTime.UTC(), payment.EndTime.UTC()
		}
	})
	return
}

// GetTeamCardPaymentWithQuery on the caller's session; nil takes one of the pool.
func GetTeamCardPaymentInConn(connOwner server.PgConn, ctx context.Context, invoiceId string) (payment *TeamCardPayment) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		payment = GetTeamCardPaymentWithQuery(ctx, conn, invoiceId)
	})
	return
}

func (self *TeamCardPayment) subscriptionType() SubscriptionType {
	if self.Added {
		return SubscriptionTypeTeamSeat
	}
	return SubscriptionTypeTeam
}

// Moves the end of the payment's renewal.
func (self *TeamCardPayment) moveEndInTx(ctx context.Context, tx server.PgTx, endTime time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE subscription_renewal
			SET end_time = $1
			WHERE
				network_id = $2 AND
				subscription_type = $3 AND
				market = $4 AND
				transaction_id = $5 AND
				start_time = $6 AND
				end_time = $7
		`,
		endTime,
		self.NetworkId,
		self.subscriptionType(),
		SubscriptionMarketStripe,
		self.InvoiceId,
		self.StartTime,
		self.EndTime,
	))
}

// What a reversed payment took, as its event's details keep it.
type TeamCardPaymentEnd struct {
	SubscriptionRef string `json:"subscription"`
	Added           bool   `json:"added,omitempty"`
	// the seats that ended; 0 in a Team made before seats were sold
	SeatCount int64 `json:"seats,omitempty"`
	// the payment's end before, and when it was cut
	EndTime time.Time `json:"end_time"`
	CutTime time.Time `json:"cut_time"`
	// the paid period the seats were of
	PeriodStartTime time.Time `json:"period_start_time"`
	// the running month, when the data of it would have ended, and what the seats had left of it
	MonthStartTime time.Time `json:"month_start_time"`
	DataEndTime    time.Time `json:"data_end_time"`
	DataByteCount  ByteCount `json:"data_byte_count"`
	// the credit lines ended with it
	LinesEnded bool `json:"lines_ended,omitempty"`
}

// One data grant that the clawback takes seats from.
type teamCardGrant struct {
	balanceId server.Id
	grantRef  string
	seatCount int64
	startTime time.Time
	endTime   time.Time
	byteCount ByteCount
	// the seats of it that end
	takenSeatCount int64
}

func teamCardGrantsWithQuery(ctx context.Context, query server.PgCanQuery, sql string, args ...any) (grants []*teamCardGrant) {
	result, err := query.Query(ctx, sql, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			grant := &teamCardGrant{}
			server.Raise(result.Scan(&grant.balanceId, &grant.grantRef, &grant.seatCount, &grant.startTime, &grant.endTime, &grant.byteCount))
			grant.startTime, grant.endTime = grant.startTime.UTC(), grant.endTime.UTC()
			grants = append(grants, grant)
		}
	})
	return
}

// The data grants of the subscription that have not ended at now, from the oldest.
func liveTeamSeatGrantsInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, now time.Time) []*teamCardGrant {
	return teamCardGrantsWithQuery(
		ctx,
		tx,
		`
			SELECT
				transfer_balance.balance_id,
				team_seat_grant.grant_ref,
				team_seat_grant.seat_count,
				transfer_balance.start_time,
				transfer_balance.end_time,
				transfer_balance.start_balance_byte_count
			FROM team_seat_grant
			INNER JOIN transfer_balance ON transfer_balance.balance_id = team_seat_grant.balance_id
			WHERE
				team_seat_grant.network_id = $1 AND
				team_seat_grant.market = $2 AND
				team_seat_grant.subscription_ref = $3 AND
				$4 < transfer_balance.end_time
			ORDER BY transfer_balance.start_time, transfer_balance.balance_id
		`,
		seat.NetworkId,
		seat.Market,
		seat.SubscriptionRef,
		now,
	)
}

// Picks the grants of the month from monthStart on that seatCount seats end in: the payment's own first.
// A period's seats are in the month's grant. Added ones have a grant of their own in the month they were
// bought in, the one of as many seats nearest to the payment, and are in the month's grant after it.
func pickTeamCardGrants(grants []*teamCardGrant, payment *TeamCardPayment, monthStart time.Time, seatCount int64) (picked []*teamCardGrant) {
	rank := func(grant *teamCardGrant) int {
		month := grant.grantRef == teamSeatMonthGrantRef(monthStart)
		switch {
		case !payment.Added && month:
			return 0
		case !payment.Added:
			return 1
		case month:
			return 2
		case grant.seatCount == seatCount:
			return 0
		}
		return 1
	}
	distance := func(grant *teamCardGrant) time.Duration {
		return grant.startTime.Sub(payment.StartTime).Abs()
	}
	ordered := slices.DeleteFunc(slices.Clone(grants), func(grant *teamCardGrant) bool {
		// the day of grace that is left of the month before
		return grant.startTime.Before(monthStart)
	})
	slices.SortStableFunc(ordered, func(a *teamCardGrant, b *teamCardGrant) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(distance(a), distance(b)))
	})
	for _, grant := range ordered {
		if seatCount <= 0 {
			break
		}
		grant.takenSeatCount = min(seatCount, grant.seatCount)
		seatCount -= grant.takenSeatCount
		picked = append(picked, grant)
	}
	return
}

// Ends the grants and the credit lines at now, in the transaction's one ownership of balances, and gives
// the seats that a grant keeps what is theirs of it as a new grant: the ended one settles the contracts
// that still draw on it. Returns the bytes that the ended seats had left.
func endTeamCardGrantsInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, grants []*teamCardGrant, lineIds []server.Id, now time.Time) (takenByteCount ByteCount, linesEnded bool) {
	balanceIds := slices.Clone(lineIds)
	for _, grant := range grants {
		balanceIds = append(balanceIds, grant.balanceId)
	}
	if len(balanceIds) == 0 {
		return 0, false
	}
	ownTeamBalancesInTx(ctx, tx, balanceIds)
	leftByteCounts := map[server.Id]ByteCount{}
	result, err := tx.Query(
		ctx,
		`
			UPDATE transfer_balance
			SET end_time = $2
			WHERE balance_id = ANY($1::uuid[]) AND $2 < end_time
			RETURNING balance_id, balance_byte_count
		`,
		balanceIds,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			var leftByteCount ByteCount
			server.Raise(result.Scan(&balanceId, &leftByteCount))
			leftByteCounts[balanceId] = leftByteCount
		}
	})
	for _, lineId := range lineIds {
		if _, ok := leftByteCounts[lineId]; ok {
			linesEnded = true
		}
	}
	for _, grant := range grants {
		left, ok := leftByteCounts[grant.balanceId]
		if !ok {
			continue
		}
		if grant.seatCount <= grant.takenSeatCount {
			takenByteCount += left
			continue
		}
		taken := min(left, grant.byteCount/ByteCount(grant.seatCount)*ByteCount(grant.takenSeatCount))
		takenByteCount += taken
		keptId := server.NewId()
		insertTeamGrantBalanceInTx(ctx, tx, keptId, seat.NetworkId, grant.startTime, grant.endTime, left-taken, 0)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE team_seat_grant
				SET balance_id = $5, seat_count = $6
				WHERE network_id = $1 AND market = $2 AND subscription_ref = $3 AND grant_ref = $4
			`,
			seat.NetworkId,
			seat.Market,
			seat.SubscriptionRef,
			grant.grantRef,
			keptId,
			grant.seatCount-grant.takenSeatCount,
		))
	}
	return
}

// Whether a payment beside the one named stands for the seat's period: of SubscriptionTypeTeam for the
// period itself, of SubscriptionTypeTeamSeat for seats added inside it.
func teamPeriodPaidInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, subscriptionType SubscriptionType, invoiceId string, now time.Time) (paid bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal
				WHERE
					network_id = $1 AND
					subscription_type = $2 AND
					market = $3 AND
					transaction_id <> $4 AND
					$5 <= start_time AND
					$6 < end_time
			)
		`,
		seat.NetworkId,
		subscriptionType,
		seat.Market,
		invoiceId,
		seat.PeriodStartTime,
		now,
	).Scan(&paid))
	return
}

// Ends at now what the payment paid for. end is nil when nothing is left of it: its period is over, or
// another reversal ended it. The payment names its subscription and seats, which its invoice says, and
// the seat row holds what Stripe billed (stripeSyncTeamSeatsInConn). The caller keeps end with the
// reversal's event, in an OptNoRetry transaction, and refreshes the tier after its commit.
func EndTeamCardPaymentInTx(ctx context.Context, tx server.PgTx, payment *TeamCardPayment, now time.Time) (end *TeamCardPaymentEnd, returnErr error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrTeamGrantUnavailable
	}
	now = now.UTC().Truncate(time.Microsecond)
	if err := LockPaymentNetworkInTx(tx, ctx, payment.NetworkId); err != nil {
		return nil, err
	}
	if !lockTeamSeatsInTx(ctx, tx, payment.NetworkId) {
		return nil, nil
	}
	// again under the locks: another reversal can have come between
	held := GetTeamCardPaymentWithQuery(ctx, tx, payment.InvoiceId)
	if held == nil || !now.Before(held.EndTime) {
		return nil, nil
	}
	end = &TeamCardPaymentEnd{
		SubscriptionRef: payment.SubscriptionRef,
		Added:           held.Added,
		EndTime:         held.EndTime,
		CutTime:         now,
	}
	seat := GetTeamSeatInTx(ctx, tx, SubscriptionMarketStripe, payment.SubscriptionRef)
	if seat == nil {
		return endFixedTeamPeriodInTx(ctx, tx, held, end, now), nil
	}
	monthStart, monthEnd, ok := teamSeatMonth(seat, now)
	if seat.NetworkId != held.NetworkId || !ok || held.StartTime.Before(seat.PeriodStartTime) || seat.EndTime != nil && !now.Before(*seat.EndTime) {
		return nil, nil
	}
	if payment.SeatCount < 1 {
		return nil, fmt.Errorf("The payment names no seats.")
	}
	grace, _ := grantGrace(GrantKindTeam)
	end.PeriodStartTime, end.MonthStartTime, end.DataEndTime = seat.PeriodStartTime, monthStart, monthEnd.UTC().Add(grace)

	// a period goes with every seat that no payment of its own keeps, and added seats leave the period's
	whole := seat.SeatCount <= payment.SeatCount
	if !held.Added {
		whole = whole || !teamPeriodPaidInTx(ctx, tx, seat, SubscriptionTypeTeamSeat, held.InvoiceId, now)
	} else if whole && teamPeriodPaidInTx(ctx, tx, seat, SubscriptionTypeTeam, held.InvoiceId, now) {
		// the subscription ended before Stripe's change of its seats was read, so they never came here
		held.moveEndInTx(ctx, tx, now)
		return nil, nil
	}
	end.SeatCount = payment.SeatCount
	if whole {
		end.SeatCount = seat.SeatCount
	}
	grants := liveTeamSeatGrantsInTx(ctx, tx, seat, now)
	if whole {
		for _, grant := range grants {
			grant.takenSeatCount = grant.seatCount
		}
	} else if Pro().Team.SeatQuota(teamSeatQuotaData) {
		grants = pickTeamCardGrants(grants, held, monthStart, end.SeatCount)
	} else {
		// the data is the Team's whole, however many seats it has
		grants = nil
	}
	var lineIds []server.Id
	if whole || !held.Added {
		lineIds = teamCreditLineIdsInTx(ctx, tx, held.NetworkId, now)
	}
	end.DataByteCount, end.LinesEnded = endTeamCardGrantsInTx(ctx, tx, seat, grants, lineIds, now)
	held.moveEndInTx(ctx, tx, now)
	if whole {
		// the row keeps its last seats, as the row of a plan that ended does
		seat.EndTime = &now
		seat.Renews = false
	} else {
		seat.SeatCount -= end.SeatCount
		seat.RefundedSeatCount += end.SeatCount
	}
	if err := PutTeamSeatInTx(ctx, tx, seat); err != nil {
		return nil, err
	}
	glog.Infof("[quota][team]%s a card payment went back: %d seats ended, the plan with them: %t\n", held.NetworkId, end.SeatCount, whole)
	return end, nil
}

// EndTeamCardPaymentInTx for a Team made before seats were sold: the period's grant and the credit lines
// end. Its renewal stays, since RefreshTeamTransferBalances opens the month after the newest one.
func endFixedTeamPeriodInTx(ctx context.Context, tx server.PgTx, payment *TeamCardPayment, end *TeamCardPaymentEnd, now time.Time) *TeamCardPaymentEnd {
	grants := teamCardGrantsWithQuery(
		ctx,
		tx,
		`
			SELECT balance_id, '', 1::bigint, start_time, end_time, start_balance_byte_count
			FROM transfer_balance
			WHERE
				network_id = $1 AND
				grant_kind IS NOT DISTINCT FROM $2 AND
				start_time = $3 AND
				$4 < end_time AND
				NOT EXISTS (
					SELECT 1
					FROM team_seat_grant
					WHERE team_seat_grant.network_id = $1 AND team_seat_grant.balance_id = transfer_balance.balance_id
				)
			ORDER BY balance_id
		`,
		payment.NetworkId,
		GrantKindTeam,
		payment.StartTime,
		now,
	)
	if payment.Added || len(grants) == 0 {
		return nil
	}
	end.PeriodStartTime, end.MonthStartTime = payment.StartTime, payment.StartTime
	for _, grant := range grants {
		grant.takenSeatCount = grant.seatCount
		end.DataEndTime = grant.endTime
	}
	seat := &TeamSeat{NetworkId: payment.NetworkId}
	end.DataByteCount, end.LinesEnded = endTeamCardGrantsInTx(ctx, tx, seat, grants, teamCreditLineIdsInTx(ctx, tx, payment.NetworkId, now), now)
	glog.Infof("[quota][team]%s a card payment went back: its period ended\n", payment.NetworkId)
	return end
}

// The subscription of a payment that came back, as Stripe holds it.
type TeamCardSubscription struct {
	// it bills no more
	Ended bool
	// it renews at the period's end
	Renews bool
}

// Why a won chargeback gave a Team nothing back.
const (
	TeamCardRestorePeriodOver     = "paid_period_over"
	TeamCardRestoreWindowNotFound = "window_not_found"
)

// Gives back what the chargeback of the invoice's payment took, once it is won: the seats to the period's
// end, and what they had left of the month's data, or their share of the month that runs now. The credit
// lines come back while Stripe bills the subscription and no payment is open. reason says why nothing
// came back, "" when it did. The caller found end on the dispute's own event, runs this once a dispute in
// an OptNoRetry transaction, and refreshes the tier after its commit.
func RestoreTeamCardPaymentInTx(ctx context.Context, tx server.PgTx, invoiceId string, end *TeamCardPaymentEnd, subscription *TeamCardSubscription, now time.Time) (networkId server.Id, reason string, returnErr error) {
	if !server.SidecarMg6Linked() {
		return server.Id{}, "", ErrTeamGrantUnavailable
	}
	now = now.UTC().Truncate(time.Microsecond)
	payment := GetTeamCardPaymentWithQuery(ctx, tx, invoiceId)
	if payment == nil {
		return server.Id{}, TeamCardRestoreWindowNotFound, nil
	}
	networkId = payment.NetworkId
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		return networkId, "", err
	}
	if !lockTeamSeatsInTx(ctx, tx, networkId) {
		return networkId, TeamCardRestoreWindowNotFound, nil
	}
	if !now.Before(end.EndTime) {
		return networkId, TeamCardRestorePeriodOver, nil
	}
	seat := GetTeamSeatInTx(ctx, tx, SubscriptionMarketStripe, end.SubscriptionRef)
	if seat == nil {
		insertTeamGrantBalanceInTx(ctx, tx, server.NewId(), networkId, end.MonthStartTime, end.DataEndTime, end.DataByteCount, 0)
		restoreTeamCardLinesInTx(ctx, tx, networkId, end, subscription, now)
		return networkId, "", nil
	}
	payment = GetTeamCardPaymentWithQuery(ctx, tx, invoiceId)
	monthStart, _, ok := teamSeatMonth(seat, now)
	if payment == nil || !payment.EndTime.Equal(end.CutTime) || seat.NetworkId != networkId || !ok || !seat.PeriodStartTime.Equal(end.PeriodStartTime) {
		return networkId, TeamCardRestoreWindowNotFound, nil
	}
	payment.moveEndInTx(ctx, tx, end.EndTime)

	ended := seat.EndTime != nil && !now.Before(*seat.EndTime)
	if ended {
		// the seats the row kept as it ended are those of a payment that is still gone, or these
		seat.RefundedSeatCount = max(0, seat.ChargedSeatCount()-end.SeatCount)
		seat.SeatCount = end.SeatCount
		seat.EndTime = nil
		seat.Renews = subscription.Renews && !subscription.Ended
	} else {
		seat.SeatCount += end.SeatCount
		seat.RefundedSeatCount = max(0, seat.RefundedSeatCount-end.SeatCount)
	}
	if err := PutTeamSeatInTx(ctx, tx, seat); err != nil {
		return networkId, "", err
	}
	if subscription.Ended && seat.EndTime == nil {
		EndTeamSeatInTx(ctx, tx, seat, seat.PeriodEndTime, now)
	}

	if monthStart.Equal(end.MonthStartTime) {
		if ended || 0 < end.DataByteCount {
			if err := addTeamSeatBytesInTx(ctx, tx, seat, end.SeatCount, monthStart, end.DataEndTime, end.DataByteCount); err != nil {
				return networkId, "", err
			}
		}
	} else {
		// a month of a year's term that began while the money was gone
		written := false
		if ended {
			_, monthWritten, err := GrantTeamSeatMonthInTx(ctx, tx, seat, teamSeatPeriodRevenueInTx(ctx, tx, seat), now)
			if err != nil {
				return networkId, "", err
			}
			written = monthWritten
		}
		if !written && (ended || Pro().Team.SeatQuota(teamSeatQuotaData)) {
			if err := GrantAddedTeamSeatsInTx(ctx, tx, seat, server.NewId().String(), end.SeatCount, now); err != nil {
				return networkId, "", err
			}
		}
	}
	restoreTeamCardLinesInTx(ctx, tx, networkId, end, subscription, now)
	AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now)
	glog.Infof("[quota][team]%s a card payment came back: %d seats run again\n", networkId, end.SeatCount)
	return networkId, "", nil
}

func restoreTeamCardLinesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, end *TeamCardPaymentEnd, subscription *TeamCardSubscription, now time.Time) {
	if end.LinesEnded && !subscription.Ended && !HasOpenStripeInvoicePaymentFailureInTx(ctx, tx, networkId) {
		RestoreTeamCreditLinesInTx(ctx, tx, networkId, now)
	}
}

// Writes byteCount of data for seatCount seats of the month, to endTime, its grace counted in.
func addTeamSeatBytesInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, seatCount int64, startTime time.Time, endTime time.Time, byteCount ByteCount) error {
	if _, err := teamGrantCheckInTx(ctx, tx, seat.NetworkId, startTime, endTime, 0); err != nil {
		return err
	}
	balanceId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO team_seat_grant (network_id, market, subscription_ref, grant_ref, balance_id, seat_count)
			VALUES ($1, $2, $3, $4, $5, $6)
		`,
		seat.NetworkId,
		seat.Market,
		seat.SubscriptionRef,
		"seat:"+balanceId.String(),
		balanceId,
		seatCount,
	))
	insertTeamGrantBalanceInTx(ctx, tx, balanceId, seat.NetworkId, startTime, endTime, byteCount, 0)
	return nil
}

// What the dispute's chargeback took of a Team's payment, which its event keeps (details "team"); nil
// when it took nothing.
func GetDisputeTeamCardPaymentEndInTx(ctx context.Context, tx server.PgTx, disputeId string) (end *TeamCardPaymentEnd) {
	for _, details := range disputedEventDetailsInTx(tx, ctx, disputeId) {
		var parsed struct {
			Team *TeamCardPaymentEnd `json:"team"`
		}
		if json.Unmarshal([]byte(details), &parsed) == nil && parsed.Team != nil {
			return parsed.Team
		}
	}
	return nil
}

// Whether the invoice was a Team's and a refund or a chargeback of its payment ended what it bought. One
// that was won since doesn't count.
func TeamCardPaymentTakenBack(ctx context.Context, invoiceId string) (takenBack bool) {
	if invoiceId == "" {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM payment_reconciliation_event event
					WHERE
						event.store = $1 AND
						event.action IN ($2, $3) AND
						NOT event.dry_run AND
						event.details::jsonb ->> 'invoice' = $4 AND
						event.details::jsonb ? 'team' AND
						NOT EXISTS (SELECT 1 FROM stripe_refund won WHERE won.refund_id = $5 || event.evidence)
				)
			`,
			SubscriptionMarketStripe,
			PaymentReconcileActionRefunded,
			PaymentReconcileActionDisputed,
			invoiceId,
			StripeRefundLedgerDisputeWonPrefix,
		).Scan(&takenBack))
	})
	return
}
