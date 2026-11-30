package handlers

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Over http, exit_class is a UR Pro feature: a caller that cannot show a Pro
// network is refused before discovery runs, and a request without the field
// reaches discovery unchanged.
func TestFindProviders2ExitClassGateRefusesWithoutPro(t *testing.T) {
	calls := 0
	find := findProviders2WithExitClassGate(func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		calls += 1
		return &model.FindProviders2Result{}, nil
	})
	anonymous := &session.ClientSession{Ctx: context.Background()}

	result, err := find(&model.FindProviders2Args{ExitClass: model.ExitClassResidential}, anonymous)
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, result == nil, true)
	connect.AssertEqual(t, calls, 0)

	result, err = find(&model.FindProviders2Args{}, anonymous)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result != nil, true)
	connect.AssertEqual(t, calls, 1)
}
