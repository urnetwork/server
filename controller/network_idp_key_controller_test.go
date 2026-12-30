//go:build sidecar_pending

package controller

// §7.6's private_key_jwt against the stand-in provider of
// network_sso_controller_test.go, which checks api's assertion as a real one
// does: under the keys it reads at the team's address, which it keeps a copy of.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A provider's side of RFC 7523 §3: which client, which keys, and the
// assertions it took.
type testAssertionCheck struct {
	clientId      string
	tokenEndpoint string
	// where it reads the client's keys
	keyUrl     string
	httpClient *http.Client

	stateLock sync.Mutex
	// the copy it keeps, read again only for a kid that it lacks when reads is set
	keySet *jose.JSONWebKeySet
	// whether it reads the address again
	readsAgain bool
	taken      map[string]bool
	// the last assertion it was sent
	last string
}

func (self *testAssertionCheck) readKeys() error {
	res, err := self.httpClient.Get(self.keyUrl)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the keys' address answers %d", res.StatusCode)
	}
	keySet := &jose.JSONWebKeySet{}
	if err := json.NewDecoder(res.Body).Decode(keySet); err != nil {
		return err
	}
	self.keySet = keySet
	return nil
}

func (self *testAssertionCheck) check(r *http.Request) error {
	if r.PostForm.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || r.PostForm.Has("client_secret") || r.Header.Get("Authorization") != "" {
		return errors.New("no assertion alone")
	}
	return self.checkAssertion(r.PostForm.Get("client_assertion"), time.Now())
}

func (self *testAssertionCheck) checkAssertion(assertion string, now time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.last = assertion
	claims := &gojwt.RegisteredClaims{}
	_, err := gojwt.NewParser(
		gojwt.WithValidMethods([]string{"RS256"}),
		gojwt.WithIssuer(self.clientId),
		gojwt.WithSubject(self.clientId),
		gojwt.WithAudience(self.tokenEndpoint),
		gojwt.WithExpirationRequired(),
		gojwt.WithIssuedAt(),
		gojwt.WithLeeway(2*time.Second),
		gojwt.WithTimeFunc(func() time.Time { return now }),
	).ParseWithClaims(assertion, claims, func(token *gojwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		if self.keySet == nil || self.readsAgain && len(self.keySet.Key(kid)) == 0 {
			if err := self.readKeys(); err != nil {
				return nil, err
			}
		}
		if keys := self.keySet.Key(kid); len(keys) == 1 && keys[0].Use == "sig" {
			return keys[0].Key, nil
		}
		return nil, errors.New("no such key")
	})
	switch {
	case err != nil:
		return err
	case len(claims.Audience) != 1 || claims.IssuedAt == nil || claims.ID == "":
		return errors.New("an incomplete assertion")
	case 10*time.Minute < claims.ExpiresAt.Sub(claims.IssuedAt.Time):
		return errors.New("an assertion for too long")
	case self.taken[claims.ID]:
		return errors.New("an assertion that was taken")
	}
	self.taken[claims.ID] = true
	return nil
}

// A team whose one IdP takes assertions, with api's own keys' address served.
type testKeySsoTeam struct {
	*testSsoTeam
	owner *session.ClientSession
	check *testAssertionCheck
}

func newTestKeySsoTeam(t testing.TB) *testKeySsoTeam {
	t.Helper()
	self := &testKeySsoTeam{testSsoTeam: newTestSsoTeam(t)}
	routerCtx, cancel := context.WithCancel(self.ctx)
	t.Cleanup(cancel)
	api := httptest.NewTLSServer(router.NewRouter(routerCtx, []*router.Route{
		router.NewRoute("GET", "/auth/sso/keys/([^/]+)", NetworkIdpKeys),
	}))
	t.Cleanup(api.Close)
	t.Cleanup(model.Testing_SetNetworkIdpKeyOrigin(api.URL))
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`UPDATE network_idp SET client_auth = $2, client_secret_ciphertext = NULL WHERE idp_id = $1`,
			self.idpId, model.NetworkIdpClientAuthPrivateKeyJwt,
		))
	})
	self.owner = testKeyTeamOwner(t, self.ctx, self.teamId)
	made := self.makeKey(t, false)
	self.check = &testAssertionCheck{
		clientId:      self.provider.clientId,
		tokenEndpoint: self.provider.server.URL + "/token",
		keyUrl:        made.KeyUrl,
		httpClient:    api.Client(),
		readsAgain:    true,
		taken:         map[string]bool{},
	}
	self.provider.checksClient = self.check.check
	return self
}

// An Owner of the team, signed in.
func testKeyTeamOwner(t testing.TB, ctx context.Context, teamId server.Id) *session.ClientSession {
	t.Helper()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, server.NewId(), "owner-"+userId.String(), userId)
	var member *model.NetworkMember
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: model.NetworkMemberRoleOwner})
		server.Raise(err)
	})
	byJwt := session.NewByJwt(teamId, userId, "team", false, false)
	byJwt.MemberId = &member.MemberId
	owner := session.NewLocalClientSession(ctx, "192.0.2.31:1", byJwt)
	t.Cleanup(owner.Cancel)
	return owner
}

func (self *testKeySsoTeam) makeKey(t testing.TB, next bool) *model.NetworkTeamIdpState {
	t.Helper()
	made, err := model.MakeNetworkIdpKey(&model.NetworkIdpKeyArgs{Next: next}, self.owner)
	if err != nil || made.Error != nil || made.Idp == nil {
		t.Fatalf("a key: %v %+v", err, made)
	}
	return made.Idp
}

// Whether a person's sign-in gets through the provider: the identity is new, so
// the app is asked to link it.
func (self *testKeySsoTeam) signsIn(t testing.TB) bool {
	t.Helper()
	app := newTestSsoApp("android")
	state, code := self.provider.authorize(t, self.begin(t, app).AuthorizationUrl, "sub-"+server.NewId().String(), "employee@team.example")
	values := self.callbackValues(t, state, code)
	return values.Get("code") != "" && !values.Has("error")
}

// A sign-in at each step of a rotation, at a provider that reads the keys again
// for one it lacks, and at one that keeps the copy it made after the new key was.
func TestSsoSignsInWithATeamsKeyThroughItsRotation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, readsAgain := range []bool{true, false} {
			self := newTestKeySsoTeam(t)
			self.check.readsAgain = readsAgain
			kid := func() string {
				token, _, err := gojwt.NewParser().ParseUnverified(self.check.last, gojwt.MapClaims{})
				if err != nil {
					t.Fatal(err)
				}
				return token.Header["kid"].(string)
			}

			if !self.signsIn(t) {
				t.Fatal("no sign-in with the team's first key")
			}
			firstKid := kid()
			next := self.makeKey(t, true).Keys[1]
			if !self.signsIn(t) || kid() != firstKid {
				t.Fatal("no sign-in with the used key while the next one waits")
			}
			if !readsAgain {
				// a copy's end: this provider reads it once more within the day
				if err := self.check.readKeys(); err != nil {
					t.Fatal(err)
				}
			}
			used, err := model.UseNetworkIdpKey(&model.NetworkIdpKeyUseArgs{KeyId: next.KeyId}, self.owner)
			if err != nil || used.Error != nil {
				t.Fatalf("the next key: %v %+v", err, used)
			}
			if !self.signsIn(t) || kid() == firstKid {
				t.Fatal("no sign-in with the next key once it took over")
			}
			// the past key goes, and the sign-ins stay
			model.RemoveExpiredNetworkIdpKeys(self.ctx, server.NowUtc().Add(48*time.Hour))
			if err := self.check.readKeys(); err != nil || len(self.check.keySet.Keys) != 1 {
				t.Fatalf("after the day the address has %+v (%v)", self.check.keySet, err)
			}
			if !self.signsIn(t) {
				t.Fatal("no sign-in once the past key went")
			}
			// a domain is one team's at a time, and the next provider's team holds the same
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_domain WHERE network_id = $1`, self.teamId))
			})
		}
	})
}

// The provider takes no assertion for another endpoint, no expired one, none
// twice and none of another team's key; and api sends no other credential where
// the team has no key.
func TestSsoAssertionIsGoodForOneRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestKeySsoTeam(t)
		ctx, settings := self.ctx, DefaultNetworkIdpKeyControllerSettings()
		idp := model.GetNetworkIdp(ctx, self.idpId)
		assertion := func(idp *model.NetworkIdp, tokenEndpoint string, at time.Time) string {
			signed, err := networkIdpClientAssertion(ctx, idp, tokenEndpoint, at, settings)
			if err != nil {
				t.Fatal(err)
			}
			return signed
		}
		now, endpoint := time.Now(), self.check.tokenEndpoint
		good := assertion(idp, endpoint, now)
		if err := self.check.checkAssertion(good, now); err != nil {
			t.Fatal(err)
		}
		other := &testSsoTeam{ctx: ctx, teamId: server.NewId()}
		model.Testing_CreateNetwork(ctx, other.teamId, "team-"+other.teamId.String(), server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, other.teamId))
		})
		if made, err := model.MakeNetworkIdpKey(&model.NetworkIdpKeyArgs{}, testKeyTeamOwner(t, ctx, other.teamId)); err != nil || made.Error != nil {
			t.Fatalf("the other team's key: %v %+v", err, made)
		}
		for what, refused := range map[string]struct {
			assertion string
			at        time.Time
		}{
			"a second time":        {good, now},
			"at another endpoint":  {assertion(idp, "https://idp.example/token", now), now},
			"after its end":        {assertion(idp, endpoint, now), now.Add(settings.AssertionTtl + time.Minute)},
			"by another team":      {assertion(&model.NetworkIdp{NetworkId: other.teamId, ClientId: idp.ClientId}, endpoint, now), now},
			"for another client":   {assertion(&model.NetworkIdp{NetworkId: idp.NetworkId, ClientId: "another-client"}, endpoint, now), now},
			"with a changed claim": {strings.Replace(good, ".", ".e30", 1), now},
			"with no assertion":    {"", now},
		} {
			if err := self.check.checkAssertion(refused.assertion, refused.at); err == nil {
				t.Errorf("the provider takes an assertion %s", what)
			}
		}
		if first, second := assertion(idp, endpoint, now), assertion(idp, endpoint, now); first == second {
			t.Error("two requests carry one assertion")
		}

		// without its key, or with one that does not open, the sign-in fails
		// and nothing goes to the provider
		self.check.last = ""
		restore := model.Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{3}, 32))
		if self.signsIn(t) || self.check.last != "" {
			t.Fatal("a sign-in with a key that does not open")
		}
		restore()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp_key WHERE network_id = $1`, self.teamId))
		})
		if self.signsIn(t) || self.check.last != "" {
			t.Fatal("a sign-in with no key")
		}
	})
}

// The address answers the public keys to anybody, says nothing else, and one
// thing for every address without them. It takes so many reads and no more.
func TestATeamsPublicKeysAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestKeySsoTeam(t)
		settings := DefaultNetworkIdpKeyControllerSettings()
		routerCtx, cancel := context.WithCancel(self.ctx)
		defer cancel()
		api := router.NewRouter(routerCtx, []*router.Route{
			router.NewRoute("GET", "/auth/sso/keys/([^/]+)", func(w http.ResponseWriter, r *http.Request) { networkIdpKeysWithSettings(w, r, settings) }),
		})
		read := func(networkId string, address string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, "/auth/sso/keys/"+url.PathEscape(networkId), nil)
			r.RemoteAddr = address
			w := httptest.NewRecorder()
			api.ServeHTTP(w, r)
			return w
		}
		found := read(self.teamId.String(), "203.0.113.50:1")
		connect.AssertEqual(t, found.Code, http.StatusOK)
		connect.AssertEqual(t, found.Header().Get("Cache-Control"), "public, max-age=3600")
		connect.AssertEqual(t, found.Header().Get("Content-Type"), "application/json")
		if body := found.Body.String(); !strings.HasPrefix(body, `{"keys":[{`) || strings.Contains(body, self.teamId.String()) || strings.Contains(body, self.provider.clientId) {
			t.Fatalf("the address answers %s", body)
		}

		// a team with no key, a person's network, no network and no id
		personalNetworkId := server.NewId()
		model.Testing_CreateNetwork(self.ctx, personalNetworkId, "personal-"+personalNetworkId.String(), server.NewId())
		for _, networkId := range []string{personalNetworkId.String(), server.NewId().String(), "x", self.idpId.String()} {
			none := read(networkId, "203.0.113.51:1")
			if none.Code != http.StatusNotFound || none.Body.String() != "No keys.\n" || none.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s answers %d %q %v", networkId, none.Code, none.Body.String(), none.Header())
			}
		}

		// each caller from here on is of a subnet of its own, by which reads are counted
		settings.AddressLimit = 3
		for i := range 5 {
			want := http.StatusOK
			if settings.AddressLimit <= i {
				want = http.StatusTooManyRequests
			}
			if limited := read(self.teamId.String(), "198.51.100.52:1"); limited.Code != want {
				t.Fatalf("read %d answers %d, want %d", i+1, limited.Code, want)
			}
		}
		connect.AssertEqual(t, read(self.teamId.String(), "192.0.2.53:1").Code, http.StatusOK)

		if removed, _ := model.RemoveNetwork(self.ctx, self.teamId, nil); !removed {
			t.Fatal("the team was not removed")
		}
		connect.AssertEqual(t, read(self.teamId.String(), "[2001:db8:54::1]:1").Code, http.StatusNotFound)
	})
}
