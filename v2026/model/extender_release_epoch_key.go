package model

// The gated release's epoch keys (owner, 2026-12-12; server
// extender_release_epoch_key_schema.go). A release with receipts keeps no row
// that names a device (network_extender_release_receipt_ledger.go): it counts a
// device's requests in the request window and its disclosures in the epoch in
// Redis, under names that are HMACs of the device under the epoch's key. The
// key is 32 random bytes drawn for the epoch, held in an unlogged table that no
// WAL record, base backup or database archive carries, and in the memory of
// the processes that use it, never in Redis or a log. It is deleted a day
// after its epoch ends; from then on nothing kept anywhere, Redis's own
// snapshots included, ties those counts to a device.

import (
	"context"
	"crypto/rand"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// A key is kept its epoch and this much after, so a block report counted near
// an epoch's start can still find what the epoch before counted.
const ExtenderReleaseEpochKeyGrace = 24 * time.Hour

// How long a process uses a key it read before it reads it again, so that a
// key drawn again after a primary's crash replaces a cached one within this.
const extenderReleaseEpochKeyRefresh = time.Minute

var extenderReleaseEpochKeyDraws = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_extender_release_epoch_key_draws_total",
	Help: "Epoch keys of the gated release this process drew and inserted. One an epoch across the api normally; more mean the epoch's key was lost and drawn again, which starts the epoch's counts of every device again.",
})

func init() {
	prometheus.MustRegister(extenderReleaseEpochKeyDraws)
}

type extenderReleaseEpochKeyEntry struct {
	key      []byte
	readTime time.Time
}

var extenderReleaseEpochKeyCache = struct {
	stateLock sync.Mutex
	entries   map[uint64]*extenderReleaseEpochKeyEntry
}{
	entries: map[uint64]*extenderReleaseEpochKeyEntry{},
}

// The key of `epoch`, an epoch of `epochTimeout`: the table's, or one drawn and
// inserted when it holds none, in a transaction that writes nothing else.
func ExtenderReleaseEpochKey(ctx context.Context, epoch uint64, epochTimeout time.Duration) []byte {
	return extenderReleaseEpochKey(ctx, epoch, epochTimeout, true)
}

// The key of `epoch` when the table holds one, and nil when it does not. It
// draws none: a past epoch's key is only read.
func ExtenderReleaseEpochKeyIfAny(ctx context.Context, epoch uint64) []byte {
	return extenderReleaseEpochKey(ctx, epoch, 0, false)
}

func extenderReleaseEpochKey(ctx context.Context, epoch uint64, epochTimeout time.Duration, draw bool) []byte {
	now := server.NowUtc()
	cached := func() []byte {
		extenderReleaseEpochKeyCache.stateLock.Lock()
		defer extenderReleaseEpochKeyCache.stateLock.Unlock()
		for otherEpoch := range extenderReleaseEpochKeyCache.entries {
			if otherEpoch+1 < epoch {
				delete(extenderReleaseEpochKeyCache.entries, otherEpoch)
			}
		}
		if entry := extenderReleaseEpochKeyCache.entries[epoch]; entry != nil && now.Sub(entry.readTime) < extenderReleaseEpochKeyRefresh {
			return slices.Clone(entry.key)
		}
		return nil
	}()
	if cached != nil {
		return cached
	}

	var key []byte
	drawn := false
	read := func(tx server.PgTx) []byte {
		var found []byte
		result, err := tx.Query(ctx, `SELECT epoch_key FROM extender_release_epoch_key WHERE epoch = $1`, int64(epoch))
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&found))
			}
		})
		return found
	}
	server.Tx(ctx, func(tx server.PgTx) {
		drawn = false
		key = read(tx)
		if key != nil || !draw {
			return
		}
		candidate := make([]byte, 32)
		if _, err := rand.Read(candidate); err != nil {
			panic(err)
		}
		epochEnd := time.UnixMilli(int64(epoch+1) * epochTimeout.Milliseconds())
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO extender_release_epoch_key (epoch, epoch_key, expire_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (epoch) DO NOTHING
			`,
			int64(epoch),
			candidate,
			epochEnd.Add(ExtenderReleaseEpochKeyGrace).UTC(),
		))
		drawn = tag.RowsAffected() == 1
		// another process's key when it drew first
		key = read(tx)
	}, server.TxReadCommitted)
	if drawn {
		extenderReleaseEpochKeyDraws.Inc()
	}
	if key == nil {
		return nil
	}
	func() {
		extenderReleaseEpochKeyCache.stateLock.Lock()
		defer extenderReleaseEpochKeyCache.stateLock.Unlock()
		extenderReleaseEpochKeyCache.entries[epoch] = &extenderReleaseEpochKeyEntry{
			key:      slices.Clone(key),
			readTime: now,
		}
	}()
	return key
}

// Deletes the epoch keys past their time, which the hourly extender sweep runs
// (RemoveExpiredNetworkExtenderReleases). Returns how many it deleted.
func RemoveExpiredExtenderReleaseEpochKeys(ctx context.Context, now time.Time) (removedCount int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM extender_release_epoch_key WHERE expire_time < $1`,
			now.UTC(),
		))
		removedCount = tag.RowsAffected()
	})
	return
}

// Forgets the keys this process holds, for a test that deletes them.
func Testing_ForgetExtenderReleaseEpochKeys() {
	extenderReleaseEpochKeyCache.stateLock.Lock()
	defer extenderReleaseEpochKeyCache.stateLock.Unlock()
	extenderReleaseEpochKeyCache.entries = map[uint64]*extenderReleaseEpochKeyEntry{}
}
