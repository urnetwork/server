package model

// A stored log replayed afresh, for a command that judges it and changes nothing (sidecarrestore/check_logs.go).

import (
	"context"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Replays the network's log from its first stored entry to its last, each held to the rules of this build, by a core of
// its own, never from what this process verified before, and calls visit with it: nil for a network with no log. visit
// must not keep it. The entry or base the rules refuse is a *sidecar.ConfigForkError in the error, unchanged, and visit
// is not called. It reads the store and the network's identity rows, and with no hooks and no control files it writes
// nothing.
func (self *ConfigLogSequencer) ReplayStored(ctx context.Context, networkId server.Id, visit func(log *sidecar.ConfigLog) error) error {
	return sidecar.NewConfigSequencer(self.cluster, self.coreSettings(), nil).WithNetwork(ctx, sidecar.Id(networkId), visit)
}
