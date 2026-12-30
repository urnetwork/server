package model

// The egress hash key per scoring window (provider sweep Q5; owner,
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
//
// The table being UNLOGGED, a crash or an immediate shutdown of the primary,
// or a failover, empties it while every process still holds its keys, and a
// process started after that would draw a new key for a window in use. So a
// process checks the keys it holds against the table every
// verifyEgressKeyCheckInterval (verifyEgressKeyHolder.check): it stores a key
// the table lost again, and where the table holds another key for a window,
// the key that started first stays and every process takes it. Within two
// intervals of the loss every process hashes each window under one key again,
// the window's first, under which its pins and index entries were made.

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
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

// How long a process hashes under a window key it holds before it checks the
// key against the table again (verifyEgressKeyHolder.check). The first check
// after the table loses its rows stores the key again, and each process's
// next takes the table's key, so a window is hashed under one key again within
// two intervals.
const verifyEgressKeyCheckInterval = verifyEgressSpacesRefresh

// A held key gone from the table this close to its expiry is not stored
// again: the sweep deleted it, on a clock perhaps a little ahead.
const verifyEgressKeyRestoreMargin = time.Minute

// One window's key, as its row holds it. A key a process holds also carries
// when the process last found it in the table and whether a check of it is
// running, both under the holder's lock.
type verifyEgressWindowKey struct {
	window string
	key    []byte
	start  time.Time
	expire time.Time

	checked  time.Time
	checking bool
}

// The window keys one process holds, by window. Each is dropped at its expiry,
// and checked against the table every verifyEgressKeyCheckInterval.
type verifyEgressKeyHolder struct {
	lock     sync.Mutex
	byWindow map[string]*verifyEgressWindowKey
}

func newVerifyEgressKeyHolder() *verifyEgressKeyHolder {
	return &verifyEgressKeyHolder{byWindow: map[string]*verifyEgressWindowKey{}}
}

// The keys this process holds.
var verifyEgressWindowKeys = newVerifyEgressKeyHolder()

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
// (provider sweep Q5), nothing may hash under it.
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

// loadVerifyEgressWindowKey is the key of window this process holds or loads
// (verifyEgressKeyHolder.load).
func loadVerifyEgressWindowKey(ctx context.Context, window string, create bool, lifetime time.Duration, now time.Time) *verifyEgressWindowKey {
	return verifyEgressWindowKeys.load(ctx, window, create, lifetime, now)
}

// loadPreviousVerifyEgressWindowKey is the key of the window before window
// (verifyEgressKeyHolder.previous).
func loadPreviousVerifyEgressWindowKey(ctx context.Context, window string, start time.Time, now time.Time) *verifyEgressWindowKey {
	return verifyEgressWindowKeys.previous(ctx, window, start, now)
}

// load is a window's key. With create, a window without one gets one, which
// the first process to insert it decides for every process; a window that is
// still in use keeps its key at least a grace past now. Without create, a
// window without an unexpired key has none (nil). The keys held are checked
// against the table first, when due (check).
func (self *verifyEgressKeyHolder) load(ctx context.Context, window string, create bool, lifetime time.Duration, now time.Time) *verifyEgressWindowKey {
	self.check(ctx, now)

	self.lock.Lock()
	held := self.byWindow[window]
	if held != nil && !now.Before(held.expire) {
		delete(self.byWindow, window)
		held = nil
	}
	self.lock.Unlock()
	if held != nil {
		return held
	}

	var loaded *verifyEgressWindowKey
	if create {
		loaded = createVerifyEgressWindowKey(ctx, window, lifetime, now)
	} else if stored := selectVerifyEgressWindowKeys(ctx, []string{window})[window]; stored != nil && now.Before(stored.expire) {
		loaded = stored
	}
	if loaded == nil {
		return nil
	}
	loaded.checked = now
	self.lock.Lock()
	self.byWindow[window] = loaded
	self.lock.Unlock()
	return loaded
}

// previous is the key of the window other than window that started last
// before start, if its key is unexpired. The keys held are checked first, when
// due, so the key of a previous window that the table lost and this process
// holds is back in it.
func (self *verifyEgressKeyHolder) previous(ctx context.Context, window string, start time.Time, now time.Time) *verifyEgressWindowKey {
	self.check(ctx, now)

	var previous *verifyEgressWindowKey
	server.Db(ctx, func(conn server.PgConn) {
		previous = nil
		result, err := conn.Query(
			ctx,
			`
				SELECT key_window, egress_key, start_time, expire_time
				FROM verify_egress_epoch_key
				WHERE start_time < $1 AND $2 < expire_time AND key_window <> $3
				ORDER BY start_time DESC
				LIMIT 1
			`,
			start.UTC(),
			now.UTC(),
			window,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				previous = &verifyEgressWindowKey{}
				server.Raise(result.Scan(&previous.window, &previous.key, &previous.start, &previous.expire))
			}
		})
	})
	return requireVerifyEgressWindowKey(previous)
}

// check checks every key held that is due (verifyEgressKeyCheckInterval)
// against the table: a key the table holds stays, with the row's times; a key
// the table lost is stored again; and where the table holds another key for
// the window, the key that started first stays in the table, and the holder
// takes it (reconcileVerifyEgressWindowKeys). A check that fails keeps the
// keys held until the next, an interval later. A caller never waits for
// another caller's check, waits for its own at most an interval, without a
// retry, and never fails for it.
func (self *verifyEgressKeyHolder) check(ctx context.Context, now time.Time) {
	self.lock.Lock()
	var due []*verifyEgressWindowKey
	for window, held := range self.byWindow {
		if !now.Before(held.expire) {
			delete(self.byWindow, window)
		} else if !held.checking && !now.Before(held.checked.Add(verifyEgressKeyCheckInterval)) {
			held.checking = true
			due = append(due, held)
		}
	}
	self.lock.Unlock()
	if len(due) == 0 {
		return
	}

	var after map[string]*verifyEgressWindowKey
	var failed any
	func() {
		defer func() {
			failed = recover()
		}()
		checkCtx, cancel := context.WithTimeout(ctx, verifyEgressKeyCheckInterval)
		defer cancel()
		after = reconcileVerifyEgressWindowKeys(checkCtx, due, now)
	}()
	if failed != nil && !server.IsDoneError(failed) {
		glog.Infof("[verify]checking the egress window keys this process holds failed, and it keeps them until the next check: %s\n", server.ErrorJsonNoStack(failed))
	}

	changed := false
	self.lock.Lock()
	for _, held := range due {
		held.checking = false
		held.checked = now
		if failed != nil || self.byWindow[held.window] != held {
			// kept for the next check, or replaced meanwhile
			continue
		}
		stored := after[held.window]
		switch {
		case stored == nil || !now.Before(stored.expire):
			// deleted at its expiry
			delete(self.byWindow, held.window)
		case bytes.Equal(stored.key, held.key):
			if !stored.start.Equal(held.start) || !stored.expire.Equal(held.expire) {
				stored.checked = now
				self.byWindow[held.window] = stored
			}
		default:
			stored.checked = now
			self.byWindow[held.window] = stored
			changed = true
			glog.Infof("[verify]window %s's egress key in the table is not the one this process held: it hashes under the table's from now\n", held.window)
		}
	}
	self.lock.Unlock()
	if changed {
		// no space stays keyed with a key given up
		verifyEgressSpacesCache.lock.Lock()
		verifyEgressSpacesCache.bySettings = map[*VerifySettings]*verifyEgressSpacesEntry{}
		verifyEgressSpacesCache.lock.Unlock()
	}
}

// reconcileVerifyEgressWindowKeys is the key the table holds for the window of
// each of held once it is checked: the row, when it holds the held key or a
// key that started no later than it; else, unless the held key is about to
// expire, what storing the held key leaves (storeVerifyEgressWindowKey); else
// the row, or nil when there is none.
func reconcileVerifyEgressWindowKeys(ctx context.Context, held []*verifyEgressWindowKey, now time.Time) map[string]*verifyEgressWindowKey {
	windows := make([]string, 0, len(held))
	for _, key := range held {
		windows = append(windows, key.window)
	}
	rows := selectVerifyEgressWindowKeys(ctx, windows, server.OptNoRetry())
	after := map[string]*verifyEgressWindowKey{}
	for _, key := range held {
		row := rows[key.window]
		if row != nil && (bytes.Equal(row.key, key.key) || !key.start.Before(row.start)) {
			after[key.window] = row
			continue
		}
		if !now.Add(verifyEgressKeyRestoreMargin).Before(key.expire) {
			after[key.window] = row
			continue
		}
		stored := storeVerifyEgressWindowKey(ctx, key, server.OptNoRetry())
		if stored == nil {
			// the row went away meanwhile: held until the next check
			after[key.window] = key
			continue
		}
		after[key.window] = stored
		if bytes.Equal(stored.key, key.key) {
			if row == nil {
				glog.Infof("[verify]window %s's egress key was gone from the table: this process stored the key it holds again\n", key.window)
			} else {
				glog.Infof("[verify]window %s's egress key in the table started after the one this process holds: this process stored its own in its place\n", key.window)
			}
		}
	}
	return after
}

// createVerifyEgressWindowKey stores a fresh key for window unless the table
// holds one, and returns the key the table holds: insert-if-absent, read back
// in the same statement. A key the table holds is kept at least a grace past
// now.
func createVerifyEgressWindowKey(ctx context.Context, window string, lifetime time.Duration, now time.Time) *verifyEgressWindowKey {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	var created *verifyEgressWindowKey
	server.Db(ctx, func(conn server.PgConn) {
		created = nil
		result, err := conn.Query(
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
		server.WithPgResult(result, err, func() {
			if result.Next() {
				created = &verifyEgressWindowKey{window: window}
				server.Raise(result.Scan(&created.key, &created.start, &created.expire))
			}
		})
	})
	return requireVerifyEgressWindowKey(created)
}

// storeVerifyEgressWindowKey stores held, a key a process holds for its window,
// unless the table holds a key for the window that started no later than it,
// and returns the key the table holds then: held, or the stored key, read back;
// nil if the window's row went away meanwhile. A key drawn after the table
// lost its rows started after every key held from before the loss, so it gives
// way, and the window keeps the key it started with. options are server.Db's.
func storeVerifyEgressWindowKey(ctx context.Context, held *verifyEgressWindowKey, options ...any) *verifyEgressWindowKey {
	var stored *verifyEgressWindowKey
	server.Db(ctx, func(conn server.PgConn) {
		stored = nil
		result, err := conn.Query(
			ctx,
			`
				INSERT INTO verify_egress_epoch_key (key_window, egress_key, start_time, expire_time)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (key_window) DO UPDATE
				SET
					egress_key = EXCLUDED.egress_key,
					start_time = EXCLUDED.start_time,
					expire_time = EXCLUDED.expire_time
				WHERE EXCLUDED.start_time < verify_egress_epoch_key.start_time
				RETURNING egress_key, start_time, expire_time
			`,
			held.window,
			held.key,
			held.start.UTC(),
			held.expire.UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				stored = &verifyEgressWindowKey{window: held.window}
				server.Raise(result.Scan(&stored.key, &stored.start, &stored.expire))
			}
		})
	}, options...)
	if stored == nil {
		// the table holds a key that started no later
		return selectVerifyEgressWindowKeys(ctx, []string{held.window}, options...)[held.window]
	}
	return requireVerifyEgressWindowKey(stored)
}

// The keys the table holds for windows, by window, expired or not. options
// are server.Db's.
func selectVerifyEgressWindowKeys(ctx context.Context, windows []string, options ...any) map[string]*verifyEgressWindowKey {
	stored := map[string]*verifyEgressWindowKey{}
	server.Db(ctx, func(conn server.PgConn) {
		clear(stored)
		result, err := conn.Query(
			ctx,
			`
				SELECT key_window, egress_key, start_time, expire_time
				FROM verify_egress_epoch_key
				WHERE key_window = ANY($1)
			`,
			windows,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &verifyEgressWindowKey{}
				server.Raise(result.Scan(&row.window, &row.key, &row.start, &row.expire))
				stored[row.window] = row
			}
		})
	}, options...)
	for _, row := range stored {
		requireVerifyEgressWindowKey(row)
	}
	return stored
}

// requireVerifyEgressWindowKey is key, refused unless it is 32 bytes, with its
// times in UTC. nil is nil.
func requireVerifyEgressWindowKey(key *verifyEgressWindowKey) *verifyEgressWindowKey {
	if key == nil {
		return nil
	}
	if len(key.key) != 32 {
		panic(fmt.Errorf("verify: window %s has a %d-byte egress key", key.window, len(key.key)))
	}
	key.start, key.expire = key.start.UTC(), key.expire.UTC()
	return key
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
		if previous := loadPreviousVerifyEgressWindowKey(ctx, window, current.start, now); previous != nil {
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
