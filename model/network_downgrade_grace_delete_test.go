//go:build sidecar_pending

package model

// storage-grace-delete's rows (FS-136): a network is due only at its end with its shortest lead sent and given its
// lead, never on another tier or after another fall, and the due networks list a page at a time, earliest end first;
// the end, in one transaction, copies the head into a live hold, removes it, clears the grace with its warnings and
// zeroes the hosted count, and changes nothing for a network no longer due or whose head moved; the hosted log reads
// as removed only on Community after the same fall with no head row; the pass's queue refuses until taskworker sets
// it; and a network's sidecars list a page at a time.

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

func TestDowngradeGraceDeleteDueOnlyAtItsEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		now := server.NowUtc()
		end := now.Add(-time.Hour)

		// before the shortest lead had its day
		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, end, 1, now.Add(-time.Hour))
		due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, due == nil, true)
		// only the 7-day lead sent
		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, end, 7, now.Add(-8*testGraceDay))
		due, _ = CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
		connect.AssertEqual(t, due == nil, true)
		// before its end
		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, now.Add(time.Hour), 1, now.Add(-2*testGraceDay))
		due, _ = CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
		connect.AssertEqual(t, due == nil, true)

		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, end, 1, now.Add(-2*testGraceDay))
		due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, due != nil, true)
		connect.AssertEqual(t, due.DowngradeTime.UnixMilli(), downgradeTime.UnixMilli())
		connect.AssertEqual(t, due.DeletionId, DowngradeGraceDeletionId(networkId, downgradeTime))
		// a second network ending earlier: the list pages one row at a time, earliest end first, to its end
		earlierId, _ := testingFallenNetwork(t, ctx)
		Testing_SetNetworkDowngradeGraceDue(ctx, earlierId, NetworkDowngradeGraceKindLapse, end.Add(-time.Hour), 1, now.Add(-2*testGraceDay))
		listed := []server.Id{}
		var after *DowngradeGraceDueCursor
		for {
			dues, next, err := ListDowngradeGraceDeleteDue(ctx, now, after, 1, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(dues) <= 1, true)
			for _, due := range dues {
				if due.NetworkId == networkId || due.NetworkId == earlierId {
					listed = append(listed, due.NetworkId)
				}
			}
			if next == nil {
				break
			}
			after = next
		}
		connect.AssertEqual(t, listed, []server.Id{earlierId, networkId})

		// another fall's deletion is not this one's
		due, _ = CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime.Add(-time.Hour), now, nil)
		connect.AssertEqual(t, due == nil, true)

		// the id: SHA-256's first 16 bytes over the domain, the network and the fall's ms
		hash := sha256.Sum256(append(append([]byte("UR downgrade grace"), networkId.Bytes()...), testingBigEndianMs(downgradeTime)...))
		id := DowngradeGraceDeletionId(networkId, downgradeTime)
		connect.AssertEqual(t, id[:], hash[:16])

		// paid again: not due, the payment's commit cleared the grace though its deletion was due, and the end
		// changes nothing of the row it left
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Minute), now.AddDate(0, 1, 0))
		due, _ = CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
		connect.AssertEqual(t, due == nil, true)
		paid := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, paid.endTime == nil, true)
		finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, 0, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, false)
		connect.AssertEqual(t, testingGraceRowText(testingGraceRow(t, ctx, networkId)), testingGraceRowText(paid))
		// nor is its hosted log removed, with no head row or with one
		ended, err := DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)
	})
}

func testingBigEndianMs(at time.Time) []byte {
	ms := uint64(at.UnixMilli())
	out := make([]byte, 8)
	for i := 7; 0 <= i; i -= 1 {
		out[i] = byte(ms)
		ms >>= 8
	}
	return out
}

func TestDowngradeGraceDeleteFinishCopiesTheHeadIntoAHoldAndClears(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		requireLegalHoldTables(t)
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		now := server.NowUtc()
		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindChosen, now.Add(-time.Hour), 1, now.Add(-2*testGraceDay))
		chain := sha256.Sum256([]byte("head"))
		_, err := AdvanceNetworkAclHead(ctx, networkId, 9, chain[:], true)
		connect.AssertEqual(t, err, nil)
		caseId := testRetentionHold(t, ctx, networkId, now.Add(-testGraceDay), now.Add(30*testGraceDay))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET stored_byte_count = 4096, storage_over = true WHERE network_id = $1`, networkId))
		})
		ended, err := DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)

		// a head that moved since the caller read the repos: nothing changes
		finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, 8, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, false)
		head, err := GetNetworkAclHead(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, head.Version, uint64(9))
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime != nil, true)

		finished, err = FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, 9, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, true)
		head, err = GetNetworkAclHead(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, head == nil, true)
		row := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.endTime == nil, true)
		connect.AssertEqual(t, row.warnedLeadDays == nil, true)
		// from then storage counts nothing for the network
		connect.AssertEqual(t, row.storedByteCount, int64(0))
		var storageOver bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT storage_over FROM network_quota_state WHERE network_id = $1`, networkId).Scan(&storageOver))
		})
		connect.AssertEqual(t, storageOver, false)
		// the hosted log reads as removed after this fall, and not after another
		ended, err = DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		ended, err = DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime.Add(-time.Hour))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)

		var copied []byte
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT copied_rows FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part = 1`, networkId, caseId).Scan(&copied))
		})
		header, lines, err := ReadHoldCopyPart(copied, DefaultAbuseHoldCopySettings())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, header.Table, "network_acl_head")
		connect.AssertEqual(t, len(lines), 1)

		// a second end changes nothing
		finished, err = FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, 0, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, false)

		// paid again: what its stores hold is a paying network's
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Minute), now.AddDate(0, 1, 0))
		ended, err = DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)
	})
}

// The pass's QueueDelete queues through what taskworker set, in the pass's transaction, and refuses with nothing set.
func TestDowngradeGraceDeleteQueueRefusesUntilSet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		previous := downgradeGraceDeleteQueue.Load()
		defer downgradeGraceDeleteQueue.Store(previous)

		SetDowngradeGraceDeleteQueue(nil)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, QueueDowngradeGraceDelete(ctx, tx, networkId, nil), ErrDowngradeGraceDeleteUnavailable)
		})
		queued := []server.Id{}
		refusal := errors.New("refused")
		SetDowngradeGraceDeleteQueue(func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error {
			queued = append(queued, networkId)
			if 1 < len(queued) {
				return refusal
			}
			return nil
		})
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, QueueDowngradeGraceDelete(ctx, tx, networkId, nil), nil)
			connect.AssertEqual(t, QueueDowngradeGraceDelete(ctx, tx, networkId, nil), refusal)
		})
		connect.AssertEqual(t, queued, []server.Id{networkId, networkId})
	})
}

// A network's sidecars list in id order a page at a time, revoked ones among them, and another network's never.
func TestDowngradeGraceDeleteListsANetworksSidecarsByPage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg1Linked() {
			t.Skip("sidecar identities are MG1's")
		}
		ctx := t.Context()
		networkId, otherNetworkId := server.NewId(), server.NewId()
		sidecarIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		server.Tx(ctx, func(tx server.PgTx) {
			for index, sidecarId := range sidecarIds {
				status := "active"
				if index == 1 {
					status = "revoked"
				}
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, $4, $5, $6)
				`, sidecarId, networkId, bridge.TestSigningKey(sidecarId.String()).PublicKey(), SidecarIdentityAlgDouble, status, server.NowUtc()))
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, $4, 'active', $5)
			`, server.NewId(), otherNetworkId, bridge.TestSigningKey("another network's device").PublicKey(), SidecarIdentityAlgDouble, server.NowUtc()))
		})
		listed := []server.Id{}
		var after *server.Id
		for {
			page, err := ListNetworkSidecarIds(ctx, networkId, after, 2)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(page) <= 2, true)
			if len(page) == 0 {
				break
			}
			listed = append(listed, page...)
			after = &page[len(page)-1]
		}
		connect.AssertEqual(t, len(listed), 3)
		for _, sidecarId := range sidecarIds {
			connect.AssertEqual(t, slices.Contains(listed, sidecarId), true)
		}
		connect.AssertEqual(t, slices.IsSortedFunc(listed, func(a server.Id, b server.Id) int { return slices.Compare(a.Bytes(), b.Bytes()) }), true)
		// the Redis keys api keeps for the log: four in {acl_}'s slot, and {scf_}
		connect.AssertEqual(t, len(NetworkLogKeys(networkId)), 5)
	})
}
