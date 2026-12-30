package model

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Where providers are answered, by country and by exit address (owner
// decision 2026-12-18): (a) a probe that observes a provider's exit in
// another country moves its live listings there, so find-providers answers
// it for that country and no longer for the one it was listed in; (c) the
// exits of one egress address count once in an answer.

// A provider listed in the United States, whose probe then observes its exit
// in Canada: once its live listings move (RelocateConnectionsToProbedEgress,
// as the probe ingest moves them), the next rollup and score export answer it
// for Canada and no longer for the United States. A provider whose probe
// agrees with its listing moves nothing.
func TestRelocatedConnectionIsAnsweredForTheProbesCountryOnly(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		usCity := egressTestCity(ctx, "Relocation Us City", "Relocation Us Region", "United States", "us")
		caCity := egressTestCity(ctx, "Relocation Ca City", "Relocation Ca Region", "Canada", "ca")
		usSpecs := []*ProviderSpec{{LocationId: &usCity.CountryLocationId}}
		caSpecs := []*ProviderSpec{{LocationId: &caCity.CountryLocationId}}

		stay := egressTestConnect(ctx, t, usCity, egressTestFast, nil, nil)
		egressTestProbed(ctx, stay, usCity, 0, "us")
		moved := egressTestConnect(ctx, t, usCity, egressTestFast, nil, nil)
		egressTestProbed(ctx, moved, usCity, 0, "us")
		egressTestPasses(ctx, t)
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			us := egressTestIds(egressTestFind(ctx, t, usSpecs, rankMode, 10, false, server.NewId()))
			if !slices.Contains(us, moved.clientId) || !slices.Contains(us, stay.clientId) {
				t.Fatalf("%s: before the probe the United States answer %v holds both providers", rankMode, us)
			}
		}

		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:      moved.clientId,
			LocationId:    caCity.LocationId,
			CountryCode:   "ca",
			CityConfident: true,
			ObservedAt:    server.NowUtc().Add(time.Second),
		})
		relocation := RelocateConnectionsToProbedEgress(ctx, moved.clientId)
		stayRelocation := RelocateConnectionsToProbedEgress(ctx, stay.clientId)

		egressTestPasses(ctx, t)
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			us := egressTestIds(egressTestFind(ctx, t, usSpecs, rankMode, 10, false, server.NewId()))
			if slices.Contains(us, moved.clientId) {
				t.Errorf("%s: the United States answer %v still holds the provider whose exit is in Canada", rankMode, us)
			}
			if !slices.Contains(us, stay.clientId) {
				t.Errorf("%s: the United States answer %v lost the provider that stayed", rankMode, us)
			}
			ca := egressTestIds(egressTestFind(ctx, t, caSpecs, rankMode, 10, false, server.NewId()))
			if !slices.Contains(ca, moved.clientId) {
				t.Errorf("%s: the Canada answer %v does not hold the relocated provider", rankMode, ca)
			}
		}

		if relocation == nil || len(relocation.Relocations) != 1 {
			t.Fatalf("relocation %+v, want the one live connection moved", relocation)
		}
		connect.AssertEqual(t, relocation.Relocations[0].ConnectionId, moved.connectionId)
		connect.AssertEqual(t, relocation.Relocations[0].FromCountryCode, "us")
		connect.AssertEqual(t, relocation.Relocations[0].ToCountryCode, "ca")
		connect.AssertEqual(t, relocation.Probe.Unstable(), false)
		if stayRelocation == nil || len(stayRelocation.Relocations) != 0 {
			t.Fatalf("a probe that agrees with its listing moved %+v", stayRelocation)
		}
	})
}

// A probe that changed the provider's country within a day of the probe
// before it is unstable, which the relocation count labels.
func TestProviderEgressLocationUnstable(t *testing.T) {
	for _, c := range []struct {
		verdict string
		reason  string
		want    bool
	}{
		{verdict: "suspect", reason: "unstable", want: true},
		{verdict: "verified", reason: "", want: false},
		{verdict: ProviderEgressVerdictUnverified, reason: "no_consensus", want: false},
	} {
		probe := &ProviderEgressLocation{Verdict: c.verdict, VerdictReason: c.reason}
		if probe.Unstable() != c.want {
			t.Errorf("%s/%s: unstable %t, want %t", c.verdict, c.reason, probe.Unstable(), c.want)
		}
	}
}

// Records a fresh probe of the client whose exit is exitIp: a probe row and
// the keyed egress the payout diversity rule groups by.
func exitCountryTestEgressKey(ctx context.Context, clientId server.Id, exitIp string) {
	observedAt := server.NowUtc()
	SetProviderEgressLocation(ctx, &ProviderEgressLocation{
		ClientId:    clientId,
		LocationId:  server.NewId(),
		CountryCode: "us",
		ObservedAt:  observedAt,
	})
	SetProviderEgressKeyClassAndCarrier(ctx, clientId, netip.MustParseAddr(exitIp), ProviderEgressClassUnclassified, 0, nil, observedAt)
}

// Five exits behind one IPv4 address and two in one IPv6 /64, every one its
// own network and so its own payout party, and three exits on addresses of
// their own: the answer holds one exit of each shared address and the three
// others. With an exit of the shared IPv4 address in the caller's window, the
// answer holds none of its others. Before the fix an answer held every exit
// of a shared address, so a fleet on a few addresses could fill it.
func TestFindProviders2AnswersOneProviderPerEgressAddress(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()

		scores := []*ClientScore{}
		addressClientIds := map[string][]server.Id{}
		add := func(address string, exitIp string) {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			exitCountryTestEgressKey(ctx, score.ClientId, exitIp)
			addressClientIds[address] = append(addressClientIds[address], score.ClientId)
			scores = append(scores, score)
		}
		for range 5 {
			add("v4", "203.0.113.90")
		}
		for i := range 2 {
			add("v6", fmt.Sprintf("2001:db8:5:5::%d", i+1))
		}
		for i := range 3 {
			address := fmt.Sprintf("own-%d", i)
			add(address, fmt.Sprintf("203.0.113.%d", 91+i))
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		find := func(windowClientIds []server.Id) map[string]int {
			args := &FindProviders2Args{
				Specs: []*ProviderSpec{{LocationId: &locationId}},
			}
			for _, clientId := range windowClientIds {
				// connect also excludes the exits its window holds
				args.ExcludeDestinations = append(args.ExcludeDestinations, []server.Id{clientId})
				args.WindowDestinations = append(args.WindowDestinations, []server.Id{clientId})
			}
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "egress-address-test", false, false))
			result, err := FindProviders2(args, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			answered := map[string]int{}
			for _, provider := range result.Providers {
				for address, clientIds := range addressClientIds {
					if slices.Contains(clientIds, provider.ClientId) {
						answered[address] += 1
					}
				}
			}
			return answered
		}

		answered := find(nil)
		for address := range addressClientIds {
			if answered[address] != 1 {
				t.Errorf("the answer holds %d exits of address %s, want 1", answered[address], address)
			}
		}

		answered = find(addressClientIds["v4"][:1])
		connect.AssertEqual(t, answered["v4"], 0)
		connect.AssertEqual(t, answered["v6"], 1)
		for i := range 3 {
			connect.AssertEqual(t, answered[fmt.Sprintf("own-%d", i)], 1)
		}
	})
}

// The exits of one address take turns: each answer draws which of them
// answers, so over repeated answers each of the two exits of a shared address
// answers. Their weights are equal, so each answer picks either with even
// odds, and the chance that one of them never answers in 40 answers is
// 2·2^-40.
func TestFindProviders2RotatesTheExitsOfOneEgressAddress(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		scores := []*ClientScore{}
		for range 2 {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			exitCountryTestEgressKey(ctx, score.ClientId, "203.0.113.95")
			scores = append(scores, score)
		}
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		answeredCounts := map[server.Id]int{}
		for range 40 {
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "egress-address-rotation-test", false, false))
			result, err := FindProviders2(&FindProviders2Args{
				Specs: []*ProviderSpec{{LocationId: &locationId}},
			}, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			connect.AssertEqual(t, len(result.Providers), 1)
			answeredCounts[result.Providers[0].ClientId] += 1
		}
		for _, score := range scores {
			if answeredCounts[score.ClientId] == 0 {
				t.Errorf("exit %s of the shared address never answered in 40 answers: %v", score.ClientId, answeredCounts)
			}
		}
	})
}

// An egress address holds MaxProvidersPerEgressAddress exits of a window and
// its answer, the window's shortfall included, and none of the party counts;
// non-positive makes an address no group.
func TestPayoutGroupMaxCountOfAnEgressAddress(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	key := providerPayoutGroupEgressKey([]byte{0x01, 0x02})
	connect.AssertEqual(t, isProviderPayoutGroupEgressKey(key), true)
	connect.AssertEqual(t, isProviderPayoutGroupEgressKey("network:"+server.NewId().String()), false)
	connect.AssertEqual(t, settings.payoutGroupMaxCount(key), 1)
	connect.AssertEqual(t, settings.payoutGroupShortfallMaxCount(key), 1)
	if settings.payoutGroupShortfallMaxCount("network:"+server.NewId().String()) <= 1 {
		t.Fatal("a party's shortfall count is no longer above one; the test no longer shows the address keeps its own")
	}
	connect.AssertEqual(t, settings.egressAddressFull([]string{"network:x", key}, map[string]int{key: 1}), true)
	connect.AssertEqual(t, settings.egressAddressFull([]string{"network:x", key}, map[string]int{"network:x": 1}), false)

	settings.MaxProvidersPerEgressAddress = 0
	connect.AssertEqual(t, settings.egressAddressFull([]string{key}, map[string]int{key: 1000}), false)
}
