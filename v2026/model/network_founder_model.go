package model

// ----- Pro (Founder) (owner, 2026-11-24) -----
//
// The networks that were Pro customers when the new hosted proxy limits went
// live keep the Pro limit of that day, 1000 active hosted proxies, under the
// plan name "Pro (Founder)". New Pro gets 20 (network_client_proxy_limit.go).
// Store product names stay "Pro".
//
// One network_founder row per Founder. Two writers add rows: the cutoff
// migration (server network_founder_schema.go, which defines who qualified),
// and the owner's grant (owner, 2026-12-17: "just add the buyers who asked to
// the founders plan"; `bringyourctl network founder --grant`), which adds an
// active row, basis owner_grant, for a Pro buyer the cutoff left out
// (AddNetworkFounderGrantInTx). Neither replaces a row. This file reads a row
// and moves it between its states:
//   - active: a Founder. A Founder holds Pro (Founder) whenever it is Pro. A
//     Founder without Pro keeps its row for LapseGrace after its last Pro
//     ended ("Back within 30 days", on any store or payment method); Pro again
//     inside it changes nothing, and after it the row is lost.
//   - pending_trial: in a free trial at the cutoff. Its network becomes a
//     Founder once its first paid period after the trial's start begins, in
//     any store or payment method. Until TrialConversionGrace after the free
//     period's end it may still do so: the stores retry a trial's failed first
//     charge for weeks. After that the row is lost.
//   - lost: never a Founder again; the network is new Pro when it pays.
//
// Every reader decides from the row and the network's renewals and balances
// at the time it reads (networkFounderNow), so a converted trial or a Founder
// back within its grace holds Pro (Founder) at once, before the sweep writes
// it. The hourly sweep (SweepNetworkFounders) only records what reads already
// decide: a conversion, the start and end of a lapse, and a lost row. A pending
// row stays pending until the first sweep after its deadline, so a conversion
// the stores land within a sweep interval of it still counts.
//
// Team (sidecar DESIGN.md §20) is not built here. Its hosted proxy cap is 20
// per active seat, pooled per network, once the tier lookup (NetworkTierOf)
// and the active-seat count exist; it belongs beside this cap in
// proxyClientLimitFor.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// A row's states (server network_founder_schema.go).
const (
	NetworkFounderStateActive       = "active"
	NetworkFounderStatePendingTrial = "pending_trial"
	NetworkFounderStateLost         = "lost"
)

// Why a row is a Founder, or would be once its trial converts.
const (
	NetworkFounderBasisPaid           = "paid"
	NetworkFounderBasisTrialConverted = "trial_converted"
	// the owner's grant to a Pro buyer the cutoff left out
	// (AddNetworkFounderGrantInTx)
	NetworkFounderBasisOwnerGrant = "owner_grant"
)

// NetworkFounderGrantProxyLimit is the cap an owner grant keeps: the Founders'
// cap, the Pro cap at the cutoff, which the cutoff writes into every row.
const NetworkFounderGrantProxyLimit = 1000

// Why a row was lost.
const (
	NetworkFounderLostTrialNotConverted = "trial_not_converted"
	NetworkFounderLostLapsed            = "lapsed"
)

// The plan names the api (plan_label), the server's emails and sales notices,
// and the tools show. The wire plan value stays SubscriptionTypeSupporter.
const (
	PlanLabelFree       = "Free"
	PlanLabelPro        = "Pro"
	PlanLabelProFounder = "Pro (Founder)"
)

// PlanLabel names a network's plan from whether it is Pro and holds Pro
// (Founder).
func PlanLabel(isPro bool, founder bool) string {
	switch {
	case !isPro:
		return PlanLabelFree
	case founder:
		return PlanLabelProFounder
	default:
		return PlanLabelPro
	}
}

type NetworkFounderSettings struct {
	// How long a Founder may be without Pro and stay a Founder, from the end
	// of its last Pro balance: Pro again within it, on any store or payment
	// method, changes nothing (owner, 2026-11-24: "Back within 30 days").
	// Zero or less: a Founder is lost once its Pro ends.
	LapseGrace time.Duration
	// How long after a pending trial's free period ends its network may start
	// its first paid period and become a Founder. The App Store's billing
	// retry, Play's account hold and Stripe's retries land a failed first
	// charge weeks late, and it is the owner's 30 days of a lapse. Zero or
	// less: the free period's end.
	TrialConversionGrace time.Duration
	// How often the taskworker sweeps the rows (controller.SweepNetworkFounders).
	SweepInterval time.Duration
}

func DefaultNetworkFounderSettings() *NetworkFounderSettings {
	return &NetworkFounderSettings{
		LapseGrace:           30 * 24 * time.Hour,
		TrialConversionGrace: 30 * 24 * time.Hour,
		SweepInterval:        1 * time.Hour,
	}
}

// One network_founder row.
type NetworkFounder struct {
	NetworkId server.Id `json:"network_id"`
	State     string    `json:"state"`
	Basis     string    `json:"basis"`
	// the hosted proxy cap the Founder keeps: the Pro cap at the cutoff
	ProxyLimit int       `json:"proxy_limit"`
	CutoffTime time.Time `json:"cutoff_time"`
	// the trial at the cutoff of a row that was pending: its store, its
	// reference (the Play purchase token, the Stripe invoice, the App Store
	// transaction), its start and its free period's end
	TrialMarket    string     `json:"trial_market,omitempty"`
	TrialReference string     `json:"trial_reference,omitempty"`
	TrialStartTime *time.Time `json:"trial_start_time,omitempty"`
	TrialEndTime   *time.Time `json:"trial_end_time,omitempty"`
	// when the sweep recorded the trial's conversion
	ConvertTime *time.Time `json:"convert_time,omitempty"`
	// the end of the Founder's last Pro, while the sweep finds it without Pro
	LapseStartTime *time.Time `json:"lapse_start_time,omitempty"`
	LostTime       *time.Time `json:"lost_time,omitempty"`
	LostReason     string     `json:"lost_reason,omitempty"`
	CreateTime     time.Time  `json:"create_time"`
	UpdateTime     time.Time  `json:"update_time"`
}

// When a pending row's chance to convert ends.
func (self *NetworkFounder) trialDeadline(settings *NetworkFounderSettings) time.Time {
	trialEndTime := self.CutoffTime
	if self.TrialEndTime != nil {
		trialEndTime = *self.TrialEndTime
	}
	return trialEndTime.Add(max(settings.TrialConversionGrace, 0))
}

// When an active row without Pro since LapseStartTime is lost.
func (self *NetworkFounder) lapseDeadline(settings *NetworkFounderSettings) time.Time {
	return self.LapseStartTime.Add(max(settings.LapseGrace, 0))
}

// networkFounderNow decides whether the row's network holds Pro (Founder) at
// `now`, given whether it is Pro now. Pure: the two lookups run only when the
// row needs them, so a test passes fakes.
//   - trialConverted: whether the network started a paid period after its
//     trial (networkFounderTrialConvertedWithConn);
//   - proReturnTime: when the network was Pro again after `after`
//     (proReturnTimeWithConn).
//
// A network without Pro holds no Founder plan, whatever its row. An active row
// whose lapse the sweep recorded holds it when the network was Pro again by
// the lapse's deadline; past the deadline that takes a lookup, since the
// sweep clears the lapse only on its next run.
func networkFounderNow(
	row *NetworkFounder,
	isPro bool,
	now time.Time,
	settings *NetworkFounderSettings,
	trialConverted func() bool,
	proReturnTime func(after time.Time) (time.Time, bool),
) bool {
	if row == nil || !isPro {
		return false
	}
	switch row.State {
	case NetworkFounderStateActive:
		if row.LapseStartTime == nil {
			return true
		}
		deadline := row.lapseDeadline(settings)
		if !now.After(deadline) {
			return true
		}
		returnTime, ok := proReturnTime(*row.LapseStartTime)
		return ok && !returnTime.After(deadline)
	case NetworkFounderStatePendingTrial:
		return trialConverted()
	default:
		return false
	}
}

// The status of a network's row at the time it was read.
type NetworkFounderStatus struct {
	// the row; nil when the network has none
	Row *NetworkFounder
	// the network holds Pro (Founder) now
	Founder bool
	// the hosted proxy cap it keeps as a Founder; 0 when it holds none
	ProxyLimit int
}

const networkFounderColumnsSql = `
	network_id,
	state,
	basis,
	proxy_limit,
	cutoff_time,
	COALESCE(trial_market, ''),
	COALESCE(trial_reference, ''),
	trial_start_time,
	trial_end_time,
	convert_time,
	lapse_start_time,
	lost_time,
	COALESCE(lost_reason, ''),
	create_time,
	update_time
`

// The network's row on the caller's connection or tx; nil when it has none. A
// read in the sweep's tx locks the row.
func readNetworkFounderWithConn(ctx context.Context, query server.PgCanQuery, networkId server.Id, forUpdate bool) (row *NetworkFounder) {
	lock := ""
	if forUpdate {
		lock = "FOR UPDATE"
	}
	result, err := query.Query(
		ctx,
		fmt.Sprintf(
			`SELECT %s FROM network_founder WHERE network_id = $1 %s`,
			networkFounderColumnsSql,
			lock,
		),
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			row = &NetworkFounder{}
			server.Raise(result.Scan(
				&row.NetworkId,
				&row.State,
				&row.Basis,
				&row.ProxyLimit,
				&row.CutoffTime,
				&row.TrialMarket,
				&row.TrialReference,
				&row.TrialStartTime,
				&row.TrialEndTime,
				&row.ConvertTime,
				&row.LapseStartTime,
				&row.LostTime,
				&row.LostReason,
				&row.CreateTime,
				&row.UpdateTime,
			))
		}
	})
	return
}

// The markets whose renewal rows with revenue are paid periods with no further
// test, as the cutoff reads them (the dashboard's paid class): the one-time
// crypto markets, gamma and x402. A manual row is a comp and a redeemed gift
// year is the giver's, so neither pays for the network. The App Store, Play
// and Stripe are tested in networkFounderPaidRenewalSql.
func networkFounderPlainPaidMarkets() []string {
	markets := append([]string{}, SubscriptionOneTimeCryptoMarkets...)
	return append(markets,
		SubscriptionMarketGamma,
		SubscriptionMarketX402,
	)
}

// The condition that a supporter renewal row (alias, joined to the App Store
// ledger as ledgerAlias) is a paid period: the cutoff's classes (server
// network_founder_schema.go), less its check of a Play window's previous
// expiry, which only tells the days Play adds after a charge from the charge.
// A trial, a hold, a sandbox purchase, a free promotion, a comp, a gift year
// and a period an end path cut short (a refund, a dispute, a revocation) are
// not.
func networkFounderPaidRenewalSql(alias string, ledgerAlias string) string {
	return fmt.Sprintf(
		`(
			0 < %[1]s.net_revenue_nano_cents AND
			NOT (%[1]s.paid_end_time IS NOT NULL AND %[1]s.end_time < %[1]s.paid_end_time) AND
			%[1]s.start_time < LEAST(COALESCE(%[1]s.paid_end_time, %[1]s.end_time), %[1]s.end_time) AND
			CASE %[1]s.market
				WHEN %[3]s THEN true
				WHEN %[4]s THEN COALESCE(0 < %[2]s.price_milliunits, 10000000 < %[1]s.net_revenue_nano_cents)
				WHEN %[5]s THEN %[1]s.start_time + interval '27 days' <= %[1]s.end_time - interval '24 hours'
				ELSE %[1]s.market IN (%[6]s)
			END
		)`,
		alias,
		ledgerAlias,
		subscriptionMetricsSqlList([]string{SubscriptionMarketStripe}),
		subscriptionMetricsSqlList([]string{SubscriptionMarketApple}),
		subscriptionMetricsSqlList([]string{SubscriptionMarketGoogle}),
		subscriptionMetricsSqlList(networkFounderPlainPaidMarkets()),
	)
}

// Built at init, so a market name that is not plain panics there and never on
// a read.
var networkFounderPaidRenewalConditionSql = networkFounderPaidRenewalSql("renewal", "ledger")

// Whether a pending row's network has started a paid period: a paid renewal
// that started at or after the trial's start and by `at`, whose window was
// still open after the cutoff. Any store counts. A Play purchase's charged
// window starts at the purchase's start, the trial's own; a Stripe invoice or
// an App Store renewal starts where the trial ends.
func networkFounderTrialConvertedWithConn(ctx context.Context, query server.PgCanQuery, row *NetworkFounder, at time.Time) (converted bool) {
	trialStartTime := row.CutoffTime
	if row.TrialStartTime != nil {
		trialStartTime = *row.TrialStartTime
	}
	result, err := query.Query(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal renewal
				LEFT JOIN apple_subscription_transaction ledger ON
					renewal.market = $5 AND
					ledger.transaction_id = renewal.transaction_id
				WHERE
					renewal.network_id = $1 AND
					renewal.subscription_type = $2 AND
					$3 <= renewal.start_time AND
					renewal.start_time <= $4 AND
					$6 < renewal.end_time AND
					`+networkFounderPaidRenewalConditionSql+`
			)
		`,
		row.NetworkId,
		SubscriptionTypeSupporter,
		trialStartTime,
		at,
		SubscriptionMarketApple,
		row.CutoffTime,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&converted))
		}
	})
	return
}

// The network's status at `now` on the caller's connection or tx, given
// whether it is Pro now (the caller has read it).
func networkFounderStatusWithConn(ctx context.Context, query server.PgCanQuery, networkId server.Id, isPro bool, now time.Time, settings *NetworkFounderSettings) NetworkFounderStatus {
	status := NetworkFounderStatus{}
	if !isPro {
		// no Founder plan without Pro; the row is read only to show it
		return status
	}
	status.Row = readNetworkFounderWithConn(ctx, query, networkId, false)
	status.Founder = networkFounderNow(
		status.Row,
		isPro,
		now,
		settings,
		func() bool {
			return networkFounderTrialConvertedWithConn(ctx, query, status.Row, now)
		},
		func(after time.Time) (time.Time, bool) {
			return proReturnTimeWithConn(ctx, query, networkId, after)
		},
	)
	if status.Founder {
		status.ProxyLimit = status.Row.ProxyLimit
	}
	return status
}

// networkFounderProxyLimitInTx is the hosted proxy cap the network keeps as a
// Founder, read in the caller's tx (the proxy create's): 0 when it does not
// hold Pro (Founder) now. The caller has read that it is Pro.
func networkFounderProxyLimitInTx(ctx context.Context, tx server.PgTx, networkId server.Id, isPro bool) int {
	return networkFounderStatusWithConn(ctx, tx, networkId, isPro, server.NowUtc(), DefaultNetworkFounderSettings()).ProxyLimit
}

// GetNetworkFounderStatus is the network's status now, on its own connection,
// given whether it is Pro now (IsProNetwork).
func GetNetworkFounderStatus(ctx context.Context, networkId server.Id, isPro bool) (status NetworkFounderStatus) {
	server.Db(ctx, func(conn server.PgConn) {
		status = networkFounderStatusWithConn(ctx, conn, networkId, isPro, server.NowUtc(), DefaultNetworkFounderSettings())
	})
	return
}

// IsNetworkFounder reports whether the network holds Pro (Founder) now, given
// whether it is Pro now.
func IsNetworkFounder(ctx context.Context, networkId server.Id, isPro bool) bool {
	if !isPro {
		return false
	}
	return GetNetworkFounderStatus(ctx, networkId, isPro).Founder
}

// GetNetworkFounder is the network's row, whatever its state; nil when it has
// none. For the tools.
func GetNetworkFounder(ctx context.Context, networkId server.Id) (row *NetworkFounder) {
	server.Db(ctx, func(conn server.PgConn) {
		row = readNetworkFounderWithConn(ctx, conn, networkId, false)
	})
	return
}

// HasNetworkFounderInTx reports whether the network is a Founder, Pro or not
// right now: its row is active. An email about the network's subscription
// names the plan it holds while Pro (a lapse inside the grace keeps it).
func HasNetworkFounderInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	row := readNetworkFounderWithConn(ctx, tx, networkId, false)
	return row != nil && row.State == NetworkFounderStateActive
}

// HasNetworkFounder is HasNetworkFounderInTx on its own connection.
func HasNetworkFounder(ctx context.Context, networkId server.Id) (founder bool) {
	server.Db(ctx, func(conn server.PgConn) {
		row := readNetworkFounderWithConn(ctx, conn, networkId, false)
		founder = row != nil && row.State == NetworkFounderStateActive
	})
	return
}

// NetworkPlanLabel names the network's plan now ("Free", "Pro" or "Pro
// (Founder)"), given whether it is Pro now.
func NetworkPlanLabel(ctx context.Context, networkId server.Id, isPro bool) string {
	return PlanLabel(isPro, IsNetworkFounder(ctx, networkId, isPro))
}

// ----- the sweep -----

// What one sweep changed.
type NetworkFounderSweepResult struct {
	// rows looked at: every row not lost
	Examined int `json:"examined"`
	// pending trials whose network started a paid period
	Converted int `json:"converted"`
	// pending trials past their deadline without one
	TrialsLost int `json:"trials_lost"`
	// Founders found without Pro, their lapse recorded
	LapsesStarted int `json:"lapses_started"`
	// Founders Pro again within their grace
	LapsesEnded int `json:"lapses_ended"`
	// Founders without Pro for longer than their grace
	LapsedLost int `json:"lapsed_lost"`
}

// The rows a sweep looks at: every one not lost, at most a few thousand ever
// (the cutoff adds them, and the owner's grant a handful more).
func networkFounderSweepNetworkIds(ctx context.Context) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_id FROM network_founder WHERE state <> $1 ORDER BY network_id`,
			NetworkFounderStateLost,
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

// What the sweep does to one row.
type networkFounderSweepChange string

const (
	networkFounderSweepNone       networkFounderSweepChange = ""
	networkFounderSweepConvert    networkFounderSweepChange = "convert"
	networkFounderSweepTrialLost  networkFounderSweepChange = "trial_lost"
	networkFounderSweepLapseStart networkFounderSweepChange = "lapse_start"
	networkFounderSweepLapseMove  networkFounderSweepChange = "lapse_move"
	networkFounderSweepLapseEnd   networkFounderSweepChange = "lapse_end"
	networkFounderSweepLapsedLost networkFounderSweepChange = "lapsed_lost"
)

// The facts the sweep decides a row from, read at the sweep's `now`.
type networkFounderSweepFacts struct {
	// the network holds Pro at now
	pro bool
	// a pending row's network started a paid period
	trialConverted bool
	// the end of the network's last Pro at or before now; ok false when none
	lastProEnd   time.Time
	lastProEndOk bool
	// when the network was Pro again after the recorded lapse; ok false when
	// it was not
	returnTime   time.Time
	returnTimeOk bool
}

// networkFounderSweepDecide is the change the sweep makes to a row at `now`,
// with the lapse start or the lost time it writes. Pure.
func networkFounderSweepDecide(row *NetworkFounder, facts networkFounderSweepFacts, now time.Time, settings *NetworkFounderSettings) (change networkFounderSweepChange, at time.Time) {
	switch row.State {
	case NetworkFounderStatePendingTrial:
		if facts.trialConverted {
			return networkFounderSweepConvert, now
		}
		if deadline := row.trialDeadline(settings); now.After(deadline) {
			return networkFounderSweepTrialLost, deadline
		}
		return networkFounderSweepNone, time.Time{}
	case NetworkFounderStateActive:
		if facts.pro {
			if row.LapseStartTime == nil {
				return networkFounderSweepNone, time.Time{}
			}
			deadline := row.lapseDeadline(settings)
			if !now.After(deadline) || (facts.returnTimeOk && !facts.returnTime.After(deadline)) {
				return networkFounderSweepLapseEnd, time.Time{}
			}
			return networkFounderSweepLapsedLost, deadline
		}
		// without Pro: the lapse started when its last Pro ended. A Founder
		// that never held a Pro balance (none should) lapses from now.
		lapseStartTime := now
		if facts.lastProEndOk {
			lapseStartTime = facts.lastProEnd
		}
		lapsed := *row
		lapsed.LapseStartTime = &lapseStartTime
		if deadline := lapsed.lapseDeadline(settings); now.After(deadline) {
			return networkFounderSweepLapsedLost, deadline
		}
		switch {
		case row.LapseStartTime == nil:
			return networkFounderSweepLapseStart, lapseStartTime
		case !row.LapseStartTime.Equal(lapseStartTime):
			// an end path cut the last Pro short, or a credit moved it
			return networkFounderSweepLapseMove, lapseStartTime
		default:
			return networkFounderSweepNone, time.Time{}
		}
	default:
		return networkFounderSweepNone, time.Time{}
	}
}

// Sweeps one row in its own tx, the row locked, and returns the change made.
func sweepNetworkFounder(ctx context.Context, networkId server.Id, now time.Time, settings *NetworkFounderSettings) (change networkFounderSweepChange) {
	server.Tx(ctx, func(tx server.PgTx) {
		change = networkFounderSweepNone
		row := readNetworkFounderWithConn(ctx, tx, networkId, true)
		if row == nil || row.State == NetworkFounderStateLost {
			return
		}
		facts := networkFounderSweepFacts{}
		switch row.State {
		case NetworkFounderStatePendingTrial:
			facts.trialConverted = networkFounderTrialConvertedWithConn(ctx, tx, row, now)
		case NetworkFounderStateActive:
			facts.pro = isProNetworkAtWithConn(ctx, tx, networkId, now)
			if facts.pro {
				if row.LapseStartTime != nil {
					facts.returnTime, facts.returnTimeOk = proReturnTimeWithConn(ctx, tx, networkId, *row.LapseStartTime)
				}
			} else {
				facts.lastProEnd, facts.lastProEndOk = lastProEndWithConn(ctx, tx, networkId, now)
			}
		}
		var at time.Time
		change, at = networkFounderSweepDecide(row, facts, now, settings)
		switch change {
		case networkFounderSweepConvert:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_founder
					SET state = $2, basis = $3, convert_time = $4, update_time = $4
					WHERE network_id = $1
				`,
				networkId,
				NetworkFounderStateActive,
				NetworkFounderBasisTrialConverted,
				at,
			))
		case networkFounderSweepTrialLost, networkFounderSweepLapsedLost:
			reason := NetworkFounderLostLapsed
			if change == networkFounderSweepTrialLost {
				reason = NetworkFounderLostTrialNotConverted
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_founder
					SET state = $2, lost_time = $3, lost_reason = $4, update_time = $5
					WHERE network_id = $1
				`,
				networkId,
				NetworkFounderStateLost,
				at,
				reason,
				now,
			))
		case networkFounderSweepLapseStart, networkFounderSweepLapseMove:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_founder
					SET lapse_start_time = $2, update_time = $3
					WHERE network_id = $1
				`,
				networkId,
				at,
				now,
			))
		case networkFounderSweepLapseEnd:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_founder
					SET lapse_start_time = NULL, update_time = $2
					WHERE network_id = $1
				`,
				networkId,
				now,
			))
		}
	}, server.TxReadCommitted)
	return
}

// SweepNetworkFounders records, for every row not lost, what reads already
// decide (networkFounderNow): a pending trial's conversion, a Founder's lapse
// and its end, and a row lost to its deadline. One short tx per row. A row
// whose sweep fails is logged and left for the next sweep.
func SweepNetworkFounders(ctx context.Context) NetworkFounderSweepResult {
	return sweepNetworkFounders(ctx, server.NowUtc(), DefaultNetworkFounderSettings())
}

// SweepNetworkFounders at a given time, for tests that walk rows through
// their states.
func Testing_SweepNetworkFounders(ctx context.Context, now time.Time) NetworkFounderSweepResult {
	return sweepNetworkFounders(ctx, now, DefaultNetworkFounderSettings())
}

func sweepNetworkFounders(ctx context.Context, now time.Time, settings *NetworkFounderSettings) (sweepResult NetworkFounderSweepResult) {
	for _, networkId := range networkFounderSweepNetworkIds(ctx) {
		if ctx.Err() != nil {
			return
		}
		sweepResult.Examined += 1
		change := networkFounderSweepNone
		server.HandleError(func() {
			change = sweepNetworkFounder(ctx, networkId, now, settings)
		}, func(err error) {
			glog.Warningf("[founder]sweep of %s failed; the next sweep retries it: %s\n", networkId, err)
		})
		switch change {
		case networkFounderSweepConvert:
			sweepResult.Converted += 1
		case networkFounderSweepTrialLost:
			sweepResult.TrialsLost += 1
		case networkFounderSweepLapseStart:
			sweepResult.LapsesStarted += 1
		case networkFounderSweepLapseEnd:
			sweepResult.LapsesEnded += 1
		case networkFounderSweepLapsedLost:
			sweepResult.LapsedLost += 1
		}
	}
	return
}

// ----- the owner's grant -----

// ErrNetworkFounderRowExists: the grant never replaces a row, whatever its
// state; a lost row never comes back.
var ErrNetworkFounderRowExists = errors.New("the network already has a Pro (Founder) row; nothing was written")

// The market of a paid period that a redeemed code bought
// (NetworkFounderGrantFacts).
const NetworkFounderGrantMarketCode = "code"

// One paid Pro period of a network: the evidence the grant takes that the
// network bought Pro. A paid renewal (networkFounderPaidRenewalSql), or the Pro
// balance of a paid code the network redeemed (market
// NetworkFounderGrantMarketCode).
type NetworkFounderPaidPeriod struct {
	Market    string
	StartTime time.Time
	// the end of what was paid for, before any grace
	EndTime time.Time
}

// What the owner's grant decides from, read in the caller's tx at one time.
type NetworkFounderGrantFacts struct {
	// the network's row, whatever its state; nil when it has none
	Row *NetworkFounder
	// the network holds Pro at the read
	Pro bool
	// the network's paid Pro periods that started by the read, oldest first:
	// a Stripe invoice that charged, an App Store transaction with a price, a
	// Play window that charged, a crypto, Gamma or x402 payment, as the cutoff
	// counts them; and a redeemed code that was sold (owner, 2026-12-17: "Yes,
	// codes count"): a data code with revenue, not cancelled, whose balance on
	// the network is Pro. That is the lifetime-deal code, redeemed before data
	// codes became data only (July 2026), whose balance kept pro = true for its
	// whole window. A trial, a hold, a comp, a gift year, a refunded period, a
	// free code and a data code that grants no Pro are not.
	PaidPeriods []*NetworkFounderPaidPeriod
}

// ReadNetworkFounderGrantFactsInTx reads what the grant decides from at `now`,
// in the caller's tx. With forUpdate the network's row, when it has one, is
// locked.
func ReadNetworkFounderGrantFactsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time, forUpdate bool) *NetworkFounderGrantFacts {
	facts := &NetworkFounderGrantFacts{
		Row:         readNetworkFounderWithConn(ctx, tx, networkId, forUpdate),
		Pro:         isProNetworkAtWithConn(ctx, tx, networkId, now),
		PaidPeriods: []*NetworkFounderPaidPeriod{},
	}
	// A code and its balance name the same network: the redeem writes both,
	// and a move (balance move-redeemed) moves both.
	result, err := tx.Query(
		ctx,
		`
			SELECT market, start_time, end_time
			FROM (
				SELECT
					renewal.market AS market,
					renewal.start_time AS start_time,
					LEAST(COALESCE(renewal.paid_end_time, renewal.end_time), renewal.end_time) AS end_time
				FROM subscription_renewal renewal
				LEFT JOIN apple_subscription_transaction ledger ON
					renewal.market = $3 AND
					ledger.transaction_id = renewal.transaction_id
				WHERE
					renewal.network_id = $1 AND
					renewal.subscription_type = $2 AND
					renewal.start_time <= $4 AND
					`+networkFounderPaidRenewalConditionSql+`

				UNION ALL

				SELECT
					$5::varchar AS market,
					balance.start_time AS start_time,
					balance.end_time AS end_time
				FROM transfer_balance_code code
				INNER JOIN transfer_balance balance ON
					balance.balance_id = code.redeem_balance_id
				WHERE
					code.network_id = $1 AND
					code.kind = $6 AND
					code.cancel_time IS NULL AND
					0 < code.net_revenue_nano_cents AND
					balance.network_id = $1 AND
					balance.pro AND
					balance.start_time <= $4 AND
					balance.start_time < balance.end_time
			) paid
			ORDER BY start_time, end_time, market
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		now,
		NetworkFounderGrantMarketCode,
		BalanceCodeKindData,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			period := &NetworkFounderPaidPeriod{}
			server.Raise(result.Scan(&period.Market, &period.StartTime, &period.EndTime))
			facts.PaidPeriods = append(facts.PaidPeriods, period)
		}
	})
	return facts
}

// AddNetworkFounderGrantInTx writes the owner's grant: an active row, basis
// owner_grant, with the Founders' cap and the cutoff's time, so the network
// holds Pro (Founder) whenever it is Pro and follows a Founder's lapse rules.
// It never replaces a row (ErrNetworkFounderRowExists). The caller has read
// that the network is a Pro buyer (ReadNetworkFounderGrantFactsInTx).
func AddNetworkFounderGrantInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) (*NetworkFounder, error) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_founder (
				network_id,
				state,
				basis,
				proxy_limit,
				cutoff_time,
				create_time,
				update_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $6)
			ON CONFLICT (network_id) DO NOTHING
		`,
		networkId,
		NetworkFounderStateActive,
		NetworkFounderBasisOwnerGrant,
		NetworkFounderGrantProxyLimit,
		server.NetworkFounderCutoffTime(),
		now,
	))
	if tag.RowsAffected() != 1 {
		return nil, ErrNetworkFounderRowExists
	}
	return readNetworkFounderWithConn(ctx, tx, networkId, false), nil
}

// ----- for the tools -----

// FormatNetworkFounder is a row and what it means now, on one line per fact,
// for bringyourctl and support: the plan label, the state and why, the cap it
// keeps, and its trial, lapse and loss when it has them.
func FormatNetworkFounder(row *NetworkFounder, status NetworkFounderStatus, isPro bool, settings *NetworkFounderSettings) string {
	lines := []string{
		fmt.Sprintf("plan: %s", PlanLabel(isPro, status.Founder)),
	}
	if row == nil {
		lines = append(lines, "founder: none (the network was neither paying nor in a trial at the cutoff, and holds no owner grant)")
		return strings.Join(lines, "\n")
	}
	formatTime := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	lines = append(lines,
		fmt.Sprintf("founder state: %s (basis %s)", row.State, row.Basis),
		fmt.Sprintf("founder proxy limit: %d", row.ProxyLimit),
		fmt.Sprintf("cutoff: %s", formatTime(&row.CutoffTime)),
	)
	if row.TrialMarket != "" || row.TrialEndTime != nil {
		lines = append(lines, fmt.Sprintf(
			"trial at the cutoff: %s, %s to %s, converts by %s",
			row.TrialMarket,
			formatTime(row.TrialStartTime),
			formatTime(row.TrialEndTime),
			row.trialDeadline(settings).UTC().Format(time.RFC3339),
		))
	}
	if row.ConvertTime != nil {
		lines = append(lines, fmt.Sprintf("converted: %s", formatTime(row.ConvertTime)))
	}
	if row.LapseStartTime != nil {
		lines = append(lines, fmt.Sprintf(
			"without Pro since %s; Pro again by %s keeps Founder",
			formatTime(row.LapseStartTime),
			row.lapseDeadline(settings).UTC().Format(time.RFC3339),
		))
	}
	if row.LostTime != nil {
		lines = append(lines, fmt.Sprintf("lost: %s (%s)", formatTime(row.LostTime), row.LostReason))
	}
	return strings.Join(lines, "\n")
}
