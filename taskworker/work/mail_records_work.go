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

type MailRecordsResult struct {
	Pass   *model.MailDnsPass `json:"pass,omitempty"`
	Failed bool               `json:"failed"`
}

func scheduleMailRecords(clientSession *session.ClientSession, tx server.PgTx, pass *model.MailDnsPass, runAt time.Time) {
	if !server.SidecarMailDnsLinked() {
		return
	}
	task.ScheduleTaskInTx(tx, MailRecords, &MailRecordsArgs{Pass: pass}, clientSession,
		task.RunOnce("mail_records"), task.RunAt(runAt), task.MaxTime(model.DefaultMailDnsSettings().WorkerTimeout))
}

func ScheduleMailRecords(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleMailRecords(clientSession, tx, nil, server.NowUtc())
}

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

func MailRecordsPost(args *MailRecordsArgs, result *MailRecordsResult, clientSession *session.ClientSession, tx server.PgTx) error {
	now := server.NowUtc()
	if result.Pass == nil || result.Failed {
		now = now.Add(model.DefaultMailDnsSettings().PollInterval)
	}
	scheduleMailRecords(clientSession, tx, result.Pass, now)
	return nil
}
