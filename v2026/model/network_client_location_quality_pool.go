package model

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Who may draw from the Quality pool (owner decisions, 2026-12-09).
//
// The Quality pool is small, and every lookup that fills from it puts its load
// on the few providers in it. So it is for UR Pro: "The quality pool should
// not be allowed to be used by non-pro users. non-pro users only get speed
// pool. find providers 2 can enforce this in the api and just substitute speed
// for quality for non pro", and "Yes, Pro proxies use Quality".
//
// The rule follows the plan of the lookup's network, for app lookups over http
// and for hosted proxies alike: a hosted proxy follows the plan of the network
// that owns it. A network on UR Pro (a store trial included, and a Pro
// (Founder) network, which holds Pro (Founder) whenever it is Pro), or one
// with Embed enabled (an Embed plan, enabled once its contract is signed,
// network_embed_model.go), keeps today's order: a quality lookup fills from
// Quality, then Speed, then Online. Any other network, and a lookup with no
// network (no credential, one that does not verify, or a plan read that
// fails), gets ExcludeQualityPool: its quality lookup is a speed lookup, Speed
// then Online, and its speed lookup borrows no Quality native before the
// Online union. The Online union is unchanged: it holds every online provider,
// so a Quality member can still be drawn there, at the same chance as any
// other online member.

// A lookup's caller, for urnetwork_findproviders2_quality_lookups_total.
const (
	// an app's lookup over http (api/handlers)
	FindProviders2LookupApp = "app"
	// a hosted proxy's: its device's discovery (localclient), and the draws
	// made for its exits (the unique-exit and residential-lock draws)
	FindProviders2LookupHosted = "hosted"
)

// The plan of a lookup's network, as the Quality pool reads it.
const (
	findProviders2QualityPlanPro   = "pro"
	findProviders2QualityPlanEmbed = "embed"
	findProviders2QualityPlanFree  = "free"
	// no network: no credential, one that did not verify, or a plan read that
	// failed
	findProviders2QualityPlanUnknown = "unknown"
)

// Whether a quality lookup drew from the Quality pool, or was answered as a
// speed lookup.
const (
	findProviders2QualityServedQuality     = "quality"
	findProviders2QualityServedSubstituted = "substituted"
)

var findProviders2QualityLookups = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_quality_lookups_total",
	Help: "find-providers2 quality lookups (rank mode quality, or none), per caller (app over http, hosted for a hosted proxy), the plan of the lookup's network (pro, embed, free, or unknown without one), and whether the Quality pool served it (quality) or speed was substituted for it (substituted)",
}, []string{"lookup", "plan", "served"})

// Every label combination the rule produces is exported from the start, so a
// share is defined before the first lookup.
func init() {
	for _, lookup := range []string{FindProviders2LookupApp, FindProviders2LookupHosted} {
		for _, plan := range []string{findProviders2QualityPlanPro, findProviders2QualityPlanEmbed} {
			findProviders2QualityLookups.WithLabelValues(lookup, plan, findProviders2QualityServedQuality)
		}
		for _, plan := range []string{findProviders2QualityPlanFree, findProviders2QualityPlanUnknown} {
			findProviders2QualityLookups.WithLabelValues(lookup, plan, findProviders2QualityServedSubstituted)
		}
	}
	prometheus.MustRegister(findProviders2QualityLookups)
}

// The plan of a network, as the Quality pool reads it: UR Pro by the cached
// entitlement (pro_model.go), which counts every paid period and every store
// trial, else Embed by the cached enablement (network_embed_model.go), else
// free. Injectable for tests.
var findProviders2QualityPoolPlan = func(ctx context.Context, networkId server.Id) string {
	if IsPro(ctx, &networkId) {
		return findProviders2QualityPlanPro
	}
	if NetworkEmbedEnabled(ctx, networkId) {
		return findProviders2QualityPlanEmbed
	}
	return findProviders2QualityPlanFree
}

// The request as the plan of the network clientSession names allows it:
// unchanged for UR Pro and Embed, and otherwise a copy with
// ExcludeQualityPool. lookup is the caller, FindProviders2LookupApp or
// FindProviders2LookupHosted, for the lookup count. The request is never
// changed. A request that already excludes the pool, or one whose rank mode
// never reads it (online), reads no plan.
func FindProviders2WithQualityPool(findProviders2 *FindProviders2Args, clientSession *session.ClientSession, lookup string) *FindProviders2Args {
	if findProviders2 == nil || findProviders2.ExcludeQualityPool {
		return findProviders2
	}
	// quality, the default, reads the pool, and speed borrows its natives
	switch findProviders2.RankMode {
	case "", RankModeQuality, RankModeSpeed:
	default:
		return findProviders2
	}
	// unknown without a network, and for a plan read that fails: the lookup
	// is answered without the Quality pool, never refused
	plan := findProviders2QualityPlanUnknown
	if clientSession != nil && clientSession.ByJwt != nil {
		plan = server.HandleError1(func() string {
			return findProviders2QualityPoolPlan(clientSession.Ctx, clientSession.ByJwt.NetworkId)
		}, func() string {
			return findProviders2QualityPlanUnknown
		})
	}
	allowed := plan == findProviders2QualityPlanPro || plan == findProviders2QualityPlanEmbed
	if findProviders2.RankMode != RankModeSpeed {
		served := findProviders2QualityServedQuality
		if !allowed {
			served = findProviders2QualityServedSubstituted
		}
		findProviders2QualityLookups.WithLabelValues(lookup, plan, served).Inc()
	}
	if allowed {
		return findProviders2
	}
	excluded := *findProviders2
	excluded.ExcludeQualityPool = true
	return &excluded
}

// The request as FindProviders2 answers it. A request that excludes the
// Quality pool and asks for quality, or names no rank mode (quality, the
// default), is answered as a speed request. Any other request is returned as
// it is. The request is never changed: the substitution is a copy.
func findProviders2WithQualityPoolRule(findProviders2 *FindProviders2Args) *FindProviders2Args {
	if findProviders2 == nil || !findProviders2.ExcludeQualityPool {
		return findProviders2
	}
	switch findProviders2.RankMode {
	case "", RankModeQuality:
		substituted := *findProviders2
		substituted.RankMode = RankModeSpeed
		return &substituted
	default:
		return findProviders2
	}
}

// Whether a request borrows the natives of otherRankMode, the bucket its own
// borrows from when it comes up short (backfillRankMode). A request that
// excludes the Quality pool borrows no Quality native: it goes from its own
// natives straight to the Online union.
func findProviders2BorrowsNatives(findProviders2 *FindProviders2Args, otherRankMode RankMode) bool {
	return !findProviders2.ExcludeQualityPool || otherRankMode != RankModeQuality
}
