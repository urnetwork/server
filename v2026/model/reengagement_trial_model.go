package model

// The reads behind stream T, the trial stream (server/reengagement/trial.go):
// the free trials the daily scan opens episodes for, and the network's trial
// window when its T1 step runs. A trial is classified the way the
// subscription metrics classify one (subscription_metrics_revenue_model.go);
// reengagement.TrialWindowEnd mirrors this SQL in Go for the pure tests.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
)

// reengagementTrialWindowSql is whether the subscription_renewal row `r`, with
// its App Store ledger row `ledger` (LEFT JOINed on the transaction id), is a
// free trial window:
//   - Stripe: a $0 window whose paid period ends within 27 days of its start;
//   - App Store: a ledger price of 0 on a window with (marker) revenue whose
//     expiry, its end less the day of slack, is within 27 days of its start;
//   - Google Play: a window with revenue whose expiry is 2 to 27 days after
//     its start (the trial and the days Play adds before its first charge).
func reengagementTrialWindowSql(r string, ledger string) string {
	return fmt.Sprintf(`(
		(%[1]s.market = 'stripe' AND %[1]s.net_revenue_nano_cents = 0 AND (%[3]s) < %[1]s.start_time + interval '27 days') OR
		(%[1]s.market = 'apple' AND %[2]s.price_milliunits = 0 AND 0 < %[1]s.net_revenue_nano_cents AND %[1]s.end_time - interval '24 hours' < %[1]s.start_time + interval '27 days') OR
		(%[1]s.market = 'google' AND 0 < %[1]s.net_revenue_nano_cents AND %[1]s.start_time + interval '2 days' <= %[1]s.end_time - interval '24 hours' AND %[1]s.end_time - interval '24 hours' < %[1]s.start_time + interval '27 days')
	)`, r, ledger, subscriptionMetricsPaidEndSql(r))
}

// reengagementTrialEndSql is when the free period of the trial window `r`
// ends: a Stripe window's paid period end; the expiry of an App Store window;
// on Google Play the latest expiry of the purchase's trial windows (the
// trial and the days Play adds are one trial).
func reengagementTrialEndSql(r string) string {
	return fmt.Sprintf(`CASE
		WHEN %[1]s.market = 'stripe' THEN %[2]s
		WHEN %[1]s.market = 'google' THEN COALESCE((
			SELECT max(added.end_time - interval '24 hours')
			FROM subscription_renewal added
			WHERE added.network_id = %[1]s.network_id
				AND added.subscription_type = 'supporter'
				AND added.market = 'google'
				AND added.purchase_token = %[1]s.purchase_token
				AND 0 < added.net_revenue_nano_cents
				AND %[1]s.start_time <= added.start_time
				AND added.end_time - interval '24 hours' < %[1]s.start_time + interval '27 days'
		), %[1]s.end_time - interval '24 hours')
		ELSE %[1]s.end_time - interval '24 hours'
	END`, r, subscriptionMetricsPaidEndSql(r))
}

// ReengagementTrialStart is a network's first free Pro trial as the scan finds it.
type ReengagementTrialStart struct {
	NetworkId server.Id
	StartTime time.Time
	Market    string
}

// reengagementTrialWindowMaxEnd bounds how long after a trial's start its
// window can end: a Stripe trial window carries the 30-day grace after its 14
// free days, the stores' a day of slack after at most 27. The scan reads the
// supporter windows by end time (subscription_renewal_supporter_window), so
// this keeps that read to the windows ending in a two-month range.
const reengagementTrialWindowMaxEnd = 60 * 24 * time.Hour

// ListTrialStartsForReengagement are the networks whose first free Pro trial
// started in [startedFrom, startedTo), mailable now (an email login, product
// updates on, no marketing suppression, no open episode), that never had a
// trial episode: the trial window's start is the network's first supporter
// window on any market, and neither its re-engagement row nor its sent mail
// shows stream T. Oldest start first, at most `limit`.
func ListTrialStartsForReengagement(ctx context.Context, startedFrom time.Time, startedTo time.Time, limit int) (trials []*ReengagementTrialStart) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT candidate.network_id, candidate.start_time, candidate.market
				FROM (
					SELECT DISTINCT ON (r.network_id) r.network_id, r.start_time, r.market
					FROM subscription_renewal r
					LEFT JOIN apple_subscription_transaction ledger
						ON r.market = 'apple' AND ledger.transaction_id = r.transaction_id
					WHERE
						r.subscription_type = 'supporter' AND
						$1 <= r.end_time AND r.end_time < $2::timestamp + $5::bigint * interval '1 second' AND
						$1 <= r.start_time AND r.start_time < $2 AND
						`+reengagementTrialWindowSql("r", "ledger")+`
					ORDER BY r.network_id, r.start_time
				) candidate
				WHERE
					NOT EXISTS (
						SELECT 1 FROM subscription_renewal earlier
						WHERE
							earlier.network_id = candidate.network_id AND
							earlier.subscription_type = 'supporter' AND
							earlier.start_time < candidate.start_time
					) AND
					NOT EXISTS (
						SELECT 1 FROM network_reengagement trial
						WHERE trial.network_id = candidate.network_id AND trial.stream = $3
					) AND
					NOT EXISTS (
						SELECT 1 FROM network_reengagement_email sent
						WHERE sent.network_id = candidate.network_id AND sent.step = $6
					) AND
					`+reengagementLoginMailableFilter+`
				ORDER BY candidate.start_time, candidate.network_id
				LIMIT $4
			`,
			startedFrom,
			startedTo,
			reengagement.StreamTrial,
			limit,
			int64(reengagementTrialWindowMaxEnd/time.Second),
			reengagement.StepT1,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				t := &ReengagementTrialStart{}
				server.Raise(result.Scan(&t.NetworkId, &t.StartTime, &t.Market))
				trials = append(trials, t)
			}
		})
	})
	return
}

// ReengagementTrialWindow is a network's trial as its T1 step reads it.
type ReengagementTrialWindow struct {
	StartTime time.Time
	EndTime   time.Time
	Market    string
	// a paid supporter window started at or after the trial's start: revenue,
	// at least 21 days long, and not a trial window itself
	Paid bool
}

// GetReengagementTrialWindow is the network's first trial window that started
// at or after `startedFrom`, or nil.
func GetReengagementTrialWindow(ctx context.Context, networkId server.Id, startedFrom time.Time) (window *ReengagementTrialWindow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					r.start_time,
					`+reengagementTrialEndSql("r")+`,
					r.market,
					EXISTS (
						SELECT 1
						FROM subscription_renewal p
						LEFT JOIN apple_subscription_transaction paid_ledger
							ON p.market = 'apple' AND paid_ledger.transaction_id = p.transaction_id
						WHERE
							p.network_id = r.network_id AND
							p.subscription_type = 'supporter' AND
							r.start_time <= p.start_time AND
							0 < p.net_revenue_nano_cents AND
							interval '21 days' <= p.end_time - p.start_time AND
							NOT COALESCE(`+reengagementTrialWindowSql("p", "paid_ledger")+`, false)
					)
				FROM subscription_renewal r
				LEFT JOIN apple_subscription_transaction ledger
					ON r.market = 'apple' AND ledger.transaction_id = r.transaction_id
				WHERE
					r.network_id = $1 AND
					r.subscription_type = 'supporter' AND
					$2 <= r.start_time AND
					`+reengagementTrialWindowSql("r", "ledger")+`
				ORDER BY r.start_time
				LIMIT 1
			`,
			networkId,
			startedFrom,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				window = &ReengagementTrialWindow{}
				server.Raise(result.Scan(&window.StartTime, &window.EndTime, &window.Market, &window.Paid))
			}
		})
	})
	return
}
