package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A client's unfinished speed tests count up within a window that the first
// one starts, and a finished test forgets them.
func TestClientUnfinishedSpeedTests(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId, otherClientId := server.NewId(), server.NewId()

		for i := range int64(3) {
			connect.AssertEqual(t, i+1, AddClientUnfinishedSpeedTest(ctx, clientId, time.Hour))
		}
		connect.AssertEqual(t, int64(1), AddClientUnfinishedSpeedTest(ctx, otherClientId, time.Hour))

		ClearClientUnfinishedSpeedTests(ctx, clientId)
		connect.AssertEqual(t, int64(1), AddClientUnfinishedSpeedTest(ctx, clientId, time.Hour))
		connect.AssertEqual(t, int64(2), AddClientUnfinishedSpeedTest(ctx, otherClientId, time.Hour))
		// a client without a count
		ClearClientUnfinishedSpeedTests(ctx, server.NewId())

		// later counts leave the window's end where the first one set it
		windowClientId := server.NewId()
		window := time.Hour
		connect.AssertEqual(t, int64(1), AddClientUnfinishedSpeedTest(ctx, windowClientId, window))
		remaining := func() (ttl time.Duration) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				ttl, err = r.PTTL(ctx, clientUnfinishedSpeedTestKey(windowClientId)).Result()
				server.Raise(err)
			})
			return
		}
		first := remaining()
		connect.AssertEqual(t, true, 0 < first && first <= window)
		connect.AssertEqual(t, int64(2), AddClientUnfinishedSpeedTest(ctx, windowClientId, 2*window))
		connect.AssertEqual(t, true, remaining() <= first)
	})
}
