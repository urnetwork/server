// The provider sets on the find-providers path, as redis sees them. Every
// page of candidates a find request draws is checked against the hard
// exclusions; read as one SMISMEMBER on the one {provider_hard_exclusions}
// slot, with two members a candidate, that put every request's thousands of
// members on one cluster node. A carrier listing read thousands of providers
// from the modern set in one transaction. Synthetic providers only.
package model

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One redis command on a recorded key.
type providerSetCommand struct {
	name    string
	key     string
	members int
}

// Records, while recording, every command on a key with one of the
// prefixes, alone or in a pipeline. Added to the shared client for the rest
// of the process; it records nothing once the test stops it.
type providerSetCommandRecorder struct {
	prefixes  []string
	recording atomic.Bool
	stateLock sync.Mutex
	commands  []providerSetCommand
}

// Adds a recorder of the keys with the prefixes to the shared client.
func newProviderSetCommandRecorder(ctx context.Context, prefixes ...string) *providerSetCommandRecorder {
	recorder := &providerSetCommandRecorder{
		prefixes: prefixes,
	}
	server.Redis(ctx, func(r server.RedisClient) { r.AddHook(recorder) })
	return recorder
}

func (self *providerSetCommandRecorder) record(cmd redis.Cmder) {
	if !self.recording.Load() {
		return
	}
	args := cmd.Args()
	if len(args) < 2 {
		return
	}
	key, ok := args[1].(string)
	if !ok || !slices.ContainsFunc(self.prefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.commands = append(self.commands, providerSetCommand{
		name:    cmd.Name(),
		key:     key,
		members: len(args) - 2,
	})
}

func (self *providerSetCommandRecorder) take() []providerSetCommand {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	commands := self.commands
	self.commands = nil
	return commands
}

func (self *providerSetCommandRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *providerSetCommandRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		self.record(cmd)
		return next(ctx, cmd)
	}
}

func (self *providerSetCommandRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			self.record(cmd)
		}
		return next(ctx, cmds)
	}
}

// Publishes pages of online providers for one location in both rank modes,
// as the score export pages them, with their subscriber facts.
func publishHardExclusionReadTestLocation(t testing.TB, ctx context.Context, locationId server.Id, pages [][]*ClientScore) {
	t.Helper()
	for _, page := range pages {
		writeSubscriberFactsForScores(ctx, page)
	}
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.Pipeline()
		for _, mode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, caller := range countryCodeLocationIds() {
				pipe.Set(ctx, clientScoreLocationAliasKey(false, mode, locationId, caller), clientScoreAliasBaselineValue, time.Minute)
			}
			counts := []int{}
			for i, page := range pages {
				counts = append(counts, len(page))
				pipe.Set(ctx, clientScoreLocationFacetSampleKey(false, mode, locationId, server.Id{}, ipFamilyFacetV4Only, i), gobEncodeForTest(t, page), time.Minute)
			}
			pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, mode, locationId, server.Id{}, ipFamilyFacetV4Only), gobEncodeForTest(t, counts), time.Minute)
			pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, mode, locationId, server.Id{}, ipFamilyFacetDualstack), gobEncodeForTest(t, []int{}), time.Minute)
		}
		_, err := pipe.Exec(ctx)
		server.Raise(err)
	})
}

// Root cause: once the hard exclusions are published, a find request over a
// location of 1,200 candidates read them with one SMISMEMBER of about 2,000
// members per page, all on the {provider_hard_exclusions} slot. Now a
// process loads its copy once per publication, spread over the shard keys,
// and its find requests read no hard-exclusion set from redis; no command
// on the sets carries more than 256 members. The excluded providers are
// still never answered.
func TestFindProvidersReadsNoHardExclusionSetPerRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		pages := [][]*ClientScore{}
		clientIds := []server.Id{}
		excluded := map[server.Id]bool{}
		for range 6 {
			page := []*ClientScore{}
			for i := range ClientScoreSampleCount {
				score := onlineBackfillScore(true, 1)
				page = append(page, score)
				clientIds = append(clientIds, score.ClientId)
				if i%25 == 0 {
					excluded[score.ClientId] = true
				}
			}
			pages = append(pages, page)
		}
		publishHardExclusionReadTestLocation(t, ctx, locationId, pages)
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{arinRisk: excluded}, time.Hour); err != nil {
			t.Fatal(err)
		}
		recorder := newProviderSetCommandRecorder(ctx, "{provider_hard_exclusions")
		defer recorder.recording.Store(false)

		find := func() {
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "hard-exclusion-read-test", false, false))
			result, err := FindProviders2(&FindProviders2Args{Specs: []*ProviderSpec{{LocationId: &locationId}}}, clientSession)
			if err != nil || result == nil || len(result.Providers) == 0 {
				t.Fatalf("find answered nothing: err=%v", err)
			}
			for _, provider := range result.Providers {
				if excluded[provider.ClientId] {
					t.Fatal("a hard-excluded provider was answered")
				}
			}
		}

		// the first request after a publication: its process loads the
		// exclusions, from more than one key
		recorder.recording.Store(true)
		find()
		recorder.recording.Store(false)
		keys := map[string]bool{}
		for _, command := range recorder.take() {
			if 256 < command.members {
				t.Errorf("the first request sent %s with %d members to %s", command.name, command.members, command.key)
			}
			keys[strings.TrimSuffix(command.key, ":generation")] = true
		}
		if len(keys) < 8 {
			t.Errorf("the first request read the exclusions from %d keys, want them spread over at least 8", len(keys))
		}

		// the requests after it read no set
		recorder.recording.Store(true)
		for range 5 {
			find()
		}
		recorder.recording.Store(false)
		setReads, members := 0, 0
		for _, command := range recorder.take() {
			if 256 < command.members {
				t.Errorf("a request sent %s with %d members to %s", command.name, command.members, command.key)
			}
			if command.name == "smismember" || command.name == "smembers" || command.name == "sismember" {
				setReads += 1
				members += command.members
			}
		}
		if setReads != 0 {
			t.Fatalf("5 find requests read the hard-exclusion set %d times, %d members in all; want none", setReads, members)
		}
	})
}

// Root cause: a read of the post-quantum sets for many providers, as a
// carrier listing makes, was one transaction of an SMISMEMBER and an HMGET
// with every provider, on the set's one slot. Now no command carries more
// than 256 members, and the answer is the same.
func TestPostQuantumSetReadsStaySmall(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		clientIdCapabilities := map[server.Id]*clientScoreCapability{}
		clientIdIpFamilies := map[server.Id]uint8{}
		clientIds := []server.Id{}
		for i := range 1000 {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			if i%3 == 0 {
				continue
			}
			clientIdCapabilities[clientId] = &clientScoreCapability{
				postQuantumPositive:         true,
				postQuantumValidUntil:       now.Add(time.Hour),
				postQuantumModern:           true,
				postQuantumModernValidUntil: now.Add(time.Hour),
			}
			clientIdIpFamilies[clientId] = ClientScoreIpFamilyV4
		}
		if err := publishProviderCapabilitySets(ctx, clientIdCapabilities, clientIdIpFamilies, time.Hour); err != nil {
			t.Fatal(err)
		}
		recorder := newProviderSetCommandRecorder(ctx, providerPostQuantumModernKey, providerPostQuantumPositiveKey, providerCapabilityTcpKey)
		defer recorder.recording.Store(false)
		recorder.recording.Store(true)
		modern, err := readProviderPostQuantumSet(ctx, providerPostQuantumModernKey, clientIds, now)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = readProviderCapabilitySet(ctx, providerCapabilityTcpKey, clientIds)
		if err != nil {
			t.Fatal(err)
		}
		recorder.recording.Store(false)
		if len(modern) != len(clientIdCapabilities) {
			t.Fatalf("modern providers = %d, want %d", len(modern), len(clientIdCapabilities))
		}
		for clientId := range clientIdCapabilities {
			if !modern[clientId] {
				t.Fatal("a published modern provider read as not modern")
			}
		}
		commands := recorder.take()
		if len(commands) == 0 {
			t.Fatal("no set command recorded")
		}
		for _, command := range commands {
			if 256 < command.members {
				t.Errorf("%s on %s carried %d members, want at most 256", command.name, command.key, command.members)
			}
		}
	})
}
