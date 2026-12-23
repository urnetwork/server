package model

// A new client row is inserted with the session its credential is minted on
// (postmortem 2026-12-08-sessions-switch-on). On 2026-12-08 every new client
// minted on a session, an app's client or a hosted proxy's child, was inserted
// without one and then updated to it in the same transaction: a second row
// version for every new client and, since session_id is indexed, a new entry
// in every index of network_client. The insert now carries the session, and
// AssociateSessionClientInTx finds the row bound.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Counts the session binding updates of network_client a traced fixture
// issues.
type clientSessionColumnsTrace struct {
	stateLock sync.Mutex
	updates   int
}

func (self *clientSessionColumnsTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "UPDATE network_client SET session_id=$3") {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.updates += 1
	}
	return ctx
}

func (self *clientSessionColumnsTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// The binding updates mint issued, and the client and token it returned.
func clientSessionColumnsMint(t testing.TB, ctx context.Context, mint func() (*AuthNetworkClientResult, error)) (int, server.Id, *session.ByJwt) {
	t.Helper()
	trace := &clientSessionColumnsTrace{}
	scope, err := server.NewTestPgQueryScope(ctx, trace)
	if err != nil {
		t.Fatal(err)
	}
	result, err := func() (*AuthNetworkClientResult, error) {
		defer func() {
			if err := scope.Close(); err != nil {
				t.Fatal(err)
			}
		}()
		return mint()
	}()
	if err != nil || result == nil || result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("client mint: %+v %v", result, err)
	}
	claims, err := session.ParseByJwt(ctx, *result.ByClientJwt)
	if err != nil {
		t.Fatal(err)
	}
	trace.stateLock.Lock()
	defer trace.stateLock.Unlock()
	return trace.updates, *result.ClientId, claims
}

// The session columns of a client row.
func clientSessionColumns(t testing.TB, ctx context.Context, clientId server.Id) (*server.Id, *time.Time) {
	t.Helper()
	var sessionId *server.Id
	var createTime *time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT session_id,session_create_time FROM network_client WHERE client_id=$1`, clientId).Scan(&sessionId, &createTime))
	})
	return sessionId, createTime
}

func assertClientSessionColumns(t testing.TB, ctx context.Context, clientId server.Id, claims *session.ByJwt) {
	t.Helper()
	sessionId, createTime := clientSessionColumns(t, ctx, clientId)
	if sessionId == nil || claims.SessionId == nil || *sessionId != *claims.SessionId {
		t.Fatalf("the client row holds session %v, want the token's %v", sessionId, claims.SessionId)
	}
	if createTime == nil || !createTime.Equal(claims.CreateTime.Truncate(time.Microsecond)) {
		t.Fatalf("the client row holds lineage time %v, want the token's %s", createTime, claims.CreateTime)
	}
}

// Root cause, for an app's client: auth-client under a signed-in network
// credential inserted the client without its session and then updated it.
func TestAuthClientRowIsInsertedWithItsSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		updates, clientId, claims := clientSessionColumnsMint(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(&AuthNetworkClientArgs{Description: "app client", DeviceSpec: "test"}, network.signin)
		})
		if updates != 0 {
			t.Fatalf("auth-client updated the new client's session binding %d times, want 0", updates)
		}
		if claims.SessionId == nil || *claims.SessionId != *network.signin.ByJwt.SessionId {
			t.Fatalf("the client's token carries session %v, want the sign-in's %v", claims.SessionId, network.signin.ByJwt.SessionId)
		}
		assertClientSessionColumns(t, ctx, clientId, claims)
	})
}

// Root cause, for a hosted child: a child minted from its parent's token, as a
// hosted proxy's window client is, inserted the child without the session it
// carries and then updated it.
func TestChildClientRowIsInsertedWithItsSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		networkId, userId, deviceId, parentId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "child-session-columns", userId)
		Testing_CreateDevice(ctx, networkId, deviceId, parentId, "parent", "parent")
		// the parent's token renewed onto the session of its lineage, as a
		// token from before sessions is at its first renewal
		legacy := session.NewByJwt(networkId, userId, "child-session-columns", false, false).Client(deviceId, parentId)
		legacySession := session.NewLocalClientSession(ctx, "192.0.2.1:1", legacy)
		defer legacySession.Cancel()
		signed, err := session.RenewSessionCredential(legacySession, "child-session-columns", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		parent, err := session.ParseByJwt(ctx, signed)
		if err != nil || parent.SessionId == nil {
			t.Fatalf("the parent's renewal carries session %v (%v), want one", parent, err)
		}
		parentSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", parent)
		defer parentSession.Cancel()
		updates, childId, claims := clientSessionColumnsMint(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClientFromParent(&AuthNetworkClientArgs{SourceClientId: &parentId, Description: "child", DeviceSpec: "child"}, parentSession)
		})
		if updates != 0 {
			t.Fatalf("the child mint updated the new child's session binding %d times, want 0", updates)
		}
		if claims.SessionId == nil || *claims.SessionId != *parent.SessionId {
			t.Fatalf("the child's token carries session %v, want its parent's %s", claims.SessionId, *parent.SessionId)
		}
		assertClientSessionColumns(t, ctx, childId, claims)
	})
}

// A new client minted on no session is inserted with none, as before.
func TestClientRowWithoutASessionIsInsertedWithNone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(false)()
		ctx := t.Context()
		networkId, userId, deviceId, parentId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "child-no-session", userId)
		Testing_CreateDevice(ctx, networkId, deviceId, parentId, "parent", "parent")
		parent := session.NewByJwt(networkId, userId, "child-no-session", false, false).Client(deviceId, parentId)
		parentSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", parent)
		defer parentSession.Cancel()
		_, childId, claims := clientSessionColumnsMint(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClientFromParent(&AuthNetworkClientArgs{SourceClientId: &parentId, Description: "child", DeviceSpec: "child"}, parentSession)
		})
		if claims.SessionId != nil {
			t.Fatalf("the child's token carries session %s with creation off", *claims.SessionId)
		}
		if sessionId, createTime := clientSessionColumns(t, ctx, childId); sessionId != nil || createTime != nil {
			t.Fatalf("the child row holds session %v at %v, want none", sessionId, createTime)
		}
	})
}
