//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_names_test.go -- X, as far as our server asks it about a network's name (alone_world_test.go; DESIGN-NAMES.md
// section 2): the page where a person allows our app to read their account, the token for it, the account, and the lookup by
// its id. It knows the accounts that a journey made, and refuses what X refuses: a code twice, another verifier, an unknown
// token. And another person of X who claims a name through our server's own routes.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	aloneXHost         = "api.x.com"
	aloneXClient       = "journeys-x-client"
	aloneXClientSecret = "synthetic-journeys-x-secret"
	aloneXLookupToken  = "synthetic-journeys-lookup-token"
)

type aloneXAccount struct {
	id     string
	handle string
}

type aloneXCode struct {
	account     *aloneXAccount
	challenge   string
	redirectUri string
}

type aloneX struct {
	stateLock sync.Mutex
	accounts  []*aloneXAccount
	codes     map[string]*aloneXCode
	tokens    map[string]*aloneXAccount
}

func newAloneX(t testing.TB, internet *aloneServices) *aloneX {
	self := &aloneX{codes: map[string]*aloneXCode{}, tokens: map[string]*aloneXAccount{}}
	internet.services[aloneXHost] = self
	t.Cleanup(session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: aloneXClient, ClientSecret: aloneXClientSecret, LookupToken: aloneXLookupToken}))
	return self
}

func (self *aloneX) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// the person who has the handle opens address, X's page, and allows it. It answers where their browser goes then
	of("/x/allow", func(_ context.Context, value func(name string) string) (string, error) {
		return self.allow(value("handle"), value("address"))
	})
	// somebody else, whose handle is name, claims it
	of("/x/claim-by-another", func(ctx context.Context, value func(name string) string) (string, error) {
		return self.claimByAnother(ctx, value("name"))
	})
}

func (self *aloneX) allow(handle string, address string) (string, error) {
	page, err := url.Parse(address)
	if err != nil {
		return "", errors.New("no address")
	}
	asks := page.Query()
	switch {
	case page.Scheme+"://"+page.Host+page.Path != "https://x.com/i/oauth2/authorize" && page.Scheme+"://"+page.Host+page.Path != "https://twitter.com/i/oauth2/authorize":
		return "", errors.New("it is not X's page")
	case asks.Get("client_id") != aloneXClient, asks.Get("response_type") != "code", asks.Get("code_challenge_method") != "S256",
		asks.Get("code_challenge") == "", asks.Get("state") == "", asks.Get("redirect_uri") == "":
		return "", errors.New("X shows an error to who opens this")
	case asks.Get("scope") != "tweet.read users.read":
		return "", fmt.Errorf("our app asks for more than an account's name: %q", asks.Get("scope"))
	}
	code := rand.Text()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var account *aloneXAccount
	for _, known := range self.accounts {
		if strings.EqualFold(known.handle, handle) {
			account = known
		}
	}
	if account == nil {
		account = &aloneXAccount{id: strconv.Itoa(1500000000000000000 + len(self.accounts)), handle: handle}
		self.accounts = append(self.accounts, account)
	}
	self.codes[code] = &aloneXCode{account: account, challenge: asks.Get("code_challenge"), redirectUri: asks.Get("redirect_uri")}
	return asks.Get("redirect_uri") + "?" + url.Values{"state": {asks.Get("state")}, "code": {code}}.Encode(), nil
}

func (self *aloneX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
	clientId, clientSecret, _ := r.BasicAuth()
	isClient := clientId == aloneXClient && clientSecret == aloneXClientSecret
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/2/oauth2/token":
		code := self.codes[r.PostFormValue("code")]
		challenge := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if !isClient || code == nil || base64.RawURLEncoding.EncodeToString(challenge[:]) != code.challenge || r.PostFormValue("redirect_uri") != code.redirectUri {
			refuse(http.StatusBadRequest, `{"error":"invalid_grant"}`)
			return
		}
		delete(self.codes, r.PostFormValue("code"))
		token := rand.Text()
		self.tokens[token] = code.account
		json.NewEncoder(w).Encode(map[string]any{"token_type": "bearer", "access_token": token, "expires_in": 7200, "scope": "tweet.read users.read"})
	case r.Method == http.MethodPost && r.URL.Path == "/2/oauth2/revoke":
		if !isClient {
			refuse(http.StatusUnauthorized, `{"error":"invalid_client"}`)
			return
		}
		delete(self.tokens, r.PostFormValue("token"))
		w.Write([]byte(`{"revoked":true}`))
	case r.Method == http.MethodGet && r.URL.Path == "/2/users/me":
		account := self.tokens[bearer]
		if account == nil {
			refuse(http.StatusUnauthorized, `{"title":"Unauthorized","type":"about:blank","status":401}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": account.id, "username": account.handle, "name": account.handle, "created_at": "2015-03-04T05:06:07.000Z", "parody": false}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/2/users/"):
		if bearer != aloneXLookupToken {
			refuse(http.StatusUnauthorized, `{"title":"Unauthorized","type":"about:blank","status":401}`)
			return
		}
		for _, account := range self.accounts {
			if account.id == strings.TrimPrefix(r.URL.Path, "/2/users/") {
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": account.id, "username": account.handle}})
				return
			}
		}
		refuse(http.StatusOK, `{"errors":[{"title":"Not Found Error","type":"https://api.twitter.com/2/problems/resource-not-found"}]}`)
	default:
		http.NotFound(w, r)
	}
}

// A person with a network of their own, who goes the way that an app goes: the start, X, the return, the offer, the claim.
func (self *aloneX) claimByAnother(ctx context.Context, name string) (string, error) {
	networkId, userId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "claims-"+strings.ToLower(rand.Text()[:12]), userId)
	another := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
	const secret = "synthetic secret of the other app"
	digest := sha256.Sum256([]byte(secret))
	asked := httptest.NewRequest(http.MethodPost, "https://api.journeys.example/network/name/x-start", nil)
	start, err := controller.StartNetworkNameX(&controller.NetworkNameXStartArgs{
		Platform: "android", SecretSha256: hex.EncodeToString(digest[:]), Consent: true, DisclosureVersion: 1,
	}, another, asked)
	if err != nil || start.Error != nil {
		return "", fmt.Errorf("the other person doesn't start: %v %+v", err, start)
	}
	back, err := self.allow(name, start.Url)
	if err != nil {
		return "", err
	}
	returned := httptest.NewRecorder()
	controller.XOAuthCallback(returned, httptest.NewRequest(http.MethodGet, back, nil))
	toApp, err := url.Parse(returned.Header().Get("Location"))
	if err != nil || toApp.Query().Get("code") == "" {
		return "", fmt.Errorf("the other person comes back with nothing: %d", returned.Code)
	}
	offer, err := controller.FinishNetworkNameX(&controller.NetworkNameXFinishArgs{FlowId: start.FlowId, Secret: secret, Code: toApp.Query().Get("code")}, another)
	if err != nil || offer.Error != nil {
		return "", fmt.Errorf("the other person's sign-in ends in %v %+v", err, offer)
	}
	claimed, err := controller.ClaimNetworkNameWithX(&controller.NetworkNameClaimArgs{ProofId: offer.ProofId, Name: offer.Name, Outcome: offer.Outcome, Reason: offer.Reason}, another)
	if err != nil || claimed.Error != nil || claimed.Claim == nil {
		return "", fmt.Errorf("the other person claims nothing: %v %+v", err, claimed)
	}
	answer, err := json.Marshal(map[string]string{"state": claimed.Claim.State, "network_id": networkId.String()})
	return string(answer), err
}
