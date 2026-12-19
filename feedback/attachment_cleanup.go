// An attachment keeps a cleanup reservation from before the bucket write until its event commits.
// A failed upload or an interrupted request leaves its own key for a later sweep. Deletion and
// retention queue keys in the transaction that clears access, before any calls to the bucket.
package feedback

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Reserve one upload attempt. A retry has another key so a late write cannot replace the accepted bytes.
func (self *FeedbackStore) reserveUpload(ctx context.Context, key string, due time.Time) error {
	return feedbackTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx,
			"INSERT INTO feedback_blob_cleanup (blob_key, due_time, uploading) VALUES ($1, $2, true)",
			key, due.UTC(),
		))
	})
}

// Transfer the uploaded bytes to the attachment in its transaction. A sweep that already claimed
// the key prevents an expired request from linking bytes that might have been removed.
func feedbackAdoptUploadInTx(ctx context.Context, tx server.PgTx, key string) bool {
	tag := server.RaisePgResult(tx.Exec(ctx, "DELETE FROM feedback_blob_cleanup WHERE blob_key = $1 AND uploading", key))
	return tag.RowsAffected() == 1
}

// Mark the keys as due. A service crash between commit and its immediate deletion leaves them here.
func feedbackQueueRemovalInTx(ctx context.Context, tx server.PgTx, keys []string, now time.Time) {
	if len(keys) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO feedback_blob_cleanup (blob_key, due_time, uploading)
		SELECT object_key, $2, false FROM unnest($1::text[]) AS keys(object_key)
		ON CONFLICT (blob_key) DO UPDATE SET uploading = false,
			due_time = LEAST(feedback_blob_cleanup.due_time, EXCLUDED.due_time)
	`, keys, now.UTC()))
}

// A restored cleanup receipt never authorizes removing a currently linked object.
// Claim an expired batch in order. Give the next batch a turn if a bucket remains unavailable.
func feedbackClaimRemovalsInTx(ctx context.Context, tx server.PgTx, settings *FeedbackSettings, now time.Time) []string {
	result, err := tx.Query(ctx, `
		UPDATE feedback_blob_cleanup
		SET uploading = false, due_time = $3
		WHERE blob_key IN (
			SELECT pending.blob_key FROM feedback_blob_cleanup pending
			WHERE pending.due_time <= $1 AND NOT EXISTS (
				SELECT 1 FROM feedback_attachment linked
				WHERE linked.blob_key = pending.blob_key AND linked.removed_time IS NULL
			)
			ORDER BY pending.due_time, pending.blob_key
			LIMIT $2 FOR UPDATE SKIP LOCKED
		)
		RETURNING blob_key
	`, now.UTC(), settings.SweepBatchMaxCount, now.Add(settings.SweepInterval).UTC())
	keys := []string{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var key string
			server.Raise(result.Scan(&key))
			keys = append(keys, key)
		}
	})
	return keys
}

// A bucket delete is idempotent. An uncertain commit here simply leaves more work for a sweep.
func (self *FeedbackStore) confirmRemovals(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return feedbackTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, "DELETE FROM feedback_blob_cleanup WHERE NOT uploading AND blob_key = ANY($1::text[])", keys))
	})
}
