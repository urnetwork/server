package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The unique-exit sweeper is two tasks, each run scheduling the next
// UniqueExitSettings.SweepInterval after it ends, like the hosted proxy reap:
//   - the health pass (model.SweepProxyExits) walks the pending and active
//     exits. It releases removed proxies' exits, replaces or holds failed
//     ones (a bad verdict, a key collision, a lost class at once, a lost
//     provider after the grace), and sets the unique-exit gauges. One run
//     walks them all, in seconds;
//   - the held lane (model.RetryHeldProxyExits) walks the held exits. It
//     gives held auto proxies their exit back once its provider is back,
//     retries the others once their wait is over, each retry a replacement
//     search, and releases removed proxies' held exits.
//
// Until 2026-12-04 one task did both, and the held proxies' searches made a
// pass 31 to 41 minutes long on Main: an exit that failed waited that long to
// be reached (HOSTED-PROXY-UNIQUE-EXIT.md §13.3).
//
// A run of either is bounded by UniqueExitSettings.SweepMaxTime (10 minutes),
// and its walk stops by itself at SweepWalkTime, inside that bound, so the
// run always returns through its Post. The Post carries the walk's cursor into
// the next run's args, and the next run resumes after the last assignment
// walked: every assignment is reached however long a pass takes. Until 11-15
// a pass that outgrew the bound was cut every run, never reached its Post, and
// its rerun started again at the oldest assignment, so the newest were never
// swept (CPUOPT6 C #9). A run the bound still cuts is rerun with its own args,
// from where it started, not from the oldest.

type SweepProxyExitsArgs struct {
	// where the previous run stopped; nil starts at the oldest assignment
	Cursor *model.ProxyExitSweepCursor `json:"cursor,omitempty"`
}

type SweepProxyExitsResult struct {
	Sweep *model.ProxyExitSweepResult `json:"sweep"`
}

func ScheduleSweepProxyExits(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSweepProxyExits(
		clientSession,
		tx,
		server.NowUtc().Add(model.GetUniqueExitSettings().SweepInterval),
		nil,
	)
}

func scheduleSweepProxyExits(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time, cursor *model.ProxyExitSweepCursor) {
	task.ScheduleTaskInTx(
		tx,
		SweepProxyExits,
		&SweepProxyExitsArgs{Cursor: cursor},
		clientSession,
		task.RunOnce("sweep_proxy_exits"),
		task.RunAt(runAt),
		task.MaxTime(model.GetUniqueExitSettings().SweepMaxTime),
	)
}

func SweepProxyExits(
	sweepProxyExits *SweepProxyExitsArgs,
	clientSession *session.ClientSession,
) (*SweepProxyExitsResult, error) {
	sweep := model.SweepProxyExits(clientSession.Ctx, server.NowUtc(), model.GetUniqueExitSettings(), sweepProxyExits.Cursor)
	if 0 < sweep.ReplacedCount+sweep.HeldCount+sweep.ParkedCount+sweep.ReleasedCount+sweep.MarkedFailingCount || sweep.Next != nil {
		glog.Infof(
			"[upe]sweep: live=%d walked=%d resumed=%t more=%t failing+%d replaced=%d held=%d parked=%d waiting=%d released=%d keys=%d cleared=%d stripped=%d scrubbed=%d deleted=%d\n",
			sweep.LiveCount,
			sweep.WalkedCount,
			sweepProxyExits.Cursor != nil,
			sweep.Next != nil,
			sweep.MarkedFailingCount,
			sweep.ReplacedCount,
			sweep.HeldCount,
			sweep.ParkedCount,
			sweep.HeldWaitingCount,
			sweep.ReleasedCount,
			sweep.KeyUpdatedCount,
			sweep.ClearedCount,
			sweep.StrippedCount,
			sweep.ScrubbedCount,
			sweep.DeletedCount,
		)
	}
	return &SweepProxyExitsResult{Sweep: sweep}, nil
}

func SweepProxyExitsPost(
	sweepProxyExits *SweepProxyExitsArgs,
	sweepProxyExitsResult *SweepProxyExitsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	var cursor *model.ProxyExitSweepCursor
	if sweepProxyExitsResult != nil && sweepProxyExitsResult.Sweep != nil {
		cursor = sweepProxyExitsResult.Sweep.Next
	}
	scheduleSweepProxyExits(
		clientSession,
		tx,
		server.NowUtc().Add(model.GetUniqueExitSettings().SweepInterval),
		cursor,
	)
	return nil
}

type RetryHeldProxyExitsArgs struct {
	// where the previous run stopped; nil starts at the oldest held exit
	Cursor *model.ProxyExitSweepCursor `json:"cursor,omitempty"`
}

type RetryHeldProxyExitsResult struct {
	Held *model.ProxyExitSweepResult `json:"held"`
}

func ScheduleRetryHeldProxyExits(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleRetryHeldProxyExits(
		clientSession,
		tx,
		server.NowUtc().Add(model.GetUniqueExitSettings().SweepInterval),
		nil,
	)
}

func scheduleRetryHeldProxyExits(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time, cursor *model.ProxyExitSweepCursor) {
	task.ScheduleTaskInTx(
		tx,
		RetryHeldProxyExits,
		&RetryHeldProxyExitsArgs{Cursor: cursor},
		clientSession,
		task.RunOnce("retry_held_proxy_exits"),
		task.RunAt(runAt),
		task.MaxTime(model.GetUniqueExitSettings().SweepMaxTime),
	)
}

func RetryHeldProxyExits(
	retryHeldProxyExits *RetryHeldProxyExitsArgs,
	clientSession *session.ClientSession,
) (*RetryHeldProxyExitsResult, error) {
	held := model.RetryHeldProxyExits(clientSession.Ctx, server.NowUtc(), model.GetUniqueExitSettings(), retryHeldProxyExits.Cursor)
	if 0 < held.ReplacedCount+held.ReturnedCount+held.HeldCount+held.ParkedCount+held.UnparkedCount+held.ReleasedCount || held.Next != nil {
		glog.Infof(
			"[upe]held: walked=%d resumed=%t more=%t replaced=%d returned=%d held=%d waiting=%d parked=%d parked_idle=%d unparked=%d released=%d\n",
			held.WalkedCount,
			retryHeldProxyExits.Cursor != nil,
			held.Next != nil,
			held.ReplacedCount,
			held.ReturnedCount,
			held.HeldCount,
			held.HeldWaitingCount,
			held.ParkedCount,
			held.ParkedIdleCount,
			held.UnparkedCount,
			held.ReleasedCount,
		)
	}
	return &RetryHeldProxyExitsResult{Held: held}, nil
}

func RetryHeldProxyExitsPost(
	retryHeldProxyExits *RetryHeldProxyExitsArgs,
	retryHeldProxyExitsResult *RetryHeldProxyExitsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	var cursor *model.ProxyExitSweepCursor
	if retryHeldProxyExitsResult != nil && retryHeldProxyExitsResult.Held != nil {
		cursor = retryHeldProxyExitsResult.Held.Next
	}
	scheduleRetryHeldProxyExits(
		clientSession,
		tx,
		server.NowUtc().Add(model.GetUniqueExitSettings().SweepInterval),
		cursor,
	)
	return nil
}
