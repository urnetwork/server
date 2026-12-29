// Which URL turns may load a country site that is not scored yet, beside their
// own load (qualityprobe/fleetprobe url_country_check.go): those of the ordinary
// schedule, of a provider whose country has such a site.
//
// A provider whose load failed is asked again after UrlFailureIntervalSeconds
// rather than UrlSuccessIntervalSeconds. Were such a repeat to load a country
// site too, the providers that carry nothing would load the sites most and fill
// the sites' comparison, and each repeat would hold its tunnel for two loads that
// time out instead of one. A turn that measures post-quantum or makes the full
// test already does more than its load, so it makes none either.
//
// The flag is decided once the claim is complete, from the history, and never
// fails or changes a claim: a history not read in time leaves the turns without.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Marks the claimed turns that may make a country check. countries are those
// (lowercase alpha-2) whose list has a site on trial; a claim with no provider of
// one asks the database nothing.
func MarkProviderUrlProbeCountryCheckTurns(ctx context.Context, now time.Time, providers []ProviderUrlProbeDue, countries map[string]bool, settings *ProviderEgressCountryCheckSettings) {
	candidate := func(provider *ProviderUrlProbeDue) bool {
		return !provider.PostQuantum && !provider.FullTest && countries[provider.CountryCode]
	}
	clientIds := []server.Id{}
	for i := range providers {
		if candidate(&providers[i]) {
			clientIds = append(clientIds, providers[i].ClientId)
		}
	}
	if len(clientIds) == 0 {
		return
	}
	repeatClientIds := map[server.Id]bool{}
	read := RunProviderEgressCountryCheckStep(ctx, ProviderEgressCountryCheckStepTurns, settings, func(ctx context.Context) {
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT DISTINCT client_id FROM provider_egress_health_history
				WHERE client_id = ANY($1) AND measured_at > $2 AND measured_at <= $3
				AND total_count = 1 AND ok_count = 0`,
				clientIds, now.Add(-settings.RepeatAge).UTC(), now.UTC())
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					server.Raise(rows.Scan(&clientId))
					repeatClientIds[clientId] = true
				}
			})
		}, server.OptNoRetry())
	})
	if !read {
		return
	}
	for i := range providers {
		provider := &providers[i]
		provider.CountryCheck = candidate(provider) && !repeatClientIds[provider.ClientId]
	}
}
