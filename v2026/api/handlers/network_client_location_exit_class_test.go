package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Over http, exit_class is a UR Pro feature: a caller that cannot show a Pro
// network is refused before discovery runs, in auth-client's refusal shape
// (an answer with `error.upgrade_required` and no providers, not an error),
// and a request without the field reaches discovery unchanged.
func TestFindProviders2ExitClassGateRefusesWithoutPro(t *testing.T) {
	calls := 0
	find := findProviders2WithExitClassGate(func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		calls += 1
		return &model.FindProviders2Result{}, nil
	})
	anonymous := &session.ClientSession{Ctx: context.Background()}

	result, err := find(&model.FindProviders2Args{ExitClass: model.ExitClassResidential}, anonymous)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error != nil && result.Error.UpgradeRequired, true)
	connect.AssertEqual(t, result.Providers != nil, true)
	connect.AssertEqual(t, len(result.Providers), 0)
	connect.AssertEqual(t, calls, 0)

	result, err = find(&model.FindProviders2Args{}, anonymous)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result != nil && result.Error == nil, true)
	connect.AssertEqual(t, calls, 1)
}

// A caller whose network is on UR Pro reaches discovery with the lock, and one
// whose network is not is refused: the gate asks about the network the
// caller's credential names.
func TestFindProviders2ExitClassGateAnswersForTheCallersNetwork(t *testing.T) {
	proNetworkId := server.NewId()
	freeNetworkId := server.NewId()
	defer model.Testing_SetFindProviders2ExitClassPro(func(ctx context.Context, networkId server.Id) bool {
		return networkId == proNetworkId
	})()
	defer model.Testing_SetIsAgentSession(func(clientSession *session.ClientSession) bool { return false })()

	var foundExitClasses []string
	find := findProviders2WithExitClassGate(func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		foundExitClasses = append(foundExitClasses, args.ExitClass)
		return &model.FindProviders2Result{}, nil
	})
	caller := func(networkId server.Id) *session.ClientSession {
		return &session.ClientSession{
			Ctx:   context.Background(),
			ByJwt: session.NewByJwt(networkId, server.NewId(), "network", false, false),
		}
	}

	result, err := find(&model.FindProviders2Args{ExitClass: model.ExitClassResidential}, caller(proNetworkId))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error == nil, true)

	result, err = find(&model.FindProviders2Args{ExitClass: model.ExitClassResidential}, caller(freeNetworkId))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error != nil && result.Error.UpgradeRequired, true)

	connect.AssertEqual(t, foundExitClasses, []string{model.ExitClassResidential})
}

// Only a request with exit_class is refused for its credential. A bad one on
// any other request leaves it signed out, so it is answered without the
// Quality pool, as a caller without UR Pro, and the find runs with no caller.
// With exit_class, a request without a credential is answered as a caller
// without UR Pro, and the find never runs.
func TestFindProviders2RefusesForACredentialOnlyWithExitClass(t *testing.T) {
	calls := 0
	find := findProviders2WithExitClassGate(func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		calls += 1
		connect.AssertEqual(t, args.ExcludeQualityPool, true)
		connect.AssertEqual(t, clientSession.ByJwt == nil, true)
		return &model.FindProviders2Result{Providers: []*model.FindProvidersProvider{}}, nil
	})

	recorder := httptest.NewRecorder()
	serveFindProviders2(find, recorder, findProviders2RouteRequest(
		`{"specs": [{"best_available": true}], "count": 1}`,
		"Bearer urn_not-a-key",
	))
	connect.AssertEqual(t, recorder.Code, http.StatusOK)
	connect.AssertEqual(t, calls, 1)

	recorder = httptest.NewRecorder()
	serveFindProviders2(find, recorder, findProviders2RouteRequest(
		`{"specs": [{"best_available": true}], "count": 1, "exit_class": "residential"}`,
		"",
	))
	connect.AssertEqual(t, recorder.Code, http.StatusOK)
	connect.AssertEqual(t, calls, 1)
}
