package model

// Where a check of api's own reads a network's rules. Api holds one gate cache (C-09) over its own store, which holds
// no log of a network that keeps its own storage (network_log_local.go; owner decision 816): for such a network the
// cache stays not loaded for good, and a check that reads it alone answers unavailable for good. So a check asks here
// first, with the network and the cache.
//
// The cache itself is never told (sidecar.AclGateDirectSource.LocalStore stays nil in api's process), since evs's and
// gkm's tokens take api's last state from it through a downgrade's grace (oauth/exchange.go), and a cache that is told
// drops that state. A check here is no evs or gkm gate, so it takes such a network as local in the grace too (question
// storage-plan-gates-in-grace), as the gates outside api do.

import (
	"context"
	"errors"
	"fmt"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Answers every network as one whose log is at home.
type networkLogAtHomeStates struct{}

var _ sidecar.AclContractStateSource = networkLogAtHomeStates{}

func (self networkLogAtHomeStates) State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus) {
	return nil, sidecar.AclGateLocalStore
}

func (self networkLogAtHomeStates) Changed(networkId sidecar.Id) {
}

// The states one check of networkId reads: states itself, or, where the network's log is at home, a source that says
// so, which sidecar.AclGateView answers on membership and standing alone. The answer is for this one network and this
// one check: where a network's log is can change with its plan. An error decides nothing.
func NetworkLogStates(ctx context.Context, networkId server.Id, states sidecar.AclContractStateSource) (sidecar.AclContractStateSource, error) {
	var local bool
	var err error
	if r := server.HandleError(func() {
		local, _, err = NetworkLogLocal(ctx, networkId)
	}); r != nil {
		err = errors.New("the network's storage did not read")
	}
	if err != nil {
		return nil, fmt.Errorf("where the network's log is: %w", err)
	}
	if local {
		return networkLogAtHomeStates{}, nil
	}
	return states, nil
}
