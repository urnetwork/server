package controller

// §7.6's sign-in through a team's IdP (R-TEAM-4, D-TEAM-4, D-TEAM-23, Q-TEAM-4;
// TEAM-M6-05): OpenID Connect's code flow with PKCE S256, state and nonce,
// api the relying party.
//
//	begin     BeginNetworkSso keeps a flow, its state, nonce and PKCE verifier
//	          and the state and challenge of the app that asked, in the flow
//	          store, and answers the IdP's authorization request. POST
//	          /auth/sso-discover (TEAM-M6-06) is its route
//	callback  GET /auth/sso/callback takes the flow by its state once, so a
//	          replayed state finds nothing; redeems the code with the verifier
//	          and verifies the ID token, iss, aud, exp and the flow's nonce
//	          under the IdP's JWKS. It signs nobody in and links nothing, since
//	          any browser may have followed the IdP's page: it keeps what it
//	          verified and sends the browser back to the app with a code
//	redeem    POST /auth/sso-sign-in (network_sso_sign_in_controller.go), by the
//	          app that holds the flow's verifier: the identity resolved, linked
//	          or pending, and a live member's credential for the IdP's network
//	          alone, through model.MintNetworkSignIn with the IdP's mark, which
//	          an SSO-required team asks of every sign-in
//
// Where the browser returns is fixed here by the platform in the app's state,
// as for the sign-ins with Microsoft and X (oauthSchemes), and no request names
// another address:
//
//	<scheme>://oauth/sso?state=<app state>&code=<sign-in code>
//	<scheme>://oauth/sso?state=<app state>&error=<NetworkSsoError code>
//	https://ur.io/auth/sso/callback#state=<app state>&code=...   (platform web)
//
// No credential, identity or text of the IdP is ever in that address.
//
// A flow waits in Redis under {sso_<state>} for FlowTtl, 10 minutes, and is
// taken with GETDEL (model.RedisNetworkSsoFlowStore; QD-720, §2.8's api-3), so
// any api instance finishes a flow another began and none finishes it twice.
// With no store installed every flow is refused, failing closed. api fetches
// only https issuers, never through a redirect, and never dials a non-public
// address (model.NetworkIdpDialControl).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-jose/go-jose/v4"
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What api asks of an IdP.
type NetworkOidcClient interface {
	// The IdP's authorization request for the flow: response_type code, scope
	// openid email, its state, nonce and redirect, and the S256 challenge of
	// its verifier.
	AuthorizationUrl(ctx context.Context, idp *model.NetworkIdp, flow *model.NetworkSsoFlow) (string, error)
	// Redeems code at the IdP's token endpoint with the flow's verifier, and
	// answers the ID token's identity once its signature under the IdP's JWKS,
	// its iss, aud, exp and the flow's nonce verify.
	Exchange(ctx context.Context, idp *model.NetworkIdp, flow *model.NetworkSsoFlow, code string) (*model.NetworkOidcIdentity, error)
}

var networkOidcClient atomic.Pointer[NetworkOidcClient]

// Installs the OIDC client; nil restores the HTTP one.
func SetNetworkOidcClient(client NetworkOidcClient) {
	if client == nil {
		networkOidcClient.Store(nil)
		return
	}
	networkOidcClient.Store(&client)
}

func currentNetworkOidcClient() NetworkOidcClient {
	if client := networkOidcClient.Load(); client != nil {
		return *client
	}
	return defaultNetworkOidcClient()
}

// api's HTTP OIDC client, made on first use.
var defaultNetworkOidcClient = sync.OnceValue(func() NetworkOidcClient {
	return NewHttpNetworkOidcClient(DefaultHttpNetworkOidcClientSettings())
})

// The origin the IdP redirects back to, the api's public one. A test replaces
// it.
var networkSsoRedirectOrigin = session.DpopApiOrigin

// RFC 7636 requires at least 43 verifier characters. Encoding 32 random
// bytes as unpadded base64url produces exactly 43.
const networkSsoPkceVerifierByteCount = 32

// byteCount random bytes, base64url with no padding.
func networkSsoRandom(byteCount int) (string, error) {
	if byteCount <= 0 {
		return "", errors.New("a sign-in flow needs random bytes")
	}
	b := make([]byte, byteCount)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// PKCE's S256 challenge of a verifier (RFC 7636 §4.2).
func NetworkSsoCodeChallenge(codeVerifier string) string {
	digest := sha256.Sum256([]byte(codeVerifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// Why a sign-in through an IdP did not finish: what an app words itself, by the
// code.
const (
	// the person backed out on the IdP's page, or it refused them
	NetworkSsoErrorCancelled = "cancelled"
	// the IdP did not answer, or not as OpenID Connect says
	NetworkSsoErrorProviderUnavailable = "provider_unavailable"
	// what it answered did not verify
	NetworkSsoErrorNotVerified = "not_verified"
	// the team removed the IdP meanwhile
	NetworkSsoErrorProviderGone = "provider_gone"
	// the sign-in ended, or was finished already: start again
	NetworkSsoErrorExpired = "expired"
	// the credential sent for linking is not the person's own sign-in
	NetworkSsoErrorOwnSignIn = "own_sign_in"
	// the identity belongs to another account
	NetworkSsoErrorOtherAccount = "other_account"
	// the identity's address is in none of the team's domains
	NetworkSsoErrorOtherAddress = "other_address"
	// the person has no access to the team
	NetworkSsoErrorNoAccess = "no_access"
)

// The refusal of a sign-in flow, which names nothing of the request.
type NetworkSsoError struct {
	// a NetworkSsoError* value
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The app that begins a sign-in, as the browser sign-ins with Microsoft and X
// name it.
type NetworkSsoApp struct {
	// the attempt's state: base64url JSON whose platform names where the
	// answer returns
	State string
	// the S256 challenge of the verifier the app keeps
	Challenge string
}

const networkSsoReturnPath = "oauth/sso"

// ur.io's page for the answer, fixed as Apple's is.
const networkSsoWebReturnUrl = "https://ur.io/auth/sso/callback"

const networkSsoAppStateMaxLength = 400

// An S256 challenge is 32 bytes in unpadded base64url.
const networkSsoAppChallengeLength = 43

// Whether the state and challenge are an app's. An unknown platform is refused,
// so an answer never goes to a default address.
func (self *NetworkSsoApp) valid() bool {
	if self.State == "" || networkSsoAppStateMaxLength < len(self.State) || !microsoftOAuthTokenPattern.MatchString(self.State) {
		return false
	}
	platform := oauthPlatformForState(self.State)
	if _, ok := oauthSchemes[platform]; !ok && platform != microsoftOAuthWebPlatform {
		return false
	}
	digest, err := base64.RawURLEncoding.DecodeString(self.Challenge)
	return err == nil && len(self.Challenge) == networkSsoAppChallengeLength && len(digest) == sha256.Size
}

// The address the browser returns to with the app's answer.
func networkSsoReturnLocation(appState string, values url.Values) string {
	values.Set("state", appState)
	if oauthPlatformForState(appState) == microsoftOAuthWebPlatform {
		return networkSsoWebReturnUrl + "#" + values.Encode()
	}
	return oauthSchemeForState(appState) + "://" + networkSsoReturnPath + "?" + values.Encode()
}

type NetworkSsoBeginResult struct {
	AuthorizationUrl string `json:"authorization_url"`
}

// The IdP did not answer its own discovery.
var errNetworkSsoProviderUnavailable = errors.New("The IdP is unavailable.")

// Begins a sign-in through the IdP for app: the flow kept until FlowTtl, and
// the IdP's authorization request, which starts with loginHint, "" for none.
func BeginNetworkSso(ctx context.Context, idpId server.Id, app *NetworkSsoApp, loginHint string) (*NetworkSsoBeginResult, error) {
	store := model.CurrentNetworkSsoFlowStore()
	if store == nil {
		return nil, fmt.Errorf("%d Sign-in through an IdP is not available yet.", http.StatusServiceUnavailable)
	}
	if app == nil || !app.valid() {
		return nil, fmt.Errorf("%d A sign-in names its app's state and code challenge.", http.StatusBadRequest)
	}
	idp := model.GetNetworkIdp(ctx, idpId)
	if idp == nil {
		return nil, fmt.Errorf("%d No such IdP.", http.StatusNotFound)
	}
	origin, err := networkSsoRedirectOrigin()
	if err != nil {
		return nil, fmt.Errorf("%d The api has no public origin.", http.StatusServiceUnavailable)
	}
	settings := model.DefaultNetworkIdpSettings()
	flow := &model.NetworkSsoFlow{
		IdpId:        idp.IdpId,
		NetworkId:    idp.NetworkId,
		RedirectUri:  origin + "/auth/sso/callback",
		AppState:     app.State,
		AppChallenge: app.Challenge,
		CreateTime:   server.NowUtc(),
	}
	for _, value := range []*string{&flow.State, &flow.Nonce} {
		if *value, err = networkSsoRandom(settings.FlowSecretByteCount); err != nil {
			return nil, err
		}
	}
	if flow.CodeVerifier, err = networkSsoRandom(networkSsoPkceVerifierByteCount); err != nil {
		return nil, err
	}
	authorizationUrl, err := currentNetworkOidcClient().AuthorizationUrl(ctx, idp, flow)
	if err != nil {
		return nil, errNetworkSsoProviderUnavailable
	}
	if authorizationUrl, err = networkSsoWithLoginHint(authorizationUrl, loginHint); err != nil {
		return nil, errNetworkSsoProviderUnavailable
	}
	if err := store.Put(ctx, flow, settings.FlowTtl); err != nil {
		return nil, err
	}
	return &NetworkSsoBeginResult{AuthorizationUrl: authorizationUrl}, nil
}

// The authorization request with the address the person typed (OpenID Connect
// Core §3.1.2.1's login_hint), so the IdP's page does not ask for it again.
func networkSsoWithLoginHint(authorizationUrl string, loginHint string) (string, error) {
	if loginHint == "" {
		return authorizationUrl, nil
	}
	parsed, err := url.Parse(authorizationUrl)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	query.Set("login_hint", loginHint)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// What a browser is told that comes back with no flow of ours: there is no app
// to return it to.
const networkSsoNoFlowMessage = "This sign-in has ended or was already used. Go back to the app and start again."

// GET /auth/sso/callback (§7.6), a raw handler: the flow by its state, once;
// the code redeemed and the ID token verified; and the browser sent back to the
// app with a sign-in code, or with why there is none.
func NetworkSsoCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	location, err := networkSsoCallbackLocation(r.Context(), query.Get("state"), query.Get("code"), query.Get("error"))
	switch {
	case errors.Is(err, errNetworkSsoNoFlow):
		http.Error(w, networkSsoNoFlowMessage, http.StatusBadRequest)
	case err != nil:
		if glog.V(1) {
			glog.Infof("[sso]a callback did not finish: %s\n", err)
		}
		http.Error(w, "Sign-in through your Team isn't available right now. Go back to the app and try again.", http.StatusServiceUnavailable)
	default:
		http.Redirect(w, r, location, http.StatusFound)
	}
}

var errNetworkSsoNoFlow = errors.New("no such sign-in flow")

func networkSsoCallbackLocation(ctx context.Context, state string, code string, providerError string) (location string, returnErr error) {
	// a store that raises is an outage, told as one
	server.HandleError(func() {
		location, returnErr = networkSsoCallbackLocationOf(ctx, state, code, providerError)
	}, func(err error) {
		location, returnErr = "", err
	})
	return
}

func networkSsoCallbackLocationOf(ctx context.Context, state string, code string, providerError string) (string, error) {
	store := model.CurrentNetworkSsoFlowStore()
	if store == nil {
		return "", errors.New("no flow store")
	}
	flow, err := store.Take(ctx, state)
	if err != nil {
		return "", err
	}
	if flow == nil {
		// unknown, expired, or a replay of a state already taken
		return "", errNetworkSsoNoFlow
	}
	refuse := func(errorCode string) (string, error) {
		return networkSsoReturnLocation(flow.AppState, url.Values{"error": {errorCode}}), nil
	}
	if providerError != "" || code == "" {
		// the IdP's own words are never passed on
		return refuse(NetworkSsoErrorCancelled)
	}
	idp := model.GetNetworkIdp(ctx, flow.IdpId)
	if idp == nil || idp.NetworkId != flow.NetworkId {
		return refuse(NetworkSsoErrorProviderGone)
	}
	identity, err := currentNetworkOidcClient().Exchange(ctx, idp, flow, code)
	if err != nil {
		if glog.V(1) {
			glog.Infof("[sso][%s]idp %s refused: %s\n", idp.NetworkId, idp.IdpId, err)
		}
		return refuse(NetworkSsoErrorNotVerified)
	}
	settings := model.DefaultNetworkIdpSettings()
	signInCode, err := networkSsoRandom(settings.FlowSecretByteCount)
	if err != nil {
		return "", err
	}
	if err := store.PutSignIn(ctx, signInCode, &model.NetworkSsoSignIn{
		IdpId:         idp.IdpId,
		NetworkId:     idp.NetworkId,
		Sub:           identity.Sub,
		Email:         identity.Email,
		EmailVerified: identity.EmailVerified,
		Groups:        identity.Groups,
		AppChallenge:  flow.AppChallenge,
		ExpireTime:    networkSsoNow().Add(settings.SignInTtl),
	}); err != nil {
		return "", err
	}
	return networkSsoReturnLocation(flow.AppState, url.Values{"code": {signInCode}}), nil
}

// The clock a sign-in's end is set by. A test replaces it.
var networkSsoNow = server.NowUtc

// Tunables of api's HTTP OIDC client.
type HttpNetworkOidcClientSettings struct {
	// One request to an IdP: 10 s.
	RequestTimeout time.Duration
	// The most bytes api reads of one IdP answer: 1 MiB.
	MaxBodyByteCount int64
	// Refuses a dial: by default model.NetworkIdpDialControl's, every
	// non-public address. A test's IdP on loopback sets its own.
	DialControl func(network string, address string, conn syscall.RawConn) error
	// The transport's TLS roots, nil for the system's. A test's IdP sets its
	// own.
	Transport *http.Transport
}

func DefaultHttpNetworkOidcClientSettings() *HttpNetworkOidcClientSettings {
	return &HttpNetworkOidcClientSettings{
		RequestTimeout:   10 * time.Second,
		MaxBodyByteCount: 1024 * 1024,
		DialControl: func(network string, address string, conn syscall.RawConn) error {
			return model.NetworkIdpDialControl(network, address, conn)
		},
	}
}

// api's OIDC client over HTTP: discovery, the token endpoint with
// client_secret_post, and the ID token under the IdP's JWKS.
type httpNetworkOidcClient struct {
	settings   *HttpNetworkOidcClientSettings
	httpClient *http.Client
}

func NewHttpNetworkOidcClient(settings *HttpNetworkOidcClientSettings) NetworkOidcClient {
	transport := settings.Transport
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport).Clone()
	} else {
		transport = transport.Clone()
	}
	dialer := &net.Dialer{Timeout: settings.RequestTimeout, Control: settings.DialControl}
	transport.DialContext = dialer.DialContext
	transport.Proxy = nil
	return &httpNetworkOidcClient{
		settings: settings,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   settings.RequestTimeout,
			// an IdP's endpoints answer where they are; a redirect could lead
			// anywhere
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// The parts of an IdP's discovery document api reads.
type networkOidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JwksUri               string `json:"jwks_uri"`
	// the scopes that the IdP names, where it does
	ScopesSupported []string `json:"scopes_supported"`
}

// GETs or POSTs one IdP endpoint and decodes its JSON answer into out.
func (self *httpNetworkOidcClient) do(req *http.Request, out any) error {
	if req.URL.Scheme != "https" {
		return errors.New("an IdP endpoint that is not https")
	}
	res, err := self.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the IdP answered %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, self.settings.MaxBodyByteCount))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// The IdP's discovery document, its issuer the one configured.
func (self *httpNetworkOidcClient) discover(ctx context.Context, idp *model.NetworkIdp) (*networkOidcDiscovery, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(idp.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	discovery := &networkOidcDiscovery{}
	if err := self.do(req, discovery); err != nil {
		return nil, err
	}
	if discovery.Issuer != idp.Issuer {
		return nil, errors.New("the discovery document names another issuer")
	}
	for _, endpoint := range []string{discovery.AuthorizationEndpoint, discovery.TokenEndpoint, discovery.JwksUri} {
		if !strings.HasPrefix(endpoint, "https://") {
			return nil, errors.New("an IdP endpoint that is not https")
		}
	}
	return discovery, nil
}

func (self *httpNetworkOidcClient) AuthorizationUrl(ctx context.Context, idp *model.NetworkIdp, flow *model.NetworkSsoFlow) (string, error) {
	discovery, err := self.discover(ctx, idp)
	if err != nil {
		return "", err
	}
	authorizationUrl, err := url.Parse(discovery.AuthorizationEndpoint)
	if err != nil {
		return "", err
	}
	query := authorizationUrl.Query()
	query.Set("response_type", "code")
	query.Set("client_id", idp.ClientId)
	query.Set("redirect_uri", flow.RedirectUri)
	scope := "openid email"
	if slices.Contains(discovery.ScopesSupported, "groups") {
		// some IdPs tell the groups for this scope alone, and others refuse a
		// scope that they don't name
		scope += " groups"
	}
	query.Set("scope", scope)
	query.Set("state", flow.State)
	query.Set("nonce", flow.Nonce)
	query.Set("code_challenge", NetworkSsoCodeChallenge(flow.CodeVerifier))
	query.Set("code_challenge_method", "S256")
	authorizationUrl.RawQuery = query.Encode()
	return authorizationUrl.String(), nil
}

// The claims of an IdP's ID token api reads.
type networkOidcIdTokenClaims struct {
	Nonce         string                 `json:"nonce"`
	Email         string                 `json:"email"`
	EmailVerified networkOidcClaimedBool `json:"email_verified"`
	// the groups that the person is in, and the two ways of an IdP to say that
	// they are more than a token holds
	Groups       networkOidcClaimedGroups   `json:"groups"`
	ClaimSources map[string]json.RawMessage `json:"_claim_names"`
	HasGroups    networkOidcClaimedBool     `json:"hasgroups"`
	gojwt.RegisteredClaims
}

// The groups that the token says the person is in. An IdP leaves the claim out
// for somebody who is in none, so a token without it says none; nil where it says
// that they are too many for it, or in another form than names.
func (self *networkOidcIdTokenClaims) groups() []string {
	if _, elsewhere := self.ClaimSources["groups"]; elsewhere || self.HasGroups.value || self.Groups.unread {
		return nil
	}
	return model.NetworkOidcGroupsOfClaim(self.Groups.names)
}

// A claim of names: a list of them, or one alone. Any other form is unread, and
// never refuses the sign-in.
type networkOidcClaimedGroups struct {
	names  []string
	unread bool
}

func (self *networkOidcClaimedGroups) UnmarshalJSON(b []byte) error {
	name := ""
	switch {
	case json.Unmarshal(b, &self.names) == nil:
	case json.Unmarshal(b, &name) == nil:
		self.names = []string{name}
	default:
		self.names, self.unread = nil, true
	}
	return nil
}

// A claim that is true, false or absent. Some IdPs write it as a string; any
// other value is false.
type networkOidcClaimedBool struct {
	claimed bool
	value   bool
}

func (self *networkOidcClaimedBool) UnmarshalJSON(b []byte) error {
	text := strings.Trim(string(b), `"`)
	self.claimed, self.value = text != "null", text == "true"
	return nil
}

func (self *httpNetworkOidcClient) Exchange(ctx context.Context, idp *model.NetworkIdp, flow *model.NetworkSsoFlow, code string) (*model.NetworkOidcIdentity, error) {
	discovery, err := self.discover(ctx, idp)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", flow.RedirectUri)
	form.Set("code_verifier", flow.CodeVerifier)
	form.Set("client_id", idp.ClientId)
	switch idp.ClientAuth {
	case model.NetworkIdpClientAuthClientSecret:
		secret, err := idp.ClientSecret()
		if err != nil {
			return nil, err
		}
		form.Set("client_secret", secret)
	case model.NetworkIdpClientAuthPrivateKeyJwt:
		assertion, err := networkIdpClientAssertion(ctx, idp, discovery.TokenEndpoint, server.NowUtc(), DefaultNetworkIdpKeyControllerSettings())
		if err != nil {
			return nil, err
		}
		form.Set("client_assertion_type", networkIdpClientAssertionType)
		form.Set("client_assertion", assertion)
	default:
		return nil, errors.New("an IdP's client auth is unknown")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokens := &struct {
		IdToken string `json:"id_token"`
	}{}
	if err := self.do(req, tokens); err != nil {
		return nil, err
	}
	jwksReq, err := http.NewRequestWithContext(ctx, http.MethodGet, discovery.JwksUri, nil)
	if err != nil {
		return nil, err
	}
	keySet := &jose.JSONWebKeySet{}
	if err := self.do(jwksReq, keySet); err != nil {
		return nil, err
	}
	return VerifyNetworkOidcIdToken(tokens.IdToken, keySet, idp, flow, server.NowUtc())
}

// Verifies an IdP's ID token for the flow at now: RS256 or ES256 under a key of
// keySet named by its kid, iss the IdP's issuer, aud its client id, exp and
// iat, the flow's nonce, and a sub.
func VerifyNetworkOidcIdToken(idToken string, keySet *jose.JSONWebKeySet, idp *model.NetworkIdp, flow *model.NetworkSsoFlow, now time.Time) (*model.NetworkOidcIdentity, error) {
	claims := &networkOidcIdTokenClaims{}
	parser := gojwt.NewParser(
		gojwt.WithValidMethods([]string{"RS256", "ES256"}),
		gojwt.WithIssuer(idp.Issuer),
		gojwt.WithAudience(idp.ClientId),
		gojwt.WithExpirationRequired(),
		gojwt.WithIssuedAt(),
		gojwt.WithTimeFunc(func() time.Time { return now }),
	)
	_, err := parser.ParseWithClaims(idToken, claims, func(token *gojwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		for _, key := range keySet.Key(kid) {
			if key.Use == "" || key.Use == "sig" {
				return key.Key, nil
			}
		}
		return nil, errors.New("no key of the IdP's set signed it")
	})
	if err != nil {
		return nil, err
	}
	if claims.Nonce == "" || claims.Nonce != flow.Nonce {
		return nil, errors.New("the ID token's nonce is not the flow's")
	}
	if claims.Subject == "" || model.DefaultNetworkIdpSettings().SubMaxLength < len(claims.Subject) {
		return nil, errors.New("the ID token names no sub")
	}
	identity := &model.NetworkOidcIdentity{Sub: claims.Subject, Email: claims.Email, EmailVerified: claims.EmailVerified.value, Groups: claims.groups()}
	if claims.EmailVerified.claimed && !claims.EmailVerified.value {
		// an address the IdP itself says is not proven is none
		identity.Email = ""
	}
	return identity, nil
}
