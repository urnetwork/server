// The sharded hard exclusions against the local test redis: direct reads in
// bounded commands over every shard, and the single key for shards that hold
// no publication, as under an older publisher. Synthetic providers only.
package model

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Without a copy, a request reads its candidates' shards directly: commands
// of at most 256 members, one pipeline, spread over every shard key, and the
// same answer as the copy.
func TestProviderHardExclusionsDirectReadsStaySmallAndSpread(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientIds := make([]server.Id, 1000)
		excluded := map[server.Id]bool{}
		for i := range clientIds {
			clientIds[i] = server.NewId()
			if i%10 == 0 {
				excluded[clientIds[i]] = true
			}
		}
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{arinRisk: excluded}, time.Hour); err != nil {
			t.Fatal(err)
		}
		recorder := newProviderSetCommandRecorder(ctx, "{provider_hard_exclusions")
		defer recorder.recording.Store(false)

		recorder.recording.Store(true)
		directExcluded := map[server.Id]bool{}
		unknown, unpublished, err := readProviderHardExclusionsDirect(ctx, clientIds, func(clientId server.Id) string {
			return providerHardExclusionsShardKeys[providerSetShard(clientId, providerHardExclusionsShardCount)].setKey
		}, defaultProviderSetSnapshotSettings().DirectReadMaxMembers, directExcluded)
		recorder.recording.Store(false)
		if err != nil || len(unknown) != 0 || len(unpublished) != 0 {
			t.Fatalf("direct read: err=%v unknown=%d unpublished=%d", err, len(unknown), len(unpublished))
		}
		keys := map[string]bool{}
		for _, command := range recorder.take() {
			if command.name != "smismember" || 256 < command.members {
				t.Errorf("direct read sent %s with %d members", command.name, command.members)
			}
			keys[command.key] = true
		}
		if len(keys) != providerHardExclusionsShardCount {
			t.Errorf("direct read used %d keys, want every shard's %d", len(keys), providerHardExclusionsShardCount)
		}
		copyExcluded, err := getProviderHardExclusions(ctx, clientIds)
		if err != nil {
			t.Fatal(err)
		}
		if len(directExcluded) != len(excluded) || len(copyExcluded) != len(excluded) {
			t.Fatalf("excluded: direct %d, copy %d, want %d", len(directExcluded), len(copyExcluded), len(excluded))
		}
		for clientId := range excluded {
			if !directExcluded[clientId] || !copyExcluded[clientId] {
				t.Fatal("an excluded provider read as allowed")
			}
		}
	})
}

// A shard that holds no publication, as under an older publisher, reads its
// clients from the single key: the rolling upgrade's other half.
func TestProviderHardExclusionsUnpublishedShardReadsTheSingleKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientIds := make([]server.Id, 64)
		excluded := map[server.Id]bool{}
		for i := range clientIds {
			clientIds[i] = server.NewId()
			if i%4 == 0 {
				excluded[clientIds[i]] = true
			}
		}
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{arinRisk: excluded}, time.Hour); err != nil {
			t.Fatal(err)
		}
		// an older publisher's export: the single key only, with one more
		// exclusion than the shards hold
		late := clientIds[1]
		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range providerHardExclusionsShardKeys {
				server.Raise(r.Del(ctx, key.setKey, key.generationKey).Err())
			}
			members := []any{providerHardExclusionsCohortReadyMember, late.String()}
			for _, clientId := range clientIds {
				members = append(members, providerHardExclusionsCheckedMember(clientId))
				if excluded[clientId] {
					members = append(members, clientId.String())
				}
			}
			server.Raise(r.SAdd(ctx, providerHardExclusionsKey, members...).Err())
		})
		providerHardExclusionsSnapshot.invalidate()
		got, err := getProviderHardExclusions(ctx, clientIds)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(excluded)+1 || !got[late] {
			t.Fatalf("unpublished shards did not read the single key: excluded %d, want %d", len(got), len(excluded)+1)
		}
	})
}

// A publication that changes nothing keeps every shard's generation, so a
// process's copy loads nothing; one that changes a provider replaces only its
// shard, and the copy loads only that shard.
func TestProviderHardExclusionsRepublishReplacesOnlyChangedShards(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientIds := make([]server.Id, 200)
		for i := range clientIds {
			clientIds[i] = server.NewId()
		}
		generations := func() []string {
			values := make([]string, len(providerHardExclusionsShardKeys))
			server.Redis(ctx, func(r server.RedisClient) {
				for i, key := range providerHardExclusionsShardKeys {
					values[i] = r.Get(ctx, key.generationKey).Val()
				}
			})
			return values
		}
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{}, time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := getProviderHardExclusions(ctx, clientIds); err != nil {
			t.Fatal(err)
		}
		first := generations()
		recorder := newProviderSetCommandRecorder(ctx, "{provider_hard_exclusions:")
		defer recorder.recording.Store(false)

		recorder.recording.Store(true)
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{}, time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := getProviderHardExclusions(ctx, clientIds); err != nil {
			t.Fatal(err)
		}
		recorder.recording.Store(false)
		for _, command := range recorder.take() {
			if command.name == "sadd" || command.name == "smembers" || command.name == "del" {
				t.Fatalf("an unchanged publication sent %s to %s", command.name, command.key)
			}
		}
		if second := generations(); !slices.Equal(first, second) {
			t.Fatal("an unchanged publication changed a generation")
		}

		excluded := clientIds[7]
		changedShard := providerSetShard(excluded, providerHardExclusionsShardCount)
		recorder.recording.Store(true)
		if err := publishProviderHardExclusions(ctx, clientIds, providerCountFilter{arinRisk: map[server.Id]bool{excluded: true}}, time.Hour); err != nil {
			t.Fatal(err)
		}
		got, err := getProviderHardExclusions(ctx, clientIds)
		recorder.recording.Store(false)
		if err != nil || len(got) != 1 || !got[excluded] {
			t.Fatalf("changed publication read wrong: err=%v excluded=%d", err, len(got))
		}
		for _, command := range recorder.take() {
			if (command.name == "sadd" || command.name == "smembers") && command.key != providerHardExclusionsShardKeys[changedShard].setKey {
				t.Fatalf("a publication changing one shard sent %s to %s", command.name, command.key)
			}
		}
		third := generations()
		for i := range third {
			if (third[i] != first[i]) != (i == changedShard) {
				t.Fatalf("shard %d: generation changed=%t, want %t", i, third[i] != first[i], i == changedShard)
			}
		}
	})
}
