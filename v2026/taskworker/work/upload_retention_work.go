package work

// The hourly retention of what users upload with feedback and crash reports:
// the feedback_log_upload rows past model.FeedbackLogUploadRetention (7 days),
// then the log zips under logs/ past controller.FeedbackLogRetention (7 days)
// and the crash reports under crash/ past their 30 days, which the upload
// reaper removes from MinIO whether or not MinIO's own lifecycle scanner runs
// (controller/blob_reaper.go). Deleted rows are
// urnetwork_retention_deleted_rows_total{table="feedback_log_upload"}; removed
// objects are urnetwork_blob_reaper_deleted_objects_total{prefix}, and what
// each run leaves is exported for three runs (controller/blob_reaper_metrics.go).

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const removeExpiredUploadsTaskKey = "remove_expired_uploads"

// The tunables of the upload retention.
type RemoveExpiredUploadsSettings struct {
	// Time between runs.
	Cadence time.Duration
	// The longest one run may take.
	MaxTime time.Duration
	// How long a run's observation of each prefix is exported: three runs, so
	// one late or failed run leaves no gap.
	ObservationTtl time.Duration
	// The bounds of the upload reaper's run.
	Reap *controller.BlobReapSettings
}

func DefaultRemoveExpiredUploadsSettings() *RemoveExpiredUploadsSettings {
	return &RemoveExpiredUploadsSettings{
		Cadence:        time.Hour,
		MaxTime:        10 * time.Minute,
		ObservationTtl: 3 * time.Hour,
		Reap:           controller.DefaultBlobReapSettings(),
	}
}

// Replaced by tests.
var removeExpiredUploadsSettingsFunc = DefaultRemoveExpiredUploadsSettings

type RemoveExpiredUploadsArgs struct {
}

// What one run did.
type RemoveExpiredUploadsResult struct {
	FeedbackLogUploadRows int64 `json:"feedback_log_upload_rows,omitempty"`
	// objects removed by prefix
	RemovedObjects map[string]int `json:"removed_objects,omitempty"`
	// objects left past their retention by prefix
	ExpiredObjectsLeft map[string]int `json:"expired_objects_left,omitempty"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its earlier time.
func ScheduleRemoveExpiredUploads(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleRemoveExpiredUploadsAt(clientSession, tx, server.NowUtc().Add(removeExpiredUploadsSettingsFunc().Cadence))
}

func scheduleRemoveExpiredUploadsAt(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredUploads,
		&RemoveExpiredUploadsArgs{},
		clientSession,
		task.RunOnce(removeExpiredUploadsTaskKey),
		task.RunAt(runAt),
		task.MaxTime(removeExpiredUploadsSettingsFunc().MaxTime),
	)
}

// Removes the expired upload rows, then reaps each upload prefix whose store
// is on. A prefix's failure is logged and left to the next run; it never fails
// the task, whose deletes have committed.
func RemoveExpiredUploads(
	removeExpiredUploads *RemoveExpiredUploadsArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredUploadsResult, error) {
	settings := removeExpiredUploadsSettingsFunc()
	ctx := clientSession.Ctx
	now := server.NowUtc()
	result := &RemoveExpiredUploadsResult{
		RemovedObjects:     map[string]int{},
		ExpiredObjectsLeft: map[string]int{},
	}
	result.FeedbackLogUploadRows = model.RemoveExpiredFeedbackLogUploads(ctx, now.Add(-model.FeedbackLogUploadRetention))
	if 0 < result.FeedbackLogUploadRows {
		glog.Infof("[uploadret]removed %d feedback log upload rows\n", result.FeedbackLogUploadRows)
	}
	for _, reap := range controller.ReapUploadedBlobs(ctx, now, settings.Reap, settings.ObservationTtl) {
		result.RemovedObjects[reap.Prefix] = reap.Removed
		result.ExpiredObjectsLeft[reap.Prefix] = reap.Expired - reap.Removed
	}
	return result, nil
}

// Schedules the next run one cadence after this one.
func RemoveExpiredUploadsPost(
	removeExpiredUploads *RemoveExpiredUploadsArgs,
	removeExpiredUploadsResult *RemoveExpiredUploadsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleRemoveExpiredUploadsAt(clientSession, tx, server.NowUtc().Add(removeExpiredUploadsSettingsFunc().Cadence))
	return nil
}
