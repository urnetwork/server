// Run mail record checks in bounded passes and schedule the next batch through the task queue.
package work

import (
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// A retry carries the same cutoff. The pass does not repair a partial fleet.
type MailRecordsArgs struct {
	Pass *model.MailDnsPass `json:"pass,omitempty"`
}

// Carry the continuation state and failure signal to the scheduling step.
type MailRecordsResult struct {
	Pass   *model.MailDnsPass `json:"pass,omitempty"`
	Failed bool               `json:"failed"`
}

// Queue a pass at the requested time only when the mail DNS tables are linked.
func scheduleMailRecords(clientSession *session.ClientSession, tx server.PgTx, pass *model.MailDnsPass, runAt time.Time, limits *model.MailDnsSettings) {
	if !server.SidecarMailDnsLinked() {
		return
	}
	task.ScheduleTaskInTx(tx, MailRecords, &MailRecordsArgs{Pass: pass}, clientSession,
		task.RunOnce("mail_records"), task.RunAt(runAt), task.MaxTime(limits.WorkerTimeout))
}

// Begin a fresh pass at the current server time.
func ScheduleMailRecords(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleMailRecords(clientSession, tx, nil, server.NowUtc(), model.DefaultMailDnsSettings())
}

// Run the worker against the configured DNS root when the required schema is available.
func MailRecords(args *MailRecordsArgs, clientSession *session.ClientSession) (*MailRecordsResult, error) {
	root := model.DnsUserRoot()
	if !server.SidecarMailDnsLinked() || root == "" {
		return &MailRecordsResult{}, nil
	}
	job := model.NewMailDnsJob(model.NewMailDnsReader(root))
	pass, err := job.Run(clientSession.Ctx, root, args.Pass, server.NowUtc())
	if err != nil {
		glog.Warningf("[maildns] mail records pass will retry\n")
	}
	return &MailRecordsResult{Pass: pass, Failed: err != nil}, nil
}

// Continue a partial pass promptly and delay the next poll after completion or failure.
func MailRecordsPost(args *MailRecordsArgs, result *MailRecordsResult, clientSession *session.ClientSession, tx server.PgTx) error {
	limits := model.DefaultMailDnsSettings()
	now := server.NowUtc()
	if result.Pass == nil || result.Failed {
		now = now.Add(limits.PollInterval)
	}
	scheduleMailRecords(clientSession, tx, result.Pass, now, limits)
	return nil
}
