// Final readout cleanup is independent of admission. Closing or pausing
// a program does not schedule a deletion.
package controller

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// Startup also recovers a missed deadline. Only an explicit operator
// readout can supply the cohort and its retention deadline.
func ScheduleEarlyAccessRetention(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleEarlyAccessRetention(clientSession, tx, model.CurrentEarlyAccessReadout(), server.NowUtc())
}

// Coalesce repeats for the same release. A replacement release receives
// its own wake-up, so an older task cannot displace a corrected deadline.
func scheduleEarlyAccessRetention(clientSession *session.ClientSession, tx server.PgTx, readout *model.EarlyAccessReadout, now time.Time) {
	if readout == nil {
		return
	}
	at := readout.Due
	if at.Before(now) {
		at = now
	}
	task.ScheduleTaskInTxIfAbsent(tx, EarlyAccessRetention, readout, clientSession,
		task.RunOnce("early_access_retention", readout.Program, readout.ConfigDigest), task.RunAt(at))
}

// Post no messages and return no account identifiers.
func EarlyAccessRetention(args *model.EarlyAccessReadout, clientSession *session.ClientSession) (*model.EarlyAccessRetentionResult, error) {
	return model.RetireEarlyAccess(clientSession.Ctx, args)
}
