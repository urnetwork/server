package model

import (
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A time-ordered id minted at `at`, as server.NewId mints one then.
func testTimeOrderedId(at time.Time) server.Id {
	id := server.ContractIdFloor(at)
	tail := server.NewId()
	copy(id[6:], tail[6:])
	return id
}

// The ids of an extender's history rows that are left, by table.
func testExtenderHistoryIds(t testing.TB, extenderId server.Id) (activations []server.Id, ipVersions []int, publishes []server.Id) {
	t.Helper()
	ctx := t.Context()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT activation_id FROM network_extender_activation WHERE extender_id = $1 ORDER BY activation_id`, extenderId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				activations = append(activations, id)
			}
		})
		result, err = conn.Query(ctx, `SELECT ip_version FROM network_extender_address WHERE extender_id = $1 ORDER BY ip_version`, extenderId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var ipVersion int
				server.Raise(result.Scan(&ipVersion))
				ipVersions = append(ipVersions, ipVersion)
			}
		})
		result, err = conn.Query(ctx, `SELECT publish_id FROM network_extender_publish WHERE extender_id = $1 ORDER BY publish_id`, extenderId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				publishes = append(publishes, id)
			}
		})
	})
	return
}

// The hourly sweep keeps an extender's history as long as its readers read it
// (owner 2026-12-12, "Match the readers"): an activation 14 days, longer while
// capture the flag's census of its epoch is not captured; an inactive address
// 8 days after it last worked; the publish queue 2 days; a revoked extender's
// place 14 days after its revocation. Before 2026-12-12 none of it was cut but
// an expired record's publish row by nothing at all: every activation, address,
// record and place was kept for good.
func TestExtenderHistoryIsCutWhereItsReadersStop(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(func() { Testing_SetCtfDataSettings(nil) })
		now := server.NowUtc()
		day := 24 * time.Hour
		sydney := testStatsCityLocation(ctx, "Sydney", "New South Wales", "Australia", "au")
		place := func(extender *NetworkExtender) *NetworkExtender {
			extender.CountryCode = "au"
			extender.LocationId = &sydney.LocationId
			extender.CityLocationId = &sydney.CityLocationId
			extender.RegionLocationId = &sydney.RegionLocationId
			extender.CountryLocationId = &sydney.CountryLocationId
			return extender
		}
		newExtender := func(active bool, revokeTime *time.Time, addresses ...*NetworkExtenderAddress) server.Id {
			extenderId := server.NewId()
			createTime := now.Add(-30 * day)
			for _, address := range addresses {
				address.ExtenderId = extenderId
				address.Carriers = []string{connect.ExtenderCarrierTcp}
			}
			Testing_CreateNetworkExtender(ctx, place(&NetworkExtender{
				ExtenderId: extenderId, NetworkId: server.NewId(), ClientId: server.NewId(), PublicKey: extenderId.Bytes(), CreateTime: createTime,
				TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: connect.DefaultExtenderDnsTld, Active: active, RevokeTime: revokeTime,
			}), addresses)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_extender SET accuracy_km = 25 WHERE extender_id = $1`, extenderId))
			})
			return extenderId
		}
		at := func(t time.Time) *time.Time { return &t }

		// an active extender: its v4 address works, its v6 address stopped
		// working 9 days ago
		activeId := newExtender(true, nil,
			&NetworkExtenderAddress{IpVersion: 4, Ip: netip.MustParseAddr("192.0.2.100"), ActivateTime: now.Add(-day), LastProbeSuccessTime: at(now), Active: true},
			&NetworkExtenderAddress{IpVersion: 6, Ip: netip.MustParseAddr("2001:db8::100"), ActivateTime: now.Add(-20 * day), LastProbeSuccessTime: at(now.Add(-9 * day)), ConsecutiveProbeFailures: 6},
		)
		// revoked 15 days ago, its address stopped 15 days ago, re-activated
		// 7 days ago on v6 before going down again
		oldRevokedId := newExtender(false, at(now.Add(-15*day)),
			&NetworkExtenderAddress{IpVersion: 4, Ip: netip.MustParseAddr("192.0.2.101"), ActivateTime: now.Add(-20 * day), LastProbeSuccessTime: at(now.Add(-15 * day)), ConsecutiveProbeFailures: 6},
			&NetworkExtenderAddress{IpVersion: 6, Ip: netip.MustParseAddr("2001:db8::101"), ActivateTime: now.Add(-7 * day), ConsecutiveProbeFailures: 6},
		)
		// revoked 13 days ago
		newRevokedId := newExtender(false, at(now.Add(-13*day)),
			&NetworkExtenderAddress{IpVersion: 4, Ip: netip.MustParseAddr("192.0.2.102"), ActivateTime: now.Add(-20 * day), LastProbeSuccessTime: at(now.Add(-13 * day)), ConsecutiveProbeFailures: 6},
		)

		// the active extender's activations, 17, 15 and 13 days old, the
		// first two kept by the release before with their hash and city
		activationIds := []server.Id{
			testTimeOrderedId(now.Add(-17 * day)),
			testTimeOrderedId(now.Add(-15 * day)),
			testTimeOrderedId(now.Add(-13 * day)),
		}
		// its publish queue: records 3 days old, published and not, and one a
		// day old
		publishIds := []server.Id{
			testTimeOrderedId(now.Add(-3 * day)),
			testTimeOrderedId(now.Add(-3*day + time.Minute)),
			testTimeOrderedId(now.Add(-day)),
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for i, activationId := range activationIds {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_activation (
							activation_id, extender_id, activate_time, ip_version, client_address_hash, country_code,
							location_id, city_location_id, region_location_id, country_location_id, accuracy_km
						)
						VALUES ($1, $2, $3, 4, CASE WHEN $4 THEN '\x0102'::bytea END, 'au', $5, $6, $7, $8, CASE WHEN $4 THEN 25 END)
					`,
					activationId,
					activeId,
					server.ContractIdTime(activationId),
					i < 2,
					map[bool]*server.Id{true: &sydney.LocationId}[i < 2],
					map[bool]*server.Id{true: &sydney.CityLocationId}[i < 2],
					map[bool]*server.Id{true: &sydney.RegionLocationId}[i < 2],
					sydney.CountryLocationId,
				))
			}
			for i, publishId := range publishIds {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_publish (publish_id, extender_id, kind, message, create_time, published_time)
						VALUES ($1, $2, $3, '\x00'::bytea, $4, CASE WHEN $5 THEN $4::timestamp END)
					`,
					publishId,
					activeId,
					NetworkExtenderPublishKindRecord,
					server.ContractIdTime(publishId),
					i != 1,
				))
			}
		})
		placeKept := func(extenderId server.Id) bool {
			var kept bool
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							country_code = 'au' AND location_id IS NOT NULL AND city_location_id IS NOT NULL AND
							region_location_id IS NOT NULL AND country_location_id IS NOT NULL AND accuracy_km IS NOT NULL
						FROM network_extender
						WHERE extender_id = $1
					`,
					extenderId,
				).Scan(&kept))
			})
			return kept
		}
		placeCleared := func(extenderId server.Id) bool {
			var cleared bool
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							country_code = '' AND location_id IS NULL AND city_location_id IS NULL AND
							region_location_id IS NULL AND country_location_id IS NULL AND accuracy_km IS NULL
						FROM network_extender
						WHERE extender_id = $1
					`,
					extenderId,
				).Scan(&cleared))
			})
			return cleared
		}

		// capture the flag's census on, with none captured yet: every
		// activation is held for it
		Testing_SetCtfDataSettings(&CtfDataConfig{Census: CtfCensusConfig{Enabled: true, FirstEpoch: 1}})
		cuts := RemoveExpiredNetworkExtenderHistory(ctx, now)
		connect.AssertEqual(t, cuts.ActivationsHeld, true)
		activations, ipVersions, publishes := testExtenderHistoryIds(t, activeId)
		connect.AssertEqual(t, activations, activationIds)
		// the v6 address that stopped 9 days ago is gone, the working one stays
		connect.AssertEqual(t, ipVersions, []int{4})
		// the queue keeps the day-old record, and nothing older, published or not
		connect.AssertEqual(t, publishes, publishIds[2:])
		connect.AssertEqual(t, cuts.Publishes, int64(2))
		// the address that last worked 7 days ago stays, the one 15 days ago goes
		_, ipVersions, _ = testExtenderHistoryIds(t, oldRevokedId)
		connect.AssertEqual(t, ipVersions, []int{6})
		_, ipVersions, _ = testExtenderHistoryIds(t, newRevokedId)
		connect.AssertEqual(t, ipVersions, []int(nil))
		connect.AssertEqual(t, cuts.Addresses, int64(3))
		// the place of the extender revoked 15 days ago is cleared; the one
		// revoked 13 days ago and the active one keep theirs
		connect.AssertEqual(t, placeCleared(oldRevokedId), true)
		connect.AssertEqual(t, placeKept(newRevokedId), true)
		connect.AssertEqual(t, placeKept(activeId), true)
		connect.AssertEqual(t, cuts.Places, int64(1))

		// the newest census captured ended 16 days ago: the activation 15 days
		// old belongs to an epoch not captured yet, and stays
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO ctf_census (
						deployment_key, no_id, epoch, census_hash, header, candidates, provider_candidates, extender_candidates,
						provider_units, extender_units, provider_members, extender_members, excused_samples, samples_taken,
						provider_samples_taken, required_samples, start_block, end_block, start_time, end_time, capture_time,
						provider_source_time, create_time
					)
					VALUES ('synthetic', 1, 1, $1, '\x00'::bytea, 0, 0, 0, 0, 0, 0, 0, '{}', 0, 0, 0, 1, 2, $2, $3, $3, $3, $3)
				`,
				make([]byte, 32),
				now.Add(-23*day),
				now.Add(-16*day),
			))
		})
		cuts = RemoveExpiredNetworkExtenderHistory(ctx, now)
		connect.AssertEqual(t, cuts.ActivationsHeld, false)
		connect.AssertEqual(t, cuts.Activations, int64(1))
		activations, _, _ = testExtenderHistoryIds(t, activeId)
		connect.AssertEqual(t, activations, activationIds[1:])

		// with the census off, an activation goes at 14 days
		Testing_SetCtfDataSettings(&CtfDataConfig{})
		cuts = RemoveExpiredNetworkExtenderHistory(ctx, now)
		connect.AssertEqual(t, cuts.Activations, int64(1))
		activations, _, _ = testExtenderHistoryIds(t, activeId)
		connect.AssertEqual(t, activations, activationIds[2:])

		// the activation the release before kept a hash and a city with keeps
		// them while that release may still run, and loses them after
		var keptCount int
		countKept := func() int {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT count(*) FROM network_extender_activation
						WHERE extender_id = $1 AND (client_address_hash IS NOT NULL OR city_location_id IS NOT NULL OR accuracy_km IS NOT NULL)
					`,
					activeId,
				).Scan(&keptCount))
			})
			return keptCount
		}
		// the 15-day-old activation the census held was the release before's;
		// put a fresh one of that release back for the clearing
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_extender_activation (
						activation_id, extender_id, activate_time, ip_version, client_address_hash, country_code,
						location_id, city_location_id, region_location_id, country_location_id, accuracy_km
					)
					VALUES ($1, $2, $3, 6, '\x0102'::bytea, 'au', $4, $5, $6, $7, 25)
				`,
				testTimeOrderedId(now.Add(-time.Hour)),
				activeId,
				now.Add(-time.Hour),
				sydney.LocationId,
				sydney.CityLocationId,
				sydney.RegionLocationId,
				sydney.CountryLocationId,
			))
		})
		connect.AssertEqual(t, countKept(), 1)
		connect.AssertEqual(t, server.ReleaseBeforeMayRun(ctx, server.ExtenderHistorySchemaVersion()), true)
		RemoveExpiredNetworkExtenderHistory(ctx, now)
		connect.AssertEqual(t, countKept(), 1)
		connect.AssertEqual(t, ClearKeptNetworkExtenderActivationPlaces(ctx), int64(1))
		connect.AssertEqual(t, countKept(), 0)
		var countryKept bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT bool_and(country_code = 'au' AND country_location_id IS NOT NULL) FROM network_extender_activation WHERE extender_id = $1`,
				activeId,
			).Scan(&countryKept))
		})
		connect.AssertEqual(t, countryKept, true)
	})
}
