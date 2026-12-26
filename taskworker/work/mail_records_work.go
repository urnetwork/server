// Run mail record checks in bounded passes and schedule the next batch through the task queue.
package work

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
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
	// Read the same sending addresses as the DNS host. Without configured
	// validators the job still performs its local checks and backfill.
	var reader model.MailDnsReader
	if settings, err := dnshost.LoadHostDnsSettings(); err == nil {
		reader = model.MailDnsReaderFor(root, settings)
	}
	job := model.NewMailDnsJob(reader)
	job.Interfaces = mailRecordInterfaces
	pass, err := job.Run(clientSession.Ctx, root, args.Pass, server.NowUtc())
	if err != nil {
		glog.Warningf("[maildns] mail records pass will retry: %s\n", mailRecordsFailureKind(err))
	}
	return &MailRecordsResult{Pass: pass, Failed: err != nil}, nil
}

// What failed a pass, as its log line names it: the zone's refusal, the database's code or the error's type. The error's
// own text can hold a customer's zone or host, so it stays out of the log.
func mailRecordsFailureKind(err error) string {
	for _, refusal := range []error{
		dnsservice.ErrDnsRestoring, dnsservice.ErrDnsRootUnknown, dnsservice.ErrDnsVersionConflict, dnsservice.ErrDnsZoneLint,
		model.ErrDnsZoneSuspended, model.ErrDnsHostSuspended, model.ErrDnsZoneUnlabeled, model.ErrDnsOwnerOutsideZone,
		context.DeadlineExceeded, context.Canceled,
	} {
		if errors.Is(err, refusal) {
			return refusal.Error()
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "database error " + pgErr.Code
	}
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	return fmt.Sprintf("%T", err)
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

// Read the installed inventory only for strict mail. Missing or malformed
// inventory withholds the address sets without exposing configuration details.
func mailRecordInterfaces(routerPort int) (interfaces []server.ServicesMailInterface) {
	server.HandleError(func() {
		resource, err := server.Vault.SimpleResource("services.yml")
		if err != nil {
			return
		}
		data, err := resource.BytesE()
		if err != nil {
			return
		}
		if active, err := server.ParseServicesMailInterfaces(data, routerPort); err == nil {
			interfaces = active
		}
	}, func(err error) {
		interfaces = nil
	})
	return
}
