package model

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A session whose credential names networkId.
func qualityPoolTestSession(networkId server.Id) *session.ClientSession {
	return &session.ClientSession{
		Ctx:   context.Background(),
		ByJwt: session.NewByJwt(networkId, server.NewId(), "quality-pool-test", false, false),
	}
}

// Replaces the plan read with plans[networkId], free for any other network,
// and a read that raises for raises.
func qualityPoolTestPlans(t *testing.T, plans map[server.Id]string, raises server.Id) {
	previous := findProviders2QualityPoolPlan
	findProviders2QualityPoolPlan = func(ctx context.Context, networkId server.Id) string {
		if networkId == raises {
			server.Raise(errors.New("synthetic plan read failure"))
		}
		if plan, ok := plans[networkId]; ok {
			return plan
		}
		return findProviders2QualityPlanFree
	}
	t.Cleanup(func() {
		findProviders2QualityPoolPlan = previous
	})
}

// The Quality pool follows the plan of the lookup's network (owner,
// 2026-12-09): UR Pro and Embed keep the request as it is, and every other
// network, a lookup without one, and a plan read that fails get a copy that
// excludes the pool. The request itself is never changed.
func TestFindProviders2WithQualityPoolFollowsThePlan(t *testing.T) {
	pro, embed, free, raises := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	qualityPoolTestPlans(t, map[server.Id]string{
		pro:   findProviders2QualityPlanPro,
		embed: findProviders2QualityPlanEmbed,
	}, raises)

	for _, c := range []struct {
		name     string
		session  *session.ClientSession
		excluded bool
	}{
		{name: "pro", session: qualityPoolTestSession(pro), excluded: false},
		{name: "embed", session: qualityPoolTestSession(embed), excluded: false},
		{name: "free", session: qualityPoolTestSession(free), excluded: true},
		{name: "plan read fails", session: qualityPoolTestSession(raises), excluded: true},
		{name: "no credential", session: &session.ClientSession{Ctx: context.Background()}, excluded: true},
		{name: "no session", session: nil, excluded: true},
	} {
		for _, rankMode := range []RankMode{"", RankModeQuality, RankModeSpeed} {
			args := &FindProviders2Args{RankMode: rankMode, Count: 6}
			applied := FindProviders2WithQualityPool(args, c.session, FindProviders2LookupApp)
			if applied.ExcludeQualityPool != c.excluded {
				t.Fatalf("%s %q: ExcludeQualityPool %t, want %t", c.name, rankMode, applied.ExcludeQualityPool, c.excluded)
			}
			connect.AssertEqual(t, applied == args, !c.excluded)
			connect.AssertEqual(t, args.ExcludeQualityPool, false)
			connect.AssertEqual(t, applied.RankMode, rankMode)
			connect.AssertEqual(t, applied.Count, 6)
		}
	}

	// an Online lookup never reads the Quality pool, so it reads no plan; nor
	// does a request that already excludes the pool
	online := &FindProviders2Args{RankMode: RankModeOnline}
	connect.AssertEqual(t, FindProviders2WithQualityPool(online, qualityPoolTestSession(raises), FindProviders2LookupApp) == online, true)
	excluded := &FindProviders2Args{ExcludeQualityPool: true}
	connect.AssertEqual(t, FindProviders2WithQualityPool(excluded, qualityPoolTestSession(raises), FindProviders2LookupHosted) == excluded, true)
	connect.AssertEqual(t, FindProviders2WithQualityPool(nil, qualityPoolTestSession(free), FindProviders2LookupApp) == nil, true)
}

// Each quality lookup counts once by caller, plan and what served it: the
// Quality pool for UR Pro and Embed, speed substituted for the rest. A speed
// or Online lookup is no quality lookup and counts nothing.
func TestFindProviders2QualityLookupsCountByPlan(t *testing.T) {
	pro, embed, free, raises := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	qualityPoolTestPlans(t, map[server.Id]string{
		pro:   findProviders2QualityPlanPro,
		embed: findProviders2QualityPlanEmbed,
	}, raises)
	count := func(lookup string, plan string, served string) float64 {
		return testutil.ToFloat64(findProviders2QualityLookups.WithLabelValues(lookup, plan, served))
	}
	type key struct {
		lookup string
		plan   string
		served string
	}
	keys := []key{
		{FindProviders2LookupApp, findProviders2QualityPlanPro, findProviders2QualityServedQuality},
		{FindProviders2LookupHosted, findProviders2QualityPlanPro, findProviders2QualityServedQuality},
		{FindProviders2LookupHosted, findProviders2QualityPlanEmbed, findProviders2QualityServedQuality},
		{FindProviders2LookupApp, findProviders2QualityPlanFree, findProviders2QualityServedSubstituted},
		{FindProviders2LookupHosted, findProviders2QualityPlanFree, findProviders2QualityServedSubstituted},
		{FindProviders2LookupApp, findProviders2QualityPlanUnknown, findProviders2QualityServedSubstituted},
	}
	before := map[key]float64{}
	for _, k := range keys {
		before[k] = count(k.lookup, k.plan, k.served)
	}

	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(pro), FindProviders2LookupApp)
	FindProviders2WithQualityPool(&FindProviders2Args{}, qualityPoolTestSession(pro), FindProviders2LookupHosted)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(embed), FindProviders2LookupHosted)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(free), FindProviders2LookupApp)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(free), FindProviders2LookupApp)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(free), FindProviders2LookupHosted)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeQuality}, qualityPoolTestSession(raises), FindProviders2LookupApp)
	// none of these is a quality lookup
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeSpeed}, qualityPoolTestSession(free), FindProviders2LookupApp)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeSpeed}, qualityPoolTestSession(pro), FindProviders2LookupHosted)
	FindProviders2WithQualityPool(&FindProviders2Args{RankMode: RankModeOnline}, qualityPoolTestSession(free), FindProviders2LookupApp)

	want := map[key]float64{
		keys[0]: 1,
		keys[1]: 1,
		keys[2]: 1,
		keys[3]: 2,
		keys[4]: 1,
		keys[5]: 1,
	}
	for _, k := range keys {
		if got := count(k.lookup, k.plan, k.served) - before[k]; got != want[k] {
			t.Errorf("%s %s %s counted %v, want %v", k.lookup, k.plan, k.served, got, want[k])
		}
	}
}

// A request that excludes the Quality pool asks for speed where it asks for
// quality, by name or by default, and is otherwise answered as it asks. The
// request itself is never changed.
func TestFindProviders2QualityPoolRuleSubstitutesSpeed(t *testing.T) {
	for _, c := range []struct {
		rankMode RankMode
		excluded bool
		want     RankMode
	}{
		{rankMode: "", excluded: true, want: RankModeSpeed},
		{rankMode: RankModeQuality, excluded: true, want: RankModeSpeed},
		{rankMode: RankModeSpeed, excluded: true, want: RankModeSpeed},
		{rankMode: RankModeOnline, excluded: true, want: RankModeOnline},
		{rankMode: "", excluded: false, want: ""},
		{rankMode: RankModeQuality, excluded: false, want: RankModeQuality},
		{rankMode: RankModeSpeed, excluded: false, want: RankModeSpeed},
	} {
		args := &FindProviders2Args{RankMode: c.rankMode, ExcludeQualityPool: c.excluded, Count: 3}
		applied := findProviders2WithQualityPoolRule(args)
		if applied.RankMode != c.want || applied.Count != 3 || applied.ExcludeQualityPool != c.excluded {
			t.Fatalf("%q excluded=%t: answered as %+v, want rank mode %q", c.rankMode, c.excluded, applied, c.want)
		}
		connect.AssertEqual(t, args.RankMode, c.rankMode)
		connect.AssertEqual(t, applied == args, c.want == c.rankMode)
	}
	connect.AssertEqual(t, findProviders2WithQualityPoolRule(nil) == nil, true)

	// the borrowed natives: none from Quality without the pool
	for _, c := range []struct {
		excluded bool
		other    RankMode
		borrows  bool
	}{
		{excluded: true, other: RankModeQuality, borrows: false},
		{excluded: true, other: RankModeSpeed, borrows: true},
		{excluded: false, other: RankModeQuality, borrows: true},
		{excluded: false, other: RankModeSpeed, borrows: true},
	} {
		connect.AssertEqual(t, findProviders2BorrowsNatives(&FindProviders2Args{ExcludeQualityPool: c.excluded}, c.other), c.borrows)
	}
}
