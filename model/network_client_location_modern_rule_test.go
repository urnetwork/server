package model

// The modern rule (network_client_location_modern_rule.go): every lookup
// requires modern providers, on a copy of its request, after the Quality pool
// rule, while the metrics that count what requests ask for keep reading the
// request's own fields.

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Every lookup FindProviders2ForLookup prepares requires modern providers,
// whatever it asked, whatever the plan of its network and whatever its rank
// mode, selector mode and a named provider included. The Quality pool rule
// still applies. The request is never changed, and one that already asks for
// modern providers with the Quality pool kept is returned as it is.
func TestFindProviders2ForLookupRequiresModernProvidersOfEveryLookup(t *testing.T) {
	pro, free := server.NewId(), server.NewId()
	qualityPoolTestPlans(t, map[server.Id]string{pro: findProviders2QualityPlanPro}, server.NewId())
	clientId := server.NewId()
	locationId := server.NewId()
	ip, protocol := ProviderCapabilityIpIpv4, ProviderCapabilityProtocolDualproto

	for _, c := range []struct {
		name     string
		session  *session.ClientSession
		args     *FindProviders2Args
		excluded bool
	}{
		{name: "pro quality", session: qualityPoolTestSession(pro), args: &FindProviders2Args{RankMode: RankModeQuality, Count: 6}},
		{name: "pro default rank mode", session: qualityPoolTestSession(pro), args: &FindProviders2Args{Count: 6}},
		{name: "free quality", session: qualityPoolTestSession(free), args: &FindProviders2Args{RankMode: RankModeQuality, Count: 6}, excluded: true},
		{name: "free speed", session: qualityPoolTestSession(free), args: &FindProviders2Args{RankMode: RankModeSpeed, Count: 6}, excluded: true},
		{name: "online", session: qualityPoolTestSession(free), args: &FindProviders2Args{RankMode: RankModeOnline, Count: 6}},
		{name: "force minimum", session: qualityPoolTestSession(pro), args: &FindProviders2Args{RankMode: RankModeSpeed, ForceMinimum: true, Count: 6}},
		{name: "no session", session: nil, args: &FindProviders2Args{RankMode: RankModeQuality, Count: 6}, excluded: true},
		{name: "selector mode", session: qualityPoolTestSession(pro), args: &FindProviders2Args{
			Specs:    []*ProviderSpec{{LocationId: &locationId}},
			RankMode: RankModeQuality,
			Select:   &FindProviders2Select{Ip: &ip, Protocol: &protocol},
		}},
		{name: "named provider", session: qualityPoolTestSession(pro), args: &FindProviders2Args{Specs: []*ProviderSpec{{ClientId: &clientId}}, RankMode: RankModeSpeed}},
		{name: "asks for modern providers", session: qualityPoolTestSession(pro), args: &FindProviders2Args{RankMode: RankModeQuality, RequireModernProvider: true}},
		{name: "asks for modern providers, free", session: qualityPoolTestSession(free), args: &FindProviders2Args{RankMode: RankModeQuality, RequireModernProvider: true}, excluded: true},
		{name: "asks for post-quantum providers", session: qualityPoolTestSession(pro), args: &FindProviders2Args{RankMode: RankModeSpeed, PostQuantumEncryption: true}},
	} {
		requested := c.args.RequireModernProvider
		applied := FindProviders2ForLookup(c.args, c.session, FindProviders2LookupApp)
		if !applied.RequireModernProvider {
			t.Fatalf("%s: the lookup does not require modern providers", c.name)
		}
		connect.AssertEqual(t, applied.ExcludeQualityPool, c.excluded)
		// the request itself is never changed
		connect.AssertEqual(t, c.args.RequireModernProvider, requested)
		connect.AssertEqual(t, c.args.ExcludeQualityPool, false)
		connect.AssertEqual(t, applied == c.args, requested && !c.excluded)
		// everything else is the request's
		connect.AssertEqual(t, applied.RankMode, c.args.RankMode)
		connect.AssertEqual(t, applied.Count, c.args.Count)
		connect.AssertEqual(t, applied.ForceMinimum, c.args.ForceMinimum)
		connect.AssertEqual(t, applied.PostQuantumEncryption, c.args.PostQuantumEncryption)
		connect.AssertEqual(t, applied.Select == c.args.Select, true)
		connect.AssertEqual(t, len(applied.Specs), len(c.args.Specs))
		// what the request asked for, as the metrics read it
		connect.AssertEqual(t, findProviders2RequestedModernProvider(applied), requested)
	}

	connect.AssertEqual(t, FindProviders2ForLookup(nil, qualityPoolTestSession(free), FindProviders2LookupHosted) == nil, true)
}

// A provider that is not modern is told so, as not_modern, and that no client
// is offered it until a check confirms both capabilities, while it keeps its
// buckets: the rule is a selection filter, never a membership change.
func TestProviderStatusTellsAProviderThatIsNotModernItIsNotOffered(t *testing.T) {
	facts := testingProviderStatusFacts()
	filter := testingProviderStatusFilter(facts)
	settings := DefaultEgressIndexSettings()
	evaluation := evaluateProviderStatus(facts, filter, settings, false, testingProviderStatusMinimums)
	status := newProviderStatus(facts, evaluation, filter, settings, testingProviderStatusMinimums, testingProviderStatusNow)
	connect.AssertEqual(t, status.Reason, ProviderStatusReasonNotModern)
	connect.AssertEqual(t, status.ReasonCode, ProviderStatusCodeNotModern)
	for _, part := range []string{"clients aren't offered this device", "update the app", "offered it again once a check confirms both"} {
		if !strings.Contains(status.ReasonText, part) {
			t.Errorf("reason text %q does not say %q", status.ReasonText, part)
		}
	}
	if strings.Contains(status.ReasonText, "run out") {
		t.Errorf("reason text %q still says it is offered when others run out", status.ReasonText)
	}
	weight := testingProviderStatusNumber(status, ProviderStatusNumberWeightQuality)
	if weight == nil || !weight.Passes {
		t.Errorf("quality weight %+v: a provider that is not modern left its bucket", weight)
	}
}

// The capability label of an outcome, and the count of requests that ask for
// modern providers, read what the request asked for: a lookup the rule alone
// requires modern providers of is "none" and counts as no such request, so
// the cohorts of requests that ask (post-quantum clients) stay apart from the
// rest.
func TestModernRuleKeepsTheRequestsOwnFieldsInItsMetrics(t *testing.T) {
	for _, c := range []struct {
		requireModernProvider bool
		postQuantumEncryption bool
		capability            string
	}{
		{capability: "none"},
		{requireModernProvider: true, capability: "modern"},
		{postQuantumEncryption: true, capability: "post_quantum"},
		{requireModernProvider: true, postQuantumEncryption: true, capability: "modern_post_quantum"},
	} {
		requiredCount := func() float64 {
			return testutil.ToFloat64(findProviders2PostQuantumRequests.WithLabelValues("require_modern_provider"))
		}
		args := &FindProviders2Args{RequireModernProvider: c.requireModernProvider, PostQuantumEncryption: c.postQuantumEncryption}
		applied := findProviders2WithModernRule(args)
		connect.AssertEqual(t, applied.RequireModernProvider, true)
		connect.AssertEqual(t, findProviders2OutcomeCapability(applied), c.capability)

		before := requiredCount()
		recordFindProviders2PostQuantumRequest(applied)
		wantCount := 0.0
		if c.requireModernProvider {
			wantCount = 1
		}
		connect.AssertEqual(t, requiredCount()-before, wantCount)
	}
}
