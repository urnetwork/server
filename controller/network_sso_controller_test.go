//go:build sidecar_pending

package controller

// §7.6's sign-in through a team's IdP (TEAM-M6-05, §22.5's §7.6 rows, §22.7's
// JIT) against a fake OIDC provider over TLS, on Postgres with MG6: api's own
// HTTP client discovers it, redeems the code with PKCE and verifies the ID
// token under its JWKS. Flows wait in the test stack's Redis, in production's
// store (QD-720).

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// One code the fake IdP will redeem: the challenge and nonce its authorization
// request carried, and the identity it asserts.
type testIdpGrant struct {
	challenge string
	nonce     string
	sub       string
	email     string
}

// A fake OIDC provider: discovery, an RSA JWKS and a token endpoint that
// redeems each code once, checking the client secret and PKCE.
type testOidcProvider struct {
	server       *httptest.Server
	key          *rsa.PrivateKey
	clientId     string
	clientSecret string

	stateLock sync.Mutex
	grants    map[string]*testIdpGrant
	// set to sign the next ID token with another nonce
	forgeNonce bool
	// how the provider checks its client in place of the secret, nil for the
	// secret (network_idp_key_controller_test.go)
	checksClient func(r *http.Request) error
}

func newTestOidcProvider(t testing.TB) *testOidcProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	self := &testOidcProvider{key: key, clientId: "synthetic-client", clientSecret: "synthetic-secret", grants: map[string]*testIdpGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 self.server.URL,
			"authorization_endpoint": self.server.URL + "/authorize",
			"token_endpoint":         self.server.URL + "/token",
			"jwks_uri":               self.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.PostForm.Get("client_id") != self.clientId {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		if self.checksClient != nil && self.checksClient(r) != nil || self.checksClient == nil && r.PostForm.Get("client_secret") != self.clientSecret {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		grant := func() *testIdpGrant {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			grant := self.grants[r.PostForm.Get("code")]
			delete(self.grants, r.PostForm.Get("code"))
			return grant
		}()
		verifier := r.PostForm.Get("code_verifier")
		if grant == nil || len(verifier) < 43 || 128 < len(verifier) || NetworkSsoCodeChallenge(verifier) != grant.challenge {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		nonce := grant.nonce
		if self.forgeNonce {
			nonce = "another-flows-nonce"
		}
		now := time.Now()
		token := gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
			"iss":            self.server.URL,
			"aud":            self.clientId,
			"sub":            grant.sub,
			"email":          grant.email,
			"email_verified": true,
			"nonce":          nonce,
			"iat":            now.Unix(),
			"exp":            now.Add(5 * time.Minute).Unix(),
		})
		token.Header["kid"] = "k1"
		signed, err := token.SignedString(key)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": signed, "token_type": "Bearer"})
	})
	self.server = httptest.NewTLSServer(mux)
	t.Cleanup(self.server.Close)
	return self
}

// What a browser does at the IdP: the authorization request's challenge, nonce
// and state, and a code for the identity.
func (self *testOidcProvider) authorize(t testing.TB, authorizationUrl string, sub string, email string) (state string, code string) {
	t.Helper()
	parsed, err := url.Parse(authorizationUrl)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("client_id") != self.clientId || query.Get("nonce") == "" {
		t.Fatalf("the authorization request: %s", authorizationUrl)
	}
	code = server.NewId().String()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.grants[code] = &testIdpGrant{challenge: query.Get("code_challenge"), nonce: query.Get("nonce"), sub: sub, email: email}
	return query.Get("state"), code
}

// A team with the fake provider as its IdP, the Redis flow store and api's
// HTTP client trusting the provider's test certificate on loopback.
type testSsoTeam struct {
	ctx    context.Context
	teamId server.Id
	idpId  server.Id
	// the domain the team holds verified, of the provider's people
	domain   string
	provider *testOidcProvider
	// the store flows wait in, whose clock a test may set
	flowStore *model.RedisNetworkSsoFlowStore
}

func newTestSsoTeam(t testing.TB) *testSsoTeam {
	t.Helper()
	return newTestSsoTeamOfDomain(t, "team.example")
}

// A team at a domain of its own: no two teams hold one (§7.6).
func newTestSsoTeamOfDomain(t testing.TB, domain string) *testSsoTeam {
	t.Helper()
	ctx := t.Context()
	provider := newTestOidcProvider(t)
	teamId := server.NewId()
	model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), server.NewId())
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, 'synthetic-challenge', $3, $3)`,
			teamId, domain, server.NowUtc(),
		))
	})
	t.Cleanup(model.Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{9}, 32)))
	t.Cleanup(model.Testing_SetNetworkIdpRequireTeamTier(func(ctx context.Context, networkId server.Id) error { return nil }))
	// the provider listens on loopback, which CreateNetworkIdp's issuer check
	// refuses, so its row is written as the route would write it
	idpId := server.NewId()
	testWriteIdpRow(t, ctx, teamId, idpId, provider)

	// a store of the test's own, as production's is made, so that a test's
	// clock stays its own
	previousStore := model.CurrentNetworkSsoFlowStore()
	if _, ok := previousStore.(*model.RedisNetworkSsoFlowStore); !ok {
		t.Fatalf("the process's flow store is %T", previousStore)
	}
	store := model.NewRedisNetworkSsoFlowStore(model.DefaultNetworkIdpSettings())
	model.SetNetworkSsoFlowStore(store)
	t.Cleanup(func() { model.SetNetworkSsoFlowStore(previousStore) })
	settings := DefaultHttpNetworkOidcClientSettings()
	settings.DialControl = nil
	transport := provider.server.Client().Transport.(*http.Transport).Clone()
	settings.Transport = transport
	SetNetworkOidcClient(NewHttpNetworkOidcClient(settings))
	t.Cleanup(func() { SetNetworkOidcClient(nil) })
	previousOrigin := networkSsoRedirectOrigin
	networkSsoRedirectOrigin = func() (string, error) { return "https://api.example", nil }
	t.Cleanup(func() { networkSsoRedirectOrigin = previousOrigin })
	return &testSsoTeam{ctx: ctx, teamId: teamId, idpId: idpId, domain: domain, provider: provider, flowStore: store}
}

// Whether Redis holds a flow under the state, and the key's remaining life.
func (self *testSsoTeam) flowWaits(t testing.TB, state string) (waits bool, ttl time.Duration) {
	t.Helper()
	server.Redis(self.ctx, func(r server.RedisClient) {
		key := "{sso_" + state + "}"
		count, err := r.Exists(self.ctx, key).Result()
		server.Raise(err)
		waits = 0 < count
		if waits {
			ttl, err = r.PTTL(self.ctx, key).Result()
			server.Raise(err)
		}
	})
	return
}

// The IdP row the provider's loopback issuer needs, its secret sealed as
// CreateNetworkIdp seals it.
func testWriteIdpRow(t testing.TB, ctx context.Context, teamId server.Id, idpId server.Id, provider *testOidcProvider) {
	t.Helper()
	sealed, err := model.Testing_SealNetworkIdpSecret(idpId, provider.clientSecret)
	if err != nil {
		t.Fatal(err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth, client_secret_ciphertext) VALUES ($1, $2, $3, $4, $5, $6)`,
			idpId, teamId, provider.server.URL, provider.clientId, model.NetworkIdpClientAuthClientSecret, sealed,
		))
	})
}

// The app of a sign-in: its state and the verifier it keeps.
type testSsoApp struct {
	state    string
	verifier string
}

func newTestSsoApp(platform string) *testSsoApp {
	state := base64.RawURLEncoding.EncodeToString([]byte(`{"platform":"` + platform + `","token":"` + server.NewId().String() + `"}`))
	verifier := strings.ReplaceAll(server.NewId().String()+server.NewId().String(), "-", "")
	return &testSsoApp{state: state, verifier: verifier}
}

func (self *testSsoApp) app() *NetworkSsoApp {
	return &NetworkSsoApp{State: self.state, Challenge: NetworkSsoCodeChallenge(self.verifier)}
}

func (self *testSsoTeam) begin(t testing.TB, app *testSsoApp) *NetworkSsoBeginResult {
	t.Helper()
	begin, err := BeginNetworkSso(self.ctx, self.idpId, app.app(), "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	return begin
}

// Runs one flow to its end: the browser at the provider as sub, back to the
// app, which redeems the code and, with a linkingSession, links an identity
// that belongs to nobody yet.
func (self *testSsoTeam) signIn(t testing.TB, linkingSession *session.ClientSession, sub string) (result *NetworkSsoSignInResult, state string, code string) {
	t.Helper()
	app := newTestSsoApp("android")
	begin := self.begin(t, app)
	state, code = self.provider.authorize(t, begin.AuthorizationUrl, sub, "employee@"+self.domain)
	result = self.redeem(t, app, self.callback(t, app, state, code), nil)
	if result.LinkRequired && linkingSession != nil {
		result = self.redeem(t, app, result.LinkCode, linkingSession)
	}
	return result, state, code
}

// The browser's return, which the app gets back: the code it redeems.
func (self *testSsoTeam) callback(t testing.TB, app *testSsoApp, state string, code string) string {
	t.Helper()
	values := self.callbackValues(t, state, code)
	if values.Get("state") != app.state || values.Get("code") == "" || values.Has("error") {
		t.Fatalf("the return to the app: %v", values)
	}
	return values.Get("code")
}

func (self *testSsoTeam) callbackValues(t testing.TB, state string, code string) url.Values {
	t.Helper()
	location, err := networkSsoCallbackLocation(self.ctx, state, code, "")
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	parsed, err := url.Parse(location)
	if err != nil || parsed.Scheme != "ur" || parsed.Host != "oauth" || parsed.Path != "/sso" || parsed.Fragment != "" {
		t.Fatalf("the callback returns to %q (%v)", location, err)
	}
	return parsed.Query()
}

func (self *testSsoTeam) redeem(t testing.TB, app *testSsoApp, code string, linkingSession *session.ClientSession) *NetworkSsoSignInResult {
	t.Helper()
	clientSession := linkingSession
	if clientSession == nil {
		clientSession = session.NewLocalClientSession(self.ctx, "192.0.2.21:1", nil)
		defer clientSession.Cancel()
	}
	result, err := NetworkSsoSignIn(&NetworkSsoSignInArgs{Code: code, CodeVerifier: app.verifier, Link: linkingSession != nil}, clientSession)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	return result
}

// §22.7's JIT end to end: a password account is never linked by an IdP sign-in
// alone, links once its own sign-in begins the flow and becomes a pending
// member with no credential; admitted, it signs in through the IdP to its team
// alone, with a credential naming its membership.
func TestSsoFlowLinksOnlyAfterTheUsersOwnSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		passwordUserId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "password-account", passwordUserId)

		result, _, _ := self.signIn(t, nil, "employee-7")
		if !result.LinkRequired || result.LinkCode == "" || result.ByJwt != "" || result.Pending {
			t.Fatalf("an unlinked identity signed in: %+v", result)
		}
		if model.GetNetworkMemberOfUser(self.ctx, self.teamId, passwordUserId) != nil {
			t.Fatal("an IdP sign-in alone made a member")
		}

		passwordSession := session.NewLocalClientSession(self.ctx, "192.0.2.22:1", session.NewByJwt(personalNetworkId, passwordUserId, "personal", false, false))
		defer passwordSession.Cancel()
		result, _, _ = self.signIn(t, passwordSession, "employee-7")
		if result.Error != nil || !result.Linked || !result.Pending || result.ByJwt != "" {
			t.Fatalf("the user's own sign-in: %+v", result)
		}

		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET pending = false WHERE network_id = $1 AND user_id = $2`, self.teamId, passwordUserId))
		})
		result, _, _ = self.signIn(t, nil, "employee-7")
		if result.Error != nil || result.ByJwt == "" || result.NetworkId == nil || *result.NetworkId != self.teamId {
			t.Fatalf("an admitted member's sign-in: %+v", result.Error)
		}
		byJwt, err := session.ParseByJwt(self.ctx, result.ByJwt)
		if err != nil || byJwt.NetworkId != self.teamId || byJwt.MemberId == nil || byJwt.UserId != passwordUserId || !byJwt.TeamSso {
			t.Fatalf("the credential: %v", err)
		}
		connect.AssertEqual(t, session.ValidateByJwtState(self.ctx, byJwt, false), nil)
	})
}

// A replayed state finds no flow, and an ID token with another flow's nonce
// does not verify.
func TestSsoStateAndNonceReplaysFail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		userSession := session.NewLocalClientSession(self.ctx, "192.0.2.23:1", session.NewByJwt(personalNetworkId, userId, "personal", false, false))
		defer userSession.Cancel()

		result, state, code := self.signIn(t, userSession, "employee-8")
		if result.Error != nil {
			t.Fatalf("the first callback: %+v", result.Error)
		}
		if _, err := networkSsoCallbackLocation(self.ctx, state, code, ""); !errors.Is(err, errNetworkSsoNoFlow) {
			t.Fatalf("a replayed state finished a second sign-in: %v", err)
		}

		self.provider.forgeNonce = true
		begin := self.begin(t, newTestSsoApp("android"))
		state, code = self.provider.authorize(t, begin.AuthorizationUrl, "employee-8", "employee@team.example")
		if forged := self.callbackValues(t, state, code); forged.Get("error") != NetworkSsoErrorNotVerified || forged.Has("code") {
			t.Fatalf("an ID token with another flow's nonce: %v", forged)
		}
	})
}

// A whole sign-in on the Redis store: between its start and its callback the
// flow waits under {sso_<state>} with at most the 10 minute ttl, the callback's
// take removes it, and a callback for a state no flow began finds nothing.
func TestSsoFlowWaitsInRedisUntilItsCallback(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		userSession := session.NewLocalClientSession(self.ctx, "192.0.2.24:1", session.NewByJwt(personalNetworkId, userId, "personal", false, false))
		defer userSession.Cancel()

		app := newTestSsoApp("android")
		begin := self.begin(t, app)
		state, code := self.provider.authorize(t, begin.AuthorizationUrl, "employee-11", "employee@team.example")
		waits, ttl := self.flowWaits(t, state)
		if !waits || ttl <= 0 || model.DefaultNetworkIdpSettings().FlowTtl < ttl {
			t.Fatalf("the flow waits in Redis: %t, with %s to live", waits, ttl)
		}

		if _, err := networkSsoCallbackLocation(self.ctx, "AAAAAAAAAAAAAAAAAAAAAA", code, ""); !errors.Is(err, errNetworkSsoNoFlow) {
			t.Fatalf("a state no flow began finished a sign-in: %v", err)
		}
		if waits, _ := self.flowWaits(t, state); !waits {
			t.Fatal("another state's callback took the flow")
		}

		signInCode := self.callback(t, app, state, code)
		if waits, _ := self.flowWaits(t, state); waits {
			t.Fatal("the callback left the flow in Redis")
		}
		if model.GetNetworkMemberOfUser(self.ctx, self.teamId, userId) != nil {
			t.Fatal("the browser's return made a member")
		}
		asked := self.redeem(t, app, signInCode, nil)
		if !asked.LinkRequired || asked.LinkCode == signInCode {
			t.Fatalf("an identity of nobody: %+v", asked)
		}
		result := self.redeem(t, app, asked.LinkCode, userSession)
		if result.Error != nil || !result.Linked || !result.Pending {
			t.Fatalf("the redeem: %+v", result)
		}
		if model.GetNetworkMemberOfUser(self.ctx, self.teamId, userId) == nil {
			t.Fatal("the sign-in made no member")
		}
	})
}

// A callback at or after the flow's ttl is refused, links nothing, and the
// flow is gone for a callback that follows it on an earlier clock.
func TestSsoCallbackRefusesAnExpiredFlow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		userSession := session.NewLocalClientSession(self.ctx, "192.0.2.25:1", session.NewByJwt(personalNetworkId, userId, "personal", false, false))
		defer userSession.Cancel()
		flowTtl := model.DefaultNetworkIdpSettings().FlowTtl
		// Redis's own clock is the real one, so the fake starts there
		start := server.NowUtc()
		now := start
		self.flowStore.Testing_SetNow(func() time.Time { return now })

		app := newTestSsoApp("android")
		begin := self.begin(t, app)
		state, code := self.provider.authorize(t, begin.AuthorizationUrl, "employee-12", "employee@team.example")
		now = start.Add(flowTtl)
		if _, err := networkSsoCallbackLocation(self.ctx, state, code, ""); !errors.Is(err, errNetworkSsoNoFlow) {
			t.Fatalf("an expired flow finished: %v", err)
		}
		now = start
		if _, err := networkSsoCallbackLocation(self.ctx, state, code, ""); !errors.Is(err, errNetworkSsoNoFlow) {
			t.Fatalf("an expired flow came back: %v", err)
		}

		// a flow one tick short of its ttl still finishes
		begin = self.begin(t, app)
		state, code = self.provider.authorize(t, begin.AuthorizationUrl, "employee-12", "employee@team.example")
		now = start.Add(flowTtl - time.Microsecond)
		networkSsoNow = func() time.Time { return now }
		t.Cleanup(func() { networkSsoNow = server.NowUtc })
		asked := self.redeem(t, app, self.callback(t, app, state, code), nil)
		if !asked.LinkRequired {
			t.Fatalf("a flow inside its ttl: %+v", asked)
		}
		// the code for linking ends when the first one would have, not later
		now = now.Add(model.DefaultNetworkIdpSettings().SignInTtl)
		if late := self.redeem(t, app, asked.LinkCode, userSession); late.Error == nil || late.Error.Code != NetworkSsoErrorExpired {
			t.Fatalf("a sign-in past its end: %+v", late)
		}
		if model.GetNetworkMemberOfUser(self.ctx, self.teamId, userId) != nil {
			t.Fatal("an expired sign-in made a member")
		}
	})
}

// Runs call at once on count goroutines.
func testSsoTogether(count int, call func(i int)) {
	release := make(chan struct{})
	var ready, done sync.WaitGroup
	for i := range count {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-release
			call(i)
		}()
	}
	ready.Wait()
	close(release)
	done.Wait()
}

// Callbacks carrying one state and code, released together, give the app one
// code, and redeems of that code, released together, sign in once.
func TestSsoConcurrentCallbacksFinishOneSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		userSession := session.NewLocalClientSession(self.ctx, "192.0.2.26:1", session.NewByJwt(personalNetworkId, userId, "personal", false, false))
		defer userSession.Cancel()

		app := newTestSsoApp("android")
		begin := self.begin(t, app)
		state, code := self.provider.authorize(t, begin.AuthorizationUrl, "employee-13", "employee@team.example")

		const count = 12
		locations := make([]string, count)
		errs := make([]error, count)
		testSsoTogether(count, func(i int) {
			locations[i], errs[i] = networkSsoCallbackLocation(self.ctx, state, code, "")
		})
		signInCode := ""
		for i, location := range locations {
			if errs[i] != nil {
				if !errors.Is(errs[i], errNetworkSsoNoFlow) {
					t.Fatalf("callback %d: %v", i, errs[i])
				}
				continue
			}
			parsed, err := url.Parse(location)
			if err != nil || signInCode != "" || parsed.Query().Get("code") == "" {
				t.Fatalf("callback %d finished too, with %q", i, location)
			}
			signInCode = parsed.Query().Get("code")
		}
		if signInCode == "" {
			t.Fatal("no callback finished")
		}
		if waits, _ := self.flowWaits(t, state); waits {
			t.Fatal("the callbacks left the flow in Redis")
		}

		results := make([]*NetworkSsoSignInResult, count)
		testSsoTogether(count, func(i int) {
			clientSession := session.NewLocalClientSession(self.ctx, "192.0.2.27:1", nil)
			defer clientSession.Cancel()
			results[i], errs[i] = NetworkSsoSignIn(&NetworkSsoSignInArgs{Code: signInCode, CodeVerifier: app.verifier}, clientSession)
		})
		redeemedCount := 0
		for i, result := range results {
			if errs[i] != nil {
				t.Fatalf("redeem %d: %v", i, errs[i])
			}
			if result.LinkRequired {
				redeemedCount += 1
			} else if result.Error == nil || result.Error.Code != NetworkSsoErrorExpired {
				t.Fatalf("redeem %d: %+v", i, result)
			}
		}
		if redeemedCount != 1 {
			t.Fatalf("%d of %d concurrent redeems took the code", redeemedCount, count)
		}
	})
}

// Only the app that began a sign-in finishes it: a code without its verifier,
// from a link somebody else began or a second browser, signs nobody in and is
// spent.
func TestSsoCodeIsOnlyForTheAppThatBegan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		userSession := session.NewLocalClientSession(self.ctx, "192.0.2.28:1", session.NewByJwt(personalNetworkId, userId, "personal", false, false))
		defer userSession.Cancel()

		app, other := newTestSsoApp("android"), newTestSsoApp("android")
		begin := self.begin(t, app)
		state, code := self.provider.authorize(t, begin.AuthorizationUrl, "employee-14", "employee@team.example")
		signInCode := self.callback(t, app, state, code)
		for _, linkingSession := range []*session.ClientSession{userSession, nil} {
			if stolen := self.redeem(t, other, signInCode, linkingSession); stolen.Error == nil || stolen.Error.Code != NetworkSsoErrorExpired || stolen.NetworkId != nil {
				t.Fatalf("another app's redeem: %+v", stolen)
			}
		}
		if spent := self.redeem(t, app, signInCode, nil); spent.Error == nil {
			t.Fatalf("a code tried with another verifier came back: %+v", spent)
		}
		if model.GetNetworkMemberOfUser(self.ctx, self.teamId, userId) != nil {
			t.Fatal("another app's redeem made a member")
		}
	})
}

// An identity links to a person's own sign-in alone: not to one that a team's
// IdP gave, a client's or a guest's, and with a limited one the person signs in
// again first and the same code still serves.
func TestSsoLinksOnlyToAnOwnSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestSsoTeam(t)
		userId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "user", userId)
		app := newTestSsoApp("android")
		begin := self.begin(t, app)
		state, code := self.provider.authorize(t, begin.AuthorizationUrl, "employee-15", "employee@team.example")
		asked := self.redeem(t, app, self.callback(t, app, state, code), nil)
		if !asked.LinkRequired {
			t.Fatalf("an identity of nobody: %+v", asked)
		}
		with := func(change func(byJwt *session.ByJwt)) *session.ClientSession {
			byJwt := session.NewByJwt(personalNetworkId, userId, "personal", false, false)
			change(byJwt)
			return session.NewLocalClientSession(self.ctx, "192.0.2.29:1", byJwt)
		}
		memberId, clientId := server.NewId(), server.NewId()
		for what, change := range map[string]func(byJwt *session.ByJwt){
			"a team's IdP": func(byJwt *session.ByJwt) { byJwt.TeamSso, byJwt.MemberId = true, &memberId },
			"a client":     func(byJwt *session.ByJwt) { byJwt.ClientId = &clientId },
			"a guest":      func(byJwt *session.ByJwt) { byJwt.GuestMode = true },
		} {
			clientSession := with(change)
			if refused := self.redeem(t, app, asked.LinkCode, clientSession); refused.Error == nil || refused.Error.Code != NetworkSsoErrorOwnSignIn {
				t.Fatalf("the credential of %s: %+v", what, refused)
			}
			clientSession.Cancel()
		}
		limited := with(func(byJwt *session.ByJwt) { byJwt.Limited = true })
		defer limited.Cancel()
		_, err := NetworkSsoSignIn(&NetworkSsoSignInArgs{Code: asked.LinkCode, CodeVerifier: app.verifier, Link: true}, limited)
		var refusal *session.SessionError
		if !errors.As(err, &refusal) || refusal.Code != session.SignInAgainCode {
			t.Fatalf("a limited sign-in: %v", err)
		}
		own := with(func(byJwt *session.ByJwt) {})
		defer own.Cancel()
		if linked := self.redeem(t, app, asked.LinkCode, own); linked.Error != nil || !linked.Linked || !linked.Pending {
			t.Fatalf("the person's own sign-in: %+v", linked)
		}
	})
}

// Where a callback returns is fixed by the platform: no state names another
// address, and a state with no platform of ours begins nothing.
func TestSsoReturnsOnlyToOurApps(t *testing.T) {
	for platform, want := range map[string]string{
		"android": "ur://oauth/sso?", "ios": "urnetwork://oauth/sso?", "macos": "urnetwork://oauth/sso?",
		"windows": "urnetwork://oauth/sso?", "linux": "urnetwork://oauth/sso?", "web": "https://ur.io/auth/sso/callback#",
	} {
		app := newTestSsoApp(platform).app()
		if location := networkSsoReturnLocation(app.State, url.Values{"code": {"c"}}); !app.valid() || !strings.HasPrefix(location, want) {
			t.Errorf("%s returns to %q", platform, location)
		}
	}
	good := newTestSsoApp("android").app()
	for what, app := range map[string]*NetworkSsoApp{
		"no state":          {Challenge: good.Challenge},
		"an opaque state":   {State: "opaque", Challenge: good.Challenge},
		"another platform":  newTestSsoApp("https://evil.example").app(),
		"a long state":      {State: good.State + strings.Repeat("A", networkSsoAppStateMaxLength), Challenge: good.Challenge},
		"no challenge":      {State: good.State},
		"a short challenge": {State: good.State, Challenge: good.Challenge[1:]},
		"another alphabet":  {State: good.State, Challenge: strings.Repeat("+", networkSsoAppChallengeLength)},
	} {
		if app.valid() {
			t.Errorf("%s is taken", what)
		}
	}
}

// The ID token's email_verified in the forms IdPs write it: true, and the text "true", verify the address; false, any
// other value and none do not, and none of them refuses the sign-in itself.
func TestNetworkOidcIdTokenEmailVerifiedForms(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keySet := &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	idp := &model.NetworkIdp{Issuer: "https://idp.example", ClientId: "synthetic-client"}
	flow := &model.NetworkSsoFlow{Nonce: "synthetic-nonce"}
	now := time.Date(2026, time.March, 2, 9, 0, 0, 0, time.UTC)
	for _, form := range []struct {
		emailVerified any
		verified      bool
	}{{true, true}, {"true", true}, {false, false}, {"false", false}, {1, false}, {"yes", false}, {nil, false}} {
		claims := gojwt.MapClaims{
			"iss": idp.Issuer, "aud": idp.ClientId, "sub": "employee-7", "email": "employee@team.example", "nonce": flow.Nonce,
			"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		}
		if form.emailVerified != nil {
			claims["email_verified"] = form.emailVerified
		}
		token := gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims)
		token.Header["kid"] = "k1"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := VerifyNetworkOidcIdToken(signed, keySet, idp, flow, now)
		if err != nil {
			t.Errorf("email_verified %v refused the sign-in: %v", form.emailVerified, err)
			continue
		}
		// an address the IdP itself says is not proven is none
		email := "employee@team.example"
		if form.emailVerified != nil && !form.verified {
			email = ""
		}
		if identity.EmailVerified != form.verified || identity.Email != email || identity.Sub != "employee-7" {
			t.Errorf("email_verified %v read as %+v", form.emailVerified, identity)
		}
	}
}
