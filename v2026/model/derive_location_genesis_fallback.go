package model

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The geneses a derivation falls back to when a node's live rows no longer
// place it (connect/GEOMAP.md §5.1; B9, 2026-12-21).
//
// A provider's lookup lives on its connection's location row, and since
// 2026-12-10 a disconnect deletes the connection and, within a minute, its
// location (DisconnectNetworkClient, SweepClosedConnectionDependents). Its
// pings live a day (§5.7). So every provider that pinged and then left -- and
// had no egress probe in the week -- reached the derivation with no genesis,
// and its terms were dropped: 3 716 of 16 602 nodes and 35 774 terms on the
// 2026-12-21 02:08Z run, mostly short-lived clients of a few fleets that
// connect, ping and leave within the hour.
//
// Two places keep a provider's lookup past its connection:
//   - the ping report: when a provider reports its pings, the lookup of its
//     live connection is recorded beside them for as long as they are kept
//     (RecordPingerGenesis), so the pings carry the lookup they were measured
//     from;
//   - the provider's reliability row (network_client_location_reliability),
//     which keeps the place it was listed at for days after it leaves. That
//     place may be a derived one, and a derivation must never anchor to its
//     own answer, so only its country is taken -- a derived place is only
//     ever published in the provider's listed country -- and the node stands
//     at the country's representative with the country's width
//     (GetLastLookupCountryLocationIds).
//
// An extender's genesis is its directory row's place, which its latest
// activation writes; an activation whose lookup failed leaves it empty, and
// the country of the latest of its activations that did place it stands in,
// since the activation history keeps a country and no finer place
// (GetNetworkExtenderGeneses).

// The key of a provider's recorded lookup.
func pingerGenesisRedisKey(clientId server.Id) string {
	return "derive_locations.pinger_genesis:" + clientId.String()
}

// A recorded lookup, as stored.
type recordedPingerGenesis struct {
	RecordTime        time.Time  `json:"record_time"`
	NetworkId         *server.Id `json:"network_id,omitempty"`
	CityLocationId    server.Id  `json:"city_location_id"`
	RegionLocationId  server.Id  `json:"region_location_id"`
	CountryLocationId server.Id  `json:"country_location_id"`
	GenesisLocationId *server.Id `json:"genesis_location_id,omitempty"`
	AccuracyKm        *float32   `json:"accuracy_km,omitempty"`
}

// Records the lookup of the provider's live connection (the newest connected
// one, GetConnectionGenesisLocations) for `ttl`, the span its reported pings
// are kept, replacing what an earlier report recorded. A provider with no
// located connection records nothing, and keeps what it recorded before.
// Returns whether a lookup was recorded.
func RecordPingerGenesis(ctx context.Context, clientId server.Id, now time.Time, ttl time.Duration) bool {
	location, ok := GetConnectionGenesisLocations(ctx, []server.Id{clientId})[clientId]
	if !ok {
		return false
	}
	recordJson, err := json.Marshal(&recordedPingerGenesis{
		RecordTime:        now.UTC(),
		NetworkId:         location.NetworkId,
		CityLocationId:    location.CityLocationId,
		RegionLocationId:  location.RegionLocationId,
		CountryLocationId: location.CountryLocationId,
		GenesisLocationId: location.GenesisLocationId,
		AccuracyKm:        location.AccuracyKm,
	})
	if err != nil {
		panic(err)
	}
	server.Redis(ctx, func(client server.RedisClient) {
		server.Raise(client.Set(ctx, pingerGenesisRedisKey(clientId), recordJson, ttl).Err())
	})
	return true
}

// The lookups recorded for the providers that have one (RecordPingerGenesis),
// as their connection would give them, keyed by client id. One GET per
// provider, pipelined; a record that cannot be read is absent.
func GetRecordedPingerGeneses(ctx context.Context, clientIds []server.Id) map[server.Id]*ConnectionGenesisLocation {
	locations := map[server.Id]*ConnectionGenesisLocation{}
	if len(clientIds) == 0 {
		return locations
	}
	server.Redis(ctx, func(client server.RedisClient) {
		commands := make([]*redis.StringCmd, len(clientIds))
		_, err := client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, clientId := range clientIds {
				commands[i] = pipe.Get(ctx, pingerGenesisRedisKey(clientId))
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			server.Raise(err)
		}
		for i, command := range commands {
			value, err := command.Result()
			if err != nil {
				continue
			}
			recorded := &recordedPingerGenesis{}
			if json.Unmarshal([]byte(value), recorded) != nil {
				continue
			}
			locations[clientIds[i]] = &ConnectionGenesisLocation{
				ClientId:          clientIds[i],
				NetworkId:         recorded.NetworkId,
				CityLocationId:    recorded.CityLocationId,
				RegionLocationId:  recorded.RegionLocationId,
				CountryLocationId: recorded.CountryLocationId,
				GenesisLocationId: recorded.GenesisLocationId,
				AccuracyKm:        recorded.AccuracyKm,
			}
		}
	})
	return locations
}

// The country each provider's reliability row places it in, keyed by client
// id: the country of the place it was last listed at, kept for days after it
// leaves (network_client_location_reliability). Never its real country
// (provider_real_country.go), which the derivation would read as its own evidence. A
// provider with no row, or a row with no country, is absent.
func GetLastLookupCountryLocationIds(ctx context.Context, clientIds []server.Id) map[server.Id]server.Id {
	countryLocationIds := map[server.Id]server.Id{}
	if len(clientIds) == 0 {
		return countryLocationIds
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT client_id, `+connectionCountryLocationIdSql("network_client_location_reliability")+`
			FROM network_client_location_reliability
			WHERE client_id = ANY($1) AND country_location_id IS NOT NULL
			`,
			clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var countryLocationId server.Id
				server.Raise(result.Scan(&clientId, &countryLocationId))
				countryLocationIds[clientId] = countryLocationId
			}
		})
	})
	return countryLocationIds
}
