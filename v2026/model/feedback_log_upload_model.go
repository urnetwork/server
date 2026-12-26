package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// at most one log upload per network per rate period
const FeedbackLogUploadRatePeriod = 5 * time.Minute

// How long an upload's metadata row is kept after its upload_time: as long as
// the log file it describes (controller.FeedbackLogRetention). The rate limit
// reads only the current FeedbackLogUploadRatePeriod. Nothing on the server
// knows whether a support case is still open, so no row is kept longer; the
// support tooling copies what a case needs while the row exists.
const FeedbackLogUploadRetention = 7 * 24 * time.Hour

// feedback_log_upload holds a row per accepted upload and no index on
// upload_time; its rows number in the hundreds, so its expired rows are found by
// a scan.
var feedbackLogUploadRetention = newScannedRetention(RetentionTableFeedbackLogUpload, "upload_time")

// The most due rows one probe counts.
const feedbackLogUploadDueProbeLimit = 10000

// Removes the upload rows from before minTime, then counts the rows still due
// (at most feedbackLogUploadDueProbeLimit) as the table's due rows: deletes
// are urnetwork_retention_deleted_rows_total{table="feedback_log_upload"}, and
// the two are the warp RetentionStalled alert.
func RemoveExpiredFeedbackLogUploads(ctx context.Context, minTime time.Time) (removedCount int64) {
	removedCount, _ = feedbackLogUploadRetention.RemoveBefore(ctx, minTime, retentionBatchSize, time.Now().Add(retentionRunBudget))
	var dueCount int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT count(*) FROM (
					SELECT 1 FROM feedback_log_upload WHERE upload_time < $1 LIMIT $2
				) due
			`,
			minTime.UTC(),
			feedbackLogUploadDueProbeLimit,
		).Scan(&dueCount))
	})
	recordRetentionDueRows(RetentionTableFeedbackLogUpload, dueCount, time.Now())
	return
}

type CreateFeedbackLogUploadArgs struct {
	FeedbackId  server.Id
	NetworkId   server.Id
	UserId      server.Id
	ClientId    *server.Id
	ContentType string
	Now         time.Time
	// the largest body an upload stores: an earlier attempt of the feedback
	// that read more was refused for its size, which is final, and keeps the
	// bucket. Zero retries only an attempt that has read nothing yet.
	MaxByteCount int64
}

// CreateFeedbackLogUpload records the metadata row for one upload attempt.
// `allowed` is false when another feedback's upload holds the network's
// current rate bucket, in which case no row is written. An upload of the
// feedback that holds the bucket is allowed under that row: the retry of an
// upload that was cut off, or that is still running, does not lose to its
// own bucket. Its attempts are bounded by what each must send, not by count.
// An attempt refused for its size keeps the bucket (MaxByteCount). A feedback
// whose upload finished is answered before this (FeedbackLogUploaded).
func CreateFeedbackLogUpload(
	ctx context.Context,
	createFeedbackLogUpload CreateFeedbackLogUploadArgs,
) (feedbackLogUploadId server.Id, allowed bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		allowed = false
		rateBucket := createFeedbackLogUpload.Now.Unix() / int64(FeedbackLogUploadRatePeriod/time.Second)
		// the update changes nothing: it returns the row the feedback holds
		// the bucket under, and no row for another feedback's
		result, err := tx.Query(
			ctx,
			`
				INSERT INTO feedback_log_upload
				(
					feedback_log_upload_id,
					feedback_id,
					network_id,
					user_id,
					client_id,
					upload_time,
					rate_bucket,
					content_type
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (network_id, rate_bucket) DO UPDATE
				SET feedback_id = feedback_log_upload.feedback_id
				WHERE
					feedback_log_upload.feedback_id = EXCLUDED.feedback_id AND
					feedback_log_upload.byte_count <= $9
				RETURNING feedback_log_upload_id
			`,
			server.NewId(),
			&createFeedbackLogUpload.FeedbackId,
			&createFeedbackLogUpload.NetworkId,
			&createFeedbackLogUpload.UserId,
			createFeedbackLogUpload.ClientId,
			createFeedbackLogUpload.Now.UTC(),
			rateBucket,
			createFeedbackLogUpload.ContentType,
			createFeedbackLogUpload.MaxByteCount,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&feedbackLogUploadId))
				allowed = true
			}
		})
	})
	return
}

// FeedbackLogUploaded is whether an upload of the feedback's log file
// finished. Its retry after a lost answer is then answered as done, and
// neither uploads again nor spends the network's rate bucket.
func FeedbackLogUploaded(ctx context.Context, networkId server.Id, feedbackId server.Id) (uploaded bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM feedback_log_upload
					WHERE network_id = $1 AND feedback_id = $2 AND complete
				)
			`,
			networkId,
			feedbackId,
		).Scan(&uploaded))
	})
	return
}

// FinishFeedbackLogUpload records how many bytes the upload body carried.
// `complete` is false when the body was cut off by an error or exceeded the
// upload size limit. A finished row stays finished: two attempts of one
// feedback can share a row (CreateFeedbackLogUpload), and the one that was
// cut off may finish last.
func FinishFeedbackLogUpload(
	ctx context.Context,
	feedbackLogUploadId server.Id,
	byteCount int64,
	complete bool,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := tx.Exec(
			ctx,
			`
				UPDATE feedback_log_upload
				SET
					byte_count = CASE WHEN complete THEN byte_count ELSE $2 END,
					complete = complete OR $3
				WHERE feedback_log_upload_id = $1
			`,
			&feedbackLogUploadId,
			byteCount,
			complete,
		)
		server.Raise(err)
	})
}

type FeedbackLogUpload struct {
	FeedbackLogUploadId server.Id
	FeedbackId          server.Id
	NetworkId           server.Id
	UserId              server.Id
	ClientId            *server.Id
	UploadTime          time.Time
	ContentType         string
	ByteCount           int64
	Complete            bool
}

func GetFeedbackLogUploads(
	ctx context.Context,
	networkId server.Id,
) (feedbackLogUploads []*FeedbackLogUpload) {
	server.Tx(ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			ctx,
			`
				SELECT
					feedback_log_upload_id,
					feedback_id,
					network_id,
					user_id,
					client_id,
					upload_time,
					content_type,
					byte_count,
					complete
				FROM feedback_log_upload
				WHERE network_id = $1
				ORDER BY upload_time DESC
			`,
			&networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				feedbackLogUpload := &FeedbackLogUpload{}
				server.Raise(
					result.Scan(
						&feedbackLogUpload.FeedbackLogUploadId,
						&feedbackLogUpload.FeedbackId,
						&feedbackLogUpload.NetworkId,
						&feedbackLogUpload.UserId,
						&feedbackLogUpload.ClientId,
						&feedbackLogUpload.UploadTime,
						&feedbackLogUpload.ContentType,
						&feedbackLogUpload.ByteCount,
						&feedbackLogUpload.Complete,
					),
				)
				feedbackLogUploads = append(feedbackLogUploads, feedbackLogUpload)
			}
		})
	})
	return
}
