package work

import (
	"bytes"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What a provider's probed egress row holds, for the retention test.
type egressRetentionRow struct {
	exists bool
	// the keyed egress, its class and its carrier are all set
	keyed bool
	// all three are cleared to their empty values, the stable count to zero
	cleared bool
}

func readEgressRetentionRow(t testing.TB, clientId server.Id) egressRetentionRow {
	t.Helper()
	ctx := t.Context()
	row := egressRetentionRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					egress_key IS NOT NULL AND egress_key_observed_at IS NOT NULL AND 0 < egress_key_stable_count AND
					egress_class <> '' AND egress_class_observed_at IS NOT NULL AND
					0 < egress_asn AND egress_asn_org <> '' AND egress_mobile,
					egress_key IS NULL AND egress_key_observed_at IS NULL AND egress_key_stable_count = 0 AND
					egress_class = '' AND egress_class_epoch = 0 AND egress_class_observed_at IS NULL AND
					egress_asn = 0 AND egress_asn_org = '' AND NOT egress_mobile
				FROM provider_egress_location
				WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row.exists = true
				server.Raise(result.Scan(&row.keyed, &row.cleared))
			}
		})
	})
	return row
}

// The hourly egress sweep keeps a probed location 7 days, which every reader
// already trusts, and its keyed egress, class and carrier 24 hours, as long as
// their readers trust them (owner 2026-12-12). Before, it kept a location 28
// days and the key, class and carrier with it, and ran every 6 hours.
func TestProbedEgressIsKeptAsLongAsItsReadersTrustIt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		location := &model.Location{LocationType: model.LocationTypeCountry, Country: "Australia", CountryCode: "au"}
		model.CreateLocation(ctx, location)
		probed := func(observedAt time.Time, keyObservedAt time.Time, ip string) server.Id {
			clientId := server.NewId()
			model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  location.LocationId,
				CountryCode: "au",
				ObservedAt:  observedAt,
			})
			model.SetProviderEgressKeyClassAndCarrier(
				ctx,
				clientId,
				netip.MustParseAddr(ip),
				"residential",
				1,
				&model.ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true},
				keyObservedAt,
			)
			return clientId
		}
		eightDays := probed(now.Add(-8*24*time.Hour), now.Add(-8*24*time.Hour), "192.0.2.110")
		sixDays := probed(now.Add(-6*24*time.Hour), now.Add(-6*24*time.Hour), "192.0.2.111")
		dayAndHour := probed(now.Add(-25*time.Hour), now.Add(-25*time.Hour), "192.0.2.112")
		fresh := probed(now.Add(-23*time.Hour), now.Add(-23*time.Hour), "192.0.2.113")
		if row := readEgressRetentionRow(t, dayAndHour); !row.keyed {
			t.Fatalf("the fixture's row is not keyed: %+v", row)
		}

		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		if _, err := RemoveExpiredProviderEgressLocations(&RemoveExpiredProviderEgressLocationsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}

		if row := readEgressRetentionRow(t, eightDays); row.exists {
			t.Fatal("a location probed 8 days ago is kept")
		}
		for name, clientId := range map[string]server.Id{"6 days": sixDays, "25 hours": dayAndHour} {
			if row := readEgressRetentionRow(t, clientId); !row.exists || !row.cleared {
				t.Fatalf("the row probed %s ago = %+v, want the location with no key, class or carrier", name, row)
			}
		}
		if row := readEgressRetentionRow(t, fresh); !row.exists || !row.keyed {
			t.Fatalf("the row probed 23 hours ago = %+v, want its key, class and carrier", row)
		}
		// a cleared row takes the next probe's key afresh, its stable count
		// restarted
		model.SetProviderEgressKeyClassAndCarrier(ctx, dayAndHour, netip.MustParseAddr("192.0.2.112"), "residential", 1, &model.ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}, now)
		if row := readEgressRetentionRow(t, dayAndHour); !row.keyed {
			t.Fatalf("a probe after the clearing stored %+v", row)
		}
	})
}

// The address under a unique-exit cutover's second key goes with the key, 24
// hours after its probe: it names the same exit (provider sweep Q5, Q9).
func TestProbedEgressSecondKeyIsClearedWithTheKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetUniqueExitKeySecrets(bytes.Repeat([]byte{0x61}, 32), bytes.Repeat([]byte{0x62}, 32))()
		now := server.NowUtc()
		location := &model.Location{LocationType: model.LocationTypeCountry, Country: "Australia", CountryCode: "au"}
		model.CreateLocation(ctx, location)
		probed := func(observedAt time.Time, ip string) server.Id {
			clientId := server.NewId()
			model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{ClientId: clientId, LocationId: location.LocationId, CountryCode: "au", ObservedAt: observedAt})
			model.SetProviderEgressKeyClassAndCarrier(ctx, clientId, netip.MustParseAddr(ip), "residential", 1, &model.ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}, observedAt)
			return clientId
		}
		secondKeyed := func(clientId server.Id) (keyed bool, alt bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT egress_key IS NOT NULL, egress_key_alt IS NOT NULL FROM provider_egress_location WHERE client_id = $1`, clientId).Scan(&keyed, &alt))
			})
			return
		}
		old := probed(now.Add(-25*time.Hour), "192.0.2.120")
		fresh := probed(now.Add(-23*time.Hour), "192.0.2.121")
		for _, clientId := range []server.Id{old, fresh} {
			if keyed, alt := secondKeyed(clientId); !keyed || !alt {
				t.Fatalf("a probe during a cutover stored key %t and second key %t", keyed, alt)
			}
		}

		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		if _, err := RemoveExpiredProviderEgressLocations(&RemoveExpiredProviderEgressLocationsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}
		if keyed, alt := secondKeyed(old); keyed || alt {
			t.Fatalf("the row probed 25 hours ago kept key %t and second key %t", keyed, alt)
		}
		if keyed, alt := secondKeyed(fresh); !keyed || !alt {
			t.Fatalf("the row probed 23 hours ago lost key %t or second key %t", !keyed, !alt)
		}
	})
}
