package model

// A read of a network's verified state at the store's tip (QD-829): what a route judges its caller by where the
// newest projection's rows decide, GET /sidecar/scim-changes's scim_signer and AdminSet among them. This instance's
// verifier may trail entries another api instance landed, which an append would only meet at its 412, so the read
// asks the core, which applies every entry the store holds past its verifier's tip first, as a 412 does: the store,
// never this memory, says what the log is. The core holds the network's lock across those store reads, as an append
// does, and no Postgres connection.

import (
	"context"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The network's verified state at the store's tip, nil with no error before base 1.
// An unreadable or unverifiable entry answers its error.
func (self *ConfigLogSequencer) CaughtUpState(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
	state, err := self.Core().State(ctx, sidecar.Id(networkId))
	if err != nil {
		return nil, configLogCoreReadError(err)
	}
	return state, nil
}
