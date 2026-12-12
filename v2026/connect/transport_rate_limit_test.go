package connect

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Round trip of the connection rate limit counters through the real
// Admit/disconnect paths: under the limits connections are admitted, over the
// burst and total limits they are refused at once with the wait until the
// refused budget frees, and both counters carry ttls. A refused connection
// gives back both its places, and an admitted one only its place in the total,
// whose counter the release of the address's last connection deletes.
// Pins the per-ip key formats (`{connect_<ipHashHex>}burst_<window>` and
// `{connect_<ipHashHex>}total_<handlerId>`, sharing one per-ip hash tag so
// the connect tx pipeline stays single-slot). The test redis is standalone,
// not a cluster, so this proves functional equivalence of the per-ip-tag
// keys, not slot placement.
func TestConnectionRateLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		settings := DefaultConnectionRateLimitSettings()
		settings.BurstConnectionCount = 2
		settings.MaxTotalConnectionCount = 3
		settings.TotalConnectionRetryAfter = 7 * time.Second
		settings.TotalConnectionRetryAfterJitter = 0

		// keep clear of a burst window roll so the burst counts below stay in
		// one window
		windowSeconds := int64(settings.BurstDuration / time.Second)
		for {
			nowUnix := server.NowUtc().Unix()
			if 5 <= windowSeconds-nowUnix%windowSeconds {
				break
			}
			select {
			case <-time.After(1 * time.Second):
			}
		}
		window := server.NowUtc().Unix() / windowSeconds
		windowEnd := time.Unix((window+1)*windowSeconds, 0)
		windowComputedAt := server.NowUtc()

		handlerId := server.NewId()
		clientIp := "203.0.113.7"
		clientAddress := fmt.Sprintf("%s:40000", clientIp)

		clientIpHash := server.ClientIpHashForAddr(netip.MustParseAddr(clientIp))
		clientIpHashHex := hex.EncodeToString(clientIpHash[:])
		burstKey := fmt.Sprintf("{connect_%s}burst_%d", clientIpHashHex, window)
		totalKey := fmt.Sprintf("{connect_%s}total_%s", clientIpHashHex, handlerId)

		newRateLimit := func() *ConnectionRateLimit {
			rateLimit, err := NewConnectionRateLimit(ctx, clientAddress, handlerId, settings)
			connect.AssertEqual(t, nil, err)
			return rateLimit
		}
		counts := func() (burstCount int64, totalCount int64) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				burstCount, err = r.Get(ctx, burstKey).Int64()
				connect.AssertEqual(t, nil, err)
				totalCount, err = r.Get(ctx, totalKey).Int64()
				connect.AssertEqual(t, nil, err)
			})
			return
		}

		// under both limits
		disconnects := []func(){}
		for range 2 {
			err, disconnect := newRateLimit().Admit()
			connect.AssertEqual(t, nil, err)
			disconnects = append(disconnects, disconnect)
		}

		// the third connection exceeds the burst limit (but not the total), and
		// is asked to wait for the end of its window
		err, disconnect := newRateLimit().Admit()
		var limitErr *server.ConnectionRateLimitError
		connect.AssertEqual(t, true, errors.As(err, &limitErr))
		connect.AssertEqual(t, "Burst connection count exceeded.", limitErr.Error())
		connect.AssertEqual(t, server.ConnectionRateLimitBurst, limitErr.Limit)
		if retryAfter := time.Until(windowEnd); limitErr.RetryAfter < retryAfter-time.Second || retryAfter+time.Second < limitErr.RetryAfter {
			t.Fatalf("burst retry after %s, want the window's end in %s", limitErr.RetryAfter, retryAfter)
		}
		// counted until its disconnect, which gives back both places
		burstCount, totalCount := counts()
		connect.AssertEqual(t, int64(3), burstCount)
		connect.AssertEqual(t, int64(3), totalCount)
		disconnect()
		burstCount, totalCount = counts()
		connect.AssertEqual(t, int64(2), burstCount)
		connect.AssertEqual(t, int64(2), totalCount)

		// with a larger burst one more is admitted, and a fourth exceeds both
		// limits, the total named and the later wait asked for
		settings.BurstConnectionCount = 3
		err, disconnect = newRateLimit().Admit()
		connect.AssertEqual(t, nil, err)
		disconnects = append(disconnects, disconnect)
		err, disconnect = newRateLimit().Admit()
		connect.AssertEqual(t, true, errors.As(err, &limitErr))
		connect.AssertEqual(t, "Total connection count exceeded.", limitErr.Error())
		connect.AssertEqual(t, server.ConnectionRateLimitTotal, limitErr.Limit)
		connect.AssertEqual(t, true, settings.TotalConnectionRetryAfter <= limitErr.RetryAfter)
		disconnect()

		// the counters live under the new per-ip keys and carry ttls
		burstCount, totalCount = counts()
		connect.AssertEqual(t, int64(3), burstCount)
		connect.AssertEqual(t, int64(3), totalCount)
		server.Redis(ctx, func(r server.RedisClient) {
			// the burst counter expires at the end of the minute it counts,
			// never a whole window past its last admission (owner, 2026-12-10)
			burstTtl := r.PTTL(ctx, burstKey).Val()
			connect.AssertEqual(t, true, 0 < burstTtl && burstTtl <= settings.BurstDuration)
			connect.AssertEqual(t, true, burstTtl <= windowEnd.Sub(windowComputedAt)+time.Second)
			totalTtl := r.TTL(ctx, totalKey).Val()
			connect.AssertEqual(t, true, 0 < totalTtl && totalTtl <= settings.TotalExpiration)
		})

		// an admitted connection's disconnect gives back its place in the total,
		// and its place in the burst stays spent. While a connection is counted
		// the total keeps its ttl, and the release of the last one deletes it:
		// the address hash in its name is kept only while the address has a
		// connection (owner, 2026-12-10)
		for _, disconnect := range disconnects[:len(disconnects)-1] {
			disconnect()
		}
		burstCount, totalCount = counts()
		connect.AssertEqual(t, int64(3), burstCount)
		connect.AssertEqual(t, int64(1), totalCount)
		server.Redis(ctx, func(r server.RedisClient) {
			totalTtl := r.TTL(ctx, totalKey).Val()
			connect.AssertEqual(t, true, 0 < totalTtl && totalTtl <= settings.TotalExpiration)
		})
		disconnects[len(disconnects)-1]()
		server.Redis(ctx, func(r server.RedisClient) {
			connect.AssertEqual(t, int64(0), r.Exists(ctx, totalKey).Val())
		})
		connect.AssertEqual(t, 24*time.Hour, DefaultConnectionRateLimitSettings().TotalExpiration)
		connect.AssertEqual(t, 60*time.Second, DefaultConnectionRateLimitSettings().BurstDuration)

		// a disconnect whose decr recreates an expired total key leaves no
		// key behind
		settings.BurstConnectionCount = 100
		err, disconnect = newRateLimit().Admit()
		connect.AssertEqual(t, nil, err)
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, totalKey)
		})
		disconnect()
		server.Redis(ctx, func(r server.RedisClient) {
			connect.AssertEqual(t, int64(0), r.Exists(ctx, totalKey).Val())
		})

		// a refusal's disconnect whose decr recreates an expired burst key gives
		// it a ttl, no longer than the rest of its window
		settings.BurstConnectionCount = 0
		err, disconnect = newRateLimit().Admit()
		connect.AssertEqual(t, true, errors.As(err, &limitErr))
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, burstKey)
		})
		disconnect()
		server.Redis(ctx, func(r server.RedisClient) {
			burstCount, err := r.Get(ctx, burstKey).Int64()
			connect.AssertEqual(t, nil, err)
			connect.AssertEqual(t, int64(-1), burstCount)
			burstTtl := r.TTL(ctx, burstKey).Val()
			connect.AssertEqual(t, true, 0 < burstTtl && burstTtl <= settings.BurstDuration)
			connect.AssertEqual(t, true, burstTtl <= time.Until(windowEnd)+time.Second)
		})
	})
}
