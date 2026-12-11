// Every location list publishes only modern supply (FP2-MODERN.md "The
// location list"; owner, 2026-12-10: "Modern-only list"): the initial list
// (GET /network/provider-locations), the blank list and every search (POST
// /network/find-provider-locations), for every client, post-quantum on or
// off, as the score export counted it in each location's filter. Every lookup
// answers only modern providers, so a location without them would be offered
// and then answer no provider.
package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The filter document the export writes, under a type of the test's own:
// gob matches fields by name, so the fixture writes and reads the same
// document whatever fields ClientFilter holds.
type providerPickerModernTestFilter struct {
	Count                      int
	NetReliabilityWeight       float64
	ModernCount                int
	ModernNetReliabilityWeight float64
	ModernCounted              bool
}

// The filter document of an export before the modern count.
type providerPickerModernTestOldFilter struct {
	Count                int
	NetReliabilityWeight float64
}

// The request body as the sdk sends it, decoded the way the api does.
func providerPickerModernTestArgs(t testing.TB, body string) *FindLocationsArgs {
	t.Helper()
	var findLocations FindLocationsArgs
	if err := json.Unmarshal([]byte(body), &findLocations); err != nil {
		t.Fatal(err)
	}
	return &findLocations
}

// The listed locations by id.
func providerPickerModernTestListed(result *FindLocationsResult) map[server.Id]*LocationResult {
	locationResults := map[server.Id]*LocationResult{}
	for _, locationResult := range result.Locations {
		locationResults[locationResult.LocationId] = locationResult
	}
	return locationResults
}

// Every list a client reads without a query, by what it reads: the initial
// list, and the blank list of a client with post-quantum off and of one with
// it on.
func providerPickerModernTestBlankLists(t testing.TB, clientSession *session.ClientSession) map[string]*FindLocationsResult {
	t.Helper()
	initial, err := GetProviderLocations(clientSession)
	connect.AssertEqual(t, err, nil)
	lists := map[string]*FindLocationsResult{
		"initial list": initial,
	}
	for name, body := range map[string]string{
		"blank list, post-quantum off": `{"query":""}`,
		"blank list, post-quantum on":  `{"query":"","require_modern_provider":true}`,
	} {
		result, err := FindProviderLocations(providerPickerModernTestArgs(t, body), clientSession)
		connect.AssertEqual(t, err, nil)
		lists[name] = result
	}
	return lists
}

// The location a list reads the filters for, as the export writes one per
// caller location.
func providerPickerModernTestCallerLocationId(t testing.TB, clientSession *session.ClientSession) server.Id {
	t.Helper()
	clientIp, _, err := clientSession.ParseClientIpPort()
	connect.AssertEqual(t, err, nil)
	ipInfo, err := server.GetIpInfo(clientIp)
	connect.AssertEqual(t, err, nil)
	return countryCodeLocationIds()[ipInfo.CountryCode]
}

// Four countries: modern supply that is stable, modern supply below the
// stability bar, no modern supply, and a filter from an export before the
// modern count. Every list, whatever the client sends, offers the two with
// modern supply, counted and judged by their modern providers, and neither
// the country without modern supply nor the one whose modern supply was never
// counted.
func TestProviderLocationsListOnlyModernSupply(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		country := func(name string, countryCode string, clientCount int) *ClientLocation {
			return &ClientLocation{
				LocationId:   server.NewId(),
				LocationType: LocationTypeCountry,
				Name:         name,
				CountryCode:  countryCode,
				ClientCount:  clientCount,
			}
		}
		modernCountry := country("Synthetic modern country", "xa", 3)
		thinModernCountry := country("Synthetic thin modern country", "xb", 4)
		classicalCountry := country("Synthetic classical country", "xc", 2)
		uncountedCountry := country("Synthetic uncounted country", "xd", 5)
		filters := map[server.Id]any{
			modernCountry.LocationId: &providerPickerModernTestFilter{
				Count:                      3,
				NetReliabilityWeight:       3 * MinStableNetReliabilityWeight,
				ModernCount:                2,
				ModernNetReliabilityWeight: 2 * MinStableNetReliabilityWeight,
				ModernCounted:              true,
			},
			thinModernCountry.LocationId: &providerPickerModernTestFilter{
				Count:                      4,
				NetReliabilityWeight:       4 * MinStableNetReliabilityWeight,
				ModernCount:                1,
				ModernNetReliabilityWeight: MinStableNetReliabilityWeight / 2,
				ModernCounted:              true,
			},
			classicalCountry.LocationId: &providerPickerModernTestFilter{
				Count:                2,
				NetReliabilityWeight: 2 * MinStableNetReliabilityWeight,
				ModernCounted:        true,
			},
			uncountedCountry.LocationId: &providerPickerModernTestOldFilter{
				Count:                5,
				NetReliabilityWeight: 5 * MinStableNetReliabilityWeight,
			},
		}
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "picker-modern", false, false))
		callerLocationId := providerPickerModernTestCallerLocationId(t, clientSession)
		server.Redis(ctx, func(r server.RedisClient) {
			initial := &InitialClientLocations{
				Locations: []*ClientLocation{modernCountry, thinModernCountry, classicalCountry, uncountedCountry},
			}
			server.Raise(r.Set(ctx, initialClientLocationsKey(), gobEncodeForTest(t, initial), time.Minute).Err())
			for locationId, filter := range filters {
				key := clientScoreLocationFilterKey(false, RankModeQuality, locationId, callerLocationId)
				server.Raise(r.Set(ctx, key, gobEncodeForTest(t, filter), time.Minute).Err())
			}
		})

		for name, result := range providerPickerModernTestBlankLists(t, clientSession) {
			listed := providerPickerModernTestListed(result)
			if location := listed[modernCountry.LocationId]; location == nil || location.ProviderCount != 2 || !location.Stable {
				t.Errorf("%s: modern supply listed %+v, want 2 providers, stable", name, location)
			}
			if location := listed[thinModernCountry.LocationId]; location == nil || location.ProviderCount != 1 || location.Stable {
				t.Errorf("%s: thin modern supply listed %+v, want 1 provider, not stable", name, location)
			}
			if location := listed[classicalCountry.LocationId]; location != nil {
				t.Errorf("%s: listed %+v, a country without modern supply", name, location)
			}
			if location := listed[uncountedCountry.LocationId]; location != nil {
				t.Errorf("%s: listed %+v, a country whose modern supply was never counted", name, location)
			}
			if len(result.Locations) != 2 || result.CountryCount != 2 || result.StableCount != 1 {
				t.Errorf("%s: %d locations, %d countries, %d stable, want 2, 2 and 1", name, len(result.Locations), result.CountryCount, result.StableCount)
			}
		}
	})
}

// A search lists only the matches with modern supply, whatever the client
// sends: of two cities its query matches, the one whose providers are all
// classical is left out, and the one with a modern provider is listed with its
// modern providers.
func TestProviderLocationSearchListsOnlyModernSupply(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := func(name string, clientCount int) *ClientLocation {
			return &ClientLocation{
				LocationId:   server.NewId(),
				LocationType: LocationTypeCity,
				Name:         name,
				CountryCode:  "xa",
				ClientCount:  clientCount,
			}
		}
		modernCity := city("Synthetic modern city", 3)
		classicalCity := city("Synthetic classical city", 2)
		filters := map[server.Id]*providerPickerModernTestFilter{
			modernCity.LocationId: {
				Count:                      3,
				NetReliabilityWeight:       3 * MinStableNetReliabilityWeight,
				ModernCount:                1,
				ModernNetReliabilityWeight: MinStableNetReliabilityWeight,
				ModernCounted:              true,
			},
			classicalCity.LocationId: {
				Count:                2,
				NetReliabilityWeight: 2 * MinStableNetReliabilityWeight,
				ModernCounted:        true,
			},
		}
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "picker-modern-search", false, false))
		callerLocationId := providerPickerModernTestCallerLocationId(t, clientSession)
		server.Redis(ctx, func(r server.RedisClient) {
			for _, clientLocation := range []*ClientLocation{modernCity, classicalCity} {
				server.Raise(r.Set(ctx, clientLocationKey(clientLocation.LocationId), gobEncodeForTest(t, clientLocation), time.Minute).Err())
				key := clientScoreLocationFilterKey(false, RankModeQuality, clientLocation.LocationId, callerLocationId)
				server.Raise(r.Set(ctx, key, gobEncodeForTest(t, filters[clientLocation.LocationId]), time.Minute).Err())
			}
		})
		// both cities go by one name, as two places can
		for _, clientLocation := range []*ClientLocation{modernCity, classicalCity} {
			locationSearch().Add(ctx, "syntheticmodernsearch", clientLocation.LocationId, 0)
		}

		for _, body := range []string{
			`{"query":"syntheticmodernsearch"}`,
			`{"query":"syntheticmodernsearch","require_modern_provider":true}`,
		} {
			result, err := FindProviderLocations(providerPickerModernTestArgs(t, body), clientSession)
			connect.AssertEqual(t, err, nil)
			listed := providerPickerModernTestListed(result)
			if location := listed[modernCity.LocationId]; location == nil || location.ProviderCount != 1 || !location.Stable {
				t.Errorf("%s: modern supply listed %+v, want 1 provider, stable", body, location)
			}
			if location := listed[classicalCity.LocationId]; location != nil {
				t.Errorf("%s: listed %+v, a city without modern supply", body, location)
			}
			if len(result.Locations) != 1 || result.CityCount != 1 {
				t.Errorf("%s: %d locations, %d cities, want 1 and 1", body, len(result.Locations), result.CityCount)
			}
		}
	})
}
