package model

// ----- Pro grants per subscription cycle (server/PRO-GRANT-CYCLE.md) -----
//
// Owner, 2026-11-11: "the subscription start is the first date of the
// network's subscription cycle. Each network has its own subscription cycle."
//
// A network's Pro data comes in cycles of its own. A cycle starts when a paid
// subscription period starts: Stripe's billing period, an App Store or Play
// renewal period, a Gamma or one-time crypto term, a trial. It repeats monthly
// from that start until the period ends. At the start of each cycle the network
// gets the Pro plan's full grant (pro.yml pro.data), valid until the cycle ends
// plus ProGrantGrace. The cycles of a network form one chain, whatever markets
// pay for them. A cycle is keyed by network and cycle start in pro_grant_cycle,
// so the renewal paths and the hourly sweep grant each cycle once.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// How short a cycle may be. A paid period shorter than this gets one cycle this
// long; these are the stores' accelerated test renewals (minutes in the App
// Store sandbox and for Play license testers). A boundary closer than this to a
// cycle's start, or to its period's end, is skipped, so a period never ends in a
// sliver of a cycle that carries a full grant.
const ProCycleMinDuration = 7 * 24 * time.Hour

// How far back the renewal rows are read past the chain's head: enough for a
// Play row's previous period, a month earlier.
const proCycleRenewalHistory = 400 * 24 * time.Hour

// Bounds the cycles stepped over when the chain lags far behind now.
const proCycleMaxSteps = 1000

// The grace on the end of renewal rows written before paid_end_time was
// recorded. These are copies of controller.SubscriptionGracePeriod and
// controller.manualPaymentGracePeriod, which the model cannot import.
const legacyRenewalStoreGrace = 24 * time.Hour
const legacyRenewalManualPaymentGrace = 30 * 24 * time.Hour

// What every activation path credited before cycles: a Pro balance spanning the
// paid period.
const legacySupporterActivationByteCount = 600 * Gib

// The market of a compute tier's Pro (DESIGN-COMPUTE §48.6; D-TIER-2, D-TIER-18):
// every period of Compute Mini, Compute Pro or Compute Ultra, whichever store or
// Stripe sold it, writes a supporter renewal row of this market with its
// paid_end_time, so the cycle chain reads a tier as one more market. Overlapping
// periods keep the chain's boundaries, and a second market never splits a cycle
// (controller/compute_tier_pro.go). An identifier.
const SubscriptionMarketComputeTier = "compute_tier"

// One paid supporter period of a network: what a renewal row's payment or trial
// covers, without the market's grace.
type ProPaidPeriod struct {
	StartTime  time.Time
	EndTime    time.Time
	NetRevenue NanoCents
}

func (self *ProPaidPeriod) covers(t time.Time) bool {
	return !t.Before(self.StartTime) && t.Before(self.EndTime)
}

// Whether t is one of the period's monthly boundaries: its start plus whole
// months.
func (self *ProPaidPeriod) onBoundary(t time.Time) bool {
	for months := 0; months <= proCycleMaxSteps; months++ {
		boundary := addProCycleMonths(self.StartTime, months)
		if !boundary.Before(t) {
			return boundary.Equal(t)
		}
	}
	return false
}

// One cycle of a network's chain.
type ProCycle struct {
	StartTime time.Time
	EndTime   time.Time
}

// The anchor plus whole months, at the anchor's time of day. The day is clamped
// to the target month's last day (Jan 31 -> Feb 28 -> Mar 31), as Stripe bills a
// monthly anchor.
func addProCycleMonths(anchor time.Time, months int) time.Time {
	anchor = anchor.UTC()
	year, month, day := anchor.Date()
	hour, minute, second := anchor.Clock()
	firstOfMonth := time.Date(year, month+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	lastDay := firstOfMonth.AddDate(0, 1, -1).Day()
	return time.Date(
		firstOfMonth.Year(),
		firstOfMonth.Month(),
		min(day, lastDay),
		hour,
		minute,
		second,
		anchor.Nanosecond(),
		time.UTC,
	)
}

// The end of the cycle that starts at `start` in `period`. That is the first of
// the period's monthly boundaries at least ProCycleMinDuration after `start`.
// When that boundary would leave less than ProCycleMinDuration of the period,
// the cycle runs to the period's end. A period shorter than ProCycleMinDuration
// gets one cycle that long.
func proCycleEnd(period ProPaidPeriod, start time.Time) time.Time {
	if period.EndTime.Sub(period.StartTime) < ProCycleMinDuration {
		return start.Add(ProCycleMinDuration)
	}
	for months := 1; months <= proCycleMaxSteps; months++ {
		boundary := addProCycleMonths(period.StartTime, months)
		if !boundary.Before(period.EndTime) || period.EndTime.Sub(boundary) < ProCycleMinDuration {
			break
		}
		if ProCycleMinDuration <= boundary.Sub(start) {
			return boundary
		}
	}
	return period.EndTime
}

// The period a cycle starting at `start` is cut from. It is a period covering
// `start` whose boundaries include it, so a running chain keeps its own
// boundaries when a second market overlaps it. Otherwise it is the
// earliest-starting period covering `start`. nil when none covers it.
func proCycleAnchorPeriod(periods []ProPaidPeriod, start time.Time) *ProPaidPeriod {
	var earliest *ProPaidPeriod
	for i := range periods {
		period := &periods[i]
		if !period.covers(start) {
			continue
		}
		if period.onBoundary(start) {
			return period
		}
		if earliest == nil || period.StartTime.Before(earliest.StartTime) {
			earliest = period
		}
	}
	return earliest
}

// NextProCycle is the network's cycle that is due at `now`, given its paid
// periods and its chain's head. The head is the end of its latest cycle, or of
// its legacy grant's period; it is zero when there is neither. ok is false when
// no cycle is due: the head is still ahead, or no paid period covers now.
//
// The chain continues at the head when a paid period covers the head. After a
// lapse, or with no chain yet, a new chain starts at the start of the earliest
// paid period covering now. Cycles that ended without a grant (the sweep was
// down) are stepped over and never granted late, so the cycle returned always
// contains now.
func NextProCycle(periods []ProPaidPeriod, head time.Time, now time.Time) (cycle ProCycle, ok bool) {
	if now.Before(head) {
		return ProCycle{}, false
	}
	start := head
	for step := 0; step < proCycleMaxSteps; step++ {
		period := proCycleAnchorPeriod(periods, start)
		if period == nil {
			// no chain yet, or a lapse: a new chain from the earliest period
			// covering now
			for i := range periods {
				if periods[i].covers(now) && (period == nil || periods[i].StartTime.Before(period.StartTime)) {
					period = &periods[i]
				}
			}
			if period == nil {
				return ProCycle{}, false
			}
			start = period.StartTime
		}
		end := proCycleEnd(*period, start)
		if now.Before(end) {
			return ProCycle{StartTime: start, EndTime: end}, true
		}
		start = end
	}
	return ProCycle{}, false
}

// The subsidy revenue of a cycle's grant. Each period's revenue is pro-rated
// by the part of the period the cycle covers, so the cycles of a period carry
// its revenue once between them. A network paying in two markets at once
// carries both.
func proCycleSubsidyNetRevenue(periods []ProPaidPeriod, cycle ProCycle) NanoCents {
	subsidyNetRevenue := NanoCents(0)
	for _, period := range periods {
		start, end := server.MaxTime(period.StartTime, cycle.StartTime), server.MinTime(period.EndTime, cycle.EndTime)
		if start.Before(end) {
			subsidyNetRevenue += paidPeriodRevenue(period.NetRevenue, period.StartTime, period.EndTime, start, end)
		}
	}
	return subsidyNetRevenue
}

// The part of a paid period's revenue that [start, end), inside the period,
// carries: the revenue up to end less the revenue up to start, each rounded
// down. So the whole period carries its revenue to the last nano cent, and
// parts that follow one another add up to it, whatever the amount.
func paidPeriodRevenue(netRevenue NanoCents, periodStart time.Time, periodEnd time.Time, start time.Time, end time.Time) NanoCents {
	period := periodEnd.Sub(periodStart)
	return prorateNetRevenue(netRevenue, end.Sub(periodStart), period) - prorateNetRevenue(netRevenue, start.Sub(periodStart), period)
}

// netRevenue times part over whole, rounded down, and nothing where nothing was
// paid. In whole numbers: the product has more digits than a float64 holds, and
// a period divided by itself there came out a nano cent short of its revenue.
func prorateNetRevenue(netRevenue NanoCents, part time.Duration, whole time.Duration) NanoCents {
	if netRevenue <= 0 || part <= 0 || whole <= 0 {
		return 0
	}
	product := new(big.Int).Mul(big.NewInt(netRevenue), big.NewInt(int64(part)))
	return product.Quo(product, big.NewInt(int64(whole))).Int64()
}

// A supporter renewal row as the cycles read it.
type proRenewalRow struct {
	startTime     time.Time
	endTime       time.Time
	paidEndTime   *time.Time
	market        SubscriptionMarket
	netRevenue    NanoCents
	purchaseToken string
	transactionId string
	// an App Store transaction with a price of zero: its row carries a cent
	storeFree bool
	// For a row with no paid end, written before the column: whether it
	// credited a period. A market without billing grace holds always did. An
	// App Store or Play row did when it carries revenue, or when its
	// activation balance (positive bytes, the same window) exists. A hold has
	// neither: it is written with no revenue, and its marker has no bytes.
	// Revenue alone counts because an activation balance need not have the
	// row's window: the yearly App Store activations credited a month, so a
	// paid year matched no balance and read as a hold, and its subscriber got
	// no cycle once the calendar grant ended (2026-12-02).
	legacyCredit bool
}

// The end of the period the row pays for, as it reads now: its paid end, cut
// to its end when an end path (refund, revoke, reconcile cut) ended it early,
// or for a row written before paid_end_time, its end less its market's grace.
// paid is false for a hold, which pays for no period, and for a row that ended
// before its period began.
func (self proRenewalRow) paidEnd() (paidEndTime time.Time, paid bool) {
	switch {
	case self.paidEndTime != nil:
		paidEndTime = server.MinTime(*self.paidEndTime, self.endTime)
	case self.legacyCredit:
		paidEndTime = self.endTime.Add(-legacyRenewalGrace(self.market, self.startTime, self.endTime))
	default:
		return time.Time{}, false
	}
	return paidEndTime, self.startTime.Before(paidEndTime)
}

// The prefix of the transaction id of a make-good that gives back days somebody
// paid for and didn't get.
const makeGoodTransactionPrefix = "makegood:"

// MakeGoodTransactionId is the transaction id of the days that `source` gives
// back, by the id of its record of them.
func MakeGoodTransactionId(source string, id server.Id) string {
	return makeGoodTransactionPrefix + source + ":" + id.String()
}

// The transaction id of the rest of a charged Google Play period that moved to another
// account (RehomePlayPurchaseEntitlementInTx). A Play row is known by its purchase
// token, and has no transaction id otherwise.
const playPaidRestTransactionId = "paidrest"

// The shortest period Google Play charges for, a day less than a February month.
// A purchase's first window that is shorter is a free trial.
const PlayShortestPaidPeriod = 27 * 24 * time.Hour

func (self proRenewalRow) playPaidRest() bool {
	return self.market == SubscriptionMarketGoogle && self.transactionId == playPaidRestTransactionId
}

// Whether somebody paid for the row's days: it carries revenue, is a gift year,
// or gives back days that were paid for. A free trial, a free grant and a billing
// hold are none. A store's trial carries revenue all the same: the App Store's a
// cent, and Google Play's the plan's price. Play's is told by its length, since
// Play's rows start at the purchase's start.
//
// The rest of an App Store period that moved to another account, or was given back
// after its window was cut (OpenAppleTransactionRestInTx), carries no revenue: the
// credit that opened the window recorded it. Its paid end tells it from a hold. A test
// purchase, which only an internal tester is credited for, reads the same. The rest of
// a Google Play period says itself that it was charged for (playPaidRestTransactionId):
// it can be as short as a trial.
//
// Everything that asks whether days are paid for asks here, a gift year's start and the
// hourly re-base too.
func (self proRenewalRow) paidFor() bool {
	switch {
	case self.market == SubscriptionMarketGift, strings.HasPrefix(self.transactionId, makeGoodTransactionPrefix):
		return true
	case self.storeFree:
		return false
	case self.netRevenue <= 0:
		return self.market == SubscriptionMarketApple && self.paidEndTime != nil || self.playPaidRest()
	case self.market == SubscriptionMarketGoogle:
		paidEndTime, paid := self.paidEnd()
		return !paid || PlayShortestPaidPeriod <= paidEndTime.Sub(self.startTime)
	default:
		return true
	}
}

// The grace a renewal row's end carries past its paid period, for a row
// written before paid_end_time was recorded. The App Store, Play and a manual
// upgrade have a day (controller.SubscriptionGracePeriod). Stripe, the crypto
// rails, x402 and gamma have the 30-day manual-payment grace
// (controller.manualPaymentGracePeriod, since 2026-09-26), or a day on older
// rows. Such a row is told by its length: taking off a manual-payment grace
// leaves a plan's length.
func legacyRenewalGrace(market SubscriptionMarket, startTime time.Time, endTime time.Time) time.Duration {
	switch market {
	case SubscriptionMarketApple, SubscriptionMarketGoogle, SubscriptionMarketManual, SubscriptionMarketComputeTier, "":
		// a tier's rows always carry paid_end_time; were one without it, its
		// period is a month and its grace a day's
		return legacyRenewalStoreGrace
	}
	if legacyPlanDuration(endTime.Sub(startTime) - legacyRenewalManualPaymentGrace) {
		return legacyRenewalManualPaymentGrace
	}
	return legacyRenewalStoreGrace
}

// The lengths of the plans some market sold, each as its shortest and longest:
// a 14-day trial, a month, a year, and a year and a trial (the yearly welcome
// offer).
var legacyPlanDurationSpans = [][2]time.Duration{
	{12 * 24 * time.Hour, 16 * 24 * time.Hour},
	{27 * 24 * time.Hour, 32 * 24 * time.Hour},
	{363 * 24 * time.Hour, 368 * 24 * time.Hour},
	{377 * 24 * time.Hour, 382 * 24 * time.Hour},
}

// Whether d is the length of a plan some market sold (legacyPlanDurationSpans).
func legacyPlanDuration(d time.Duration) bool {
	for _, span := range legacyPlanDurationSpans {
		if span[0] <= d && d <= span[1] {
			return true
		}
	}
	return false
}

// The paid periods of a network's renewal rows. A billing grace hold is left
// out: it keeps Pro, but pays for no period. So is an x402 month, whose own Pro
// balance carries its data (controller.x402GrantProMonth). A Play row starts at
// the subscription's first start, so each Play row spans every period paid so
// far. Its own period starts where the purchase's previous paid period ended.
func proPaidPeriods(rows []proRenewalRow) []ProPaidPeriod {
	periods := []ProPaidPeriod{}
	playPeriodIndexes := map[string][]int{}
	for _, row := range rows {
		if row.market == SubscriptionMarketX402 {
			continue
		}
		paidEndTime, paid := row.paidEnd()
		if !paid {
			continue
		}
		if row.market == SubscriptionMarketGoogle && row.purchaseToken != "" {
			playPeriodIndexes[row.purchaseToken] = append(playPeriodIndexes[row.purchaseToken], len(periods))
		}
		periods = append(periods, ProPaidPeriod{
			StartTime:  row.startTime,
			EndTime:    paidEndTime,
			NetRevenue: row.netRevenue,
		})
	}
	for _, indexes := range playPeriodIndexes {
		slices.SortFunc(indexes, func(a int, b int) int {
			return periods[a].EndTime.Compare(periods[b].EndTime)
		})
		for i := 1; i < len(indexes); i++ {
			previousEndTime := periods[indexes[i-1]].EndTime
			period := &periods[indexes[i]]
			if period.StartTime.Before(previousEndTime) && previousEndTime.Before(period.EndTime) {
				period.StartTime = previousEndTime
			}
		}
	}
	return periods
}

// The cycle a network is due at `now`, read in the caller's tx. head is where the
// network's chain may continue: the end of its latest cycle, or of the month of
// its newest legacy calendar grant (a Pro balance of kind pro not written for a
// cycle: the 1st-of-month grant, or the old refresh's), whichever is later.
type proCycleState struct {
	periods []ProPaidPeriod
	head    time.Time
}

func readProCycleStateInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) *proCycleState {
	state := &proCycleState{}

	// a cycle ended early with its period (ended_time) heads the chain where it
	// ended, so a later subscription starts a new chain
	var latestCycleEndTime *time.Time
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT MAX(COALESCE(ended_time, cycle_end_time))
			FROM pro_grant_cycle
			WHERE network_id = $1
		`,
		networkId,
	).Scan(&latestCycleEndTime))
	if latestCycleEndTime != nil {
		state.head = *latestCycleEndTime
	}

	// a calendar grant's month ends a day before the balance (ProGrantGrace)
	var legacyGrantEndTime *time.Time
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT MAX(balance.end_time)
			FROM transfer_balance balance
			WHERE
				balance.network_id = $1 AND
				balance.pro AND
				balance.grant_kind = $2 AND
				NOT EXISTS (
					SELECT 1
					FROM pro_grant_cycle cycle
					WHERE
						cycle.network_id = balance.network_id AND
						cycle.balance_id = balance.balance_id
				)
		`,
		networkId,
		GrantKindPro,
	).Scan(&legacyGrantEndTime))
	if legacyGrantEndTime != nil {
		if legacyPeriodEndTime := legacyGrantEndTime.Add(-ProGrantGrace); state.head.Before(legacyPeriodEndTime) {
			state.head = legacyPeriodEndTime
		}
	}

	rows := readProRenewalRowsInTx(tx, ctx, networkId, server.MinTime(state.head, now).Add(-proCycleRenewalHistory))
	state.periods = proPaidPeriods(rows)
	return state
}

// The network's supporter renewal rows that end after `after`, as the cycles
// read them (proRenewalRow), oldest start first.
func readProRenewalRowsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, after time.Time) []proRenewalRow {
	rows := []proRenewalRow{}
	result, err := tx.Query(
		ctx,
		`
			SELECT
				renewal.start_time,
				renewal.end_time,
				renewal.paid_end_time,
				COALESCE(renewal.market, ''),
				renewal.net_revenue_nano_cents,
				COALESCE(renewal.purchase_token, ''),
				COALESCE(renewal.transaction_id, ''),
				COALESCE(renewal.market, '') = $3 AND EXISTS (
					SELECT 1
					FROM apple_subscription_transaction purchase
					WHERE
						purchase.transaction_id = renewal.transaction_id AND
						purchase.price_milliunits = 0
				),
				(
					renewal.paid_end_time IS NULL AND (
						COALESCE(renewal.market, '') NOT IN ($3, $4) OR
						0 < renewal.net_revenue_nano_cents OR
						EXISTS (
							SELECT 1
							FROM transfer_balance balance
							WHERE
								balance.network_id = renewal.network_id AND
								balance.pro AND
								balance.start_time = renewal.start_time AND
								balance.end_time = renewal.end_time AND
								0 < balance.start_balance_byte_count
						)
					)
				)
			FROM subscription_renewal renewal
			WHERE
				renewal.network_id = $1 AND
				renewal.subscription_type = $2 AND
				$5 < renewal.end_time
			ORDER BY renewal.start_time, renewal.end_time, COALESCE(renewal.market, '')
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		SubscriptionMarketGoogle,
		after,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			row := proRenewalRow{}
			server.Raise(result.Scan(
				&row.startTime,
				&row.endTime,
				&row.paidEndTime,
				&row.market,
				&row.netRevenue,
				&row.purchaseToken,
				&row.transactionId,
				&row.storeFree,
				&row.legacyCredit,
			))
			rows = append(rows, row)
		}
	})
	return rows
}

// The lock that serializes one network's cycle grants: the renewal paths and the
// sweep.
func lockProGrantCycleInTx(tx server.PgTx, ctx context.Context, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("pro_grant_cycle/%s", networkId),
	))
}

// Whether the tx reads at ReadCommitted, which the cycle grant needs: it reads
// the chain after taking the network's lock, so it must see what an earlier
// holder committed. A RepeatableRead snapshot from before the lock would not.
// The statement always returns a row; a stand-in tx that answers no row (the
// sales notice tests' in-memory ledger) reads as not ReadCommitted, and the
// cycle is left to the sweep.
func isReadCommittedInTx(tx server.PgTx, ctx context.Context) bool {
	var isolation string
	err := tx.QueryRow(ctx, `SELECT current_setting('transaction_isolation')`).Scan(&isolation)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	server.Raise(err)
	return isolation == "read committed"
}

// GrantProCycleInTx grants the network the Pro plan's full grant for its cycle
// that is due now, if one is due and not yet granted. It does this in the
// caller's ReadCommitted tx, beside the renewal that tx wrote. Every credit
// path calls it after adding its renewal, and the hourly sweep calls it for
// networks whose chain has no running cycle. granted is true when it wrote a
// Pro grant. The caller must then refresh the Pro cache (UpdateProNetwork) once
// the tx commits.
//
// Nothing is granted with no pro.yml (amount zero), or in a tx at another
// isolation. The sweep grants it within the hour.
func GrantProCycleInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (granted bool) {
	return grantProCycleInTx(tx, ctx, networkId, server.NowUtc())
}

// GrantProCycleInTx at a given time, for tests that walk a network through its
// cycles.
func Testing_GrantProCycleInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) (granted bool) {
	return grantProCycleInTx(tx, ctx, networkId, now)
}

// Whether the due cycle carries a grant. A cycle that continues the chain and
// ends inside the one-day grace of the grant before it is covered by that
// grant: the hours between a legacy grant's month and a cycle boundary just
// after it, or the sliver of a second market's period that ends just after the
// first's. It is recorded without a grant, so the next cycle gets one.
func proCycleCarriesGrant(state *proCycleState, cycle ProCycle) bool {
	return !cycle.StartTime.Equal(state.head) || state.head.Add(ProGrantGrace).Before(cycle.EndTime)
}

func grantProCycleInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) (granted bool) {
	byteCount := Pro().DataAmount(true)
	if byteCount <= 0 {
		glog.Errorf("[sub]no Pro data amount configured (is pro.yml present?); skipping the cycle grant for %s\n", networkId)
		return false
	}
	if !isReadCommittedInTx(tx, ctx) {
		// the App Store offer-code binding credits at RepeatableRead, and
		// grants the cycle in a tx of its own once that commits
		glog.Infof("[sub]the cycle grant for %s needs a ReadCommitted tx; leaving it to the sweep\n", networkId)
		return false
	}

	lockProGrantCycleInTx(tx, ctx, networkId)
	state := readProCycleStateInTx(tx, ctx, networkId, now)
	cycle, ok := NextProCycle(state.periods, state.head, now)
	if !ok {
		return false
	}

	var balanceId *server.Id
	if proCycleCarriesGrant(state, cycle) {
		id := server.NewId()
		balanceId = &id
	}

	cycleTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO pro_grant_cycle (
				network_id,
				cycle_start_time,
				cycle_end_time,
				balance_id
			)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING
		`,
		networkId,
		cycle.StartTime,
		cycle.EndTime,
		balanceId,
	))
	if cycleTag.RowsAffected() == 0 || balanceId == nil {
		return false
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO transfer_balance (
				balance_id,
				network_id,
				start_time,
				end_time,
				start_balance_byte_count,
				net_revenue_nano_cents,
				subsidy_net_revenue_nano_cents,
				balance_byte_count,
				pro,
				grant_kind
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $5, true, $8)
		`,
		*balanceId,
		networkId,
		cycle.StartTime,
		cycle.EndTime.Add(ProGrantGrace),
		byteCount,
		NanoCents(0),
		proCycleSubsidyNetRevenue(state.periods, cycle),
		GrantKindPro,
	))
	// paid again in its window: a downgrade's grace ends in this transaction
	endPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
	return true
}

// The end of the period a supporter renewal row keeps open at the time it is
// read, for deciding whether a network still holds any subscription. A row
// with a paid end is open to the earlier of its paid end and its end (an end
// path cuts end_time). A hold, or a row written before paid_end_time, is open
// to its end, grace included, so that no grant is taken from a network that may
// still be paying.
func proRenewalOpenEndSql(alias string) string {
	return fmt.Sprintf(
		`CASE WHEN %[1]s.paid_end_time IS NULL THEN %[1]s.end_time ELSE LEAST(%[1]s.paid_end_time, %[1]s.end_time) END`,
		alias,
	)
}

// The networks the sweep looks at for a grant. Each has a supporter renewal
// window open at `now` (grace included) and no running cycle. It also holds no
// Pro grant whose period runs past now: a cycle's, or a legacy calendar
// grant's. Most networks are mid-cycle and are left out here, at no cost.
func proCycleGrantCandidates(ctx context.Context, now time.Time) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT renewal.network_id
				FROM subscription_renewal renewal
				WHERE
					renewal.subscription_type = $1 AND
					renewal.start_time <= $2 AND
					$2 < renewal.end_time AND
					NOT EXISTS (
						SELECT 1
						FROM pro_grant_cycle cycle
						WHERE
							cycle.network_id = renewal.network_id AND
							$2 < COALESCE(cycle.ended_time, cycle.cycle_end_time)
					) AND
					NOT EXISTS (
						SELECT 1
						FROM transfer_balance balance
						WHERE
							balance.network_id = renewal.network_id AND
							balance.pro AND
							balance.grant_kind = $3 AND
							balance.start_time <= $2 AND
							-- the grant's period, its end less ProGrantGrace,
							-- runs past now
							$4 < balance.end_time
					)
			`,
			SubscriptionTypeSupporter,
			now,
			GrantKindPro,
			now.Add(ProGrantGrace),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// A running cycle whose grant is still active while the network holds no open
// supporter renewal.
type proCycleClawback struct {
	networkId      server.Id
	cycleStartTime time.Time
	balanceId      server.Id
}

// The running cycles whose network has no supporter renewal open at `now` (see
// proRenewalOpenEndSql). The end paths (EndReconciledEntitlement*) end these with
// the period; this catches a renewal ended any other way. A cycle that runs out
// on its own (the last one of a period) has ended before its grant's one-day
// grace, so it is never here.
func proCycleClawbackCandidates(ctx context.Context, now time.Time) (clawbacks []proCycleClawback) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					cycle.network_id,
					cycle.cycle_start_time,
					cycle.balance_id
				FROM pro_grant_cycle cycle
				INNER JOIN transfer_balance balance ON
					balance.balance_id = cycle.balance_id
				WHERE
					cycle.ended_time IS NULL AND
					$1 < cycle.cycle_end_time AND
					$1 < balance.end_time AND
					NOT EXISTS (
						SELECT 1
						FROM subscription_renewal renewal
						WHERE
							renewal.network_id = cycle.network_id AND
							renewal.subscription_type = $2 AND
							renewal.start_time <= $1 AND
							$1 < `+proRenewalOpenEndSql("renewal")+`
					)
			`,
			now,
			SubscriptionTypeSupporter,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				clawback := proCycleClawback{}
				server.Raise(result.Scan(
					&clawback.networkId,
					&clawback.cycleStartTime,
					&clawback.balanceId,
				))
				clawbacks = append(clawbacks, clawback)
			}
		})
	})
	return
}

// Ends a clawed-back cycle's grant at `now` and marks the cycle ended there, so
// a later subscription starts a new chain. The grant is ended under
// transfer-balance ownership, like the end paths end a period's balance. ended
// is false when the state changed since the scan, or another writer owns the
// balance (a later sweep retries it).
func endProCycleGrant(ctx context.Context, clawback proCycleClawback, now time.Time) (ended bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		ended = false
		lockProGrantCycleInTx(tx, ctx, clawback.networkId)
		var stillDue bool
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM pro_grant_cycle cycle
					INNER JOIN transfer_balance balance ON
						balance.balance_id = cycle.balance_id
					WHERE
						cycle.network_id = $1 AND
						cycle.cycle_start_time = $2 AND
						cycle.balance_id = $3 AND
						cycle.ended_time IS NULL AND
						$4 < cycle.cycle_end_time AND
						$4 < balance.end_time
				) AND NOT EXISTS (
					SELECT 1
					FROM subscription_renewal renewal
					WHERE
						renewal.network_id = $1 AND
						renewal.subscription_type = $5 AND
						renewal.start_time <= $4 AND
						$4 < `+proRenewalOpenEndSql("renewal")+`
				)
			`,
			clawback.networkId,
			clawback.cycleStartTime,
			clawback.balanceId,
			now,
			SubscriptionTypeSupporter,
		).Scan(&stillDue))
		if !stillDue {
			return
		}
		admitted, err := tryTransferBalanceOwnershipInTx(ctx, tx, []server.Id{clawback.balanceId})
		server.Raise(err)
		if !admitted {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance
				SET end_time = $2
				WHERE balance_id = $1 AND $2 < end_time
			`,
			clawback.balanceId,
			now,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE pro_grant_cycle
				SET ended_time = $3
				WHERE network_id = $1 AND cycle_start_time = $2 AND ended_time IS NULL
			`,
			clawback.networkId,
			clawback.cycleStartTime,
			now,
		))
		ended = true
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

// The sweep's grant for one network: under the network's lifecycle lock, in a
// ReadCommitted tx of its own, the cycle that is due at `now` if it is not yet
// granted, then the Pro cache refresh once that commits. granted is false when
// nothing was due, the cycle was already recorded, or the network is gone.
func grantProCycleForNetwork(ctx context.Context, networkId server.Id, now time.Time) (granted bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		granted = false
		if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
			// deleted since the scan
			return
		}
		granted = grantProCycleInTx(tx, ctx, networkId, now)
	}, server.TxReadCommitted)
	if granted {
		UpdateProNetwork(ctx, networkId)
	}
	return
}

// GrantProCycleForNetwork is the hourly sweep's grant for one network, now
// (grantProCycleForNetwork): for an operator who grants a network its due cycle
// without waiting for the sweep (bringyourctl pro cycle-grant). It writes
// exactly what the sweep would, once: the cycle is keyed by its start, so the
// sweep finds it granted, and a second call grants nothing.
func GrantProCycleForNetwork(ctx context.Context, networkId server.Id) (granted bool) {
	return grantProCycleForNetwork(ctx, networkId, server.NowUtc())
}

// ProCycleGrantPlan is what the sweep's grant would write for one network at
// a time, read without writing: the network's paid periods and chain head as
// the grant reads them, the cycle due, whether it carries a grant, and the
// grant's bytes and window.
type ProCycleGrantPlan struct {
	NetworkId server.Id
	Time      time.Time
	// the end of the chain so far; zero when the network has none
	Head    time.Time
	Periods []ProPaidPeriod
	// a cycle is due at Time
	Due   bool
	Cycle ProCycle
	// the due cycle carries a grant; false when the grant before it covers it
	CarriesGrant bool
	// the due cycle is already recorded (granted by an earlier run)
	Recorded bool
	// the grant a write would add: the plan's full data, from the cycle's
	// start to its end plus ProGrantGrace
	ByteCount         ByteCount
	GrantEndTime      time.Time
	SubsidyNetRevenue NanoCents
	// whether the network holds a Pro balance at Time, from the database
	Pro bool
}

// Whether a run of the sweep's grant at the plan's time would write a grant.
func (self *ProCycleGrantPlan) WouldGrant() bool {
	return self.Due && self.CarriesGrant && !self.Recorded && 0 < self.ByteCount
}

// PlanProCycleGrant reads the network's cycle state at `now` as the grant reads
// it, takes no lock and writes nothing. A grant that runs after it may still
// differ if a renewal or a grant lands in between.
func PlanProCycleGrant(ctx context.Context, networkId server.Id, now time.Time) *ProCycleGrantPlan {
	plan := &ProCycleGrantPlan{
		NetworkId: networkId,
		Time:      now,
		ByteCount: Pro().DataAmount(true),
	}
	server.Tx(ctx, func(tx server.PgTx) {
		state := readProCycleStateInTx(tx, ctx, networkId, now)
		plan.Head = state.head
		plan.Periods = state.periods
		plan.Cycle, plan.Due = NextProCycle(state.periods, state.head, now)
		if plan.Due {
			plan.CarriesGrant = proCycleCarriesGrant(state, plan.Cycle)
			plan.GrantEndTime = plan.Cycle.EndTime.Add(ProGrantGrace)
			plan.SubsidyNetRevenue = proCycleSubsidyNetRevenue(state.periods, plan.Cycle)
			server.Raise(tx.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1
						FROM pro_grant_cycle
						WHERE network_id = $1 AND cycle_start_time = $2
					)
				`,
				networkId,
				plan.Cycle.StartTime,
			).Scan(&plan.Recorded))
		}
		plan.Pro = isProNetworkAtWithConn(ctx, tx, networkId, now)
	}, server.TxReadCommitted)
	return plan
}

// ReadProPaidStateInTx is the network's paid periods as the cycle grant reads
// its renewals at now (a billing grace hold and an x402 month pay for no
// period), and whether it holds a Pro balance at now: what a manual Pro grant
// stacks after (bringyourctl upgrade-plan). It takes no lock and writes
// nothing, so it runs in a read-only transaction too.
func ReadProPaidStateInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) (periods []ProPaidPeriod, pro bool) {
	state := readProCycleStateInTx(tx, ctx, networkId, now)
	return state.periods, isProNetworkAtWithConn(ctx, tx, networkId, now)
}

// One recorded cycle of a network and its grant, as pro_grant_cycle and
// transfer_balance hold them.
type ProGrantCycleRecord struct {
	CycleStartTime time.Time
	CycleEndTime   time.Time
	EndedTime      *time.Time
	// nil when the cycle carries no grant
	BalanceId      *server.Id
	GrantStartTime time.Time
	GrantEndTime   time.Time
	ByteCount      ByteCount
	Pro            bool
}

// GetProGrantCycle reads the network's cycle that starts at cycleStartTime,
// with its grant; nil when no such cycle is recorded.
func GetProGrantCycle(ctx context.Context, networkId server.Id, cycleStartTime time.Time) (record *ProGrantCycleRecord) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					cycle.cycle_start_time,
					cycle.cycle_end_time,
					cycle.ended_time,
					cycle.balance_id,
					COALESCE(balance.start_time, cycle.cycle_start_time),
					COALESCE(balance.end_time, cycle.cycle_start_time),
					COALESCE(balance.start_balance_byte_count, 0),
					COALESCE(balance.pro, false)
				FROM pro_grant_cycle cycle
				LEFT JOIN transfer_balance balance ON balance.balance_id = cycle.balance_id
				WHERE cycle.network_id = $1 AND cycle.cycle_start_time = $2
			`,
			networkId,
			cycleStartTime,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				record = &ProGrantCycleRecord{}
				server.Raise(result.Scan(
					&record.CycleStartTime,
					&record.CycleEndTime,
					&record.EndedTime,
					&record.BalanceId,
					&record.GrantStartTime,
					&record.GrantEndTime,
					&record.ByteCount,
					&record.Pro,
				))
			}
		})
	})
	return
}

// GrantDueProCycles is the hourly sweep: it grants every network the cycle that
// is due now and that no renewal path granted. This covers the monthly cycles
// inside a yearly period, a renewal recorded by a path that did not grant (an
// old binary in a rollout, a late webhook caught by a reconciler or poll), and
// a grant skipped for want of pro.yml. Then it claws back the running cycles
// whose period was ended early. It returns the networks granted and those
// clawed back, whose Pro cache it has refreshed.
func GrantDueProCycles(ctx context.Context) (grantedNetworkIds []server.Id, endedNetworkIds []server.Id) {
	return grantDueProCycles(ctx, server.NowUtc())
}

// GrantDueProCycles at a given time, for tests that walk networks through their
// cycles.
func Testing_GrantDueProCycles(ctx context.Context, now time.Time) (grantedNetworkIds []server.Id, endedNetworkIds []server.Id) {
	return grantDueProCycles(ctx, now)
}

func grantDueProCycles(ctx context.Context, now time.Time) (grantedNetworkIds []server.Id, endedNetworkIds []server.Id) {
	grantedNetworkIds = []server.Id{}
	endedNetworkIds = []server.Id{}
	for _, networkId := range proCycleGrantCandidates(ctx, now) {
		if grantProCycleForNetwork(ctx, networkId, now) {
			grantedNetworkIds = append(grantedNetworkIds, networkId)
		}
	}
	for _, clawback := range proCycleClawbackCandidates(ctx, now) {
		if endProCycleGrant(ctx, clawback, now) {
			UpdateProNetwork(ctx, clawback.networkId)
			endedNetworkIds = append(endedNetworkIds, clawback.networkId)
		}
	}
	return
}
