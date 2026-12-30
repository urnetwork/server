package work

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"

	// "github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
)

type UpdateClientScoresArgs struct {
}

type UpdateClientScoresResult struct {
}

// How long the published scores and locations outlast the last run that wrote
// them. A run comes about every minute, so they get old only while the runs
// stand still, and an older location list is better then than none: without it
// no location can be picked, while the providers of its places are still found
// by their scores. So both last equally long. A run removes the locations that
// no longer have a provider by itself, whatever their lifetime. The hard
// exclusions a location run publishes keep their own, shorter lifetime.
const providerPublicationTtl = 300 * time.Minute

func ScheduleUpdateClientScores(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		UpdateClientScores,
		&UpdateClientScoresArgs{},
		clientSession,
		task.RunOnce("update_client_scores"),
		task.RunAt(server.NowUtc().Add(30*time.Second)),
		task.Priority(task.TaskPriorityFastest),
		task.MaxTime(120*time.Minute),
	)
}

func UpdateClientScores(
	updateClientScores *UpdateClientScoresArgs,
	clientSession *session.ClientSession,
) (*UpdateClientScoresResult, error) {
	err := model.UpdateClientScores(clientSession.Ctx, providerPublicationTtl, 48)
	if err != nil {
		return nil, err
	}
	return &UpdateClientScoresResult{}, nil
}

func UpdateClientScoresPost(
	updateClientScores *UpdateClientScoresArgs,
	updateClientScoresResult *UpdateClientScoresResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleUpdateClientScores(clientSession, tx)
	return nil
}

type UpdateClientLocationsArgs struct {
}

type UpdateClientLocationsResult struct {
	// when the run started, which times the next run
	StartTime time.Time `json:"start_time"`
}

type UpdateClientLocationsSettings struct {
	// From one publication's start to the next one's: the longest a provider
	// that connected, left or was excluded waits for the published locations
	// and hard exclusions to say so, besides the run itself.
	Interval time.Duration
	// The least time from a run's end to the next start, for runs that take
	// about Interval or longer.
	MinGap time.Duration
}

func DefaultUpdateClientLocationsSettings() *UpdateClientLocationsSettings {
	return &UpdateClientLocationsSettings{
		// far less than providerPublicationTtl, so the last publication
		// outlasts many missed runs
		Interval: time.Minute,
		MinGap:   5 * time.Second,
	}
}

// The first publication of a chain, soon after its worker starts.
func ScheduleUpdateClientLocations(clientSession *session.ClientSession, tx server.PgTx) {
	settings := DefaultUpdateClientLocationsSettings()
	scheduleUpdateClientLocations(clientSession, tx, server.NowUtc().Add(settings.MinGap))
}

func scheduleUpdateClientLocations(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		UpdateClientLocations,
		&UpdateClientLocationsArgs{},
		clientSession,
		task.RunOnce("update_client_locations"),
		task.RunAt(runAt),
		task.Priority(task.TaskPriorityFastest),
	)
}

// The next run starts an interval after this one started, so a run's own
// length does not stretch the cadence.
func updateClientLocationsNextRunAt(startTime time.Time, now time.Time, settings *UpdateClientLocationsSettings) time.Time {
	runAt := startTime.Add(settings.Interval)
	if earliest := now.Add(settings.MinGap); runAt.Before(earliest) {
		return earliest
	}
	return runAt
}

func UpdateClientLocations(
	updateClientLocations *UpdateClientLocationsArgs,
	clientSession *session.ClientSession,
) (*UpdateClientLocationsResult, error) {
	startTime := server.NowUtc()
	err := model.UpdateClientLocations(clientSession.Ctx, providerPublicationTtl)
	if err != nil {
		return nil, err
	}
	return &UpdateClientLocationsResult{StartTime: startTime}, nil
}

func UpdateClientLocationsPost(
	updateClientLocations *UpdateClientLocationsArgs,
	updateClientLocationsResult *UpdateClientLocationsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleUpdateClientLocations(clientSession, tx, updateClientLocationsNextRunAt(
		updateClientLocationsResult.StartTime, server.NowUtc(), DefaultUpdateClientLocationsSettings()))
	return nil
}
