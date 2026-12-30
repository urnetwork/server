package work

import (
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The contract origin unlink beside the contract horizon reaper
// (model.UnlinkContractOrigins): once a contract is final, its origin client
// and network, its payer and its balance links are removed, and the provider's
// side stays until the reaper's horizon. One chain: each run unlinks from its
// cursor for a bounded budget and returns where it stopped; Post hands that
// cursor to the next run, soon while the pass has work left, and after the
// idle interval once it reaches its window or finds the pass off. A failed
// batch hands its last committed cursor to the retry. Idle until the runtime
// control `{contract_origin_unlink}control` sets a mode.

type UnlinkContractOriginsArgs struct {
	// where the previous run stopped; the zero value starts at the oldest
	// contract
	Cursor model.ContractOriginUnlinkCursor `json:"cursor"`
}

type UnlinkContractOriginsResult struct {
	// where this run stopped, handed back by Post as the next run's start
	Cursor model.ContractOriginUnlinkCursor `json:"cursor"`
	// the next run waits the idle interval
	Idle bool `json:"idle"`
}

// Starts the chain. A pending chain keeps its own cursor: a run once key
// merges the schedule but preserves the pending args.
func ScheduleUnlinkContractOrigins(clientSession *session.ClientSession, tx server.PgTx) {
	settings := model.DefaultContractOriginUnlinkSettings()
	scheduleUnlinkContractOrigins(
		clientSession,
		tx,
		model.ContractOriginUnlinkCursor{},
		server.NowUtc().Add(settings.IdleInterval),
		settings,
	)
}

func scheduleUnlinkContractOrigins(
	clientSession *session.ClientSession,
	tx server.PgTx,
	cursor model.ContractOriginUnlinkCursor,
	runAt time.Time,
	settings *model.ContractOriginUnlinkSettings,
) {
	task.ScheduleTaskInTx(
		tx,
		UnlinkContractOrigins,
		&UnlinkContractOriginsArgs{
			Cursor: cursor,
		},
		clientSession,
		task.RunOnce("unlink_contract_origins"),
		task.RunAt(runAt),
		task.MaxTime(settings.TaskMaxTime),
	)
}

func UnlinkContractOrigins(
	unlinkContractOrigins *UnlinkContractOriginsArgs,
	clientSession *session.ClientSession,
) (*UnlinkContractOriginsResult, error) {
	report, next, err := model.UnlinkContractOrigins(
		clientSession.Ctx,
		server.NowUtc(),
		unlinkContractOrigins.Cursor,
		model.DefaultContractOriginUnlinkSettings(),
	)
	if err != nil {
		// every batch before the failed one committed: resume after them
		return nil, task.WithRetryArgs(err, &UnlinkContractOriginsArgs{
			Cursor: next,
		})
	}
	return &UnlinkContractOriginsResult{
		Cursor: next,
		Idle:   report.Idle(),
	}, nil
}

func UnlinkContractOriginsPost(
	unlinkContractOrigins *UnlinkContractOriginsArgs,
	unlinkContractOriginsResult *UnlinkContractOriginsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := model.DefaultContractOriginUnlinkSettings()
	runAt := server.NowUtc().Add(settings.ResumeInterval)
	if unlinkContractOriginsResult.Idle {
		runAt = server.NowUtc().Add(settings.IdleInterval)
	}
	scheduleUnlinkContractOrigins(
		clientSession,
		tx,
		unlinkContractOriginsResult.Cursor,
		runAt,
		settings,
	)
	return nil
}
