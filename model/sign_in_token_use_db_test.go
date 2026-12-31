package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The one use of a provider's token (sign_in_token_use.go) at the three places
// that take one, through the real parsers. All people, names and secrets are
// synthetic.
type signInTokenTest struct {
	t       testing.TB
	ctx     context.Context
	key     *rsa.PrivateKey
	suffix  string
	address int
}

// what a request brings beside the token
type signInTokenTestRequest struct {
	// "" for a client from before the secret
	secret string
	// the idempotency key, "" for a client from before them
	key string
}

func newSignInTokenTest(t testing.TB) *signInTokenTest {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, pop := range []func(){
		session.Testing_SetSsoJwkKeys([]any{&key.PublicKey}),
		session.Testing_SetSsoClientIds([]string{"synthetic-client"}),
		session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"}),
		// a sign-in is counted by the session it starts
		session.Testing_SetSessionCreationEnabled(true),
	} {
		t.Cleanup(pop)
	}
	return &signInTokenTest{t: t, ctx: t.Context(), key: key, suffix: xNameDbTestSuffix()}
}

func (self *signInTokenTest) email(person string) string {
	return person + "-" + self.suffix + "@example.com"
}

func (self *signInTokenTest) mint(provider AuthType, person string, nonce string) string {
	self.t.Helper()
	var token string
	var err error
	if provider == AuthTypeX {
		token, err = session.MintXSignInToken(session.XSignInClaims{
			UserId:   person + "-" + self.suffix,
			Username: person,
			Email:    self.email(person),
			Nonce:    nonce,
		}, server.NowUtc())
	} else {
		claims := gojwt.MapClaims{
			"aud":            "synthetic-client",
			"sub":            person + "-" + self.suffix,
			"email":          self.email(person),
			"email_verified": true,
			"iat":            time.Now().Add(-time.Minute).Unix(),
			"exp":            time.Now().Add(time.Hour).Unix(),
			"jti":            server.NewId().String(),
		}
		if nonce != "" {
			claims["nonce"] = nonce
		}
		switch provider {
		case AuthTypeGoogle:
			claims["iss"] = "https://accounts.google.com"
		case AuthTypeApple:
			claims["iss"] = "https://appleid.apple.com"
		case AuthTypeMicrosoft:
			claims["iss"] = "https://login.microsoftonline.com/" + session.MicrosoftConsumerTenantId + "/v2.0"
			claims["tid"] = session.MicrosoftConsumerTenantId
		}
		token, err = gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims).SignedString(self.key)
	}
	if err != nil {
		self.t.Fatal(err)
	}
	return token
}

// a token as the clients get it, with a nonce of their own
func (self *signInTokenTest) token(provider AuthType, person string) string {
	return self.mint(provider, person, server.NewId().String())
}

// Each request from a caller network of its own, under the limit of attempts,
// which counts an IPv4 /29 as one caller (server.ClientIpHashForAddr).
func (self *signInTokenTest) clientSession(request signInTokenTestRequest) *session.ClientSession {
	self.address += 1
	clientSession := session.NewLocalClientSession(self.ctx, fmt.Sprintf("198.%d.%d.1:40200", 18+self.address/256, self.address%256), nil)
	if request.key != "" {
		clientSession.Header["X-Ur-Idempotency-Key"] = []string{request.key}
	}
	return clientSession
}

func signInTokenTestSecret(request signInTokenTestRequest) *string {
	if request.secret == "" {
		return nil
	}
	return &request.secret
}

func (self *signInTokenTest) login(provider AuthType, token string, request signInTokenTestRequest) (*AuthLoginResult, error) {
	clientSession := self.clientSession(request)
	defer clientSession.Cancel()
	return AuthLogin(AuthLoginArgs{AuthJwt: &token, AuthJwtType: &provider, SignInSecret: signInTokenTestSecret(request)}, clientSession)
}

func (self *signInTokenTest) create(provider AuthType, token string, networkName string, request signInTokenTestRequest) (*NetworkCreateResult, error) {
	clientSession := self.clientSession(request)
	defer clientSession.Cancel()
	return NetworkCreate(NetworkCreateArgs{
		AuthJwt:      &token,
		AuthJwtType:  &provider,
		SignInSecret: signInTokenTestSecret(request),
		NetworkName:  networkName,
		Terms:        true,
	}, clientSession)
}

func (self *signInTokenTest) add(clientSession *session.ClientSession, provider AuthType, token string, request signInTokenTestRequest) *AddAuthMethodResult {
	self.t.Helper()
	result, err := AddAuth(AddAuthMethod{AuthJwt: &token, AuthJwtType: &provider, SignInSecret: signInTokenTestSecret(request)}, clientSession)
	if err != nil {
		self.t.Fatal(err)
	}
	return result
}

// far from every other name: a near one is refused
func signInTokenTestName() string {
	return "once" + xNameDbTestSuffix() + xNameDbTestSuffix()
}

// an account that signs in with the provider
func (self *signInTokenTest) account(provider AuthType, person string) server.Id {
	self.t.Helper()
	result, err := self.create(provider, self.token(provider, person), signInTokenTestName(), signInTokenTestRequest{secret: server.NewId().String()})
	if err != nil || result.Error != nil || result.Network == nil {
		self.t.Fatalf("the account of %s: %+v, %v", person, result, err)
	}
	return result.Network.NetworkId
}

func (self *signInTokenTest) requireSession(what string, result *AuthLoginResult, err error, networkId server.Id) {
	self.t.Helper()
	if err != nil || result == nil || result.Error != nil || result.Network == nil {
		self.t.Fatalf("%s: no session: %+v, %v", what, result, err)
	}
	if byJwt, err := session.ParseByJwt(self.ctx, result.Network.ByJwt); err != nil || byJwt.NetworkId != networkId {
		self.t.Fatalf("%s: a session at %v (%v), want %s", what, byJwt, err, networkId)
	}
}

// The words at the sign-in step, in a 200: what every released app shows there.
func (self *signInTokenTest) requireSignInAgain(what string, provider AuthType, result *AuthLoginResult, err error) {
	self.t.Helper()
	if err != nil || result == nil || result.Network != nil || result.Error == nil || result.Error.Message != signInAgainMessage(provider) || result.Error.Code != "" {
		self.t.Fatalf("%s: %+v, %v, want the words to sign in again", what, result, err)
	}
	if result.UserName != nil {
		self.t.Fatalf("%s: a refused token opens the sign-up", what)
	}
}

// The answer after the token made an account: an HTTP error, which every released
// client reads as "it may exist".
func (self *signInTokenTest) requireMayExist(what string, provider AuthType, result *AuthLoginResult, err error) {
	self.t.Helper()
	if result != nil || err == nil || err.Error() != "401 "+signInAgainMessage(provider) {
		self.t.Fatalf("%s: %+v, %v, want a 401", what, result, err)
	}
}

func (self *signInTokenTest) requireNoAccount(what string, result *AuthLoginResult, err error) {
	self.t.Helper()
	if err != nil || result == nil || result.Error != nil || result.Network != nil || result.UserName == nil {
		self.t.Fatalf("%s: %+v, %v, want the step that names a network", what, result, err)
	}
}

// the network's sessions, which the session store holds
func (self *signInTokenTest) sessions(networkId server.Id) int {
	self.t.Helper()
	return int(liveSessionCount(self.t, self.ctx, networkId))
}

func signInTokenTestProviders() []AuthType {
	return []AuthType{AuthTypeGoogle, AuthTypeApple, AuthTypeMicrosoft, AuthTypeX}
}

// A sign-in to an account: one session for the token. The same request again gets
// another answer, and nobody else does, with the signature as it was or respelled.
func TestSignInTokenGivesOneSessionDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		for _, provider := range signInTokenTestProviders() {
			person := "once" + provider
			networkId := self.account(provider, person)
			before := self.sessions(networkId)

			token := self.token(provider, person)
			own := signInTokenTestRequest{secret: server.NewId().String(), key: server.NewId().String()}
			result, err := self.login(provider, token, own)
			self.requireSession(provider+" sign-in", result, err, networkId)
			result, err = self.login(provider, token, own)
			self.requireSession(provider+" sign-in sent again", result, err, networkId)
			if got := self.sessions(networkId); got != before+2 {
				t.Fatalf("%s: %d sessions, want %d", provider, got, before+2)
			}

			// a signature of 256 or 32 bytes leaves unused bits in its last
			// character, so it has another spelling
			const characters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
			respelled := token[:len(token)-1] + string(characters[strings.IndexByte(characters, token[len(token)-1])|1])
			if _, err := ParseAuthJwt(respelled, provider); err != nil || respelled == token {
				t.Fatalf("%s: the respelled token does not verify: %v", provider, err)
			}
			for what, stranger := range map[string]signInTokenTestRequest{
				"nothing":                    {},
				"a secret of its own":        {secret: "synthetic-stranger-secret"},
				"the key, not the secret":    {key: own.key},
				"the secret and another key": {secret: own.secret, key: server.NewId().String()},
				"the secret and no key":      {secret: own.secret},
			} {
				for _, shown := range []string{token, respelled} {
					result, err := self.login(provider, shown, stranger)
					self.requireSignInAgain(provider+", again with "+what, provider, result, err)
				}
				created, err := self.create(provider, token, signInTokenTestName(), stranger)
				if err != nil || created.Network != nil || created.Error == nil {
					t.Fatalf("%s, an account with %s: %+v, %v", provider, what, created, err)
				}
			}
			if got := self.sessions(networkId); got != before+2 {
				t.Fatalf("%s: a second use left %d sessions, want %d", provider, got, before+2)
			}
		}
	})
}

// The apps and pages from before the secret and the keys, from start to end: a
// sign-up of two steps, a sign-in, an added sign-in, and the words of a token that
// was used up. What they can't have is the look for an account after a sign-up
// whose answer was lost: they say that the account may exist.
func TestSignInTokenOlderClientDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		older := signInTokenTestRequest{}
		for _, provider := range signInTokenTestProviders() {
			person := "older" + provider

			// the sign-in finds no account, twice, and leaves the token open
			token := self.token(provider, person)
			for range 2 {
				result, err := self.login(provider, token, older)
				self.requireNoAccount(provider+" sign-in before the account", result, err)
			}
			// a taken name doesn't use it up
			taken := signInTokenTestName()
			if _, _, takenSession := authParityAccount(t, self.ctx, taken); takenSession == nil {
				t.Fatal("no network holds the name")
			} else {
				refused, err := self.create(provider, token, takenSession.ByJwt.NetworkName, older)
				if err != nil || refused.Network != nil || refused.Error == nil || refused.Error.Message != networkNameNotAvailableMessage {
					t.Fatalf("%s: a taken name: %+v, %v", provider, refused, err)
				}
			}
			created, err := self.create(provider, token, signInTokenTestName(), older)
			if err != nil || created.Error != nil || created.Network == nil {
				t.Fatalf("%s sign-up: %+v, %v", provider, created, err)
			}
			networkId := created.Network.NetworkId

			// the answer was lost: the sign-up again, then the look
			again, err := self.create(provider, token, signInTokenTestName(), older)
			if err != nil || again.Network != nil || again.Error == nil || again.Error.Code != "" || !strings.HasPrefix(again.Error.Error(), "409 ") {
				t.Fatalf("%s: a second account: %+v, %v", provider, again, err)
			}
			result, err := self.login(provider, token, older)
			self.requireMayExist(provider+" look for the account", provider, result, err)

			// they sign in again, with a new token, which is then used up
			token = self.token(provider, person)
			result, err = self.login(provider, token, older)
			self.requireSession(provider+" sign-in", result, err, networkId)
			result, err = self.login(provider, token, older)
			self.requireSignInAgain(provider+" sign-in with a used token", provider, result, err)

			// add-auth, whose answer the apps show too
			_, _, accountSession := authParityAccount(t, self.ctx, "older"+provider)
			token = self.token(provider, "added"+person)
			if added := self.add(accountSession, provider, token, older); added.Error != nil {
				t.Fatalf("%s: add-auth: %+v", provider, added.Error)
			}
			result, err = self.login(provider, token, older)
			self.requireSignInAgain(provider+" sign-in with a token that added a sign-in", provider, result, err)
		}
	})
}

// A sign-up of two steps with the secret: nobody but its client goes on from "no
// account yet", and the client finds the account of a sign-up whose answer was
// lost, once.
func TestSignInTokenSignUpWithSecretDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		for _, provider := range signInTokenTestProviders() {
			person := "signup" + provider
			token := self.token(provider, person)
			own := signInTokenTestRequest{secret: server.NewId().String()}
			result, err := self.login(provider, token, own)
			self.requireNoAccount(provider+" sign-in before the account", result, err)

			for i, stranger := range []signInTokenTestRequest{{}, {secret: "synthetic-stranger-secret"}} {
				created, err := self.create(provider, token, signInTokenTestName(), stranger)
				if err != nil || created.Network != nil || created.Error == nil || created.Error.Code != SignInErrorCodeExpired ||
					created.Error.Error() != "401 "+signInAgainMessage(provider) {
					t.Fatalf("%s: a stranger's account: %+v, %v", provider, created, err)
				}
				result, err := self.login(provider, token, stranger)
				self.requireSignInAgain(provider+" stranger before the account", provider, result, err)
				// a label for each: the ids that end the names begin alike for a minute
				_, _, strangerSession := authParityAccount(t, self.ctx, fmt.Sprintf("stranger%d%s", i, provider))
				if added := self.add(strangerSession, provider, token, stranger); added.Error == nil || added.Error.Code != SignInErrorCodeExpired || added.Error.Message != signInAgainMessage(provider) {
					t.Fatalf("%s: a stranger added the sign-in: %+v", provider, added.Error)
				}
			}

			created, err := self.create(provider, token, signInTokenTestName(), own)
			if err != nil || created.Error != nil || created.Network == nil {
				t.Fatalf("%s sign-up: %+v, %v", provider, created, err)
			}
			networkId := created.Network.NetworkId

			again, err := self.create(provider, token, signInTokenTestName(), own)
			if err != nil || again.Network != nil || again.Error == nil || again.Error.Code != "" || !strings.HasPrefix(again.Error.Error(), "409 ") {
				t.Fatalf("%s: a second account: %+v, %v", provider, again, err)
			}
			for _, stranger := range []signInTokenTestRequest{{}, {secret: "synthetic-stranger-secret"}} {
				result, err := self.login(provider, token, stranger)
				self.requireMayExist(provider+" stranger's look", provider, result, err)
			}
			result, err = self.login(provider, token, own)
			self.requireSession(provider+" look for the account", result, err, networkId)
			result, err = self.login(provider, token, own)
			self.requireMayExist(provider+" second look", provider, result, err)
		}
	})
}

// A sign-in refused for the session limit leaves the token: the person ends a
// session and the same request signs in.
func TestSignInTokenOutlivesTheSessionLimitDb(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		networkId := self.account(AuthTypeApple, "limit")
		token := self.token(AuthTypeApple, "limit")
		fillLiveSessions(t, self.ctx, networkId, 1000)
		retained := session.DefaultNetworkSessionSettings().RetainedLimit
		defer session.Testing_SetSessionCreationEnabled(true)()

		func() {
			defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 1000, Retained: retained, Enforce: true})()
			for range 2 {
				result, err := self.login(AuthTypeApple, token, signInTokenTestRequest{})
				var refusal *session.SessionError
				if !errors.As(err, &refusal) || refusal.Code != "session_limit_reached" || result != nil {
					t.Fatalf("at the limit: %+v, %v", result, err)
				}
			}
		}()
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 100000, Retained: retained, Enforce: true})()
		result, err := self.login(AuthTypeApple, token, signInTokenTestRequest{})
		self.requireSession("after the limit", result, err, networkId)
		result, err = self.login(AuthTypeApple, token, signInTokenTestRequest{})
		self.requireSignInAgain("again", AuthTypeApple, result, err)
	})
}

// Adding a sign-in: the same account gets the same answer again, while it has the
// sign-in. Another account gets nothing, and an add that is refused leaves the
// token.
func TestSignInTokenAddsOneSignInDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		userId, _, ownSession := authParityAccount(t, self.ctx, "adds")
		_, _, otherSession := authParityAccount(t, self.ctx, "other")
		added := func() int {
			return countRows(self.ctx, `SELECT COUNT(*) FROM network_user_auth_sso WHERE user_id = $1`, userId)
		}

		token := self.token(AuthTypeApple, "adds")
		own := signInTokenTestRequest{secret: server.NewId().String()}
		for try := range 2 {
			if result := self.add(ownSession, AuthTypeApple, token, own); result.Error != nil || added() != 1 {
				t.Fatalf("add %d: %+v, %d sign-ins", try, result.Error, added())
			}
		}
		if result := self.add(otherSession, AuthTypeApple, token, own); result.Error == nil || result.Error.Code != SignInErrorCodeExpired {
			t.Fatalf("another account's add: %+v", result.Error)
		}
		server.Raise(RemoveAuth(self.ctx, userId, AuthTypeApple))
		if result := self.add(ownSession, AuthTypeApple, token, own); result.Error == nil || result.Error.Code != SignInErrorCodeExpired || added() != 0 {
			t.Fatalf("an add after the removal: %+v, %d sign-ins", result.Error, added())
		}

		// the sign-in of another account is refused, and the token still signs in
		// to that account
		networkId := self.account(AuthTypeMicrosoft, "holder")
		token = self.token(AuthTypeMicrosoft, "holder")
		if result := self.add(ownSession, AuthTypeMicrosoft, token, own); result.Error == nil || result.Error.Code == SignInErrorCodeExpired || added() != 0 {
			t.Fatalf("the sign-in of another account: %+v, %d sign-ins", result.Error, added())
		}
		result, err := self.login(AuthTypeMicrosoft, token, own)
		self.requireSession("after a refused add", result, err, networkId)
	})
}

// Requests at once with one token: one session, one account.
func TestSignInTokenAtOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		const requestCount = 6
		// runs give of each request at once, and says how many gave something
		atOnce := func(give func(request signInTokenTestRequest, name string) bool) (given int) {
			var stateLock sync.Mutex
			var wait sync.WaitGroup
			start := make(chan struct{})
			for range requestCount {
				request := signInTokenTestRequest{key: server.NewId().String()}
				name := signInTokenTestName()
				wait.Add(1)
				go func() {
					defer wait.Done()
					<-start
					// a request that waits past the lock's bound is a failure of
					// the route, and gives nothing
					server.HandleError(func() {
						if give(request, name) {
							stateLock.Lock()
							defer stateLock.Unlock()
							given += 1
						}
					}, func(error) {})
				}()
			}
			close(start)
			wait.Wait()
			return
		}
		clientSessions := make(chan *session.ClientSession, requestCount*2)
		for range cap(clientSessions) {
			clientSessions <- self.clientSession(signInTokenTestRequest{})
		}
		takeSession := func(request signInTokenTestRequest) *session.ClientSession {
			clientSession := <-clientSessions
			clientSession.Header["X-Ur-Idempotency-Key"] = []string{request.key}
			return clientSession
		}
		provider := string(AuthTypeApple)

		networkId := self.account(AuthTypeApple, "atonce")
		before := self.sessions(networkId)
		token := self.token(AuthTypeApple, "atonce")
		given := atOnce(func(request signInTokenTestRequest, _ string) bool {
			clientSession := takeSession(request)
			defer clientSession.Cancel()
			result, err := AuthLogin(AuthLoginArgs{AuthJwt: &token, AuthJwtType: &provider}, clientSession)
			return err == nil && result.Network != nil
		})
		if sessions := self.sessions(networkId) - before; given != 1 || sessions != 1 {
			t.Fatalf("%d sign-ins at once got %d sessions, and the network has %d", requestCount, given, sessions)
		}

		newToken := self.token(AuthTypeApple, "atoncenew")
		given = atOnce(func(request signInTokenTestRequest, name string) bool {
			clientSession := takeSession(request)
			defer clientSession.Cancel()
			result, err := NetworkCreate(NetworkCreateArgs{AuthJwt: &newToken, AuthJwtType: &provider, NetworkName: name, Terms: true}, clientSession)
			return err == nil && result.Network != nil
		})
		if accounts := countRows(self.ctx, `SELECT COUNT(*) FROM network_user WHERE user_auth = $1`, self.email("atoncenew")); given != 1 || accounts != 1 {
			t.Fatalf("%d sign-ups at once got %d networks, and there are %d accounts", requestCount, given, accounts)
		}
	})
}

// A Google token without a nonce is taken again, and counted, until the setting
// refuses it. One with a nonce never is.
func TestSignInTokenGoogleWithoutNonceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		networkId := self.account(AuthTypeGoogle, "nononce")
		again := func() float64 {
			return testutil.ToFloat64(signInTokenUsesCounter.WithLabelValues(string(AuthTypeGoogle), string(signInTokenAgainWithoutNonce)))
		}
		once := false
		defer signInGoogleWithoutNonceOnceOverride.Store(signInGoogleWithoutNonceOnceOverride.Swap(&once))

		token := self.mint(AuthTypeGoogle, "nononce", "")
		before := again()
		for i, secret := range []string{"synthetic-first-sign-in", "synthetic-second-sign-in", ""} {
			result, err := self.login(AuthTypeGoogle, token, signInTokenTestRequest{secret: secret})
			self.requireSession("without a nonce", result, err, networkId)
			if got := again() - before; got != float64(i) {
				t.Fatalf("after %d sign-ins with one token %v were counted as coming again", i+1, got)
			}
		}

		on := true
		signInGoogleWithoutNonceOnceOverride.Store(&on)
		result, err := self.login(AuthTypeGoogle, token, signInTokenTestRequest{secret: "synthetic-first-sign-in"})
		self.requireSignInAgain("without a nonce, refused", AuthTypeGoogle, result, err)
		signInGoogleWithoutNonceOnceOverride.Store(&once)

		// the nonce that a client made from its secret: the first use already needs
		// the secret, and a stranger's try takes nothing from the person
		const secret = "synthetic-nonce-secret"
		token = self.mint(AuthTypeGoogle, "nononce", session.SignInNonce(secret))
		for _, stranger := range []signInTokenTestRequest{{}, {secret: "synthetic-stranger-secret"}} {
			result, err := self.login(AuthTypeGoogle, token, stranger)
			self.requireSignInAgain("a stranger first", AuthTypeGoogle, result, err)
		}
		result, err = self.login(AuthTypeGoogle, token, signInTokenTestRequest{secret: secret})
		self.requireSession("with the nonce's secret", result, err, networkId)
		result, err = self.login(AuthTypeGoogle, token, signInTokenTestRequest{secret: secret})
		self.requireSignInAgain("with the nonce's secret, again", AuthTypeGoogle, result, err)
	})
}

// The table keeps no token, secret, key or person, and only until the token has
// expired. Without it nobody signs in with a provider.
func TestSignInTokenUseTableDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSignInTokenTest(t)
		networkId := self.account(AuthTypeApple, "table")
		token := self.token(AuthTypeApple, "table")
		own := signInTokenTestRequest{secret: "synthetic-table-secret", key: "synthetic-table-key-1"}
		result, err := self.login(AuthTypeApple, token, own)
		self.requireSession("sign-in", result, err, networkId)

		var rows string
		server.Db(self.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(self.ctx, `
				SELECT string_agg(concat_ws(' ', sign_in_token_use::text, encode(token_hash, 'escape'), encode(secret_hash, 'escape'), encode(use_by_hash, 'escape')), E'\n')
				FROM sign_in_token_use
			`).Scan(&rows))
		})
		for _, kept := range append(strings.Split(token, "."), own.secret, own.key, self.email("table"), networkId.String()) {
			if strings.Contains(rows, kept) {
				t.Fatalf("the table keeps %q", kept)
			}
		}

		// the token lives an hour: its row stays until then
		count := func() int { return countRows(self.ctx, `SELECT COUNT(*) FROM sign_in_token_use`) }
		if got := count(); got != 2 {
			t.Fatalf("%d rows, want the sign-up's and the sign-in's", got)
		}
		if removed := RemoveExpiredSignInTokenUses(self.ctx, server.NowUtc().Add(59*time.Minute)); removed != 0 {
			t.Fatalf("%d rows were removed before their tokens expired", removed)
		}
		if removed := RemoveExpiredSignInTokenUses(self.ctx, server.NowUtc().Add(66*time.Minute)); removed != 2 || count() != 0 {
			t.Fatalf("%d rows were removed after their tokens expired, and %d are left", removed, count())
		}

		sessions := self.sessions(networkId)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `ALTER TABLE sign_in_token_use RENAME TO sign_in_token_use_away`))
		})
		defer server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `ALTER TABLE sign_in_token_use_away RENAME TO sign_in_token_use`))
		})
		failed := false
		server.HandleError(func() {
			result, err := self.login(AuthTypeApple, self.token(AuthTypeApple, "table"), own)
			failed = err != nil && result == nil
		}, func(error) {
			failed = true
		})
		if !failed || self.sessions(networkId) != sessions {
			t.Fatal("a sign-in went on without the table")
		}
	})
}
