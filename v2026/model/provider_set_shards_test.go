// The sharded set layout: slots as redis computes them, shards that land on
// different nodes of simulated slot maps, and client ids spread over the
// shards. Pure: no redis, no database.
package model

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Redis's documented CLUSTER KEYSLOT answers and hash-tag rules.
func TestRedisKeySlotMatchesRedis(t *testing.T) {
	for _, c := range []struct {
		key  string
		slot int
	}{
		{key: "foo", slot: 12182},
		{key: "somekey", slot: 11058},
		{key: "foo{hash_tag}", slot: 2515},
		{key: "bar{hash_tag}", slot: 2515},
		{key: "{hash_tag}", slot: 2515},
		// an empty tag hashes the whole key
		{key: "foo{}{bar}", slot: redisKeySlot("foo{}{bar}")},
	} {
		if got := redisKeySlot(c.key); got != c.slot {
			t.Errorf("slot of %q = %d, want %d", c.key, got, c.slot)
		}
	}
	if redisKeySlot("{user1000}.following") != redisKeySlot("{user1000}.followers") {
		t.Error("keys with one tag are in different slots")
	}
	if redisKeySlot("foo{}{bar}") == redisKeySlot("bar") {
		t.Error("an empty first tag hashed the second tag")
	}
	if redisKeySlot("foo{{bar}}zap") != redisKeySlot("{bar") {
		t.Error("the tag is not the text between the first { and the next }")
	}
}

// A slot map of a simulated cluster: the owner node of each slot.
type simulatedSlotMap []int

// Masters created evenly over the slot space, as redis-cli --cluster create
// assigns them.
func evenSimulatedSlotMap(masters int) simulatedSlotMap {
	slots := make(simulatedSlotMap, redisClusterSlotCount)
	for slot := range slots {
		slots[slot] = slot * masters / redisClusterSlotCount
	}
	return slots
}

// 32 masters grown to 48: each new master took the last third of two of the
// original masters' 512-slot stretches.
func grownSimulatedSlotMap() simulatedSlotMap {
	slots := make(simulatedSlotMap, redisClusterSlotCount)
	for slot := range slots {
		stretch, offset := slot/512, slot%512
		if offset < 341 {
			slots[slot] = stretch
		} else {
			slots[slot] = 32 + stretch/2
		}
	}
	return slots
}

// A fragmented map: 48 masters, each owning ranges of 64 slots dealt in a
// shuffled order, as repeated rebalances leave a cluster. The order comes
// from a fixed seed so the map is the same on every run.
func fragmentedSimulatedSlotMap() simulatedSlotMap {
	// deterministic for the test only
	random := rand.New(rand.NewPCG(6415, 48))
	owners := make([]int, redisClusterSlotCount/64)
	for i := range owners {
		owners[i] = i % 48
	}
	random.Shuffle(len(owners), func(i, j int) {
		owners[i], owners[j] = owners[j], owners[i]
	})
	slots := make(simulatedSlotMap, redisClusterSlotCount)
	for slot := range slots {
		slots[slot] = owners[slot/64]
	}
	return slots
}

// The hard-exclusion shards are 16 distinct slots, each shard's generation
// beside its set, and land on 16 different nodes of a 16, 32 or 48-master
// cluster created evenly and of one grown from 32 to 48: no node serves two
// shards, and none serves the single key's whole load.
func TestProviderHardExclusionShardsLandOnDifferentNodes(t *testing.T) {
	keys := providerHardExclusionsShardKeys
	if len(keys) != providerHardExclusionsShardCount {
		t.Fatalf("shard keys = %d, want %d", len(keys), providerHardExclusionsShardCount)
	}
	slots := map[int]bool{}
	for i, key := range keys {
		slot := redisKeySlot(key.setKey)
		if redisKeySlot(key.generationKey) != slot {
			t.Errorf("shard %d: generation in slot %d, set in %d", i, redisKeySlot(key.generationKey), slot)
		}
		slots[slot] = true
	}
	if len(slots) != providerHardExclusionsShardCount {
		t.Fatalf("shards in %d distinct slots, want %d", len(slots), providerHardExclusionsShardCount)
	}
	for name, slotMap := range map[string]simulatedSlotMap{
		"even 16":  evenSimulatedSlotMap(16),
		"even 32":  evenSimulatedSlotMap(32),
		"even 48":  evenSimulatedSlotMap(48),
		"grown 48": grownSimulatedSlotMap(),
	} {
		nodeShards := map[int]int{}
		for _, key := range keys {
			nodeShards[slotMap[redisKeySlot(key.setKey)]] += 1
		}
		if len(nodeShards) != providerHardExclusionsShardCount {
			t.Errorf("%s: shards on %d nodes, want %d", name, len(nodeShards), providerHardExclusionsShardCount)
		}
	}
	// a fragmented map gives no guarantee, but most shards stay apart
	fragmented := fragmentedSimulatedSlotMap()
	nodeShards := map[int]int{}
	for _, key := range keys {
		nodeShards[fragmented[redisKeySlot(key.setKey)]] += 1
	}
	if len(nodeShards) < providerHardExclusionsShardCount*3/4 {
		t.Errorf("fragmented 48: shards on %d nodes, want at least %d", len(nodeShards), providerHardExclusionsShardCount*3/4)
	}
}

// The layout is part of the protocol between builds: a change of the shard
// names is a change of the key layout, never a refactor.
func TestProviderHardExclusionShardKeysStayFixed(t *testing.T) {
	want := []string{
		"{provider_hard_exclusions:0:4}",
		"{provider_hard_exclusions:1:275}",
		"{provider_hard_exclusions:2:341}",
		"{provider_hard_exclusions:3:141}",
		"{provider_hard_exclusions:4:14}",
		"{provider_hard_exclusions:5:201}",
		"{provider_hard_exclusions:6:168}",
		"{provider_hard_exclusions:7:135}",
		"{provider_hard_exclusions:8:231}",
		"{provider_hard_exclusions:9:470}",
		"{provider_hard_exclusions:10:213}",
		"{provider_hard_exclusions:11:27}",
		"{provider_hard_exclusions:12:126}",
		"{provider_hard_exclusions:13:326}",
		"{provider_hard_exclusions:14:58}",
		"{provider_hard_exclusions:15:44}",
	}
	for i, key := range providerHardExclusionsShardKeys {
		if key.setKey != want[i] || key.generationKey != want[i]+":generation" {
			t.Errorf("shard %d = %q %q, want %q", i, key.setKey, key.generationKey, want[i])
		}
	}
}

// Client ids, ulids minted in the same millisecond included, spread evenly
// over the shards, and one page of a thousand candidates reads from every
// shard, so its direct reads spread over every shard's node.
func TestProviderSetShardSpreadsClientIds(t *testing.T) {
	// deterministic for the test only
	random := rand.New(rand.NewPCG(1215, 16))
	counts := make([]int, providerHardExclusionsShardCount)
	pageShards := map[int]bool{}
	for i := range 16000 {
		var clientId server.Id
		// one millisecond prefix for every id, random low bits
		binary.BigEndian.PutUint64(clientId[0:8], 0x0193_0000_0000_0000)
		binary.BigEndian.PutUint64(clientId[8:16], random.Uint64())
		shard := providerSetShard(clientId, providerHardExclusionsShardCount)
		counts[shard] += 1
		if i < 1000 {
			pageShards[shard] = true
		}
	}
	for shard, count := range counts {
		if count < 800 || 1200 < count {
			t.Errorf("shard %d holds %d of 16000 ids, want about 1000", shard, count)
		}
	}
	if len(pageShards) != providerHardExclusionsShardCount {
		t.Errorf("a page of 1000 candidates reads %d shards, want %d", len(pageShards), providerHardExclusionsShardCount)
	}
}

func TestProviderSetChunkUnits(t *testing.T) {
	for _, c := range []struct {
		maxMembers, leadCount, unitSize, want int
	}{
		{maxMembers: 256, leadCount: 2, unitSize: 2, want: 127},
		{maxMembers: 256, leadCount: 1, unitSize: 1, want: 255},
		{maxMembers: 3, leadCount: 2, unitSize: 2, want: 1},
		{maxMembers: 0, leadCount: 2, unitSize: 2, want: 1},
	} {
		if got := providerSetChunkUnits(c.maxMembers, c.leadCount, c.unitSize); got != c.want {
			t.Errorf("chunk units(%d, %d, %d) = %d, want %d", c.maxMembers, c.leadCount, c.unitSize, got, c.want)
		}
	}
}

// A shard's generation is a digest of its members: the same whatever their
// order, different when one member changes.
func TestProviderSetShardGenerationFollowsMembers(t *testing.T) {
	a := providerSetShardGeneration([]string{"ready:v3:cohort", "checked:x", "x"})
	b := providerSetShardGeneration([]string{"x", "ready:v3:cohort", "checked:x"})
	c := providerSetShardGeneration([]string{"ready:v3:cohort", "checked:x"})
	d := providerSetShardGeneration([]string{"ready:v3:cohort", "checked:x", "y"})
	if a != b {
		t.Error("the member order changed the generation")
	}
	if a == c || a == d || c == d {
		t.Error("different members gave one generation")
	}
	// members are delimited, so a split member is a different set
	if providerSetShardGeneration([]string{"ab", "c"}) == providerSetShardGeneration([]string{"a", "bc"}) {
		t.Error("a split member gave the same generation")
	}
}
