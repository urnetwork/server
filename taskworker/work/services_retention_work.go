package work

import (
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The Services form's retention (model.RemoveExpiredServicesRequests): a request
// goes 12 months after it was sent (owner decision 1140, 2026-12-23), from
// services_lead and services_inquiry, in batches, oldest first. One chain: a run
// that caught up starts again a day later, one that left due rows a minute later.
// Deletes are urnetwork_retention_deleted_rows_total{table="services_lead"} and
// {table="services_inquiry"}.
//
// A legal hold can't apply to these rows, since they name no network, and the
// copy of each request in the sales Slack channel isn't reached by this
// (model/services_retention_model.go says both in full).

type RemoveExpiredServicesRequestsArgs struct {
}

type RemoveExpiredServicesRequestsResult struct {
	// found due before the first batch, and deleted
	LeadDueCount    int64 `json:"lead_due_count,omitempty"`
	LeadCount       int64 `json:"lead_count,omitempty"`
	InquiryDueCount int64 `json:"inquiry_due_count,omitempty"`
	InquiryCount    int64 `json:"inquiry_count,omitempty"`
	// the run left requests past their 12 months
	More bool `json:"more,omitempty"`
}

// Starts the chain. A pending chain keeps its schedule: a run once key merges.
func ScheduleRemoveExpiredServicesRequests(clientSession *session.ClientSession, tx server.PgTx) {
	settings := model.DefaultServicesRetentionSettings()
	scheduleRemoveExpiredServicesRequests(clientSession, tx, server.NowUtc().Add(settings.StartDelay), settings)
}

// Schedules the chain's next run at runAt, in tx.
func scheduleRemoveExpiredServicesRequests(
	clientSession *session.ClientSession,
	tx server.PgTx,
	runAt time.Time,
	settings *model.ServicesRetentionSettings,
) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredServicesRequests,
		&RemoveExpiredServicesRequestsArgs{},
		clientSession,
		task.RunOnce("remove_expired_services_requests"),
		task.RunAt(runAt),
		task.MaxTime(settings.TaskMaxTime),
	)
}

// One run: deletes the requests past their 12 months, up to the settings' budget.
func RemoveExpiredServicesRequests(
	removeExpiredServicesRequests *RemoveExpiredServicesRequestsArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredServicesRequestsResult, error) {
	result, err := model.RemoveExpiredServicesRequests(
		clientSession.Ctx,
		server.NowUtc(),
		model.DefaultServicesRetentionSettings(),
	)
	if err != nil {
		// every batch before the failed one committed; the retry continues
		return nil, err
	}
	if 0 < result.LeadCount+result.InquiryCount {
		glog.Infof("[services]deleted %d leads and %d inquiries past their retention, more=%t\n", result.LeadCount, result.InquiryCount, result.More)
	}
	return &RemoveExpiredServicesRequestsResult{
		LeadDueCount:    result.LeadDueCount,
		LeadCount:       result.LeadCount,
		InquiryDueCount: result.InquiryDueCount,
		InquiryCount:    result.InquiryCount,
		More:            result.More,
	}, nil
}

// A run that left due rows continues after the settings' MoreInterval.
func RemoveExpiredServicesRequestsPost(
	removeExpiredServicesRequests *RemoveExpiredServicesRequestsArgs,
	removeExpiredServicesRequestsResult *RemoveExpiredServicesRequestsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := model.DefaultServicesRetentionSettings()
	runAt := server.NowUtc().Add(settings.RunInterval)
	if removeExpiredServicesRequestsResult.More {
		runAt = server.NowUtc().Add(settings.MoreInterval)
	}
	scheduleRemoveExpiredServicesRequests(clientSession, tx, runAt, settings)
	return nil
}
