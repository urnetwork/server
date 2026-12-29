// The session journal belongs to its signer (server
// db_provider_work_session_opt_in.go): without one the connection owners fence
// nothing and journal nothing, beside processes of an earlier release that
// still do both.
package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server/v2026"
)

// Requires that no observed statement contains any of fragments. The caller
// joins its owners and closes the scope before checking this result.
func (self *providerWorkRuntimeQueryObserver) requireAbsent(t testing.TB, fragments ...string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, statement := range self.statements {
		for _, fragment := range fragments {
			if strings.Contains(statement, fragment) {
				t.Fatalf("a connection owner without a signer ran %s", statement)
			}
		}
	}
}

// The journal rows of the clients and their connection rows.
func sessionJournalCounts(t testing.TB, ctx context.Context, clientIds ...server.Id) (heads int, events int, receipts int, connections int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					(SELECT count(*) FROM provider_work_session_head WHERE client_id = ANY($1::uuid[])),
					(SELECT count(*) FROM provider_work_session_event WHERE client_id = ANY($1::uuid[])),
					(SELECT count(*) FROM provider_work_session_receipt WHERE client_id = ANY($1::uuid[])),
					(SELECT count(*) FROM network_client_connection WHERE client_id = ANY($1::uuid[]))
			`,
			clientIds,
		).Scan(&heads, &events, &receipts, &connections))
	})
	return
}

// A public provider and a client with no provide key connect, disconnect, have
// a connection retired by their live handler's reconcile and one by handler
// expiry, with no signer. No statement takes a fence, sets the opt-in, probes
// the schema or names the journal, and the journal stays empty. The connection
// rows, the client's row and its last-seen time are as before.
func TestConnectionOwnersWithoutSignerFenceAndJournalNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ResetExtenderAddressCache()
		t.Cleanup(Testing_ResetExtenderAddressCache)
		provider, providerNetwork := server.NewId(), server.NewId()
		plain, plainNetwork := server.NewId(), server.NewId()
		networks := map[server.Id]server.Id{provider: providerNetwork, plain: plainNetwork}
		addContractPayoutTestClients(ctx, networks)
		addProviderWorkSessionTestProvideKeys(ctx, provider)
		staleTime := server.NowUtc().Add(-30 * 24 * time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $1 WHERE client_id = ANY($2::uuid[])`, staleTime, []server.Id{provider, plain}))
		})
		// the day is recorded before the observation, so no connect leaves a
		// writer in the query scope
		for clientId, networkId := range networks {
			waitConnectDayWrites(recordConnectDayForTest(ctx, networkId, clientId, server.NowUtc()))
		}
		handlerId := CreateNetworkClientHandler(ctx)
		endedHandlerId := CreateNetworkClientHandler(ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_client_handler WHERE handler_id = $1`, endedHandlerId))
		})

		observer, closeObservation := providerWorkObserveRuntimeQueries(t, ctx)
		defer closeObservation()
		connect := func(clientId server.Id, handlerId server.Id) server.Id {
			connectionId, _, _, _, err := ConnectNetworkClientWithIpFamily(ctx, clientId, "192.0.2.60:10060", handlerId, 4, networks[clientId])
			server.Raise(err)
			return connectionId
		}
		for _, clientId := range []server.Id{provider, plain} {
			server.Raise(DisconnectNetworkClient(ctx, connect(clientId, handlerId)))
			if retired, deferred := RetireNetworkClientHandlerConnection(ctx, handlerId, connect(clientId, handlerId), server.NowUtc()); !retired || deferred {
				t.Fatalf("the reconcile's retire returned retired %t deferred %t", retired, deferred)
			}
			connect(clientId, endedHandlerId)
			// the last connection stays open
			connect(clientId, handlerId)
		}
		CloseExpiredNetworkClientHandlers(ctx, server.NowUtc().Add(-time.Hour))
		// the owners that delete a client's connections with the client
		server.Tx(ctx, func(tx server.PgTx) {
			providerWorkLockCurrentSessionMutationInTx(ctx, tx, provider, plain)
		})
		if err := DisconnectNetworkClient(ctx, server.NewId()); err == nil {
			t.Fatal("the disconnect of a connection that does not exist succeeded")
		}
		closeObservation()

		observer.requireNoCatalog(t, "insert into network_client_connection", "delete from network_client_connection", "for update skip locked")
		observer.requireAbsent(t, "advisory", "provider_work", "lock table")
		heads, events, receipts, connections := sessionJournalCounts(t, ctx, provider, plain)
		if heads != 0 || events != 0 || receipts != 0 {
			t.Fatalf("connections without a signer wrote heads=%d events=%d receipts=%d", heads, events, receipts)
		}
		if connections != 2 {
			t.Fatalf("%d connections remain, want each client's open one", connections)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var open, seen int
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT
						(SELECT count(*) FROM network_client_connection WHERE client_id = ANY($1::uuid[]) AND connected AND handler_id = $2),
						(SELECT count(*) FROM network_client WHERE client_id = ANY($1::uuid[]) AND has_connected AND $3 < auth_time)
				`,
				[]server.Id{provider, plain},
				handlerId,
				staleTime,
			).Scan(&open, &seen))
			if open != 2 || seen != 2 {
				t.Fatalf("open=%d clients seen=%d, want 2 and 2", open, seen)
			}
		})
	})
}

// A connection owner of an earlier release, as it runs beside this one during a
// deploy: it fences the endpoint, opts in and writes the row.
func earlierReleaseConnectionTx(ctx context.Context, tx server.PgTx, clientId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, providerWorkSessionMutationBridgeSql))
	server.RaisePgResult(tx.Exec(ctx, providerWorkEndpointWriteLockSQL, []server.Id{clientId}))
	journalConnectionWritesInTx(ctx, tx)
}

// Beside an earlier release's owner that holds a client's fence, this release
// connects and disconnects the same client at once. The earlier owner journals
// its own connection as before and nothing of this release's, and it retires a
// connection this release admitted.
func TestConnectionOwnersRunBesideAnEarlierRelease(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		clientId, networkId := server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{clientId: networkId})
		addProviderWorkSessionTestProvideKeys(ctx, clientId)
		waitConnectDayWrites(recordConnectDayForTest(ctx, networkId, clientId, server.NowUtc()))
		handlerId := CreateNetworkClientHandler(ctx)

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		earlier, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		server.Raise(err)
		defer rollbackCloseReportTestTransaction(ctx, earlier)
		earlierConnectionId := server.NewId()
		earlierReleaseConnectionTx(ctx, earlier, clientId)
		server.RaisePgResult(earlier.Exec(
			ctx,
			`
				INSERT INTO network_client_connection (
					client_id, connection_id, connect_time, connection_host,
					connection_service, connection_block, handler_id
				)
				VALUES ($1, $2, $3, 'synthetic.example', 'test', 'test', $4)
			`,
			clientId,
			earlierConnectionId,
			server.NowUtc(),
			handlerId,
		))

		// the fence is held: an owner that waits on it fails at this deadline
		ownerCtx, cancelOwner := context.WithTimeout(ctx, 10*time.Second)
		defer cancelOwner()
		var connectionId server.Id
		if r := server.HandleError(func() {
			connectionId, _, _, _, err = ConnectNetworkClientWithIpFamily(ownerCtx, clientId, "192.0.2.61:10061", handlerId, 4, networkId)
			server.Raise(err)
			var closedConnectionId server.Id
			closedConnectionId, _, _, _, err = ConnectNetworkClientWithIpFamily(ownerCtx, clientId, "192.0.2.62:10062", handlerId, 4, networkId)
			server.Raise(err)
			server.Raise(DisconnectNetworkClient(ownerCtx, closedConnectionId))
		}); r != nil {
			t.Fatalf("a connection owner failed beside the earlier release's: %v", r)
		}
		server.Raise(earlier.Commit(ctx))

		heads, events, receipts, connections := sessionJournalCounts(t, ctx, clientId)
		if heads != 1 || events != 1 || receipts != 0 || connections != 2 {
			t.Fatalf("heads=%d events=%d receipts=%d connections=%d, want the earlier release's admit alone and two open connections", heads, events, receipts, connections)
		}

		// the earlier release's handler expiry retires this release's
		// connection, whose admit the journal lacks
		server.Tx(ctx, func(tx server.PgTx) {
			earlierReleaseConnectionTx(ctx, tx, clientId)
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_client_connection WHERE connection_id = $1`, connectionId))
		}, server.TxReadCommitted)
		// and this release retires the earlier one's
		server.Raise(DisconnectNetworkClient(ctx, earlierConnectionId))
		heads, events, receipts, connections = sessionJournalCounts(t, ctx, clientId)
		if heads != 1 || events != 2 || receipts != 0 || connections != 0 {
			t.Fatalf("heads=%d events=%d receipts=%d connections=%d after both retired, want one more event and no connection", heads, events, receipts, connections)
		}
	})
}
