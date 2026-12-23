package model

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One process of a test that runs several against one table: its own settings,
// so its spaces are its own, and the window keys it holds, which run puts in
// the package's holder while the process runs.
type testVerifyEgressProcess struct {
	name     string
	settings *VerifySettings
	held     map[string]*verifyEgressWindowKey
}

func newTestVerifyEgressProcess(name string) *testVerifyEgressProcess {
	return &testVerifyEgressProcess{
		name:     name,
		settings: testVerifyEgressEpochSettings(),
		held:     map[string]*verifyEgressWindowKey{},
	}
}

// run runs f as the process.
func (self *testVerifyEgressProcess) run(f func()) {
	verifyEgressWindowKeys.lock.Lock()
	outer := verifyEgressWindowKeys.byWindow
	verifyEgressWindowKeys.byWindow = self.held
	verifyEgressWindowKeys.lock.Unlock()
	defer func() {
		verifyEgressWindowKeys.lock.Lock()
		self.held = verifyEgressWindowKeys.byWindow
		verifyEgressWindowKeys.byWindow = outer
		verifyEgressWindowKeys.lock.Unlock()
	}()
	f()
}

// hash is what the process hashes the window in effect under at now: the key
// a hop's pin loads for the window, and the key its egress feeds write under.
func (self *testVerifyEgressProcess) hash(ctx context.Context, window string, now time.Time) (pinKey []byte, feedKey []byte) {
	self.run(func() {
		pinKey = loadVerifyEgressWindowKey(ctx, window, true, verifyHeadHashLifetime(ctx, window, self.settings), now).key
		feedKey = verifyEgressSpacesAt(ctx, self.settings, now).write[0].EgressHashKey
	})
	return
}

func testVerifyEgressStoredKey(ctx context.Context, window string) (key []byte, rows int) {
	server.Db(ctx, func(conn server.PgConn) {
		key, rows = nil, 0
		result, err := conn.Query(
			ctx,
			`SELECT egress_key FROM verify_egress_epoch_key WHERE key_window = $1`,
			window,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&key))
				rows += 1
			}
		})
	})
	return
}

// The table is UNLOGGED, so a crash or an immediate shutdown of the primary, or
// a failover, empties it while every process still holds its keys. Two
// processes hold a window's key when the table loses its rows, and a process
// started after the loss draws a key of its own for the window before either
// of them looks at the table again. Within two check intervals of the loss,
// every process hashes the window under one key, the one the table holds, and
// it is the key the window started with, under which every pin and index
// entry before the loss was made. A process started after that takes it too.
func TestVerifyEgressWindowKeysConvergeAfterTheTableLosesItsRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testVerifyEgressSetEpoch(ctx, 40)
		defer Testing_ClearVerifyEgressKeyCaches()
		const window = "e40"
		// a check of the keys a process holds is due every
		// verifyEgressSpacesRefresh: the first check after the loss stores
		// the window's key again, and each process's next takes it
		bound := 2 * verifyEgressSpacesRefresh

		a := newTestVerifyEgressProcess("a")
		b := newTestVerifyEgressProcess("b")
		t0 := server.NowUtc()
		original, _ := a.hash(ctx, window, t0)
		if bKey, _ := b.hash(ctx, window, t0); !bytes.Equal(bKey, original) {
			t.Fatal("two processes hold different keys for one window")
		}

		// both hash just before the loss, so their next checks are as far
		// off as they can be
		loss := t0.Add(time.Minute)
		a.hash(ctx, window, loss.Add(-time.Millisecond))
		b.hash(ctx, window, loss.Add(-time.Millisecond))
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM verify_egress_epoch_key`))
		})

		// a process started after the loss finds the table empty and draws a
		// key of its own
		c := newTestVerifyEgressProcess("c")
		if cKey, _ := c.hash(ctx, window, loss); bytes.Equal(cKey, original) {
			t.Fatal("the process started after the loss found the lost key")
		}

		// every process hashes once a second, the newest first
		for elapsed := time.Second; elapsed <= bound; elapsed += time.Second {
			now := loss.Add(elapsed)
			for _, process := range []*testVerifyEgressProcess{c, a, b} {
				process.hash(ctx, window, now)
			}
		}
		end := loss.Add(bound)
		for _, process := range []*testVerifyEgressProcess{c, a, b} {
			pinKey, feedKey := process.hash(ctx, window, end)
			if !bytes.Equal(pinKey, original) || !bytes.Equal(feedKey, original) {
				t.Fatalf(
					"%s after the table lost its rows, process %s hashes %s under another key than the window started with (pin %t, feed %t)",
					bound, process.name, window, bytes.Equal(pinKey, original), bytes.Equal(feedKey, original),
				)
			}
		}
		if stored, rows := testVerifyEgressStoredKey(ctx, window); rows != 1 || !bytes.Equal(stored, original) {
			t.Fatalf("the table holds %d keys for %s, and not the window's first key", rows, window)
		}

		d := newTestVerifyEgressProcess("d")
		if pinKey, feedKey := d.hash(ctx, window, end); !bytes.Equal(pinKey, original) || !bytes.Equal(feedKey, original) {
			t.Fatalf("a process started %s after the loss hashes %s under another key", bound, window)
		}
	})
}
