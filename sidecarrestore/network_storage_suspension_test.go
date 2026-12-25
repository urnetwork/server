//go:build sidecar_pending

// The suspension path shares the real grace chain and shred implementation.
// Only the account's clock and local stores are synthetic.
package sidecarrestore

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Host a paid store with two content repos and a dated final warning.
// The plan survives the suspension and the ordinary grace switch stays off.
func newStorageSuspensionWorld(t testing.TB, age time.Duration) (*testGraceWorld, *testGraceNetwork, time.Time) {
	t.Helper()
	ctx := t.Context()
	// no plan includes storage, so what the network stores is all unpaid
	t.Cleanup(model.Testing_SetNetworkStorageIncluded(0, 0))
	world := newTestGraceWorld(t, ctx, true)
	world.observe = true
	world.storage = &StorageSuspensionDeps{
		Host:   world.host.ServiceHost(),
		Ledger: sidecarmodel.DefaultComputeLedgerSettings(),
		Evs:    evsservice.DefaultEvsSettings(),
	}
	network := world.network("suspended", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
	stateTime := world.clock.Now().Add(-age)
	// a person could bring a hosted store home before this one's credits ran out, so its days count from there
	world.storage.Ledger.StorageMoveHomeTime = stateTime
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_quota_state SET stored_byte_count = 8192
			WHERE network_id = $1
		`, network.networkId))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
		`, network.networkId, int16(sidecarmodel.ComputeTierLevelMini), int16(sidecarmodel.ComputeMarketStripe), "sub_synthetic_"+network.networkId.String(),
			stateTime, stateTime.AddDate(0, 3, 0), int16(sidecarmodel.ComputeTierStateActive)))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO compute_account(network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time,
				 state_time, storage_warned_lead_days, storage_warned_time)
			VALUES ($1, 0, $2, 0, 1, $3, $3, 1, $4)
		`, network.networkId, int16(sidecarmodel.ComputeAccountStateSuspended), stateTime, stateTime.Add(29*24*time.Hour)))
	})
	return world, network, stateTime
}

// A top-up the day before the deadline and a late stale task cannot move any content.
func TestStorageSuspensionTopUpBeforeDeadline(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, _ := newStorageSuspensionWorld(t, 29*24*time.Hour)
		start := network.states()
		world.start()
		world.runDue()
		connect.AssertEqual(t, network.states(), start)
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, `
				UPDATE compute_account SET state=$2, settled_nano_usd=1000000000,
					state_time=$3, storage_warned_lead_days=NULL,storage_warned_time=NULL
				WHERE network_id=$1
			`, network.networkId, int16(sidecarmodel.ComputeAccountStateActive), world.clock.Now()))
		})
		world.clock.Advance(48 * time.Hour)
		world.runDue()
		connect.AssertEqual(t, network.states(), start)
		connect.AssertEqual(t, len(world.shredRuns), 0)
		connect.AssertEqual(t, network.head() != nil, true)
	})
}

// While no person can bring a hosted store home, a suspension with its final warning sent keeps every repo however long
// it lasts, read-only all the while: no run moves one, nothing is due or listed, and a finish that an earlier build
// began completes nothing. Either switch alone holds it, this process's or the ledger's; with both on it goes.
func TestStorageSuspensionStaysWhileItCannotMoveHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, stateTime := newStorageSuspensionWorld(t, 31*24*time.Hour)
		ctx, id := world.ctx, network.networkId
		start, head := network.states(), network.head()
		old, err := model.StorageSuspensionDue(ctx, id, world.clock.Now(), world.storage.Ledger)
		if err != nil || old == nil {
			t.Fatalf("with both on the suspension is due: %v %v", old, err)
		}
		keeps := func(name string) {
			t.Helper()
			world.start()
			world.runDue()
			for day := 0; day <= 730; day += 73 {
				now := world.clock.Now()
				due, err := model.StorageSuspensionDue(ctx, id, now, world.storage.Ledger)
				if err != nil || due != nil {
					t.Fatalf("%s, day %d: due %v %v", name, day, due, err)
				}
				dues, after, err := model.ListStorageSuspensions(ctx, now, nil, 100, world.storage.Ledger)
				if err != nil || len(dues) != 0 || after != nil {
					t.Fatalf("%s, day %d: %d listed, %v", name, day, len(dues), err)
				}
				connect.AssertEqual(t, len(world.shredRuns), 0)
				connect.AssertEqual(t, network.states(), start)
				world.clock.Advance(73 * 24 * time.Hour)
				world.runDue()
			}
			if err := model.FinishStorageSuspension(ctx, old, 0, world.clock.Now(), world.storage.Ledger); err != nil {
				t.Fatal(err)
			}
			server.Db(ctx, func(conn server.PgConn) {
				var count int64
				var completed bool
				server.Raise(conn.QueryRow(ctx, `
					SELECT state.stored_byte_count, account.storage_deleted_time IS NOT NULL
					FROM network_quota_state state JOIN compute_account account USING(network_id)
					WHERE state.network_id=$1
				`, id).Scan(&count, &completed))
				connect.AssertEqual(t, count, int64(8192))
				connect.AssertEqual(t, completed, false)
			})
			connect.AssertEqual(t, network.head(), head)
			overLimit, err := model.GetQuotaOverLimit(ctx)
			if err != nil || overLimit.StorageNetworkIdRefusals[connect.Id(id)] == nil {
				t.Fatalf("%s: the kept store takes writes: %v", name, err)
			}
		}

		restore := model.Testing_SetNetworkLogLocalSettings(model.DefaultNetworkLogLocalSettings())
		keeps("the process's switch off")
		restore()
		world.storage.Ledger.StorageMoveHomeTime = time.Time{}
		keeps("the ledger's time unset")

		world.storage.Ledger.StorageMoveHomeTime = stateTime
		world.nextLook()
		connect.AssertEqual(t, len(network.repoIds), 2)
		for _, repoId := range network.repoIds {
			object, _ := world.repoObject(repoId)
			connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDING)
		}
	})
}

// A missing final lead, restore hold or changed suspension forbids destruction.
func TestStorageSuspensionRechecksAccountAndRestoreHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, stateTime := newStorageSuspensionWorld(t, 31*24*time.Hour)
		ctx := world.ctx
		due, err := model.StorageSuspensionDue(ctx, network.networkId, world.clock.Now(), world.storage.Ledger)
		if err != nil || due == nil {
			t.Fatalf("current suspension %v, %v", due, err)
		}
		if due.DeletionId == model.DowngradeGraceDeletionId(network.networkId, stateTime) ||
			due.DeletionId == model.StorageSuspensionDeletionId(network.networkId, stateTime.Add(time.Microsecond)) {
			t.Fatal("different deletions shared an id")
		}
		world.paused = true
		world.start()
		world.runDue()
		connect.AssertEqual(t, len(world.shredRuns), 0)
		world.paused = false
		world.host.ClockCheck.SetUnknown()
		world.nextLook()
		connect.AssertEqual(t, len(world.shredRuns), 0)
		world.host.ClockCheck.SetOffset(0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE compute_account SET storage_warned_time=NULL WHERE network_id=$1
			`, network.networkId))
		})
		world.nextLook()
		connect.AssertEqual(t, len(world.shredRuns), 0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE compute_account SET state_time=$2, storage_warned_time=$3 WHERE network_id=$1
			`, network.networkId, stateTime.Add(time.Microsecond), world.clock.Now().Add(-24*time.Hour)))
		})
		current, err := model.StorageSuspensionDue(ctx, network.networkId, world.clock.Now(), world.storage.Ledger)
		if err != nil || current == nil || due.SameStorageSuspension(current) {
			t.Fatalf("suspension not replaced %v %v", current, err)
		}
		if err := model.FinishStorageSuspension(ctx, due, 0, world.clock.Now(), world.storage.Ledger); err != nil {
			t.Fatal(err)
		}
		current, err = model.StorageSuspensionDue(ctx, network.networkId, world.clock.Now(), world.storage.Ledger)
		if err != nil || current == nil {
			t.Fatalf("stale finish suppressed the new suspension %v %v", current, err)
		}
	})
}

// The ordinary cluster chain shreds both kinds of content once, never config,
// a retained log object, the head, the tier or its Redis and gkm keys.
func TestStorageSuspensionKeepsConfigLogAndTier(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, stateTime := newStorageSuspensionWorld(t, 30*24*time.Hour)
		ctx, id := world.ctx, network.networkId
		head, entries := network.head(), network.logEntryCount()
		due, err := model.StorageSuspensionDue(ctx, id, world.clock.Now(), world.storage.Ledger)
		if err != nil || due == nil {
			t.Fatalf("no due suspension %v %v", due, err)
		}
		content, config, err := model.StorageSuspensionRepos(ctx, world.deps().Sequencer, due)
		if err != nil || len(content) != 2 || containsId(content, config) {
			t.Fatalf("content %v config %v error %v", content, config, err)
		}

		place, err := (&sidecar.EvsRepoPlace{ClusterId: world.first.ClusterId(), CreatorSidecarId: network.log.world.OwnerSidecarId()}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		repo, err := sidecar.MarshalEvsRepoObject(&protocol.EvsRepoObject{
			RepoId: config.Bytes(), NetworkId: id.Bytes(), State: protocol.EvsRepoState_EVS_REPO_ACTIVE,
			Format: sidecar.EvsRepoFormat1, Kind: protocol.RepoKind_REPO_KIND_CONFIG,
		})
		if err != nil {
			t.Fatal(err)
		}
		readerKey := gkmservice.GkmReaderKeyKey(network.log.world.OwnerSidecarId())
		for key, value := range map[string][]byte{
			sidecar.EvsPlaceKey(config): place, sidecar.EvsRepoObjectKey(config): repo, readerKey: []byte("retained"),
		} {
			if _, err := world.first.PutIfNoneMatch(ctx, key, value, nil); err != nil {
				t.Fatal(err)
			}
		}
		_, configTag := world.repoObject(config)
		cluster, err := world.host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		packKey := evsservice.PackKey(config, sidecar.NewId())
		body := []byte("synthetic retained contents")
		if _, err := cluster.PutIfNoneMatch(ctx, packKey, body, nil); err != nil {
			t.Fatal(err)
		}
		for _, key := range model.NetworkLogKeys(id) {
			server.Redis(ctx, func(r server.RedisClient) { server.Raise(r.Set(ctx, key, "1", time.Hour).Err()) })
		}

		world.start()
		world.runDue()
		for _, repoId := range content {
			obj, _ := world.repoObject(repoId)
			connect.AssertEqual(t, obj.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDING)
			connect.AssertEqual(t, obj.GetDeletionId(), model.StorageSuspensionDeletionId(id, stateTime).Bytes())
		}
		world.clock.Advance(20 * time.Second)
		world.runDue()
		world.clock.Advance(10 * time.Minute)
		world.runDue()
		world.nextLook()
		expectedRuns := world.shredRuns[content[0]] + world.shredRuns[content[1]]
		world.start()
		world.runDue()
		world.nextLook()
		connect.AssertEqual(t, len(world.shredRuns), 2)
		connect.AssertEqual(t, world.shredRuns[content[0]]+world.shredRuns[content[1]], expectedRuns)
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		_, afterTag := world.repoObject(config)
		connect.AssertEqual(t, afterTag, configTag)
		if _, err := cluster.Head(ctx, packKey); err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.Head(ctx, readerKey); err != nil {
			t.Fatal(err)
		}
		for _, key := range model.NetworkLogKeys(id) {
			server.Redis(ctx, func(r server.RedisClient) {
				value, err := r.Get(ctx, key).Result()
				server.Raise(err)
				connect.AssertEqual(t, value, "1")
			})
		}
		connect.AssertEqual(t, network.head(), head)
		connect.AssertEqual(t, network.logEntryCount(), entries)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT state.stored_byte_count, account.storage_deleted_time IS NOT NULL, tier.state
				FROM network_quota_state state JOIN compute_account account USING(network_id)
				JOIN compute_tier tier USING(network_id) WHERE state.network_id=$1
			`, id)
			server.WithPgResult(rows, err, func() {
				if !rows.Next() {
					t.Fatal("suspended network lost its tier or account")
				}
				var count int64
				var completed bool
				var tier int16
				server.Raise(rows.Scan(&count, &completed, &tier))
				connect.AssertEqual(t, count, int64(len(body)))
				connect.AssertEqual(t, completed, true)
				connect.AssertEqual(t, tier, int16(sidecarmodel.ComputeTierStateActive))
			})
		})
		world.assertArgsFixedPerOnceKey()
	})
}

// With both policies enabled, expire a real grace first. The stale grace on
// the other network cannot retire its hosted log or take the cluster slot.
func TestStorageSuspensionSharesTheGraceSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, stateTime := newStorageSuspensionWorld(t, 31*24*time.Hour)
		world.observe = false
		world.settings = DefaultDowngradeGraceDeleteSettings()
		world.settings.DuePageCount = 1
		head := network.head()
		start := network.states()
		other := world.network("grace", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		world.start()
		world.runDue()
		other.assertMovedUnderItsDeletion(other.repoIds[0])
		connect.AssertEqual(t, network.states(), start)
		world.clock.Advance(20 * time.Second)
		world.runDue()
		world.clock.Advance(10 * time.Minute)
		world.runDue()
		world.nextLook()
		connect.AssertEqual(t, other.head() == nil, true)
		for _, repoId := range network.repoIds {
			object, _ := world.repoObject(repoId)
			connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDING)
			connect.AssertEqual(t, object.GetDeletionId(), model.StorageSuspensionDeletionId(network.networkId, stateTime).Bytes())
		}
		world.clock.Advance(20 * time.Second)
		world.runDue()
		world.clock.Advance(10 * time.Minute)
		world.runDue()
		world.nextLook()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, network.head(), head)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		world.assertArgsFixedPerOnceKey()
	})
}

// A suspension alone cannot authorize deletion of unrelated legacy storage.
func TestStorageSuspensionRequiresCreditFunding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, _ := newStorageSuspensionWorld(t, 31*24*time.Hour)
		start := network.states()
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, `DELETE FROM compute_tier WHERE network_id=$1`, network.networkId))
		})
		due, err := model.StorageSuspensionDue(world.ctx, network.networkId, world.clock.Now(), world.storage.Ledger)
		if err != nil || due != nil {
			t.Fatalf("legacy store %v %v", due, err)
		}
		world.start()
		world.runDue()
		connect.AssertEqual(t, network.states(), start)
		connect.AssertEqual(t, len(world.shredRuns), 0)
	})
}

// The host must prove the head before any irreversible transition.
func TestStorageSuspensionRefusesUnverifiedHead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, _ := newStorageSuspensionWorld(t, 31*24*time.Hour)
		before := network.states()
		if _, err := model.AdvanceNetworkAclHead(world.ctx, network.networkId, network.head().Version+1, bytes.Repeat([]byte{7}, 32), false); err != nil {
			t.Fatal(err)
		}
		world.start()
		world.runDue()
		connect.AssertEqual(t, network.states(), before)
		connect.AssertEqual(t, len(world.shredRuns), 0)
	})
}

// A preservation hold keeps the bytes after irreversible key removal.
// This mode never queues any cleanup of the authorization log.
func TestStorageSuspensionPreservesHeldContent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, _ := newStorageSuspensionWorld(t, 31*24*time.Hour)
		ctx := world.ctx
		id := sidecar.Id(network.networkId)
		record := &sidecar.HoldRecord{
			NetworkId: id, CaseId: sidecar.NewId(), Kind: sidecar.HoldKindPreserve2703f,
			Scope: sidecar.HoldScopeNetwork(), PlaceTime: world.clock.Now().Add(-24 * time.Hour),
			ExpireTime: world.clock.Now().Add(30 * 24 * time.Hour),
		}
		holdBytes, err := sidecar.EncodeHoldRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.PutIfNoneMatch(ctx, sidecar.HoldObjectKey(id, record.CaseId), holdBytes, nil); err != nil {
			t.Fatal(err)
		}
		repoId := network.repoIds[0]
		slot := "slot/" + sidecar.EvsKeyId(repoId) + "/0"
		parcel := evsservice.ParcelKey(repoId, sidecar.NewId())
		for _, key := range []string{slot, parcel} {
			if _, err := world.first.PutIfNoneMatch(ctx, key, []byte("synthetic"), nil); err != nil {
				t.Fatal(err)
			}
		}
		world.start()
		world.runDue()
		world.clock.Advance(20 * time.Second)
		world.runDue()
		world.nextLook()
		if _, err := world.first.Head(ctx, parcel); err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.Head(ctx, slot); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Fatalf("missing proof of key removal %v", err)
		}
		connect.AssertEqual(t, network.states()[0], protocol.EvsRepoState_EVS_REPO_SHREDDING)
		connect.AssertEqual(t, network.head() != nil && network.objectsPending() == nil, true)
	})
}

// A top-up that arrives while the chain is working keeps every unmoved repo.
func TestStorageSuspensionPaymentBetweenMoves(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world, network, _ := newStorageSuspensionWorld(t, 31*24*time.Hour)
		ctx := world.ctx
		paid := false
		world.wrap = func(blobs sidecar.BlobStore) sidecar.BlobStore {
			return &testHookBlobs{BlobStore: blobs, afterPut: func(key string) {
				if paid || !strings.HasPrefix(key, sidecar.EvsRepoObjectKeyPrefix) {
					return
				}
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						UPDATE compute_account SET state=$2, state_time=$3,settled_nano_usd=1000000
						WHERE network_id=$1
					`, network.networkId, int16(sidecarmodel.ComputeAccountStateActive), world.clock.Now()))
				})
				paid = true
			}}
		}
		world.start()
		world.runDue()
		connect.AssertEqual(t, paid, true)
		connect.AssertEqual(t, len(world.shredRuns), 1)
		world.nextLook()
		connect.AssertEqual(t, len(world.shredRuns), 1)
		connect.AssertEqual(t, network.head() != nil, true)
	})
}
