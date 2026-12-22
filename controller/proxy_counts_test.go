package controller

// A proxied or bridged address counts the same as an owned one (owner
// decision 2026-11-21). That reverted judging a provider by its probed exit
// (2026-11-20), the SN25 exit rule from epoch 7 (2026-11-20) and the
// proxied-egress mark (2026-11-19). State the reverted code wrote before the
// release outlives it: a judgement per client ({pexit_<client>}), the mark
// ({vproxy_<client>}) and the connect announce's record of a probed provider's
// network systems ({pnet_<client>}). Its table of differing days,
// provider_egress_exit_day, was dropped on 2026-12-12. These tests write that
// state as the reverted code did and check that nothing reads it, and that a
// probe writes none of it:
//   - a probe stores the probed location and nothing else, and leaves the
//     provider's live connections as they were;
//   - an extender whose provider client is marked is active in the census.
//
// Each test fails on the code before the revert. Addresses are RFC 5737
// documentation addresses, except the exit, a MaxMind test address this suite
// already places (provider_egress_location_controller_test.go).

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/amendment"
	"github.com/urfoundation/sn/ledger"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// One connection's place and ARIN facts.
type proxyCountsLocationRow struct {
	cityLocationId      server.Id
	countryLocationId   server.Id
	arinRisk            bool
	arinNonQuality      bool
	arinQualityVerified bool
	arinEpoch           int64
	arinOldNonQuality   bool
	arinOldVerified     bool
	arinOldEpoch        int64
}

func proxyCountsConnectionLocation(t testing.TB, ctx context.Context, connectionId server.Id) proxyCountsLocationRow {
	t.Helper()
	row := proxyCountsLocationRow{}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT
				city_location_id,
				country_location_id,
				arin_risk,
				arin_non_quality,
				arin_quality_verified,
				arin_database_build_epoch,
				arin_old_non_quality,
				arin_old_quality_verified,
				arin_old_database_build_epoch
			FROM network_client_location
			WHERE connection_id = $1
			`,
			connectionId,
		).Scan(
			&row.cityLocationId,
			&row.countryLocationId,
			&row.arinRisk,
			&row.arinNonQuality,
			&row.arinQualityVerified,
			&row.arinEpoch,
			&row.arinOldNonQuality,
			&row.arinOldVerified,
			&row.arinOldEpoch,
		))
	})
	return row
}

// Writes the mark as the reverted MarkVerifyProxiedEgress wrote it.
func proxyCountsWriteMark(ctx context.Context, clientId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(ctx, fmt.Sprintf("{vproxy_%s}", clientId), "1", 8*24*time.Hour).Err())
	})
}

// A slot connects from a residential proxy, stored at a city of its own in
// Canada as a verified subscriber, and the probe sees its users' traffic leave
// from another country. The connect announce of the reverted connect build
// recorded the system of the network it connects from. Two probes store the
// probed location and list the live connection in the exit's country (owner
// decision 2026-12-18), and nothing else: no judgement and no mark, and the
// connection keeps the facts of its own address, the verified subscriber
// included.
func TestSubmitProviderEgressLocationJudgesNoExit(t *testing.T) {
	// the exit's country is the deployed build's to say
	server.UseIpDbFileForTest(t, server.Testing_ConfigCheckoutMmdb(t, "geolite2.mmdb"))

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// documentation addresses resolve to no place, whatever the config overrides
		server.UseNoIpOverridesForTest(t)
		const residentialIp = "198.51.100.10"

		clientId := testEgressProvider(ctx)
		handlerId := model.CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, net.JoinHostPort(residentialIp, "40000"), handlerId)
		if err != nil {
			t.Fatal(err)
		}
		city := &model.Location{
			LocationType: model.LocationTypeCity,
			City:         "city-" + clientId.String(),
			Region:       "region-" + clientId.String(),
			Country:      "Canada",
			CountryCode:  "ca",
		}
		model.CreateLocation(ctx, city)
		lookupAt := server.NowUtc()
		if err := model.SetConnectionLocation(ctx, connectionId, city.LocationId, &model.ConnectionLocationScores{
			ArinQualityVerified:       true,
			ArinLookupAt:              &lookupAt,
			ArinDatabaseBuildEpoch:    1800086400,
			ArinOldQualityVerified:    true,
			ArinOldDatabaseBuildEpoch: 1800000000,
		}); err != nil {
			t.Fatal(err)
		}
		before := proxyCountsConnectionLocation(t, ctx, connectionId)
		if before.countryLocationId != city.CountryLocationId || !before.arinQualityVerified || before.arinNonQuality {
			t.Fatalf("the fixture's residential connection %+v", before)
		}

		// the network system record the reverted connect announce wrote
		addressHash, err := server.ClientIpHash(residentialIp)
		if err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.HSet(ctx, fmt.Sprintf("{pnet_%s}", clientId), hex.EncodeToString(addressHash[:]), "64496").Err())
		})

		for range 2 {
			if _, err := SubmitProviderEgressLocation(ctx, &SubmitProviderEgressLocationArgs{
				ClientId:   clientId,
				ExitIp:     testEgressCountryExitIp,
				ObservedAt: server.NowUtc(),
			}); err != nil {
				t.Fatal(err)
			}
		}
		egress := model.GetProviderEgressLocation(ctx, clientId)
		if egress == nil {
			t.Fatal("the probe stored no location")
		}
		exit := model.GetLocation(ctx, egress.LocationId)
		if exit == nil || exit.LocationType != model.LocationTypeCountry || exit.CountryLocationId == city.CountryLocationId {
			t.Fatalf("the fixture's exit %+v is not a country other than the connection's", exit)
		}

		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range []string{fmt.Sprintf("{pexit_%s}", clientId), fmt.Sprintf("{vproxy_%s}", clientId)} {
				count, err := r.Exists(ctx, key).Result()
				server.Raise(err)
				if count != 0 {
					t.Fatalf("the probe wrote %s", key)
				}
			}
		})
		// a place known to its country only stores the country for the city too
		want := before
		want.cityLocationId = exit.CountryLocationId
		want.countryLocationId = exit.CountryLocationId
		if after := proxyCountsConnectionLocation(t, ctx, connectionId); after != want {
			t.Fatalf("the live connection after the probes: %+v, want %+v", after, want)
		}
	})
}

// From E_x = 2, an extender whose provider client carries the mark, as a proxy
// slot that declared its proxy, or whose probed exit differed, was marked, is
// active in the census and eligible with its own unit.
func TestStLedgerV2ExtenderCensusCountsAMarkedProxySlot(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		// the census keys units as the head's egress prefix, under verify.yml's
		// key, which the test vault does not hold
		settings := model.DefaultVerifySettings()
		settings.EgressHashKey = []byte("sn25 extender census proxy slot test key")
		SetVerifySettings(settings)
		t.Cleanup(func() { SetVerifySettings(nil) })
		line, err := amendment.NewExtenders(f.cfg.ChainId, uint16(f.cfg.Netuid), f.cfg.NoId, 2).Line()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.cfg.Amendments.Encode([]string{line}); err != nil {
			t.Fatal(err)
		}
		if err := f.cfg.ExtenderPool.Encode(map[string][]string{"measurement_network_ids": {server.NewId().String()}}); err != nil {
			t.Fatal(err)
		}

		slot, receiver := server.NewId(), server.NewId()
		slotNetwork, origin := server.NewId(), server.NewId()
		f.consents.providerChain(t, slot, slotNetwork, [2]uint64{16, 1})
		f.consents.flush(t)
		slotKey := f.consents.public(t, 16)
		const slotIp = "198.51.100.9"
		created := ledgerV2BuildTime(150)
		for _, record := range []struct {
			client, network server.Id
			ip              string
		}{{slot, slotNetwork, slotIp}, {receiver, origin, "203.0.113.7"}} {
			extenderId := server.NewId()
			model.Testing_CreateNetworkExtender(f.ctx, &model.NetworkExtender{
				ExtenderId: extenderId, NetworkId: record.network, ClientId: record.client, PublicKey: extenderId.Bytes(), CreateTime: created,
				TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: "ur.xyz.", CountryCode: "us", Active: true,
			}, []*model.NetworkExtenderAddress{{ExtenderId: extenderId, IpVersion: 4, Ip: netip.MustParseAddr(record.ip), Carriers: []string{"tcp"}, ActivateTime: created, Active: true}})
		}
		proxyCountsWriteMark(f.ctx, slot)

		if outcome := stLedgerV2CaptureExtenderCensus(f.ctx, f.cfg, f.chain, 2); outcome.Status != model.StPublishStatusConfirmed || !strings.Contains(outcome.Reason, "2 rows, 1 eligible extenders in 1 units") {
			t.Fatalf("census capture %+v, want the marked slot eligible", outcome)
		}
		captured := model.GetStLedgerV2ExtenderCensus(f.ctx, f.cfg.DeploymentKey(), f.cfg.NoId, 2)
		if captured == nil {
			t.Fatal("no census captured")
		}
		census, err := model.DecodeStExtenderCensus(captured.Census)
		if err != nil || len(census) != 2 {
			t.Fatalf("census %+v %v", census, err)
		}
		found := false
		for _, row := range census {
			if server.Id(row.ClientID) != slot {
				continue
			}
			found = true
			// its unit is the capture's own label, never the verify index's
			// keyed prefix (model.CensusUnitLabel)
			if !row.Eligible() || row.Coldkey != slotKey || row.Family != ledger.UnitIPv4 || row.Unit == ([32]byte{}) || row.Unit == model.VerifyEgressIpHashWithSettings(netip.MustParseAddr(slotIp), VerifySettings()) {
				t.Fatalf("the marked slot's census row %+v, want eligible at its own unit", row)
			}
		}
		if !found {
			t.Fatal("the census has no row for the marked slot")
		}
	})
}
