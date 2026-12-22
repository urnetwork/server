package model

// The network name search while a process loads it. The search keeps every
// network's name in memory and loads them in the background, for about a minute
// on ten million names. Until then its database index can answer, but each
// search there reads every projection entry that shares a character with the
// name, about a million, and it holds the names without their skeletons. When
// the processes of a deploy answered name checks from it, a few searches a
// second took the database's whole cpu, and every request of every process was
// slow for minutes.
//
// So the near-duplicate rule never searches the database: a check waits for the
// names, and ends unanswered when they do not come (awaitNetworkNames). It is
// never answered from less than all of the names, so a process that starts is
// no way around the rule. The api waits for the names before it serves, within
// a bound, so a check seldom has to (api/run.go).

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
)

type NetworkNameLoadSettings struct {
	// The longest the start of a service that checks names waits for them
	// before it serves. Its container is given up when it does not answer
	// within two minutes of its start, and the rest of the start can take 20
	// seconds, so the wait stays well under that: a process that cannot load
	// the names still serves everything else.
	StartTimeout time.Duration
	// The longest one name check waits for the names, well under the api's
	// write timeout.
	CheckTimeout time.Duration
}

func DefaultNetworkNameLoadSettings() *NetworkNameLoadSettings {
	return &NetworkNameLoadSettings{
		StartTimeout: 75 * time.Second,
		CheckTimeout: 10 * time.Second,
	}
}

var networkNameLoadSettings = DefaultNetworkNameLoadSettings()

// Waits until this process's network name search holds every name, for at most
// StartTimeout. Whether it does.
func WaitForNetworkNames(ctx context.Context) bool {
	return waitForNetworkNames(ctx, networkNameLoadSettings.StartTimeout)
}

func waitForNetworkNames(ctx context.Context, timeout time.Duration) bool {
	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()
	return networkNameSearch().WaitForInitialSync(waitCtx)
}

// Returns once this process's network name search holds every name. Raises when
// that takes longer than CheckTimeout or the caller is gone: the api answers a
// raised done error with 503, and the caller may try again.
func awaitNetworkNames(ctx context.Context) {
	if !waitForNetworkNames(ctx, networkNameLoadSettings.CheckTimeout) {
		server.Raise(fmt.Errorf("the network names are not loaded: %w", server.DbContextDoneError))
	}
}
