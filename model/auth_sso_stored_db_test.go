package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Every token, key, person and address here is synthetic.

type storedSsoTest struct {
	t       testing.TB
	ctx     context.Context
	key     *rsa.PrivateKey
	suffix  string
	address int
}

func newStoredSsoTest(t testing.TB, ctx context.Context) *storedSsoTest {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	restoreKeys := session.Testing_SetSsoJwkKeys([]any{&key.PublicKey})
	restoreClientIds := session.Testing_SetSsoClientIds([]string{"synthetic-client"})
	t.Cleanup(func() {
		restoreClientIds()
		restoreKeys()
	})
	return &storedSsoTest{t: t, ctx: ctx, key: key, suffix: xNameDbTestSuffix()}
}

// the token of a person at a provider, with a name and a picture
func (self *storedSsoTest) mint(authType AuthType, person string) string {
	self.t.Helper()
	claims := gojwt.MapClaims{
		"aud":            "synthetic-client",
		"sub":            "subject-" + person + "-" + self.suffix,
		"email":          person + "-" + self.suffix + "@example.com",
		"email_verified": true,
		"name":           "Synthetic Person",
		"given_name":     "Synthetic",
		"picture":        "https://example.com/synthetic.png",
		"iat":            time.Now().Add(-time.Minute).Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
	}
	switch authType {
	case AuthTypeGoogle:
		claims["iss"] = "https://accounts.google.com"
	case AuthTypeApple:
		claims["iss"] = "https://appleid.apple.com"
	case AuthTypeMicrosoft:
		claims["iss"] = "https://login.microsoftonline.com/" + session.MicrosoftConsumerTenantId + "/v2.0"
		claims["tid"] = session.MicrosoftConsumerTenantId
	}
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims).SignedString(self.key)
	if err != nil {
		self.t.Fatal(err)
	}
	return token
}

func (self *storedSsoTest) clientSession() *session.ClientSession {
	self.address += 1
	// each from its own address, under the per-address attempt limit
	return session.NewLocalClientSession(self.ctx, fmt.Sprintf("198.51.100.%d:40100", self.address), nil)
}

func (self *storedSsoTest) create(authType AuthType, person string, userName string) (networkId server.Id, userId server.Id) {
	self.t.Helper()
	token := self.mint(authType, person)
	clientSession := self.clientSession()
	defer clientSession.Cancel()
	created, err := NetworkCreate(NetworkCreateArgs{
		UserName:    userName,
		AuthJwt:     &token,
		AuthJwtType: &authType,
		// far from every other name: a near one is refused
		NetworkName: "sso" + xNameDbTestSuffix() + xNameDbTestSuffix(),
		Terms:       true,
	}, clientSession)
	if err != nil || created.Error != nil || created.Network == nil {
		self.t.Fatalf("sign-up of %s = %+v, %v", person, created, err)
	}
	networkId = created.Network.NetworkId
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&userId))
	})
	return
}

func (self *storedSsoTest) requireSignsIn(authType AuthType, person string, networkId server.Id) {
	self.t.Helper()
	token := self.mint(authType, person)
	clientSession := self.clientSession()
	defer clientSession.Cancel()
	result, err := AuthLogin(AuthLoginArgs{AuthJwt: &token, AuthJwtType: &authType}, clientSession)
	if err != nil || result.Error != nil || result.Network == nil {
		self.t.Fatalf("sign-in of %s with %s = %+v, %v", person, authType, result, err)
	}
	byJwt, err := session.ParseByJwt(self.ctx, result.Network.ByJwt)
	if err != nil || byJwt.NetworkId != networkId {
		self.t.Fatalf("%s signed in with %s to %v (%v), want %s", person, authType, byJwt, err, networkId)
	}
}

// the tokens of a user's rows: the sign-ins' by provider, and the user's own
func (self *storedSsoTest) stored(userId server.Id) (ssoAuthJwts map[string]string, userAuthJwt string) {
	ssoAuthJwts = map[string]string{}
	server.Db(self.ctx, func(conn server.PgConn) {
		clear(ssoAuthJwts)
		result, err := conn.Query(self.ctx, `SELECT auth_type, auth_jwt FROM network_user_auth_sso WHERE user_id = $1`, userId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var authType, authJwt string
				server.Raise(result.Scan(&authType, &authJwt))
				ssoAuthJwts[authType] = authJwt
			}
		})
		server.Raise(conn.QueryRow(self.ctx, `SELECT COALESCE(auth_jwt, '') FROM network_user WHERE user_id = $1`, userId).Scan(&userAuthJwt))
	})
	return
}

// the stored token holds the person's subject and email, and nothing else
func (self *storedSsoTest) requireStoredForm(label string, authJwt string, person string) {
	self.t.Helper()
	parts := strings.Split(authJwt, ".")
	if len(parts) != 3 || parts[2] != "" {
		self.t.Fatalf("%s: the row keeps a signature, or no token (%d parts)", label, len(parts))
	}
	claimsJson, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		self.t.Fatal(err)
	}
	claims := map[string]any{}
	if err := json.Unmarshal(claimsJson, &claims); err != nil {
		self.t.Fatal(err)
	}
	if len(claims) != 2 || claims["sub"] != "subject-"+person+"-"+self.suffix || claims["email"] != person+"-"+self.suffix+"@example.com" {
		self.t.Fatalf("%s: the row keeps the claims %v", label, claims)
	}
}

// puts back the whole tokens that an earlier server stored
func (self *storedSsoTest) storeWhole(userId server.Id, authType AuthType, person string) {
	token := self.mint(authType, person)
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_user_auth_sso SET auth_jwt = $3 WHERE user_id = $1 AND auth_type = $2`, userId, authType, token))
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_user SET auth_jwt = $3 WHERE user_id = $1 AND auth_type = $2`, userId, authType, token))
	})
}

func testStoredSsoScrubSettings(batchSize int) *NetworkCreateAuditScrubSettings {
	settings := DefaultStoredSsoTokenScrubSettings()
	settings.BatchSize = batchSize
	settings.BatchPause = 0
	return settings
}

// A sign-up and an added sign-in store the subject and the email of the token
// alone, for each provider, and no name that came from it; the person signs in
// again with each.
func TestSsoSignInsStoreOnlySubjectAndEmailDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		self := newStoredSsoTest(t, ctx)

		for _, authType := range []AuthType{AuthTypeGoogle, AuthTypeApple, AuthTypeMicrosoft} {
			person := "person" + authType
			// an app that sends back the name login gave it
			userName := "Synthetic Person"
			networkId, userId := self.create(authType, person, userName)
			ssoAuthJwts, userAuthJwt := self.stored(userId)
			self.requireStoredForm(authType+" sign-in", ssoAuthJwts[authType], person)
			self.requireStoredForm(authType+" user", userAuthJwt, person)
			// Apple's token has no name (session.ParseAppleJwt), so that name is
			// the person's own
			wantUserName := ""
			if authType == AuthTypeApple {
				wantUserName = userName
			}
			if count := countRows(ctx, `SELECT COUNT(*) FROM network_user WHERE user_id = $1 AND user_name = $2`, userId, wantUserName); count != 1 {
				t.Errorf("%s: the account's user_name is not %q", authType, wantUserName)
			}
			if audited := strings.Contains(networkCreateAuditEventDetails(t, ctx, networkId), userName); audited != (wantUserName != "") {
				t.Errorf("%s: the audit holds the name: %t", authType, audited)
			}
			self.requireSignsIn(authType, person, networkId)
		}

		// a name of the person's own stays
		_, userId := self.create(AuthTypeGoogle, "own", "Own Name")
		if count := countRows(ctx, `SELECT COUNT(*) FROM network_user WHERE user_id = $1 AND user_name = 'Own Name'`, userId); count != 1 {
			t.Errorf("a name of the person's own was not kept")
		}

		// a second way in
		addedUserId, _, accountSession := authParityAccount(t, ctx, "storedsso")
		authType := string(AuthTypeGoogle)
		token := self.mint(AuthTypeGoogle, "added")
		added, err := AddAuth(AddAuthMethod{AuthJwt: &token, AuthJwtType: &authType}, accountSession)
		if err != nil || added.Error != nil {
			t.Fatalf("add-auth = %+v, %v", added, err)
		}
		ssoAuthJwts, _ := self.stored(addedUserId)
		self.requireStoredForm("added sign-in", ssoAuthJwts[AuthTypeGoogle], "added")
		self.requireSignsIn(AuthTypeGoogle, "added", accountSession.ByJwt.NetworkId)
	})
}

// A token that does not read again leaves its parsed subject and email, never
// itself.
func TestStoredSsoAuthJwtOfAnUnreadableToken(t *testing.T) {
	stored := storedSsoAuthJwt("synthetic-jwt", AuthJwt{AuthType: AuthTypeGoogle, UserAuth: "synthetic@example.com", UserName: "Synthetic Person", Subject: "synthetic-subject"})
	want, err := session.NewStoredSsoJwt("synthetic-subject", "synthetic@example.com")
	if err != nil || stored != want {
		t.Fatalf("stored %q (%v), want %q", stored, err, want)
	}
}

// The scrub on whole tokens: the count changes nothing, a stopped run keeps what
// it did, the next one ends the rest, and everybody signs in afterwards, a
// legacy account's row goes on to migrate among them. A row that does not read
// and the rows under a legal hold stay as they are, until the hold ends.
func TestScrubStoredSsoTokensDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		self := newStoredSsoTest(t, ctx)

		type account struct {
			authType  AuthType
			person    string
			networkId server.Id
			userId    server.Id
		}
		accounts := []account{}
		for i, authType := range []AuthType{AuthTypeGoogle, AuthTypeGoogle, AuthTypeGoogle, AuthTypeMicrosoft, AuthTypeApple} {
			a := account{authType: authType, person: fmt.Sprintf("scrub%d", i)}
			a.networkId, a.userId = self.create(a.authType, a.person, "")
			self.storeWhole(a.userId, a.authType, a.person)
			accounts = append(accounts, a)
		}
		// the first signs in with a second provider under the same email too
		second := self.mint(AuthTypeMicrosoft, accounts[0].person)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user_auth_sso (user_id, auth_type, user_auth, auth_jwt) VALUES ($1, $2, $3, $4)`,
				accounts[0].userId, AuthTypeMicrosoft, accounts[0].person+"-"+self.suffix+"@example.com", second,
			))
			// a name that an app sent back from the token
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_name = 'Synthetic Person' WHERE user_id = $1`, accounts[1].userId))
			// a token nobody can read
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_sso SET auth_jwt = 'not a token' WHERE user_id = $1`, accounts[2].userId))
		})
		// a user from before sign-ins had a table of their own
		legacyUserId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user (user_id, user_name, auth_type, user_auth, auth_jwt) VALUES ($1, 'legacy', $2, $3, $4)`,
				legacyUserId, AuthTypeGoogle, "legacy-"+self.suffix+"@example.com", self.mint(AuthTypeGoogle, "legacy"),
			))
		})

		held := accounts[3]
		hold := server.SidecarMg5Linked()
		if hold {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time, copy_state)
						VALUES ($1, $2, 0, 'preserve_2703f', '"network"'::jsonb, $3, $4, 'copied')
					`,
					held.networkId, server.NewId(), server.NowUtc().Add(-time.Minute), server.NowUtc().AddDate(0, 0, 90),
				))
			})
		}

		all := func() string {
			state := []string{}
			server.Db(ctx, func(conn server.PgConn) {
				state = nil
				result, err := conn.Query(ctx, `
					SELECT 'sso ' || user_id || ' ' || auth_type || ' ' || auth_jwt FROM network_user_auth_sso
					UNION ALL
					SELECT 'user ' || user_id || ' ' || auth_type || ' ' || auth_jwt FROM network_user WHERE auth_jwt IS NOT NULL
					ORDER BY 1
				`)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var row string
						server.Raise(result.Scan(&row))
						state = append(state, row)
					}
				})
			})
			return strings.Join(state, "\n")
		}
		requireCounts := func(label string, result *StoredSsoTokenScrubResult, want StoredSsoTokenCount) {
			t.Helper()
			if !hold {
				// without the holds' table the held rows are like the others
				want.Rewrite += want.Held
				want.Held = 0
			}
			if total := result.Total(); total != want {
				t.Fatalf("%s: %+v, want %+v", label, total, want)
			}
		}

		// the whole tokens: three of the first account, two each of the others, of
		// which one does not read and two are held, and the legacy user's one
		before := all()
		census, err := ScrubStoredSsoTokens(ctx, false, testStoredSsoScrubSettings(2), nil)
		if err != nil {
			t.Fatal(err)
		}
		requireCounts("the count", census, StoredSsoTokenCount{Rewrite: 9, Held: 2, Unreadable: 1})
		if census.UserNameCount != 1 {
			t.Fatalf("the count finds %d names of a token in user_name, want 1", census.UserNameCount)
		}
		if all() != before {
			t.Fatal("the count changed a row")
		}
		googleSso := census.count("network_user_auth_sso", AuthTypeGoogle)
		if googleSso.Rewrite != 2 || googleSso.Unreadable != 1 {
			t.Fatalf("the count of google's sign-ins is %+v", googleSso)
		}

		// stopped after the first range that rewrote something
		stopCtx, stop := context.WithCancel(ctx)
		defer stop()
		stopped, err := ScrubStoredSsoTokens(stopCtx, true, testStoredSsoScrubSettings(2), func(_ string, result *StoredSsoTokenScrubResult) {
			if 0 < result.Total().Rewrite {
				stop()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the stopped run ended with %v", err)
		}
		done := stopped.Total().Rewrite
		if done <= 0 || 9 <= done {
			t.Fatalf("the stopped run rewrote %d rows, want a part", done)
		}

		// begun again
		result, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(2), nil)
		if err != nil {
			t.Fatal(err)
		}
		requireCounts("the second run", result, StoredSsoTokenCount{Rewrite: 9 - done, Stored: done, Held: 2, Unreadable: 1})
		for _, a := range accounts {
			ssoAuthJwts, userAuthJwt := self.stored(a.userId)
			switch {
			case hold && a.userId == held.userId:
				if !strings.Contains(before, ssoAuthJwts[a.authType]) || !strings.Contains(before, userAuthJwt) {
					t.Fatal("a row under a legal hold was changed")
				}
				continue
			case a.userId == accounts[2].userId:
				if ssoAuthJwts[a.authType] != "not a token" {
					t.Fatal("a row that does not read was changed")
				}
			default:
				for authType, authJwt := range ssoAuthJwts {
					self.requireStoredForm(a.person+" "+authType, authJwt, a.person)
				}
			}
			self.requireStoredForm(a.person+" user", userAuthJwt, a.person)
		}

		// nothing is left, and a run over it changes nothing
		scrubbed := all()
		again, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(500), nil)
		if err != nil {
			t.Fatal(err)
		}
		requireCounts("the third run", again, StoredSsoTokenCount{Stored: 9, Held: 2, Unreadable: 1})
		if all() != scrubbed {
			t.Fatal("a run with nothing to do changed a row")
		}

		// everybody signs in, the one whose row does not read too
		for _, a := range accounts {
			self.requireSignsIn(a.authType, a.person, a.networkId)
		}
		self.requireSignsIn(AuthTypeMicrosoft, accounts[0].person, accounts[0].networkId)

		// the legacy user's sign-in moves to its own table from the stored form,
		// with the code that the released servers have
		MigrateNetworkUserChildAuths(ctx)
		if count := countRows(ctx, `SELECT COUNT(*) FROM network_user_auth_sso WHERE user_id = $1 AND user_auth = $2`, legacyUserId, "legacy-"+self.suffix+"@example.com"); count != 1 {
			t.Fatalf("the migration made %d sign-ins of the legacy user's row, want 1", count)
		}
		ssoAuthJwts, _ := self.stored(legacyUserId)
		self.requireStoredForm("migrated sign-in", ssoAuthJwts[AuthTypeGoogle], "legacy")

		if hold {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE abuse_legal_hold SET expire_time = $2 WHERE network_id = $1`, held.networkId, server.NowUtc().Add(-time.Second)))
			})
			if after, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(500), nil); err != nil || after.Total().Rewrite != 2 || after.Total().Held != 0 {
				t.Fatalf("after the hold's end: %+v, %v", after, err)
			}
		}
	})
}

// A member of a held Team is under the hold as its owner is.
func TestScrubStoredSsoTokensLeavesAHeldTeamsMembersDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() || !server.SidecarMg6Linked() {
			t.Skip("this build has no holds or no Teams")
		}
		ctx := context.Background()
		self := newStoredSsoTest(t, ctx)
		_, memberId := self.create(AuthTypeGoogle, "member", "")
		self.storeWhole(memberId, AuthTypeGoogle, "member")
		teamId, ownerId := self.create(AuthTypeGoogle, "team", "")
		self.storeWhole(ownerId, AuthTypeGoogle, "team")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role, pending) VALUES ($1, $2, $3, 'member', false)`, server.NewId(), teamId, memberId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO abuse_legal_hold (network_id, case_id, part) VALUES ($1, $2, 0)`, teamId, server.NewId()))
		})
		// no expiry recorded: a hold all the same
		result, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(500), nil)
		if err != nil {
			t.Fatal(err)
		}
		if total := result.Total(); total != (StoredSsoTokenCount{Held: 4}) {
			t.Fatalf("a held Team's rows: %+v, want 4 held", total)
		}
	})
}
