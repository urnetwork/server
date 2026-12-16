package controller

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// ----- Pro (Founder): the hourly sweep (model/network_founder_model.go) -----
//
// Every read decides a network's Founder plan from its row and its renewals at
// the time it reads, so the sweep only records what reads already decide: a
// pending trial's conversion, a Founder's lapse and its end, and a row lost to
// its deadline. A missed sweep delays only the record. A pending row stays
// convertible until the first sweep after its deadline.

const sweepNetworkFoundersTaskKey = "sweep_network_founders"

// one sweep looks at a few thousand rows, a short tx each
const sweepNetworkFoundersMaxTime = 30 * time.Minute

type SweepNetworkFoundersArgs struct {
}

type SweepNetworkFoundersResult struct {
	model.NetworkFounderSweepResult
}

func ScheduleSweepNetworkFounders(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		SweepNetworkFounders,
		&SweepNetworkFoundersArgs{},
		clientSession,
		task.RunOnce(sweepNetworkFoundersTaskKey),
		task.RunAt(server.NowUtc().Add(model.DefaultNetworkFounderSettings().SweepInterval)),
		task.MaxTime(sweepNetworkFoundersMaxTime),
	)
}

func SweepNetworkFounders(
	_ *SweepNetworkFoundersArgs,
	clientSession *session.ClientSession,
) (*SweepNetworkFoundersResult, error) {
	sweepResult := model.SweepNetworkFounders(clientSession.Ctx)
	if 0 < sweepResult.Converted || 0 < sweepResult.TrialsLost || 0 < sweepResult.LapsesStarted || 0 < sweepResult.LapsesEnded || 0 < sweepResult.LapsedLost {
		glog.Infof(
			"[founder]sweep of %d: %d trials converted, %d trials lost, %d lapses started, %d ended, %d lost\n",
			sweepResult.Examined,
			sweepResult.Converted,
			sweepResult.TrialsLost,
			sweepResult.LapsesStarted,
			sweepResult.LapsesEnded,
			sweepResult.LapsedLost,
		)
	}
	return &SweepNetworkFoundersResult{
		NetworkFounderSweepResult: sweepResult,
	}, nil
}

func SweepNetworkFoundersPost(
	_ *SweepNetworkFoundersArgs,
	_ *SweepNetworkFoundersResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleSweepNetworkFounders(clientSession, tx)
	return nil
}
