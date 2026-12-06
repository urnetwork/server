// The online fallback of FindProviders2 (owner decision 2026-12-06), through
// the public FindProviders2 entry point with the test environment's database
// and Redis: a request whose requested bucket and other bucket answer nothing,
// force_minimum included, is answered from the target's online members, in
// the Online band, and the selection outcome names it online_fallback. A
// target with no online member either still answers nothing, classified as
// before.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Publishes one target's page of a mode under one facet, for every caller
// location a request may read it as. No scores publishes the facet empty.
func onlineFallbackTestWriteFacet(ctx context.Context, t testing.TB, locationId server.Id, forceMinimum bool, rankMode RankMode, facet ipFamilyFacet, scores []*ClientScore) {
	t.Helper()
	writeSubscriberFactsForScores(ctx, scores)
	callerLocationIds := []server.Id{{}}
	for _, countryLocationId := range countryCodeLocationIds() {
		callerLocationIds = append(callerLocationIds, countryLocationId)
	}
	counts := []int{}
	if 0 < len(scores) {
		counts = []int{len(scores)}
	}
	server.Redis(ctx, func(r server.RedisClient) {
		for _, callerLocationId := range callerLocationIds {
			if 0 < len(scores) {
				server.Raise(r.Set(ctx, clientScoreLocationFacetSampleKey(forceMinimum, rankMode, locationId, callerLocationId, facet, 0), gobEncodeForTest(t, scores), time.Minute).Err())
			}
			server.Raise(r.Set(ctx, clientScoreLocationFacetCountsKey(forceMinimum, rankMode, locationId, callerLocationId, facet), gobEncodeForTest(t, counts), time.Minute).Err())
		}
		server.Raise(r.SAdd(ctx, providerHardExclusionsKey, providerHardExclusionsReadyMember).Err())
	})
}

// Every facet a request may read, family and capability.
var onlineFallbackTestFacets = append([]ipFamilyFacet{ipFamilyFacetDualstack, ipFamilyFacetV4Only, ipFamilyFacetV6Only}, clientScoreCapabilityFacets...)

// Publishes every facet of both modes, forced and not, empty except the
// non-forced Quality pages given, as an export publishes a target whose
// Quality and Speed buckets are empty and whose online members are the pages'.
func onlineFallbackTestWriteTarget(ctx context.Context, t testing.TB, locationId server.Id, onlineFacetScores map[ipFamilyFacet][]*ClientScore) {
	t.Helper()
	for _, forceMinimum := range []bool{false, true} {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, facet := range onlineFallbackTestFacets {
				var scores []*ClientScore
				if !forceMinimum && rankMode == onlineClientScoreSourceRankMode {
					scores = onlineFacetScores[facet]
				}
				onlineFallbackTestWriteFacet(ctx, t, locationId, forceMinimum, rankMode, facet, scores)
			}
		}
	}
}

// The selection outcomes with the given labels so far.
func onlineFallbackTestOutcomes(t testing.TB, rankMode RankMode, outcome string, reason string) float64 {
	t.Helper()
	return selectionMetricSum(t, "urnetwork_findproviders2_selection_outcomes_total", map[string]string{
		"rank_mode": rankMode,
		"outcome":   outcome,
		"reason":    reason,
	})
}

// A request in a new network, as egressTestFind sends one, with the given
// selectors.
func onlineFallbackTestFind(ctx context.Context, t testing.TB, locationId server.Id, rankMode RankMode, forceMinimum bool, selection *FindProviders2Select) []*FindProvidersProvider {
	t.Helper()
	clientSession := testingCreateProviderSearchSession(
		ctx,
		session.NewByJwt(server.NewId(), server.NewId(), "online-fallback-test", false, false),
	)
	result, err := FindProviders2(&FindProviders2Args{
		Specs:        []*ProviderSpec{{LocationId: &locationId}},
		Count:        5,
		ForceCount:   true,
		RankMode:     rankMode,
		ForceMinimum: forceMinimum,
		Select:       selection,
	}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Providers
}

// A target whose Quality and Speed pages hold no native of either mode and
// whose online pages hold one online member answers it to a Quality and a
// Speed request, with and without force_minimum, in the Online band, and the
// answer's selection outcome is online_fallback. On the code before, a
// non-forced answer was the Online union's, counted by its size, and a
// force_minimum answer was empty: force_minimum read its forced pool alone.
// The fixed Quality profile requests rank_mode quality, as auto does.
func TestFindProviders2OnlineFallbackAnswersEmptyBuckets(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, forceMinimum := range []bool{true, false} {
				locationId := server.NewId()
				online := onlineBackfillScore(true, 1)
				// the Online bucket's source holds the online member; the other
				// mode's page and both forced pages are published empty
				writeOnlineBackfillSample(ctx, t, locationId, onlineClientScoreSourceRankMode, false, []*ClientScore{online})
				otherRankMode, _ := backfillRankMode(onlineClientScoreSourceRankMode)
				writeOnlineBackfillSample(ctx, t, locationId, otherRankMode, false, nil)
				writeOnlineBackfillSample(ctx, t, locationId, RankModeQuality, true, nil)
				writeOnlineBackfillSample(ctx, t, locationId, RankModeSpeed, true, nil)

				before := onlineFallbackTestOutcomes(t, rankMode, "nonempty", "online_fallback")
				providers := onlineFallbackTestFind(ctx, t, locationId, rankMode, forceMinimum, nil)
				if len(providers) != 1 || providers[0].ClientId != online.ClientId {
					t.Fatalf("%s force_minimum=%t: answered %d providers, want the target's one online member", rankMode, forceMinimum, len(providers))
				}
				if providers[0].Tier != 2*egressTestBackfillOffset() {
					t.Fatalf("%s force_minimum=%t: tier %d, want the Online band's %d", rankMode, forceMinimum, providers[0].Tier, 2*egressTestBackfillOffset())
				}
				if after := onlineFallbackTestOutcomes(t, rankMode, "nonempty", "online_fallback"); after != before+1 {
					t.Fatalf("%s force_minimum=%t: the answer was not counted as the online fallback (%v -> %v)", rankMode, forceMinimum, before, after)
				}
			}
		}
	})
}

// The limited window's shape, a tcp selector request (ip ipv4, protocol tcp)
// for a country, whose target holds no native of either mode in the tcp
// classes: the online fallback reads the request's own classes, so it answers
// the target's online tcp member, labelled tcp, and never the online
// dualproto members the same pages hold, with and without force_minimum.
func TestFindProviders2OnlineFallbackKeepsATcpRequestToTcpClasses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		for _, forceMinimum := range []bool{true, false} {
			country := egressTestCity(ctx, "Fallback City", "Fallback Region", "Fallback Country", "zz")
			// class D: v4-only, UDP dropped
			tcp := onlineBackfillScore(true, 1)
			tcp.CapabilityDowngrades = ClientScoreCapabilityDowngradeUdp
			// class B: v4-only, dualproto
			dualproto := onlineBackfillScore(true, 1)
			// class A: dual-stack, dualproto
			dualstack := onlineBackfillScore(true, 1)
			dualstack.IpFamilies = ClientScoreIpFamilyV4 | ClientScoreIpFamilyV6
			onlineFallbackTestWriteTarget(ctx, t, country.CountryLocationId, map[ipFamilyFacet][]*ClientScore{
				clientScoreCapabilityFacetIpv4Tcp: {tcp},
				ipFamilyFacetV4Only:               {dualproto},
				ipFamilyFacetDualstack:            {dualstack},
			})

			before := onlineFallbackTestOutcomes(t, RankModeQuality, "nonempty", "online_fallback")
			providers := onlineFallbackTestFind(ctx, t, country.CountryLocationId, RankModeQuality, forceMinimum, capabilityTestSelect(ProviderCapabilityIpIpv4, ProviderCapabilityProtocolTcp, 1, 0, 0, 0))
			answers := capabilityTestAnswers(t, providers)
			if len(answers) != 1 {
				t.Fatalf("force_minimum=%t: answered %d providers, want the one online tcp member", forceMinimum, len(answers))
			}
			answer, ok := answers[tcp.ClientId]
			if !ok {
				t.Fatalf("force_minimum=%t: the tcp request was answered a provider outside its classes", forceMinimum)
			}
			connect.AssertEqual(t, answer.ip, ProviderCapabilityIpIpv4)
			connect.AssertEqual(t, answer.protocol, ProviderCapabilityProtocolTcp)
			connect.AssertEqual(t, answer.overflowStep, 0)
			connect.AssertEqual(t, answer.tier, 2*egressTestBackfillOffset())
			if after := onlineFallbackTestOutcomes(t, RankModeQuality, "nonempty", "online_fallback"); after != before+1 {
				t.Fatalf("force_minimum=%t: the answer was not counted as the online fallback (%v -> %v)", forceMinimum, before, after)
			}
		}
	})
}

// A target whose Quality, Speed and online pages are all published empty
// still answers nothing to every request shape, legacy and selector, with
// and without force_minimum, and the empty answer is classified cache_empty,
// as before the online fallback.
func TestFindProviders2OnlineFallbackLeavesAnEmptyTargetEmpty(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, forceMinimum := range []bool{false, true} {
				for _, selection := range []*FindProviders2Select{nil, capabilityTestSelect(ProviderCapabilityIpIpv4, ProviderCapabilityProtocolTcp, 1, 0, 0, 0)} {
					locationId := server.NewId()
					if selection == nil {
						for _, pageRankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
							writeOnlineBackfillSample(ctx, t, locationId, pageRankMode, false, nil)
							writeOnlineBackfillSample(ctx, t, locationId, pageRankMode, true, nil)
						}
					} else {
						onlineFallbackTestWriteTarget(ctx, t, locationId, nil)
					}
					emptyBefore := onlineFallbackTestOutcomes(t, rankMode, "zero", "cache_empty")
					fallbackBefore := onlineFallbackTestOutcomes(t, rankMode, "nonempty", "online_fallback")
					providers := onlineFallbackTestFind(ctx, t, locationId, rankMode, forceMinimum, selection)
					if len(providers) != 0 {
						t.Fatalf("%s force_minimum=%t selector=%t: answered %d providers from an empty target", rankMode, forceMinimum, selection != nil, len(providers))
					}
					if after := onlineFallbackTestOutcomes(t, rankMode, "zero", "cache_empty"); after != emptyBefore+1 {
						t.Fatalf("%s force_minimum=%t selector=%t: the empty answer was not classified cache_empty (%v -> %v)", rankMode, forceMinimum, selection != nil, emptyBefore, after)
					}
					connect.AssertEqual(t, onlineFallbackTestOutcomes(t, rankMode, "nonempty", "online_fallback"), fallbackBefore)
				}
			}
		}
	})
}
