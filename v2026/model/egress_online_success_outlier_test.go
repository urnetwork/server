package model

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The URL-success rule's country guard by network (owner decision
// 2026-12-06), pure: which networks of a country the guard leaves out, the
// verdict it then decides, the margin it holds them by, and the published
// guard that carries them. egress_online_success_outlier_db_test.go runs the
// same rule through the passes and FindProviders2.

// One network of a country: its measured providers there and those of them
// with a success.
type onlineOutlierTestNetwork struct {
	measured  int
	succeeded int
}

// count networks of one provider each, the first succeeded of them with a
// success.
func onlineOutlierTestSingles(count int, succeeded int) []onlineOutlierTestNetwork {
	networks := []onlineOutlierTestNetwork{}
	for index := range count {
		network := onlineOutlierTestNetwork{measured: 1}
		if index < succeeded {
			network.succeeded = 1
		}
		networks = append(networks, network)
	}
	return networks
}

// A pass's evidence for the networks of one country: each network's
// providers with five general URL runs, `succeeded` of them with every run
// passed and the rest with every run failed. Returns the filter, each
// provider's country and network, and each network's id and providers in the
// order given.
func onlineOutlierTestPopulation(
	countryCode string,
	networks []onlineOutlierTestNetwork,
) (
	filter providerCountFilter,
	clientIdCountryCodes map[server.Id]string,
	clientIdNetworkIds map[server.Id]server.Id,
	networkIds []server.Id,
	networkClientIds [][]server.Id,
) {
	filter = providerCountFilter{
		now:          onlineSuccessTestNow,
		healthCounts: map[server.Id]ProviderEgressHealthCounts{},
	}
	clientIdCountryCodes = map[server.Id]string{}
	clientIdNetworkIds = map[server.Id]server.Id{}
	for _, network := range networks {
		networkId := server.NewId()
		clientIds := []server.Id{}
		for index := range network.measured {
			clientId := server.NewId()
			ok := 0
			if index < network.succeeded {
				ok = 5
			}
			filter.healthCounts[clientId] = onlineSuccessTestCounts(ok, 5)
			clientIdCountryCodes[clientId] = countryCode
			clientIdNetworkIds[clientId] = networkId
			clientIds = append(clientIds, clientId)
		}
		networkIds = append(networkIds, networkId)
		networkClientIds = append(networkClientIds, clientIds)
	}
	return
}

// Which networks of a country the guard leaves out under the default floor
// (0.36), minimum (ten measured providers) and quorum (three networks with a
// success), at each case's gap. want holds the indexes of the networks left
// out, in the order the guard takes them, worst first.
func TestProviderOnlineSuccessOutlierNetworks(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	connect.AssertEqual(t, settings.OnlineSuccessCountryFloor, 0.36)
	connect.AssertEqual(t, settings.OnlineSuccessOutlierNetworkMinMeasured, 10)
	connect.AssertEqual(t, settings.OnlineSuccessOutlierNetworkGap, 0.3)
	connect.AssertEqual(t, settings.OnlineSuccessOutlierQuorumNetworks, 3)
	for _, c := range []struct {
		name     string
		networks []onlineOutlierTestNetwork
		gap      float64
		want     []int
	}{
		{
			// the shape of the US on Main on 2026-12-06: two fleets failing
			// about 99% of their runs, and a smaller one failing every run,
			// held most of a country whose other networks work. Neither the
			// first nor the first two are far below a rest that holds the
			// others; all three are below the rest without them.
			name: "fleets hold most of the country",
			networks: append([]onlineOutlierTestNetwork{
				{measured: 31000, succeeded: 300},
				{measured: 14000, succeeded: 100},
				{measured: 340, succeeded: 0},
				{measured: 100, succeeded: 90},
				{measured: 100, succeeded: 85},
			}, onlineOutlierTestSingles(300, 250)...),
			gap:  0.3,
			want: []int{2, 1, 0},
		},
		{
			name: "one fleet holds most of the country",
			networks: append([]onlineOutlierTestNetwork{
				{measured: 40000, succeeded: 360},
				{measured: 100, succeeded: 90},
				{measured: 100, succeeded: 85},
			}, onlineOutlierTestSingles(300, 250)...),
			gap:  0.3,
			want: []int{0},
		},
		{
			// each fleet judged with the other in the rest is not far below
			// it (9 of 32); worst first, both are (8 of 17)
			name: "two fleets that hide each other leave together",
			networks: append([]onlineOutlierTestNetwork{
				{measured: 15, succeeded: 1},
				{measured: 15, succeeded: 0},
				{measured: 10, succeeded: 4},
				{measured: 3, succeeded: 0},
			}, onlineOutlierTestSingles(4, 4)...),
			gap:  0.3,
			want: []int{1, 0},
		},
		{
			// the probe's own failure: no network is far below the rest
			name: "every network fails alike",
			networks: append([]onlineOutlierTestNetwork{
				{measured: 12, succeeded: 0},
				{measured: 10, succeeded: 1},
			}, onlineOutlierTestSingles(6, 2)...),
			gap: 0.3,
		},
		{
			name:     "two working networks are short of the quorum",
			networks: append([]onlineOutlierTestNetwork{{measured: 12, succeeded: 0}}, onlineOutlierTestSingles(2, 2)...),
			gap:      0.3,
		},
		{
			name:     "three working networks meet it",
			networks: append([]onlineOutlierTestNetwork{{measured: 12, succeeded: 0}}, onlineOutlierTestSingles(3, 3)...),
			gap:      0.3,
			want:     []int{0},
		},
		{
			// a household or an office, failing on its own line
			name:     "a network of fewer than ten stays in the share",
			networks: append([]onlineOutlierTestNetwork{{measured: 9, succeeded: 0}}, onlineOutlierTestSingles(3, 3)...),
			gap:      0.3,
		},
		{
			name:     "a network at the floor is no outlier",
			networks: append([]onlineOutlierTestNetwork{{measured: 25, succeeded: 9}}, onlineOutlierTestSingles(10, 10)...),
			gap:      0.3,
		},
		{
			name:     "a network just below the floor can be one",
			networks: append([]onlineOutlierTestNetwork{{measured: 25, succeeded: 8}}, onlineOutlierTestSingles(10, 10)...),
			gap:      0.3,
			want:     []int{0},
		},
		{
			// a network that works for most of its providers stays, below a
			// fleet left out
			name: "a working network stays beside a fleet that leaves",
			networks: append([]onlineOutlierTestNetwork{
				{measured: 12, succeeded: 0},
				{measured: 20, succeeded: 15},
			}, onlineOutlierTestSingles(3, 3)...),
			gap:  0.3,
			want: []int{0},
		},
		{
			// 0 + 0.3 is the rest's 3 of 10, compared exactly
			name:     "exactly the gap below the rest is left out",
			networks: append([]onlineOutlierTestNetwork{{measured: 10, succeeded: 0}}, onlineOutlierTestSingles(10, 3)...),
			gap:      0.3,
			want:     []int{0},
		},
		{
			name:     "less than the gap below the rest stays",
			networks: append([]onlineOutlierTestNetwork{{measured: 10, succeeded: 0}}, onlineOutlierTestSingles(100, 29)...),
			gap:      0.3,
		},
		{
			name:     "a gap of one leaves out a dead network beside a rest that never fails",
			networks: append([]onlineOutlierTestNetwork{{measured: 10, succeeded: 0}}, onlineOutlierTestSingles(3, 3)...),
			gap:      1,
			want:     []int{0},
		},
		{
			name:     "a gap above one leaves out none",
			networks: append([]onlineOutlierTestNetwork{{measured: 10, succeeded: 0}}, onlineOutlierTestSingles(3, 3)...),
			gap:      1.01,
		},
		{
			name:     "no network left out of a country with no other",
			networks: []onlineOutlierTestNetwork{{measured: 40, succeeded: 0}},
			gap:      0.3,
		},
	} {
		networkCounts := []providerOnlineSuccessNetworkCount{}
		for _, network := range c.networks {
			networkCounts = append(networkCounts, providerOnlineSuccessNetworkCount{
				networkId: server.NewId(),
				measured:  network.measured,
				succeeded: network.succeeded,
			})
		}
		// the order the networks are counted in decides nothing
		shuffled := slices.Clone(networkCounts)
		slices.Reverse(shuffled)
		outliers := selectProviderOnlineSuccessOutlierNetworks(
			shuffled,
			settings.OnlineSuccessCountryFloor,
			c.gap,
			settings.OnlineSuccessOutlierNetworkMinMeasured,
			settings.OnlineSuccessOutlierQuorumNetworks,
		)
		want := []server.Id{}
		for _, index := range c.want {
			want = append(want, networkCounts[index].networkId)
		}
		got := []server.Id{}
		for _, outlier := range outliers {
			got = append(got, outlier.networkId)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: left out %v, want %v", c.name, got, want)
		}
	}
}

// Two fleets of the same size and share leave in network id order, whatever
// the order they are counted in.
func TestProviderOnlineSuccessOutlierNetworksTieByNetworkId(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	first, second := server.NewId(), server.NewId()
	if second.Less(first) {
		first, second = second, first
	}
	networkCounts := []providerOnlineSuccessNetworkCount{
		{networkId: second, measured: 12},
		{networkId: first, measured: 12},
	}
	for _, network := range onlineOutlierTestSingles(4, 4) {
		networkCounts = append(networkCounts, providerOnlineSuccessNetworkCount{networkId: server.NewId(), measured: network.measured, succeeded: network.succeeded})
	}
	for range 2 {
		outliers := selectProviderOnlineSuccessOutlierNetworks(networkCounts, settings.OnlineSuccessCountryFloor, settings.OnlineSuccessOutlierNetworkGap, settings.OnlineSuccessOutlierNetworkMinMeasured, settings.OnlineSuccessOutlierQuorumNetworks)
		connect.AssertEqual(t, len(outliers), 2)
		connect.AssertEqual(t, outliers[0].networkId, first)
		connect.AssertEqual(t, outliers[1].networkId, second)
		slices.Reverse(networkCounts)
	}
}

// One fleet whose providers fail every run, twelve of seventeen measured
// providers in its country, no longer exempts the country. Counted provider
// by provider, as the guard counted before it read networks, 4 of 17 have a
// success, under the floor, and the exemption keeps all 13 without one in
// Online. Counted by network, the fleet is left out and the four working
// networks decide (4 of 5): its providers leave every bucket, and the line
// the score export logs names it. In za, where the rest is under the floor
// too (33 of 100), the fleet is left out and the country stays exempt, and
// the exemption keeps the fleet with the rest.
func TestOnlineUrlSuccessCountryGuardDecidesWithoutAFailingFleet(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	filter, clientIdCountryCodes, clientIdNetworkIds, networkIds, networkClientIds := onlineOutlierTestPopulation(
		"us",
		append([]onlineOutlierTestNetwork{{measured: 12, succeeded: 0}, {measured: 1, succeeded: 0}}, onlineOutlierTestSingles(4, 4)...),
	)
	fleetId, fleetClientId, deadClientId, workingClientId := networkIds[0], networkClientIds[0][0], networkClientIds[1][0], networkClientIds[2][0]
	zaFilter, zaClientIdCountryCodes, zaClientIdNetworkIds, zaNetworkIds, zaNetworkClientIds := onlineOutlierTestPopulation(
		"za",
		append([]onlineOutlierTestNetwork{{measured: 12, succeeded: 0}}, onlineOutlierTestSingles(100, 33)...),
	)
	for clientId, counts := range zaFilter.healthCounts {
		filter.healthCounts[clientId] = counts
		clientIdCountryCodes[clientId] = zaClientIdCountryCodes[clientId]
		clientIdNetworkIds[clientId] = zaClientIdNetworkIds[clientId]
	}

	// every provider its own network, as the guard counted before
	before := newProviderOnlineSuccessBaseline(filter, clientIdCountryCodes, nil, settings, nil)
	connect.AssertEqual(t, before.countryCodeCounts["us"], providerOnlineSuccessCount{Measured: 17, Succeeded: 4, NoSuccess: 13, Exempt: true})

	baseline := newProviderOnlineSuccessBaseline(filter, clientIdCountryCodes, clientIdNetworkIds, settings, nil)
	connect.AssertEqual(t, baseline.countryCodeCounts["us"], providerOnlineSuccessCount{
		Measured: 17, Succeeded: 4, NoSuccess: 13,
		OutlierNetworks: 1, OutlierMeasured: 12, OutlierSucceeded: 0,
		Exempt: false,
	})
	connect.AssertEqual(t, baseline.countryCodeCounts["za"], providerOnlineSuccessCount{
		Measured: 112, Succeeded: 33, NoSuccess: 79,
		OutlierNetworks: 1, OutlierMeasured: 12, OutlierSucceeded: 0,
		Exempt: true,
	})
	filter.onlineSuccessBaseline = baseline
	for name, c := range map[string]struct {
		clientId    server.Id
		countryCode string
		online      bool
		reason      string
	}{
		"a fleet provider":                 {clientId: fleetClientId, countryCode: "us", online: false, reason: ProviderExcludedNoSuccess},
		"a provider of its own that fails": {clientId: deadClientId, countryCode: "us", online: false, reason: ProviderExcludedNoSuccess},
		"a provider that works":            {clientId: workingClientId, countryCode: "us", online: true, reason: ""},
		"a fleet provider in za":           {clientId: zaNetworkClientIds[0][0], countryCode: "za", online: true, reason: ProviderExcludedHealth},
	} {
		decision := onlineSuccessTestDecide(filter, c.clientId, c.countryCode, settings)
		if decision.online != c.online || decision.reason != c.reason || decision.hardExcluded {
			t.Errorf("%s: decision %+v, want online %t for %q", name, decision, c.online, c.reason)
		}
	}

	exemptCountries := baseline.exemptCountries()
	connect.AssertEqual(t, len(exemptCountries), 1)
	connect.AssertEqual(t, *exemptCountries[0], ProviderOnlineSuccessExemptCountry{
		CountryCode: "za", Measured: 112, Succeeded: 33, Kept: 79,
		OutlierNetworks: 1, OutlierMeasured: 12, OutlierSucceeded: 0,
	})
	summary := baseline.logSummary()
	for _, part := range []string{
		"1 countries exempt keeping 79 providers [za 33/100 kept 79 without 1 outlier networks]",
		fmt.Sprintf("outlier networks left out in 2 countries [us 0/12 in 1 networks, largest %s 0/12, za 0/12 in 1 networks, largest %s 0/12]", fleetId, zaNetworkIds[0]),
	} {
		if !strings.Contains(summary, part) {
			t.Errorf("log summary %q is missing %q", summary, part)
		}
	}
	// a guard without outlier networks logs the line it logged before them
	if summary := before.logSummary(); strings.Contains(summary, "outlier") {
		t.Errorf("log summary %q names outlier networks the guard did not leave out", summary)
	}
}

// The floor's margin holds a verdict against the outlier networks too. In a
// country the previous guard exempted, a network leaves the share only once it
// is the gap plus the margin below the rest (0.33), and elsewhere once it is
// the gap below it (0.3), so a fleet whose share moves across the gap does not
// move the country in and out of its exemption between passes. Here the rest
// is 62 of 100 providers, each on its own network, and a fleet of 1,000
// decides the country while it stays in. With the plain gap in every pass,
// the fourth pass would leave the fleet out and end the exemption the third
// began, though the fleet's share moved by two points.
func TestOnlineUrlSuccessCountryGuardOutlierMargin(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	connect.AssertEqual(t, settings.OnlineSuccessCountryFloorMargin, 0.03)
	var previous *providerOnlineSuccessBaseline
	for index, c := range []struct {
		fleetSucceeded int
		exempt         bool
		outliers       int
	}{
		// without a previous guard, 0.31 is the gap below 0.62: the rest
		// decides
		{fleetSucceeded: 310, exempt: false, outliers: 1},
		{fleetSucceeded: 310, exempt: false, outliers: 1},
		// 0.33 is not the gap below 0.62: the fleet stays in, and 392 of
		// 1,100 (0.356) is under the floor
		{fleetSucceeded: 330, exempt: true, outliers: 0},
		// exempt last time, 0.31 is not the gap plus the margin below: in,
		// and 372 of 1,100 (0.338) holds the exemption
		{fleetSucceeded: 310, exempt: true, outliers: 0},
		// 0.28 is: out, and the rest's 0.62 ends the exemption
		{fleetSucceeded: 280, exempt: false, outliers: 1},
		// not exempt last time, 0.31 is the plain gap below again
		{fleetSucceeded: 310, exempt: false, outliers: 1},
	} {
		filter, clientIdCountryCodes, clientIdNetworkIds, _, _ := onlineOutlierTestPopulation(
			"in",
			append([]onlineOutlierTestNetwork{{measured: 1000, succeeded: c.fleetSucceeded}}, onlineOutlierTestSingles(100, 62)...),
		)
		baseline := newProviderOnlineSuccessBaseline(filter, clientIdCountryCodes, clientIdNetworkIds, settings, previous)
		previous = baseline
		count := baseline.countryCodeCounts["in"]
		if count.Exempt != c.exempt || count.OutlierNetworks != c.outliers {
			t.Errorf("pass %d, fleet %d of 1,000: exempt %t with %d outlier networks, want %t with %d", index, c.fleetSucceeded, count.Exempt, count.OutlierNetworks, c.exempt, c.outliers)
		}
	}
}

// The published guard carries each country's outlier networks beside its
// counts, and a reader decodes them. A guard published before them, without
// them, reads as none left out, and one whose outlier counts do not add up is
// not trusted.
func TestProviderOnlineSuccessBaselineDocumentCarriesOutlierNetworks(t *testing.T) {
	baseline := onlineSuccessTestBaseline(0.36, map[string]providerOnlineSuccessCount{
		"us": {Measured: 17, Succeeded: 4, NoSuccess: 13, OutlierNetworks: 1, OutlierMeasured: 12},
		"vn": {Measured: 10, Succeeded: 1, NoSuccess: 9},
	})
	baseline.margin = 0.03
	// decided without the outlier networks: us 4 of 5, vn 1 of 10
	connect.AssertEqual(t, baseline.exempt("us"), false)
	connect.AssertEqual(t, baseline.exempt("vn"), true)
	publishTime := onlineSuccessTestNow.Add(5 * time.Minute)
	value, err := encodeProviderOnlineSuccessBaseline(baseline, publishTime)
	connect.AssertEqual(t, err, nil)
	for _, part := range []string{
		`"us":{"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":12}`,
		`"vn":{"measured":10,"succeeded":1,"no_success":9,"exempt":true}`,
	} {
		if !strings.Contains(string(value), part) {
			t.Errorf("published guard %s is missing %s", value, part)
		}
	}
	decoded, err := decodeProviderOnlineSuccessBaseline(value, publishTime)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, decoded.countryCodeCounts, baseline.countryCodeCounts)
	connect.AssertEqual(t, decoded.exempt("us"), false)
	connect.AssertEqual(t, decoded.exempt("vn"), true)

	// as the code before the outlier networks wrote it
	before, err := decodeProviderOnlineSuccessBaseline([]byte(`{"version":2,"compute_time":"2026-10-13T21:00:00Z","publish_time":"2026-10-13T21:00:00Z","enabled":true,"floor":0.36,"margin":0.03,"countries":{"us":{"measured":17,"succeeded":4,"no_success":13,"exempt":true}}}`), onlineSuccessTestNow)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, before.countryCodeCounts["us"], providerOnlineSuccessCount{Measured: 17, Succeeded: 4, NoSuccess: 13, Exempt: true})

	for name, country := range map[string]string{
		"more outlier providers than the country": `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":18`,
		"the whole country":                       `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":17`,
		"more outlier successes than providers":   `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":2,"outlier_succeeded":3`,
		"more outlier successes than the country": `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":12,"outlier_succeeded":5`,
		"networks without providers":              `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1`,
		"providers without networks":              `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_measured":12`,
		"more networks than providers":            `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":3,"outlier_measured":2`,
		"negative":                                `"measured":17,"succeeded":4,"no_success":13,"exempt":false,"outlier_networks":1,"outlier_measured":12,"outlier_succeeded":-1`,
	} {
		document := `{"version":2,"compute_time":"2026-10-13T21:00:00Z","publish_time":"2026-10-13T21:00:00Z","enabled":true,"floor":0.36,"margin":0.03,"countries":{"us":{` + country + `}}}`
		if _, err := decodeProviderOnlineSuccessBaseline([]byte(document), onlineSuccessTestNow); err == nil {
			t.Errorf("%s: a reader accepted an untrustworthy guard", name)
		}
	}
}
