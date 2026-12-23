package model

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"slices"
	"strings"
	"sync/atomic"
	// "encoding/json"
	"fmt"
	"iter"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"maps"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/timersweep"
)

// note `streamKey` and `streamHop` are []byte so they can be directly stored into redis

type streamKey []byte

// stream keys are stored so that source id < destination id
// in this way the sender and receiver paths use the same stream
func newStreamKey(sourceId server.Id, destinationId server.Id, intermediaryIds []server.Id) streamKey {
	c := sourceId.Cmp(destinationId)
	for i := 0; c == 0 && i < len(intermediaryIds)-1-i; i += 1 {
		c = intermediaryIds[i].Cmp(intermediaryIds[len(intermediaryIds)-1-i])
	}

	sk := make([]byte, 16*(2+len(intermediaryIds)))
	if c <= 0 {
		// order source, intermed..., dest
		copy(sk, sourceId[:])
		for i := 0; i < len(intermediaryIds); i += 1 {
			intermediaryId := intermediaryIds[i]
			copy(sk[(i+1)*16:], intermediaryId[:])
		}
		copy(sk[(len(intermediaryIds)+1)*16:], destinationId[:])
	} else {
		// order dest, reverse(intermed...), source
		copy(sk, destinationId[:])
		for i := 0; i < len(intermediaryIds); i += 1 {
			intermediaryId := intermediaryIds[len(intermediaryIds)-1-i]
			copy(sk[(i+1)*16:], intermediaryId[:])
		}
		copy(sk[(len(intermediaryIds)+1)*16:], sourceId[:])
	}
	return sk
}

func (self streamKey) Bytes() []byte {
	return []byte(self)
}

func (self streamKey) SourceId() server.Id {
	return server.Id(self[:16])
}

func (self streamKey) DestinationId() server.Id {
	return server.Id(self[len(self)-16 : len(self)])
}

func (self streamKey) IntermediaryIds() (intermediaryIds []server.Id) {
	n := (len(self) / 16) - 2
	for i := range n {
		intermediaryId := server.Id(self[(i+1)*16 : (i+2)*16])
		intermediaryIds = append(intermediaryIds, intermediaryId)
	}
	return
}

// a fixed length string representation of the stream key
func (self streamKey) String() string {
	h := sha256.New()
	d := h.Sum(self)
	encoder := base32.StdEncoding.WithPadding(base32.NoPadding)
	return encoder.EncodeToString(d)
}

// enumerate ids and optional source and destination for each id
func (self streamKey) Edges() iter.Seq2[server.Id, [2]*server.Id] {
	return func(yield func(server.Id, [2]*server.Id) bool) {
		n := len(self) / 16
		for i := range n {
			clientId := server.Id(self[i*16 : (i+1)*16])
			var edges [2]*server.Id
			if 0 <= i-1 {
				sourceId := server.Id(self[(i-1)*16 : i*16])
				edges[0] = &sourceId
			}
			if i+1 < n {
				destinationId := server.Id(self[(i+1)*16 : (i+2)*16])
				edges[1] = &destinationId
			}
			if !yield(clientId, edges) {
				return
			}
		}
	}
}

// represents a hop through a client from source to destination
type StreamHop [48]byte

func NewStreamHop(sourceId *server.Id, destinationId *server.Id, streamId server.Id) StreamHop {
	var sh [48]byte
	if sourceId != nil {
		copy(sh[:], sourceId[:])
	}
	if destinationId != nil {
		copy(sh[16:], destinationId[:])
	}
	copy(sh[32:], streamId[:])
	return sh
}

func (self StreamHop) Bytes() []byte {
	return []byte(self[:])
}

func (self StreamHop) SourceId() *server.Id {
	sourceId := server.Id(self[0:16])
	if (sourceId == server.Id{}) {
		return nil
	}
	return &sourceId
}

func (self StreamHop) DestinationId() *server.Id {
	destinationId := server.Id(self[16:32])
	if (destinationId == server.Id{}) {
		return nil
	}
	return &destinationId
}

func (self StreamHop) StreamId() server.Id {
	return server.Id(self[32:48])
}

func (self StreamHop) Path() connect.TransferPath {
	sourceId := connect.Id(self[0:16])
	destinationId := connect.Id(self[16:32])
	streamId := connect.Id(self[32:48])
	return connect.TransferPath{
		SourceId:      sourceId,
		DestinationId: destinationId,
		StreamId:      streamId,
	}
}

// all keys have ttl of 1 day that is reset for each new contract
// meaning if there is no new activity, they will be cleared
// stream key -> stream id
// stream key -> set of contract id
// client id -> set of active stream hops
// client id -> event id counter
// event(client id) active streams changed event
// contract id -> stream key
// contract id -> stream id

func streamIdKey(streamKey []byte) string {
	return fmt.Sprintf("{%s}s2_sk_sid", streamKey)
}

func streamContractsKey(streamKey []byte) string {
	return fmt.Sprintf("{%s}s2_sk_cs", streamKey)
}

func clientStreamHopsKey(clientId server.Id) string {
	return fmt.Sprintf("{%s}s2_c_hops", clientId)
}

// StreamHopsKeyEventPattern is the psubscribe pattern for the keyspace
// channels of all client hop-set keys on a db (PEERSSTREAMS2.md). Hop sets
// are tiny, so key events act as a dirty signal and the read is the existing
// full read — no per-member restructure.
func StreamHopsKeyEventPattern(db int) string {
	return fmt.Sprintf("__keyspace@%d__:{*}s2_c_hops", db)
}

// ParseStreamHopsKeyEvent extracts the client id from a keyspace channel
// name matching `StreamHopsKeyEventPattern`.
func ParseStreamHopsKeyEvent(channel string) (clientId server.Id, ok bool) {
	i := strings.Index(channel, ":{")
	if i < 0 {
		return
	}
	rest := channel[i+len(":{"):]
	j := strings.Index(rest, "}s2_c_hops")
	if j < 0 || j != len(rest)-len("}s2_c_hops") {
		return
	}
	clientId, err := server.ParseId(rest[:j])
	if err != nil {
		return
	}
	ok = true
	return
}

// the event id counter must outlive any live listener's memory of the last
// event id (hops carry an 8h ttl; a counter reset while listeners hold a
// higher id would make new events look stale). Refreshed on every touch, it
// only expires after 24h of total silence for the client — at which point the
// hops key is long gone and listeners resync from an empty snapshot.
// Without a ttl these counters accumulate forever (one per client that ever
// appeared on a stream hop) and volatile-ttl eviction cannot touch them.
const clientEventIdTtl = 24 * time.Hour

func clientEventIdKey(clientId server.Id) string {
	return fmt.Sprintf("{%s}s2_c_eid", clientId)
}

func contractStreamKey(contractId server.Id) string {
	return fmt.Sprintf("{%s}s2_ct_sk", contractId)
}

func contractStreamId(contractId server.Id) string {
	return fmt.Sprintf("{%s}s2_ct_sid", contractId)
}

// the pair marker is the set of a pair's active stream keys, maintained
// best-effort by add/join/remove. It lets the companion path resolve the
// origin flow's streams with one redis read instead of scanning the pair's
// open contracts — pairs that never stream (the common case) stop at an
// empty read. Members can be stale (redis loss, expiry races, streams
// created before this marker deployed converge as their contracts renew);
// readers must re-check stream liveness and prune
func pairStreamsKey(clientIdA server.Id, clientIdB server.Id) string {
	// normalize like `newStreamKey` so both directions map to one key
	if 0 < clientIdA.Cmp(clientIdB) {
		clientIdA, clientIdB = clientIdB, clientIdA
	}
	return fmt.Sprintf("{%s.%s}s2_pk", clientIdA, clientIdB)
}

// returns a stream id to use for the contract
// Every add repairs the stream's publications, including an unchanged replay
// after membership committed but a later dependency failed.
// a stream it starts takes the id the contract's insert bound, when the
// creation request carries a binding (see WithAddStreamBinding)
func AddToStream(
	ctx context.Context,
	contractId server.Id,
	sourceId server.Id,
	destinationId server.Id,
	intermediaryIds []server.Id,
) (
	streamId server.Id,
) {
	ctx = providerWorkSessionContext(ctx)
	originalCohort := providerWorkPrepareStream(ctx, contractId, sourceId, destinationId, intermediaryIds)
	var originalBirthTime time.Time
	ttl := 8 * time.Hour
	ttlSeconds := int64(ttl / time.Second)
	streamKey := newStreamKey(sourceId, destinationId, intermediaryIds)

	// will be overwritten if already set
	server.Redis(ctx, func(r server.RedisClient) {
		// note the keys in eval have to be in the same hash slot
		result := r.Eval(
			ctx,
			`
			local stream_id_key = KEYS[1]
			local stream_contracts_key = KEYS[2]
			local stream_id = ARGV[1]
			local contract_id = ARGV[2]
			local ttl = ARGV[3]

			local initial_size = redis.call('SCARD', stream_contracts_key)
			local changed = redis.call('SADD', stream_contracts_key, contract_id)

			if initial_size == 0 then
				if 0 < changed then
			    	redis.call('SET', stream_id_key, stream_id)
			    end
			else
				stream_id = redis.call('GET', stream_id_key)
			end

			if 0 < changed then
				redis.call('EXPIRE', stream_id_key, ttl)
				redis.call('EXPIRE', stream_contracts_key, ttl)
			end

			local clock = redis.call('TIME')
			local remaining = redis.call('PTTL', stream_id_key)
			local deadline = 0
			if remaining > 0 then deadline = clock[1] * 1000 + math.floor(clock[2] / 1000) + remaining end
			return {stream_id, initial_size, changed, deadline}
			`,
			[]string{
				streamIdKey(streamKey),
				streamContractsKey(streamKey),
			},
			proposedStreamIdForAdd(ctx).Bytes(),
			contractId.Bytes(),
			ttlSeconds,
		)
		values, err := result.Slice()
		if err != nil {
			panic(err)
		}

		streamId = server.Id([]byte(values[0].(string)))
		initialSize := values[1].(int64)
		changed := 0 < values[2].(int64)
		publicationDeadlineMillis := values[3].(int64)
		if publicationDeadlineMillis <= 0 {
			panic("stream membership has no publication lifetime")
		}
		if changed && initialSize == 0 {
			originalBirthTime = server.NowUtc()
		}

		pipe := r.TxPipeline()
		pipe.Set(ctx, contractStreamKey(contractId), streamKey.Bytes(), ttl)
		pipe.PExpireAt(ctx, contractStreamKey(contractId), time.UnixMilli(publicationDeadlineMillis))
		pipe.Set(ctx, contractStreamId(contractId), streamId.Bytes(), ttl)
		pipe.PExpireAt(ctx, contractStreamId(contractId), time.UnixMilli(publicationDeadlineMillis))
		if _, err := pipe.Exec(ctx); err != nil {
			panic(err)
		}

		// The pair marker is a best-effort candidate index in another slot.
		r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pairKey := pairStreamsKey(streamKey.SourceId(), streamKey.DestinationId())
			pipe.SAdd(ctx, pairKey, streamKey.Bytes())
			pipe.Expire(ctx, pairKey, ttl)
			return nil
		})
		publishStreamHops(ctx, r, streamId, streamKey, publicationDeadlineMillis)
	})
	if !originalBirthTime.IsZero() {
		providerWorkRetainStreamBirth(ctx, streamId, originalCohort, originalBirthTime)
	}
	return
}

// Participant authority precedes every hop. Idempotent per-client publication
// repairs partial writes without duplicate dirty events or shortening another
// stream's shared hop-set lifetime. Absolute expiry does not grow while a
// dependency is blocked, and an exhausted horizon cannot publish a missing hop.
func publishStreamHops(ctx context.Context, r server.RedisClient, streamId server.Id, key streamKey, deadlineMillis int64) {
	server.Raise(storeStreamParticipantsUntil(ctx, streamId, key, deadlineMillis))
	for clientId, edges := range key.Edges() {
		hop := NewStreamHop(edges[0], edges[1], streamId)
		server.Raise(r.Eval(ctx, `
			local clock = redis.call('TIME')
			local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
			local deadline = tonumber(ARGV[2])
			if deadline <= now then return 0 end
			local changed = 0
			if redis.call('SISMEMBER', KEYS[1], ARGV[1]) == 0 then
				redis.call('INCR', KEYS[2])
				changed = redis.call('SADD', KEYS[1], ARGV[1])
			end
			local remaining = redis.call('PTTL', KEYS[1])
			if remaining < 0 or now + remaining < deadline then redis.call('PEXPIREAT', KEYS[1], deadline) end
			redis.call('EXPIRE', KEYS[2], ARGV[3])
			return changed
		`, []string{clientStreamHopsKey(clientId), clientEventIdKey(clientId)}, hop.Bytes(), deadlineMillis, int64(clientEventIdTtl/time.Second)).Err())
	}
}

// AddCompanionContractToStream marks a companion contract with the active
// stream of its origin flow and joins it to the stream's membership. Without
// the membership the receive sequence on the other side cannot see that the
// stream is active when it inspects the contract, and the stream would be
// torn down when the last origin contract closes even though the companion
// reply is still open (`RemoveFromStream` on close applies to the companion
// like any stream contract once joined).
// The escrow-linked origin alone cannot carry the stream marking: the
// earliest-origin linkage may predate the stream or may have already closed
// out of it while newer origin contracts keep the stream active. On a miss,
// resolve candidates through the pair marker and join the first active
// stream found.
func AddCompanionContractToStream(
	ctx context.Context,
	contractId server.Id,
	originContractId server.Id,
	sourceId server.Id,
	destinationId server.Id,
) (streamId server.Id, ok bool) {
	if _, key, found := GetStream(ctx, originContractId); found {
		streamId, ok = joinStream(ctx, contractId, key)
		if ok {
			return
		}
	}
	return AddContractToPairStream(ctx, contractId, sourceId, destinationId)
}

// AddContractToPairStream marks a contract with the pair's active stream and
// joins it to the stream's membership, resolving candidates through the pair
// marker. This is the resolution for reply contracts that carry no origin
// linkage — a same-network companion reply normalized to a network contract
// still has to carry the origin flow's stream id, or the receive
// sequence on the other side cannot see that the stream is active when it
// inspects the contract.
func AddContractToPairStream(
	ctx context.Context,
	contractId server.Id,
	sourceId server.Id,
	destinationId server.Id,
) (streamId server.Id, ok bool) {
	pairKey := pairStreamsKey(sourceId, destinationId)
	var candidateKeys []streamKey
	server.Redis(ctx, func(r server.RedisClient) {
		members, err := r.SMembers(ctx, pairKey).Result()
		if err != nil {
			panic(err)
		}
		for _, member := range members {
			candidateKeys = append(candidateKeys, streamKey([]byte(member)))
		}
	})
	for _, key := range candidateKeys {
		streamId, ok = joinStream(ctx, contractId, key)
		if ok {
			return
		}
		// the stream is gone; prune the stale marker member
		server.Redis(ctx, func(r server.RedisClient) {
			r.SRem(ctx, pairKey, key.Bytes())
		})
	}
	return
}

// ExpireLeakedStreamKeys is a one-shot cleanup for stream keys written with
// an effectively-infinite ttl: before 2026-07-20 the AddToStream/joinStream
// evals passed the 8h ttl as a raw `time.Duration` eval arg, which go-redis
// writes as its int64 NANOSECONDS — `EXPIRE <key> 28800000000000` (~913,000
// years). Orphaned streams therefore never aged out (~1.1M stream id keys
// plus their contract sets observed on main 2026-07-20). The production leak
// used the legacy `s_sk_sid` / `s_sk_cs` names; current writers use
// `s2_sk_sid` / `s2_sk_cs`. Any generation with a ttl beyond the intended 8h
// is clamped to 8h: an active stream re-refreshes on its next contract add,
// and an orphan finally expires.
func ExpireLeakedStreamKeys(ctx context.Context) (scannedCount int64, fixedCount int64, returnErr error) {
	ttl := 8 * time.Hour

	server.Redis(ctx, func(r server.RedisClient) {
		fixNode := func(nodeCtx context.Context, node redis.UniversalClient) error {
			var cursor uint64
			for {
				keys, nextCursor, err := node.Scan(nodeCtx, cursor, "*s*_sk_*", 5000).Result()
				if err != nil {
					return err
				}
				// MATCH is only a scan optimization. Validate exact suffixes
				// before changing a key so an unrelated binary key containing
				// the same byte fragment cannot be clamped.
				streamKeys := keys[:0]
				for _, key := range keys {
					if isStreamTTLKey(key) {
						streamKeys = append(streamKeys, key)
					}
				}
				keys = streamKeys
				if 0 < len(keys) {
					atomic.AddInt64(&scannedCount, int64(len(keys)))

					// PTTL can be far larger than time.Duration's roughly
					// 290-year range for the historical duration-as-seconds
					// leak. Keep Redis' integer milliseconds intact; the typed
					// PTTL helper multiplies by time.Millisecond and can overflow
					// before this cleanup compares the value.
					pttlCmds := make([]*redis.Cmd, len(keys))
					_, err := node.Pipelined(nodeCtx, func(pipe redis.Pipeliner) error {
						for i, key := range keys {
							pttlCmds[i] = pipe.Do(nodeCtx, "PTTL", key)
						}
						return nil
					})
					if err != nil {
						return err
					}
					leakedKeys := []string{}
					for i, pttlCmd := range pttlCmds {
						pttlMillis, err := pttlCmd.Int64()
						if err != nil {
							return err
						}
						// negative ttls are missing (-2) or persistent (-1)
						// keys; the stream writers always set a ttl, so
						// leave those to inspection
						if ttl.Milliseconds() < pttlMillis {
							leakedKeys = append(leakedKeys, keys[i])
						}
					}
					if 0 < len(leakedKeys) {
						_, err := node.Pipelined(nodeCtx, func(pipe redis.Pipeliner) error {
							for _, key := range leakedKeys {
								pipe.Expire(nodeCtx, key, ttl)
							}
							return nil
						})
						if err != nil {
							return err
						}
						atomic.AddInt64(&fixedCount, int64(len(leakedKeys)))
					}
				}
				cursor = nextCursor
				if cursor == 0 {
					return nil
				}
			}
		}

		if clusterClient, ok := r.(*redis.ClusterClient); ok {
			// ForEachMaster runs its callback CONCURRENTLY, one goroutine
			// per master — the counts are atomics
			returnErr = clusterClient.ForEachMaster(ctx, func(nodeCtx context.Context, node *redis.Client) error {
				return fixNode(nodeCtx, node)
			})
		} else {
			returnErr = fixNode(ctx, r)
		}
	})
	return
}

func isStreamTTLKey(key string) bool {
	return strings.HasSuffix(key, "}s_sk_sid") ||
		strings.HasSuffix(key, "}s_sk_cs") ||
		strings.HasSuffix(key, "}s2_sk_sid") ||
		strings.HasSuffix(key, "}s2_sk_cs")
}

// joinStream adds `contractId` to the stream at `key`, if that stream is
// still active
func joinStream(
	ctx context.Context,
	contractId server.Id,
	key streamKey,
) (streamId server.Id, ok bool) {

	ttl := 8 * time.Hour
	ttlSeconds := int64(ttl / time.Second)

	server.Redis(ctx, func(r server.RedisClient) {
		// note the keys in eval have to be in the same hash slot.
		// re-check liveness inside the eval: the stream can be removed
		// between the member lookup and the join, and a join must not
		// resurrect a dead stream (its hops are already torn down)
		result := r.Eval(
			ctx,
			`
			local stream_id_key = KEYS[1]
			local stream_contracts_key = KEYS[2]
			local contract_id = ARGV[1]
			local ttl = ARGV[2]

			local stream_id = redis.call('GET', stream_id_key)
			if stream_id == false then
				return false
			end

			redis.call('SADD', stream_contracts_key, contract_id)
			redis.call('EXPIRE', stream_id_key, ttl)
			redis.call('EXPIRE', stream_contracts_key, ttl)

			local clock = redis.call('TIME')
			return {stream_id, clock[1] * 1000 + math.floor(clock[2] / 1000) + redis.call('PTTL', stream_id_key)}
			`,
			[]string{
				streamIdKey(key),
				streamContractsKey(key),
			},
			contractId.Bytes(),
			ttlSeconds,
		)
		values, err := result.Slice()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		streamId = server.Id([]byte(values[0].(string)))
		publicationDeadlineMillis := values[1].(int64)

		pipe := r.TxPipeline()
		pipe.Set(ctx, contractStreamKey(contractId), key.Bytes(), ttl)
		pipe.PExpireAt(ctx, contractStreamKey(contractId), time.UnixMilli(publicationDeadlineMillis))
		pipe.Set(ctx, contractStreamId(contractId), streamId.Bytes(), ttl)
		pipe.PExpireAt(ctx, contractStreamId(contractId), time.UnixMilli(publicationDeadlineMillis))
		_, err = pipe.Exec(ctx)
		if err != nil {
			panic(err)
		}

		// the pair marker key is in its own slot: plain pipeline
		r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			pairKey := pairStreamsKey(key.SourceId(), key.DestinationId())
			pipe.SAdd(ctx, pairKey, key.Bytes())
			pipe.Expire(ctx, pairKey, ttl)
			return nil
		})

		// A companion can be the first retry after the original publication
		// failed. Membership alone does not prove that its hops were published.
		publishStreamHops(ctx, r, streamId, key, publicationDeadlineMillis)

		ok = true
	})
	return
}

// Removes one contract using the same slot-local operations as page cleanup.
func RemoveFromStream(ctx context.Context, contractId server.Id) (streamId server.Id, ok bool) {
	streamId, ok = removeFromStreams(ctx, []server.Id{contractId})[contractId]
	return
}

// Preserve the two-key transaction's atomic read and wrong-type errors while
// allowing many independent contract slots in one pipeline.
const readContractStreamScript = `return {redis.call('GET', KEYS[1]), redis.call('GET', KEYS[2])}`

// Membership and last-member alias removal share one stream slot. Replaying a
// confirmed removal cannot remove another member or advance a dirty counter.
const removeStreamMemberScript = `
local changed = redis.call('SREM', KEYS[2], ARGV[1])
local size = redis.call('SCARD', KEYS[2])
if size == 0 and changed > 0 then
    redis.call('DEL', KEYS[1])
end
return {size, changed}
`

// The hop and its dirty version must change atomically. An ordinary pipeline
// of separate commands would let a poll consume the version before removal.
// Preserve the prior transaction's runtime-error behavior: run all commands,
// then report the first error. A malformed key cannot skip the other effects.
const removeStreamHopScript = `
local version = redis.pcall('INCR', KEYS[1])
local removed = redis.pcall('SREM', KEYS[2], ARGV[1])
local expiry = redis.pcall('PEXPIRE', KEYS[1], ARGV[2])
if type(version) == 'table' and version.err then return version end
if type(removed) == 'table' and removed.err then return removed end
if type(expiry) == 'table' and expiry.err then return expiry end
return 1
`

// The hop leaves the client's hop set, and the client's event id moves only
// when it was there, so the listeners read the set again once per removal.
// Both keys share the client's slot.
const removeLapsedStreamHopScript = `
local removed = redis.call('SREM', KEYS[2], ARGV[1])
if 0 < removed then
	redis.call('INCR', KEYS[1])
	redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return removed
`

// RemoveLapsedStreamHop removes a stream's hop from the client's hop set after
// a read of the stream's permission found nothing stored for it
// (StreamAuthorizationOutcomeMissing), and reports whether it was there.
//
// Such a stream has lapsed. Its publication stores the participants before any
// hop (publishStreamHops), and they last as long as its membership. A stream
// whose membership has ended is not published again: AddToStream starts a new
// stream id once the old id's key is gone, and a repair past the membership's
// deadline publishes nothing (storeStreamParticipantsUntil). The hop stayed
// only because removeFromStreams skips a contract whose stream projection had
// already lapsed, while the client's newer streams kept its hop set alive.
// Its resident read the stream every 30 s for as long as it stayed listed
// (CPUOPT20 connect 1).
//
// Only if Redis loses a live stream's records does this remove a live hop:
// the stream was already refused then, and its next publication stores the
// participants again and adds the hop back, which moves the event id.
func RemoveLapsedStreamHop(ctx context.Context, clientId server.Id, hop StreamHop) (removed bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Eval(
			ctx,
			removeLapsedStreamHopScript,
			[]string{clientEventIdKey(clientId), clientStreamHopsKey(clientId)},
			hop.Bytes(),
			clientEventIdTtl.Milliseconds(),
		).Int64()
		server.Raise(err)
		removed = 0 < count
	})
	return
}

// Batch independent contracts in three request groups, retaining same-slot
// atomicity for every read pair, membership removal and client notification.
// Cross-slot commands use a pipeline, never one cross-slot transaction/script.
// Missing streams cost only the first group. Successful replies progress even
// when a neighboring projection is malformed; its error remains visible after
// healthy cleanup. Each caller owns a finite page.
func removeFromStreams(ctx context.Context, contractIds []server.Id) (removed map[server.Id]server.Id) {
	removed = map[server.Id]server.Id{}
	if len(contractIds) == 0 {
		return
	}
	server.Redis(ctx, func(r server.RedisClient) {
		type removal struct {
			contractId server.Id
			streamId   server.Id
			key        streamKey
			read       *redis.Cmd
			membership *redis.Cmd
		}
		removals := make([]removal, 0, len(contractIds))
		pipe := r.Pipeline()
		for _, id := range contractIds {
			removals = append(removals, removal{contractId: id,
				read: pipe.Eval(ctx, readContractStreamScript, []string{contractStreamKey(id), contractStreamId(id)})})
		}
		_, firstErr := pipe.Exec(ctx)
		recordError := func(err error) {
			if firstErr == nil {
				firstErr = err
			}
		}
		pipe = r.Pipeline()
		for index := range removals {
			entry := &removals[index]
			values, err := entry.read.Slice()
			if err != nil {
				recordError(err)
				continue
			}
			if len(values) != 2 {
				recordError(fmt.Errorf("invalid contract stream projection response"))
				continue
			}
			if values[0] == nil || values[1] == nil {
				continue
			}
			key, keyOk := values[0].(string)
			id, idOk := values[1].(string)
			if !keyOk || !idOk || len(key) < 32 || len(key)%16 != 0 || len(id) != 16 {
				recordError(fmt.Errorf("invalid contract stream projection"))
				continue
			}
			entry.key, entry.streamId = streamKey(key), server.Id([]byte(id))
			entry.membership = pipe.Eval(ctx, removeStreamMemberScript,
				[]string{streamIdKey(entry.key), streamContractsKey(entry.key)}, entry.contractId.Bytes())
		}
		if pipe.Len() == 0 {
			server.Raise(firstErr)
			return
		}
		_, err := pipe.Exec(ctx)
		recordError(err)
		pipe = r.Pipeline()
		for _, entry := range removals {
			if entry.membership == nil {
				continue
			}
			values, err := entry.membership.Slice()
			if err != nil {
				recordError(err)
				continue
			}
			if len(values) != 2 {
				recordError(fmt.Errorf("invalid stream removal response"))
				continue
			}
			removed[entry.contractId] = entry.streamId
			if values[1].(int64) == 0 {
				continue
			}
			pipe.Del(ctx, contractStreamKey(entry.contractId), contractStreamId(entry.contractId))
			if values[0].(int64) != 0 {
				continue
			}
			pipe.SRem(ctx, pairStreamsKey(entry.key.SourceId(), entry.key.DestinationId()), entry.key.Bytes())
			pipe.Del(ctx, streamAuthorityKey(entry.streamId, "p"))
			pipe.Set(ctx, streamAuthorityKey(entry.streamId, "r"), 1, 8*time.Hour)
			for clientId, edges := range entry.key.Edges() {
				hop := NewStreamHop(edges[0], edges[1], entry.streamId)
				pipe.Eval(ctx, removeStreamHopScript,
					[]string{clientEventIdKey(clientId), clientStreamHopsKey(clientId)},
					hop.Bytes(), clientEventIdTtl.Milliseconds())
			}
		}
		if pipe.Len() > 0 {
			_, err = pipe.Exec(ctx)
			recordError(err)
		}
		server.Raise(firstErr)
	})
	return
}

func GetStream(ctx context.Context, contractId server.Id) (streamId server.Id, key streamKey, ok bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.TxPipeline()
		streamIdCmd := pipe.Get(ctx, contractStreamId(contractId))
		streamKeyCmd := pipe.Get(ctx, contractStreamKey(contractId))
		_, err := pipe.Exec(ctx)
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}

		streamIdBytes, err := streamIdCmd.Bytes()

		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		streamId = server.Id(streamIdBytes)

		streamKeyBytes, err := streamKeyCmd.Bytes()

		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		key = streamKey(streamKeyBytes)

		ok = true
	})
	return
}

func GetStreamEventId(ctx context.Context, clientId server.Id) (eventId int64) {
	server.Redis(ctx, func(r server.RedisClient) {
		eventId_, err := r.Get(ctx, clientEventIdKey(clientId)).Int64()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		eventId = eventId_
	})
	return
}

// Reads the raw Redis stream snapshot. Client-facing callers use the active
// filter so cached removed identities cannot become routing instructions.
func GetStreamHops(ctx context.Context, clientId server.Id) (eventId int64, streamHops map[StreamHop]bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.TxPipeline()
		streamHopsCmd := pipe.SMembers(ctx, clientStreamHopsKey(clientId))
		eventIdCmd := pipe.Get(ctx, clientEventIdKey(clientId))
		_, err := pipe.Exec(ctx)
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}

		streamHopStrs, err := streamHopsCmd.Result()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		eventId_, err := eventIdCmd.Int64()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		eventId = eventId_

		streamHops = map[StreamHop]bool{}
		for _, streamHopStr := range streamHopStrs {
			streamHop := StreamHop([]byte(streamHopStr))
			streamHops[streamHop] = true
		}
	})
	return
}

// Filters out hops whose owner or adjacent clients are inactive. Durable
// identity activity, rather than transient connection state, authorizes a
// route.
func GetActiveStreamHops(ctx context.Context, clientId server.Id) (eventId int64, streamHops map[StreamHop]bool) {
	return getActiveStreamHops(ctx, clientId, nil)
}

// Uses an optional post-prune hook to make concurrent cache writes
// deterministic in regression tests.
func getActiveStreamHops(ctx context.Context, clientId server.Id, afterPrune func()) (eventId int64, streamHops map[StreamHop]bool) {
	eventId, streamHops = GetStreamHops(ctx, clientId)
	if len(streamHops) == 0 {
		return
	}

	adjacentClientIds := map[server.Id]bool{clientId: true}
	for streamHop := range streamHops {
		if sourceId := streamHop.SourceId(); sourceId != nil {
			adjacentClientIds[*sourceId] = true
		}
		if destinationId := streamHop.DestinationId(); destinationId != nil {
			adjacentClientIds[*destinationId] = true
		}
	}

	activeClientIds := map[server.Id]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		// Db may retry the callback after a transient connection failure.
		activeClientIds = map[server.Id]bool{}
		clientIds := slices.Collect(maps.Keys(adjacentClientIds))
		result, err := conn.Query(
			ctx,
			`
					SELECT client_id
					FROM network_client
					WHERE
						client_id = ANY($1::uuid[]) AND
						active = true
				`,
			idStrings(clientIds),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var activeClientId server.Id
				server.Raise(result.Scan(&activeClientId))
				activeClientIds[activeClientId] = true
			}
		})
	})

	staleStreamHops := []StreamHop{}
	for streamHop := range streamHops {
		sourceId := streamHop.SourceId()
		destinationId := streamHop.DestinationId()
		if !activeClientIds[clientId] ||
			(sourceId != nil && !activeClientIds[*sourceId]) ||
			(destinationId != nil && !activeClientIds[*destinationId]) {
			staleStreamHops = append(staleStreamHops, streamHop)
			delete(streamHops, streamHop)
		}
	}
	if len(staleStreamHops) == 0 {
		return
	}

	server.Redis(ctx, func(r server.RedisClient) {
		arguments := make([]any, 0, len(staleStreamHops)+1)
		arguments = append(arguments, int64(clientEventIdTtl/time.Second))
		for _, streamHop := range staleStreamHops {
			arguments = append(arguments, streamHop.Bytes())
		}
		_, err := r.Eval(
			ctx,
			`
					local changed = 0
					for i = 2, #ARGV do
						changed = changed + redis.call('SREM', KEYS[1], ARGV[i])
					end
					if 0 < changed then
						redis.call('INCR', KEYS[2])
						redis.call('EXPIRE', KEYS[2], ARGV[1])
					end
					return changed
				`,
			[]string{
				clientStreamHopsKey(clientId),
				clientEventIdKey(clientId),
			},
			arguments...,
		).Int64()
		if err != nil {
			panic(err)
		}
	})
	if afterPrune != nil {
		afterPrune()
	}
	// Keep the pre-prune version. The prune and every concurrent add leave a
	// newer counter, forcing the listener's next bounded read.
	return
}

type StreamHopEventType int

const (
	StreamHopEventTypeAdded   StreamHopEventType = 1
	StreamHopEventTypeRemoved StreamHopEventType = 2
	StreamHopEventTypeReset   StreamHopEventType = 3
)

type StreamHopEvent struct {
	EventId int64
	// add, remove, reset
	StreamHopEventType StreamHopEventType
	StreamHops         []StreamHop
}

type StreamHopListener struct {
	ctx            context.Context
	cancel         context.CancelFunc
	done           chan struct{}
	clientId       server.Id
	callback       func(*StreamHopEvent)
	pollInterval   time.Duration
	fullReadEvery  int
	readStreamHops func(context.Context, server.Id) (int64, map[StreamHop]bool)
	// the backstop poll's timer waits here, off the runtime's timer heaps
	// (CPUOPT7 §11). Nil gives the timer a sweep of its own.
	timerSweep *timersweep.Sweep

	// key-event inputs (PEERSSTREAMS2.md): `kick` wakes the loop for an
	// immediate counter check (every hop add/remove bumps the counter, so
	// the normal tick body delivers the change); `forceResync` additionally
	// discards the synced state (dropped events, subscriber (re)connect)
	kick        chan struct{}
	forceResync atomic.Bool
	reconcile   atomic.Bool

	// Nil outside package tests. The callback runs after the listener worker
	// has joined and immediately before CloseAndWait returns.
	afterCloseWaitForTest func()
	// Nil outside package tests. Called with each deadline the poll timer is
	// armed for, before the wait. Set at construction, before run reads it.
	afterPollArmForTest func(deadline time.Time)
}

// NewStreamHopListener polls the client's hops version counter every
// `pollInterval` (jittered ±20%) and emits a Reset event with the full hop
// set whenever the counter moved (PEERS2.md). Every `fullReadEvery`-th tick
// full-reads unconditionally as insurance against a missed bump. No
// subscriptions, no standing connections. The poll's timer waits on
// timerSweep, the process's sweep, and fires at its deadline or at most one
// sweep tick after it, never before; a nil timerSweep gives it a sweep of its
// own.
func NewStreamHopListener(ctx context.Context, clientId server.Id, callback func(*StreamHopEvent), pollInterval time.Duration, fullReadEvery int, timerSweep *timersweep.Sweep) *StreamHopListener {
	return newStreamHopListener(ctx, clientId, callback, pollInterval, fullReadEvery, GetActiveStreamHops, timerSweep)
}

// Constructs a listener with an injectable snapshot reader for deterministic
// lifecycle tests.
func newStreamHopListener(
	ctx context.Context,
	clientId server.Id,
	callback func(*StreamHopEvent),
	pollInterval time.Duration,
	fullReadEvery int,
	readStreamHops func(context.Context, server.Id) (int64, map[StreamHop]bool),
	timerSweep *timersweep.Sweep,
) *StreamHopListener {
	return newStreamHopListenerWithPollArm(ctx, clientId, callback, pollInterval, fullReadEvery, readStreamHops, timerSweep, nil)
}

// newStreamHopListener with an observer of each poll deadline it arms, for
// the sweep tests.
func newStreamHopListenerWithPollArm(
	ctx context.Context,
	clientId server.Id,
	callback func(*StreamHopEvent),
	pollInterval time.Duration,
	fullReadEvery int,
	readStreamHops func(context.Context, server.Id) (int64, map[StreamHop]bool),
	timerSweep *timersweep.Sweep,
	afterPollArm func(deadline time.Time),
) *StreamHopListener {
	cancelCtx, cancel := context.WithCancel(ctx)

	shl := &StreamHopListener{
		ctx:            cancelCtx,
		cancel:         cancel,
		done:           make(chan struct{}),
		clientId:       clientId,
		callback:       callback,
		pollInterval:   pollInterval,
		fullReadEvery:  fullReadEvery,
		readStreamHops: readStreamHops,
		timerSweep:     timerSweep,
		kick:           make(chan struct{}, 1),

		afterPollArmForTest: afterPollArm,
	}
	go func() {
		defer close(shl.done)
		server.HandleError(shl.run)
	}()
	return shl
}

// Kick wakes the loop for an immediate counter check (a hop-set key event
// arrived). Non-blocking, coalescing. Safe from the subscriber's demux
// goroutine.
func (self *StreamHopListener) Kick() {
	select {
	case self.kick <- struct{}{}:
	default:
	}
}

// Resync forces the next wake-up to full-read regardless of the version
// counter (events may have been dropped). Non-blocking, coalescing.
func (self *StreamHopListener) Resync() {
	self.forceResync.Store(true)
	self.Kick()
}

// Reconcile forces an authoritative full read without forcing a callback when
// state is unchanged. It repairs expiry/missed events without periodic reset
// traffic to clients.
func (self *StreamHopListener) Reconcile() {
	self.reconcile.Store(true)
	self.Kick()
}

func (self *StreamHopListener) run() {
	defer self.cancel()

	// the last synced version. `!=` (never `<`): the counter moves backward
	// when it ttl-expires (clientEventIdTtl) or the db is flushed — any
	// mismatch resyncs from a full read. (The v1 `<` comparison could go
	// permanently stale across a counter reset.)
	var eventId int64
	synced := false
	streamHopState := map[StreamHop]bool{}

	// full-read and deliver the snapshot when the version moved. `!=` (never
	// `<`): the counter moves backward when it ttl-expires or the db is
	// flushed. A flush-and-rebuild is not atomic in production (hops
	// repopulate over time), so a poll observes the intermediate state and
	// the version diverges — the comparison catches every realistic case
	// without re-delivering on a static hop set. (The v1 `<` comparison could
	// go permanently stale across a counter reset.)
	reset := func() {
		resetEventId, resetStreamHops := self.readStreamHops(self.ctx, self.clientId)
		stateChanged := !maps.Equal(streamHopState, resetStreamHops)
		eventId = resetEventId
		streamHopState = resetStreamHops
		if !synced || stateChanged {
			synced = true

			resetEvent := &StreamHopEvent{
				StreamHopEventType: StreamHopEventTypeReset,
				EventId:            resetEventId,
				StreamHops:         slices.Collect(maps.Keys(resetStreamHops)),
			}
			self.callback(resetEvent)
		}
	}

	jitterInterval := func(consecutiveErrors int) time.Duration {
		// ±20% jitter spreads fleet polls; error backoff (up to 4x) keeps a
		// sick slot from being hammered
		interval := self.pollInterval + time.Duration((mathrand.Float64()*0.4-0.2)*float64(self.pollInterval))
		return interval << consecutiveErrors
	}

	consecutiveErrors := 0
	tick := 0
	// the poll deadline is absolute so a stream of kicks cannot starve the
	// corrective poll (PEERSSTREAMS2.md §5.4). Its one timer waits on the
	// sweep, which a kick leaves armed: a time.After per pass left a runtime
	// timer in a P's heap as a zombie after each kick (CPUOPT7 §11).
	nextPollTime := time.Now().Add(jitterInterval(0))
	pollTimer := self.timerSweep.NewTimer(time.Until(nextPollTime))
	defer pollTimer.Stop()
	if self.afterPollArmForTest != nil {
		self.afterPollArmForTest(nextPollTime)
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.kick:
		case <-pollTimer.C:
			nextPollTime = time.Now().Add(jitterInterval(consecutiveErrors))
			pollTimer.Reset(time.Until(nextPollTime))
			if self.afterPollArmForTest != nil {
				self.afterPollArmForTest(nextPollTime)
			}
		}

		tick += 1
		force := self.forceResync.Swap(false)
		reconcile := self.reconcile.Swap(false)
		// contain redis panics to the tick: a failed poll must never kill the
		// listener (2026-07-15: panicked listeners died permanently and their
		// clients silently stopped receiving updates). The periodic full read
		// (fullReadEvery) re-reads as a cheap hygiene check; it still only
		// delivers on a version change. A forced resync (dropped key events,
		// subscriber (re)connect) always full-reads.
		if r := server.HandleError(func() {
			if force {
				synced = false
			}
			if !synced ||
				reconcile ||
				(0 < self.fullReadEvery && tick%self.fullReadEvery == 0) ||
				GetStreamEventId(self.ctx, self.clientId) != eventId {
				reset()
			}
		}); r != nil {
			consecutiveErrors = min(consecutiveErrors+1, 2)
			if force {
				// the resync did not complete; keep it pending
				self.forceResync.Store(true)
			}
			if reconcile {
				self.reconcile.Store(true)
			}
		} else {
			consecutiveErrors = 0
		}
	}
}

func (self *StreamHopListener) Close() {
	self.cancel()
}

// CloseAndWait cancels the listener and joins its poll worker and any callback
// already admitted by that worker. A listener callback must not call this
// method because it would wait for itself; it may call the non-joining Close.
func (self *StreamHopListener) CloseAndWait() {
	self.Close()
	<-self.done
	if self.afterCloseWaitForTest != nil {
		self.afterCloseWaitForTest()
	}
}

type StreamHopAccumulator struct {
	addedCallback   func(StreamHop)
	removedCallback func(StreamHop)

	stateLock sync.Mutex
	hops      map[StreamHop]bool
}

func NewStreamHopAccumulator(addedCallback func(StreamHop), removedCallback func(StreamHop)) *StreamHopAccumulator {
	return &StreamHopAccumulator{
		addedCallback:   addedCallback,
		removedCallback: removedCallback,
		hops:            map[StreamHop]bool{},
	}
}

func (self *StreamHopAccumulator) Event(event *StreamHopEvent) {
	var added []StreamHop
	var removed []StreamHop

	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		switch event.StreamHopEventType {
		case StreamHopEventTypeAdded:
			for _, hop := range event.StreamHops {
				if !self.hops[hop] {
					self.hops[hop] = true
					added = append(added, hop)
				}
			}
		case StreamHopEventTypeRemoved:
			for _, hop := range event.StreamHops {
				if self.hops[hop] {
					delete(self.hops, hop)
					removed = append(removed, hop)
				}
			}
		case StreamHopEventTypeReset:
			hops := map[StreamHop]bool{}
			for _, hop := range event.StreamHops {
				hops[hop] = true
			}

			for hop, _ := range self.hops {
				if !hops[hop] {
					removed = append(removed, hop)
				}
			}
			for hop, _ := range hops {
				if !self.hops[hop] {
					added = append(added, hop)
				}
			}
			self.hops = hops
		}
	}()

	if self.addedCallback != nil {
		for _, hop := range added {
			self.addedCallback(hop)
		}
	}
	if self.removedCallback != nil {
		for _, hop := range removed {
			self.removedCallback(hop)
		}
	}
}

func (self *StreamHopAccumulator) StreamHops() map[StreamHop]bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	streamHops := maps.Clone(self.hops)
	return streamHops
}

func (self *StreamHopAccumulator) StreamIds() map[server.Id]bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	streamIds := map[server.Id]bool{}
	for hop, _ := range self.hops {
		streamIds[hop.StreamId()] = true
	}
	return streamIds
}
