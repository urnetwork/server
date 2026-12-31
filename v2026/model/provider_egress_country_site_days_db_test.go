package model

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// Counts the statements that read a tally, by table and by the day they are given.
type countrySiteDaysTestTrace struct {
	stateLock sync.Mutex
	tableDays map[string]map[any]int
}

func (self *countrySiteDaysTestTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, tallyTable := range []string{providerEgressCountryTrialTallyTable, providerEgressCountryScoredTallyTable} {
		if !strings.Contains(data.SQL, tallyTable) {
			continue
		}
		self.stateLock.Lock()
		if self.tableDays[tallyTable] == nil {
			self.tableDays[tallyTable] = map[any]int{}
		}
		// a statement that is not given a day counts as one of its own
		var day any
		if 0 < len(data.Args) {
			day = data.Args[0]
		}
		self.tableDays[tallyTable][day]++
		self.stateLock.Unlock()
	}
	return ctx
}

func (self *countrySiteDaysTestTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// One site's evidence read through the site's own rows, the reference for the
// read by day. Its providers are the window's distinct ones.
func countrySiteDaysTestReadBySite(ctx context.Context, tallyTable string, key ProviderEgressCountrySiteKey, windowStart time.Time, recentStart time.Time, establishedBy time.Time, excluded []server.Id) map[server.Id]ProviderEgressCountrySiteNetworkEvidence {
	networks := map[server.Id]ProviderEgressCountrySiteNetworkEvidence{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT tally.network_id,
				COALESCE(SUM(tally.paired_load_count) FILTER (WHERE $3::date <= tally.tally_day), 0)::integer,
				COALESCE(SUM(tally.paired_ok_count) FILTER (WHERE $3::date <= tally.tally_day), 0)::integer,
				COALESCE(SUM(tally.expected_ok_sum) FILTER (WHERE $3::date <= tally.tally_day), 0),
				(COUNT(DISTINCT tally.client_id) FILTER (WHERE $3::date <= tally.tally_day AND 0 < tally.paired_load_count))::integer,
				COALESCE(SUM(tally.paired_load_count) FILTER (WHERE $4::date <= tally.tally_day), 0)::integer,
				COALESCE(SUM(tally.paired_ok_count) FILTER (WHERE $4::date <= tally.tally_day), 0)::integer,
				COALESCE(SUM(tally.expected_ok_sum) FILTER (WHERE $4::date <= tally.tally_day), 0)
			FROM `+tallyTable+` AS tally
			JOIN network ON network.network_id = tally.network_id AND network.create_time <= $6
			WHERE tally.name = $1 AND tally.country_code = $2 AND LEAST($3::date, $4::date) <= tally.tally_day
			AND NOT (tally.client_id = ANY($5::uuid[]))
			GROUP BY tally.network_id`,
			key.Name, key.CountryCode, windowStart.UTC().Truncate(24*time.Hour), recentStart.UTC().Truncate(24*time.Hour), excluded, establishedBy.UTC())
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var network ProviderEgressCountrySiteNetworkEvidence
				server.Raise(result.Scan(&network.NetworkId, &network.PairedLoads, &network.PairedOk, &network.ExpectedOk, &network.Providers,
					&network.RecentPairedLoads, &network.RecentPairedOk, &network.RecentExpectedOk))
				networks[network.NetworkId] = network
			}
		})
	})
	return networks
}

// The read by day gives every site the sums its own rows give: with windows that
// start on different days, a provider that changed its network, networks that are
// too young or have no row, excluded providers, a day without rows, and rows of
// sites that are not asked for. Its providers are never more than the distinct
// ones, and as many when every load was made on one day. And it asks the database
// once for each day of each tally, however many sites there are.
func TestCountrySiteEvidenceByDayEqualsTheReadBySite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		today := now.Truncate(24 * time.Hour)
		for d := range 10 {
			if _, err := providerEgressCountryTrialPartitionFamily.EnsureRangeFor(ctx, today.AddDate(0, 0, -d)); err != nil {
				t.Fatal(err)
			}
		}
		establishedBy := now.Add(-ProviderEgressCountrySiteMinNetworkAge)
		recentStart := ProviderEgressCountrySiteRecentStart(now)
		// a fixed seed, so a run replays
		rng := rand.New(rand.NewPCG(12, 27))

		networkIds := []server.Id{}
		for i := range 12 {
			networkId := server.NewId()
			networkIds = append(networkIds, networkId)
			createTime := establishedBy.Add(-24 * time.Hour)
			if i < 2 {
				createTime = establishedBy.Add(time.Microsecond)
			}
			if i == 3 {
				// old enough by nothing
				createTime = establishedBy
			}
			if i == 2 {
				// no network row
				continue
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network (network_id, network_name, admin_user_id, create_time) VALUES ($1, $2, $1, $3)`, networkId, fmt.Sprintf("days-test-%d", i), createTime))
			})
		}
		clientIds := []server.Id{}
		for range 60 {
			clientIds = append(clientIds, server.NewId())
		}
		excluded := []server.Id{clientIds[3], clientIds[17], clientIds[40], server.NewId()}

		insert := func(tallyTable string, key ProviderEgressCountrySiteKey, daysAgo int, client int) {
			network := client % len(networkIds)
			if client%7 == 0 && daysAgo < 3 {
				// the provider changed its network
				network = (network + 5) % len(networkIds)
			}
			loads := rng.IntN(4)
			ok := rng.IntN(loads + 1)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO `+tallyTable+`
					(tally_day, name, country_code, client_id, network_id, load_count, ok_count, paired_load_count, paired_ok_count, expected_ok_sum, update_time)
					VALUES ($1::date, $2, $3, $4, $5, $6::integer + 1, $7, $6::integer, $7, $8, $9)`,
					today.AddDate(0, 0, -daysAgo), key.Name, key.CountryCode, clientIds[client], networkIds[network], loads, ok, float64(rng.IntN(4*loads+1))/4, now))
			})
		}
		site := func(name string, countryCode string) ProviderEgressCountrySiteKey {
			return ProviderEgressCountrySiteKey{Name: name, CountryCode: countryCode}
		}
		type listed struct {
			startDaysAgo int
			scored       bool
		}
		sites := map[ProviderEgressCountrySiteKey]listed{
			site("one", "de"): {startDaysAgo: 7}, site("one", "fr"): {startDaysAgo: 5}, site("two", "de"): {startDaysAgo: 2},
			site("new", "de"): {startDaysAgo: 0}, site("drawn", "de"): {startDaysAgo: 7, scored: true}, site("empty", "de"): {startDaysAgo: 7},
		}
		for key, site := range sites {
			if key.Name == "empty" {
				continue
			}
			tallyTable := providerEgressCountryTrialTallyTable
			if site.scored {
				tallyTable = providerEgressCountryScoredTallyTable
			}
			for daysAgo := range 9 {
				// nobody loaded anything four days ago
				if daysAgo == 4 {
					continue
				}
				for client := range clientIds {
					if rng.IntN(3) != 0 {
						insert(tallyTable, key, daysAgo, client)
					}
				}
			}
		}
		oneDay := site("one-day", "de")
		for client := range clientIds {
			insert(providerEgressCountryTrialTallyTable, oneDay, 1, client)
			// a site the catalog no longer lists, and a listed name in another country
			insert(providerEgressCountryTrialTallyTable, site("unlisted", "de"), 1, client)
			insert(providerEgressCountryTrialTallyTable, site("two", "at"), 1, client)
		}
		sites[oneDay] = listed{startDaysAgo: 7}

		starts, scored := map[ProviderEgressCountrySiteKey]time.Time{}, map[ProviderEgressCountrySiteKey]bool{}
		for key, site := range sites {
			starts[key] = now.AddDate(0, 0, -site.startDaysAgo)
			scored[key] = site.scored
		}
		trace := &countrySiteDaysTestTrace{tableDays: map[string]map[any]int{}}
		scope, err := server.NewTestPgQueryScope(ctx, trace)
		if err != nil {
			t.Fatal(err)
		}
		evidence := GetProviderEgressCountrySiteEvidence(ctx, starts, scored, recentStart, establishedBy, excluded)
		if err := scope.Close(); err != nil {
			t.Fatal(err)
		}
		for _, tallyTable := range []string{providerEgressCountryTrialTallyTable, providerEgressCountryScoredTallyTable} {
			days := trace.tableDays[tallyTable]
			if len(days) != 8 {
				t.Errorf("%s was read for %d days, want 8", tallyTable, len(days))
			}
			for day, count := range days {
				if _, ok := day.(time.Time); !ok || count != 1 {
					t.Errorf("%s was read by %d statements for the day %v, want one a day", tallyTable, count, day)
				}
			}
		}
		compared := 0
		for key, site := range sites {
			tallyTable := providerEgressCountryTrialTallyTable
			if site.scored {
				tallyTable = providerEgressCountryScoredTallyTable
			}
			want := countrySiteDaysTestReadBySite(ctx, tallyTable, key, starts[key], recentStart, establishedBy, excluded)
			if len(evidence[key]) != len(want) || (key.Name != "empty") != (0 < len(want)) {
				t.Errorf("%s: %d networks by day and %d by site", key, len(evidence[key]), len(want))
			}
			for _, network := range evidence[key] {
				reference := want[network.NetworkId]
				if reference.Providers < network.Providers || (key == oneDay && network.Providers != reference.Providers) {
					t.Errorf("%s: %d providers by day and %d distinct", key, network.Providers, reference.Providers)
				}
				reference.Providers = network.Providers
				if network != reference {
					t.Errorf("%s: by day %+v, by site %+v", key, network, reference)
				}
				compared++
			}
		}
		for key := range evidence {
			if _, ok := sites[key]; !ok {
				t.Errorf("%s was not asked for", key)
			}
		}
		// the rows hold each excluded provider and each network the age decides on,
		// and the evidence only the networks that are old enough
		server.Db(ctx, func(conn server.PgConn) {
			for i, excludedId := range excluded[:3] {
				var pairs int
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(SUM(paired_load_count), 0)::integer FROM provider_egress_country_trial_tally WHERE client_id = $1`, excludedId).Scan(&pairs))
				if pairs == 0 {
					t.Errorf("excluded provider %d has no pairs", i)
				}
			}
			for i, networkId := range networkIds[:4] {
				var pairs int
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(SUM(paired_load_count), 0)::integer FROM provider_egress_country_trial_tally WHERE network_id = $1`, networkId).Scan(&pairs))
				counted := slices.ContainsFunc(evidence[site("one", "de")], func(network ProviderEgressCountrySiteNetworkEvidence) bool {
					return network.NetworkId == networkId
				})
				if pairs == 0 || counted != (i == 3) {
					t.Errorf("network %d has %d pairs and counts %t", i, pairs, counted)
				}
			}
		})
		if compared < 40 {
			t.Errorf("only %d networks compared", compared)
		}

		// networks whose age cannot be read are not evidence: the read ends
		rename := func(from string, to string) {
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to)) })
		}
		rename("network", "network_test_gone")
		raised := func() (raised any) {
			defer func() { raised = recover() }()
			GetProviderEgressCountrySiteEvidence(ctx, starts, scored, recentStart, establishedBy, excluded)
			return nil
		}()
		rename("network_test_gone", "network")
		if raised == nil {
			t.Error("evidence was returned without the networks' age")
		}
	})
}

// The plan that a connection keeps for later days hashes both lists, on a day the
// planner knows nothing about, and a statement ends at its limit. Without the
// setting the kept plan has a nested loop, which compares every row with every
// excluded provider. Neither setting stays with the connection.
func TestCountrySiteEvidenceDayIsReadWithoutANestedLoop(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		show := func(tx server.PgTx, setting string) string {
			var value string
			server.Raise(tx.QueryRow(ctx, `SELECT current_setting($1)`, setting).Scan(&value))
			return value
		}
		for i, tallyTable := range []string{providerEgressCountryTrialTallyTable, providerEgressCountryScoredTallyTable} {
			plan := func(tx server.PgTx, name string) string {
				lines := []string{}
				results, err := tx.Conn().PgConn().Exec(ctx, `
					SET LOCAL plan_cache_mode = force_generic_plan;
					PREPARE `+name+` (date, varchar[], varchar[], uuid[]) AS `+providerEgressCountryTallyDaySql(tallyTable)+`;
					EXPLAIN (COSTS OFF) EXECUTE `+name+`('2026-12-26', '{one,two}', '{de,fr}', '{`+server.NewId().String()+`}');
					DEALLOCATE `+name).ReadAll()
				server.Raise(err)
				for _, result := range results {
					for _, row := range result.Rows {
						lines = append(lines, string(row[0]))
					}
				}
				return strings.Join(lines, "\n")
			}
			providerEgressCountryTallyTx(ctx, func(tx server.PgTx) {
				if limit := show(tx, "statement_timeout"); limit != "20s" {
					t.Errorf("a statement may take %s", limit)
				}
				if kept := plan(tx, fmt.Sprintf("country_day_%d", i)); strings.Contains(kept, "Nested Loop") || strings.Count(kept, "Hash") < 2 {
					t.Errorf("%s:\n%s", tallyTable, kept)
				}
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_nestloop = on`))
				if unset := plan(tx, fmt.Sprintf("country_day_unset_%d", i)); !strings.Contains(unset, "Nested Loop") {
					t.Errorf("%s has no nested loop without the setting:\n%s", tallyTable, unset)
				}
			})
			server.Tx(ctx, func(tx server.PgTx) {
				if loops, limit := show(tx, "enable_nestloop"), show(tx, "statement_timeout"); loops != "on" || limit == "20s" {
					t.Errorf("the settings stayed: enable_nestloop %s, statement_timeout %s", loops, limit)
				}
			})
		}
	})
}
