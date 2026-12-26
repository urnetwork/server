package model

// A removal reads the removed client's active descendants from its device
// (readActiveChildrenByParentInTx), and that read grows with every client the
// device minted since the client. Until 2026-12-12 it ran under the client's
// row lock (FOR UPDATE), held for the whole read, and on 2026-12-11 a second
// removal of the same client waited behind a read of up to 14 s past the main
// pool's lock bound (server.PgLockTimeout): POST /network/remove-client
// answered those 55P03s 500. These hold a removal at that read, where the
// slow one was, and run what waited behind it.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type removeContentionTestHoldKey struct{}

// Holds the removal whose context carries removeContentionTestHoldKey at its
// first device read of the descendant walk, until release. held is closed
// once the removal is there.
func removeContentionTestHoldWalk(t testing.TB) (held <-chan struct{}, release func()) {
	heldCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var heldOnce sync.Once
	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(func() { close(releaseCh) })
	}
	Testing_DescendantWalkDeviceRead = func(ctx context.Context) {
		if ctx.Value(removeContentionTestHoldKey{}) == nil {
			return
		}
		first := false
		heldOnce.Do(func() {
			first = true
			close(heldCh)
		})
		if first {
			<-releaseCh
		}
	}
	t.Cleanup(func() {
		release()
		Testing_DescendantWalkDeviceRead = nil
	})
	return heldCh, release
}

// What a removal answered, or raised.
type removeContentionTestOutcome struct {
	result *RemoveNetworkClientResult
	err    error
	raised any
}

// Empty when the removal removed the client.
func (self removeContentionTestOutcome) failure() string {
	switch {
	case self.raised != nil:
		lockTimeout := false
		if err, ok := self.raised.(error); ok {
			lockTimeout = server.IsLockTimeout(err)
		}
		return fmt.Sprintf("raised %v (lock timeout %t), which the route answers 500", self.raised, lockTimeout)
	case self.err != nil:
		return fmt.Sprintf("answered the error %v (lock timeout %t)", self.err, server.IsLockTimeout(self.err))
	case self.result == nil:
		return "answered no result"
	case self.result.Error != nil:
		return fmt.Sprintf("answered %q", self.result.Error.Message)
	}
	return ""
}

func removeContentionTestRemove(clientId server.Id, clientSession *session.ClientSession) (outcome removeContentionTestOutcome) {
	defer func() {
		if r := recover(); r != nil {
			outcome.raised = r
		}
	}()
	outcome.result, outcome.err = RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, clientSession)
	return
}

// Runs the removal on its own goroutine. The outcome is read once done closes.
func removeContentionTestStartRemove(clientId server.Id, clientSession *session.ClientSession) (done <-chan struct{}, outcome *removeContentionTestOutcome) {
	doneCh := make(chan struct{})
	outcome = &removeContentionTestOutcome{}
	go func() {
		defer close(doneCh)
		*outcome = removeContentionTestRemove(clientId, clientSession)
	}()
	return doneCh, outcome
}

// The network credential's session, under a context removeContentionTestHoldWalk
// holds.
func removeContentionTestHeldNetworkSession(ctx context.Context, userSession *session.ClientSession) *session.ClientSession {
	return session.Testing_CreateClientSession(
		context.WithValue(ctx, removeContentionTestHoldKey{}, true),
		&session.ByJwt{
			NetworkId: userSession.ByJwt.NetworkId,
			UserId:    userSession.ByJwt.UserId,
		},
	)
}

// A child of the client with the client's own token, failing the test when the
// mint raises or refuses.
func removeContentionTestMintChild(ctx context.Context, t testing.TB, userSession *session.ClientSession, parentClientId server.Id, deviceId server.Id) server.Id {
	t.Helper()
	result, err := server.HandleError2(func() (*AuthNetworkClientResult, error) {
		return AuthNetworkClient(
			&AuthNetworkClientArgs{
				SourceClientId: &parentClientId,
				Description:    "window",
				DeviceSpec:     "window",
			},
			clientTokenTestSession(ctx, userSession, parentClientId, deviceId),
		)
	}, func(err error) (*AuthNetworkClientResult, error) {
		return nil, err
	})
	if err != nil || result == nil || result.Error != nil || result.ClientId == nil {
		t.Fatalf("the mint of a child of %s answered result=%+v err=%v (lock timeout %t)", parentClientId, result, err, err != nil && server.IsLockTimeout(err))
	}
	return *result.ClientId
}

// Moves the client's create time an hour back. The slow device reads were of
// clients minted hours to days before their removal, and the walk reads the
// device of a client minted within descendantMintClockSkew only under the lock
// (descendantPrewalk).
func removeContentionTestAgeClient(ctx context.Context, clientId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_client SET create_time = create_time - INTERVAL '1 hour' WHERE client_id = $1`,
			clientId,
		))
	})
}

func removeContentionTestWait(t testing.TB, ctx context.Context, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
	}
}

// Two removals of one client that arrive together, as clients send them: the
// second used to wait on the first's row lock while the first read the
// client's device, and when that read passed the lock bound it answered 500.
func TestDuplicateRemovalDoesNotWaitOnTheDescendantWalk(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		_, userSession := authClientTestNetwork(ctx, "test")
		parentClientId, deviceId := authClientTestClient(ctx, t, userSession)
		childClientId := descendantTestChild(ctx, t, userSession, parentClientId, deviceId)
		removeContentionTestAgeClient(ctx, parentClientId)

		held, release := removeContentionTestHoldWalk(t)
		firstDone, first := removeContentionTestStartRemove(parentClientId, removeContentionTestHeldNetworkSession(ctx, userSession))
		removeContentionTestWait(t, ctx, held, "the first removal never reached its descendant walk")

		// the duplicate, while the first removal is held at its device read
		if failure := removeContentionTestRemove(parentClientId, userSession).failure(); failure != "" {
			t.Fatalf("the duplicate removal, while the first read the client's device, %s", failure)
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, parentClientId), false)
		connect.AssertEqual(t, clientTokenTestActive(ctx, childClientId), false)

		release()
		removeContentionTestWait(t, ctx, firstDone, "the first removal did not finish")
		if failure := first.failure(); failure != "" {
			t.Fatalf("the first removal %s", failure)
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, parentClientId), false)
		connect.AssertEqual(t, clientTokenTestActive(ctx, childClientId), false)
	})
}

// The same with the removed client's owner's token (deactivateOwnedNetworkClientInTx),
// as a local authority retires a window.
func TestDuplicateRemovalByTheOwnersTokenDoesNotWaitOnTheDescendantWalk(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		_, userSession := authClientTestNetwork(ctx, "test")
		parentClientId, deviceId := authClientTestClient(ctx, t, userSession)
		childClientId := descendantTestChild(ctx, t, userSession, parentClientId, deviceId)
		grandchildClientId := descendantTestChild(ctx, t, userSession, childClientId, deviceId)
		removeContentionTestAgeClient(ctx, childClientId)

		held, release := removeContentionTestHoldWalk(t)
		// the parent removes its child, and with it the grandchild
		firstDone, first := removeContentionTestStartRemove(childClientId, clientTokenTestSession(
			context.WithValue(ctx, removeContentionTestHoldKey{}, true),
			userSession,
			parentClientId,
			deviceId,
		))
		removeContentionTestWait(t, ctx, held, "the first removal never reached its descendant walk")

		if failure := removeContentionTestRemove(childClientId, clientTokenTestSession(ctx, userSession, parentClientId, deviceId)).failure(); failure != "" {
			t.Fatalf("the duplicate removal, while the first read the client's device, %s", failure)
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, childClientId), false)
		connect.AssertEqual(t, clientTokenTestActive(ctx, grandchildClientId), false)

		release()
		removeContentionTestWait(t, ctx, firstDone, "the first removal did not finish")
		if failure := first.failure(); failure != "" {
			t.Fatalf("the first removal %s", failure)
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, parentClientId), true)
		connect.AssertEqual(t, clientTokenTestActive(ctx, childClientId), false)
		connect.AssertEqual(t, clientTokenTestActive(ctx, grandchildClientId), false)
	})
}

// A child minted while its parent's removal reads the parent's device used to
// wait on the parent's row lock (its FOR KEY SHARE against the removal's FOR
// UPDATE). Now it is minted, and the walk under the lock reads the device from
// before that read began, so the child, and a child of its own, go with the
// parent, in the same deactivation.
func TestChildMintedDuringItsParentsRemovalWalkGoesWithIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		_, userSession := authClientTestNetwork(ctx, "test")
		parentClientId, deviceId := authClientTestClient(ctx, t, userSession)
		childClientId := descendantTestChild(ctx, t, userSession, parentClientId, deviceId)
		removeContentionTestAgeClient(ctx, parentClientId)

		held, release := removeContentionTestHoldWalk(t)
		removalDone, removal := removeContentionTestStartRemove(parentClientId, removeContentionTestHeldNetworkSession(ctx, userSession))
		removeContentionTestWait(t, ctx, held, "the removal never reached its descendant walk")

		// minted after the removal read the parent's device
		mintedClientId := removeContentionTestMintChild(ctx, t, userSession, parentClientId, deviceId)
		mintedGrandchildClientId := removeContentionTestMintChild(ctx, t, userSession, mintedClientId, deviceId)

		release()
		removeContentionTestWait(t, ctx, removalDone, "the removal did not finish")
		if failure := removal.failure(); failure != "" {
			t.Fatalf("the removal %s", failure)
		}
		for _, clientId := range []server.Id{parentClientId, childClientId, mintedClientId, mintedGrandchildClientId} {
			if clientTokenTestActive(ctx, clientId) {
				t.Fatalf("client %s is still active after its ancestor was removed", clientId)
			}
		}
		parentDeactivateTime := descendantTestDeactivateTime(ctx, parentClientId)
		connect.AssertNotEqual(t, parentDeactivateTime, nil)
		for _, clientId := range []server.Id{childClientId, mintedClientId, mintedGrandchildClientId} {
			deactivateTime := descendantTestDeactivateTime(ctx, clientId)
			if deactivateTime == nil || !deactivateTime.Equal(*parentDeactivateTime) {
				t.Fatalf("client %s deactivated at %v, its ancestor at %v", clientId, deactivateTime, *parentDeactivateTime)
			}
		}
	})
}

// A removal that waits past the lock bound for a client another transaction
// holds, here a child mint's FOR KEY SHARE on its parent, removes nothing and
// answers the lock timeout as its error, which the route answers busy and
// retryable (router.RaiseHttpError: 503, Retry-After). It used to raise it,
// and the route answered an unexpected error, 500.
func TestRemoveNetworkClientAnswersALockTimeoutAsItsError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		networkId, userSession := authClientTestNetwork(ctx, "test")
		parentClientId, _ := authClientTestClient(ctx, t, userSession)

		holderConn := acquireContractLifecycleTestConnection(t, ctx)
		defer holderConn.Release()
		holder, err := holderConn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = holder.Rollback(cleanup)
		}()
		var held bool
		if err := holder.QueryRow(
			ctx,
			`SELECT true FROM network_client WHERE client_id = $1 AND network_id = $2 AND active = true FOR KEY SHARE`,
			parentClientId,
			networkId,
		).Scan(&held); err != nil || !held {
			t.Fatalf("hold the parent: held=%t err=%v", held, err)
		}

		outcome := removeContentionTestRemove(parentClientId, userSession)
		if outcome.raised != nil || outcome.result != nil || !server.IsLockTimeout(outcome.err) {
			t.Fatalf("the removal behind the held client %s; want the lock timeout as its error", outcome.failure())
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, parentClientId), true)

		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if failure := removeContentionTestRemove(parentClientId, userSession).failure(); failure != "" {
			t.Fatalf("the removal once the client was released %s", failure)
		}
		connect.AssertEqual(t, clientTokenTestActive(ctx, parentClientId), false)
	})
}
