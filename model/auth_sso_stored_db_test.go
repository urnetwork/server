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
	return self.mintNamed(authType, person, "Synthetic Person")
}

func (self *storedSsoTest) mintNamed(authType AuthType, person string, name string) string {
	self.t.Helper()
	claims := gojwt.MapClaims{
		"aud":            "synthetic-client",
		"sub":            "subject-" + person + "-" + self.suffix,
		"email":          person + "-" + self.suffix + "@example.com",
		"email_verified": true,
		"name":           name,
		"given_name":     "Synthetic",
		"picture":        "https://example.com/synthetic.png",
		"iat":            time.Now().Add(-time.Minute).Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
		// two sign-ins never get the same token
		"jti": server.NewId().String(),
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
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_name = 'Synthetic Person' WHERE user_id = $1 OR user_id = $2`, accounts[1].userId, accounts[3].userId))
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
					SELECT 'user ' || user_id || ' ' || auth_type || ' ' || user_name || ' ' || COALESCE(auth_jwt, '') FROM network_user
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
		requireCounts := func(label string, result *StoredSsoTokenScrubResult, want StoredSsoTokenCount, wantNames StoredSsoUserNameCount) {
			t.Helper()
			if !hold {
				// without the holds' table the held rows are like the others
				want.Rewrite += want.Held
				want.Held = 0
				wantNames.Empty += wantNames.Held
				wantNames.Held = 0
			}
			if result.UserNames != wantNames {
				t.Fatalf("%s: names %+v, want %+v", label, result.UserNames, wantNames)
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
		requireCounts("the count", census, StoredSsoTokenCount{Rewrite: 9, Held: 2, Unreadable: 1}, StoredSsoUserNameCount{Empty: 1, Held: 1})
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
		stopped, err := ScrubStoredSsoTokens(stopCtx, true, testStoredSsoScrubSettings(2), func(result *StoredSsoTokenScrubResult) {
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
		requireCounts("the second run", result, StoredSsoTokenCount{Rewrite: 9 - done, Stored: done, Held: 2, Unreadable: 1}, StoredSsoUserNameCount{Empty: 1 - stopped.UserNames.Empty, Held: 1})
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
		left, leftNames := StoredSsoTokenCount{Stored: 9, Held: 2, Unreadable: 1}, StoredSsoUserNameCount{Held: 1}
		if !hold {
			// the second run took the rows of what would be the held account too
			left, leftNames = StoredSsoTokenCount{Stored: 11, Unreadable: 1}, StoredSsoUserNameCount{}
		}
		requireCounts("the third run", again, left, leftNames)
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
			if after, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(500), nil); err != nil || after.Total().Rewrite != 2 || after.Total().Held != 0 || after.UserNames != (StoredSsoUserNameCount{Empty: 1}) {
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
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_name = 'Synthetic Person' WHERE user_id = $1`, memberId))
		})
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
		if result.UserNames != (StoredSsoUserNameCount{Held: 1}) {
			t.Fatalf("a held Team's names: %+v, want 1 held", result.UserNames)
		}
	})
}

// user_name goes with the tokens where it is the name in one of them, whichever
// table holds that token, and stays where it is not, or where no token tells. A
// user whose write fails keeps the name and every token, so the next run still
// knows the name.
func TestScrubStoredSsoTokensEmptiesTheNamesFromTokensDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		self := newStoredSsoTest(t, ctx)

		const tokenName = "Synthetic Person"
		storedForm := func(authJwt string) string {
			stored, err := session.StoredSsoJwt(authJwt)
			if err != nil {
				t.Fatal(err)
			}
			return stored
		}
		type user struct {
			label    string
			userName string
			// what is left of the name
			want string
			// the user's own row
			authType AuthType
			authJwt  string
			// the sign-ins' table
			signIns map[AuthType]string
			userId  server.Id
		}
		users := []*user{}
		add := func(label string, userName string, want string, authType AuthType, authJwt string, signIns map[AuthType]string) *user {
			u := &user{label: label, userName: userName, want: want, authType: authType, authJwt: authJwt, signIns: signIns, userId: server.NewId()}
			users = append(users, u)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_user (user_id, user_name, auth_type, user_auth, auth_jwt) VALUES ($1, $2, $3, $4, NULLIF($5, ''))`,
					u.userId, userName, authType, u.userId.String()+"@example.com", authJwt,
				))
				for signInType, signInAuthJwt := range signIns {
					server.RaisePgResult(tx.Exec(
						ctx,
						`INSERT INTO network_user_auth_sso (user_id, auth_type, user_auth, auth_jwt) VALUES ($1, $2, $3, $4)`,
						u.userId, signInType, u.userId.String()+"@example.com", signInAuthJwt,
					))
				}
			})
			return u
		}

		for _, authType := range []AuthType{AuthTypeGoogle, AuthTypeMicrosoft, AuthTypeX, AuthTypeApple} {
			token := self.mint(authType, "name"+authType)
			// Apple's token gives no name (session.ParseAppleJwt), so what stands
			// there is the person's own
			want := ""
			if authType == AuthTypeApple {
				want = tokenName
			}
			add(authType, tokenName, want, authType, token, map[AuthType]string{authType: token})
		}
		google := self.mint(AuthTypeGoogle, "names")
		other := self.mintNamed(AuthTypeGoogle, "names", "Another Synthetic")
		microsoft := self.mint(AuthTypeMicrosoft, "names")
		add("with spaces around it", "  "+tokenName+" ", "", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		add("a whole token among the sign-ins only", tokenName, "", AuthTypePassword, "", map[AuthType]string{AuthTypeGoogle: google})
		add("the user's own token is clean", tokenName, "", AuthTypeGoogle, storedForm(google), map[AuthType]string{AuthTypeGoogle: google})
		add("the sign-in's token is clean", tokenName, "", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: storedForm(google)})
		add("the name of a second provider", tokenName, "", AuthTypeGoogle, other, map[AuthType]string{AuthTypeGoogle: other, AuthTypeMicrosoft: microsoft})
		add("beside a token that does not read", tokenName, "", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: "not a token"})
		add("typed", "Own Name", "Own Name", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		add("typed, a part of it", "Synthetic", "Synthetic", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		add("typed, in other letters", "synthetic person", "synthetic person", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		add("empty", "", "", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		add("empty, a token without a name", "", "", AuthTypeApple, self.mint(AuthTypeApple, "names"), nil)
		add("no token reads", tokenName, tokenName, AuthTypeGoogle, "not a token", map[AuthType]string{AuthTypeGoogle: "not a token"})
		add("every token is clean", tokenName, tokenName, AuthTypeGoogle, storedForm(google), map[AuthType]string{AuthTypeGoogle: storedForm(google)})
		add("no token", tokenName, tokenName, AuthTypePassword, "", nil)
		wantEmptied := 0
		for _, u := range users {
			if u.userName != u.want {
				wantEmptied += 1
			}
		}

		userNameOf := func(userId server.Id) (userName string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT user_name FROM network_user WHERE user_id = $1`, userId).Scan(&userName))
			})
			return
		}
		isWhole := func(authJwt string) bool {
			return authJwt != "" && authJwt != "not a token" && !strings.HasSuffix(authJwt, ".")
		}
		// each user is as before or done, never between; done is how many names are
		// gone
		requireWholeOrDone := func(label string) (done int) {
			t.Helper()
			for _, u := range users {
				ssoAuthJwts, userAuthJwt := self.stored(u.userId)
				userName := userNameOf(u.userId)
				asBefore := userName == u.userName && userAuthJwt == u.authJwt
				clean := userName == u.want && !isWhole(userAuthJwt)
				for authType, authJwt := range ssoAuthJwts {
					asBefore = asBefore && authJwt == u.signIns[authType]
					clean = clean && !isWhole(authJwt)
				}
				if !asBefore && !clean {
					t.Fatalf("%s: the user %q is between before and done", label, u.label)
				}
				if clean && u.userName != u.want {
					done += 1
				}
			}
			return
		}

		census, err := ScrubStoredSsoTokens(ctx, false, testStoredSsoScrubSettings(3), nil)
		if err != nil {
			t.Fatal(err)
		}
		if census.UserNames != (StoredSsoUserNameCount{Empty: wantEmptied}) {
			t.Fatalf("the count: %+v, want %d names", census.UserNames, wantEmptied)
		}
		for _, count := range census.Counts {
			if count.AuthType == AuthTypePassword {
				t.Fatalf("a user without a token of its own is among the tokens: %+v", count)
			}
		}
		if done := requireWholeOrDone("the count"); done != 0 {
			t.Fatalf("the count emptied %d names", done)
		}

		// stopped between two users
		stopCtx, stop := context.WithCancel(ctx)
		defer stop()
		stopped, err := ScrubStoredSsoTokens(stopCtx, true, testStoredSsoScrubSettings(1), func(result *StoredSsoTokenScrubResult) {
			if 2 <= result.UserNames.Empty {
				stop()
			}
		})
		if !errors.Is(err, context.Canceled) || stopped.UserNames.Empty != 2 {
			t.Fatalf("the stopped run: %+v, %v", stopped.UserNames, err)
		}
		if done := requireWholeOrDone("the stopped run"); done != 2 {
			t.Fatalf("the stopped run emptied %d names, want 2", done)
		}

		// stopped inside a user: the name is written and the sign-in's token fails
		failing := add("a sign-in that fails", tokenName, "", AuthTypeGoogle, google, map[AuthType]string{AuthTypeGoogle: google})
		wantEmptied += 1
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE FUNCTION synthetic_scrub_failure() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE EXCEPTION 'synthetic failure';
				END $$
			`))
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE TRIGGER synthetic_scrub_failure BEFORE UPDATE ON network_user_auth_sso
				FOR EACH ROW WHEN (OLD.user_id = '`+failing.userId.String()+`') EXECUTE FUNCTION synthetic_scrub_failure()
			`))
		})
		failSettings := testStoredSsoScrubSettings(500)
		failSettings.MaxBatchAttempts = 2
		failed, err := ScrubStoredSsoTokens(ctx, true, failSettings, nil)
		if err == nil || failed.UserNames.Empty != 0 {
			t.Fatalf("the failing run: %+v, %v", failed.UserNames, err)
		}
		if done := requireWholeOrDone("the failing run"); done != 2 {
			t.Fatalf("after the failing run %d names are gone, want 2", done)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DROP TRIGGER synthetic_scrub_failure ON network_user_auth_sso`))
			server.RaisePgResult(tx.Exec(ctx, `DROP FUNCTION synthetic_scrub_failure()`))
		})

		// a user's row that changed after it was read is left, with its name
		server.Tx(ctx, func(tx server.PgTx) {
			missed := writeStoredSsoTokenUsersInTx(ctx, tx, []*storedSsoTokenUser{
				{userId: failing.userId, authType: AuthTypeGoogle, authJwt: &google, userName: "Read Before", newAuthJwt: &google},
			})
			if !missed[failing.userId] || len(missed) != 1 {
				t.Errorf("a changed row was written: %v", missed)
			}
		})
		if userName := userNameOf(failing.userId); userName != tokenName {
			t.Fatal("a changed row lost its name")
		}

		// begun again
		result, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(3), nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.UserNames != (StoredSsoUserNameCount{Empty: wantEmptied - 2}) {
			t.Fatalf("the second run: %+v, want %d names", result.UserNames, wantEmptied-2)
		}
		if done := requireWholeOrDone("the second run"); done != wantEmptied {
			t.Fatalf("%d names are gone, want %d", done, wantEmptied)
		}
		for _, u := range users {
			if userName := userNameOf(u.userId); userName != u.want {
				t.Errorf("%s: a name is %d bytes long, want %d", u.label, len(userName), len(u.want))
			}
		}
		left, err := ScrubStoredSsoTokens(ctx, true, testStoredSsoScrubSettings(3), nil)
		if err != nil || left.UserNames != (StoredSsoUserNameCount{}) || left.Total().Rewrite != 0 {
			t.Fatalf("a run with nothing to do: %+v %+v, %v", left.UserNames, left.Total(), err)
		}
	})
}
