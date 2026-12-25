package sidecarhost

// The push sender's keep script on the real test store (DESIGN 19.4), whose Go twin sidecar's own tests run. A real
// group's idle time is the node's, so this test waits for it.

import (
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
)

// A pending entry its consumer keeps is no other's to claim until it idles anew, and one that another consumer claimed
// stays that one's.
func TestWakeKeepScriptKeepsItsConsumersAloneOnTheTestStore(t *testing.T) {
	redisTestEnv().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		adapter := NewRedis(nil)
		key, group := fmt.Sprintf("{sidecarhost_test_%s}wakeq", server.NewId()), "wake"
		if _, err := adapter.RunScript(ctx, pushservice.WakeGroupCreateScript, []string{key}, []string{group}); err != nil {
			tb.Fatal(err)
		}
		defer adapter.Delete(ctx, []string{key})
		entryId, err := adapter.StreamAdd(ctx, key, 16, map[string][]byte{"f": []byte("v")})
		if err != nil {
			tb.Fatal(err)
		}
		if entries, err := adapter.StreamGroupRead(ctx, key, group, "one", 1, time.Second); err != nil || len(entries) != 1 {
			tb.Fatalf("read %d entries: %v", len(entries), err)
		}
		keep := func(consumer string, entryIds ...string) int64 {
			reply, err := adapter.RunScript(ctx, pushservice.WakeKeepScript, []string{key}, append([]string{group, consumer}, entryIds...))
			if err != nil {
				tb.Fatal(err)
			}
			return reply.Integer
		}
		claim := func(minIdle time.Duration) int {
			entries, _, err := adapter.StreamGroupClaim(ctx, key, group, "two", minIdle, "", 16)
			if err != nil {
				tb.Fatal(err)
			}
			return len(entries)
		}
		const idle = 2 * time.Second
		time.Sleep(idle)
		if kept := keep("two", entryId); kept != 0 {
			tb.Errorf("two kept %d of one's", kept)
		}
		// an id the stream never held is none of one's
		if kept := keep("one", entryId, "1-1"); kept != 1 {
			tb.Errorf("one kept %d of its entries", kept)
		}
		kept := time.Now()
		var rows []redis.XPendingExt
		server.Redis(ctx, func(client server.RedisClient) {
			var err error
			rows, err = client.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: key, Group: group, Start: "-", End: "+", Count: 16}).Result()
			server.Raise(err)
		})
		// the node's own count, whatever this host took to ask
		if since := time.Since(kept); len(rows) != 1 || rows[0].Consumer != "one" || since+idle/2 < rows[0].Idle {
			tb.Errorf("%v after its keep the entry is %+v", since, rows)
		}
		time.Sleep(idle)
		if claimed := claim(idle / 2); claimed != 1 {
			tb.Errorf("an entry that idled wasn't claimed")
		}
		if kept := keep("one", entryId); kept != 0 {
			tb.Errorf("one took back what two claimed")
		}
		if _, err := adapter.RunScript(ctx, pushservice.WakeKeepScript, []string{key}, []string{group, "one"}); err == nil {
			tb.Errorf("a call that names no entry was taken")
		}
	})
}
