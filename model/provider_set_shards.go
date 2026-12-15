// Sharded provider sets. A set that every find-providers request reads, keyed
// by one hash tag, puts every request's reads on the one cluster node that
// serves the tag's slot. A sharded set splits its members by client id over
// shard keys whose hash tags land in evenly spaced stretches of the slot
// space, so its shards sit on different nodes and the reads of one request
// spread over them.
//
// The shard count and the tags are part of the key layout that the publisher
// and every reader share, so they are named constants and a pure function of
// them, never settings: a reader and a publisher of different builds must
// derive the same keys.
//
// Each shard is a set key and a generation key in the same slot. The
// publisher replaces both in one transaction, so a reader that sees a
// generation it already holds can keep its copy of the shard
// (provider_set_snapshot.go).
package model

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/urnetwork/server"
)

// The slot count of a redis cluster, a protocol constant.
const redisClusterSlotCount = 16384

// The cluster slot of a key as redis computes it: the crc16 (xmodem) of the
// key's hash tag, the text between the first "{" and the next "}" when that
// text is not empty, else of the whole key, modulo the slot count.
func redisKeySlot(key string) int {
	hashed := key
	if start := strings.IndexByte(key, '{'); 0 <= start {
		if end := strings.IndexByte(key[start+1:], '}'); 0 < end {
			hashed = key[start+1 : start+1+end]
		}
	}
	crc := uint16(0)
	for i := 0; i < len(hashed); i += 1 {
		crc ^= uint16(hashed[i]) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return int(crc) % redisClusterSlotCount
}

// The keys of one shard of a sharded set: the set, and the generation of its
// last publication, in the same slot.
type providerSetShardKey struct {
	setKey        string
	generationKey string
}

// The shard keys of a sharded set named name. Shard i's hash tag is
// "name:i:n" for the smallest n whose slot falls in [i*w + w/8, i*w + 3w/16),
// w being the slot space divided by the shard count.
//
// A cluster's masters own slot ranges of about the slot space over the master
// count. Placed there, 16 shards land on 16 different masters in a cluster
// created evenly over 16, 32 or 48 masters (consecutive shards are 1, 2 or 3
// masters apart), and in one grown from 32 to 48 masters by moving the last
// third of each 512-slot stretch to the new masters (every shard stays in a
// first third, which an original master keeps).
func providerSetShardKeys(name string, shardCount int) []providerSetShardKey {
	stretch := redisClusterSlotCount / shardCount
	keys := make([]providerSetShardKey, shardCount)
	for i := range shardCount {
		low := i*stretch + stretch/8
		high := low + max(1, stretch/16)
		// a window of w/16 slots takes about 256 tries; the bound only
		// guards a degenerate shard count
		for n := 0; ; n += 1 {
			if 1024*1024 <= n {
				panic(fmt.Sprintf("no hash tag of %s shard %d in slots [%d, %d)", name, i, low, high))
			}
			tag := name + ":" + strconv.Itoa(i) + ":" + strconv.Itoa(n)
			if slot := redisKeySlot(tag); low <= slot && slot < high {
				keys[i] = providerSetShardKey{
					setKey:        "{" + tag + "}",
					generationKey: "{" + tag + "}:generation",
				}
				break
			}
		}
	}
	return keys
}

// The shard of a client id: its random low half, so ids minted in the same
// millisecond spread too.
func providerSetShard(clientId server.Id, shardCount int) int {
	return int(binary.BigEndian.Uint64(clientId[8:16]) % uint64(shardCount))
}

// How many units of unitSize members one command takes after its leadCount
// lead members, so the command holds at most maxMembers members; at least
// one unit, whatever the bound.
func providerSetChunkUnits(maxMembers int, leadCount int, unitSize int) int {
	return max(1, (maxMembers-leadCount)/unitSize)
}
