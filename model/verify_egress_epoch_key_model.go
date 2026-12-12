package model

// The egress hash key per scoring window (keys-and-ledger.md §1.4; owner,
// 2026-12-12: "Per-epoch key, deleted"). From the switch epoch
// (VerifySettings.EgressEpochKeysFromEpoch) every egress hash of a scoring
// window is keyed with that window's own key: the egress index's address, /64
// and prefix hashes, a hop's pin, the SN Top board's pins, capture the flag's
// units. A window's key is 32 bytes of crypto/rand, drawn by the first process
// that needs it and shared through verify_egress_epoch_key, an UNLOGGED table:
// no WAL record carries a key, a base backup copies none, and the dumps leave
// the table's rows out. Its row is deleted after the window and
// verifyHeadHashGrace, about eight days after an epoch starts, and each
// process forgets the key then; after that no one can tell which address a
// hash of the window was made from. Before the switch, and without one, the
// static VerifySettings.EgressHashKey keys every window as before.
//
// A window is a copy of the settings keyed with the window's key and named by
// it (forEgressWindow), so every hash function computes as it always did. A
// window's egress index keeps its reverse fields in the client's v5 hash,
// each named `<window>|<v4 field>`, and its forward entries under the window's
// hashes, so two windows never mix. At a boundary from window W0 to W1, which
// starts at s1:
//   - writers feed and clear W1, and W0 too until s1 + EgressTtl;
//   - readers that decide attribution read W0 until s1 + EgressTtl, then W1.
// Every lease is refreshed within EgressRefreshInterval, which is under
// EgressTtl, so by then W1 holds every live address and every ambiguity: an
// address several providers share is never attributable to one of them. At the
// switch, W0 is the static key's v4 index.

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// verifyEgressWindowSeparator joins a window's name to a v4 field in the v5
// reverse index. Hex hashes, families and window names never contain it.
const verifyEgressWindowSeparator = "|"

// How long a process keeps the window and the spaces it computed before it
// reads the mirror again. A boundary reaches every process within it, which
// the overlap of EgressTtl absorbs.
const verifyEgressSpacesRefresh = 5 * time.Second

// How long a process trusts its read of whether any window key exists.
const verifyEgressAnyKeyRefresh = time.Minute

// One window's key, as its row holds it.
type verifyEgressWindowKey struct {
	window string
	key    []byte
	start  time.Time
	expire time.Time
}

// The keys this process holds, by window. Each is dropped at its expiry.
var verifyEgressWindowKeys = struct {
	lock     sync.Mutex
	byWindow map[string]*verifyEgressWindowKey
}{byWindow: map[string]*verifyEgressWindowKey{}}

// forEgressWindow is the settings keyed with window's key and named by it. The
// copy shares nothing it may change with self.
func (self *VerifySettings) forEgressWindow(window string, key []byte) *VerifySettings {
	copied := *self
	copied.EgressHashKey = append([]byte(nil), key...)
	copied.egressWindow = window
	return &copied
}

// EgressWindow is the scoring window these settings hash under, "" for the
// static key.
func (self *VerifySettings) EgressWindow() string {
	return self.egressWindow
}

// Whether the static key may still hash: it is configured, or no key is
// configured at all and the hash falls back to the address pepper, as before
// any key existed. Once the scheme is configured and the static key deleted
// (keys-and-ledger.md §1.6), nothing may hash under it.
func (self *VerifySettings) egressStaticKeyUsable() bool {
	return 0 < len(self.EgressHashKey) || self.EgressEpochKeysFromEpoch == nil
}

// The static settings, refused once their key is deleted.
func (self *VerifySettings) requireEgressStaticKey() *VerifySettings {
	if !self.egressStaticKeyUsable() {
		panic(fmt.Errorf("verify: the static egress hash key is deleted, and a window before the per-epoch keys needs it"))
	}
	return self
}

// Whether a window is keyed with its own key: an epoch window from the switch
// epoch on, and a clock window once the switch has happened, which an
// unexpired window key shows.
func verifyEgressWindowKeyed(ctx context.Context, window string, settings *VerifySettings, now time.Time) bool {
	if settings.EgressEpochKeysFromEpoch == nil {
		return false
	}
	if epoch, ok := strings.CutPrefix(window, "e"); ok {
		n, err := strconv.ParseUint(epoch, 10, 64)
		return err == nil && *settings.EgressEpochKeysFromEpoch <= n
	}
	return anyVerifyEgressWindowKey(ctx, now)
}

var verifyEgressAnyKey = struct {
	lock    sync.Mutex
	any     bool
	checked time.Time
}{}

func anyVerifyEgressWindowKey(ctx context.Context, now time.Time) bool {
	verifyEgressAnyKey.lock.Lock()
	if verifyEgressAnyKey.any && now.Sub(verifyEgressAnyKey.checked) < verifyEgressAnyKeyRefresh {
		verifyEgressAnyKey.lock.Unlock()
		return true
	}
	verifyEgressAnyKey.lock.Unlock()
	var exists bool
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM verify_egress_epoch_key WHERE $1 < expire_time)`,
			now.UTC(),
		).Scan(&exists))
	})
	verifyEgressAnyKey.lock.Lock()
	verifyEgressAnyKey.any, verifyEgressAnyKey.checked = exists, now
	verifyEgressAnyKey.lock.Unlock()
	return exists
}

// loadVerifyEgressWindowKey is a window's key. With create, a window without
// one gets one, which the first process to insert it decides for every
// process; a window that is still in use keeps its key at least a grace past
// now. Without create, a window without an unexpired key has none (nil).
func loadVerifyEgressWindowKey(ctx context.Context, window string, create bool, lifetime time.Duration, now time.Time) *verifyEgressWindowKey {
	verifyEgressWindowKeys.lock.Lock()
	cached := verifyEgressWindowKeys.byWindow[window]
	if cached != nil && !now.Before(cached.expire) {
		delete(verifyEgressWindowKeys.byWindow, window)
		cached = nil
	}
	verifyEgressWindowKeys.lock.Unlock()
	if cached != nil {
		return cached
	}

	var loaded *verifyEgressWindowKey
	server.Db(ctx, func(conn server.PgConn) {
		loaded = nil
		var result server.PgResult
		var err error
		if create {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				panic(err)
			}
			result, err = conn.Query(
				ctx,
				`
					INSERT INTO verify_egress_epoch_key (key_window, egress_key, start_time, expire_time)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT (key_window) DO UPDATE
					SET expire_time = GREATEST(verify_egress_epoch_key.expire_time, $5)
					RETURNING egress_key, start_time, expire_time
				`,
				window,
				key,
				now.UTC(),
				now.UTC().Add(lifetime),
				now.UTC().Add(verifyHeadHashGrace),
			)
		} else {
			result, err = conn.Query(
				ctx,
				`
					SELECT egress_key, start_time, expire_time
					FROM verify_egress_epoch_key
					WHERE key_window = $1 AND $2 < expire_time
				`,
				window,
				now.UTC(),
			)
		}
		server.WithPgResult(result, err, func() {
			if result.Next() {
				loaded = &verifyEgressWindowKey{window: window}
				server.Raise(result.Scan(&loaded.key, &loaded.start, &loaded.expire))
			}
		})
	})
	if loaded == nil {
		return nil
	}
	if len(loaded.key) != 32 {
		panic(fmt.Errorf("verify: window %s has a %d-byte egress key", window, len(loaded.key)))
	}
	loaded.start, loaded.expire = loaded.start.UTC(), loaded.expire.UTC()
	verifyEgressWindowKeys.lock.Lock()
	verifyEgressWindowKeys.byWindow[window] = loaded
	verifyEgressWindowKeys.lock.Unlock()
	return loaded
}

// The window whose key started last before start, if its key is unexpired.
func loadPreviousVerifyEgressWindowKey(ctx context.Context, start time.Time, now time.Time) *verifyEgressWindowKey {
	var previous *verifyEgressWindowKey
	server.Db(ctx, func(conn server.PgConn) {
		previous = nil
		result, err := conn.Query(
			ctx,
			`
				SELECT key_window, egress_key, start_time, expire_time
				FROM verify_egress_epoch_key
				WHERE start_time < $1 AND $2 < expire_time
				ORDER BY start_time DESC
				LIMIT 1
			`,
			start.UTC(),
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				previous = &verifyEgressWindowKey{}
				server.Raise(result.Scan(&previous.window, &previous.key, &previous.start, &previous.expire))
			}
		})
	})
	if previous != nil && len(previous.key) != 32 {
		panic(fmt.Errorf("verify: window %s has a %d-byte egress key", previous.window, len(previous.key)))
	}
	return previous
}

// SweepVerifyEgressEpochKeys deletes every window key past its expiry, and
// this process forgets them. Returns the rows deleted.
func SweepVerifyEgressEpochKeys(ctx context.Context, now time.Time) (deleted int64) {
	server.Db(ctx, func(conn server.PgConn) {
		tag := server.RaisePgResult(conn.Exec(
			ctx,
			`DELETE FROM verify_egress_epoch_key WHERE expire_time <= $1`,
			now.UTC(),
		))
		deleted = tag.RowsAffected()
	})
	verifyEgressWindowKeys.lock.Lock()
	for window, key := range verifyEgressWindowKeys.byWindow {
		if !now.Before(key.expire) {
			delete(verifyEgressWindowKeys.byWindow, window)
		}
	}
	verifyEgressWindowKeys.lock.Unlock()
	if 0 < deleted {
		glog.Infof("[verify]deleted %d expired egress window keys\n", deleted)
	}
	return
}

// verifyEgressSpaces are the windows the egress index is written and read in
// now, each as settings keyed for it.
type verifyEgressSpaces struct {
	// the space whose index decides attribution
	read *VerifySettings
	// the spaces feeds write and clears withdraw, the current window first
	write []*VerifySettings
}

type verifyEgressSpacesEntry struct {
	spaces verifyEgressSpaces
	from   time.Time
	until  time.Time
}

// The spaces each settings computed last, until they are due again.
var verifyEgressSpacesCache = struct {
	lock       sync.Mutex
	bySettings map[*VerifySettings]*verifyEgressSpacesEntry
}{bySettings: map[*VerifySettings]*verifyEgressSpacesEntry{}}

// The settings this process computed spaces for last, for cleanups that have
// none of their own (clearVerifyProxyEgressForClient).
var verifyEgressLastSettings atomic.Pointer[VerifySettings]

// verifyEgressSpacesNow is verifyEgressSpacesAt now.
func verifyEgressSpacesNow(ctx context.Context, settings *VerifySettings) verifyEgressSpaces {
	return verifyEgressSpacesAt(ctx, settings, server.NowUtc())
}

// verifyEgressSpacesAt is where the egress index is written and read at now:
// the static key's index with no switch or before it, and otherwise the
// current window's, with the previous window's beside it until the current
// one has been fed for EgressTtl. Settings already keyed for a window are that
// window alone.
func verifyEgressSpacesAt(ctx context.Context, settings *VerifySettings, now time.Time) verifyEgressSpaces {
	if settings.EgressEpochKeysFromEpoch == nil || settings.egressWindow != "" {
		return verifyEgressSpaces{read: settings, write: []*VerifySettings{settings}}
	}
	verifyEgressLastSettings.Store(settings)

	verifyEgressSpacesCache.lock.Lock()
	entry := verifyEgressSpacesCache.bySettings[settings]
	verifyEgressSpacesCache.lock.Unlock()
	if entry != nil && !now.Before(entry.from) && now.Before(entry.until) {
		return entry.spaces
	}

	spaces, until := computeVerifyEgressSpaces(ctx, settings, now)
	verifyEgressSpacesCache.lock.Lock()
	verifyEgressSpacesCache.bySettings[settings] = &verifyEgressSpacesEntry{spaces: spaces, from: now, until: until}
	verifyEgressSpacesCache.lock.Unlock()
	return spaces
}

func computeVerifyEgressSpaces(ctx context.Context, settings *VerifySettings, now time.Time) (verifyEgressSpaces, time.Time) {
	until := now.Add(verifyEgressSpacesRefresh)
	window := verifyHeadHashWindow(ctx, settings)
	if !verifyEgressWindowKeyed(ctx, window, settings, now) {
		static := settings.requireEgressStaticKey()
		return verifyEgressSpaces{read: static, write: []*VerifySettings{static}}, until
	}
	current := loadVerifyEgressWindowKey(ctx, window, true, verifyHeadHashLifetime(ctx, window, settings), now)
	if current == nil {
		panic(fmt.Errorf("verify: window %s has no egress key", window))
	}
	currentSpace := settings.forEgressWindow(window, current.key)
	if overlapEnd := current.start.Add(settings.EgressTtl); now.Before(overlapEnd) {
		var previousSpace *VerifySettings
		if previous := loadPreviousVerifyEgressWindowKey(ctx, current.start, now); previous != nil {
			previousSpace = settings.forEgressWindow(previous.window, previous.key)
		} else if window == fmt.Sprintf("e%d", *settings.EgressEpochKeysFromEpoch) && settings.egressStaticKeyUsable() {
			// the switch: the static key's index was the window before
			previousSpace = settings
		}
		if previousSpace != nil {
			if overlapEnd.Before(until) {
				until = overlapEnd
			}
			return verifyEgressSpaces{read: previousSpace, write: []*VerifySettings{currentSpace, previousSpace}}, until
		}
	}
	return verifyEgressSpaces{read: currentSpace, write: []*VerifySettings{currentSpace}}, until
}

// The read space of the settings this process computed spaces for last, else
// the static key's (nil): what a cleanup without settings judges eligibility
// in. A cleanup never fails for it: a space that cannot be read is the static
// key's, and membership is checked again at sampling.
func verifyEgressCleanupReadSpace(ctx context.Context) *VerifySettings {
	if settings := verifyEgressLastSettings.Load(); settings != nil {
		if spaces, err := verifyEgressSpacesOrError(ctx, settings); err == nil {
			return spaces.read
		}
	}
	return nil
}

// VerifyEgressSettingsForWindow is settings keyed for one scoring window: the
// window's own key from the switch on, the static key before it. With
// create, a keyed window without a key gets one, as its first feed would;
// without it, a keyed window whose key is gone (or never existed) has no
// settings, and ok is false.
func VerifyEgressSettingsForWindow(ctx context.Context, settings *VerifySettings, window string, create bool) (windowSettings *VerifySettings, ok bool) {
	if settings.egressWindow != "" {
		return settings, settings.egressWindow == window
	}
	now := server.NowUtc()
	if !verifyEgressWindowKeyed(ctx, window, settings, now) {
		return settings.requireEgressStaticKey(), true
	}
	key := loadVerifyEgressWindowKey(ctx, window, create, verifyHeadHashLifetime(ctx, window, settings), now)
	if key == nil {
		return nil, false
	}
	return settings.forEgressWindow(window, key.key), true
}

// VerifyEgressSettingsForEpoch is VerifyEgressSettingsForWindow for a
// settlement epoch's window, without create. A keyed epoch whose key is gone
// gets a fresh key of its own, never stored: for a caller whose hashes are
// compared only with each other, such as one census's units, any one key
// serves.
func VerifyEgressSettingsForEpoch(ctx context.Context, settings *VerifySettings, epoch uint64) *VerifySettings {
	window := fmt.Sprintf("e%d", epoch)
	if windowSettings, ok := VerifyEgressSettingsForWindow(ctx, settings, window, false); ok {
		return windowSettings
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	glog.Infof("[verify]epoch %d's egress key is gone: one fresh key serves the caller\n", epoch)
	return settings.forEgressWindow(window, key)
}

// VerifyEgressIpHashNow is ip's egress-IP-hash under the key of the scoring
// window in effect now: the seed hop's, which never scores and is never
// pinned (§8.1).
func VerifyEgressIpHashNow(ctx context.Context, ip netip.Addr, settings *VerifySettings) [32]byte {
	return VerifyEgressIpHashWithSettings(ip, verifyEgressSpacesNow(ctx, settings).write[0])
}

// VerifyEgressHashSchemeIdNow is the egress hash scheme GET /verify/stats
// publishes beside the policy's egress hash key id: the per-epoch scheme's id
// once the window in effect is keyed with its own key, else "".
func VerifyEgressHashSchemeIdNow(ctx context.Context, settings *VerifySettings) string {
	if settings.EgressEpochKeysFromEpoch != nil && verifyEgressSpacesNow(ctx, settings).write[0].egressWindow != "" {
		return settings.EgressEpochKeySchemeId
	}
	return ""
}

// Testing_ClearVerifyEgressKeyCaches forgets every key, space and check this
// process holds, as a restart would.
func Testing_ClearVerifyEgressKeyCaches() {
	verifyEgressWindowKeys.lock.Lock()
	verifyEgressWindowKeys.byWindow = map[string]*verifyEgressWindowKey{}
	verifyEgressWindowKeys.lock.Unlock()
	verifyEgressSpacesCache.lock.Lock()
	verifyEgressSpacesCache.bySettings = map[*VerifySettings]*verifyEgressSpacesEntry{}
	verifyEgressSpacesCache.lock.Unlock()
	verifyEgressAnyKey.lock.Lock()
	verifyEgressAnyKey.any, verifyEgressAnyKey.checked = false, time.Time{}
	verifyEgressAnyKey.lock.Unlock()
	verifyEgressLastSettings.Store(nil)
}
