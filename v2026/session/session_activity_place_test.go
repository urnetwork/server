package session

// A session's use keeps no place (owner, 2026-12-10): a new use records no
// city, region, country or country code, and the sessions list, the
// observation's one reader, shows a use an earlier release recorded with its
// place without it, its location keys present and empty.

import (
	"encoding/json"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func TestSessionUseKeepsNoPlace(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr("198.51.100.81"), server.IpInfo{
		City:        "Pune",
		Region:      "Maharashtra",
		Regions:     []string{"Maharashtra"},
		Country:     "India",
		CountryCode: "in",
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)

		use := Testing_CreateClientSession(ctx, nil)
		use.ClientAddress = "198.51.100.81:443"
		observation := use.LastUsedObservation(now)
		if observation == nil {
			t.Fatal("no observation of the use")
		}
		if observation.City != "" || observation.Region != "" || observation.Country != "" || observation.CountryCode != "" {
			t.Fatalf("the use keeps a place: %+v", observation)
		}
		if observation.UnixTime != now.Unix() {
			t.Fatalf("the use's time = %d, want %d", observation.UnixTime, now.Unix())
		}
		// as stored and listed, the location keys stay, empty, for the apps
		// that read them
		encoded, err := json.Marshal(observation)
		if err != nil {
			t.Fatal(err)
		}
		var keys map[string]any
		if err := json.Unmarshal(encoded, &keys); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"city", "region", "country", "country_code"} {
			if value, ok := keys[key]; !ok || value != "" {
				t.Fatalf("the use's %s = %#v, want an empty string", key, value)
			}
		}

		// a use an earlier release recorded with its place is listed without
		// it
		actor := recoverySessionActor(t)
		claims := sessionFixtureCredential(actor.ByJwt.NetworkId, now)
		if _, err := RegisterNetworkSession(ctx, claims, "password", nil, false, now); err != nil {
			t.Fatal(err)
		}
		earlier := SessionLastUsed{UnixTime: now.Unix(), City: "Pune", Region: "Maharashtra", Country: "India", CountryCode: "in", DeviceType: "android", AppVersion: "1.2.3"}
		if err := writeSessionObservation(ctx, claims.NetworkId, *claims.SessionId, earlier, now); err != nil {
			t.Fatal(err)
		}
		result, err := GetNetworkSessionsPage(actor, &NetworkSessionsArgs{})
		if err != nil {
			t.Fatal(err)
		}
		for _, listed := range result.Sessions {
			if listed.SessionId != *claims.SessionId {
				continue
			}
			if listed.LastUsed == nil {
				t.Fatal("the session lists no use")
			}
			if listed.LastUsed.City != "" || listed.LastUsed.Region != "" || listed.LastUsed.Country != "" || listed.LastUsed.CountryCode != "" {
				t.Fatalf("the session lists its use with a place: %+v", listed.LastUsed)
			}
			if listed.LastUsed.DeviceType != "android" || listed.LastUsed.AppVersion != "1.2.3" || listed.LastUsed.UnixTime != now.Unix() {
				t.Fatalf("the session lists its use as %+v", listed.LastUsed)
			}
			return
		}
		t.Fatal("the session is not listed")
	})
}
