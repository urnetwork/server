package controller

import (
	"errors"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// An account deletion whose session store does not answer has ended the
// network's store subscriptions already, and its removal rolls back: the
// account stays whole and signed in, the failure does not carry the store's
// name (session.RetireNetworkRecords), so the route is answered without a
// retry hint, and the same request made again deletes the account.
func TestNetworkRemoveFinishesAfterAnUnavailableStore(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "remove-unavailable", userId)
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "remove-unavailable", false, false))
		defer clientSession.Cancel()

		subscriptionEnds := 0
		steps := defaultNetworkRemoveSteps
		steps.unsubscribeStripe = func(*session.ClientSession) error {
			subscriptionEnds += 1
			return nil
		}

		errStoreDown := errors.New("synthetic session store outage")
		restore := session.Testing_FailRevocationRecordWrites(errStoreDown)
		var raised error
		server.HandleError(func() {
			networkRemoveWithSteps(clientSession, &steps)
		}, func(err error) { raised = err })
		restore()
		if !errors.Is(raised, errStoreDown) || errors.Is(raised, session.ErrSessionStoreUnavailable) {
			t.Fatalf("the deletion raised %v, want the outage without the store's name", raised)
		}
		if subscriptionEnds != 1 {
			t.Fatalf("the subscriptions were ended %d times before the removal, want 1", subscriptionEnds)
		}
		if network := model.GetNetwork(clientSession); network == nil || network.AdminUserId == nil || *network.AdminUserId != userId {
			t.Fatalf("the unfinished deletion left network %+v, want it whole", network)
		}

		result, err := networkRemoveWithSteps(clientSession, &steps)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("the second deletion = %+v, %v", result, err)
		}
		if network := model.GetNetwork(clientSession); network != nil {
			t.Fatalf("the second deletion left network %+v", network)
		}
	})
}
