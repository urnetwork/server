package model

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Owner decision D8: strict post-quantum identity starts at 80% of the
// seal-proven providers, and not one provider before.
func TestPostQuantumIdentityStrictStartsAtTheThreshold(t *testing.T) {
	settings := DefaultPostQuantumIdentitySettings()
	cases := []struct {
		listed     int64
		sealProven int64
		starts     bool
	}{
		{listed: 79, sealProven: 100, starts: false},
		{listed: 80, sealProven: 100, starts: true},
		{listed: 7_999, sealProven: 10_000, starts: false},
		{listed: 8_000, sealProven: 10_000, starts: true},
		// today: no provider lists a key
		{listed: 0, sealProven: 73_177, starts: false},
		{listed: 58_541, sealProven: 73_177, starts: false},
		{listed: 58_542, sealProven: 73_177, starts: true},
		{listed: 1, sealProven: 1, starts: true},
		{listed: 0, sealProven: 0, starts: false},
		{listed: -1, sealProven: 0, starts: false},
	}
	for _, c := range cases {
		if got := PostQuantumIdentityStrictStarts(c.listed, c.sealProven, settings); got != c.starts {
			t.Errorf("%d of %d: starts=%t, want %t", c.listed, c.sealProven, got, c.starts)
		}
	}
	if PostQuantumIdentityStrictStarts(100, 100, &PostQuantumIdentitySettings{StrictStartPercent: 101}) {
		t.Error("a share above 100% started strict")
	}
	if got := PostQuantumIdentityShare(80, 100); got != 0.8 {
		t.Errorf("share %v", got)
	}
	if got := PostQuantumIdentityShare(1, 0); got != 0 {
		t.Errorf("share with no seal-proven provider %v", got)
	}
}

func postQuantumIdentityTestProviders(clientIds ...server.Id) []*FindProvidersProvider {
	providers := []*FindProvidersProvider{}
	for _, clientId := range clientIds {
		providers = append(providers, &FindProvidersProvider{ClientId: clientId})
	}
	return providers
}

func postQuantumIdentityTestClientIds(providers []*FindProvidersProvider) []server.Id {
	clientIds := []server.Id{}
	for _, provider := range providers {
		clientIds = append(clientIds, provider.ClientId)
	}
	return clientIds
}

// Strict answers keep only listed providers and say so: a request that asks
// always, a post-quantum request once strict started. Other requests are never
// read or changed, and a failed read of the listings fails the request.
func TestFindProviders2PostQuantumIdentityFilter(t *testing.T) {
	listedId, unlistedId, otherListedId := server.NewId(), server.NewId(), server.NewId()
	listing := map[server.Id]bool{listedId: true, otherListedId: true}
	var reads atomic.Int32
	readListed := func(_ context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
		reads.Add(1)
		listed := map[server.Id]bool{}
		for _, clientId := range clientIds {
			listed[clientId] = listing[clientId]
		}
		return listed, nil
	}
	cases := []struct {
		name    string
		args    FindProviders2Args
		started bool
		strict  bool
	}{
		{name: "post-quantum, before strict", args: FindProviders2Args{RequireModernProvider: true}, started: false, strict: false},
		{name: "post-quantum, strict started", args: FindProviders2Args{RequireModernProvider: true}, started: true, strict: true},
		{name: "asks, before strict", args: FindProviders2Args{RequireModernProvider: true, RequirePostQuantumIdentity: true}, started: false, strict: true},
		{name: "not post-quantum, strict started", args: FindProviders2Args{}, started: true, strict: false},
	}
	for _, c := range cases {
		reads.Store(0)
		result := &FindProviders2Result{Providers: postQuantumIdentityTestProviders(listedId, unlistedId, otherListedId)}
		got, err := applyFindProviders2PostQuantumIdentity(context.Background(), &c.args, result, func() bool { return c.started }, readListed)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		want := []server.Id{listedId, unlistedId, otherListedId}
		if c.strict {
			want = []server.Id{listedId, otherListedId}
		}
		if !slices.Equal(postQuantumIdentityTestClientIds(got.Providers), want) || got.PostQuantumIdentityStrict != c.strict {
			t.Errorf("%s: providers %v strict %t", c.name, postQuantumIdentityTestClientIds(got.Providers), got.PostQuantumIdentityStrict)
		}
		if wantReads := map[bool]int32{false: 0, true: 1}[c.strict]; reads.Load() != wantReads {
			t.Errorf("%s: %d listing reads", c.name, reads.Load())
		}
	}

	failing := func(context.Context, []server.Id) (map[server.Id]bool, error) {
		return nil, errors.New("redis unavailable")
	}
	result := &FindProviders2Result{Providers: postQuantumIdentityTestProviders(listedId, unlistedId)}
	if got, err := applyFindProviders2PostQuantumIdentity(context.Background(), &FindProviders2Args{RequirePostQuantumIdentity: true}, result, func() bool { return false }, failing); err == nil || got != nil {
		t.Fatal("a strict answer was served without its listings")
	}
}

// The share counts every seal-proven provider once, listed or not, and counts
// nothing it could not read.
func TestCountProviderPostQuantumIdentity(t *testing.T) {
	listedId, unlistedId := server.NewId(), server.NewId()
	counts := countProviderPostQuantumIdentity(context.Background(), []server.Id{listedId, unlistedId, server.NewId()}, func(context.Context, []server.Id) (map[server.Id]bool, error) {
		return map[server.Id]bool{listedId: true}, nil
	})
	if counts[ProviderPostQuantumIdentityListed] != 1 || counts[ProviderPostQuantumIdentityUnlisted] != 2 || len(counts) != 2 {
		t.Fatalf("counts %v", counts)
	}
	empty := countProviderPostQuantumIdentity(context.Background(), nil, ReadClientPostQuantumKeyListed)
	if empty[ProviderPostQuantumIdentityListed] != 0 || empty[ProviderPostQuantumIdentityUnlisted] != 0 || len(empty) != 2 {
		t.Fatalf("no providers %v", empty)
	}
	failed := countProviderPostQuantumIdentity(context.Background(), []server.Id{listedId}, func(context.Context, []server.Id) (map[server.Id]bool, error) {
		return nil, errors.New("redis unavailable")
	})
	if failed != nil {
		t.Fatalf("an unread listing counted: %v", failed)
	}
}

// A process reads the latch at most once an interval, keeps its last answer
// on a failed read, and sees the latch's deletion, the undo, at its next read.
func TestPostQuantumIdentityStrictCacheReadsTheLatch(t *testing.T) {
	settings := DefaultPostQuantumIdentitySettings()
	var reads atomic.Int32
	answer := false
	var readErr error
	cache := &postQuantumIdentityStrictCache{read: func(context.Context) (bool, error) {
		reads.Add(1)
		return answer, readErr
	}}
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	if cache.get(ctx, now, settings) || reads.Load() != 1 {
		t.Fatal("first read")
	}
	answer = true
	if cache.get(ctx, now.Add(settings.StrictReadInterval/2), settings) || reads.Load() != 1 {
		t.Fatal("read again inside the interval")
	}
	readErr = errors.New("redis unavailable")
	if cache.get(ctx, now.Add(settings.StrictReadInterval), settings) || reads.Load() != 2 {
		t.Fatal("a failed read changed the answer")
	}
	readErr = nil
	if !cache.get(ctx, now.Add(settings.StrictReadInterval), settings) || reads.Load() != 3 {
		t.Fatal("the started latch was not read")
	}
	if !cache.get(ctx, now.Add(settings.StrictReadInterval+time.Second), settings) || reads.Load() != 3 {
		t.Fatal("a started answer was read again inside the interval")
	}
	answer = false
	if cache.get(ctx, now.Add(2*settings.StrictReadInterval), settings) || reads.Load() != 4 {
		t.Fatal("the deleted latch still reads started")
	}
}

// The latch sets once and stays, and the listing read finds the records the
// key publications keep. Needs the local test database.
func TestPostQuantumIdentityStrictLatchAndListings(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		started, err := readPostQuantumIdentityStrictStarted(ctx)
		if err != nil || started {
			t.Fatalf("a fresh store started strict: %t %v", started, err)
		}
		now := time.Unix(1_800_000_000, 0)
		if started, err := StartPostQuantumIdentityStrict(ctx, now); err != nil || !started {
			t.Fatalf("first start: %t %v", started, err)
		}
		if started, err := StartPostQuantumIdentityStrict(ctx, now.Add(time.Hour)); err != nil || started {
			t.Fatalf("second start: %t %v", started, err)
		}
		if started, err := readPostQuantumIdentityStrictStarted(ctx); err != nil || !started {
			t.Fatalf("the latch reads %t %v", started, err)
		}

		listedId, unlistedId := server.NewId(), server.NewId()
		if err := SetClientPostQuantumKey(ctx, listedId, clientPostQuantumKeyTestRecord(5)); err != nil {
			t.Fatal(err)
		}
		listed, err := ReadClientPostQuantumKeyListed(ctx, []server.Id{listedId, unlistedId})
		if err != nil || !listed[listedId] || listed[unlistedId] || len(listed) != 1 {
			t.Fatalf("listed %v %v", listed, err)
		}
		if _, err := RemoveClientPostQuantumKey(ctx, listedId); err != nil {
			t.Fatal(err)
		}
		if listed, err := ReadClientPostQuantumKeyListed(ctx, []server.Id{listedId}); err != nil || listed[listedId] {
			t.Fatalf("a removed key still listed: %v %v", listed, err)
		}
	})
}
