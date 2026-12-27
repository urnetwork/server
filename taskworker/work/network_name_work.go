package work

// The work on network names (controller.RunNetworkNamePass; sidecar DESIGN-NAMES.md): every minute, X's accounts of the
// claims that wait are read again, the claims whose 7 days are over move their name, the cases' days run out, and what was
// kept long enough is deleted. A binary that does not link the tables neither schedules the chain nor touches anything.

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

type NetworkNamePassWorkSettings struct {
	// How often the pass runs.
	PassInterval time.Duration
	// Each run's task max time.
	MaxTime time.Duration
}

func DefaultNetworkNamePassWorkSettings() *NetworkNamePassWorkSettings {
	return &NetworkNamePassWorkSettings{
		PassInterval: time.Minute,
		MaxTime:      10 * time.Minute,
	}
}

// The run-once key of the chain.
const NetworkNamePassRunOnceKey = "network_name_pass"

type NetworkNamePassArgs struct {
}

type NetworkNamePassResult struct {
}

// Schedules the chain's next run a pass interval from now.
func ScheduleNetworkNamePass(clientSession *session.ClientSession, tx server.PgTx) {
	if !server.NetworkNamesLinked() {
		return
	}
	settings := DefaultNetworkNamePassWorkSettings()
	task.ScheduleTaskInTx(
		tx,
		NetworkNamePass,
		&NetworkNamePassArgs{},
		clientSession,
		task.RunOnce(NetworkNamePassRunOnceKey),
		task.RunAt(server.NowUtc().Add(settings.PassInterval)),
		task.MaxTime(settings.MaxTime),
	)
}

func NetworkNamePass(networkNamePass *NetworkNamePassArgs, clientSession *session.ClientSession) (*NetworkNamePassResult, error) {
	if !server.NetworkNamesLinked() {
		return &NetworkNamePassResult{}, nil
	}
	if err := controller.RunNetworkNamePass(clientSession); err != nil {
		return nil, err
	}
	return &NetworkNamePassResult{}, nil
}

func NetworkNamePassPost(networkNamePass *NetworkNamePassArgs, networkNamePassResult *NetworkNamePassResult, clientSession *session.ClientSession, tx server.PgTx) error {
	ScheduleNetworkNamePass(clientSession, tx)
	return nil
}
