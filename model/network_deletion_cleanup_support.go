package model

// The support conversation of a deleted account (sidecar DESIGN-COMPUTE.md §28.12). The account's own feedback goes at
// once, and so does this: every message, reply, file and log of the deleted network, and of the deleted person in the
// Teams they were in, with the entry's id and status. The files' bytes go through the feedback service's own queue
// (feedback/attachment_cleanup.go), which its sweep empties: the queue's row holds an object key and a time alone.
//
// A Team keeps what its other members wrote, and an error report of its devices, which names no member. Entries in a
// network that a live preservation hold covers wait for the hold's end, as the rest of a held network does.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The member ids of a person who is being deleted, which their entries in Teams carry: read before the memberships go.
func deletedUserMemberIdsInTx(ctx context.Context, tx server.PgTx, userId server.Id) []server.Id {
	memberIds := []server.Id{}
	if !server.SidecarMg6Linked() || !server.SidecarMgF1Linked() {
		return memberIds
	}
	result, err := tx.Query(ctx, `SELECT member_id FROM network_member WHERE user_id = $1 ORDER BY member_id`, userId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			server.Raise(result.Scan(&memberId))
			memberIds = append(memberIds, memberId)
		}
	})
	return memberIds
}

const deletedSupportEntryMatchSql = `
	(network_id = ANY($1) OR product = 'urnetwork' AND member_id = ANY($2))
`

// Removes one batch of the support entries of networkId, when it is gone, and of memberIds. full says that another
// batch may be left, waits that a hold keeps some.
func removeDeletedSupportEntries(
	ctx context.Context,
	networkIds []server.Id,
	memberIds []server.Id,
	now time.Time,
	settings *DeletedNetworkCleanupSettings,
	cleanupResult *DeletedNetworkCleanupResult,
) (full bool, waits bool) {
	if !server.SidecarMgF1Linked() || len(networkIds) == 0 && len(memberIds) == 0 {
		return
	}
	heldIds := []server.Id{}
	for networkId := range HeldNetworkIds(ctx, now) {
		heldIds = append(heldIds, networkId)
	}
	var count int64
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		full, waits, count = false, false, 0
		gone := goneDeletedNetworkIdsInTx(ctx, tx, networkIds)
		args := []any{idStrings(gone), idStrings(memberIds), idStrings(heldIds)}
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM feedback_entry WHERE `+deletedSupportEntryMatchSql+` AND network_id = ANY($3))`,
			args...,
		).Scan(&waits))
		entryIds := []int64{}
		result, err := tx.Query(
			ctx,
			`
				SELECT entry_id FROM feedback_entry
				WHERE `+deletedSupportEntryMatchSql+` AND network_id <> ALL($3)
				ORDER BY entry_id
				LIMIT $4
				FOR UPDATE
			`,
			append(args, settings.rowBatchCount())...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var entryId int64
				server.Raise(result.Scan(&entryId))
				entryIds = append(entryIds, entryId)
			}
		})
		if len(entryIds) == 0 {
			return
		}
		// the keys are queued in the commit that ends access to the files
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO feedback_blob_cleanup (blob_key, due_time, uploading)
				SELECT blob_key, $2, false FROM feedback_attachment WHERE entry_id = ANY($1) AND removed_time IS NULL
				ON CONFLICT (blob_key) DO UPDATE SET uploading = false,
					due_time = LEAST(feedback_blob_cleanup.due_time, EXCLUDED.due_time)
			`,
			entryIds,
			now.UTC(),
		))
		// the conversation's place counter goes with its last entry here
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM feedback_thread
				WHERE (product, member_id) IN (SELECT product, member_id FROM feedback_entry WHERE entry_id = ANY($1) AND member_id IS NOT NULL)
			`,
			entryIds,
		))
		for _, table := range []string{"feedback_attachment", "feedback_event", "feedback_coalesced_ref", "feedback_entry"} {
			tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM `+table+` WHERE entry_id = ANY($1)`, entryIds))
			count = tag.RowsAffected()
		}
		full = settings.rowBatchCount() <= len(entryIds)
	}, server.TxReadCommitted, server.TxLockTimeout(settings.LockTimeout))
	cleanupResult.add("feedback_entry", count)
	return
}
