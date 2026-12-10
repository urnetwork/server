package session

// The place a session's use keeps is its address's country only (owner,
// 2026-12-10): a new use records no city or region, and the sessions list,
// the observation's one reader, shows a use an earlier release recorded with
// its country only.

import (
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func TestSessionUseKeepsTheCountryOnly(t *testing.T) {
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
		if observation.City != "" || observation.Region != "" {
			t.Fatalf("the use keeps city %q and region %q", observation.City, observation.Region)
		}
		if observation.Country != "India" || observation.CountryCode != "in" {
			t.Fatalf("the use keeps country %q (%q), want India (in)", observation.Country, observation.CountryCode)
		}

		// a use an earlier release recorded with its city and region is listed
		// with its country only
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
			if listed.LastUsed.City != "" || listed.LastUsed.Region != "" {
				t.Fatalf("the session lists its use in %q, %q", listed.LastUsed.City, listed.LastUsed.Region)
			}
			if listed.LastUsed.Country != "India" || listed.LastUsed.CountryCode != "in" || listed.LastUsed.DeviceType != "android" {
				t.Fatalf("the session lists its use as %+v", listed.LastUsed)
			}
			return
		}
		t.Fatal("the session is not listed")
	})
}
