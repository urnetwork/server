package server

import (
	"strings"
	"time"
)

// Pro (Founder) (owner, 2026-11-24; model/network_founder_model.go): the
// networks that were Pro customers when the new hosted proxy limits went live
// keep the Pro limit of that day, 1000 active hosted proxies, under the plan
// name "Pro (Founder)". New Pro gets 20.
//
// Two migrations in db_migrations.go: the table, then the cutoff that fills
// it. The cutoff is NetworkFounderCutoffTime, 2026-12-06 00:00 UTC (owner,
// 2026-11-25 "Dec 1 cutoff", moved on 2026-11-29, "Move cutoff to 12-03", and
// on 2026-12-03, "Move the cutoff to 12-06"): the migration reads the renewals
// as of that time whenever it runs, and refuses to run before it
// (networkFounderCutoffGuardSqlTemplate). It writes the rows of everyone who
// qualified. After it, the only other writer of new rows is the owner's grant
// (owner, 2026-12-17: "just add the buyers who asked to the founders plan";
// `bringyourctl network founder --grant`, model.AddNetworkFounderGrantInTx): an
// active row, basis owner_grant, with the same cap and cutoff_time, for a
// network that bought Pro (a store or crypto purchase, or a redeemed paid code
// whose balance is Pro) and holds it and has no row. Neither replaces a row.
// The model moves a row between its states:
//   - active: a Founder (basis paid). It paid for Pro inside the 30 days
//     before the cutoff: a paid period covers the cutoff, or ended in those 30
//     days, its lapse clock running from there ("Back within 30 days", which
//     the Founder emails promise to the payers they reach before the cutoff).
//     An owner grant's row (basis owner_grant) is active from its grant and
//     lapses as any Founder's.
//   - pending_trial: in a free App Store, Google Play or Stripe trial at the
//     cutoff, or in one whose free period ended in the 30 days before it
//     without a payment yet: the stores retry a trial's failed first charge for
//     weeks, and the emails promise the trials they reach a Founder plan once
//     the trial turns paid. It becomes active (basis trial_converted) when the
//     network's first paid period after the trial starts, in any store or
//     payment method, until 30 days after the free period's end.
//   - lost: the trial never paid, or a Founder was without Pro for longer than
//     the owner's 30 days. A lost row never comes back.
//
// "Paying" is a real paid period, never a trial, a hold, a comp or a grant:
// the subscription dashboard's own classes (model/subscription_metrics_revenue_model.go
// subscriptionMetricsRevenueRowsSql, kind paid), as the Founder emails' audience
// reads them. A renewal row is a paid period when it took money and no end path
// cut it short (a refund, a dispute, a revocation): a Stripe invoice that
// charged, an App Store transaction with a price (on a row older than the
// ledger's price, more revenue than the $0.01 marker), a Play window that
// charged (its expiry at least 27 days past the purchase's start and 20 days
// past the purchase's previous expiry; every Play row starts at the purchase's
// start, and the 14-day trial and the days Play adds are shorter), and a crypto,
// Gamma or x402 payment with revenue. A Play or App Store trial records revenue
// (the subsidy), so revenue alone never decides a store row. Left out: free
// trials, billing grace holds, App Store sandbox purchases and free
// promotions, invoices discounted to nothing, manual comps, redeemed gift
// years, and every Pro grant with no renewal (grants, cycle-only).
//
// A trial is the dashboard's trial class (subscriptionMetricsTrialQuery):
// Stripe's $0 invoice shorter than any paid period, the App Store's free
// transaction that short, and a Play window from the purchase's start to an
// expiry 2 to 27 days later. A Stripe $0 invoice that only the payment
// reconcile credited before the card check deployed
// (model.SubscriptionMetricsStripeTrialCardGate) is a payment sheet abandoned
// without a card, which can never convert, and is left out.
//
// The paid period of a row written before paid_end_time existed
// (db_pro_grant_cycle.go) is its end less the grace it was credited with, as
// model.legacyRenewalGrace reads it: a day in the stores and on manual rows,
// the 30-day manual-payment grace elsewhere when taking it off leaves a plan's
// length. Store billing grace holds have none.
//
// The cutoff fills the table only while it holds no row, so running it again
// never moves the cutoff or adds a network that paid later. It reads only the
// supporter renewals whose window ended at most 30 days before it (a few
// thousand rows), the App Store ledger and the Stripe reconcile's credits.
// A renewal that starts after the cutoff is never read, so a network that
// first pays between the cutoff and the migration's run is new Pro, and the
// run time decides nothing.

// NetworkFounderCutoffTime is the Pro (Founder) cutoff, 2026-12-06 00:00 UTC:
// the new hosted proxy limits go live with the first release after it (owner,
// 2026-12-03: "Move the cutoff to 12-06", from 12-03, which the Founder emails
// of 2026-11-29 name, and from 12-01 before that). The cutoff migration reads
// the renewals as of this time and writes it into every row's cutoff_time.
func NetworkFounderCutoffTime() time.Time {
	return networkFounderCutoffTime
}

var networkFounderCutoffTime = time.Date(2026, time.December, 6, 0, 0, 0, 0, time.UTC)

// The cutoff as a SQL timestamp literal, to the microsecond, without the
// fraction when it has none: timestamp '2026-12-06 00:00:00'.
func networkFounderTimestampSql(t time.Time) string {
	return "timestamp '" + t.UTC().Format("2006-01-02 15:04:05.999999") + "'"
}

// The guard, run first in the cutoff migration's transaction: before the
// cutoff, on a database that holds a supporter renewal, the migration fails
// and writes nothing, since an early fill would leave out every network that
// pays between it and the cutoff, and the cutoff fills the table only once.
// Applying the migrations again after the cutoff runs it. A database with no
// supporter renewal (a test database, a new installation, the schema audit's
// reconstruction) has no one to fill, so the migration list applies there at
// any time.
const networkFounderCutoffGuardSqlTemplate = `
		DO $network_founder_cutoff_guard$
		BEGIN
			IF now() AT TIME ZONE 'utc' < {cutoff_time} AND EXISTS (
				SELECT 1 FROM subscription_renewal WHERE subscription_type = 'supporter'
			) THEN
				RAISE EXCEPTION 'the Pro (Founder) cutoff runs only at or after % UTC; the database clock reads % UTC', {cutoff_time}, now() AT TIME ZONE 'utc';
			END IF;
		END
		$network_founder_cutoff_guard$;
`

// The cutoff migration at a given cutoff: the guard, then the fill.
func networkFounderCutoffSqlAt(cutoffTime time.Time) string {
	return networkFounderCutoffSqlWith(networkFounderCutoffGuardSqlTemplate, cutoffTime) +
		networkFounderCutoffSqlWith(networkFounderCutoffFillSqlTemplate, cutoffTime)
}

func networkFounderCutoffSqlWith(template string, cutoffTime time.Time) string {
	return strings.ReplaceAll(template, "{cutoff_time}", networkFounderTimestampSql(cutoffTime))
}

// Testing_NetworkFounderCutoffSqlAt is the cutoff migration's SQL, guard and
// fill, at another cutoff: for the guard's database test.
func Testing_NetworkFounderCutoffSqlAt(cutoffTime time.Time) string {
	return networkFounderCutoffSqlAt(cutoffTime)
}

// Testing_NetworkFounderCutoffFillSqlAt is the cutoff's fill without its guard
// at another cutoff: for the database tests whose renewals sit around their
// own clock (model/network_founder_model_db_test.go).
func Testing_NetworkFounderCutoffFillSqlAt(cutoffTime time.Time) string {
	return networkFounderCutoffSqlWith(networkFounderCutoffFillSqlTemplate, cutoffTime)
}

// The table, created only when absent. One row per network, keyed by it. No
// index besides the key: the cutoff writes a few thousand rows once, and the
// sweep reads them all.
const networkFounderSchemaSql = `
		CREATE TABLE IF NOT EXISTS network_founder (
			network_id uuid NOT NULL,
			state varchar(32) NOT NULL,
			basis varchar(32) NOT NULL,
			proxy_limit integer NOT NULL,
			cutoff_time timestamp NOT NULL,
			trial_market varchar(64) NULL,
			trial_reference varchar(1024) NULL,
			trial_start_time timestamp NULL,
			trial_end_time timestamp NULL,
			convert_time timestamp NULL,
			lapse_start_time timestamp NULL,
			lost_time timestamp NULL,
			lost_reason varchar(32) NULL,
			create_time timestamp NOT NULL DEFAULT now(),
			update_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (network_id)
		)
	`

// NetworkFounderCutoffSql is the cutoff (the second migration) at
// NetworkFounderCutoffTime: the guard, then the fill, which writes every
// network that paid for Pro inside the 30 days before the cutoff as an active
// Founder, and every network in a free trial then, or in one whose free period
// ended in those 30 days, and not paying, as a pending trial with that trial's
// store, reference (the Play purchase token, the Stripe invoice, the App Store
// transaction), start and free period's end. A network in two trials keeps the
// one whose free period ends last. The card check's deploy time is
// model.SubscriptionMetricsStripeTrialCardGate. Exported for its tests
// (model/network_founder_model_test.go). Never edit it once applied: a
// migration's identity is its SQL.
var NetworkFounderCutoffSql = networkFounderCutoffSqlAt(networkFounderCutoffTime)

// The fill, at {cutoff_time}.
const networkFounderCutoffFillSqlTemplate = `
		WITH cutoff AS MATERIALIZED (
			SELECT {cutoff_time} AS cutoff_time
		), reconcile_credited_invoice AS MATERIALIZED (
			SELECT DISTINCT event.evidence AS invoice_id
			FROM payment_reconciliation_event event
			WHERE
				event.store = 'stripe' AND
				event.action = 'credited' AND
				NOT event.dry_run AND
				event.evidence IS NOT NULL AND
				event.event_time < timestamp '2026-11-16 15:45:00'
		), renewal AS MATERIALIZED (
			SELECT
				r.network_id,
				r.market,
				r.start_time,
				r.end_time,
				r.net_revenue_nano_cents,
				r.purchase_token,
				r.transaction_id,
				(r.paid_end_time IS NOT NULL AND r.end_time < r.paid_end_time) AS ended_early,
				CASE
					WHEN r.paid_end_time IS NOT NULL THEN LEAST(r.paid_end_time, r.end_time)
					WHEN r.market IN ('apple', 'google') AND r.net_revenue_nano_cents = 0 THEN r.start_time
					WHEN r.market IN ('apple', 'google', 'manual', '') THEN r.end_time - interval '24 hours'
					WHEN r.end_time - r.start_time - interval '30 days' BETWEEN interval '12 days' AND interval '16 days'
						OR r.end_time - r.start_time - interval '30 days' BETWEEN interval '27 days' AND interval '32 days'
						OR r.end_time - r.start_time - interval '30 days' BETWEEN interval '363 days' AND interval '368 days'
						OR r.end_time - r.start_time - interval '30 days' BETWEEN interval '377 days' AND interval '382 days'
						THEN r.end_time - interval '30 days'
					ELSE r.end_time - interval '24 hours'
				END AS paid_end_time,
				ledger.price_milliunits,
				CASE WHEN r.market = 'google' THEN (
					SELECT MAX(previous.end_time) - interval '24 hours'
					FROM subscription_renewal previous
					WHERE
						previous.network_id = r.network_id AND
						previous.subscription_type = 'supporter' AND
						previous.market = 'google' AND
						previous.purchase_token = r.purchase_token AND
						0 < previous.net_revenue_nano_cents AND
						previous.end_time < r.end_time
				) END AS previous_expiry_time
			FROM subscription_renewal r
			CROSS JOIN cutoff
			LEFT JOIN apple_subscription_transaction ledger ON
				r.market = 'apple' AND
				ledger.transaction_id = r.transaction_id
			WHERE
				r.subscription_type = 'supporter' AND
				r.start_time <= cutoff.cutoff_time AND
				cutoff.cutoff_time - interval '30 days' < r.end_time
		), paying AS (
			SELECT DISTINCT renewal.network_id
			FROM renewal
			CROSS JOIN cutoff
			WHERE
				0 < renewal.net_revenue_nano_cents AND
				NOT renewal.ended_early AND
				renewal.start_time < renewal.paid_end_time AND
				cutoff.cutoff_time < renewal.paid_end_time + interval '30 days' AND
				CASE renewal.market
					WHEN 'stripe' THEN true
					WHEN 'apple' THEN COALESCE(0 < renewal.price_milliunits, 10000000 < renewal.net_revenue_nano_cents)
					WHEN 'google' THEN
						renewal.start_time + interval '27 days' <= renewal.end_time - interval '24 hours' AND (
							renewal.previous_expiry_time IS NULL OR
							renewal.previous_expiry_time + interval '20 days' <= renewal.end_time - interval '24 hours'
						)
					ELSE renewal.market IN ('solana', 'monero', 'zcash', 'bittensor', 'bitcoin', 'ethereum', 'gamma', 'x402')
				END
		), trial AS (
			SELECT
				renewal.network_id,
				renewal.market,
				renewal.purchase_token AS reference,
				renewal.start_time,
				renewal.end_time - interval '24 hours' AS trial_end_time
			FROM renewal
			WHERE
				renewal.market = 'google' AND
				0 < renewal.net_revenue_nano_cents AND
				renewal.start_time + interval '2 days' <= renewal.end_time - interval '24 hours' AND
				renewal.end_time - interval '24 hours' < renewal.start_time + interval '27 days'
			UNION ALL
			SELECT
				renewal.network_id,
				renewal.market,
				renewal.transaction_id,
				renewal.start_time,
				renewal.paid_end_time
			FROM renewal
			WHERE
				renewal.market = 'stripe' AND
				renewal.net_revenue_nano_cents = 0 AND
				renewal.start_time < renewal.paid_end_time AND
				renewal.paid_end_time < renewal.start_time + interval '27 days' AND
				NOT EXISTS (
					SELECT 1
					FROM reconcile_credited_invoice credited
					WHERE credited.invoice_id = renewal.transaction_id
				)
			UNION ALL
			SELECT
				renewal.network_id,
				renewal.market,
				renewal.transaction_id,
				renewal.start_time,
				renewal.end_time - interval '24 hours'
			FROM renewal
			WHERE
				renewal.market = 'apple' AND
				0 < renewal.net_revenue_nano_cents AND
				renewal.price_milliunits = 0 AND
				renewal.end_time - interval '24 hours' < renewal.start_time + interval '27 days'
		), pending AS (
			SELECT DISTINCT ON (trial.network_id)
				trial.network_id,
				trial.market,
				trial.reference,
				trial.start_time,
				trial.trial_end_time
			FROM trial
			CROSS JOIN cutoff
			WHERE
				cutoff.cutoff_time < trial.trial_end_time + interval '30 days' AND
				NOT EXISTS (
					SELECT 1 FROM paying WHERE paying.network_id = trial.network_id
				)
			ORDER BY trial.network_id, trial.trial_end_time DESC, trial.start_time DESC
		)
		INSERT INTO network_founder (
			network_id,
			state,
			basis,
			proxy_limit,
			cutoff_time,
			trial_market,
			trial_reference,
			trial_start_time,
			trial_end_time
		)
		SELECT
			founder.network_id,
			founder.state,
			founder.basis,
			1000,
			cutoff.cutoff_time,
			founder.trial_market,
			founder.trial_reference,
			founder.trial_start_time,
			founder.trial_end_time
		FROM (
			SELECT
				paying.network_id,
				'active' AS state,
				'paid' AS basis,
				NULL::varchar AS trial_market,
				NULL::varchar AS trial_reference,
				NULL::timestamp AS trial_start_time,
				NULL::timestamp AS trial_end_time
			FROM paying
			UNION ALL
			SELECT
				pending.network_id,
				'pending_trial',
				'trial_converted',
				pending.market,
				pending.reference,
				pending.start_time,
				pending.trial_end_time
			FROM pending
		) founder
		CROSS JOIN cutoff
		WHERE NOT EXISTS (SELECT 1 FROM network_founder)
		ON CONFLICT (network_id) DO NOTHING
	`

// NetworkFounderSchemaMigrationVersion is the version that creates
// network_founder.
func NetworkFounderSchemaMigrationVersion() int {
	return sqlMigrationVersion(networkFounderSchemaSql)
}

// NetworkFounderCutoffMigrationVersion is the version that fills
// network_founder: the cutoff.
func NetworkFounderCutoffMigrationVersion() int {
	return sqlMigrationVersion(NetworkFounderCutoffSql)
}
