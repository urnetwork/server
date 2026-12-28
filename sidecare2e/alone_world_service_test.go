//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_service_test.go -- another company's service, which a person connects once and their agent then uses
// (alone_world_test.go; DESIGN-COMPUTE 25). No company is it: Parcels takes orders and keeps books, at names of its own on the
// internet (alone_world_mail_test.go):
//
//	accounts.parcels.example  the page where a person signs in and allows it, or doesn't, and behind it computetest's strict
//	                          issuer: its tokens, their renewal and their end
//	orders.parcels.example    the API that a connection calls where it names no host
//	books.parcels.example     another one of the same connection, so that a value for the one isn't sent to the other
//
// The policy that the journeys' programs carry names it, as a release's names the companies that people can connect
// (aloneServicePolicy). What it heard is told to a journey: each sign-in, each token's end and each call with its body. It
// approves nothing: who signs in presses Allow themselves.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	aloneServiceId = "parcels"
	// the one thing that an agent may do there
	aloneServiceFeature = "orders"
	aloneAccountsHost   = "accounts.parcels.example"
	aloneOrdersHost     = "orders.parcels.example"
	aloneBooksHost      = "books.parcels.example"
	// the names by which the phones' apps are called back
	aloneServiceScheme  = "example.parcels.app"
	aloneServiceAppHost = "app.parcels.example"
	// the path of each app's callback, as a policy's check wants it
	aloneServiceBackPath = "/cb/" + aloneServiceId
	// where ur.io is called back: the key origin of its page
	aloneServicePageHost = "sidecar.ur.io"
)

// The service's names on the internet.
var aloneServiceHosts = []string{aloneAccountsHost, aloneOrdersHost, aloneBooksHost}

// The clients that the company gave us, one for each kind of app, and where each is called back.
var aloneServiceClients = []*computetest.FakeOauthClientArgs{
	{Id: "parcels-desktop", Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{"http://127.0.0.1" + aloneServiceBackPath}},
	{Id: "parcels-ios", Platform: computetest.FakeOauthPlatformIos, RedirectUris: []string{aloneServiceScheme + ":" + aloneServiceBackPath}},
	{Id: "parcels-android", Platform: computetest.FakeOauthPlatformAndroid,
		RedirectUris: []string{aloneServiceScheme + ":" + aloneServiceBackPath, "https://" + aloneServiceAppHost + aloneServiceBackPath}},
	{Id: "parcels-page", Platform: computetest.FakeOauthPlatformAny, RedirectUris: []string{"https://" + aloneServicePageHost + aloneServiceBackPath}},
}

func aloneServiceDefinition() *sidecar.ServiceDefinition {
	return &sidecar.ServiceDefinition{
		Id: aloneServiceId, Name: "Parcels",
		Issuer: &sidecar.ServiceIssuer{Url: "https://" + aloneAccountsHost + "/realms/" + aloneServiceId, Discovery: sidecar.ServiceDiscoveryOidc},
		Hosts:  []string{aloneAccountsHost},
		Clients: []*sidecar.ServiceDefinitionClient{
			{Platform: sidecar.ServicePlatformDesktop, ClientId: "parcels-desktop",
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectLoopback, Path: aloneServiceBackPath}},
			{Platform: sidecar.ServicePlatformIos, ClientId: "parcels-ios",
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectIosCallback, Path: aloneServiceBackPath, Scheme: aloneServiceScheme}},
			{Platform: sidecar.ServicePlatformAndroid, ClientId: "parcels-android",
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectAndroidAppLink, Path: aloneServiceBackPath, Scheme: aloneServiceScheme, Host: aloneServiceAppHost}},
			{Platform: sidecar.ServicePlatformPage, ClientId: "parcels-page",
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectPageReturn, Path: aloneServiceBackPath, Host: aloneServicePageHost}},
		},
		// a page signs in only where a token counts for every device
		Binding:  sidecar.ServiceBindingPerClient,
		Offline:  &sidecar.ServiceOffline{Kind: sidecar.ServiceOfflineImplicit},
		Identity: &sidecar.ServiceIdentity{Scopes: []string{"openid", "email"}, Claim: "email"},
		Features: []*sidecar.ServiceFeature{{Name: aloneServiceFeature, Scopes: []string{"orders"}, Tools: []string{},
			Words: []*sidecar.ServiceFeatureWord{{Locale: "en", Text: "Read your orders and place new ones"}}}},
		ApiHosts:   &sidecar.ServiceApiHosts{Hosts: []string{aloneOrdersHost, aloneBooksHost}, Default: aloneOrdersHost},
		Rules:      []*sidecar.ServiceRule{},
		Mask:       []string{},
		Rotation:   &sidecar.ServiceRotation{Kind: sidecar.ServiceRotationStrict},
		Revocation: &sidecar.ServiceRevocation{Kind: sidecar.ServiceRevocationRfc7009},
		ModelRule:  sidecar.ServiceModelAny,
		Egress:     sidecar.AclComputeEgressAuto,
		Gate:       "G-CONN-" + aloneServiceId,
		Disclosure: "connect:" + aloneServiceId,
	}
}

// Has the policy name the service, with what a person reads and accepts before they connect it.
func aloneServicePolicy(t testing.TB, document *sidecar.ComputePolicy, disclosure *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	definition, err := aloneServiceDefinition().Json()
	if err != nil {
		t.Fatal(err)
	}
	document.Services = slices.Concat([]byte("["), definition, []byte("]"))
	if _, err := sidecar.ParseServiceDefinitions(document.Services, document.Version, nil); err != nil {
		t.Fatalf("the policy of the journeys names a service that no app takes: %v", err)
	}
	document.Disclosures = append(document.Disclosures, disclosure)
}

// Texts that no model may be given, and how many of its requests held each all the same.
type aloneModelWatch struct {
	stateLock sync.Mutex
	held      map[string]int
}

func (self *aloneModelWatch) add(text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.held == nil {
		self.held = map[string]int{}
	}
	if _, ok := self.held[text]; !ok && text != "" {
		self.held[text] = 0
	}
}

// Each request of every talk comes by here, whole.
func (self *aloneModelWatch) look(body []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for text := range self.held {
		if strings.Contains(string(body), text) {
			self.held[text] += 1
		}
	}
}

func (self *aloneModelWatch) count(texts ...string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, text := range texts {
		count += self.held[text]
	}
	return count
}

type aloneServiceCall struct {
	Method string `json:"method"`
	Host   string `json:"host"`
	Path   string `json:"path"`
	Body   string `json:"body"`
	// its token had ended
	Refused bool `json:"refused"`
}

// What the service knows of one account.
type aloneServiceHeard struct {
	// how often somebody allowed it at the page
	SignIns int `json:"sign_ins"`
	// the sign-ins that still count, and those that were ended
	Open  int                `json:"open"`
	Ended int                `json:"ended"`
	Calls []aloneServiceCall `json:"calls"`
	// how many requests to a model held a token of the account's
	TokensAtModel int `json:"tokens_at_model"`
}

type aloneService struct {
	model  *aloneModel
	issuer *computetest.FakeOauthIssuer
	// the issuer's own pages, behind ours
	behind http.Handler

	stateLock sync.Mutex
	// whose each token is that came with a call, also after its end
	tokens map[string]string
	calls  map[string][]aloneServiceCall
	orders map[string][]map[string]any
}

func newAloneService(t testing.TB, model *aloneModel) *aloneService {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{Mode: computetest.FakeOauthIssuerStrict, Clock: sidecar.RealClock{},
		Seed: "alone", Host: aloneAccountsHost, Realm: aloneServiceId, Scopes: []string{"openid", "email", "orders"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	for _, client := range aloneServiceClients {
		if err := issuer.AddClient(client); err != nil {
			t.Fatal(err)
		}
	}
	return &aloneService{model: model, issuer: issuer, tokens: map[string]string{}, calls: map[string][]aloneServiceCall{}, orders: map[string][]map[string]any{},
		behind: &httputil.ReverseProxy{
			Rewrite: func(request *httputil.ProxyRequest) {
				request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "https", request.In.Host, request.In.Host
			},
			Transport: issuer.HttpClient().Transport,
		}}
}

func (self *aloneService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, _ := strings.Cut(r.Host, ":")
	switch {
	case host != aloneAccountsHost:
		self.serveCall(w, r, host)
	case "https://"+host+r.URL.Path == self.issuer.AuthorizationEndpoint():
		self.serveSignIn(w, r)
	default:
		self.behind.ServeHTTP(w, r)
	}
}

// The page of the sign-in. Its form goes to the page's own address, which says what the app asks for.
const aloneSignInPage = `<!DOCTYPE html>
<html lang="en">
<title>Parcels</title>
<h1>An app asks to read your orders and to place new ones</h1>
<form method="post">
<label>Account <input name="account" required></label>
<button name="answer" value="allow">Allow</button>
<button name="answer" value="deny">Don't allow</button>
</form>
</html>
`

func (self *aloneService) serveSignIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, aloneSignInPage)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	consent := &computetest.FakeOauthConsent{User: r.PostFormValue("account")}
	switch r.PostFormValue("answer") {
	case "allow":
	case "deny":
		consent = &computetest.FakeOauthConsent{Refusal: &computetest.FakeOauthRefusal{Error: computetest.FakeOauthAccessDenied}}
	default:
		http.Error(w, "press Allow or Don't allow", http.StatusBadRequest)
		return
	}
	redirect, err := self.issuer.SignIn(r.Context(), self.issuer.AuthorizationEndpoint()+"?"+r.URL.RawQuery, consent)
	if err != nil {
		http.Error(w, "no such account", http.StatusForbidden)
		return
	}
	if redirect.Url == "" {
		http.Error(w, "this app can't sign you in: "+redirect.PageError, redirect.PageStatus)
		return
	}
	w.Header().Set("Location", redirect.Url)
	w.WriteHeader(http.StatusFound)
}

// Both APIs: a GET answers the account's orders, and a POST adds one. A list gives back all that was sent with each order, a
// door's code too, as careless services do: what a person typed for no agent comes to the app once more, and must not go on.
func (self *aloneService) serveCall(w http.ResponseWriter, r *http.Request, host string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		http.Error(w, "too much", http.StatusRequestEntityTooLarge)
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	// before it can stand in an answer that a model reads
	self.model.watched.add(token)
	account, _, live := self.issuer.CheckAccessToken(token)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if live {
		self.tokens[token] = account
	}
	account = self.tokens[token]
	self.calls[account] = append(self.calls[account], aloneServiceCall{Method: r.Method, Host: host, Path: r.URL.Path, Body: string(body), Refused: !live})
	w.Header().Set("Content-Type", "application/json")
	if !live {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"sign in again"}`)
		return
	}
	if r.Method != http.MethodPost {
		json.NewEncoder(w).Encode(map[string]any{"orders": self.orders[account]})
		return
	}
	order := map[string]any{}
	if err := json.Unmarshal(body, &order); err != nil || order["item"] == nil {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"no order"}`)
		return
	}
	id := "order-" + strconv.Itoa(len(self.orders[account])+1)
	order["id"] = id
	self.orders[account] = append(self.orders[account], order)
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"id": id})
}

func (self *aloneService) heard(account string) *aloneServiceHeard {
	heard := &aloneServiceHeard{Calls: []aloneServiceCall{}}
	for _, authorization := range self.issuer.Authorizations() {
		if authorization.User == account {
			heard.SignIns += 1
		}
	}
	tokens := []string{}
	for _, grant := range self.issuer.Grants() {
		switch {
		case grant.User != account:
		case grant.Ended:
			heard.Ended += 1
		default:
			heard.Open += 1
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for token, of := range self.tokens {
		if of == account {
			tokens = append(tokens, token)
		}
	}
	heard.Calls, heard.TokensAtModel = append(heard.Calls, self.calls[account]...), self.model.watched.count(tokens...)
	return heard
}

// The control's part about the service: the person's account there, which they had before, and what the service heard; and
// whether a text that no model may read stood in a request to one.
func (self *aloneService) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/service/account", func(_ context.Context, value func(name string) string) (string, error) {
		account, item := value("account"), value("item")
		if account == "" || item == "" {
			return "", errors.New("an account has a name and a first order")
		}
		if err := self.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: account}); err != nil {
			return "", err
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.orders[account] = []map[string]any{{"id": "order-1", "item": item}}
		// the address of its names, which the person's browser asks no DNS for
		encoded, err := json.Marshal(map[string]string{"host": aloneAccountsHost, "address": aloneSiteAddress})
		return string(encoded), err
	})
	of("/service/heard", func(_ context.Context, value func(name string) string) (string, error) {
		account := value("account")
		if _, ok := self.issuer.User(account); !ok {
			return "", fmt.Errorf("the service has no account %s", url.QueryEscape(account))
		}
		encoded, err := json.Marshal(self.heard(account))
		return string(encoded), err
	})
	of("/model/watch", func(_ context.Context, value func(name string) string) (string, error) {
		if value("text") == "" {
			return "", errors.New("no text")
		}
		self.model.watched.add(value("text"))
		return "", nil
	})
	of("/model/watched", func(_ context.Context, value func(name string) string) (string, error) {
		return strconv.Itoa(self.model.watched.count(value("text"))), nil
	})
}
