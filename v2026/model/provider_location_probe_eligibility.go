package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The scheduling hint that a location pass is about to publish for each client:
// one entry per client in every slice.
type locationProbeEligibility struct {
	now       time.Time
	clientIds []server.Id
	eligible  []bool
	// the hint read with the inputs, nil for a client without a cycle
	previousEligible []*bool
	// nil for a client that is not admitted
	nextAttemptTimes []*time.Time
}

// Compute the admission inputs before the location upsert takes row locks.
// clientLocationReliabilities, the prospective rollup, contains every connected
// location; clients absent from it become disconnected and therefore cannot
// admit a URL probe. Scores are still the previous generation's, so a connection
// without a witness lookback score waits for the score pass
// (providerUrlProbeAdmissionSql).
// Keep the calculation and publication in the caller's transaction so failures
// still roll back locations and scheduling hints together.
// Prepare only selected cycles; outside-cohort hints are never inferred offline.
// Nil preserves the caller-owned fleet transaction and its hint-change fence.
func prepareLocationProbeEligibilityForClients(ctx context.Context, tx server.PgTx, clientLocationReliabilities map[server.Id]*clientLocationReliability, clientIds []server.Id, refresh *clientLocationReliabilityRefresh) *locationProbeEligibility {
	now := server.NowUtc()
	var admissionSql string
	if refresh == nil {
		admissionSql = providerUrlProbeAdmissionSql("provider_location")
	} else {
		now = refresh.egressNow
		admissionSql = refresh.probeAdmissionSql
	}
	cycleSql := "provider_egress_probe_cycle"
	args := []any{now, ProvideModePublic}
	if clientIds != nil {
		cycleSql = "(SELECT * FROM provider_egress_probe_cycle WHERE client_id = ANY($3::uuid[]))"
		args = append(args, clientIds)
	}
	refreshedRows, refreshedArgs := server.JoinRows(clientLocationReliabilityRowsSpec, len(args)+1, clientLocationReliabilities)
	args = append(args, refreshedArgs...)

	prepared := &locationProbeEligibility{now: now}
	// The validity expression below is the rollup table's generated-column
	// rule; parity controls compare this publication to that actual column.
	result, err := tx.Query(ctx, `
		WITH admitted AS (
		SELECT provider_location.client_id, LEAST($1::timestamp, COALESCE((
			SELECT intent_priority.priority_since FROM provider_intent_probe_priority AS intent_priority
			WHERE intent_priority.client_id=provider_location.client_id
		), $1::timestamp)) AS next_attempt_at
		FROM (
			SELECT refreshed.*, (refreshed.country_location_id IS NOT NULL
				AND refreshed.client_address_hash_count=1 AND refreshed.location_count=1) AS valid
			FROM `+refreshedRows+`
		) AS provider_location
		JOIN network_client AS provider USING(client_id)
		WHERE provider_location.connected AND provider_location.valid
		AND (provider_location.ipv4_proven OR NOT provider_location.ipv6_proven)
		AND provider.active AND provider.source_client_id IS NULL
		AND EXISTS (SELECT 1 FROM provide_key
			WHERE provide_key.client_id=provider_location.client_id AND provide_mode=$2)
		AND `+admissionSql+`
		)
		SELECT COALESCE(cycle.client_id,admitted.client_id) AS client_id,
			admitted.client_id IS NOT NULL AS eligible,
			cycle.eligible AS previous_eligible,admitted.next_attempt_at
		FROM `+cycleSql+` AS cycle
		FULL JOIN admitted USING(client_id)`, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			var eligible bool
			var previousEligible *bool
			var nextAttemptTime *time.Time
			server.Raise(result.Scan(&clientId, &eligible, &previousEligible, &nextAttemptTime))
			prepared.clientIds = append(prepared.clientIds, clientId)
			prepared.eligible = append(prepared.eligible, eligible)
			prepared.previousEligible = append(prepared.previousEligible, previousEligible)
			prepared.nextAttemptTimes = append(prepared.nextAttemptTimes, nextAttemptTime)
		}
	})
	return prepared
}

// Only indexed prepared identities remain after the location writes. Existing
// cycle identity, counters, claims and pacing are not reset. As with the normal
// fleet reconciler, a claim always rechecks current authoritative admission.
func publishLocationProbeEligibility(ctx context.Context, tx server.PgTx, prepared *locationProbeEligibility) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO provider_egress_probe_cycle(client_id,cycle_started_at,next_attempt_at,eligible)
		SELECT prepared.client_id,$1,prepared.next_attempt_at,true
		FROM unnest($2::uuid[],$3::bool[],$4::timestamp[]) AS prepared(client_id,eligible,next_attempt_at)
		WHERE prepared.eligible
		AND NOT EXISTS (SELECT 1 FROM provider_egress_probe_cycle AS cycle WHERE cycle.client_id=prepared.client_id)
		ON CONFLICT(client_id) DO NOTHING`, prepared.now, prepared.clientIds, prepared.eligible, prepared.nextAttemptTimes))
	// A per-client writer may have published a new admission or rejection while
	// this transaction was preparing or waiting for a location row. Preserve
	// that changed hint. The snapshot includes rejected cycles too; new cycles
	// have no previous hint and are left to the insert/conflict owner above.
	// This is a hint-change fence, not a serializable authority snapshot: claims
	// must still recheck current gates, including changes that leave a hint equal.
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE provider_egress_probe_cycle AS cycle SET eligible=prepared.eligible
		FROM unnest($1::uuid[],$2::bool[],$3::bool[]) AS prepared(client_id,eligible,previous_eligible)
		WHERE cycle.client_id=prepared.client_id AND prepared.previous_eligible IS NOT NULL
		AND cycle.eligible IS NOT DISTINCT FROM prepared.previous_eligible
		AND cycle.eligible IS DISTINCT FROM prepared.eligible`, prepared.clientIds, prepared.eligible, prepared.previousEligible))
}
