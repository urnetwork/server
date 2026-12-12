package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The durable idempotency records' retention
// (model.RemoveExpiredHttpIdempotencyRecords): the money routes' keyed
// requests' claims and answers past their expire_time answer nothing, and go
// in batches, oldest first. One chain: a run that caught up starts again an
// hour later, one that left due rows a minute later. Deletes are
// urnetwork_retention_deleted_rows_total{table="http_idempotency_record"}.

type RemoveExpiredHttpIdempotencyRecordsArgs struct {
}

type RemoveExpiredHttpIdempotencyRecordsResult struct {
	RemovedCount int64 `json:"removed_count,omitempty"`
	// the run left records past their expiry
	More bool `json:"more,omitempty"`
}

// Starts the chain. A pending chain keeps its schedule: a run once key merges.
func ScheduleRemoveExpiredHttpIdempotencyRecords(clientSession *session.ClientSession, tx server.PgTx) {
	settings := model.DefaultHttpIdempotencyRecordRetentionSettings()
	scheduleRemoveExpiredHttpIdempotencyRecords(clientSession, tx, server.NowUtc().Add(settings.StartDelay), settings)
}

// Schedules the chain's next run at runAt, in tx.
func scheduleRemoveExpiredHttpIdempotencyRecords(
	clientSession *session.ClientSession,
	tx server.PgTx,
	runAt time.Time,
	settings *model.HttpIdempotencyRecordRetentionSettings,
) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredHttpIdempotencyRecords,
		&RemoveExpiredHttpIdempotencyRecordsArgs{},
		clientSession,
		task.RunOnce("remove_expired_http_idempotency_records"),
		task.RunAt(runAt),
		task.MaxTime(settings.TaskMaxTime),
	)
}

// One run: deletes the records past their expiry, up to the settings' budget.
func RemoveExpiredHttpIdempotencyRecords(
	removeExpiredHttpIdempotencyRecords *RemoveExpiredHttpIdempotencyRecordsArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredHttpIdempotencyRecordsResult, error) {
	removedCount, more, err := model.RemoveExpiredHttpIdempotencyRecords(
		clientSession.Ctx,
		server.NowUtc(),
		model.DefaultHttpIdempotencyRecordRetentionSettings(),
	)
	if err != nil {
		// every batch before the failed one committed; the retry continues
		return nil, err
	}
	if glog.V(1) {
		glog.Infof("[http_idempotency_record]removed %d expired records, more=%t\n", removedCount, more)
	}
	return &RemoveExpiredHttpIdempotencyRecordsResult{
		RemovedCount: removedCount,
		More:         more,
	}, nil
}

// A run that left due rows continues after the settings' MoreInterval.
func RemoveExpiredHttpIdempotencyRecordsPost(
	removeExpiredHttpIdempotencyRecords *RemoveExpiredHttpIdempotencyRecordsArgs,
	removeExpiredHttpIdempotencyRecordsResult *RemoveExpiredHttpIdempotencyRecordsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := model.DefaultHttpIdempotencyRecordRetentionSettings()
	runAt := server.NowUtc().Add(settings.RunInterval)
	if removeExpiredHttpIdempotencyRecordsResult.More {
		runAt = server.NowUtc().Add(settings.MoreInterval)
	}
	scheduleRemoveExpiredHttpIdempotencyRecords(clientSession, tx, runAt, settings)
	return nil
}
