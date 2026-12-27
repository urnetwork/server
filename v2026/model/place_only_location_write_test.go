package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A write that changes only where a connection is listed keeps the ARIN facts
// of the connection's address, the subscriber mark among them: a probe in
// another country (RelocateConnectionsToProbedEgress) and a relisting after a
// derivation (RelistConnection). The guards of network_client_location cleared
// the mark on both, since neither supplied a write token, so a verified
// provider was refused by Quality until it connected again.

// The ARIN facts one connection's row holds, of both databases, and its write
// tokens apart from them.
type placeOnlyTestFacts struct {
	risk        bool
	nonQuality  bool
	verified    bool
	epoch       int64
	oldRisk     bool
	oldVerified bool
	oldEpoch    int64
	foreign     int
}

func placeOnlyTestRow(t testing.TB, ctx context.Context, connectionId server.Id) (facts placeOnlyTestFacts, countryLocationId server.Id, token server.Id, oldToken server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT
				arin_risk, arin_non_quality, arin_quality_verified, arin_database_build_epoch,
				arin_old_risk, arin_old_quality_verified, arin_old_database_build_epoch,
				net_type_foreign,
				country_location_id, arin_quality_write_token, arin_old_quality_write_token
			FROM network_client_location
			WHERE connection_id = $1
			`,
			connectionId,
		).Scan(
			&facts.risk, &facts.nonQuality, &facts.verified, &facts.epoch,
			&facts.oldRisk, &facts.oldVerified, &facts.oldEpoch,
			&facts.foreign,
			&countryLocationId, &token, &oldToken,
		))
	})
	return
}

// The facts of a verified subscriber in both databases, listed with its lookup.
func placeOnlyTestScores(lookup *Location) *ConnectionLocationScores {
	lookupAt := server.NowUtc()
	return &ConnectionLocationScores{
		ArinQualityVerified:       true,
		ArinLookupAt:              &lookupAt,
		ArinDatabaseBuildEpoch:    1800086400,
		ArinOldQualityVerified:    true,
		ArinOldDatabaseBuildEpoch: 1800000000,
		GenesisLocationId:         &lookup.LocationId,
	}
}

// Asserts that the connection of a place-only write moved to `place` and holds
// the facts it held before under fresh tokens.
func requirePlaceOnlyWriteKeptFacts(t testing.TB, ctx context.Context, provider *egressTestProvider, place *Location, move func()) {
	t.Helper()
	before, countryLocationId, token, oldToken := placeOnlyTestRow(t, ctx, provider.connectionId)
	if countryLocationId == place.CountryLocationId {
		t.Fatal("the fixture's connection is already listed at the place")
	}
	move()
	after, countryLocationId, afterToken, afterOldToken := placeOnlyTestRow(t, ctx, provider.connectionId)
	if countryLocationId != place.CountryLocationId {
		t.Fatalf("the connection is listed in %s, want %s", countryLocationId, place.CountryLocationId)
	}
	if after != before {
		t.Fatalf("a new place changed the facts of the address: %+v, was %+v", after, before)
	}
	if afterToken == token || afterOldToken == oldToken {
		t.Fatal("the write repeated an earlier write token")
	}
}

// A verified subscriber whose exit a probe observes in another country is
// listed there and stays a verified subscriber in both databases, so Quality
// still admits it; a provider without the mark is moved and gets none.
func TestRelocationKeepsTheSubscriberMark(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		listed := egressTestCity(ctx, "Mark Listed City", "Mark Listed Region", "United States", "us")
		exit := egressTestCity(ctx, "Mark Exit City", "Mark Exit Region", "Canada", "ca")
		relocate := func(provider *egressTestProvider) {
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:      provider.clientId,
				LocationId:    exit.LocationId,
				CountryCode:   "ca",
				CityConfident: true,
				ObservedAt:    server.NowUtc(),
			})
			relocation := RelocateConnectionsToProbedEgress(ctx, provider.clientId)
			if relocation == nil || len(relocation.Relocations) != 1 {
				t.Fatalf("relocation %+v, want the one live connection moved", relocation)
			}
		}

		verified := egressTestConnect(ctx, t, listed, egressTestFast, nil, placeOnlyTestScores(listed))
		if subscriberQualityTestRefused(ctx, t, verified.clientId) {
			t.Fatal("the fixture's verified subscriber is refused before the probe")
		}
		requirePlaceOnlyWriteKeptFacts(t, ctx, verified, exit, func() { relocate(verified) })
		if subscriberQualityTestRefused(ctx, t, verified.clientId) {
			t.Fatal("Quality refuses a verified subscriber that a probe moved")
		}

		unverifiedScores := placeOnlyTestScores(listed)
		unverifiedScores.ArinQualityVerified = false
		unverifiedScores.ArinOldQualityVerified = false
		unverified := egressTestConnect(ctx, t, listed, egressTestFast, nil, unverifiedScores)
		requirePlaceOnlyWriteKeptFacts(t, ctx, unverified, exit, func() { relocate(unverified) })
		if !subscriberQualityTestRefused(ctx, t, unverified.clientId) {
			t.Fatal("a move gave the subscriber mark to a provider without it")
		}
	})
}

// The same for a relisting, at the lookup, which it keeps beside the listing,
// and at a probed place, where it clears the lookup.
func TestRelistingKeepsTheSubscriberMark(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		derived := egressTestCity(ctx, "Mark Derived City", "Mark Derived Region", "Gabon", "ga")
		lookup := egressTestCity(ctx, "Mark Lookup City", "Mark Lookup Region", "Cameroon", "cm")
		probed := egressTestCity(ctx, "Mark Probed City", "Mark Probed Region", "Congo", "cg")
		provider := egressTestConnect(ctx, t, derived, egressTestFast, nil, placeOnlyTestScores(lookup))
		for _, step := range []struct {
			place       *Location
			keepGenesis bool
		}{
			{place: lookup, keepGenesis: true},
			{place: probed, keepGenesis: false},
		} {
			requirePlaceOnlyWriteKeptFacts(t, ctx, provider, step.place, func() {
				listing := GetLiveConnectionListings(ctx, []server.Id{provider.clientId})[0]
				if !RelistConnection(ctx, listing, step.place.LocationId, step.keepGenesis) {
					t.Fatalf("the connection was not listed at %s", step.place.City)
				}
			})
			if subscriberQualityTestRefused(ctx, t, provider.clientId) {
				t.Fatalf("Quality refuses a verified subscriber relisted at %s", step.place.City)
			}
		}
	})
}

// The guards stay as strict as they are for a writer that supplies no fresh
// token, on a row a place-only write has written: the relocation and the
// upsert of an older process, and a repeated token, each clear the mark and
// the old database's facts, and a later place-only write does not bring them
// back.
func TestAWriteWithoutAFreshTokenClearsTheMarkAPlaceOnlyWriteKept(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		derived := egressTestCity(ctx, "Guard Derived City", "Guard Derived Region", "Gabon", "ga")
		lookup := egressTestCity(ctx, "Guard Lookup City", "Guard Lookup Region", "Cameroon", "cm")
		for _, writer := range []struct {
			name  string
			write func(tx server.PgTx, provider *egressTestProvider, token server.Id, oldToken server.Id)
		}{
			{name: "older relocation", write: func(tx server.PgTx, provider *egressTestProvider, _ server.Id, _ server.Id) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_location SET
					city_location_id=$2, region_location_id=$3, country_location_id=$4, genesis_location_id=NULL, accuracy_km=NULL
					WHERE connection_id=$1`, provider.connectionId, derived.CityLocationId, derived.RegionLocationId, derived.CountryLocationId))
			}},
			{name: "older upsert", write: func(tx server.PgTx, provider *egressTestProvider, _ server.Id, _ server.Id) {
				server.RaisePgResult(tx.Exec(ctx, subscriberLegacyLocationUpsertSql,
					provider.connectionId, provider.clientId, derived.CityLocationId, derived.RegionLocationId, derived.CountryLocationId,
					0, 0, 0, 0, provider.networkId, nil, nil, false, false, nil, int64(1800086400)))
			}},
			{name: "repeated token", write: func(tx server.PgTx, provider *egressTestProvider, token server.Id, oldToken server.Id) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_location SET
					country_location_id=$2, arin_quality_verified=true, arin_quality_write_token=$3, arin_old_quality_verified=true, arin_old_quality_write_token=$4
					WHERE connection_id=$1`, provider.connectionId, derived.CountryLocationId, token, oldToken))
			}},
		} {
			provider := egressTestConnect(ctx, t, derived, egressTestFast, nil, placeOnlyTestScores(lookup))
			listing := GetLiveConnectionListings(ctx, []server.Id{provider.clientId})[0]
			if !RelistConnection(ctx, listing, lookup.LocationId, true) {
				t.Fatalf("%s: the connection was not relisted", writer.name)
			}
			facts, _, token, oldToken := placeOnlyTestRow(t, ctx, provider.connectionId)
			if !facts.verified || !facts.oldVerified {
				t.Fatalf("%s: the relisting cleared the mark: %+v", writer.name, facts)
			}
			server.Tx(ctx, func(tx server.PgTx) { writer.write(tx, provider, token, oldToken) })
			requireCleared := func(when string) {
				facts, _, _, _ := placeOnlyTestRow(t, ctx, provider.connectionId)
				if facts.verified || facts.oldVerified || facts.oldEpoch != 0 {
					t.Fatalf("%s: %s the row holds %+v, want no mark and no old facts", writer.name, when, facts)
				}
			}
			requireCleared("after the write")

			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:      provider.clientId,
				LocationId:    lookup.LocationId,
				CountryCode:   "cm",
				CityConfident: true,
				ObservedAt:    server.NowUtc().Add(time.Second),
			})
			if relocation := RelocateConnectionsToProbedEgress(ctx, provider.clientId); relocation == nil || len(relocation.Relocations) != 1 {
				t.Fatalf("%s: relocation %+v, want the one live connection moved", writer.name, relocation)
			}
			requireCleared("after a later relocation")
		}
	})
}
