package model

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Settings with the static key and the per-epoch keys from epoch 10, on the
// cohort's test deployment, whose mirror names the epoch.
func testVerifyEgressEpochSettings() *VerifySettings {
	settings := DefaultVerifySettings()
	settings.EgressHashKey = bytes.Repeat([]byte{7}, 32)
	settings.EgressHashKeyId = "test-v1"
	from := uint64(10)
	settings.EgressEpochKeysFromEpoch = &from
	settings.EgressEpochKeySchemeId = "test-epoch-v1"
	settings.CohortDeploymentKey = testVerifyCohortDeployment
	return settings
}

func testVerifyEgressSetEpoch(ctx context.Context, epoch uint64) {
	SetStEpochSummaryCache(ctx, testVerifyCohortDeployment, &StEpochSummary{Epoch: epoch}, time.Hour)
	Testing_ClearVerifyEgressKeyCaches()
}

// Moves a window key's start, as if its window began then.
func testVerifyEgressMoveWindowStart(ctx context.Context, window string, start time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`UPDATE verify_egress_epoch_key SET start_time = $2 WHERE key_window = $1`,
			window,
			start.UTC(),
		))
	})
	Testing_ClearVerifyEgressKeyCaches()
}

// The windows of spaces: "" is the static key.
func testVerifyEgressSpaceWindows(spaces verifyEgressSpaces) (read string, write []string) {
	for _, space := range spaces.write {
		write = append(write, space.egressWindow)
	}
	return spaces.read.egressWindow, write
}

func testVerifyEgressRequireSpaces(t testing.TB, spaces verifyEgressSpaces, read string, write ...string) {
	t.Helper()
	gotRead, gotWrite := testVerifyEgressSpaceWindows(spaces)
	if gotRead != read || strings.Join(gotWrite, ",") != strings.Join(write, ",") {
		t.Fatalf("spaces read %q write %q, want read %q write %q", gotRead, gotWrite, read, write)
	}
}

// A window's field names its window and reads back as it was written; the
// static key's field is the v4 field it always was. A space reads only its
// own fields.
func TestVerifyEgressWindowFieldsNameTheirWindow(t *testing.T) {
	settings := testVerifyEgressEpochSettings()
	window := settings.forEgressWindow("e12", bytes.Repeat([]byte{9}, 32))
	for _, ip := range []netip.Addr{netip.MustParseAddr("192.0.2.40"), netip.MustParseAddr("2001:db8:40::1")} {
		staticField, staticParsed := verifyClientEgressField(ip, settings)
		windowField, windowParsed := verifyClientEgressField(ip, window)
		if strings.Contains(staticField, verifyEgressWindowSeparator) || staticParsed.window != "" {
			t.Fatalf("the static field %q names a window", staticField)
		}
		if !strings.HasPrefix(windowField, "e12"+verifyEgressWindowSeparator) || windowParsed.window != "e12" {
			t.Fatalf("the window field %q does not name e12", windowField)
		}
		if parseVerifyClientEgressField(windowField) != windowParsed || parseVerifyClientEgressField(staticField) != staticParsed {
			t.Fatalf("a field does not read back: %q, %q", windowField, staticField)
		}
		if windowParsed.address == staticParsed.address || windowParsed.network == staticParsed.network {
			t.Fatal("the window's key made the static key's hashes")
		}
		if VerifyEgressIpHashWithSettings(ip, window) == VerifyEgressIpHashWithSettings(ip, settings) {
			t.Fatal("the window's key made the static key's prefix hash")
		}
	}
	// a copy keyed for a window shares no key with the settings
	if bytes.Equal(settings.EgressHashKey, window.EgressHashKey) || settings.egressWindow != "" {
		t.Fatal("the window copy changed the settings")
	}

	versions := []map[string]string{
		{"a_4": "v4"},
		{"b": "v2"},
		{"e12|c_4": "e12", "e13|d_4": "e13"},
	}
	if fields := verifySpaceEgressFields(nil, versions); len(fields) != 1 || fields["a_4"] != "v4" {
		t.Fatalf("the static space read %v", fields)
	}
	if fields := verifySpaceEgressFields(window, versions); len(fields) != 1 || fields["e12|c_4"] != "e12" {
		t.Fatalf("window e12 read %v", fields)
	}
	if verifyClientEgressSpaceKey(server.Id{}, window) != verifyClientEgressWindowKey(server.Id{}) ||
		verifyClientEgressSpaceKey(server.Id{}, settings) != verifyClientEgressKey(server.Id{}) {
		t.Fatal("a space's fields are in the wrong reverse index")
	}
}

// An epoch window is keyed from the switch epoch on; with no switch, none is.
// Once the scheme is configured and the static key deleted, nothing may hash
// under it, and nothing falls back to the address pepper.
func TestVerifyEgressSwitchAndDeletedStaticKey(t *testing.T) {
	ctx := context.Background()
	settings := testVerifyEgressEpochSettings()
	for window, keyed := range map[string]bool{"e9": false, "e10": true, "e11": true} {
		if verifyEgressWindowKeyed(ctx, window, settings, time.Now()) != keyed {
			t.Fatalf("%s keyed is not %t", window, keyed)
		}
	}
	unswitched := DefaultVerifySettings()
	if verifyEgressWindowKeyed(ctx, "e99", unswitched, time.Now()) || !unswitched.egressStaticKeyUsable() {
		t.Fatal("settings without a switch keyed a window, or refused the pepper fallback")
	}

	deleted := testVerifyEgressEpochSettings()
	deleted.EgressHashKey = nil
	if deleted.egressStaticKeyUsable() {
		t.Fatal("a deleted static key is usable")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a deleted static key hashed")
		}
	}()
	deleted.requireEgressStaticKey()
}

// Every process gets one key per window, 32 bytes, from a table no WAL record
// or base backup carries.
func TestVerifyEgressEpochKeyIsOnePerWindowAndUnlogged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_ClearVerifyEgressKeyCaches()
		defer Testing_ClearVerifyEgressKeyCaches()

		var persistence string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT relpersistence::text FROM pg_class WHERE relname = 'verify_egress_epoch_key'`,
			).Scan(&persistence))
		})
		if persistence != "u" {
			t.Fatalf("verify_egress_epoch_key persistence %q, want unlogged", persistence)
		}

		now := server.NowUtc()
		keys := make([][]byte, 8)
		var wait sync.WaitGroup
		for i := range keys {
			wait.Add(1)
			go func() {
				defer wait.Done()
				if i%2 == 0 {
					Testing_ClearVerifyEgressKeyCaches()
				}
				keys[i] = loadVerifyEgressWindowKey(ctx, "e20", true, time.Hour, now).key
			}()
		}
		wait.Wait()
		for _, key := range keys {
			if len(key) != 32 || !bytes.Equal(key, keys[0]) {
				t.Fatalf("callers got different keys for one window")
			}
		}
		Testing_ClearVerifyEgressKeyCaches()
		stored := loadVerifyEgressWindowKey(ctx, "e20", false, time.Hour, now)
		if stored == nil || !bytes.Equal(stored.key, keys[0]) {
			t.Fatal("the stored key is not the one the callers got")
		}
		other := loadVerifyEgressWindowKey(ctx, "e21", true, time.Hour, now)
		if bytes.Equal(other.key, keys[0]) {
			t.Fatal("two windows share a key")
		}
	})
}

// A key is deleted after its window and grace, and the process forgets it.
func TestVerifyEgressEpochKeysAreSweptAfterTheirWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_ClearVerifyEgressKeyCaches()
		defer Testing_ClearVerifyEgressKeyCaches()

		now := server.NowUtc()
		loadVerifyEgressWindowKey(ctx, "e30", true, time.Hour, now)
		loadVerifyEgressWindowKey(ctx, "e31", true, 3*time.Hour, now)
		if deleted := SweepVerifyEgressEpochKeys(ctx, now.Add(30*time.Minute)); deleted != 0 {
			t.Fatalf("swept %d live keys", deleted)
		}
		later := now.Add(2 * time.Hour)
		if deleted := SweepVerifyEgressEpochKeys(ctx, later); deleted != 1 {
			t.Fatalf("swept %d keys, want e30 alone", deleted)
		}
		if loadVerifyEgressWindowKey(ctx, "e30", false, time.Hour, later) != nil {
			t.Fatal("e30's key survived its sweep")
		}
		if loadVerifyEgressWindowKey(ctx, "e31", false, time.Hour, later) == nil {
			t.Fatal("e31's key was swept before its expiry")
		}
	})
}

// Before the switch every space is the static key's. At the switch the static
// index is the window before: readers stay on it, and writers feed both, until
// the first keyed window has been fed for EgressTtl. At each later boundary the
// previous window plays that part.
func TestVerifyEgressSpacesAcrossTheSwitchAndABoundary(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearVerifyEgressKeyCaches()
		settings := testVerifyEgressEpochSettings()
		t0 := server.NowUtc()

		testVerifyEgressSetEpoch(ctx, 9)
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesAt(ctx, settings, t0), "", "")
		if VerifyEgressHashSchemeIdNow(ctx, settings) != "" {
			t.Fatal("the scheme is published before the switch")
		}

		testVerifyEgressSetEpoch(ctx, 10)
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesAt(ctx, settings, t0), "", "e10", "")
		Testing_ClearVerifyEgressKeyCaches()
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesAt(ctx, settings, t0.Add(settings.EgressTtl+time.Second)), "e10", "e10")

		t1 := t0.Add(time.Hour)
		testVerifyEgressSetEpoch(ctx, 11)
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesAt(ctx, settings, t1), "e10", "e11", "e10")
		Testing_ClearVerifyEgressKeyCaches()
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesAt(ctx, settings, t1.Add(settings.EgressTtl+time.Second)), "e11", "e11")

		e10, ok := VerifyEgressSettingsForWindow(ctx, settings, "e10", false)
		if !ok || e10.egressWindow != "e10" || bytes.Equal(e10.EgressHashKey, settings.EgressHashKey) {
			t.Fatal("e10's settings are not keyed with its own key")
		}
		if e9, ok := VerifyEgressSettingsForWindow(ctx, settings, "e9", false); !ok || e9 != settings {
			t.Fatal("e9 is not the static key's")
		}
		// a keyed epoch whose key is gone serves one caller with a fresh key
		gone1 := VerifyEgressSettingsForEpoch(ctx, settings, 99)
		gone2 := VerifyEgressSettingsForEpoch(ctx, settings, 99)
		if gone1.egressWindow != "e99" || len(gone1.EgressHashKey) != 32 || bytes.Equal(gone1.EgressHashKey, gone2.EgressHashKey) {
			t.Fatal("a gone key did not give each caller a fresh key")
		}
		if _, ok := VerifyEgressSettingsForWindow(ctx, settings, "e99", false); ok {
			t.Fatal("a fresh key was stored")
		}
	})
}

// The egress index keeps every address attributable, and every address that
// several providers share ambiguous, across the switch and a boundary. A clear
// in the overlap withdraws both windows' leases, and reaping removes a
// window's fields.
func TestVerifyEgressIndexAcrossTheSwitchAndABoundary(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearVerifyEgressKeyCaches()
		settings := testVerifyEgressEpochSettings()
		a, b, c := server.NewId(), server.NewId(), server.NewId()
		aConnection, bConnection, cConnection := server.NewId(), server.NewId(), server.NewId()
		x := netip.MustParseAddr("192.0.2.50")
		y := netip.MustParseAddr("192.0.2.51")
		for _, clientId := range []server.Id{a, b, c} {
			testVerifySetProvideModes(ctx, clientId)
		}
		feed := func() {
			FeedVerifyConnectionEgress(ctx, a, aConnection, x, settings)
			FeedVerifyConnectionEgress(ctx, b, bConnection, y, settings)
			FeedVerifyConnectionEgress(ctx, c, cConnection, y, settings)
		}
		requireResolved := func(phase string) {
			t.Helper()
			if got := ResolveVerifyEgress(ctx, x, settings); got == nil || *got != a {
				t.Fatalf("%s: x resolved to %v, want %s", phase, got, a)
			}
			if got := ResolveVerifyEgress(ctx, y, settings); got != nil {
				t.Fatalf("%s: the shared y resolved to %s", phase, *got)
			}
			if !testVerifyEligible(ctx, a) {
				t.Fatalf("%s: a is not eligible", phase)
			}
		}
		windowFields := func(clientId server.Id) (fields map[string]string) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				fields, err = r.HGetAll(ctx, verifyClientEgressWindowKey(clientId)).Result()
				server.Raise(err)
			})
			return
		}

		// before the switch: the static key's v4 index alone
		testVerifyEgressSetEpoch(ctx, 9)
		feed()
		requireResolved("before the switch")
		if 0 < len(windowFields(a)) {
			t.Fatal("a window was fed before the switch")
		}

		// the switch, in its overlap: readers stay on the static index
		testVerifyEgressSetEpoch(ctx, 10)
		feed()
		requireResolved("the switch's overlap")
		if len(windowFields(a)) != 1 {
			t.Fatal("e10 was not fed in the switch's overlap")
		}
		// after it: e10 holds every address and the ambiguity
		testVerifyEgressMoveWindowStart(ctx, "e10", server.NowUtc().Add(-settings.EgressTtl-time.Second))
		requireResolved("e10")
		if VerifyEgressHashSchemeIdNow(ctx, settings) != "test-epoch-v1" {
			t.Fatal("the scheme is not published after the switch")
		}

		// a boundary, in its overlap: e11 is fed while e10 is read; only b
		// has fed e11 so far, and y stays ambiguous
		testVerifyEgressSetEpoch(ctx, 11)
		FeedVerifyConnectionEgress(ctx, b, bConnection, y, settings)
		requireResolved("e11's overlap, b alone in e11")
		feed()
		// a clear in the overlap withdraws both windows' leases of a
		ClearVerifyConnectionEgress(ctx, a, aConnection, x, settings)
		if got := ResolveVerifyEgress(ctx, x, settings); got != nil {
			t.Fatalf("the cleared x resolved to %s in the overlap", *got)
		}
		FeedVerifyConnectionEgress(ctx, a, aConnection, x, settings)
		testVerifyEgressMoveWindowStart(ctx, "e11", server.NowUtc().Add(-settings.EgressTtl-time.Second))
		requireResolved("e11")
		for field := range windowFields(a) {
			if parsed := parseVerifyClientEgressField(field); parsed.window != "e10" && parsed.window != "e11" {
				t.Fatalf("a's field %q names no fed window", field)
			}
		}

		RemoveVerifyEgressForClient(ctx, b)
		if 0 < len(windowFields(b)) {
			t.Fatal("reaping left b's window fields")
		}
	})
}

// A trail's hop pins under the window the trail was seeded in, with that
// window's key, after the boundary too.
func TestVerifyEgressPinUsesTheTrailsWindowKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearVerifyEgressKeyCaches()
		settings := testVerifyEgressEpochSettings()
		source := netip.MustParseAddr("192.0.2.60")

		testVerifyEgressSetEpoch(ctx, 10)
		e10, _ := VerifyEgressSettingsForWindow(ctx, settings, "e10", true)
		testVerifyEgressSetEpoch(ctx, 11)
		e11, _ := VerifyEgressSettingsForWindow(ctx, settings, "e11", true)

		pinned := PinVerifyHopEgressIpHash(ctx, server.NewId(), source, "e10", false, settings)
		if pinned != VerifyEgressIpHashWithSettings(source, e10) {
			t.Fatal("the hop did not pin under its trail's window key")
		}
		if pinned == VerifyEgressIpHashWithSettings(source, e11) || pinned == VerifyEgressIpHashWithSettings(source, settings) {
			t.Fatal("the hop pinned under another key")
		}
		if VerifyEgressIpHashNow(ctx, source, settings) != VerifyEgressIpHashWithSettings(source, e11) {
			t.Fatal("the seed hop's hash is not under the window in effect")
		}
	})
}

// Without the switch every function computes as it did: the static key, the
// v4 index, no scheme.
func TestVerifyEgressWithoutTheSwitchIsTheStaticKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearVerifyEgressKeyCaches()
		settings := DefaultVerifySettings()
		settings.EgressHashKey = bytes.Repeat([]byte{8}, 32)
		settings.CohortDeploymentKey = testVerifyCohortDeployment
		testVerifyEgressSetEpoch(ctx, 50)
		testVerifyEgressRequireSpaces(t, verifyEgressSpacesNow(ctx, settings), "", "")
		if windowSettings, ok := VerifyEgressSettingsForWindow(ctx, settings, "e50", true); !ok || windowSettings != settings {
			t.Fatal("a window without the switch is not the static key's")
		}
		if VerifyEgressSettingsForEpoch(ctx, settings, 50) != settings || VerifyEgressHashSchemeIdNow(ctx, settings) != "" {
			t.Fatal("an epoch without the switch is not the static key's")
		}
		ip := netip.MustParseAddr("192.0.2.70")
		if VerifyEgressIpHashNow(ctx, ip, settings) != VerifyEgressIpHashWithSettings(ip, settings) {
			t.Fatal("the seed hop's hash changed without the switch")
		}
		clientId := server.NewId()
		testVerifySetProvideModes(ctx, clientId)
		FeedVerifyConnectionEgress(ctx, clientId, server.NewId(), ip, settings)
		server.Redis(ctx, func(r server.RedisClient) {
			if n, err := r.Exists(ctx, verifyClientEgressWindowKey(clientId)).Result(); err != nil || n != 0 {
				t.Fatalf("the v5 index was fed without the switch: %d %v", n, err)
			}
			if n, err := r.Exists(ctx, verifyClientEgressKey(clientId)).Result(); err != nil || n != 1 {
				t.Fatalf("the v4 index was not fed: %d %v", n, err)
			}
		})
		if got := ResolveVerifyEgress(ctx, ip, settings); got == nil || *got != clientId {
			t.Fatal("the static index did not resolve")
		}
		var rows int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM verify_egress_epoch_key`).Scan(&rows))
		})
		if rows != 0 {
			t.Fatalf("%d window keys exist without the switch", rows)
		}
	})
}

// With the table empty and no process holding a window's key, processes that
// need the key at once still store exactly one, and every one of them takes
// it; their later checks keep it.
func TestVerifyEgressWindowKeyFirstUseStoresOneKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_ClearVerifyEgressKeyCaches()
		defer Testing_ClearVerifyEgressKeyCaches()
		const window = "e41"
		now := server.NowUtc()

		holders := make([]*verifyEgressKeyHolder, 16)
		keys := make([][]byte, len(holders))
		raised := make([]any, len(holders))
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		for i := range holders {
			holders[i] = newVerifyEgressKeyHolder()
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				defer func() {
					raised[i] = recover()
				}()
				ready.Done()
				<-start
				keys[i] = holders[i].load(ctx, window, true, time.Hour, now).key
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()
		for i, key := range keys {
			if raised[i] != nil {
				t.Fatalf("a first use raised: %v", raised[i])
			}
			if len(key) != 32 || !bytes.Equal(key, keys[0]) {
				t.Fatal("processes that needed a window's key at once took different keys")
			}
		}
		if stored, rows := testVerifyEgressStoredKey(ctx, window); rows != 1 || !bytes.Equal(stored, keys[0]) {
			t.Fatalf("the table holds %d keys for %s, and not the one every process took", rows, window)
		}

		later := now.Add(verifyEgressKeyCheckInterval)
		for _, holder := range holders {
			if key := holder.load(ctx, window, true, time.Hour, later).key; !bytes.Equal(key, keys[0]) {
				t.Fatal("a check gave up the window's one key")
			}
		}
	})
}

// A check that cannot reach the table keeps the key held, and its caller gets
// the key; the next check, an interval later, reaches the table.
func TestVerifyEgressWindowKeyCheckThatFailsKeepsTheKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_ClearVerifyEgressKeyCaches()
		defer Testing_ClearVerifyEgressKeyCaches()
		const window = "e42"
		now := server.NowUtc()
		held := loadVerifyEgressWindowKey(ctx, window, true, time.Hour, now).key

		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM verify_egress_epoch_key`))
		})
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		due := now.Add(verifyEgressKeyCheckInterval)
		if key := loadVerifyEgressWindowKey(canceled, window, true, time.Hour, due).key; !bytes.Equal(key, held) {
			t.Fatal("a check that failed gave up the key held")
		}
		if _, rows := testVerifyEgressStoredKey(ctx, window); rows != 0 {
			t.Fatal("a check that failed stored a key")
		}

		next := due.Add(verifyEgressKeyCheckInterval)
		if key := loadVerifyEgressWindowKey(ctx, window, true, time.Hour, next).key; !bytes.Equal(key, held) {
			t.Fatal("the next check gave up the key held")
		}
		if stored, rows := testVerifyEgressStoredKey(ctx, window); rows != 1 || !bytes.Equal(stored, held) {
			t.Fatal("the next check did not store the key held again")
		}
	})
}

// A key the table lost is stored again by the processes that hold it, the
// previous window's too, so a boundary's overlap still reads it. A key gone
// within verifyEgressKeyRestoreMargin of its expiry was deleted by the sweep,
// and is never stored again.
func TestVerifyEgressHeldKeysAreStoredAgainUntilTheirExpiry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_ClearVerifyEgressKeyCaches()
		defer Testing_ClearVerifyEgressKeyCaches()
		now := server.NowUtc()
		e43 := loadVerifyEgressWindowKey(ctx, "e43", true, time.Hour, now).key
		// e44 started after e43, and expires within the margin of the check
		loadVerifyEgressWindowKey(ctx, "e44", true, verifyEgressKeyRestoreMargin/2, now.Add(time.Millisecond))

		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM verify_egress_epoch_key`))
		})
		// both keys are due
		due := now.Add(time.Millisecond + verifyEgressKeyCheckInterval)
		previous := loadPreviousVerifyEgressWindowKey(ctx, "e45", due, due)
		if previous == nil || previous.window != "e43" || !bytes.Equal(previous.key, e43) {
			t.Fatal("the previous window's key the table lost is not back")
		}
		if _, rows := testVerifyEgressStoredKey(ctx, "e44"); rows != 0 {
			t.Fatal("a key gone at its expiry was stored again")
		}
		if loadVerifyEgressWindowKey(ctx, "e44", false, time.Hour, due) != nil {
			t.Fatal("a key gone at its expiry is still held")
		}
	})
}
