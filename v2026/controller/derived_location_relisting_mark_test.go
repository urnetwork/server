package controller

import (
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One derivation run that withdraws the places of many providers lists all of
// their live connections at their lookups again, and every verified subscriber
// among them stays one: a third of the providers have no mark, and get none.
// Each relisted connection used to lose the mark, so one run could take every
// provider whose place it withdrew or moved out of Quality until it connected
// again.
func TestRelistingManyConnectionsKeepsEverySubscriberMark(t *testing.T) {
	server.UseIpDbFileForTest(t, syntheticGeoLite2Database)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const providerCount = 150
		city := func(name string, country string, countryCode string) *model.Location {
			location := &model.Location{
				LocationType: model.LocationTypeCity,
				City:         "Many Relisted " + name + " City",
				Region:       "Many Relisted " + name + " Region",
				Country:      country,
				CountryCode:  countryCode,
			}
			model.CreateLocation(ctx, location)
			return location
		}
		derived := city("Derived", "Gabon", "ga")
		lookup := city("Lookup", "Cameroon", "cm")

		clientIds := []server.Id{}
		connectionIds := []server.Id{}
		verifiedCount := 0
		for i := range providerCount {
			clientId, connectionId := testDerivedConnection(t, ctx, fmt.Sprintf("198.51.100.%d", i+1))
			verified := i%3 != 0
			if verified {
				verifiedCount += 1
			}
			if err := model.SetConnectionLocation(ctx, connectionId, derived.LocationId, &model.ConnectionLocationScores{
				ArinQualityVerified:       verified,
				ArinDatabaseBuildEpoch:    1800086400,
				ArinOldQualityVerified:    verified,
				ArinOldDatabaseBuildEpoch: 1800000000,
				GenesisLocationId:         &lookup.LocationId,
			}); err != nil {
				t.Fatal(err)
			}
			clientIds = append(clientIds, clientId)
			connectionIds = append(connectionIds, connectionId)
		}

		type counts struct {
			atLookup    int
			verified    int
			oldVerified int
			oldEpoch    int
		}
		read := func() (c counts) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
					SELECT
						COUNT(*) FILTER (WHERE city_location_id = $2),
						COUNT(*) FILTER (WHERE arin_quality_verified),
						COUNT(*) FILTER (WHERE arin_old_quality_verified),
						COUNT(*) FILTER (WHERE arin_old_database_build_epoch = 1800000000)
					FROM network_client_location
					WHERE connection_id = ANY($1)
					`,
					connectionIds,
					lookup.CityLocationId,
				).Scan(&c.atLookup, &c.verified, &c.oldVerified, &c.oldEpoch))
			})
			return
		}
		connect.AssertEqual(t, read(), counts{verified: verifiedCount, oldVerified: verifiedCount, oldEpoch: providerCount})

		connect.AssertEqual(t, RelistConnectionsAfterDerivation(ctx, clientIds), providerCount)
		connect.AssertEqual(t, read(), counts{atLookup: providerCount, verified: verifiedCount, oldVerified: verifiedCount, oldEpoch: providerCount})
	})
}
