package model

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The speed tests of a client that have no result, over all of its connections
// and connect processes. Each test counts just before its connection's writer
// takes it, so one that its connection does not outlive counts, and so does
// one that never went out. A finished test forgets the count. The first count
// starts the window, and later ones do not extend it, so a client that goes on
// without a result is tried again after it.

func clientUnfinishedSpeedTestKey(clientId server.Id) string {
	return "speed_test_unfinished_" + clientId.String()
}

// AddClientUnfinishedSpeedTest counts one more speed test for the client and
// returns the count in its window, this one included. Best-effort: 0 when
// redis failed. It is sent once, never again after a lost answer, which would
// count one test twice.
func AddClientUnfinishedSpeedTest(ctx context.Context, clientId server.Id, window time.Duration) (count int64) {
	server.HandleError(func() {
		server.RedisDoOnce(ctx, func(r server.RedisClient) {
			key := clientUnfinishedSpeedTestKey(clientId)
			var incr *redis.IntCmd
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				// creates the key with its window, which the increment keeps
				pipe.SetNX(ctx, key, 0, window)
				incr = pipe.Incr(ctx, key)
				return nil
			})
			server.Raise(err)
			count = incr.Val()
		})
	})
	return
}

// ClearClientUnfinishedSpeedTests forgets the client's count: a test finished.
// Best-effort: after a redis error the count ends with its window.
func ClearClientUnfinishedSpeedTests(ctx context.Context, clientId server.Id) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, clientUnfinishedSpeedTestKey(clientId)).Err())
		})
	})
}
