package oauth

// Against the database: `oauth client-delete` (client_delete.go) deletes only
// the named clients, only with its dry run's digest, and never a client a
// network outside the allow list used.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func testClientDeleteSaveClient(ctx context.Context, clientId string, clientType string, name string) {
	saveClient(ctx, &Client{
		ClientId:        clientId,
		ClientType:      clientType,
		ClientName:      name,
		ApplicationType: ApplicationTypeWeb,
		RedirectUris:    []string{"https://client.example/callback"},
		Scopes:          []string{ScopeMcpRead},
	}, time.Time{})
}

func testClientDeleteConsent(ctx context.Context, clientId string, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO oauth_consent (user_id, client_id, network_id, scope)
			VALUES ($1, $2, $3, 'mcp:read')
			`,
			server.NewId(),
			clientId,
			networkId,
		))
	})
}

func testClientDeleteCode(ctx context.Context, clientId string, networkId server.Id) {
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO oauth_authorization_code (
				code_hash, client_id, user_id, network_id, redirect_uri, code_challenge,
				code_challenge_method, resource, scope, auth_time, expire_time
			)
			VALUES ($1, $2, $3, $4, 'https://client.example/callback', 'challenge', 'S256', 'https://mcp.bringyour.com', 'mcp:read', $5, $6)
			`,
			[]byte(server.NewId().String()),
			clientId,
			server.NewId(),
			networkId,
			now,
			now.Add(time.Minute),
		))
	})
}

// A refresh token row; revoked when revokeTime is set.
func testClientDeleteRefreshToken(ctx context.Context, clientId string, networkId server.Id, revokeTime *time.Time) []byte {
	now := server.NowUtc()
	tokenHash := []byte(server.NewId().String())
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO oauth_refresh_token (
				token_hash, family_id, client_id, user_id, network_id, resource, scope,
				auth_time, expire_time, revoke_time
			)
			VALUES ($1, $2, $3, $4, $5, 'https://mcp.bringyour.com', 'mcp:read offline_access', $6, $7, $8)
			`,
			tokenHash,
			server.NewId(),
			clientId,
			server.NewId(),
			networkId,
			now,
			now.Add(24*time.Hour),
			revokeTime,
		))
	})
	return tokenHash
}

// The rows that refer to a client, and whether the client is registered.
type testClientDeleteRows struct {
	registered     bool
	consents       int64
	codes          int64
	refreshTokens  int64
	revokedTokens  int64
	revokeTimeSums string // the revoke times, ordered
}

func testClientDeleteRead(t testing.TB, ctx context.Context, clientId string) testClientDeleteRows {
	rows := testClientDeleteRows{}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT
				EXISTS (SELECT 1 FROM oauth_client WHERE client_id = $1),
				(SELECT COUNT(*) FROM oauth_consent WHERE client_id = $1),
				(SELECT COUNT(*) FROM oauth_authorization_code WHERE client_id = $1),
				(SELECT COUNT(*) FROM oauth_refresh_token WHERE client_id = $1),
				(SELECT COUNT(*) FROM oauth_refresh_token WHERE client_id = $1 AND revoke_time IS NOT NULL),
				COALESCE((SELECT string_agg(revoke_time::text, ',' ORDER BY revoke_time) FROM oauth_refresh_token WHERE client_id = $1), '')
			`,
			clientId,
		).Scan(&rows.registered, &rows.consents, &rows.codes, &rows.refreshTokens, &rows.revokedTokens, &rows.revokeTimeSums))
	})
	return rows
}

// The dry run writes nothing; the commit with its digest deletes the named
// clients with their consents and codes, revokes their open refresh tokens
// (keeping a revoked token's time) and leaves every other client and row as it
// was; the deleted client is unknown to the next lookup; and the same commit
// run again deletes nothing.
func TestClientDeleteCommitDeletesOnlyTheNamedClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		tester := server.NewId()
		other := server.NewId()

		named := "urn_client_testing_named_" + server.NewId().String()
		namedCimd := "https://kvdb.example/" + server.NewId().String() + "/mxss?a=1,2"
		kept := "urn_client_testing_kept_" + server.NewId().String()
		testClientDeleteSaveClient(ctx, named, ClientTypeDynamic, "<img src=x onerror=alert(document.domain)>")
		testClientDeleteSaveClient(ctx, namedCimd, ClientTypeCimd, "Free Money VPN")
		testClientDeleteSaveClient(ctx, kept, ClientTypeDynamic, "OpenCode")

		testClientDeleteConsent(ctx, named, tester)
		testClientDeleteCode(ctx, named, tester)
		testClientDeleteRefreshToken(ctx, named, tester, nil)
		earlier := server.NowUtc().Add(-time.Hour).Truncate(time.Microsecond)
		testClientDeleteRefreshToken(ctx, named, tester, &earlier)
		testClientDeleteConsent(ctx, kept, other)
		testClientDeleteCode(ctx, kept, other)
		testClientDeleteRefreshToken(ctx, kept, other, nil)

		keptBefore := testClientDeleteRead(t, ctx, kept)
		namedBefore := testClientDeleteRead(t, ctx, named)
		if !namedBefore.registered || namedBefore.consents != 1 || namedBefore.codes != 1 || namedBefore.refreshTokens != 2 || namedBefore.revokedTokens != 1 {
			t.Fatalf("setup %+v", namedBefore)
		}

		clientIds := []string{namedCimd, named, named}
		allow := []server.Id{tester}
		plan, err := PlanClientDelete(ctx, clientIds, allow)
		if err != nil || len(plan.Refusals) != 0 || plan.Digest == "" || len(plan.ClientIds) != 2 {
			t.Fatal("dry run", err, plan)
		}
		if testClientDeleteRead(t, ctx, named) != namedBefore || !testClientDeleteRead(t, ctx, namedCimd).registered {
			t.Fatal("the dry run changed a row")
		}

		// a commit without the digest, or with another, deletes nothing
		for _, expect := range []string{"", "0000"} {
			result, err := CommitClientDelete(ctx, clientIds, allow, expect)
			if !errors.Is(err, ErrClientDeleteDigestMismatch) || result == nil || result.DeletedClientCount != 0 {
				t.Fatal("a commit with digest", expect, err, result)
			}
		}
		if testClientDeleteRead(t, ctx, named) != namedBefore {
			t.Fatal("a refused commit changed a row")
		}

		result, err := CommitClientDelete(ctx, clientIds, allow, plan.Digest)
		if err != nil || result.DeletedClientCount != 2 || result.DeletedConsentCount != 1 || result.DeletedCodeCount != 1 || result.RevokedRefreshTokenCount != 1 {
			t.Fatal("commit", err, result)
		}

		namedAfter := testClientDeleteRead(t, ctx, named)
		if namedAfter.registered || namedAfter.consents != 0 || namedAfter.codes != 0 || namedAfter.refreshTokens != 2 || namedAfter.revokedTokens != 2 {
			t.Fatalf("the named client after the commit %+v", namedAfter)
		}
		// the token revoked before keeps its time
		if namedBefore.revokeTimeSums == "" || !strings.Contains(namedAfter.revokeTimeSums, namedBefore.revokeTimeSums) {
			t.Fatal("the revoked token's time changed", namedBefore.revokeTimeSums, namedAfter.revokeTimeSums)
		}
		if testClientDeleteRead(t, ctx, namedCimd).registered {
			t.Fatal("the cimd client is still registered")
		}
		if testClientDeleteRead(t, ctx, kept) != keptBefore {
			t.Fatal("the commit changed a client it did not name")
		}
		if _, err := GetClient(ctx, named); !errors.Is(err, ErrUnknownClient) {
			t.Fatal("the deleted client is still known", err)
		}

		// the same commit again: the clients are gone, so it is refused
		again, err := CommitClientDelete(ctx, clientIds, allow, plan.Digest)
		if !errors.Is(err, ErrClientDeleteRefused) || again == nil || again.DeletedClientCount != 0 {
			t.Fatal("a repeated commit", err, again)
		}
		if testClientDeleteRead(t, ctx, kept) != keptBefore {
			t.Fatal("a repeated commit changed a client it did not name")
		}
	})
}

// A client with any row of a network the allow list does not name, a revoked
// refresh token included, is refused by the dry run and by a commit, which
// deletes nothing, also when the digest came from a dry run that allowed that
// network. URnetwork's own (preregistered) clients are refused too.
func TestClientDeleteRefusesAClientUsedOutsideTheAllowList(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		tester := server.NewId()
		other := server.NewId()

		shared := "urn_client_testing_shared_" + server.NewId().String()
		testClientDeleteSaveClient(ctx, shared, ClientTypeDynamic, "www.urnetwork.com")
		testClientDeleteRefreshToken(ctx, shared, tester, nil)
		revoked := server.NowUtc().Add(-time.Hour)
		testClientDeleteRefreshToken(ctx, shared, other, &revoked)
		before := testClientDeleteRead(t, ctx, shared)

		plan, err := PlanClientDelete(ctx, []string{shared}, []server.Id{tester})
		if err != nil || len(plan.Refusals) != 1 || plan.Digest != "" {
			t.Fatal("dry run", err, plan)
		}
		widened, err := PlanClientDelete(ctx, []string{shared}, []server.Id{tester, other})
		if err != nil || len(widened.Refusals) != 0 || widened.Digest == "" {
			t.Fatal("dry run allowing both", err, widened)
		}
		result, err := CommitClientDelete(ctx, []string{shared}, []server.Id{tester}, widened.Digest)
		if !errors.Is(err, ErrClientDeleteRefused) || result == nil || result.DeletedClientCount != 0 {
			t.Fatal("commit", err, result)
		}
		if testClientDeleteRead(t, ctx, shared) != before {
			t.Fatal("a refused commit changed a row")
		}

		own := "urn_client_testing_own_" + server.NewId().String()
		testClientDeleteSaveClient(ctx, own, ClientTypePreregistered, "Claude")
		ownPlan, err := PlanClientDelete(ctx, []string{own}, nil)
		if err != nil || len(ownPlan.Refusals) != 1 || ownPlan.Digest != "" {
			t.Fatal("a preregistered client", err, ownPlan)
		}
		missing, err := PlanClientDelete(ctx, []string{"urn_client_testing_missing_" + server.NewId().String()}, nil)
		if err != nil || len(missing.Refusals) != 1 || missing.Digest != "" {
			t.Fatal("an unregistered client", err, missing)
		}
	})
}

// A consent, code or refresh token written after the dry run changes the
// digest: the stale commit deletes nothing, and a new dry run's commit
// deletes.
func TestClientDeleteCommitRefusesAStaleDigest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		tester := server.NewId()

		clientId := "urn_client_testing_stale_" + server.NewId().String()
		testClientDeleteSaveClient(ctx, clientId, ClientTypeDynamic, "impersonator")
		testClientDeleteRefreshToken(ctx, clientId, tester, nil)
		plan, err := PlanClientDelete(ctx, []string{clientId}, []server.Id{tester})
		if err != nil || plan.Digest == "" {
			t.Fatal("dry run", err, plan)
		}

		testClientDeleteConsent(ctx, clientId, tester)
		before := testClientDeleteRead(t, ctx, clientId)
		result, err := CommitClientDelete(ctx, []string{clientId}, []server.Id{tester}, plan.Digest)
		if !errors.Is(err, ErrClientDeleteDigestMismatch) || result == nil || result.DeletedClientCount != 0 {
			t.Fatal("a stale commit", err, result)
		}
		if testClientDeleteRead(t, ctx, clientId) != before {
			t.Fatal("a stale commit changed a row")
		}

		fresh, err := PlanClientDelete(ctx, []string{clientId}, []server.Id{tester})
		if err != nil || fresh.Digest == "" || fresh.Digest == plan.Digest {
			t.Fatal("a new dry run", err, fresh)
		}
		result, err = CommitClientDelete(ctx, []string{clientId}, []server.Id{tester}, fresh.Digest)
		if err != nil || result.DeletedClientCount != 1 || result.DeletedConsentCount != 1 || result.RevokedRefreshTokenCount != 1 {
			t.Fatal("the fresh commit", err, result)
		}
	})
}
