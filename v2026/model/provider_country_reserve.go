// The country reserve of the score export (decision 2026-12-29; FP2FIX.md, "The
// country reserve").
//
// The reliability rule holds a provider out of every answer until its connection was
// judged steady for the last hour and for half a day. In a country with many providers
// that costs nothing. In a country with a handful it can leave nobody, although one is
// connected and carries websites. So where fewer than country_reserve_providers of a
// country's public providers are on offer without it, the export offers the steadiest of
// those the reliability rule alone holds, until the country has that many.
//
// Only the reliability rule is waived. An ARIN risk, a TLS finding ruled the provider's
// own, a zero-carry verdict and a country its pings rule out
// (provider_country_verdict.go) keep it out as everywhere, and so does the URL bar: the
// decision must be Online were the provider's reliability to pass, and at least one of
// its website checks passed in the evidence window. A provider without a capability it
// advertises is left out too, as the country floor leaves it out of today's facets. So is
// one measured over the last hour and the last half day without a single valid minute:
// the steadiest of a country may be unsteady, but not absent.
//
// A provider in reserve is online and nothing else: never native to Quality or Speed.
// Its record carries no reliability weight and a tier of its own in the online band
// (markClientScoreCountryReserve), so every answer draws it after the providers that
// pass the rules (selectClientScoresModernFirst) and tells the client to use it after
// them (ClientScore.answerTier).
// It sits in its country, region and city, never in a location group, whose other
// countries have supply of their own.
//
// The export decides the reserve anew each time, from the providers that pass and the
// country floor's admissions that carry a website, so it ends with the first export that
// finds enough of them. provider_country_reserve holds the result for the readers of the
// reliability rule: the location counts and the hard exclusions, which offer its
// providers as the export does, and the probe admission, which goes on checking them. The
// checks of a provider the rule holds would stop otherwise, and with them the evidence
// the reserve asks for. The table therefore also holds a few further providers of such a
// country, checked and not yet offered.
package model

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The providers of a country the reserve checks, those on offer included, as a multiple
// of country_reserve_providers: enough that one of them has a passed check when another
// leaves, few enough that the checks stay a rounding error of the fleet's.
const countryReserveCheckedFactor = 2

// True while the export holds the client in reserve, or with serving, while it offers
// it from there. The caller supplies a trusted SQL expression, never request text.
func providerCountryReserveSql(clientIdExpression string, serving bool) string {
	servingSql := ""
	if serving {
		servingSql = "country_reserve.serving AND "
	}
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_country_reserve AS country_reserve
		WHERE country_reserve.client_id = %s AND %scountry_reserve.expire_time > (now() AT TIME ZONE 'UTC')
	)`, clientIdExpression, servingSql)
}

// The providers of clientIds the last export offers from the reserve, or all of them
// when clientIds is nil. The filter reads it with its other evidence
// (providerCountFilter.countryReserve).
func getProviderCountryReserveClientIds(ctx context.Context, clientIds []server.Id, now time.Time) map[server.Id]bool {
	return getProviderCountryReserveClientIdsIn(ctx, providerEvidenceOwnDb, clientIds, now)
}

// The same read on db.
func getProviderCountryReserveClientIdsIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id, now time.Time) map[server.Id]bool {
	reserveClientIds := map[server.Id]bool{}
	if clientIds != nil && len(clientIds) == 0 {
		return reserveClientIds
	}
	db(ctx, func(conn server.PgCanQuery) {
		read := func(query string, args ...any) {
			rows, err := conn.Query(ctx, query, args...)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					server.Raise(rows.Scan(&clientId))
					reserveClientIds[clientId] = true
				}
			})
		}
		if clientIds == nil {
			read(`SELECT client_id FROM provider_country_reserve WHERE serving AND expire_time > $1`, now.UTC())
			return
		}
		read(`SELECT client_id FROM provider_country_reserve WHERE client_id = ANY($1) AND serving AND expire_time > $2`, clientIds, now.UTC())
	})
	return reserveClientIds
}

// What the rules do with a provider the last export put in reserve while the
// reliability rule holds it: online and counted, out of the native modes, where its
// other evidence admits it to Online, and the exclusion it would have where it does not.
// The reason stays the reliability rule's, which is what brings the provider back.
func decideProviderCountryReserve(facts *providerEgressFacts) providerEgressDecision {
	reliable := *facts
	reliable.reliabilityFailed = false
	reliable.countryReserve = false
	decision := decideProviderEgress(&reliable)
	if !decision.online {
		return providerEgressDecision{
			reason:       ProviderExcludedReliability,
			hardExcluded: true,
		}
	}
	return providerEgressDecision{
		reason:         ProviderExcludedReliability,
		online:         true,
		counted:        true,
		modern:         decision.modern,
		countryReserve: true,
	}
}

// Puts a ranked record in the reserve: online, whatever its reliability, without the
// weight a provider earns by it, and in the last tier of the online band, where every
// other provider has none. The tiers of Quality and Speed stay as measured.
func markClientScoreCountryReserve(clientScore *ClientScore) {
	clientScore.countryReserve = true
	clientScore.Online = true
	clientScore.ReliabilityWeight = 0
	// the map is the lookback record's
	tiers := maps.Clone(clientScore.Tiers)
	if tiers == nil {
		tiers = map[string]int{}
	}
	tiers[RankModeOnline] = ClientScoreCutoffTier
	clientScore.Tiers = tiers
}

// Whether the record, as an answer reads it, is on offer from its country's reserve.
func (self *ClientScore) inCountryReserve() bool {
	return self.Tiers[RankModeOnline] != 0
}

// The tier an answer gives the provider in a mode: its own, and at least the reserve's.
func (self *ClientScore) answerTier(rankMode RankMode) int {
	return max(self.Tiers[rankMode], self.Tiers[RankModeOnline])
}

// A provider the reliability rule alone holds, in a country with too few.
type countryReserveCandidate struct {
	clientId server.Id
	country  string
	// a website check passed in the evidence window
	checked   bool
	urlWeight float64
	// the observed lookbacks' weights; a missing one weighs nothing here
	weights map[int]float64
}

// Whether the last hour and the last half day were both measured and neither held a valid
// minute. A lookback without a score is no measurement.
func (self *countryReserveCandidate) neverValid() bool {
	for _, lookbackIndex := range []int{providerReliabilityWitnessLookbackIndex, len(ClientLookbacks) - 1} {
		if weight, measured := self.weights[lookbackIndex]; !measured || 0 < weight {
			return false
		}
	}
	return true
}

// The steadiest first: the last hour, then the last half day, then the share of passed
// website checks. Ties go to the lower client id, so consecutive exports choose alike.
func compareCountryReserveCandidate(a *countryReserveCandidate, b *countryReserveCandidate) int {
	for _, lookbackIndex := range []int{providerReliabilityWitnessLookbackIndex, len(ClientLookbacks) - 1} {
		if d := cmp.Compare(b.weights[lookbackIndex], a.weights[lookbackIndex]); d != 0 {
			return d
		}
	}
	if d := cmp.Compare(b.urlWeight, a.urlWeight); d != 0 {
		return d
	}
	return a.clientId.Cmp(b.clientId)
}

// What one export holds in reserve.
type clientScoreCountryReserve struct {
	// the number, in providers; off when not positive
	providers int
	// on offer
	servingClientIds map[server.Id]bool
	// checked and not offered
	checkedClientIds map[server.Id]bool
	// the providers on offer by country; a country without one is absent
	countryCounts map[string]int
}

// Whether the provider of an export's row is supply of its country by the rules alone:
// online, or below the URL bar, which the country floor admits a provider from after the
// reserve is chosen. One that carries a website is supply there, one that carries none
// is not.
func (self providerCountFilter) isCountrySupply(row clientScoreSourceRow, egressSettings *EgressIndexSettings) bool {
	clientId := row.score.ClientId
	facts := self.egressFacts(
		clientId,
		row.egress.publishedCountryCode,
		row.egress.egressIndex,
		row.egress.egressQuality,
		egressSettings,
	)
	if facts.reliabilityFailed {
		return false
	}
	decision := decideProviderEgress(facts)
	if decision.online {
		return true
	}
	counts := self.healthCounts[clientId]
	return 0 < egressSettings.CountryFloorProviders &&
		0 < counts.onlineCounts().OKCount &&
		providerEgressBarredFromOnline(facts, decision) &&
		!classifyProviderCapabilityOfFamilies(counts, row.score.IpFamilies, self.now, egressSettings).downgraded()
}

// Chooses the reserve from the export's rows before any provider leaves them. The filter
// has its evidence and its URL-success guard; what it holds of an earlier reserve is not
// read. Rows of location groups repeat the providers of the location rows.
func newClientScoreCountryReserve(
	rows []clientScoreSourceRow,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
) *clientScoreCountryReserve {
	countryReserve := &clientScoreCountryReserve{
		providers:        egressSettings.CountryReserveProviders,
		servingClientIds: map[server.Id]bool{},
		checkedClientIds: map[server.Id]bool{},
		countryCounts:    map[string]int{},
	}
	if countryReserve.providers <= 0 {
		return countryReserve
	}
	countFilter.countryReserve = nil

	// Each country's supply without the reserve, counted no further than the number, so
	// a country with enough costs that many decisions.
	countrySupply := map[string]int{}
	decidedClientIds := map[server.Id]bool{}
	candidates := map[server.Id]*countryReserveCandidate{}
	for _, row := range rows {
		if row.locationGroup || row.score.NetworkOnly {
			continue
		}
		country := normalizeCountryCode(row.egress.publishedCountryCode)
		if country == "" || countryReserve.providers <= countrySupply[country] {
			continue
		}
		clientId := row.score.ClientId
		if candidate := candidates[clientId]; candidate != nil {
			candidate.weights[row.score.LookbackIndex] = row.score.IndependentReliabilityWeight
			continue
		}
		if decidedClientIds[clientId] {
			continue
		}
		decidedClientIds[clientId] = true

		facts := countFilter.egressFacts(
			clientId,
			row.egress.publishedCountryCode,
			row.egress.egressIndex,
			row.egress.egressQuality,
			egressSettings,
		)
		counts := countFilter.healthCounts[clientId]
		checked := 0 < counts.onlineCounts().OKCount
		if !facts.reliabilityFailed {
			if countFilter.isCountrySupply(row, egressSettings) {
				countrySupply[country] += 1
			}
			continue
		}
		facts.countryReserve = true
		if !decideProviderEgress(facts).countryReserve ||
			classifyProviderCapabilityOfFamilies(counts, row.score.IpFamilies, countFilter.now, egressSettings).downgraded() {
			continue
		}
		candidates[clientId] = &countryReserveCandidate{
			clientId:  clientId,
			country:   country,
			checked:   checked,
			urlWeight: providerUrlProbeSuccessWeight(counts),
			weights:   map[int]float64{row.score.LookbackIndex: row.score.IndependentReliabilityWeight},
		}
	}

	countryCandidates := map[string][]*countryReserveCandidate{}
	for _, candidate := range candidates {
		if countrySupply[candidate.country] < countryReserve.providers && !candidate.neverValid() {
			countryCandidates[candidate.country] = append(countryCandidates[candidate.country], candidate)
		}
	}
	for country, held := range countryCandidates {
		slices.SortFunc(held, compareCountryReserveCandidate)
		count := 0
		for _, candidate := range held {
			if candidate.checked && countrySupply[country]+countryReserve.countryCounts[country] < countryReserve.providers {
				countryReserve.servingClientIds[candidate.clientId] = true
				countryReserve.countryCounts[country] += 1
				count += 1
			}
		}
		for _, candidate := range held {
			if countryReserveCheckedFactor*countryReserve.providers <= count {
				break
			}
			if !countryReserve.servingClientIds[candidate.clientId] {
				countryReserve.checkedClientIds[candidate.clientId] = true
				count += 1
			}
		}
	}
	return countryReserve
}

// The rows the export maps to its targets: a provider in reserve keeps those of its
// country, region and city, and leaves its location groups.
func (self *clientScoreCountryReserve) targetRows(rows []clientScoreSourceRow) []clientScoreSourceRow {
	if len(self.servingClientIds) == 0 {
		return rows
	}
	return slices.DeleteFunc(rows, func(row clientScoreSourceRow) bool {
		return row.locationGroup && self.servingClientIds[row.score.ClientId]
	})
}

// One line for the export's log.
func (self *clientScoreCountryReserve) logSummary() string {
	if self.providers <= 0 {
		return "off (egress_index.country_reserve_providers is not positive)"
	}
	return fmt.Sprintf(
		"%d providers per country; %d countries on reserve with %d providers, %d more checked",
		self.providers, len(self.countryCounts), len(self.servingClientIds), len(self.checkedClientIds),
	)
}

// Replaces the reserve with the export's, until expireTime. A provider new to it is
// admitted to the website checks at once, not with the next eligibility pass.
func setProviderCountryReserve(ctx context.Context, countryReserve *clientScoreCountryReserve, expireTime time.Time) {
	clientIds := []server.Id{}
	servings := []bool{}
	for _, reserve := range []struct {
		clientIds map[server.Id]bool
		serving   bool
	}{
		{clientIds: countryReserve.servingClientIds, serving: true},
		{clientIds: countryReserve.checkedClientIds, serving: false},
	} {
		for clientId := range reserve.clientIds {
			clientIds = append(clientIds, clientId)
			servings = append(servings, reserve.serving)
		}
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM provider_country_reserve
				WHERE NOT (client_id = ANY($1))
			`,
			clientIds,
		))
		addedClientIds := []server.Id{}
		result, err := tx.Query(
			ctx,
			`
				WITH chosen AS (
					SELECT provider.client_id, provider.serving
					FROM unnest($1::uuid[], $2::bool[]) AS provider (client_id, serving)
				), written AS (
					INSERT INTO provider_country_reserve (client_id, serving, expire_time)
					SELECT chosen.client_id, chosen.serving, $3::timestamp FROM chosen
					ON CONFLICT (client_id) DO UPDATE
					SET
						serving = EXCLUDED.serving,
						expire_time = EXCLUDED.expire_time
				)
				-- the statement's snapshot: the rows from before its own write
				SELECT chosen.client_id FROM chosen
				WHERE NOT EXISTS (
					SELECT 1 FROM provider_country_reserve AS previous
					WHERE previous.client_id = chosen.client_id
				)
				ORDER BY chosen.client_id
			`,
			clientIds,
			servings,
			expireTime.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				addedClientIds = append(addedClientIds, clientId)
			}
		})
		for _, clientId := range addedClientIds {
			updateProviderUrlProbeEligibilityForClient(ctx, tx, clientId)
		}
	})
}
