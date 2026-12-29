// Shared provider reliability and security gates for selection and probe admission.
package model

import (
	"context"
	"fmt"

	"github.com/urnetwork/server"
)

// Every observed lookback must pass its floor. Serving also needs a completed
// check, a witness lookback score (providerReliabilityUncheckedSql), as URL
// probe admission does; a missing lookback is otherwise neutral.
func providerReliabilityMinimums() map[int]float64 {
	if NormalNetworkConditions() {
		return map[int]float64{1: 0.95, 2: 0.7, 3: 0.6}
	}
	return map[int]float64{1: 0.8, 2: 0.6, 3: 0.6}
}

// Tests the same observed lookbacks used by the SQL admission predicate.
func providerReliabilityPasses(weights map[int]float64, minimums map[int]float64) bool {
	for lookback, weight := range weights {
		if weight < minimums[lookback] {
			return false
		}
	}
	return true
}

// The caller supplies a trusted SQL expression, never request text.
func providerReliabilityEligibilitySql(clientIdExpression string) string {
	return providerReliabilityEligibilityExceptSql(clientIdExpression, "")
}

// The same, true too for a provider in its country's reserve, or with serving for one
// on offer from there (provider_country_reserve.go). The exception stands beside the
// failing score, not beside the whole rule: the rule stays one NOT EXISTS, which the
// planner joins, and the reserve is read for the few providers with such a score.
func providerReliabilityOrReserveEligibilitySql(clientIdExpression string, serving bool) string {
	return providerReliabilityEligibilityExceptSql(
		clientIdExpression,
		" AND NOT "+providerCountryReserveSql("provider_reliability.client_id", serving),
	)
}

// No observed lookback under its minimum, apart from the scores exceptSql leaves out.
func providerReliabilityEligibilityExceptSql(clientIdExpression string, exceptSql string) string {
	minimums := providerReliabilityMinimums()
	return fmt.Sprintf(`NOT EXISTS (
		SELECT 1 FROM client_connection_reliability_score AS provider_reliability
		WHERE provider_reliability.client_id = %s
		AND provider_reliability.independent_reliability_weight < CASE provider_reliability.lookback_index
			WHEN 1 THEN %g WHEN 2 THEN %g WHEN 3 THEN %g ELSE 0 END%s
	)`, clientIdExpression, minimums[1], minimums[2], minimums[3], exceptSql)
}

// The caller enforces active identity, connected/valid location and provide-key scope.
// Non-quality and ordinary probe failures do not exclude URL probes or online supply.
// A provider on offer from its country's reserve needs no reliability.
func providerEgressEligibilitySql(rollupAlias string) string {
	return fmt.Sprintf(
		`NOT %s.arin_risk AND %s AND NOT (%s)`,
		rollupAlias,
		providerReliabilityOrReserveEligibilitySql(rollupAlias+".client_id", true),
		providerHasUrlSecurityExclusionSql(rollupAlias+".client_id"),
	)
}

// The legacy snapshot's unidentified finding still holds: the health row's
// flag is set and its provider's clean rechecks have not cleared it
// (clearProviderEgressLegacyTlsInTx). The alias names a provider_egress_health
// row; the flag stays as it was stored.
func providerLegacyTlsUnclearedSql(healthAlias string) string {
	return fmt.Sprintf(`(%s.legacy_tls_authentication_failure AND %s.legacy_tls_cleared_at IS NULL)`, healthAlias, healthAlias)
}

// Serving quarantine: an exact-URL finding judged specific to the provider
// (provider_egress_tls_verdict.go), or the legacy snapshot's unidentified
// finding until clean rechecks clear it. A finding still pending, or judged a
// site, place or retired URL fault, excludes nothing.
func providerHasUrlSecurityExclusionSql(clientExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_egress_health AS provider_security
		WHERE provider_security.client_id = %s AND %s
	) OR EXISTS (
		SELECT 1 FROM provider_egress_url_security AS url_security
		WHERE url_security.client_id = %s AND %s
	)`, clientExpression, providerLegacyTlsUnclearedSql("provider_security"), clientExpression, providerUrlSecurityExcludesSql("url_security"))
}

// Recheck scheduling: a finding still pending or judged the provider's own
// keeps the provider claimable after its quota, at the capped pace
// (providerUrlProbeSecurityPacedAttemptSql), as does the legacy snapshot's
// unidentified finding until its rechecks clear it. Quarantine never
// suppresses the rechecks that can clear it; a finding judged a site, place
// or retired URL fault drives none.
func providerHasUrlSecurityRecheckSql(clientExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_egress_health AS provider_security
		WHERE provider_security.client_id = %s AND %s
	) OR EXISTS (
		SELECT 1 FROM provider_egress_url_security AS url_security
		WHERE url_security.client_id = %s AND %s
	)`, clientExpression, providerLegacyTlsUnclearedSql("provider_security"), clientExpression, providerUrlSecurityRechecksSql("url_security"))
}

// Security quarantine affects serving traffic but must remain eligible for a clean recheck.
// The checks of a provider in its country's reserve go on while its reliability fails.
func providerProbeEligibilitySql(rollupAlias string) string {
	return fmt.Sprintf(
		`NOT %s.arin_risk AND %s`,
		rollupAlias,
		providerReliabilityOrReserveEligibilitySql(rollupAlias+".client_id", false),
	)
}

// The one hour lookback (ClientLookbacks index 1) witnesses current history.
// The windows nest (5 minutes, one hour, 12 hours) and a lookback's score row
// is deleted once its window holds no observation, so a provider offline for
// over an hour keeps only its 12 hour row, which can still pass.
const providerReliabilityWitnessLookbackIndex = 1

// True when the client has a witness lookback score. The caller supplies a
// trusted SQL expression; the score primary key serves the exact lookup.
func providerReliabilityWitnessSql(clientIdExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM client_connection_reliability_score AS provider_witness
		WHERE provider_witness.client_id = %s AND provider_witness.lookback_index = %d
	)`, clientIdExpression, providerReliabilityWitnessLookbackIndex)
}

// True when any client has a witness lookback score: the score pass has
// judged an hour, so serving holds a provider without one
// (providerReliabilityUncheckedSql). With none, no hour has been judged for
// anyone, as in a new environment, or after a collapse long enough for every
// hour score to age out. Holding every provider then would empty the pool
// until a judgeable hour, so missing history stays neutral and each
// provider's first scores judge it. The read stops at the first hour score.
func providerReliabilityWitnessRequiredSql() string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM client_connection_reliability_score AS fleet_witness
		WHERE fleet_witness.lookback_index = %d
	)`, providerReliabilityWitnessLookbackIndex)
}

// Serving needs a completed reliability check: a connected, valid provider
// without a witness lookback score is held out of every pool, count and
// result, as a provider under a floor is, until the score pass writes one
// that passes. The location pass marks a new or returning provider connected
// before the score pass that follows it judges the hour, and the passes run
// about 45 minutes apart. Read as neutral, the missing hour admitted such a
// provider untested until its first scores, which it usually fails: on
// 2026-12-11 tens of thousands of returning providers sat in the admitted
// pool for 10 to 15 minutes, and on 2026-12-06 the same gap handed users
// providers that carried nothing. A provider back after more than an hour
// offline has only its 12 hour row and waits the same way.
//
// The connected, valid providers among $1 (the fleet when unscoped) without a
// witness. The caller applies the rule only while
// providerReliabilityWitnessRequiredSql holds. Scoped, it probes the primary
// keys of the batch; unscoped, it reads the (valid, connected, client_id)
// index.
func providerReliabilityUncheckedSql(clientScoped bool) string {
	scope := ""
	if clientScoped {
		scope = "provider_location.client_id = ANY($1) AND "
	}
	return fmt.Sprintf(`SELECT provider_location.client_id
		FROM network_client_location_reliability AS provider_location
		WHERE %sprovider_location.valid AND provider_location.connected
		AND NOT %s`, scope, providerReliabilityWitnessSql("provider_location.client_id"))
}

// The providers serving holds for want of a completed reliability check
// (providerReliabilityUncheckedSql), of each batch of client ids, or of the
// fleet when batches is nil. required is false, and none is held, while no
// client has a witness score (providerReliabilityWitnessRequiredSql).
func getProviderReliabilityUnchecked(ctx context.Context, conn server.PgConn, batches [][]server.Id) (required bool, unchecked map[server.Id]bool) {
	unchecked = map[server.Id]bool{}
	server.Raise(conn.QueryRow(ctx, `SELECT `+providerReliabilityWitnessRequiredSql()).Scan(&required))
	if !required {
		return
	}
	read := func(query string, args ...any) {
		rows, err := conn.Query(ctx, query, args...)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var clientId server.Id
				server.Raise(rows.Scan(&clientId))
				unchecked[clientId] = true
			}
		})
	}
	if batches == nil {
		read(providerReliabilityUncheckedSql(false))
		return
	}
	query := providerReliabilityUncheckedSql(true)
	for _, batch := range batches {
		read(query, batch)
	}
	return
}

// URL probe admission needs current reliability history: a witness lookback
// score. The location pass commits before the score pass and reads the previous
// generation. Admitting missing history as neutral there would count and claim
// a new connection until its first failing scores, and start its cycle hours
// before its real admission; a provider back after more than an hour offline
// would be judged on its 12 hour row alone until the score pass rewrote its
// hour. The first cycle opens at the first admission that sees passing history:
// the score pass that writes it, or a later location pass or public-mode change.
// An intent provider in its qualification grace is admitted without history
// (provider_intent_model.go): the grace is judged on probes, and a new
// provider's 12 hour weight stays under the floor for hours. Serving waits for
// the witness too (providerReliabilityUncheckedSql), with no grace. A provider in
// its country's reserve (provider_country_reserve.go) is admitted without either:
// the reserve is judged on the checks.
func providerUrlProbeAdmissionSql(rollupAlias string) string {
	return fmt.Sprintf(
		`NOT %s.arin_risk AND ((%s AND %s) OR %s)`,
		rollupAlias,
		providerReliabilityWitnessSql(rollupAlias+".client_id"),
		providerReliabilityEligibilitySql(rollupAlias+".client_id"),
		providerProbeWithoutHistorySql(rollupAlias+".client_id"),
	)
}

// True for a provider the website checks admit without reliability history: one in its
// qualification grace (providerIntentProbePrioritySql) or in its country's reserve, on
// offer from it or not (providerCountryReserveSql).
//
// One EXISTS over both tables, not one for each. The planner takes every EXISTS beside
// an OR for half of the fleet, however small its table is, so another one raises its
// estimate of the admitted providers by nearly a third, and the reads of the whole fleet
// change their joins with it.
func providerProbeWithoutHistorySql(clientIdExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM (
			SELECT intent_priority.client_id FROM provider_intent_probe_priority AS intent_priority
			UNION ALL
			SELECT country_reserve.client_id FROM provider_country_reserve AS country_reserve
			WHERE country_reserve.expire_time > (now() AT TIME ZONE 'UTC')
		) AS without_history
		WHERE without_history.client_id = %s
	)`, clientIdExpression)
}

// Public-mode changes already own a client transaction. Read only that client's
// admission inputs; missing location still waits for the ordinary rollup, and
// missing current reliability history for the score pass.
func providerUrlProbeClientEligibilitySql() string {
	return `SELECT EXISTS (
		SELECT 1 FROM network_client_location_reliability AS provider_location
		JOIN network_client AS provider USING (client_id)
		WHERE provider_location.client_id = $1
		AND provider_location.connected AND provider_location.valid
		AND (provider_location.ipv4_proven OR NOT provider_location.ipv6_proven)
		AND provider.active AND provider.source_client_id IS NULL
		AND EXISTS (SELECT 1 FROM provide_key WHERE provide_key.client_id = $1 AND provide_mode = $2)
		AND ` + providerUrlProbeAdmissionSql("provider_location") + `)`
}

// Repair the changed identity before publishing its provide keys. Preserve all
// measurement, claim and pacing state; fleet reconciliation remains the backstop
// for admission inputs changed by other owners.
func updateProviderUrlProbeEligibilityForClient(ctx context.Context, tx server.PgTx, clientId server.Id) {
	var eligible bool
	server.Raise(tx.QueryRow(ctx, providerUrlProbeClientEligibilitySql(), clientId, ProvideModePublic).Scan(&eligible))
	if eligible {
		server.RaisePgResult(tx.Exec(ctx, `
			WITH reactivated AS (
				UPDATE provider_egress_probe_cycle SET eligible = true
				WHERE client_id = $1 AND NOT eligible
			)
			INSERT INTO provider_egress_probe_cycle (client_id, cycle_started_at, next_attempt_at, eligible)
			SELECT $1, $2, $2, true
			WHERE NOT EXISTS (SELECT 1 FROM provider_egress_probe_cycle WHERE client_id = $1)
			ON CONFLICT (client_id) DO NOTHING`, clientId, server.NowUtc()))
	} else {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE provider_egress_probe_cycle SET eligible = false
			WHERE client_id = $1 AND eligible`, clientId))
	}
}

// Synchronize indexed scheduling with location and score publication. A first
// passing history or a score recovery can admit a provider that had no cycle at
// the preceding location pass, or reactivate a false hint. Keep this maintenance
// outside claim calls; existing tokens, progress and retry deadlines never move.
func updateProviderUrlProbeEligibility(ctx context.Context, tx server.PgTx) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO provider_egress_probe_cycle (client_id, cycle_started_at, next_attempt_at, eligible)
		SELECT provider_location.client_id, $1, LEAST($1::timestamp, COALESCE((
			SELECT intent_priority.priority_since FROM provider_intent_probe_priority AS intent_priority
			WHERE intent_priority.client_id = provider_location.client_id
		), $1::timestamp)), true
		FROM network_client_location_reliability AS provider_location
		JOIN network_client AS provider USING (client_id)
		WHERE provider_location.connected AND provider_location.valid
		AND (provider_location.ipv4_proven OR NOT provider_location.ipv6_proven)
		AND provider.active AND provider.source_client_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM provider_egress_probe_cycle AS cycle WHERE cycle.client_id = provider_location.client_id)
		AND EXISTS (SELECT 1 FROM provide_key WHERE provide_key.client_id = provider_location.client_id AND provide_mode = $2)
		AND `+providerUrlProbeAdmissionSql("provider_location")+`
		ON CONFLICT (client_id) DO NOTHING`, server.NowUtc(), ProvideModePublic))

	// Claims still recheck current gates. Reconcile both admission and rejection
	// in the same transaction as the scores that determine their eligibility.
	server.RaisePgResult(tx.Exec(ctx, `
		WITH eligibility AS (
			SELECT cycle.client_id, EXISTS (
				SELECT 1 FROM network_client_location_reliability AS provider_location
				JOIN network_client AS provider USING (client_id)
				WHERE provider_location.client_id = cycle.client_id
				AND provider_location.connected AND provider_location.valid
				AND (provider_location.ipv4_proven OR NOT provider_location.ipv6_proven)
				AND provider.active AND provider.source_client_id IS NULL
				AND EXISTS (SELECT 1 FROM provide_key WHERE provide_key.client_id = cycle.client_id AND provide_mode = $1)
				AND `+providerUrlProbeAdmissionSql("provider_location")+`
			) AS eligible FROM provider_egress_probe_cycle AS cycle
		)
		UPDATE provider_egress_probe_cycle AS cycle SET eligible = eligibility.eligible
		FROM eligibility WHERE cycle.client_id = eligibility.client_id
		AND cycle.eligible IS DISTINCT FROM eligibility.eligible`, ProvideModePublic))
}
