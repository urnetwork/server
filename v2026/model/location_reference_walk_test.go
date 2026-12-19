package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Tests of the de-duplication's walks: a walk leaves what the single statement
// it replaced left, reads each table only through its primary key in bounded
// ranges, and a stopped walk resumes from its progress.

// The inventory entry of a column.
func testLocationReference(t testing.TB, table string, column string) *locationReference {
	for i := range locationReferences {
		if locationReferences[i].table == table && locationReferences[i].column == column {
			return &locationReferences[i]
		}
	}
	t.Fatalf("no inventory entry for %s.%s", table, column)
	return nil
}

// Every row of the reliability history: its city by client, nil for none.
func testReliabilityCities(ctx context.Context) map[server.Id]*server.Id {
	clientCities := map[server.Id]*server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT client_id, city_location_id FROM network_client_location_reliability`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var cityLocationId *server.Id
				server.Raise(result.Scan(&clientId, &cityLocationId))
				clientCities[clientId] = cityLocationId
			}
		})
	})
	return clientCities
}

// Rolls back the transaction it is raised in.
var errTestRollback = errors.New("test rollback")

// The walk of the reliability history in batches of 5 rows rewrites exactly
// the rows the single statement it replaced rewrote, to the same kept rows,
// and leaves every other row as it was. Each of its 8 batches is one range of
// at most 5 keys, and the ranges cover the table once, in key order.
func TestLocationReferenceWalkMatchesTheSingleStatement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		memberAId := server.NewId()
		memberBId := server.NewId()
		canonicalAId := server.NewId()
		canonicalBId := server.NewId()
		otherId := server.NewId()
		cityCycle := []*server.Id{&memberAId, &otherId, &memberBId, nil, &canonicalAId, &memberAId, &canonicalBId}
		clientCount := 37
		server.Db(ctx, func(conn server.PgConn) {
			for i := 0; i < clientCount; i += 1 {
				server.RaisePgResult(conn.Exec(ctx, `
					INSERT INTO network_client_location_reliability (client_id, update_block_number, city_location_id)
					VALUES ($1, 1, $2)
				`, server.NewId(), cityCycle[i%len(cityCycle)]))
			}
		})
		memberIds := []server.Id{memberAId, memberBId}
		canonicalIds := []server.Id{canonicalAId, canonicalBId}

		// what the single statement leaves, run and rolled back
		var singleStatementCount int64
		var singleStatementCities map[server.Id]*server.Id
		r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				tag, err := tx.Exec(ctx, `
					UPDATE network_client_location_reliability AS referencing
					SET city_location_id = merged.canonical_id
					FROM unnest($1::uuid[], $2::uuid[]) AS merged(member_id, canonical_id)
					WHERE referencing.city_location_id = merged.member_id
				`, memberIds, canonicalIds)
				server.Raise(err)
				singleStatementCount = tag.RowsAffected()
				singleStatementCities = map[server.Id]*server.Id{}
				result, err := tx.Query(ctx, `SELECT client_id, city_location_id FROM network_client_location_reliability`)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var clientId server.Id
						var cityLocationId *server.Id
						server.Raise(result.Scan(&clientId, &cityLocationId))
						singleStatementCities[clientId] = cityLocationId
					}
				})
				panic(errTestRollback)
			})
		})
		if err, ok := r.(error); !ok || !errors.Is(err, errTestRollback) {
			t.Fatalf("the single statement's run was not rolled back: %v", r)
		}
		connect.AssertEqual(t, singleStatementCount, int64(16))
		connect.AssertEqual(t, len(singleStatementCities), clientCount)
		// rolled back
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location_reliability WHERE city_location_id = ANY($1)`, memberIds), 16)

		settings := DefaultLocationDeduplicationSettings()
		settings.WalkBatchSize = 5
		settings.WalkPause = 0
		reference := testLocationReference(t, "network_client_location_reliability", "city_location_id")
		key := loadLocationWalkKey(ctx, reference.table)
		connect.AssertEqual(t, key.columns, []string{"client_id"})
		type batchRange struct {
			lower []string
			upper []string
		}
		batchRanges := []batchRange{}
		walk := &locationWalk{
			reference:    reference,
			key:          key,
			statement:    locationWalkRepoint,
			memberIds:    memberIds,
			canonicalIds: canonicalIds,
			settings:     settings,
			observeBatch: func(lower []string, upper []string) {
				batchRanges = append(batchRanges, batchRange{lower: lower, upper: upper})
			},
		}
		rewrittenCount, _ := walk.run(ctx, nil)
		connect.AssertEqual(t, rewrittenCount, singleStatementCount)

		walkedCities := testReliabilityCities(ctx)
		connect.AssertEqual(t, len(walkedCities), len(singleStatementCities))
		for clientId, cityLocationId := range singleStatementCities {
			walkedCityLocationId, ok := walkedCities[clientId]
			if !ok || (cityLocationId == nil) != (walkedCityLocationId == nil) || (cityLocationId != nil && *cityLocationId != *walkedCityLocationId) {
				t.Fatalf("client %s: the walk left %v, the single statement %v", clientId, walkedCityLocationId, cityLocationId)
			}
		}

		// 7 full ranges and the rest, each starting where the last ended
		connect.AssertEqual(t, len(batchRanges), 8)
		for i, batch := range batchRanges {
			if i == 0 {
				connect.AssertEqual(t, len(batch.lower), 0)
			} else {
				connect.AssertEqual(t, batch.lower, batchRanges[i-1].upper)
			}
			rangeSql := `SELECT COUNT(*) FROM network_client_location_reliability WHERE true`
			args := []any{}
			if batch.lower != nil {
				args = append(args, batch.lower[0])
				rangeSql += fmt.Sprintf(` AND client_id > $%d::uuid`, len(args))
			}
			if batch.upper != nil {
				args = append(args, batch.upper[0])
				rangeSql += fmt.Sprintf(` AND client_id <= $%d::uuid`, len(args))
			}
			rangeCount := testCountRows(ctx, rangeSql, args...)
			if i < 7 {
				connect.AssertEqual(t, rangeCount, 5)
			} else {
				connect.AssertEqual(t, batch.upper == nil, true)
				connect.AssertEqual(t, rangeCount, 2)
			}
		}
	})
}

// A value of a key column's type, for a bound in a plan.
func testLocationWalkKeyValue(t testing.TB, columnType string) string {
	switch columnType {
	case "uuid":
		return "00000000-0000-0000-0000-000000000000"
	case "smallint", "integer", "bigint":
		return "0"
	default:
		t.Fatalf("no test value for a key of type %s", columnType)
		return ""
	}
}

// The plan of a statement under the walk's settings, one line per row.
func testLocationWalkPlan(ctx context.Context, sql string, args ...any) string {
	lines := []string{}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, "SET LOCAL enable_seqscan = off"))
		result, err := tx.Query(ctx, "EXPLAIN "+sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var line string
				server.Raise(result.Scan(&line))
				lines = append(lines, line)
			}
		})
	})
	return strings.Join(lines, "\n")
}

// Every statement a walk runs -- the bound, the repoint and the count, of
// every walked column of the migrated schema -- reads its table through the
// primary key, never in full: none plans a sequential scan of it.
func TestLocationReferenceWalkStatementsReadByPrimaryKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		walkKeys := locationWalkKeys{}
		memberIds := []server.Id{server.NewId()}
		canonicalIds := []server.Id{server.NewId()}
		checkedCount := 0
		for _, locationType := range []LocationType{LocationTypeRegion, LocationTypeCity} {
			for _, reference := range walkedLocationReferences(locationType) {
				key := walkKeys.get(ctx, reference.table)
				bound := []any{}
				for _, columnType := range key.types {
					bound = append(bound, testLocationWalkKeyValue(t, columnType))
				}
				seqScan := "Seq Scan on " + reference.table
				plans := map[string]string{
					"bound": testLocationWalkPlan(ctx, locationWalkBoundSql(reference, key, true), append([]any{5}, bound...)...),
					"repoint": testLocationWalkPlan(
						ctx,
						locationWalkSql(reference, key, locationWalkRepoint, true, true),
						append(append([]any{memberIds, canonicalIds}, bound...), bound...)...,
					),
					"count": testLocationWalkPlan(
						ctx,
						locationWalkSql(reference, key, locationWalkCount, true, true),
						append(append([]any{memberIds}, bound...), bound...)...,
					),
				}
				for statement, plan := range plans {
					if strings.Contains(plan, seqScan) {
						t.Errorf("the %s statement of %s.%s reads the table in full:\n%s", statement, reference.table, reference.column, plan)
					}
				}
				checkedCount += 1
			}
		}
		// the inventory's walked columns: 12 for regions, 12 for cities
		connect.AssertEqual(t, checkedCount, 24)
	})
}

// A resumed pass skips the columns before the one it stopped in, continues
// that one after its cursor, and walks the rest in full.
func TestLocationMergeWalkResumesFromItsProgress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		memberId := server.NewId()
		canonicalId := server.NewId()
		connectionId := server.NewId()
		clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		// in key order, which ids made in one millisecond need not be
		slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
			return a.Cmp(b)
		})
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO network_client_location (connection_id, client_id, city_location_id, region_location_id, country_location_id)
				VALUES ($1, $2, $3, $4, $5)
			`, connectionId, clientIds[0], memberId, server.NewId(), server.NewId()))
			for _, clientId := range clientIds {
				server.RaisePgResult(conn.Exec(ctx, `
					INSERT INTO network_client_location_reliability (client_id, update_block_number, city_location_id)
					VALUES ($1, 1, $2)
				`, clientId, memberId))
			}
		})

		settings := DefaultLocationDeduplicationSettings()
		settings.WalkBatchSize = 1
		settings.WalkPause = 0
		memberIds := []server.Id{memberId}
		canonicalIds := []server.Id{canonicalId}
		resumedReference := "network_client_location_reliability.city_location_id"
		observedReferences := []string{}
		var firstResumedLower []string
		walk := &locationMergeWalk{
			locationType: LocationTypeCity,
			memberIds:    memberIds,
			canonicalIds: canonicalIds,
			digest:       locationMergeMappingDigest(LocationTypeCity, memberIds, canonicalIds),
			pass:         locationWalkPassRepoint,
			resume: &locationWalkProgress{
				Pass:      locationWalkPassRepoint,
				Reference: resumedReference,
				// the first client is done
				Cursor: []string{clientIds[0].String()},
			},
			settings: settings,
			keys:     locationWalkKeys{},
			observeBatch: func(reference *locationReference, lower []string, upper []string) {
				name := reference.table + "." + reference.column
				if !slices.Contains(observedReferences, name) {
					observedReferences = append(observedReferences, name)
					if name == resumedReference {
						firstResumedLower = lower
					}
				}
			},
		}
		repointedCount := walk.repoint(ctx)
		connect.AssertEqual(t, repointedCount, int64(2))

		// the walk began in the resumed column, at its cursor
		connect.AssertEqual(t, observedReferences[0], resumedReference)
		connect.AssertEqual(t, firstResumedLower, []string{clientIds[0].String()})
		for _, skipped := range []string{"network_client_location.city_location_id", "network_client_location.genesis_location_id", "client_connection_reliability_score.city_location_id"} {
			connect.AssertEqual(t, slices.Contains(observedReferences, skipped), false)
		}
		// and walked every column after it
		connect.AssertEqual(t, slices.Contains(observedReferences, "derived_location.city_location_id"), true)

		// the rows behind the cursor are the stopped run's, and the sweep's
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location WHERE city_location_id = $1`, memberId), 1)
		cities := testReliabilityCities(ctx)
		connect.AssertEqual(t, *cities[clientIds[0]], memberId)
		connect.AssertEqual(t, *cities[clientIds[1]], canonicalId)
		connect.AssertEqual(t, *cities[clientIds[2]], canonicalId)
	})
}

// A run stopped after deleting its merged rows leaves their sweep in its
// progress; the next run finishes it first, from the mapping kept with it,
// and drops it.
func TestDeduplicateLocationsFinishesAStoppedSweep(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()

		canonical := &Location{
			LocationType:     LocationTypeCity,
			City:             "Dorking",
			Region:           "England",
			Country:          "United Kingdom",
			CountryCode:      "gb",
			Latitude:         51.2344,
			Longitude:        -0.3336,
			CityGeonameId:    2651095,
			RegionGeonameId:  6269131,
			CountryGeonameId: 2635167,
		}
		CreateLocation(ctx, canonical)
		// the merged row is already deleted; two rows still name it
		memberId := server.NewId()
		clientId := server.NewId()
		connectionId := server.NewId()
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO network_client_location (connection_id, client_id, city_location_id, region_location_id, country_location_id)
				VALUES ($1, $2, $3, $4, $5)
			`, connectionId, clientId, memberId, canonical.RegionLocationId, canonical.CountryLocationId))
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO network_client_location_reliability (client_id, update_block_number, city_location_id)
				VALUES ($1, 1, $2)
			`, clientId, memberId))
		})
		settings := DefaultLocationDeduplicationSettings()
		memberIds := []server.Id{memberId}
		canonicalIds := []server.Id{canonical.LocationId}
		saveLocationWalkProgress(ctx, &locationWalkProgress{
			Digest:       locationMergeMappingDigest(LocationTypeCity, memberIds, canonicalIds),
			LocationType: LocationTypeCity,
			Pass:         locationWalkPassSweep,
			MemberIds:    memberIds,
			CanonicalIds: canonicalIds,
		}, settings)
		connect.AssertEqual(t, loadLocationWalkProgress(ctx, settings).Pass, locationWalkPassSweep)

		deduplication, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deduplication.RepointedReferenceCount, int64(2))
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1 AND city_location_id = $2`, connectionId, canonical.LocationId), 1)
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location_reliability WHERE client_id = $1 AND city_location_id = $2`, clientId, canonical.LocationId), 1)
		if progress := loadLocationWalkProgress(ctx, settings); progress != nil {
			t.Fatalf("the finished sweep left its progress: %+v", progress)
		}
	})
}
