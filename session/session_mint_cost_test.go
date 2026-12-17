package session

// The cost of a mint once sessions are on (postmortem
// 2026-12-08-sessions-switch-on). On 2026-12-08 the switch-on made almost
// every mint a session mint, and two of its costs took Main's database to 99%:
//   - AssociateSessionClientInTx updated the client row on every mint, even
//     when the row already held the credential's session;
//   - the first check of every credential minted on a new session missed its
//     revocation record and asked SQL (session journal, state query, facts,
//     root), at connect, the proxies and the api.
// A mint now writes the row only when the binding changes, and projects the
// credential it signs into its revocation record.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// Counts the statements a traced fixture issues, all of them and those that
// contain a fragment.
type mintCostTrace struct {
	stateLock  sync.Mutex
	fragment   string
	statements int
	matching   int
}

func (self *mintCostTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statements += 1
	if self.fragment != "" && strings.Contains(data.SQL, self.fragment) {
		self.matching += 1
	}
	return ctx
}

func (self *mintCostTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// The statements, and those with the fragment, that fn issued.
func (self *mintCostTrace) during(t testing.TB, ctx context.Context, fn func()) (statements int, matching int) {
	t.Helper()
	self.stateLock.Lock()
	self.statements, self.matching = 0, 0
	self.stateLock.Unlock()
	scope, err := server.NewTestPgQueryScope(ctx, self)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if err := scope.Close(); err != nil {
				t.Fatal(err)
			}
		}()
		fn()
	}()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.statements, self.matching
}

const mintCostBindingUpdate = "UPDATE network_client SET session_id"

// Root cause: every mint on a client's session rewrote the client's row, even
// when the row already held that session and lineage time. Only a changed
// binding is written.
func TestAssociateSessionClientWritesOnlyAChangedBinding(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		credential := network.client(ctx, nil, true)
		sessionId := server.NewId()
		credential.SessionId = &sessionId
		trace := &mintCostTrace{fragment: mintCostBindingUpdate}
		associate := func() int {
			_, updates := trace.during(t, ctx, func() {
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(AssociateSessionClientInTx(ctx, tx, credential, false))
				})
			})
			return updates
		}
		if updates := associate(); updates != 1 {
			t.Fatalf("binding the client to its session wrote %d updates, want 1", updates)
		}
		if updates := associate(); updates != 0 {
			t.Fatalf("a client already bound to the credential's session was written %d times, want 0", updates)
		}
		// a lineage time the row does not hold is written
		credential.CreateTime = credential.CreateTime.Add(time.Second)
		if updates := associate(); updates != 1 {
			t.Fatalf("a changed lineage time wrote %d updates, want 1", updates)
		}
		if updates := associate(); updates != 0 {
			t.Fatalf("the changed lineage time, once bound, was written %d more times, want 0", updates)
		}
		var bound server.Id
		var created time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT session_id,session_create_time FROM network_client WHERE client_id=$1`, *credential.ClientId).Scan(&bound, &created))
		})
		if bound != sessionId || !created.Equal(credential.CreateTime.Truncate(time.Microsecond)) {
			t.Fatalf("the row holds %s at %s, want %s at %s", bound, created, sessionId, credential.CreateTime)
		}
	})
}

// The comparison is the database's: a lineage time the row holds at
// microseconds equals the credential's at nanoseconds, and nothing else does.
func TestSessionAssociationCurrent(t *testing.T) {
	sessionId, otherId := server.NewId(), server.NewId()
	createTime := time.Date(2026, 12, 8, 9, 27, 43, 123456789, time.UTC)
	stored := createTime.Truncate(time.Microsecond)
	credential := &ByJwt{SessionId: &sessionId, CreateTime: createTime}
	if !sessionAssociationCurrent(&sessionId, &stored, credential) {
		t.Fatal("a row holding the session at microsecond resolution is not current")
	}
	later := stored.Add(time.Microsecond)
	for _, c := range []struct {
		name       string
		associated *server.Id
		created    *time.Time
		credential *ByJwt
	}{
		{"no session bound", nil, &stored, credential},
		{"no lineage time", &sessionId, nil, credential},
		{"another session", &otherId, &stored, credential},
		{"another lineage time", &sessionId, &later, credential},
		{"a credential without a session", &sessionId, &stored, &ByJwt{CreateTime: createTime}},
	} {
		if sessionAssociationCurrent(c.associated, c.created, c.credential) {
			t.Errorf("%s: reported current", c.name)
		}
	}
}

// The first check of a credential, as connect's lease recheck runs it: the
// statements it issued, and whether the record answered it.
func mintCostFirstCheck(t testing.TB, ctx context.Context, credential *ByJwt) (statements int, recordValid bool) {
	t.Helper()
	kind := "account"
	if credential.ClientId != nil {
		kind = "client"
	}
	labels := stateQuerySourceLabels[stateQuerySourceFromContext(ctx)]
	valid := revocationRecordCheckCounter.WithLabelValues(labels[0], labels[1], kind, "record_valid")
	before := testutil.ToFloat64(valid)
	trace := &mintCostTrace{}
	statements, _ = trace.during(t, ctx, func() {
		if err := ValidateByJwtState(ctx, credential, credential.ClientId != nil); err != nil {
			t.Fatalf("the minted credential's first check: %v", err)
		}
	})
	return statements, testutil.ToFloat64(valid)-before == 1
}

// Root cause: the first check of a network credential minted on a new session
// (a legacy token's renewal starts its lineage's session) missed its record
// and ran the SQL fallback. The mint projects it, so the check reads the
// record and issues no statement.
func TestMintedNetworkCredentialFirstCheckReadsItsRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetRevocationRecordEnabled(true)()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		renewed, err := legacyRenewalTestRenew(t, ctx, legacyRenewalTestNetworkToken(t, network))
		if err != nil {
			t.Fatal(err)
		}
		if renewed.SessionId == nil {
			t.Fatal("the renewal started no session")
		}
		statements, recordValid := mintCostFirstCheck(t, ctx, renewed)
		if !recordValid || statements != 0 {
			t.Fatalf("the first check answered from the record: %t, with %d statements; want the record and none", recordValid, statements)
		}
	})
}

// Root cause, for a client credential: the first check of a client's token
// minted on a new session read s:<session> and c:<client> in the root's
// record, found neither, and ran the SQL fallback. The mint projects both.
func TestMintedClientCredentialFirstCheckReadsItsRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetRevocationRecordEnabled(true)()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		legacy := network.client(ctx, nil, true)
		renewed, err := legacyRenewalTestRenew(t, ctx, legacy)
		if err != nil {
			t.Fatal(err)
		}
		if renewed.SessionId == nil || renewed.RootClientId == nil {
			t.Fatalf("the renewal carries session %v and root %v, want both", renewed.SessionId, renewed.RootClientId)
		}
		statements, recordValid := mintCostFirstCheck(t, ctx, renewed)
		if !recordValid || statements != 0 {
			t.Fatalf("the first check answered from the record: %t, with %d statements; want the record and none", recordValid, statements)
		}
		// the renewal's own binding is written once, by the first renewal
		trace := &mintCostTrace{fragment: mintCostBindingUpdate}
		_, updates := trace.during(t, ctx, func() {
			if _, err := legacyRenewalTestRenew(t, ctx, renewed); err != nil {
				t.Fatal(err)
			}
		})
		if updates != 0 {
			t.Fatalf("renewing a client token already bound to its session wrote %d updates, want 0", updates)
		}
	})
}

// A client credential whose root the mint's transaction did not resolve is
// not projected: deactivation tombstones only the actual root's shard, so a
// projection under a claimed root could outlive the client.
func TestMintProjectsNoClientWithoutAResolvedRoot(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetRevocationRecordEnabled(true)()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		credential := network.client(ctx, nil, true)
		claimed := server.NewId()
		credential.RootClientId = &claimed
		server.Tx(ctx, func(tx server.PgTx) {
			projectMintedRevocationRecordInTx(ctx, tx, credential)
		})
		if _, ok, err := Testing_RevocationRecordField(ctx, revocationRecordKey(DefaultRevocationRecordSettings(), network.networkId, claimed), revocationClientField(*credential.ClientId)); err != nil || ok {
			t.Fatalf("a client under an unresolved root claim was projected (%t, %v)", ok, err)
		}
	})
}

// A mint's projection never overwrites a tombstone: a client deactivated, or
// a session revoked, while a mint of it was in flight stays refused.
func TestMintProjectionKeepsTombstones(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetRevocationRecordEnabled(true)()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		credential := network.client(ctx, nil, true)
		sessionId := server.NewId()
		credential.SessionId = &sessionId
		key := revocationRecordKey(DefaultRevocationRecordSettings(), network.networkId, *credential.ClientId)
		if err := writeRevocationTombstones(ctx, DefaultRevocationRecordSettings(), map[string][]string{key: {revocationClientField(*credential.ClientId), revocationSessionField(sessionId)}}); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(AssociateSessionClientInTx(ctx, tx, credential, false))
			projectMintedRevocationRecordInTx(ctx, tx, credential)
		})
		for _, field := range []string{revocationClientField(*credential.ClientId), revocationSessionField(sessionId)} {
			value, ok, err := Testing_RevocationRecordField(ctx, key, field)
			if err != nil || !ok || value != revocationTombstone {
				t.Fatalf("%s reads %q (%t, %v), want the tombstone", field, value, ok, err)
			}
		}
	})
}
