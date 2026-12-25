// How the payout diversity rule times its reads and groups exits once they
// fail, without a database: the read budget counts read time alone, an exit
// is grouped by what this process last knew of it, the cache of that is
// bounded, and a failing process says so in its log once an interval.
package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The root cause: the request's read budget ran on the wall clock from its
// first read, so a request slow between its reads ran out of it with no slow
// read. Reads of 100 ms each, ten seconds apart, are made while they have
// taken less than the 250 ms budget, three of them, and the fourth is not:
// its exit is grouped without a read.
func TestFindProviders2PayoutRuleTimesOnlyItsReads(t *testing.T) {
	clock := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	readCount := 0
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
		readCount += 1
		clock = clock.Add(100 * time.Millisecond)
		return map[server.Id]providerPayoutGroup{}, nil
	}
	settings := DefaultEgressIndexSettings()
	settings.PayoutGroupReadTimeout = 250 * time.Millisecond
	rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
	rule.now = func() time.Time { return clock }
	budget := findProviders2PayoutGroupReads.WithLabelValues("budget")
	budgetBefore := testutil.ToFloat64(budget)

	clientIds := []server.Id{}
	for range 4 {
		clientId := server.NewId()
		clientIds = append(clientIds, clientId)
		rule.read([]server.Id{clientId}, nil)
		// the request's other work between its reads
		clock = clock.Add(10 * time.Second)
	}
	if readCount != 3 {
		t.Errorf("the rule made %d reads, want 3", readCount)
	}
	if skipped := testutil.ToFloat64(budget) - budgetBefore; skipped != 1 {
		t.Errorf("the rule counted %g reads past its budget, want 1", skipped)
	}
	if keys := rule.group(clientIds[3]).keys; !slices.Contains(keys, providerPayoutGroupUnverifiedKey) {
		t.Errorf("the exit past the budget is in %v, want the unverified group", keys)
	}
}

// While reads fail, an exit goes in the groups this process last read for it,
// else in its network's, from its score or from an earlier request that had
// its score, else alone, and then in the unverified groups: the window's in
// the group of what the window holds, the answer's in that of what one answer
// adds too. Each exit is counted by source.
func TestFindProviders2PayoutRuleGroupsWithoutAReadByWhatItLastKnew(t *testing.T) {
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readNetworkId := server.NewId()
	readClientId := server.NewId()
	readGroup := providerPayoutGroup{
		networkId: readNetworkId,
		keys:      []string{"network:" + readNetworkId.String(), "coldkey:6d"},
	}
	readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
		return map[server.Id]providerPayoutGroup{readClientId: readGroup}, nil
	}
	settings := DefaultEgressIndexSettings()
	// every draw reads, so the reads below fail: this is about the groups a
	// failed read leaves, not those a fresh read gives
	settings.PayoutGroupFreshMaxAge = 0
	newRule := func(windowClientIds ...server.Id) *findProviders2PayoutRule {
		windowDestinations := [][]server.Id{}
		for _, clientId := range windowClientIds {
			windowDestinations = append(windowDestinations, []server.Id{clientId})
		}
		return newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{WindowDestinations: windowDestinations}, server.Id{}, map[server.Id]bool{})
	}
	newRule().read([]server.Id{readClientId}, nil)

	readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
		return nil, errors.New("synthetic replica outage")
	}
	degraded := func(source string) float64 {
		return testutil.ToFloat64(findProviders2PayoutGroupDegraded.WithLabelValues(source))
	}
	staleBefore, networkBefore, aloneBefore := degraded("stale"), degraded("network"), degraded("alone")
	scoredNetworkId := server.NewId()
	scoredClientId := server.NewId()
	windowClientId := server.NewId()
	rule := newRule(windowClientId)
	rule.read([]server.Id{readClientId, scoredClientId}, map[server.Id]*ClientScore{
		scoredClientId: {ClientId: scoredClientId, NetworkId: scoredNetworkId},
	})
	if keys := rule.group(readClientId).keys; !slices.Equal(keys, readGroup.keys) {
		t.Errorf("the exit read before is in %v, want its read groups %v", keys, readGroup.keys)
	}
	if keys, want := rule.group(scoredClientId).keys, []string{"network:" + scoredNetworkId.String(), providerPayoutGroupUnverifiedWindowKey, providerPayoutGroupUnverifiedKey}; !slices.Equal(keys, want) {
		t.Errorf("the scored exit is in %v, want %v", keys, want)
	}
	if keys, want := rule.group(windowClientId).keys, []string{"client:" + windowClientId.String(), providerPayoutGroupUnverifiedWindowKey}; !slices.Equal(keys, want) {
		t.Errorf("the window's unknown exit is in %v, want %v", keys, want)
	}
	if stale, network, alone := degraded("stale")-staleBefore, degraded("network")-networkBefore, degraded("alone")-aloneBefore; stale != 1 || network != 1 || alone != 1 {
		t.Errorf("the rule counted %g stale, %g network and %g alone exits, want one each", stale, network, alone)
	}

	// a later request holds the scored exit in its window, with no score for it
	laterRule := newRule(scoredClientId)
	laterRule.read(nil, nil)
	if keys, want := laterRule.group(scoredClientId).keys, []string{"network:" + scoredNetworkId.String(), providerPayoutGroupUnverifiedWindowKey}; !slices.Equal(keys, want) {
		t.Errorf("the window's exit an earlier request scored is in %v, want %v", keys, want)
	}
}

// The cache keeps at most its count, a new client replacing an arbitrary one,
// and an exit's read groups are not replaced by the network of its score.
func TestProviderPayoutGroupCacheKeepsAtMostItsCount(t *testing.T) {
	cache := &providerPayoutGroupCache{entries: map[server.Id]providerPayoutGroupCacheEntry{}}
	putTime := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	readClientId := server.NewId()
	readGroup := providerPayoutGroup{networkId: server.NewId(), keys: []string{"coldkey:6e"}}
	cache.put(map[server.Id]providerPayoutGroupCacheEntry{
		readClientId: {group: readGroup, read: true, putTime: putTime},
	}, 3)
	cache.put(map[server.Id]providerPayoutGroupCacheEntry{
		readClientId: {group: providerPayoutGroup{networkId: server.NewId()}, putTime: putTime},
	}, 3)
	if entry := cache.get([]server.Id{readClientId})[readClientId]; !entry.read || !slices.Equal(entry.group.keys, readGroup.keys) {
		t.Errorf("the read groups were replaced by a score's network")
	}
	for range 5 {
		cache.put(map[server.Id]providerPayoutGroupCacheEntry{
			server.NewId(): {group: providerPayoutGroup{networkId: server.NewId()}, putTime: putTime},
		}, 3)
	}
	if len(cache.entries) != 3 {
		t.Errorf("the cache holds %d clients, want 3", len(cache.entries))
	}
	cache.put(map[server.Id]providerPayoutGroupCacheEntry{
		server.NewId(): {group: providerPayoutGroup{networkId: server.NewId()}, putTime: putTime},
	}, 0)
	if len(cache.entries) != 3 {
		t.Errorf("a count of zero changed the cache to %d clients, want 3", len(cache.entries))
	}
}

// A process whose reads fail logs it at once and then once a minute, with
// the failures since its last line, so a failing replica neither floods the
// log nor goes unsaid; an interval of zero logs none.
func TestPayoutGroupReadFailureLogSaysSoOnceAnInterval(t *testing.T) {
	failures := &payoutGroupReadFailureLog{}
	start := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	err := errors.New("synthetic replica outage")
	for _, c := range []struct {
		after time.Duration
		want  int
	}{
		{after: 0, want: 1},
		{after: time.Second, want: 0},
		{after: 30 * time.Second, want: 0},
		{after: 61 * time.Second, want: 3},
	} {
		if logged := failures.failed(start.Add(c.after), time.Minute, "unavailable", err); logged != c.want {
			t.Errorf("a failure %s after the first logged %d failures, want %d", c.after, logged, c.want)
		}
	}
	if logged := (&payoutGroupReadFailureLog{}).failed(start, 0, "unavailable", err); logged != 0 {
		t.Errorf("an interval of zero logged %d failures, want none", logged)
	}
}
