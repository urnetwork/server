package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// Registration v2 (controller/st_client_key_registration_v2.go,
// docs/operations/client-key-registration-v2.md): the re-issue steps every
// live v1 key history to v2 once st.yml's client_key_registration_v2_from_epoch
// is reached, and the v1 purge deletes stepped histories' v1 generations 22
// days later, once st.yml's client_key_registration_v1_purge is set. Both
// tasks idle while their keys are off.

// bounds a stranded claim; one page is well under it
const clientKeyRegistrationV2TaskMaxTime = 15 * time.Minute

type ReissueStClientKeyHistoryV2Args struct {
	Cursor server.Id `json:"cursor"`
}

type ReissueStClientKeyHistoryV2Result struct {
	Cursor server.Id `json:"cursor"`
	// registration v2 is on at the current boundary
	Active bool `json:"active"`
	// the page ended a pass
	Done bool `json:"done"`
}

func ScheduleReissueStClientKeyHistoryV2(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleReissueStClientKeyHistoryV2(clientSession, tx, &ReissueStClientKeyHistoryV2Args{}, server.NowUtc().Add(5*time.Minute))
}

func scheduleReissueStClientKeyHistoryV2(clientSession *session.ClientSession, tx server.PgTx, args *ReissueStClientKeyHistoryV2Args, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		ReissueStClientKeyHistoryV2,
		args,
		clientSession,
		task.RunOnce("reissue_st_client_key_history_v2"),
		task.RunAt(runAt),
		task.MaxTime(clientKeyRegistrationV2TaskMaxTime),
	)
}

// One page of the re-issue. A failed page is retried from its cursor.
func ReissueStClientKeyHistoryV2(
	reissue *ReissueStClientKeyHistoryV2Args,
	clientSession *session.ClientSession,
) (*ReissueStClientKeyHistoryV2Result, error) {
	report, cursor, err := controller.StReissueClientKeyHistoryV2(clientSession.Ctx, reissue.Cursor)
	if err != nil {
		return nil, task.WithRetryArgs(err, &ReissueStClientKeyHistoryV2Args{Cursor: reissue.Cursor})
	}
	if report.Active && (0 < report.Reissued || 0 < report.Failed || report.Done) {
		glog.Infof("[ckh]registration v2 re-issue: %d stepped, %d skipped, %d failed, pass done %t\n", report.Reissued, report.Skipped, report.Failed, report.Done)
	}
	return &ReissueStClientKeyHistoryV2Result{Cursor: cursor, Active: report.Active, Done: report.Done}, nil
}

// An active pass continues at once; a finished pass starts over an hour later
// for clients a page failed or a later registration left on v1; an inactive
// switch is checked again every 10 minutes.
func ReissueStClientKeyHistoryV2Post(
	reissue *ReissueStClientKeyHistoryV2Args,
	reissueResult *ReissueStClientKeyHistoryV2Result,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := &ReissueStClientKeyHistoryV2Args{Cursor: reissueResult.Cursor}
	runAt := server.NowUtc().Add(5 * time.Second)
	switch {
	case !reissueResult.Active:
		next, runAt = &ReissueStClientKeyHistoryV2Args{}, server.NowUtc().Add(10*time.Minute)
	case reissueResult.Done:
		next, runAt = &ReissueStClientKeyHistoryV2Args{}, server.NowUtc().Add(1*time.Hour)
	}
	scheduleReissueStClientKeyHistoryV2(clientSession, tx, next, runAt)
	return nil
}

type PurgeStClientKeyHistoryV1Args struct {
	Cursor model.StClientKeyV1PurgeCursor `json:"cursor"`
}

type PurgeStClientKeyHistoryV1Result struct {
	Cursor model.StClientKeyV1PurgeCursor `json:"cursor"`
	// st.yml turns the purge on
	Active bool `json:"active"`
	// the batch ended a pass
	Done bool `json:"done"`
}

func SchedulePurgeStClientKeyHistoryV1(clientSession *session.ClientSession, tx server.PgTx) {
	schedulePurgeStClientKeyHistoryV1(clientSession, tx, &PurgeStClientKeyHistoryV1Args{}, server.NowUtc().Add(5*time.Minute))
}

func schedulePurgeStClientKeyHistoryV1(clientSession *session.ClientSession, tx server.PgTx, args *PurgeStClientKeyHistoryV1Args, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		PurgeStClientKeyHistoryV1,
		args,
		clientSession,
		task.RunOnce("purge_st_client_key_history_v1"),
		task.RunAt(runAt),
		task.MaxTime(clientKeyRegistrationV2TaskMaxTime),
	)
}

// One batch of the v1 purge. A failed batch, which rolled back whole, is
// retried from its cursor.
func PurgeStClientKeyHistoryV1(
	purge *PurgeStClientKeyHistoryV1Args,
	clientSession *session.ClientSession,
) (*PurgeStClientKeyHistoryV1Result, error) {
	report, cursor, active, err := controller.StPurgeClientKeyHistoryV1(clientSession.Ctx, purge.Cursor)
	if err != nil {
		return nil, task.WithRetryArgs(err, &PurgeStClientKeyHistoryV1Args{Cursor: purge.Cursor})
	}
	if 0 < report.PurgedRowCount {
		glog.Infof("[ckh]registration v2 purge: %d v1 registrations of %d stepped histories deleted from %d heads read\n", report.PurgedRowCount, report.DueHeadCount, report.ExaminedHeadCount)
	}
	return &PurgeStClientKeyHistoryV1Result{Cursor: cursor, Active: active, Done: report.Done}, nil
}

// A pass continues every few seconds and starts over a day after it ends, for
// histories that reached the floor since; an inactive purge is checked again
// every hour.
func PurgeStClientKeyHistoryV1Post(
	purge *PurgeStClientKeyHistoryV1Args,
	purgeResult *PurgeStClientKeyHistoryV1Result,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := &PurgeStClientKeyHistoryV1Args{Cursor: purgeResult.Cursor}
	runAt := server.NowUtc().Add(5 * time.Second)
	switch {
	case !purgeResult.Active:
		next, runAt = &PurgeStClientKeyHistoryV1Args{}, server.NowUtc().Add(1*time.Hour)
	case purgeResult.Done:
		next, runAt = &PurgeStClientKeyHistoryV1Args{}, server.NowUtc().Add(24*time.Hour)
	}
	schedulePurgeStClientKeyHistoryV1(clientSession, tx, next, runAt)
	return nil
}
