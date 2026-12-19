// One task chain wakes at the next configured UTC admission time. It does
// not send messages, issue invitations or carry network ids.
package controller

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The scheduled instant identifies the programs due together. A late task
// from yesterday cannot consume today's quota.
type EarlyAccessAdmitArgs struct {
	At time.Time `json:"at"`
}

// Aggregate results by program, with no selected accounts.
type EarlyAccessAdmitResult struct {
	Runs []*model.EarlyAccessRun `json:"runs"`
}

// Pick the earliest next run across all configured programs.
func nextEarlyAccessAdmitAt(now time.Time) time.Time {
	config := model.EarlyAccess()
	var next time.Time
	for _, program := range config.Programs() {
		at := dayStart(now).Add(config.Program(program).RunAtUtc)
		if !at.After(now) {
			at = at.AddDate(0, 0, 1)
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next
}

// Without the optional file there is no task.
func ScheduleEarlyAccessAdmit(clientSession *session.ClientSession, tx server.PgTx, now time.Time) {
	at := nextEarlyAccessAdmitAt(now)
	if !at.IsZero() {
		task.ScheduleTaskInTx(tx, EarlyAccessAdmit, &EarlyAccessAdmitArgs{At: at}, clientSession,
			task.RunOnce("early_access_admit"), task.RunAt(at))
	}
}

// Run once for each program due at this instant.
func EarlyAccessAdmit(args *EarlyAccessAdmitArgs, clientSession *session.ClientSession) (*EarlyAccessAdmitResult, error) {
	return earlyAccessAdmitAt(args, clientSession, server.NowUtc())
}

// The clock is explicit so a missed day and midnight are testable.
func earlyAccessAdmitAt(args *EarlyAccessAdmitArgs, clientSession *session.ClientSession, now time.Time) (*EarlyAccessAdmitResult, error) {
	result := &EarlyAccessAdmitResult{}
	start := dayStart(now)
	if now.Before(args.At) || !start.Equal(dayStart(args.At)) {
		return result, nil
	}
	config := model.EarlyAccess()
	for _, program := range config.Programs() {
		if !start.Add(config.Program(program).RunAtUtc).Equal(args.At) {
			continue
		}
		run, err := model.AdmitEarlyAccessDay(clientSession.Ctx, program, now)
		if err != nil {
			return nil, err
		}
		result.Runs = append(result.Runs, run)
	}
	return result, nil
}

// Schedule the next day only after the current run succeeded.
func EarlyAccessAdmitPost(args *EarlyAccessAdmitArgs, result *EarlyAccessAdmitResult, clientSession *session.ClientSession, tx server.PgTx) error {
	ScheduleEarlyAccessAdmit(clientSession, tx, server.NowUtc())
	return nil
}
