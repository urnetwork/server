// Which of a cohort's providers the egress rules keep in Online, as the score
// export decides it.
package model

import (
	"context"

	"github.com/urnetwork/server"
)

// The most providers one read of published countries takes.
const providerPublishedCountryReadMaxCount = 4096

// Which providers of a cohort the probe measures, and how they were judged.
type ProviderCapabilityProbeEligibility struct {
	// in the cohort's order
	ClientIds []server.Id
	// no trusted URL-success guard was published (none, or one past its max
	// age), so every country was exempt from the rule, as provider status
	// reads it: providers the export keeps out of every bucket for no_success
	// or low_success were judged eligible too
	Unguarded bool
}

// Of clientIds, in their order, those the egress rules keep in Online, judged
// with the score export's Online inputs as provider status judges them: each
// provider's published country, the country of its location rollup, and the
// URL-success guard the export last published. Online is the population
// modern-first priority and modern-only requests draw from (FP2-MODERN.md),
// Quality and Speed included, so a provider without a URL run, one short of
// the native URL-run minimums (egress_native_min_runs.go) and one whose
// failing ratio keeps it Online are measured. A provider the export places in
// no bucket is not: a hard exclusion, and one the URL-success rule or the
// Online URL ratio takes out of every bucket (no_success, low_success).
// Without a trusted guard every country is exempt, so those providers are
// measured too, and the result says so.
//
// The bulk evidence is read for clientIds alone, as provider status reads it.
// Quality's ARIN facts follow each row's latest slot rather than the
// published serving epoch, which Online does not read. The guard is read from
// Redis before any database connection is taken, and each database read takes
// a connection of its own, none while another is held.
func FilterProviderCapabilityProbeEligible(ctx context.Context, clientIds []server.Id) ProviderCapabilityProbeEligibility {
	if len(clientIds) == 0 {
		return ProviderCapabilityProbeEligibility{ClientIds: []server.Id{}}
	}
	onlineSuccessBaseline := getProviderOnlineSuccessBaseline(ctx)
	clientIdPublishedCountryCodes := getProviderCapabilityProbePublishedCountryCodes(ctx, clientIds)
	filter := newProviderCountFilterForClients(ctx, clientIds)
	filter.onlineSuccessBaseline = onlineSuccessBaseline
	return ProviderCapabilityProbeEligibility{
		ClientIds: providerCapabilityProbeEligible(
			filter,
			clientIdPublishedCountryCodes,
			clientIds,
			egressIndexSettings(),
		),
		Unguarded: onlineSuccessBaseline == nil,
	}
}

// The published country of each of clientIds with a location rollup row, as
// the score export reads it: the country code of the rollup's country
// location, nil when that location is unknown. A provider without a row is
// absent. Each query reads a bounded part of the cohort.
func getProviderCapabilityProbePublishedCountryCodes(ctx context.Context, clientIds []server.Id) map[server.Id]*string {
	clientIdPublishedCountryCodes := make(map[server.Id]*string, len(clientIds))
	server.Db(ctx, func(conn server.PgConn) {
		for start := 0; start < len(clientIds); start += providerPublishedCountryReadMaxCount {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					network_client_location_reliability.client_id,
					country_location.country_code
				FROM network_client_location_reliability
				LEFT JOIN location AS country_location ON
					country_location.location_id = network_client_location_reliability.country_location_id
				WHERE network_client_location_reliability.client_id = ANY($1)
				`,
				clientIds[start:min(start+providerPublishedCountryReadMaxCount, len(clientIds))],
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var publishedCountryCode *string
					server.Raise(result.Scan(&clientId, &publishedCountryCode))
					clientIdPublishedCountryCodes[clientId] = publishedCountryCode
				}
			})
		}
	})
	return clientIdPublishedCountryCodes
}

// The decision every pass makes, over the filter's evidence and its guard,
// with each provider's published country (absent or nil for none): whether
// the provider is in the Online bucket, whatever its native buckets and the
// modern provider gate.
func providerCapabilityProbeEligible(
	filter providerCountFilter,
	clientIdPublishedCountryCodes map[server.Id]*string,
	clientIds []server.Id,
	settings *EgressIndexSettings,
) []server.Id {
	eligibleClientIds := []server.Id{}
	for _, clientId := range clientIds {
		decision := decideProviderEgress(
			filter.egressFacts(clientId, clientIdPublishedCountryCodes[clientId], nil, nil, settings),
		)
		if decision.online {
			eligibleClientIds = append(eligibleClientIds, clientId)
		}
	}
	return eligibleClientIds
}
