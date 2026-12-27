package controller

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// ----- Team seats: every few minutes -----
//
// The parts of a Team's bought seats that no event brings (DESIGN.md 20.9; owner decisions 922,
// 930, 934): the month after a paid one, opened while its invoice waits; a year's next month of
// data; the seat a removed member or a changed role left free, for who waits; and the mail on the
// day a plan ended. Each step reads what is due and writes it once, so a replayed or skipped run
// changes nothing but the moment. Not scheduled in a binary that does not link MG6.

const (
	teamSeatsJobInterval = 5 * time.Minute
	// how far back an ended plan is still told about, past an outage of the worker; the notice's key
	// keeps it to one
	teamSeatsJobEndedLookback = 7 * 24 * time.Hour
	teamSeatsJobPageSize      = 500
)

type RefreshTeamSeatsArgs struct {
}

type RefreshTeamSeatsResult struct {
	GrantCount    int `json:"grant_count"`
	AdmittedCount int `json:"admitted_count"`
	EndedCount    int `json:"ended_count"`
}

func ScheduleRefreshTeamSeats(clientSession *session.ClientSession, tx server.PgTx) {
	if !server.SidecarMg6Linked() {
		return
	}
	task.ScheduleTaskInTx(
		tx,
		RefreshTeamSeats,
		&RefreshTeamSeatsArgs{},
		clientSession,
		task.RunOnce("refresh_team_seats"),
		task.RunAt(server.NowUtc().Add(teamSeatsJobInterval)),
		task.MaxTime(30*time.Minute),
	)
}

func RefreshTeamSeats(
	refreshTeamSeats *RefreshTeamSeatsArgs,
	clientSession *session.ClientSession,
) (*RefreshTeamSeatsResult, error) {
	if !server.SidecarMg6Linked() {
		return &RefreshTeamSeatsResult{}, nil
	}
	ctx := clientSession.Ctx
	now := server.NowUtc()
	result := &RefreshTeamSeatsResult{}
	result.GrantCount += len(model.AdvanceTeamSeatPeriods(ctx, now))
	result.GrantCount += len(model.GrantDueTeamSeatMonths(ctx, now))
	var after *server.Id
	for {
		networkIds := model.ListTeamsWithWaitingMembers(ctx, after, teamSeatsJobPageSize)
		for _, networkId := range networkIds {
			server.Tx(ctx, func(tx server.PgTx) {
				result.AdmittedCount += len(model.AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now))
			}, server.TxReadCommitted, server.OptNoRetry())
		}
		if len(networkIds) < teamSeatsJobPageSize {
			break
		}
		after = &networkIds[len(networkIds)-1]
	}
	result.EndedCount = len(model.NoticeEndedTeamPlans(ctx, now.Add(-teamSeatsJobEndedLookback), now))
	return result, nil
}

func RefreshTeamSeatsPost(
	refreshTeamSeats *RefreshTeamSeatsArgs,
	refreshTeamSeatsResult *RefreshTeamSeatsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRefreshTeamSeats(clientSession, tx)
	return nil
}
