package model

// §13.7's remembered sign-ins (tls_sign_in_model.go): a redemption's upsert keeps the first sign-in and takes the rest,
// the visitor's list and forget, the 90-day retention past the last sign-in that keeps a held network's rows, the
// invited audience's read of a visitor's verified emails, and the metadata rows the new columns show under (I-18).

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A part-0 hold on network, placed now and ending at expireTime.
func tlsSignInTestPlaceHold(ctx context.Context, networkId server.Id, expireTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time)
			VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4)
			`,
			networkId,
			server.NewId(),
			server.NowUtc(),
			expireTime.UTC(),
		))
	})
}

// A user row with no sign-in method yet, created by authType.
func tlsSignInTestUser(ctx context.Context, authType AuthType, userAuth *string) server.Id {
	userId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type, user_auth) VALUES ($1, $2, $3, $4)`,
			userId,
			"tls-sign-in-test",
			string(authType),
			userAuth,
		))
	})
	return userId
}

// A password sign-in row of the user's, verified or not.
func tlsSignInTestPasswordAuth(ctx context.Context, userId server.Id, userAuth string, userAuthType UserAuthType, verified bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user_auth_password (user_id, user_auth, auth_type, verified) VALUES ($1, $2, $3, $4)`,
			userId,
			userAuth,
			string(userAuthType),
			verified,
		))
	})
}

// An Apple, Google or Microsoft sign-in row of the user's.
func tlsSignInTestSsoAuth(ctx context.Context, userId server.Id, userAuth string, authType AuthType) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth) VALUES ($1, $2, $3, $4)`,
			userId,
			string(authType),
			"synthetic-jwt",
			userAuth,
		))
	})
}

// The first sign-in stays the first; each later one moves the last, the network, the client and accept_charge, and a
// late upsert never moves the last sign-in back.
func TestTlsSignInUpsertKeepsTheFirstSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		userId, networkId, otherNetworkId := server.NewId(), server.NewId(), server.NewId()
		origin := "https://shop.label1.root.example"
		first := server.NowUtc().Truncate(time.Millisecond)
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: networkId, Origin: origin, LastTime: first})

		signIn := GetTlsSignIn(ctx, userId, origin)
		if signIn == nil {
			t.Fatal("no remembered sign-in")
		}
		connect.AssertEqual(t, signIn.NetworkId, networkId)
		connect.AssertEqual(t, signIn.ClientId == nil, true)
		connect.AssertEqual(t, signIn.FirstTime.Equal(first), true)
		connect.AssertEqual(t, signIn.LastTime.Equal(first), true)
		connect.AssertEqual(t, signIn.AcceptCharge, false)

		clientId := server.NewId()
		second := first.Add(time.Hour)
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: otherNetworkId, Origin: origin, ClientId: &clientId, LastTime: second, AcceptCharge: true})
		signIn = GetTlsSignIn(ctx, userId, origin)
		connect.AssertEqual(t, signIn.NetworkId, otherNetworkId)
		connect.AssertEqual(t, *signIn.ClientId, clientId)
		connect.AssertEqual(t, signIn.FirstTime.Equal(first), true)
		connect.AssertEqual(t, signIn.LastTime.Equal(second), true)
		connect.AssertEqual(t, signIn.AcceptCharge, true)

		// an upsert stamped before the last keeps the last
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: otherNetworkId, Origin: origin, LastTime: first, AcceptCharge: true})
		connect.AssertEqual(t, GetTlsSignIn(ctx, userId, origin).LastTime.Equal(second), true)

		// another origin and another user are rows of their own
		connect.AssertEqual(t, GetTlsSignIn(ctx, userId, "https://shop.label1.root.example:8443") == nil, true)
		connect.AssertEqual(t, GetTlsSignIn(ctx, server.NewId(), origin) == nil, true)
	})
}

// The list is the user's sign-ins in one network, the newest first; a forget removes one and answers whether it was
// there.
func TestTlsSignInListAndForget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		userId, networkId, otherNetworkId := server.NewId(), server.NewId(), server.NewId()
		now := server.NowUtc().Truncate(time.Millisecond)
		for i, origin := range []string{"https://a.label1.root.example", "https://b.label1.root.example", "https://c.label1.root.example"} {
			UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: networkId, Origin: origin, LastTime: now.Add(time.Duration(i) * time.Minute)})
		}
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: otherNetworkId, Origin: "https://d.label1.root.example", LastTime: now})
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: server.NewId(), NetworkId: networkId, Origin: "https://a.label1.root.example", LastTime: now})

		origins := []string{}
		for _, signIn := range ListTlsSignIns(ctx, userId, networkId) {
			origins = append(origins, signIn.Origin)
		}
		connect.AssertEqual(t, origins, []string{"https://c.label1.root.example", "https://b.label1.root.example", "https://a.label1.root.example"})

		connect.AssertEqual(t, RemoveTlsSignIn(ctx, userId, "https://b.label1.root.example"), true)
		connect.AssertEqual(t, RemoveTlsSignIn(ctx, userId, "https://b.label1.root.example"), false)
		connect.AssertEqual(t, GetTlsSignIn(ctx, userId, "https://b.label1.root.example") == nil, true)
		connect.AssertEqual(t, len(ListTlsSignIns(ctx, userId, networkId)), 2)
	})
}

// A row goes Retention past its last sign-in, oldest first in batches, and not before; a network a live hold names
// keeps its rows until the hold ends.
func TestRemoveExpiredTlsSignInsKeepsRecentAndHeldRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		settings := DefaultTlsSignInSettings()
		connect.AssertEqual(t, settings.Retention, 90*24*time.Hour)
		settings.RetentionBatchSize = 2
		now := server.NowUtc().Truncate(time.Millisecond)
		networkId, heldNetworkId := server.NewId(), server.NewId()
		expired := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		for _, userId := range expired {
			UpsertTlsSignIn(ctx, &TlsSignIn{UserId: userId, NetworkId: networkId, Origin: "https://web.label1.root.example", LastTime: now.Add(-settings.Retention - time.Minute)})
		}
		recentUserId, heldUserId := server.NewId(), server.NewId()
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: recentUserId, NetworkId: networkId, Origin: "https://web.label1.root.example", LastTime: now.Add(-settings.Retention + time.Minute)})
		UpsertTlsSignIn(ctx, &TlsSignIn{UserId: heldUserId, NetworkId: heldNetworkId, Origin: "https://web.label1.root.example", LastTime: now.Add(-settings.Retention - time.Hour)})
		tlsSignInTestPlaceHold(ctx, heldNetworkId, now.Add(24*time.Hour))

		removed, more := RemoveExpiredTlsSignInsWithSettings(ctx, now, settings)
		connect.AssertEqual(t, removed, int64(3))
		connect.AssertEqual(t, more, false)
		for _, userId := range expired {
			connect.AssertEqual(t, GetTlsSignIn(ctx, userId, "https://web.label1.root.example") == nil, true)
		}
		connect.AssertEqual(t, GetTlsSignIn(ctx, recentUserId, "https://web.label1.root.example") != nil, true)
		connect.AssertEqual(t, GetTlsSignIn(ctx, heldUserId, "https://web.label1.root.example") != nil, true)

		// two days on, past the hold's end, the held row goes, and so does the recent one, now past its 90 days
		removed, _ = RemoveExpiredTlsSignInsWithSettings(ctx, now.Add(48*time.Hour), settings)
		connect.AssertEqual(t, removed, int64(2))
		connect.AssertEqual(t, GetTlsSignIn(ctx, heldUserId, "https://web.label1.root.example") == nil, true)
		connect.AssertEqual(t, GetTlsSignIn(ctx, recentUserId, "https://web.label1.root.example") == nil, true)
	})
}

// The invited audience's emails are those the account holds by a proof: a verified email sign-in, an Apple, Google or
// Microsoft sign-in's email, and the email an account created by one of those holds, each lowercased once. An
// unverified email, a phone and an email or password account's own column alone name none.
func TestTlsSignInVerifiedEmailsAreTheProvenOnes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		tag := strings.ToLower(server.NewId().String())
		verified := "verified-" + tag + "@mail.example"
		unverified := "unverified-" + tag + "@mail.example"
		sso := "sso-" + tag + "@mail.example"
		created := "created-" + tag + "@mail.example"

		userId := tlsSignInTestUser(ctx, AuthTypeGoogle, &created)
		tlsSignInTestPasswordAuth(ctx, userId, strings.ToUpper(verified), UserAuthTypeEmail, true)
		tlsSignInTestPasswordAuth(ctx, userId, "+1 555-0100", UserAuthTypePhone, true)
		tlsSignInTestSsoAuth(ctx, userId, sso, AuthTypeApple)
		tlsSignInTestSsoAuth(ctx, userId, created, AuthTypeGoogle)

		emails := GetTlsVisitorVerifiedEmails(ctx, userId)
		slices.Sort(emails)
		want := []string{created, sso, verified}
		slices.Sort(want)
		connect.AssertEqual(t, emails, want)

		// an email account's own column, and an unverified sign-in, prove nothing
		passwordUserId := tlsSignInTestUser(ctx, AuthTypePassword, &unverified)
		tlsSignInTestPasswordAuth(ctx, passwordUserId, unverified, UserAuthTypeEmail, false)
		connect.AssertEqual(t, GetTlsVisitorVerifiedEmails(ctx, passwordUserId), []string{})
		// a user with no sign-in method at all
		connect.AssertEqual(t, GetTlsVisitorVerifiedEmails(ctx, tlsSignInTestUser(ctx, AuthTypeGuest, nil)), []string{})
	})
}

// The metadata row each new column shows under (§2.8, I-18), with words of that row's text that name it: the
// remembered sign-ins under tls-5 and the code's signing-in client under api-11 (tls-signin-plan-metadata-rows).
var tlsSignInColumnRows = map[string][2]string{
	"network_tls_sign_in.user_id":       {"tls-5", "per visitor and published origin a remembered sign-in"},
	"network_tls_sign_in.origin":        {"tls-5", "per visitor and published origin a remembered sign-in"},
	"network_tls_sign_in.network_id":    {"tls-5", "a remembered sign-in (network"},
	"network_tls_sign_in.ur_client_id":  {"tls-5", "signing-in client"},
	"network_tls_sign_in.first_time":    {"tls-5", "first and last sign-in"},
	"network_tls_sign_in.last_time":     {"tls-5", "first and last sign-in"},
	"network_tls_sign_in.accept_charge": {"tls-5", "whether it consented to accept_charge"},

	"oauth_authorization_code.ur_client_id": {"api-11", "an authorization code's signing-in client"},
}

// Every column of network_tls_sign_in and the code's ur_client_id map to a row whose store names the table, or the
// column on the existing table, and whose words name the column; no mapped column is missing.
func TestTlsSignInColumnsMapToMetadataRows(t *testing.T) {
	listPath := "../../sidecar/metadata_list.yml"
	listBytes, err := os.ReadFile(listPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("no sidecar checkout beside the server (%s)", listPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	rowText := func(rowId string) string {
		lines := strings.Split(string(listBytes), "\n")
		for i, line := range lines {
			if line != rowId+":" {
				continue
			}
			row := []string{}
			for _, next := range lines[i+1:] {
				if !strings.HasPrefix(next, "  ") {
					break
				}
				row = append(row, next)
			}
			return strings.Join(row, "\n")
		}
		return ""
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		columns := map[string]bool{}
		server.MaintenanceDb(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT table_name || '.' || column_name
				FROM information_schema.columns
				WHERE
					table_schema = current_schema() AND (
						table_name = 'network_tls_sign_in' OR
						(table_name = 'oauth_authorization_code' AND column_name = 'ur_client_id')
					)
			`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					server.Raise(result.Scan(&column))
					columns[column] = true
				}
			})
		})
		for column := range columns {
			mapped, ok := tlsSignInColumnRows[column]
			if !ok {
				t.Errorf("%s maps to no row of §2.8's list", column)
				continue
			}
			row := rowText(mapped[0])
			table, columnName, _ := strings.Cut(column, ".")
			stored := table
			if table == "oauth_authorization_code" {
				stored = table + " (" + columnName
			}
			if !strings.Contains(row, stored) {
				t.Errorf("%s: row %s does not store %s", column, mapped[0], stored)
			}
			if !strings.Contains(row, mapped[1]) {
				t.Errorf("%s: row %s does not say %q", column, mapped[0], mapped[1])
			}
		}
		for column := range tlsSignInColumnRows {
			if !columns[column] {
				t.Errorf("%s is mapped but does not exist", column)
			}
		}
	})
}
