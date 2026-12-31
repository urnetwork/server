// The country verdicts of the pings (owner decision 2026-12-30: "Act on confirmed pings";
// the rule of 2026-12-23; FP2FIX.md, "The real country").
//
// A provider is listed in the country an address lookup names. The derivation's country
// check (taskworker/work/derive_location_country_check.go) measures whether its pings
// allow that country. Where they do not, and the verdict is confirmed, it acts: one that
// names another country is the provider's real country (provider_real_country.go), and
// one that names none drops the provider. One rule holds for every provider: how it
// reaches the internet, whose network it is of and what its address is registered as are
// not asked.
//
// provider_country_verdict holds the verdicts that act. The derivation replaces them
// with every run, at most country_verdicts_per_round new ones a run, and takes one back
// with the first run whose pings agree with the listed country again
// (taskworker/work/derive_location_country_action.go).
//
// What this file does is the drop. The score export decides anew each time which
// providers are dropped (in_force):
//
//   - only while the provider is listed in the country its pings ruled out. One that
//     has come to another address, or that a relisting moved, is judged there first;
//   - never where the country would be left with fewer than
//     providerCountryVerdictMinProviders providers on offer. The country reserve
//     (provider_country_reserve.go) fills such a country first, and only then the
//     providers whose verdicts are the newest stay.
//
// A provider that offers itself to its own network alone stays where it is: nobody else
// is told its country.
//
// A dropped provider is in no search and no count. It is no hard exclusion: a request
// that names it is still answered, so who has it keeps it until they change it, a proxy
// with a unique exit there too. It is drawn for no new one (filterUniqueExitCandidates).
package model

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
)

const (
	// How long a verdict acts without a run that finds it again. A provider that stops
	// pinging, or whose pings no longer say anything, keeps its verdict this long.
	ProviderCountryVerdictMaxAge = 3 * 24 * time.Hour

	// the providers on offer a country keeps whatever its pings say
	providerCountryVerdictMinProviders = 3
)

// A provider whose pings contradict the country it is listed in, and since when that
// acts. The countries are lower case.
type ProviderCountryVerdict struct {
	ClientId          server.Id
	ListedCountryCode string
	// "" when the pings only rule the listed country out
	MeasuredCountryCode string
	// the run that made it act
	ActTime time.Time
	// the last run whose pings contradicted the listed country
	LastTime time.Time
}

// The most providers whose country one derivation changes. Zero turns the verdicts
// off: the next export drops nobody, and the next run of the real country's task takes
// every real country back.
func ProviderCountryVerdictsPerRound() int {
	return egressIndexSettings().CountryVerdictsPerRound
}

// The verdicts that act, by provider, those past their expire time included: the
// derivation ends them, and counts them.
func GetProviderCountryVerdicts(ctx context.Context) map[server.Id]*ProviderCountryVerdict {
	return getProviderCountryVerdictsExpiringAfter(ctx, time.Time{})
}

func getProviderCountryVerdictsExpiringAfter(ctx context.Context, expireTime time.Time) map[server.Id]*ProviderCountryVerdict {
	verdicts := map[server.Id]*ProviderCountryVerdict{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT client_id, listed_country_code, measured_country_code, act_time, last_time
			FROM provider_country_verdict
			WHERE expire_time > $1
			`,
			expireTime.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				verdict := &ProviderCountryVerdict{}
				server.Raise(result.Scan(
					&verdict.ClientId,
					&verdict.ListedCountryCode,
					&verdict.MeasuredCountryCode,
					&verdict.ActTime,
					&verdict.LastTime,
				))
				verdicts[verdict.ClientId] = verdict
			}
		})
	})
	return verdicts
}

// Replaces the verdicts that act. One that names the same countries as before stays in
// force; any other waits for the next score export.
func SetProviderCountryVerdicts(ctx context.Context, verdicts []*ProviderCountryVerdict) {
	clientIds := []server.Id{}
	listedCountryCodes := []string{}
	measuredCountryCodes := []string{}
	actTimes := []time.Time{}
	lastTimes := []time.Time{}
	expireTimes := []time.Time{}
	for _, verdict := range verdicts {
		clientIds = append(clientIds, verdict.ClientId)
		listedCountryCodes = append(listedCountryCodes, verdict.ListedCountryCode)
		measuredCountryCodes = append(measuredCountryCodes, verdict.MeasuredCountryCode)
		actTimes = append(actTimes, verdict.ActTime.UTC())
		lastTimes = append(lastTimes, verdict.LastTime.UTC())
		expireTimes = append(expireTimes, verdict.LastTime.Add(ProviderCountryVerdictMaxAge).UTC())
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM provider_country_verdict
				WHERE NOT (client_id = ANY($1))
			`,
			clientIds,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO provider_country_verdict (
					client_id,
					listed_country_code,
					measured_country_code,
					act_time,
					last_time,
					expire_time,
					in_force
				)
				SELECT verdict.*, false
				FROM unnest($1::uuid[], $2::text[], $3::text[], $4::timestamp[], $5::timestamp[], $6::timestamp[]) AS verdict
				ON CONFLICT (client_id) DO UPDATE
				SET
					listed_country_code = EXCLUDED.listed_country_code,
					measured_country_code = EXCLUDED.measured_country_code,
					act_time = EXCLUDED.act_time,
					last_time = EXCLUDED.last_time,
					expire_time = EXCLUDED.expire_time,
					in_force = provider_country_verdict.in_force AND
						provider_country_verdict.listed_country_code = EXCLUDED.listed_country_code AND
						provider_country_verdict.measured_country_code = EXCLUDED.measured_country_code
			`,
			clientIds,
			listedCountryCodes,
			measuredCountryCodes,
			actTimes,
			lastTimes,
			expireTimes,
		))
	})
}

// Sets in_force for the verdicts the export decided, those of dropped being in force. A
// verdict that a derivation has changed since the export read it is left as it is, not in
// force.
func setProviderCountryDropsInForce(ctx context.Context, decided []*ProviderCountryVerdict, dropped map[server.Id]bool) {
	if len(decided) == 0 {
		return
	}
	clientIds := []server.Id{}
	listedCountryCodes := []string{}
	inForces := []bool{}
	for _, verdict := range decided {
		clientIds = append(clientIds, verdict.ClientId)
		listedCountryCodes = append(listedCountryCodes, verdict.ListedCountryCode)
		inForces = append(inForces, dropped[verdict.ClientId])
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE provider_country_verdict
				SET in_force = decided.in_force
				FROM unnest($1::uuid[], $2::text[], $3::bool[])
					AS decided (client_id, listed_country_code, in_force)
				WHERE
					provider_country_verdict.client_id = decided.client_id AND
					provider_country_verdict.listed_country_code = decided.listed_country_code AND
					provider_country_verdict.measured_country_code = '' AND
					provider_country_verdict.in_force <> decided.in_force
			`,
			clientIds,
			listedCountryCodes,
			inForces,
		))
	})
}

// The verdicts that act and name no country, for the score export.
func getProviderCountryDrops(ctx context.Context, now time.Time) map[server.Id]*ProviderCountryVerdict {
	drops := map[server.Id]*ProviderCountryVerdict{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				verdict.client_id,
				verdict.listed_country_code,
				verdict.act_time,
				verdict.last_time
			FROM provider_country_verdict AS verdict
			WHERE verdict.measured_country_code = '' AND verdict.expire_time > $1
			`,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				verdict := &ProviderCountryVerdict{}
				server.Raise(result.Scan(&verdict.ClientId, &verdict.ListedCountryCode, &verdict.ActTime, &verdict.LastTime))
				drops[verdict.ClientId] = verdict
			}
		})
	})
	return drops
}

// The dropped providers of clientIds, or all of them when clientIds is nil. The filter
// reads them with its other evidence (providerCountFilter.countryDrops).
func getProviderCountryDropsInForce(ctx context.Context, clientIds []server.Id, now time.Time) map[server.Id]bool {
	return getProviderCountryDropsInForceIn(ctx, providerEvidenceOwnDb, clientIds, now)
}

// The same read on db.
func getProviderCountryDropsInForceIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id, now time.Time) map[server.Id]bool {
	drops := map[server.Id]bool{}
	if clientIds != nil && len(clientIds) == 0 {
		return drops
	}
	db(ctx, func(conn server.PgCanQuery) {
		read := func(query string, args ...any) {
			result, err := conn.Query(ctx, query, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					server.Raise(result.Scan(&clientId))
					drops[clientId] = true
				}
			})
		}
		if clientIds == nil {
			read(`SELECT client_id FROM provider_country_verdict WHERE in_force AND expire_time > $1`, now.UTC())
			return
		}
		read(`SELECT client_id FROM provider_country_verdict WHERE client_id = ANY($1) AND in_force AND expire_time > $2`, clientIds, now.UTC())
	})
	return drops
}

// Whether the pings dropped the provider, for a reader that offers a provider by itself
// (filterUniqueExitCandidates).
func providerCountryDroppedSql(clientIdExpression string, nowExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_country_verdict AS country_verdict
		WHERE
			country_verdict.client_id = %s AND
			country_verdict.in_force AND
			country_verdict.expire_time > %s
	)`, clientIdExpression, nowExpression)
}

// What one export makes of the verdicts that name no country.
type clientScoreCountryDrops struct {
	// the dropped providers
	clientIds map[server.Id]bool
	// the verdicts the export decided: those of the providers it exports
	decided []*ProviderCountryVerdict
	// those not in force: the country would keep too few, or the provider is listed in
	// another country than the one its pings ruled out
	heldByFloor     int
	listedElsewhere int
}

// The state labels of a verdict, as the supply publishes them.
const (
	clientScoreCountryDropDropped         = "dropped"
	clientScoreCountryDropHeldByFloor     = "held_by_floor"
	clientScoreCountryDropListedElsewhere = "listed_elsewhere"
)

// Decides which providers are dropped and the country reserve beside them, from the
// export's rows before any provider leaves them. The filter has its evidence and its
// URL-success guard; what it holds of the last export's drops and reserve is not read.
// The reserve goes first: a country counts what it offers with it.
func newClientScoreCountryDrops(
	rows []clientScoreSourceRow,
	verdicts map[server.Id]*ProviderCountryVerdict,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
) (*clientScoreCountryDrops, *clientScoreCountryReserve) {
	self := &clientScoreCountryDrops{
		clientIds: map[server.Id]bool{},
		decided:   []*ProviderCountryVerdict{},
	}
	countFilter.countryDrops = nil
	countFilter.countryReserve = nil
	reserveOf := func(targetRows []clientScoreSourceRow) *clientScoreCountryReserve {
		countFilter.countryDrops = self.clientIds
		return newClientScoreCountryReserve(targetRows, countFilter, egressSettings)
	}

	if egressSettings.CountryVerdictsPerRound <= 0 {
		for _, verdict := range verdicts {
			self.decided = append(self.decided, verdict)
		}
		return self, reserveOf(rows)
	}

	// the listed countries, with the verdicts that would act there, each of a provider
	// that the country offers without it, from its reserve included
	offeredFromReserve := reserveOf(rows).servingClientIds
	listedSupplies := map[string][]*ProviderCountryVerdict{}
	seenClientIds := map[server.Id]bool{}
	for _, row := range rows {
		clientId := row.score.ClientId
		verdict := verdicts[clientId]
		if verdict == nil || row.locationGroup || seenClientIds[clientId] {
			continue
		}
		seenClientIds[clientId] = true
		self.decided = append(self.decided, verdict)
		if row.score.NetworkOnly {
			continue
		}
		if normalizeCountryCode(row.egress.publishedCountryCode) != verdict.ListedCountryCode {
			self.listedElsewhere += 1
			continue
		}
		// asked before the drop, which the filter reads: a dropped one is no supply
		offered := offeredFromReserve[clientId] || countFilter.isCountrySupply(row, egressSettings)
		self.clientIds[clientId] = true
		if offered {
			listedSupplies[verdict.ListedCountryCode] = append(listedSupplies[verdict.ListedCountryCode], verdict)
		}
	}
	// the newest verdict stays first where a country would keep too few
	for _, supplies := range listedSupplies {
		slices.SortFunc(supplies, func(a *ProviderCountryVerdict, b *ProviderCountryVerdict) int {
			if d := b.ActTime.Compare(a.ActTime); d != 0 {
				return d
			}
			return a.ClientId.Cmp(b.ClientId)
		})
	}

	// A drop takes nothing from another country. One that is not made gives its
	// country one provider more, from the reserve or beside it, so each country is
	// counted once, and the reserve chosen again for who stays.
	reserve := reserveOf(self.targetRows(rows))
	counts := self.offeredCounts(self.targetRows(rows), listedSupplies, reserve, countFilter, egressSettings)
	for country, supplies := range listedSupplies {
		missing := max(0, providerCountryVerdictMinProviders-counts[country])
		for _, verdict := range supplies[:min(missing, len(supplies))] {
			delete(self.clientIds, verdict.ClientId)
			self.heldByFloor += 1
		}
	}
	if 0 < self.heldByFloor {
		reserve = reserveOf(self.targetRows(rows))
	}
	return self, reserve
}

// What the countries offer by targetRows, without the dropped providers and with the
// reserve, counted no further than the number they keep.
func (self *clientScoreCountryDrops) offeredCounts(
	targetRows []clientScoreSourceRow,
	countries map[string][]*ProviderCountryVerdict,
	reserve *clientScoreCountryReserve,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
) map[string]int {
	countFilter.countryDrops = self.clientIds
	counts := map[string]int{}
	for country := range countries {
		counts[country] = reserve.countryCounts[country]
	}
	if len(countries) == 0 {
		return counts
	}
	seenClientIds := map[server.Id]bool{}
	for _, row := range targetRows {
		if row.locationGroup || row.score.NetworkOnly {
			continue
		}
		country := normalizeCountryCode(row.egress.publishedCountryCode)
		if count, ok := counts[country]; !ok || providerCountryVerdictMinProviders <= count || seenClientIds[row.score.ClientId] {
			continue
		}
		seenClientIds[row.score.ClientId] = true
		if countFilter.isCountrySupply(row, egressSettings) {
			counts[country] += 1
		}
	}
	return counts
}

// The rows as the export maps them to its targets: a dropped provider keeps its rows for
// the requests that name it, and joins no target.
func (self *clientScoreCountryDrops) targetRows(rows []clientScoreSourceRow) []clientScoreSourceRow {
	if len(self.clientIds) == 0 {
		return rows
	}
	targetRows := slices.Clone(rows)
	for i, row := range targetRows {
		targetRows[i].namedOnly = row.namedOnly || self.clientIds[row.score.ClientId]
	}
	return targetRows
}

// The verdicts by state, every state included.
func (self *clientScoreCountryDrops) stateCounts() map[string]int {
	return map[string]int{
		clientScoreCountryDropDropped:         len(self.clientIds),
		clientScoreCountryDropHeldByFloor:     self.heldByFloor,
		clientScoreCountryDropListedElsewhere: self.listedElsewhere,
	}
}

// One line for the export's log.
func (self *clientScoreCountryDrops) logSummary() string {
	return fmt.Sprintf(
		"%d providers dropped by their pings; %d kept where the country would have fewer than %d, %d listed elsewhere by now",
		len(self.clientIds),
		self.heldByFloor,
		providerCountryVerdictMinProviders,
		self.listedElsewhere,
	)
}
