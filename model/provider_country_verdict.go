// The country verdicts that act (owner decision 2026-12-30: "Act on confirmed pings";
// the rule of 2026-12-23; FP2FIX.md, "The country verdicts").
//
// A provider is listed in the country an address lookup names. The derivation's country
// check (taskworker/work/derive_location_country_check.go) measures whether its pings
// allow that country. Where they do not, and the verdict is confirmed, the provider is
// moved to the country its pings place it in, or dropped when they place it in none for
// certain. One rule holds for every provider: how it reaches the internet, whose network
// it is of and what its address is registered as are not asked.
//
// provider_country_verdict holds the verdicts that act. The derivation replaces them
// with every run, at most country_verdicts_per_round new ones a run, and takes one back
// with the first run whose pings agree with the listed country again
// (taskworker/work/derive_location_country_action.go). A verdict never changes where a
// connection is listed, which the next derivation starts from: it acts on what the
// score export reads.
//
// The export decides anew each time which of them are in force:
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
// that names it is still answered, so who has it keeps it until they change it. A moved
// one is listed in its measured country alone, in no region, city or location group: the
// pings name a country. in_force carries the export's decision to every other reader.
//
// A unique exit is its address, so a provider with a verdict in force is drawn for one
// only where its address is in its measured country (filterUniqueExitCandidates). A proxy
// that has a dropped or a moved provider keeps it.
package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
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
// off: the next export has none in force.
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

// Sets in_force for the verdicts the export decided, inForce naming those that are. A
// verdict that a derivation has changed since the export read it is left as it is, not
// in force.
func setProviderCountryVerdictsInForce(ctx context.Context, decided []*ProviderCountryVerdict, inForce map[server.Id]string) {
	if len(decided) == 0 {
		return
	}
	clientIds := []server.Id{}
	listedCountryCodes := []string{}
	measuredCountryCodes := []string{}
	inForces := []bool{}
	for _, verdict := range decided {
		_, ok := inForce[verdict.ClientId]
		clientIds = append(clientIds, verdict.ClientId)
		listedCountryCodes = append(listedCountryCodes, verdict.ListedCountryCode)
		measuredCountryCodes = append(measuredCountryCodes, verdict.MeasuredCountryCode)
		inForces = append(inForces, ok)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE provider_country_verdict
				SET in_force = decided.in_force
				FROM unnest($1::uuid[], $2::text[], $3::text[], $4::bool[])
					AS decided (client_id, listed_country_code, measured_country_code, in_force)
				WHERE
					provider_country_verdict.client_id = decided.client_id AND
					provider_country_verdict.listed_country_code = decided.listed_country_code AND
					provider_country_verdict.measured_country_code = decided.measured_country_code AND
					provider_country_verdict.in_force <> decided.in_force
			`,
			clientIds,
			listedCountryCodes,
			measuredCountryCodes,
			inForces,
		))
	})
}

// The providers of clientIds with a verdict in force, or all of them when clientIds is
// nil, with their measured country, "" for a dropped one. The filter reads them with its
// other evidence (providerCountFilter.countryVerdicts).
func getProviderCountryVerdictsInForce(ctx context.Context, clientIds []server.Id, now time.Time) map[server.Id]string {
	return getProviderCountryVerdictsInForceIn(ctx, providerEvidenceOwnDb, clientIds, now)
}

// The same read on db.
func getProviderCountryVerdictsInForceIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id, now time.Time) map[server.Id]string {
	verdicts := map[server.Id]string{}
	if clientIds != nil && len(clientIds) == 0 {
		return verdicts
	}
	db(ctx, func(conn server.PgCanQuery) {
		read := func(query string, args ...any) {
			result, err := conn.Query(ctx, query, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var measuredCountryCode string
					server.Raise(result.Scan(&clientId, &measuredCountryCode))
					verdicts[clientId] = measuredCountryCode
				}
			})
		}
		if clientIds == nil {
			read(`SELECT client_id, measured_country_code FROM provider_country_verdict WHERE in_force AND expire_time > $1`, now.UTC())
			return
		}
		read(`SELECT client_id, measured_country_code FROM provider_country_verdict WHERE client_id = ANY($1) AND in_force AND expire_time > $2`, clientIds, now.UTC())
	})
	return verdicts
}

// Whether a verdict in force dropped the provider or moved it to another country than the
// given one, for a reader that offers a provider by its address
// (filterUniqueExitCandidates).
func providerCountryVerdictAwayFromSql(clientIdExpression string, countryCodeExpression string, nowExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_country_verdict AS country_verdict
		WHERE
			country_verdict.client_id = %s AND
			country_verdict.in_force AND
			country_verdict.measured_country_code <> lower(%s) AND
			country_verdict.expire_time > %s
	)`, clientIdExpression, countryCodeExpression, nowExpression)
}

// The same of the filter's verdicts.
func (self providerCountFilter) countryVerdictAwayFrom(clientId server.Id, countryCode string) bool {
	measuredCountryCode, ok := self.countryVerdicts[clientId]
	return ok && measuredCountryCode != strings.ToLower(countryCode)
}

// Whether a verdict in force drops the provider.
func (self providerCountFilter) droppedByCountry(clientId server.Id) bool {
	measuredCountryCode, ok := self.countryVerdicts[clientId]
	return ok && measuredCountryCode == ""
}

// The row as the location counts count it: a provider moved by a verdict in force at its
// measured country, in all three columns, as a provider located in a country alone is
// stored. Any other is unchanged.
func (self providerCountFilter) verdictCountRow(row providerCountRow, countryLocationIds map[string]server.Id) providerCountRow {
	measuredCountryCode := self.countryVerdicts[row.clientId]
	if measuredCountryCode == "" {
		return row
	}
	locationId, ok := countryLocationIds[measuredCountryCode]
	if !ok {
		return row
	}
	row.cityLocationId, row.regionLocationId, row.countryLocationId = locationId, locationId, locationId
	row.claimedCountryCode = &measuredCountryCode
	return row
}

// What one export makes of the verdicts.
type clientScoreCountryVerdicts struct {
	// the measured country of the providers with a verdict in force, "" for dropped
	inForce map[server.Id]string
	// the verdicts the export decided: those of the providers it exports
	decided []*ProviderCountryVerdict
	// those not in force: the country would keep too few, or the provider is listed in
	// another country than the one its pings ruled out, or the measured country has no
	// location to list it at
	heldByFloor     int
	listedElsewhere int

	countryLocationIds map[string]server.Id
}

// The state labels of a verdict, as the supply publishes them.
const (
	clientScoreCountryVerdictMoved           = "moved"
	clientScoreCountryVerdictDropped         = "dropped"
	clientScoreCountryVerdictHeldByFloor     = "held_by_floor"
	clientScoreCountryVerdictListedElsewhere = "listed_elsewhere"
)

// Decides which verdicts are in force and the country reserve beside them, from the
// export's rows before any provider leaves them. The filter has its evidence and its
// URL-success guard; what it holds of the last export's verdicts and reserve is not
// read. The reserve goes first: a country counts what it offers with it.
func newClientScoreCountryVerdicts(
	rows []clientScoreSourceRow,
	verdicts map[server.Id]*ProviderCountryVerdict,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
	countryLocationIds map[string]server.Id,
) (*clientScoreCountryVerdicts, *clientScoreCountryReserve) {
	self := &clientScoreCountryVerdicts{
		inForce:            map[server.Id]string{},
		decided:            []*ProviderCountryVerdict{},
		countryLocationIds: countryLocationIds,
	}
	countFilter.countryVerdicts = nil
	countFilter.countryReserve = nil
	reserveOf := func(targetRows []clientScoreSourceRow) *clientScoreCountryReserve {
		countFilter.countryVerdicts = self.inForce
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
		if _, ok := countryLocationIds[verdict.MeasuredCountryCode]; !ok && verdict.MeasuredCountryCode != "" ||
			normalizeCountryCode(row.egress.publishedCountryCode) != verdict.ListedCountryCode {
			self.listedElsewhere += 1
			continue
		}
		self.inForce[clientId] = verdict.MeasuredCountryCode
		if offeredFromReserve[clientId] || countFilter.isCountrySupply(row, egressSettings) {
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

	// A provider that stays leaves the country it would have moved to, so each round
	// looks at every country again. Each takes at least one verdict out of force.
	for {
		targetRows := self.targetRows(rows)
		reserve := reserveOf(targetRows)
		counts := self.offeredCounts(targetRows, listedSupplies, reserve, countFilter, egressSettings)
		held := 0
		for country, supplies := range listedSupplies {
			missing := providerCountryVerdictMinProviders - counts[country]
			for 0 < missing && 0 < len(supplies) {
				delete(self.inForce, supplies[0].ClientId)
				supplies = supplies[1:]
				missing -= 1
				held += 1
			}
			listedSupplies[country] = supplies
		}
		if held == 0 {
			return self, reserve
		}
		self.heldByFloor += held
	}
}

// What the countries offer by targetRows, with the verdicts in force and the reserve,
// counted no further than the number they keep.
func (self *clientScoreCountryVerdicts) offeredCounts(
	targetRows []clientScoreSourceRow,
	countries map[string][]*ProviderCountryVerdict,
	reserve *clientScoreCountryReserve,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
) map[string]int {
	countFilter.countryVerdicts = self.inForce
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

// The rows as the export maps them to its targets: a moved provider at its measured
// country alone, and out of its location groups. A dropped one keeps its rows for the
// requests that name it, and joins no target.
func (self *clientScoreCountryVerdicts) targetRows(rows []clientScoreSourceRow) []clientScoreSourceRow {
	if len(self.inForce) == 0 {
		return rows
	}
	targetRows := make([]clientScoreSourceRow, 0, len(rows))
	for _, row := range rows {
		if measuredCountryCode, ok := self.inForce[row.score.ClientId]; ok && measuredCountryCode == "" {
			row.namedOnly = true
		} else if ok {
			if row.locationGroup {
				continue
			}
			locationId := self.countryLocationIds[measuredCountryCode]
			egress := *row.egress
			egress.publishedCountryCode = &measuredCountryCode
			row.cityId, row.regionId, row.countryId, row.egress = &locationId, &locationId, &locationId, &egress
		}
		targetRows = append(targetRows, row)
	}
	return targetRows
}

// The verdicts by state, every state included.
func (self *clientScoreCountryVerdicts) stateCounts() map[string]int {
	counts := map[string]int{
		clientScoreCountryVerdictMoved:           0,
		clientScoreCountryVerdictDropped:         0,
		clientScoreCountryVerdictHeldByFloor:     self.heldByFloor,
		clientScoreCountryVerdictListedElsewhere: self.listedElsewhere,
	}
	for _, measuredCountryCode := range self.inForce {
		if measuredCountryCode == "" {
			counts[clientScoreCountryVerdictDropped] += 1
		} else {
			counts[clientScoreCountryVerdictMoved] += 1
		}
	}
	return counts
}

// One line for the export's log.
func (self *clientScoreCountryVerdicts) logSummary() string {
	counts := self.stateCounts()
	return fmt.Sprintf(
		"%d providers moved and %d dropped by their pings; %d kept where the country would have fewer than %d, %d listed elsewhere by now",
		counts[clientScoreCountryVerdictMoved],
		counts[clientScoreCountryVerdictDropped],
		counts[clientScoreCountryVerdictHeldByFloor],
		providerCountryVerdictMinProviders,
		counts[clientScoreCountryVerdictListedElsewhere],
	)
}
