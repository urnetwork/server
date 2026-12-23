// How the payout diversity rule reuses the groups it read, without a
// database: draws of the same exits within PayoutGroupFreshMaxAge read them
// once, across requests, and past that age they are read again.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The root cause (Main, 2026-12-13): the rule read the payout groups of the
// exits each request drew from Main, two statements a read, and kept what it
// read only for requests whose reads failed. That was 1,000 to 1,500 reads a
// second after the 12-12 roll, about 7% of Main's buffer hits, for groups
// that change when an owner sets a wallet or an epoch settles. Requests that
// draw the same exits within PayoutGroupFreshMaxAge read them once, and
// group them as read; past the age, a draw reads them again.
func TestFindProviders2PayoutRuleReadsAnExitOnceWithinItsFreshAge(t *testing.T) {
	payoutGroupCache.clear()
	t.Cleanup(payoutGroupCache.clear)
	clock := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	readClientIds := [][]server.Id{}
	networkId := server.NewId()
	readGroup := providerPayoutGroup{
		networkId: networkId,
		keys:      []string{"network:" + networkId.String(), "coldkey:70"},
	}
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(_ context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
		readClientIds = append(readClientIds, slices.Clone(clientIds))
		groups := map[server.Id]providerPayoutGroup{}
		for _, clientId := range clientIds {
			groups[clientId] = readGroup
		}
		return groups, nil
	}
	settings := DefaultEgressIndexSettings()
	if settings.PayoutGroupFreshMaxAge < 15*time.Minute || 30*time.Minute < settings.PayoutGroupFreshMaxAge {
		t.Fatalf("the fresh age is %v, want 15 to 30 minutes", settings.PayoutGroupFreshMaxAge)
	}
	clientIds := []server.Id{server.NewId(), server.NewId()}
	fresh := findProviders2PayoutGroupReads.WithLabelValues("fresh")
	freshBefore := testutil.ToFloat64(fresh)
	draw := func() *findProviders2PayoutRule {
		rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
		rule.now = func() time.Time { return clock }
		rule.read(clientIds, nil)
		return rule
	}

	draw()
	clock = clock.Add(settings.PayoutGroupFreshMaxAge - time.Second)
	rule := draw()
	if len(readClientIds) != 1 {
		t.Fatalf("two requests within the fresh age made %d reads, want 1", len(readClientIds))
	}
	for _, clientId := range clientIds {
		if keys := rule.group(clientId).keys; !slices.Equal(keys, readGroup.keys) {
			t.Errorf("the second request grouped an exit in %v, want its read groups %v", keys, readGroup.keys)
		}
	}
	if counted := testutil.ToFloat64(fresh) - freshBefore; counted != 1 {
		t.Errorf("the rule counted %g reads not made for fresh groups, want 1", counted)
	}

	// past the age, from the first read
	clock = clock.Add(2 * time.Second)
	draw()
	if len(readClientIds) != 2 || !slices.Equal(readClientIds[1], clientIds) {
		t.Errorf("a request past the fresh age read %v, want one read of both exits", readClientIds)
	}
}

// A fresh age of zero reads on every draw, as the rule did before it.
func TestFindProviders2PayoutRuleWithoutAFreshAgeReadsEveryDraw(t *testing.T) {
	payoutGroupCache.clear()
	t.Cleanup(payoutGroupCache.clear)
	readCount := 0
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(_ context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
		readCount += 1
		groups := map[server.Id]providerPayoutGroup{}
		for _, clientId := range clientIds {
			groups[clientId] = providerPayoutGroup{networkId: server.NewId()}
		}
		return groups, nil
	}
	settings := DefaultEgressIndexSettings()
	settings.PayoutGroupFreshMaxAge = 0
	clientId := server.NewId()
	for range 3 {
		rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
		rule.read([]server.Id{clientId}, nil)
	}
	if readCount != 3 {
		t.Errorf("three requests without a fresh age made %d reads, want 3", readCount)
	}
}

// At five minutes half the proxies' draws still read (2026-12-14): an exit a
// process draws every ten minutes was read on every draw. Draws of the same
// exits ten minutes apart now read them once, under the default settings.
func TestFindProviders2PayoutRuleReadsAnExitDrawnTenMinutesApartOnce(t *testing.T) {
	payoutGroupCache.clear()
	t.Cleanup(payoutGroupCache.clear)
	clock := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	readCount := 0
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(_ context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
		readCount += 1
		groups := map[server.Id]providerPayoutGroup{}
		for _, clientId := range clientIds {
			groups[clientId] = providerPayoutGroup{networkId: server.NewId()}
		}
		return groups, nil
	}
	settings := DefaultEgressIndexSettings()
	clientId := server.NewId()
	for range 2 {
		rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
		rule.now = func() time.Time { return clock }
		rule.read([]server.Id{clientId}, nil)
		clock = clock.Add(10 * time.Minute)
	}
	if readCount != 1 {
		t.Errorf("two draws ten minutes apart made %d reads, want 1", readCount)
	}
}
