package model

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The rows of one extender in the tables the account deletion deletes from,
// by table.
func testExtenderHistoryRows(t testing.TB, extenderId server.Id) map[string]int64 {
	t.Helper()
	ctx := t.Context()
	counts := map[string]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, query := range []struct {
			table string
			sql   string
		}{
			{"network_extender_activation", `SELECT count(*) FROM network_extender_activation WHERE extender_id = $1`},
			{"network_extender_address", `SELECT count(*) FROM network_extender_address WHERE extender_id = $1`},
			{"network_extender_publish", `SELECT count(*) FROM network_extender_publish WHERE extender_id = $1`},
			{"network_extender_measurement_probe", `SELECT count(*) FROM network_extender_measurement_probe WHERE extender_id = $1`},
			{"derived_location", fmt.Sprintf(`SELECT count(*) FROM derived_location WHERE node_kind = %d AND node_id = $1`, DerivedLocationNodeKindExtender)},
		} {
			var count int64
			server.Raise(conn.QueryRow(ctx, query.sql, extenderId).Scan(&count))
			if 0 < count {
				counts[query.table] = count
			}
		}
	})
	return counts
}

// A deleted account's extenders are retired by its cleanup's first run (owner
// 2026-12-12, "Revoke, delete, keep stub"). The active extender is revoked
// with a signed revocation, issued after its newest record, which stays
// queued for the gossip service; the extender a probe revoked before keeps its
// revocation and is not signed again. Each loses its activation history,
// addresses, queued and published records, measurement probes and derived
// place, and its live measurement certificate is withdrawn. Each row becomes a
// key-only stub naming NetworkExtenderRetiredId, so no network can claim the
// key again, the seed still revokes it and the epoch census leaves it out.
// Before 2026-12-12 the cleanup touched none of it, and the drip and the geo
// dns sets went on serving the deleted account's extenders.
func TestDeletedNetworkCleanupRetiresTheNetworksExtenders(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sign, _ := testRecordSigner()
		sydney := testStatsCityLocation(ctx, "Sydney", "New South Wales", "Australia", "au")
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])

		activate := func(networkId server.Id, clientId server.Id, publicKey []byte, ipVersion int, ip string) *NetworkExtenderWithAddresses {
			activation := testExtenderActivation(publicKey, ipVersion, ip)
			activation.NetworkId = networkId
			activation.ClientId = clientId
			accuracyKm := float32(25)
			activation.AccuracyKm = &accuracyKm
			activated := ActivateNetworkExtender(ctx, activation.WithLocation(sydney), sign)
			if activated == nil {
				t.Fatalf("the activation of %s was not stored", ip)
			}
			return activated
		}
		markPublished := func(extenderId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_extender_publish SET published_time = $2 WHERE extender_id = $1`, extenderId, server.NowUtc()))
			})
		}
		// the deleted network's active extender, on both families, with the
		// records of its activations published and the drip's next queued
		activeKey := []byte("deleted-network-extender-key-001")
		activate(fixture.NetworkId, fixture.ClientIds[0], activeKey, 4, "192.0.2.90")
		activeId := activate(fixture.NetworkId, fixture.ClientIds[0], activeKey, 6, "2001:db8::90").Extender.ExtenderId
		markPublished(activeId)
		if !PublishNetworkExtenderRecord(ctx, activeId, sign) {
			t.Fatal("the drip published no record")
		}
		active := Testing_GetNetworkExtender(ctx, activeId).Extender
		// and the one a probe revoked before the deletion, its revocation
		// published
		revokedKey := []byte("deleted-network-extender-key-002")
		revokedId := activate(fixture.NetworkId, fixture.ClientIds[1], revokedKey, 4, "192.0.2.91").Extender.ExtenderId
		for range 2 {
			RecordNetworkExtenderProbeResult(ctx, revokedId, 4, false, server.NowUtc(), 2, testRevocationSigner())
		}
		markPublished(revokedId)
		// a live network's extender, which nothing touches
		liveExtender := activate(live.NetworkId, live.ClientIds[0], []byte("live-network-extender-key-000001"), 4, "192.0.2.92").Extender

		now := server.NowUtc()
		derived := []*DerivedLocation{}
		for _, extenderId := range []server.Id{active.ExtenderId, liveExtender.ExtenderId} {
			derived = append(derived, &DerivedLocation{
				NodeKind:          DerivedLocationNodeKindExtender,
				NodeId:            extenderId,
				LocationId:        sydney.LocationId,
				CityLocationId:    sydney.LocationId,
				RegionLocationId:  sydney.RegionLocationId,
				CountryLocationId: sydney.CountryLocationId,
				Reputation:        1,
				UpdateTime:        now,
			})
		}
		ReplaceDerivedLocations(ctx, derived)
		certId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, extenderId := range []server.Id{active.ExtenderId, liveExtender.ExtenderId} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_extender_measurement_probe (extender_id, ip_version, ip, probe_time, outcome, success_time)
						VALUES ($1, 4, '192.0.2.93', $2, 'ok', $2)
					`,
					extenderId,
					now,
				))
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_extender_measurement (extender_id, csr, public_key, names, state, request_time, update_time)
					VALUES ($1, '\x01'::bytea, '\x02'::bytea, 'synthetic.example', 'issued', $2, $2)
				`,
				active.ExtenderId,
				now,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_extender_measurement_cert (
						cert_id, extender_id, names, csr, public_key, chain_pem, serial_hex,
						not_before, not_after, issue_time, cap_counted, renew_time
					)
					VALUES ($1, $2, 'synthetic.example', '\x01'::bytea, '\x02'::bytea, 'synthetic', '01', $3, $4, $3, true, $4)
				`,
				certId,
				active.ExtenderId,
				now.Add(-time.Hour),
				now.Add(30*24*time.Hour),
			))
		})
		for _, extenderId := range []server.Id{active.ExtenderId, revokedId} {
			if rows := testExtenderHistoryRows(t, extenderId); rows["network_extender_activation"] == 0 || rows["network_extender_address"] == 0 || rows["network_extender_publish"] == 0 {
				t.Fatalf("the fixture's extender %s has rows %v", extenderId, rows)
			}
		}
		liveRowsBefore := testExtenderHistoryRows(t, liveExtender.ExtenderId)
		revokedBefore := Testing_GetNetworkExtender(ctx, revokedId)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		settings := DefaultDeletedNetworkCleanupSettings()
		type signed struct {
			publicKey []byte
			issueTime time.Time
		}
		signatures := []signed{}
		settings.ExtenderRevocationSigner = func(extender *NetworkExtender, issueTime time.Time) ([]byte, error) {
			signatures = append(signatures, signed{publicKey: slices.Clone(extender.PublicKey), issueTime: issueTime})
			return []byte(fmt.Sprintf("revocation:%x", extender.PublicKey)), nil
		}
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupRevokedExtenders], int64(1))
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupRetiredExtenders], int64(2))

		// one revocation, of the extender that was active, after its record
		connect.AssertEqual(t, len(signatures), 1)
		connect.AssertEqual(t, signatures[0].publicKey, activeKey)
		if !active.RecordIssueTime.Before(signatures[0].issueTime) {
			t.Fatalf("the revocation was issued at %s, not after the record of %s", signatures[0].issueTime, active.RecordIssueTime)
		}
		// which alone is left of its queue, waiting for the gossip service
		queued := []*NetworkExtenderPublish{}
		for _, publish := range ClaimUnpublishedExtenderPublishes(ctx, 10) {
			if publish.ExtenderId == active.ExtenderId || publish.ExtenderId == revokedId {
				queued = append(queued, publish)
			}
		}
		connect.AssertEqual(t, len(queued), 1)
		connect.AssertEqual(t, queued[0].ExtenderId, active.ExtenderId)
		connect.AssertEqual(t, queued[0].Kind, NetworkExtenderPublishKindRevocation)
		connect.AssertEqual(t, string(queued[0].Message), fmt.Sprintf("revocation:%x", activeKey))
		connect.AssertEqual(t, testExtenderHistoryRows(t, active.ExtenderId), map[string]int64{"network_extender_publish": 1})
		connect.AssertEqual(t, testExtenderHistoryRows(t, revokedId), map[string]int64{})

		// the stubs: the key, revoked, naming no network or client, no place
		for _, extenderId := range []server.Id{active.ExtenderId, revokedId} {
			stub := Testing_GetNetworkExtender(ctx, extenderId).Extender
			if !stub.Retired() || stub.ClientId != NetworkExtenderRetiredId || stub.Active || stub.RevokeTime == nil {
				t.Fatalf("extender %s after the cleanup: %+v", extenderId, stub)
			}
			if stub.CountryCode != "" || stub.LocationId != nil || stub.CityLocationId != nil || stub.RegionLocationId != nil || stub.CountryLocationId != nil {
				t.Fatalf("the stub of %s keeps a place: %+v", extenderId, stub)
			}
			server.Db(ctx, func(conn server.PgConn) {
				var keyOnly bool
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							reality_public_key IS NULL AND reality_public_key_network_id IS NULL AND
							canary_channel IS NULL AND directory_tier = 0 AND dns_tld = 'ur.xyz.' AND
							public_key = $2
						FROM network_extender
						WHERE extender_id = $1
					`,
					extenderId,
					map[server.Id][]byte{active.ExtenderId: activeKey, revokedId: revokedKey}[extenderId],
				).Scan(&keyOnly))
				connect.AssertEqual(t, keyOnly, true)
			})
		}
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, active.ExtenderId).Extender.RevokeTime.UTC(), signatures[0].issueTime.UTC())
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, revokedId).Extender.RevokeTime.UTC(), revokedBefore.Extender.RevokeTime.UTC())

		// the live measurement certificate is withdrawn and its request dropped
		server.Db(ctx, func(conn server.PgConn) {
			var withdrawn bool
			server.Raise(conn.QueryRow(ctx, `SELECT withdraw_time IS NOT NULL FROM network_extender_measurement_cert WHERE cert_id = $1`, certId).Scan(&withdrawn))
			connect.AssertEqual(t, withdrawn, true)
			var state string
			var csrDropped bool
			server.Raise(conn.QueryRow(ctx, `SELECT state, csr IS NULL FROM network_extender_measurement WHERE extender_id = $1`, active.ExtenderId).Scan(&state, &csrDropped))
			connect.AssertEqual(t, state, NetworkExtenderMeasurementStateWithdrawn)
			connect.AssertEqual(t, csrDropped, true)
		})

		// no network can claim the key, the seed still revokes it, and the
		// epoch census leaves it out
		keyNetworkId, registered := GetNetworkExtenderKeyNetworkId(ctx, activeKey)
		connect.AssertEqual(t, registered, true)
		connect.AssertEqual(t, keyNetworkId, NetworkExtenderRetiredId)
		claim := testExtenderActivation(activeKey, 4, "192.0.2.94")
		claim.NetworkId = server.NewId()
		if claimed := ActivateNetworkExtender(ctx, claim, sign); claimed != nil {
			t.Fatalf("another network claimed the retired key: %+v", claimed.Extender)
		}
		revocations := GetRevokedNetworkExtendersByPublicKey(ctx, [][]byte{activeKey, revokedKey})
		connect.AssertEqual(t, len(revocations), 2)
		for _, record := range GetStExtenderCensusRecords(ctx, now.Add(-time.Hour), now.Add(time.Hour)) {
			if record.ExtenderId == active.ExtenderId || record.ExtenderId == revokedId {
				t.Fatalf("the epoch census reads the retired extender %s", record.ExtenderId)
			}
		}

		// the live network's extender is as it was
		connect.AssertEqual(t, testExtenderHistoryRows(t, liveExtender.ExtenderId), liveRowsBefore)
		liveAfter := Testing_GetNetworkExtender(ctx, liveExtender.ExtenderId).Extender
		connect.AssertEqual(t, liveAfter.NetworkId, live.NetworkId)
		connect.AssertEqual(t, liveAfter.Active, true)

		// the discovery never takes the sentinel for a deleted network, and a
		// rerun revokes nothing again
		if slices.Contains(Testing_FindAllDeletedNetworkIds(ctx, 1000), NetworkExtenderRetiredId) {
			t.Fatal("the discovery found the retired extenders' sentinel")
		}
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupRevokedExtenders], int64(0))
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupRetiredExtenders], int64(0))
		connect.AssertEqual(t, len(signatures), 1)
	})
}

// A cleanup that must revoke an extender and has no signer fails before it
// changes the extender, and a run with the signer then retires it. The
// network's own rows, which go before, are gone either way.
func TestDeletedNetworkCleanupWithoutASignerLeavesTheExtenders(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		extenderId := server.NewId()
		createTime := server.NowUtc().Add(-time.Hour)
		Testing_CreateNetworkExtender(ctx, &NetworkExtender{
			ExtenderId: extenderId, NetworkId: fixture.NetworkId, ClientId: fixture.ClientIds[0], PublicKey: extenderId.Bytes(), CreateTime: createTime,
			TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: connect.DefaultExtenderDnsTld, CountryCode: "au", Active: true, RecordIssueTime: &createTime,
		}, []*NetworkExtenderAddress{{ExtenderId: extenderId, IpVersion: 4, Ip: netip.MustParseAddr("192.0.2.95"), Carriers: []string{connect.ExtenderCarrierTcp}, ActivateTime: createTime, Active: true}})
		deletedNetwork := removeDeletedNetworkFixture(t, fixture)

		settings := DefaultDeletedNetworkCleanupSettings()
		if r := server.HandleError(func() {
			RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		}); r == nil {
			t.Fatal("a cleanup without a revocation signer retired an active extender")
		}
		unchanged := Testing_GetNetworkExtender(ctx, extenderId).Extender
		connect.AssertEqual(t, unchanged.NetworkId, fixture.NetworkId)
		connect.AssertEqual(t, unchanged.Active, true)
		connect.AssertEqual(t, testExtenderHistoryRows(t, extenderId)["network_extender_address"], int64(1))

		settings.ExtenderRevocationSigner = testRevocationSigner()
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupRetiredExtenders], int64(1))
		connect.AssertEqual(t, Testing_GetNetworkExtender(ctx, extenderId).Extender.Retired(), true)
	})
}
