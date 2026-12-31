package controller

// The counts of GET /network/provider-status (counts=true): how many of the
// caller network's provider clients have each reason code
// (model/provider_status_counts.go, which bounds what a count costs).
//
// Every caller of a network shares one count for providerStatusCacheTtl. A
// count is slow for a large network, so it runs apart from its caller: the
// answer waits for it at most providerStatusCountsWaitLimit, and the count goes
// on for the next answer. When none is ready, or none could run, the network's
// last count answers, whose evaluate_time says how old it is, and without one
// the answer has no counts. The providers are answered either way.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// The values of the counts query parameter.
const (
	providerStatusCountsTrue  = "true"
	providerStatusCountsFalse = "false"
)

// The cache key of a network's counts, renamed when what it holds gains a
// field or a reason code.
const providerStatusCountsCacheKey = "api_provider_status_counts_v1"

// How long an answer waits for a count that is still running. It is just past
// the wait after which the cache answers a network's last count, so only an
// answer without one waits to the end.
const providerStatusCountsWaitLimit = 6 * time.Second

// result with the network's counts, or without them when none is ready. The
// result given is not changed: it may be shared.
func attachProviderStatusCounts(clientSession *session.ClientSession, result *GetProviderStatusResult) *GetProviderStatusResult {
	counts, err := getCachedProviderStatusCounts(clientSession)
	if err != nil {
		if glog.V(1) {
			glog.Infof("[psc]provider status answered without counts: %s\n", err)
		}
		return result
	}
	counted := *result
	counted.Counts = counts
	return &counted
}

// The counts of the caller's network, or why none is ready.
func cachedProviderStatusCounts(clientSession *session.ClientSession) (*model.ProviderStatusCounts, error) {
	waiting := *clientSession
	waiting.Ctx, waiting.Cancel = context.WithTimeout(clientSession.Ctx, providerStatusCountsWaitLimit)
	defer waiting.Cancel()
	return router.CacheWithNetworkAuthRenewingFill(
		func(session *session.ClientSession) (*model.ProviderStatusCounts, error) {
			counts, err := model.CountNetworkProviderStatuses(session.Ctx, session.ByJwt.NetworkId)
			if err != nil {
				return nil, providerStatusCountsFillError(err)
			}
			return counts, nil
		},
		providerStatusCountsCacheKey,
		providerStatusCacheTtl,
		model.ProviderStatusCountTimeout,
	)(&waiting)
}

// What the cache is told of a count that did not finish, so the last count
// answers: one that ran out a bound is fenced as long as a count is kept, and
// any other, as one without a slot, may be tried again in a few seconds.
func providerStatusCountsFillError(err error) error {
	if errors.Is(err, model.ErrProviderStatusCountTimeout) {
		return router.NewCacheFillEndedError()
	}
	return router.NewCacheFillUnavailableError()
}
