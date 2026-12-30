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
// generation is a digest of the shard's members, and the publisher replaces
// both in one transaction only when it changed, else re-arms their ttl, so a
// reader that sees a generation it already holds keeps its copy of the shard
// (provider_set_snapshot.go), and a publication every few seconds that
// changes a few providers reloads only their shards.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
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

// The generation of a shard's members: a digest of them in sorted order, the
// same for the same members whatever their order.
func providerSetShardGeneration(members []string) string {
	sorted := slices.Clone(members)
	slices.Sort(sorted)
	hash := sha256.New()
	for _, member := range sorted {
		hash.Write([]byte(member))
		// members never hold a zero byte
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// Publishes shardMembers into the shards of keys. A shard whose generation
// differs from the published one, or whose set is gone, is replaced with its
// generation in one transaction; the others only have their ttl re-armed.
// Returns how many shards were replaced. A shard that fails keeps its
// previous publication until its ttl.
func publishProviderSetShards(ctx context.Context, r server.RedisClient, keys []providerSetShardKey, shardMembers [][]string, ttl time.Duration) (replacedCount int, returnErr error) {
	generations := make([]string, len(keys))
	for i := range keys {
		generations[i] = providerSetShardGeneration(shardMembers[i])
	}
	publishedCmds := make([]*redis.StringCmd, len(keys))
	if _, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, key := range keys {
			publishedCmds[i] = pipe.Get(ctx, key.generationKey)
		}
		return nil
	}); err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	replace := make([]bool, len(keys))
	unchangedIndexes := []int{}
	for i, cmd := range publishedCmds {
		published, err := cmd.Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return 0, err
		}
		if published == generations[i] {
			unchangedIndexes = append(unchangedIndexes, i)
		} else {
			replace[i] = true
		}
	}
	if 0 < len(unchangedIndexes) {
		setExpireCmds := make([]*redis.BoolCmd, len(unchangedIndexes))
		if _, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for j, i := range unchangedIndexes {
				setExpireCmds[j] = pipe.Expire(ctx, keys[i].setKey, ttl)
				pipe.Expire(ctx, keys[i].generationKey, ttl)
			}
			return nil
		}); err != nil {
			return 0, err
		}
		for j, i := range unchangedIndexes {
			// the set expired before its generation
			if !setExpireCmds[j].Val() {
				replace[i] = true
			}
		}
	}
	for i, key := range keys {
		if !replace[i] {
			continue
		}
		members := make([]any, len(shardMembers[i]))
		for j, member := range shardMembers[i] {
			members[j] = member
		}
		_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Del(ctx, key.setKey)
			pipe.SAdd(ctx, key.setKey, members...)
			pipe.Expire(ctx, key.setKey, ttl)
			pipe.Set(ctx, key.generationKey, generations[i], ttl)
			return nil
		})
		if err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("publish %s: %w", key.setKey, err))
			continue
		}
		replacedCount += 1
	}
	return
}
