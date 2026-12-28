package work

// The weekly pay-in sweep's task: one chain, RunOnce "payin_sweep", so one
// process owns the sweep's state and its exchange orders. A thin shell: the
// work is in controller/payin_sweep.go. The chain runs often while a slice is
// selling or a send is in flight, and slowly otherwise. While payins.yml is
// not present it backs off, doubling up to cryptoPayIdleMaxDelay, so a vault
// change is picked up within minutes without a restart.

import (
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A run is abandoned after this long.
const payinSweepTaskMaxTime = 10 * time.Minute

// The delay when a run says nothing about the next.
const payinSweepDefaultDelay = 5 * time.Minute

type PayinSweepArgs struct {
	// the runs in a row that found the sweep not configured
	Idle int `json:"idle,omitempty"`
}

type PayinSweepResult = controller.PayinSweepResult

// SchedulePayinSweep starts the sweep's chain.
func SchedulePayinSweep(clientSession *session.ClientSession, tx server.PgTx) {
	schedulePayinSweep(clientSession, tx, &PayinSweepArgs{}, server.NowUtc())
}

func schedulePayinSweep(clientSession *session.ClientSession, tx server.PgTx, args *PayinSweepArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		PayinSweep,
		args,
		clientSession,
		task.RunOnce("payin_sweep"),
		task.RunAt(runAt),
		task.MaxTime(payinSweepTaskMaxTime),
	)
}

// PayinSweep is one run of the sweep.
func PayinSweep(args *PayinSweepArgs, clientSession *session.ClientSession) (*PayinSweepResult, error) {
	return controller.RunPayinSweep(clientSession)
}

// payinSweepNext is the next run's arguments and delay: the run's interval, or
// a doubling backoff while the sweep is not configured.
func payinSweepNext(args *PayinSweepArgs, result *PayinSweepResult) (*PayinSweepArgs, time.Duration) {
	next := &PayinSweepArgs{}
	delay := payinSweepDefaultDelay
	if result != nil && 0 < result.Interval {
		delay = result.Interval
	}
	if result == nil || !result.Configured {
		next.Idle = args.Idle + 1
		delay = cryptoPayIdleDelay(delay, next.Idle)
	}
	return next, delay
}

// PayinSweepPost schedules the next run.
func PayinSweepPost(
	args *PayinSweepArgs,
	result *PayinSweepResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next, delay := payinSweepNext(args, result)
	schedulePayinSweep(clientSession, tx, next, server.NowUtc().Add(delay))
	return nil
}
