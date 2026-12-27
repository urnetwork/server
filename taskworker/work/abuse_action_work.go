package work

import (
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// §21's action pass (ABUSE-M5-05): each minute, finishes the actions and lifts
// whose effect or off-site record is owed, after a crash between commit and
// either step or a step that failed (controller.RetryOwedAbuseActions), then
// lifts the actions whose own end has passed (controller.LiftEndedAbuseActions).
// A pass whose time ended among the owed actions leaves the next one, in its
// args, where to go on.
// A binary that does not link MG5 neither schedules it nor, should an older row
// run, does anything.

type AbuseActionPassArgs struct {
	// The owed action this pass goes on after. nil: from the oldest.
	OwedAfter *model.AbuseActionCursor `json:"owed_after,omitempty"`
}

type AbuseActionPassResult struct {
	AppliedCount int `json:"applied_count"`
	MailedCount  int `json:"mailed_count"`
	OwedCount    int `json:"owed_count"`
	// what the next pass's args take
	OwedAfter *model.AbuseActionCursor `json:"owed_after,omitempty"`
	// actions lifted because the end a person gave them has passed
	EndedCount int `json:"ended_count"`
}

// Schedules the next pass one ActionPassInterval from now, once, from the oldest
// owed action; one already scheduled keeps its args. A binary that does not
// link MG5 schedules nothing, so a release build keeps no task rescheduling
// itself each minute for tables it lacks.
func ScheduleAbuseActionPass(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleAbuseActionPass(clientSession, tx, nil)
}

func scheduleAbuseActionPass(clientSession *session.ClientSession, tx server.PgTx, owedAfter *model.AbuseActionCursor) {
	if !server.SidecarMg5Linked() {
		return
	}
	settings := model.DefaultAbuseSettings()
	task.ScheduleTaskInTx(
		tx,
		AbuseActionPass,
		&AbuseActionPassArgs{OwedAfter: owedAfter},
		clientSession,
		task.RunOnce("abuse_action_pass"),
		task.RunAt(server.NowUtc().Add(settings.ActionPassInterval)),
		task.MaxTime(settings.ActionPassTaskMaxTime),
	)
}

// One pass, each of its halves bounded by ActionPassMaxTime.
func AbuseActionPass(
	abuseActionPass *AbuseActionPassArgs,
	clientSession *session.ClientSession,
) (*AbuseActionPassResult, error) {
	now := server.NowUtc()
	settings := model.DefaultAbuseSettings()
	after := model.AbuseActionCursor{}
	if abuseActionPass.OwedAfter != nil {
		after = *abuseActionPass.OwedAfter
	}
	result := controller.RetryOwedAbuseActions(clientSession.Ctx, now, after, settings)
	var owedAfter *model.AbuseActionCursor
	if result.Next != (model.AbuseActionCursor{}) {
		owedAfter = &result.Next
	}
	endedCount := controller.LiftEndedAbuseActions(clientSession.Ctx, now, settings)
	if 0 < result.AppliedCount || 0 < result.MailedCount || 0 < endedCount {
		glog.Infof("[abuse]the action pass applied %d effects, mailed %d records and ended %d actions\n", result.AppliedCount, result.MailedCount, endedCount)
	}
	return &AbuseActionPassResult{
		AppliedCount: result.AppliedCount,
		MailedCount:  result.MailedCount,
		OwedCount:    result.OwedCount,
		OwedAfter:    owedAfter,
		EndedCount:   endedCount,
	}, nil
}

// Schedules the next pass, from where this one's time ended.
func AbuseActionPassPost(
	abuseActionPass *AbuseActionPassArgs,
	abuseActionPassResult *AbuseActionPassResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleAbuseActionPass(clientSession, tx, abuseActionPassResult.OwedAfter)
	return nil
}
