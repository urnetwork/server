package model

import (
	"github.com/urnetwork/server/v2026/session"
)

// Every lookup answers only modern providers, for every client, post-quantum
// on or off (owner, 2026-12-09: "apply the modern provider gates so that all
// providers support pq tls to the operator"). Until then only a request that
// set require_modern_provider, a client with post-quantum encryption on, was
// answered from modern providers alone; every other request drew a band's
// modern providers first, and non-modern providers filled what they left
// (FP2-MODERN.md, rank_modern_first).
//
// The rule is the request's require_modern_provider, set by the platform on
// every lookup it answers (FindProviders2ForLookup): an app's lookup over
// http, a hosted proxy's discovery (localclient) and the draws made for its
// exits (the unique-exit draw, which the taskworker's exit sweep runs too,
// and the residential lock's supply check). Each is answered as a request
// with the field always was, in legacy and selector mode:
//   - every band, native, borrowed and the Online fallback, rank_mode online
//     and force_minimum, reads only modern pages and draws only modern
//     providers, as ClientScore.Modern and, while the post-quantum marker is
//     set, the eight-hour positive decide (FP2-PROTOCOL.md §12.4);
//   - a provider named by client_id is answered only when modern, the
//     provider a Fixed IP redial or a recent exit names included, except
//     (owner, 2026-11-24) a named provider in the caller's own network on a
//     lookup that has a caller: a hosted proxy's, never one over http, which
//     is answered without a caller.
//
// It is a selection filter of each request, never a membership change: the
// score export still places every provider in its buckets and writes its
// pages, so the rule moves no provider in or out of Quality or Speed (the
// lesson of the 2026-10-21 gate flip). Provider status tells a provider it is
// not offered for want of modern evidence (not_modern).
//
// The probe that makes a provider modern is not a lookup. URL turns choose
// their providers from the due queue (ClaimProviderUrlProbeDue) and their
// post-quantum turns from the provider's own outcome history
// (markProviderUrlProbePostQuantumTurns), and dial a provider through a
// tunnel pinned to its client id, which connect never looks up while
// post-quantum is off. So a provider without evidence, or with evidence that
// is not modern, keeps being measured, and once a turn measures it modern
// after it updates, lookups answer it again (by name at once before the
// post-quantum marker, otherwise from the next export).
//
// The rule has no setting: reverting it is the undo.

// The request a lookup is answered with: the platform's rules applied to
// what an app, a hosted proxy or a draw asked. The Quality pool follows the
// plan of the lookup's network (FindProviders2WithQualityPool), and every
// lookup requires modern providers (findProviders2WithModernRule). lookup is
// the caller, FindProviders2LookupApp or FindProviders2LookupHosted. The
// request is never changed: each rule that changes it makes a copy.
func FindProviders2ForLookup(findProviders2 *FindProviders2Args, clientSession *session.ClientSession, lookup string) *FindProviders2Args {
	return findProviders2WithModernRule(FindProviders2WithQualityPool(findProviders2, clientSession, lookup))
}

// The request with RequireModernProvider set: the request itself when it
// asked for modern providers, else a copy that records the rule set it, so
// what is for post-quantum clients alone still reads the request's own field
// (findProviders2RequestedModernProvider): the metrics that tell requests
// apart by what they asked for, and strict post-quantum identity
// (network_client_post_quantum_identity.go), which leaves a client with
// post-quantum off alone.
func findProviders2WithModernRule(findProviders2 *FindProviders2Args) *FindProviders2Args {
	if findProviders2 == nil || findProviders2.RequireModernProvider {
		return findProviders2
	}
	required := *findProviders2
	required.RequireModernProvider = true
	required.modernRequiredByRule = true
	return &required
}

// Whether the request itself asked for modern providers, whatever the modern
// rule set.
func findProviders2RequestedModernProvider(findProviders2 *FindProviders2Args) bool {
	return findProviders2.RequireModernProvider && !findProviders2.modernRequiredByRule
}
