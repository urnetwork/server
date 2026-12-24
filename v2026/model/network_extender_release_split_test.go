package model

// The gated tier's ledger keeps a client's rows without a country, and a
// country's counts without a client (owner, 2026-12-11): a release keeps its
// identity and a block report its client, while the per-country cap and the
// blocked state count rows of the record, the country and the day or hour,
// under a random id. An identity or a network is counted for a record once in
// its window, in the country it first asks from; the rows the release before
// kept with a country count as they did until they are replaced. Needs the
// test database (server.DefaultTestEnv).

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A count table's rows of the record, by country.
func testExtenderCountryCounts(t testing.TB, ctx context.Context, table string, extenderId server.Id) map[string]int {
	t.Helper()
	counts := map[string]int{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT country_code, COUNT(*) FROM `+table+` WHERE extender_id = $1 GROUP BY country_code`, extenderId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var countryCode string
				var count int
				server.Raise(result.Scan(&countryCode, &count))
				counts[countryCode] = count
			}
		})
	})
	return counts
}

// The rows of a ledger table that keep a country beside a client.
func testExtenderKeptCountryCount(t testing.TB, ctx context.Context, table string) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE country_code != ''`).Scan(&count))
	})
	return
}

// A count table names no client: its columns, its ids random (version 4), and
// its time cut to `unit`.
func testExtenderCountTableNamesNoClient(t testing.TB, ctx context.Context, table string, timeColumn string, unit string) {
	t.Helper()
	var columns []string
	random := false
	cut := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT array_agg(attname::text ORDER BY attnum)
				FROM pg_attribute
				WHERE attrelid = to_regclass('public.`+table+`') AND 0 < attnum AND NOT attisdropped
			`,
		).Scan(&columns))
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					COALESCE(bool_and(get_byte(uuid_send(count_id), 6) >> 4 = 4), false),
					COALESCE(bool_and(`+timeColumn+` = date_trunc('`+unit+`', `+timeColumn+`)), false)
				FROM `+table,
		).Scan(&random, &cut))
	})
	if want := []string{"count_id", "extender_id", "country_code", timeColumn}; !slices.Equal(columns, want) {
		t.Fatalf("%s keeps %v, want %v", table, columns, want)
	}
	if !random || !cut {
		t.Fatalf("%s: random ids %t, times cut to the %s %t", table, random, unit, cut)
	}
}

// Sets when the ledger split's migration completed, which the hourly
// replacement waits two days from.
func testExtenderSplitMigratedAt(t testing.TB, ctx context.Context, sql string) {
	t.Helper()
	var updated int64
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, server.ExtenderLedgerSplitSchemaVersion()))
		updated = tag.RowsAffected()
	})
	if updated == 0 {
		t.Fatal("the migration has no success row in migration_audit")
	}
}

func TestExtenderReleaseLedgerKeepsNoCountryBesideAnIdentity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clock := newTestReleaseClock()
		route := newTestReleaseRoute(ctx, clock, func(settings *connect.ExtenderReleaseSettings) {
			settings.MaxClientsPerExtenderPerCountry = 2
		})
		keyHex, extenderId := testGatedReleaseExtender(t, ctx, 1, "", 4)
		identity := func(name string) []byte {
			return []byte("synthetic-split-identity-" + name)
		}
		release := func(name string, countryCode string) *connect.ExtenderReleaseResult {
			t.Helper()
			result, err := route.release(&connect.ExtenderReleaseRequest{
				Identity:           identity(name),
				IdentityCreateTime: clock.Now().Add(-60 * 24 * time.Hour),
				Vantage:            "198.51.100.0/24",
				CountryCode:        countryCode,
			})
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		given := func(name string, countryCode string) {
			t.Helper()
			if result := release(name, countryCode); !slices.Equal(result.KeyHexes, []string{keyHex}) {
				t.Fatalf("%s in %s: %+v, want the record", name, countryCode, result)
			}
		}
		refused := func(name string, countryCode string) {
			t.Helper()
			if result := release(name, countryCode); len(result.KeyHexes) != 0 || result.Outcome != connect.ExtenderReleaseOutcomeCountryCapacity {
				t.Fatalf("%s in %s: %+v, want country_capacity", name, countryCode, result)
			}
		}
		counts := func() map[string]int {
			t.Helper()
			return testExtenderCountryCounts(t, ctx, "network_extender_release_country", extenderId)
		}

		// a device is counted once, in the country it is first given the
		// record from, and holds it from another country whatever that
		// country's count
		given("a", "aa")
		if kept := testExtenderKeptCountryCount(t, ctx, "network_extender_release"); kept != 0 {
			t.Fatalf("%d releases keep a country beside their identity", kept)
		}
		connect.AssertEqual(t, counts(), map[string]int{"aa": 1})
		given("a", "bb")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 1})
		given("b", "aa")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2})
		refused("c", "aa")
		given("c", "bb")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1})
		given("a", "bb")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1})
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_release"), 0)
		// the identity's releases, one of them counted, for the epoch's
		// disclosures and what it holds
		releaseCount, countedCount := 0, 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT COUNT(*), COUNT(*) FILTER (WHERE counted) FROM network_extender_release WHERE identity = $1`,
				identity("a"),
			).Scan(&releaseCount, &countedCount))
		})
		connect.AssertEqual(t, releaseCount, 3)
		connect.AssertEqual(t, countedCount, 1)
		testExtenderCountTableNamesNoClient(t, ctx, "network_extender_release_country", "release_day", "day")

		// the releases the release before kept with their country: d in two
		// countries, e in one, f past the window
		epoch := int64(connect.ExtenderEpoch(clock.Now(), connect.ExtenderReleaseEpochTimeout))
		keep := func(name string, countryCode string, releaseTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_release (release_id, extender_id, identity, country_code, epoch, release_time)
						VALUES ($1, $2, $3, $4, $5, $6)
					`,
					server.NewId(),
					extenderId,
					identity(name),
					countryCode,
					epoch,
					releaseTime.UTC(),
				))
			})
		}
		keep("d", "dd", clock.Now().Add(-2*time.Hour))
		keep("d", "ee", clock.Now().Add(-time.Hour))
		keep("e", "dd", clock.Now().Add(-time.Hour))
		keep("f", "ff", server.NowUtc().Add(-NetworkExtenderReleaseClientWindow-2*time.Hour))
		// they count as that release counted them, and a device they hold the
		// record for holds it here
		refused("g", "dd")
		given("d", "zz")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1})

		releaseReplaced, reportReplaced := ReplaceKeptExtenderCountries(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(4))
		connect.AssertEqual(t, reportReplaced, int64(0))
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_release"), 0)
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1, "dd": 2, "ee": 1})
		refused("g", "dd")
		given("d", "zz")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1, "dd": 2, "ee": 1})
		releaseReplaced, reportReplaced = ReplaceKeptExtenderCountries(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(0))
		connect.AssertEqual(t, reportReplaced, int64(0))

		// the hourly replacement leaves them while the release before may run
		keep("h", "hh", clock.Now().Add(-time.Hour))
		testExtenderSplitMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '47 hours'`)
		releaseReplaced, _ = ReplaceKeptExtenderCountriesAfterTheMigration(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(0))
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_release"), 1)
		testExtenderSplitMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '49 hours'`)
		releaseReplaced, _ = ReplaceKeptExtenderCountriesAfterTheMigration(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(1))
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_release"), 0)
		connect.AssertEqual(t, counts(), map[string]int{"aa": 2, "bb": 1, "dd": 2, "ee": 1, "hh": 1})
	})
}

func TestExtenderBlockReportKeepsNoCountryBesideAClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		keyHex, extenderId := testGatedReleaseExtender(t, ctx, 1, "", 4)
		source := NewNetworkExtenderBlockedSource(ctx, map[string]server.Id{keyHex: extenderId}, nil)
		blocked := func(countryCode string) bool {
			t.Helper()
			batch := source.BlockedKeys([]string{keyHex}, countryCode)[keyHex]
			if scalar := source.Blocked(keyHex, countryCode); scalar != batch {
				t.Fatalf("batch and scalar blocked state disagree in %q: %t, %t", countryCode, batch, scalar)
			}
			return batch
		}
		report := func(clientId server.Id, countryCode string) {
			t.Helper()
			if !RecordNetworkExtenderBlockReport(ctx, extenderId, clientId, countryCode, server.NowUtc()) {
				t.Fatal("a report against an extender the probe reaches was not recorded")
			}
		}
		counts := func() map[string]int {
			t.Helper()
			return testExtenderCountryCounts(t, ctx, "network_extender_block_country", extenderId)
		}

		// a network's clients are counted once, in the country of its first
		// report
		firstNetworkId := server.NewId()
		report(Testing_CreateBlockReportClient(ctx, firstNetworkId), "aa")
		if kept := testExtenderKeptCountryCount(t, ctx, "network_extender_block_report"); kept != 0 {
			t.Fatalf("%d block reports keep a country beside their client", kept)
		}
		report(Testing_CreateBlockReportClient(ctx, firstNetworkId), " BB ")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 1})
		report(Testing_CreateBlockReportClient(ctx, server.NewId()), "aa")
		if blocked("aa") {
			t.Fatal("two networks made a block")
		}
		report(Testing_CreateBlockReportClient(ctx, server.NewId()), "aa")
		if !blocked("aa") || blocked("bb") {
			t.Fatal("three networks in a country are not a block there alone")
		}
		// a client the operator's table does not hold counts for nothing, and
		// no report keeps its client
		report(server.NewId(), "bb")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 3})
		connect.AssertEqual(t, testBlockReportCount(t, ctx, extenderId), 3)
		connect.AssertEqual(t, testTableRowCount(t, ctx, "network_extender_block_report"), 0)
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_block_report"), 0)
		testExtenderCountTableNamesNoClient(t, ctx, "network_extender_block_country", "report_hour", "hour")

		// the reports the release before kept with their country count as they
		// did, and their networks are not counted again
		keptNetworkIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		for i, networkId := range keptNetworkIds {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_block_report (report_id, extender_id, client_id, country_code, report_time)
						VALUES ($1, $2, $3, 'bb', $4)
					`,
					server.NewId(),
					extenderId,
					Testing_CreateBlockReportClient(ctx, networkId),
					server.NowUtc().Add(-time.Duration(i+1)*time.Minute),
				))
			})
		}
		if !blocked("bb") {
			t.Fatal("three networks the release before kept made no block")
		}
		report(Testing_CreateBlockReportClient(ctx, keptNetworkIds[0]), "cc")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 3})

		releaseReplaced, reportReplaced := ReplaceKeptExtenderCountries(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(0))
		connect.AssertEqual(t, reportReplaced, int64(3))
		connect.AssertEqual(t, testExtenderKeptCountryCount(t, ctx, "network_extender_block_report"), 0)
		connect.AssertEqual(t, counts(), map[string]int{"aa": 3, "bb": 3})
		if !blocked("aa") || !blocked("bb") || blocked("cc") {
			t.Fatal("the replaced reports did not count as before")
		}
		report(Testing_CreateBlockReportClient(ctx, keptNetworkIds[1]), "cc")
		connect.AssertEqual(t, counts(), map[string]int{"aa": 3, "bb": 3})
		_, reportReplaced = ReplaceKeptExtenderCountries(ctx)
		connect.AssertEqual(t, reportReplaced, int64(0))

		// a failed probe sets aside every report before it, and their counts
		discounted := DiscountNetworkExtenderBlockReports(ctx, extenderId, server.NowUtc())
		connect.AssertEqual(t, discounted, int64(6))
		connect.AssertEqual(t, counts(), map[string]int{})
		if blocked("aa") || blocked("bb") {
			t.Fatal("reports set aside still made a block")
		}
	})
}

// The rows of a count table that share the id of the transaction that wrote
// them (xmin) with a row of any of the tables that name a device, and the
// rows it holds.
func testExtenderCountsSharingATransaction(t testing.TB, ctx context.Context, countTable string, deviceTables ...string) (shared int, counts int) {
	t.Helper()
	deviceXids := []string{}
	for _, table := range deviceTables {
		deviceXids = append(deviceXids, `SELECT xmin::text FROM `+table)
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					(SELECT COUNT(*) FROM `+countTable+` WHERE xmin::text IN (`+strings.Join(deviceXids, ` UNION `)+`)),
					(SELECT COUNT(*) FROM `+countTable+`)
			`,
		).Scan(&shared, &counts))
	})
	return
}

// Root cause guarded (owner, 2026-12-12): a count was written in the
// transaction that wrote the release, the request or the block report that
// made it, and PostgreSQL stamps every row with the id of the transaction
// that wrote it (xmin), so the tables joined a device to its country exactly,
// though no row kept both. No count shares a transaction with a row that
// names a device, whatever wrote it: a release, a block report, or the
// replacement of the rows the release before kept.
func TestExtenderLedgerCountsShareNoTransactionWithADevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clock := newTestReleaseClock()
		route := newTestReleaseRoute(ctx, clock, nil)
		keyHex, extenderId := testGatedReleaseExtender(t, ctx, 1, "", 4)
		identity := func(name string) []byte {
			return []byte("synthetic-xmin-identity-" + name)
		}
		release := func(name string, countryCode string) {
			t.Helper()
			result, err := route.release(&connect.ExtenderReleaseRequest{
				Identity:           identity(name),
				IdentityCreateTime: clock.Now().Add(-60 * 24 * time.Hour),
				Vantage:            "synthetic-xmin-vantage-" + name,
				CountryCode:        countryCode,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(result.KeyHexes, []string{keyHex}) {
				t.Fatalf("%s in %s: %+v, want the record", name, countryCode, result)
			}
		}
		report := func(networkId server.Id, countryCode string) {
			t.Helper()
			if !RecordNetworkExtenderBlockReport(ctx, extenderId, Testing_CreateBlockReportClient(ctx, networkId), countryCode, server.NowUtc()) {
				t.Fatal("a report against an extender the probe reaches was not recorded")
			}
		}

		// releases counted in two countries, and one to a device that holds
		// the record already
		release("a", "aa")
		release("b", "aa")
		release("c", "bb")
		release("a", "bb")
		// reports of three networks, and another of the first's
		firstNetworkId := server.NewId()
		for _, networkId := range []server.Id{firstNetworkId, server.NewId(), server.NewId(), firstNetworkId} {
			report(networkId, "aa")
		}
		// the rows the release before kept with a country, replaced
		epoch := int64(connect.ExtenderEpoch(clock.Now(), connect.ExtenderReleaseEpochTimeout))
		keptClientId := Testing_CreateBlockReportClient(ctx, server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			for _, name := range []string{"d", "e"} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_release (release_id, extender_id, identity, country_code, epoch, release_time)
						VALUES ($1, $2, $3, 'cc', $4, $5)
					`,
					server.NewId(),
					extenderId,
					identity(name),
					epoch,
					clock.Now().Add(-time.Hour).UTC(),
				))
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_extender_block_report (report_id, extender_id, client_id, country_code, report_time)
					VALUES ($1, $2, $3, 'bb', $4)
				`,
				server.NewId(),
				extenderId,
				keptClientId,
				server.NowUtc().Add(-time.Minute),
			))
		})
		releaseReplaced, reportReplaced := ReplaceKeptExtenderCountries(ctx)
		connect.AssertEqual(t, releaseReplaced, int64(2))
		connect.AssertEqual(t, reportReplaced, int64(1))

		// every count is in place, and none was left over
		connect.AssertEqual(t, testExtenderCountryCounts(t, ctx, "network_extender_release_country", extenderId), map[string]int{"aa": 2, "bb": 1, "cc": 2})
		connect.AssertEqual(t, testExtenderCountryCounts(t, ctx, "network_extender_block_country", extenderId), map[string]int{"aa": 3, "bb": 1})
		for _, c := range []struct {
			countTable   string
			deviceTables []string
		}{
			{countTable: "network_extender_release_country", deviceTables: []string{"network_extender_release", "network_extender_release_request"}},
			{countTable: "network_extender_block_country", deviceTables: []string{"network_extender_block_report"}},
		} {
			shared, counts := testExtenderCountsSharingATransaction(t, ctx, c.countTable, c.deviceTables...)
			if counts == 0 {
				t.Fatalf("%s holds no count to check", c.countTable)
			}
			if shared != 0 {
				t.Fatalf("%d of the %d rows of %s share a transaction with a row that names a device", shared, counts, c.countTable)
			}
		}
	})
}
