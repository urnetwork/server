// A session cleanup that cannot finish within its budget must neither hold
// every later pending operation nor stop making progress.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A synthetic network with a revoked session whose clients form one tree on
// one device: a root, children bound to the session, children bound to no
// session (legacy credentials the cascade retires with their parent), and
// one child re-authenticated to another session, which the cascade spares.
type sessionCleanupTree struct {
	networkId       server.Id
	operation       session.SessionCleanupOperation
	rootId          server.Id
	sessionChildren []server.Id
	legacyChildren  []server.Id
	reboundChild    server.Id
}

func newSessionCleanupTree(t testing.TB, ctx context.Context, name string, sessionChildCount int, legacyChildCount int) *sessionCleanupTree {
	networkId, userId := server.NewId(), server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, userId)
	revoked := session.NewByJwt(networkId, userId, name, false, false)
	current := session.NewByJwt(networkId, userId, name, false, false)
	for _, claims := range []*session.ByJwt{revoked, current} {
		if _, err := session.MintNetworkSession(ctx, claims, "password"); err != nil {
			t.Fatal(err)
		}
	}
	tree := &sessionCleanupTree{networkId: networkId, rootId: server.NewId(), reboundChild: server.NewId()}
	deviceId := server.NewId()
	Testing_CreateDevice(ctx, networkId, deviceId, tree.rootId, name, "test")
	for range sessionChildCount {
		tree.sessionChildren = append(tree.sessionChildren, server.NewId())
	}
	for range legacyChildCount {
		tree.legacyChildren = append(tree.legacyChildren, server.NewId())
	}
	server.Tx(ctx, func(tx server.PgTx) {
		insert := func(clientId server.Id, sessionId *server.Id) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client(client_id,network_id,device_id,description,create_time,auth_time,source_client_id,session_id) VALUES($1,$2,$3,$4,$5,$5,$6,$7)`,
				clientId, networkId, deviceId, name, server.NowUtc(), tree.rootId, sessionId))
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET session_id=$2 WHERE client_id=$1`, tree.rootId, revoked.SessionId))
		for _, clientId := range tree.sessionChildren {
			insert(clientId, revoked.SessionId)
		}
		for _, clientId := range tree.legacyChildren {
			insert(clientId, nil)
		}
		insert(tree.reboundChild, current.SessionId)
	})
	actor := session.NewLocalClientSession(ctx, "192.0.2.1:1", current)
	defer actor.Cancel()
	result, err := session.RevokeNetworkSession(&session.RevokeSessionArgs{SessionId: *revoked.SessionId, OperationId: server.NewId()}, actor)
	if err != nil || result.State != "enforced" {
		t.Fatal("the revoke was not enforced", result, err)
	}
	tree.operation = session.SessionCleanupOperation{NetworkId: networkId, OperationId: result.OperationId, TargetSessionIds: result.TargetSessionIds}
	return tree
}

func sessionOperationStatus(t testing.TB, ctx context.Context, networkId server.Id, operationId server.Id) (status string) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT status FROM network_session_operation WHERE network_id=$1 AND operation_id=$2`, networkId, operationId).Scan(&status))
	})
	return
}

// One recovery pass with the maintenance stage's budget.
func recoverSessionOperationsPass(ctx context.Context) error {
	passCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return RecoverSessionOperations(passCtx, 32)
}

// The earlier operation's cleanup outlasts every pass's budget (its descendant
// walk is held until the budget ends). The later prepared operation must still
// complete on the next pass: before the fix, the unfinished operation stayed
// first in recovery order, took every pass's budget again, and starved every
// operation behind it (12-15: one large reset held every sign-out, revoke and
// reset for 45 minutes).
func TestRecoverSessionOperationsDefersCleanupThatOverrunsItsBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		slow := newSessionCleanupTree(t, ctx, "synthetic-cleanup-overrun", 1, 0)
		later, laterUser, laterOperation := server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, later, "synthetic-cleanup-later", laterUser)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(session.JournalSessionRetirementInTx(ctx, tx, later, laterOperation, "reset", server.NowUtc()))
		})

		Testing_DescendantWalkDeviceRead = func(ctx context.Context) {
			<-ctx.Done()
		}
		defer func() {
			Testing_DescendantWalkDeviceRead = nil
		}()
		for range 2 {
			if err := recoverSessionOperationsPass(ctx); err == nil {
				t.Fatal("a cleanup held past its budget reported no failure")
			}
		}
		Testing_DescendantWalkDeviceRead = nil

		if status := sessionOperationStatus(t, ctx, later, laterOperation); status != "complete" {
			t.Fatal("an operation behind a cleanup that overran its budget never ran", status)
		}
		if status := sessionOperationStatus(t, ctx, slow.networkId, slow.operation.OperationId); status != "enforced" {
			t.Fatal("the cleanup that overran its budget left pending", status)
		}
	})
}

// No transaction may deactivate more than this many clients of the tree: a
// stand-in for the budget, deterministic where time is not. A cleanup
// transaction deactivates at most sessionCleanupBatchSize clients it chose and
// sessionCleanupCascadeLimit their cascade adds.
const syntheticCleanupTransactionLimit = 32

// A tree whose cleanup cannot fit one transaction completes across passes, one
// bounded transaction after another, with the cleanup's semantics: every
// client of the revoked session and every legacy child goes, the child
// re-authenticated to another session stays. Before the fix, the first batch
// held the root, whose cascade put the whole tree in one transaction, which
// never committed, so no pass made progress.
func TestSessionCleanupOfALargeTreeCompletesAcrossBoundedTransactions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		tree := newSessionCleanupTree(t, ctx, "synthetic-cleanup-large-tree", 48, 32)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`
				CREATE FUNCTION synthetic_cleanup_transaction_limit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF %d < (SELECT count(*) FROM synthetic_new JOIN synthetic_old USING (client_id) WHERE synthetic_new.network_id='%s'::uuid AND synthetic_old.active AND NOT synthetic_new.active) THEN
						RAISE EXCEPTION USING ERRCODE='53200',MESSAGE='synthetic cleanup transaction limit';
					END IF;
					RETURN NULL;
				END $$;
				CREATE TRIGGER synthetic_cleanup_transaction_limit AFTER UPDATE ON network_client
				REFERENCING OLD TABLE AS synthetic_old NEW TABLE AS synthetic_new
				FOR EACH STATEMENT EXECUTE FUNCTION synthetic_cleanup_transaction_limit();`, syntheticCleanupTransactionLimit, tree.networkId)))
		})

		complete := false
		for range 20 {
			_ = recoverSessionOperationsPass(ctx)
			if sessionOperationStatus(t, ctx, tree.networkId, tree.operation.OperationId) == "complete" {
				complete = true
				break
			}
		}
		if !complete {
			t.Fatal("the cleanup of a tree larger than one transaction never completed")
		}

		active := map[server.Id]bool{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `SELECT client_id,active FROM network_client WHERE network_id=$1`, tree.networkId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					var isActive bool
					server.Raise(rows.Scan(&clientId, &isActive))
					active[clientId] = isActive
				}
			})
		})
		retired := append(append([]server.Id{tree.rootId}, tree.sessionChildren...), tree.legacyChildren...)
		for _, clientId := range retired {
			if active[clientId] {
				t.Fatal("the cleanup left a client of the revoked session or a legacy child active", clientId)
			}
		}
		if !active[tree.reboundChild] {
			t.Fatal("the cleanup deactivated a child bound to another session")
		}
	})
}
