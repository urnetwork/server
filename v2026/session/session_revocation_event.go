// The session revocation event. An admitted transport's authority can end
// only by a revocation, so only a revocation rechecks the network's leases at
// once: its key, {ns_<network>}rid, is incremented after every revocation
// record of the network refuses the revoked sessions, and its keyspace event
// rechecks every lease of the network on every connect process
// (connect/key_event_subscriber.go). The inventory revision (eid) still
// changes on every session created, revoked or expired, for the Sessions
// screen's hints, and rechecks nothing.
//
// Before 2026-11-18 the eid event rechecked the leases (S1 W8, S2 N2, N7):
// every new sign-in, code login, hosted proxy bootstrap or API-key client
// rechecked every connection of its network on every process, and a revoke's
// eid event came from its script, before the record tombstones it then wrote,
// so a recheck in between read the session's positive projection and renewed
// the lease.
package session

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

func SessionRevocationEventKey(networkId server.Id) string {
	return SessionKey(networkId, "rid")
}

// The key lives for its event, and then as the record that the network had a
// revocation within the ttl: a key-event subscriber that may have missed the
// event reads whether the key exists (ReadSessionRevocationEvents).
const SessionRevocationEventTtl = time.Hour

// INCR publishes the incrby event connect listens for. The ttl's expire event
// is one the key-event drains discard.
const sessionRevocationEventLua = `redis.call('INCR',KEYS[1]);redis.call('PEXPIRE',KEYS[1],ARGV[1]);return 1`

// The event write; a test stands in to observe its order.
var writeSessionRevocationEvent = func(ctx context.Context, networkId server.Id) error {
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		return r.Eval(ctx, sessionRevocationEventLua, []string{SessionRevocationEventKey(networkId)}, SessionRevocationEventTtl.Milliseconds()).Err()
	})
}

// Whether each network's revocation event key exists, in one pipelined round
// trip. Every revocation sets the key's ttl to SessionRevocationEventTtl after
// it increments the key, so a key that does not exist means no revocation of
// the network was announced within the ttl before the read: a connect process
// whose key-event subscription had a gap shorter than that rechecks the leases
// of the networks whose key exists, not every lease (connect
// key_event_resync.go). An error answers no network.
func ReadSessionRevocationEvents(ctx context.Context, networkIds []server.Id) ([]bool, error) {
	present := make([]bool, len(networkIds))
	if len(networkIds) == 0 {
		return present, nil
	}
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		pipe := r.Pipeline()
		counts := make([]*redis.IntCmd, len(networkIds))
		for i, networkId := range networkIds {
			counts[i] = pipe.Exists(ctx, SessionRevocationEventKey(networkId))
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for i, count := range counts {
			present[i] = 0 < count.Val()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return present, nil
}

// Rechecks the network's admitted transports once every revocation record of
// the network refuses the operation's targets. Best effort: a transport the
// event misses is rechecked by its lease within a minute.
func announceSessionRevocation(ctx context.Context, networkId server.Id) {
	ctx, cancel := context.WithTimeout(ctx, RevocationCheckBudget)
	defer cancel()
	_ = writeSessionRevocationEvent(ctx, networkId)
}
