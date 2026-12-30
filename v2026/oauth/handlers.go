package oauth

// The http surface of the authorization server.
//
// These are plain handlers rather than the api's Wrap helpers: oauth is
// form-encoded, mostly unauthenticated, and has its own error envelope, none of
// which the json-in/json-out wrappers model.
//
// The authorization endpoint itself is NOT here -- it is the consent page on
// the ur.io origin, because that is where the logged in session lives (IDP.md
// §1). ur.io calls `AuthorizeHandler` to mint the code once the user approves.
//
// The api serves these handlers, and its route table for them is
// api/oauth_routes.go. oauth must not import router: model imports oauth, and
// router's tests import model.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// rfc 6749 section 5.2 error envelope.
type oauthError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

func writeJson(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	// discovery documents and token responses must never be cached by a shared
	// cache; the token response carries credentials
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func writeOauthError(w http.ResponseWriter, status int, code string, description string) {
	writeJson(w, status, &oauthError{
		Error:            code,
		ErrorDescription: description,
	})
}

// Maps a grant error to its rfc 6749 code. Descriptions are deliberately terse:
// the detail is logged, not returned, so an error cannot be used to probe
// which of several checks failed.
func writeGrantError(w http.ResponseWriter, err error) {
	glog.Infof("[oauth]grant error = %s\n", err)

	switch {
	case errors.Is(err, ErrInvalidRequest):
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request is malformed.")
	case errors.Is(err, ErrInvalidRedirect):
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The redirect_uri is not registered for this client.")
	case errors.Is(err, ErrCimdFetchLimited):
		w.Header().Set("Retry-After", cimdFetchRetryAfterSeconds())
		writeOauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many client lookups. Try again later.")
	case errors.Is(err, ErrUnknownClient), errors.Is(err, ErrInvalidClientMeta):
		writeOauthError(w, http.StatusBadRequest, "invalid_client", "The client could not be resolved.")
	case errors.Is(err, ErrPkceFailed), errors.Is(err, ErrInvalidCode),
		errors.Is(err, ErrInvalidRefreshToken), errors.Is(err, ErrInvalidGrant):
		writeOauthError(w, http.StatusBadRequest, "invalid_grant", "The grant is invalid or expired.")
	case errors.Is(err, ErrUnauthorizedUser):
		// a declared reason tells the user what to do; any other detail is logged
		description := ErrUnauthorizedUser.Error()
		for _, reason := range unauthorizedReasons {
			if errors.Is(err, reason) {
				description = reason.Error()
			}
		}
		writeOauthError(w, http.StatusForbidden, "access_denied", description)
	default:
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
	}
}

// The authorization server metadata, which doubles as the openid connect
// discovery document.
func ServerMetadataHandler(w http.ResponseWriter, r *http.Request) {
	writeJson(w, http.StatusOK, ServerMetadata())
}

func JwksHandler(w http.ResponseWriter, r *http.Request) {
	writeJson(w, http.StatusOK, Jwks())
}

// Exchanges a code or refresh token for tokens.
func TokenHandler(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The form could not be parsed.")
		return
	}

	grantType := r.PostFormValue("grant_type")
	// rfc 6749 5.2: a request that leaves out a required parameter is
	// invalid_request; unsupported_grant_type names a grant type this server
	// does not support
	if grantType == "" {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "grant_type is required.")
		return
	}

	// an agent key's confidential client (agent_client_credentials.go)
	if grantType == GrantTypeClientCredentials {
		AgentClientCredentialsHandler(w, r)
		return
	}

	// a public client is identified by client_id; a confidential one must
	// authenticate, by basic or by its secret in the body (client_auth.go).
	// A metadata document its client id names is fetched for this caller.
	callerAddress, _ := session.ResolveClientAddress(r)
	client, err := AuthenticateClient(withCimdFetchCaller(r.Context(), callerAddress), r)
	if err != nil {
		glog.Infof("[oauth]token client auth error = %s\n", err)
		writeClientAuthError(w, err, r.Header.Get("Authorization") != "")
		return
	}
	clientId := client.ClientId

	switch grantType {
	case "authorization_code":
		// the network an exact resend must come from to be answered with
		// the exchange's answer (code_replay.go); unknown on an error, which
		// answers no resend
		clientAddress, _ := session.ResolveClientAddress(r)
		response, err := ExchangeCode(r.Context(), &ExchangeCodeArgs{
			Code:                r.PostFormValue("code"),
			ClientId:            clientId,
			RedirectUri:         r.PostFormValue("redirect_uri"),
			CodeVerifier:        r.PostFormValue("code_verifier"),
			Resource:            r.PostFormValue("resource"),
			ClientAuthenticated: client.Confidential,
			ClientAddress:       clientAddress,
		})
		if err != nil {
			writeGrantError(w, err)
			return
		}
		writeJson(w, http.StatusOK, response)

	case "refresh_token":
		// the network an exact resend must come from to be answered with
		// the rotation's answer (refresh_replay.go); unknown on an error,
		// which answers no resend
		clientAddress, _ := session.ResolveClientAddress(r)
		response, err := Refresh(r.Context(), &RefreshArgs{
			RefreshToken:  r.PostFormValue("refresh_token"),
			ClientId:      clientId,
			Scopes:        ParseScope(r.PostFormValue("scope")),
			ClientAddress: clientAddress,
		})
		if err != nil {
			writeGrantError(w, err)
			return
		}
		writeJson(w, http.StatusOK, response)

	default:
		writeOauthError(w, http.StatusBadRequest, "unsupported_grant_type", "Supported: authorization_code, refresh_token, client_credentials.")
	}
}

// Dynamic client registration (rfc 7591). Deprecated by the mcp spec in favor
// of client id metadata documents, and supported for clients that predate it.
func RegisterHandler(w http.ResponseWriter, r *http.Request) {
	// this endpoint is openly writable, so it is metered per caller ip before
	// anything is parsed or stored
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	defer clientSession.Cancel()

	if !AllowRegistration(clientSession.Ctx, clientSession.ClientAddress) {
		w.Header().Set("Retry-After", registrationRetryAfterSeconds())
		writeOauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many registrations. Try again later.")
		return
	}

	var document clientMetadataDocument
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, cimdMaxBodyBytes)).Decode(&document); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_client_metadata", "The metadata could not be parsed.")
		return
	}

	client, secret, err := RegisterClient(clientSession.Ctx, &document)
	if err != nil {
		glog.Infof("[oauth]register error = %s\n", err)
		description := "The metadata was rejected."
		if errors.Is(err, ErrReservedClientName) {
			description = "The client_name is reserved for URnetwork's own applications. Register under your application's own name."
		}
		writeOauthError(w, http.StatusBadRequest, "invalid_client_metadata", description)
		return
	}

	tokenEndpointAuthMethod := TokenEndpointAuthNone
	if client.Confidential() {
		// echo what the client asked for; both are accepted at the token
		// endpoint either way
		tokenEndpointAuthMethod = document.TokenEndpointAuthMethod
	}

	response := map[string]any{
		"client_id":                  client.ClientId,
		"client_id_issued_at":        server.NowUtc().Unix(),
		"client_name":                client.ClientName,
		"application_type":           client.ApplicationType,
		"redirect_uris":              client.RedirectUris,
		"scope":                      FormatScope(client.Scopes),
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": tokenEndpointAuthMethod,
	}
	if secret != "" {
		// shown once: only its hash is kept
		response["client_secret"] = secret
		response["client_secret_expires_at"] = 0
	}
	// rfc 7591: the response must not be cached, as it can carry a secret
	w.Header().Set("Cache-Control", "no-store")
	writeJson(w, http.StatusCreated, response)
}

// Token revocation (rfc 7009). Answers 200 for any token: per the rfc, a
// client must not be able to distinguish an unknown token from a revoked one.
// A request without a token is invalid_request (rfc 7009 2.1 requires it).
func RevokeHandler(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The form could not be parsed.")
		return
	}
	token := r.PostFormValue("token")
	if token == "" {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "token is required.")
		return
	}

	// rfc 7009: a confidential client authenticates to revoke. A request
	// that names no client at all is still served, as before, since a public
	// client's revocation carries nothing to check.
	if r.PostFormValue("client_id") != "" || r.Header.Get("Authorization") != "" {
		callerAddress, _ := session.ResolveClientAddress(r)
		if _, err := AuthenticateClient(withCimdFetchCaller(r.Context(), callerAddress), r); err != nil {
			writeClientAuthError(w, err, r.Header.Get("Authorization") != "")
			return
		}
	}

	RevokeRefreshToken(r.Context(), token)

	w.WriteHeader(http.StatusOK)
}

// The openid connect userinfo endpoint. Authenticated by an access token
// carrying `openid`, whose audience is this issuer.
func UserinfoHandler(w http.ResponseWriter, r *http.Request) {
	accessToken := bearerToken(r)
	if accessToken == "" {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeOauthError(w, http.StatusUnauthorized, "invalid_token", "A bearer token is required.")
		return
	}

	// the caller presents the access token it already holds, whose audience is
	// the resource it was minted for rather than this issuer, so the audience
	// is deliberately not constrained here (see VerifyAccessTokenAnyResource)
	claims, err := VerifyAccessTokenAnyResource(accessToken)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeOauthError(w, http.StatusUnauthorized, "invalid_token", "The token is invalid or expired.")
		return
	}
	if !HasScope(ParseScope(claims.Scope), ScopeOpenid) {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="openid"`)
		writeOauthError(w, http.StatusForbidden, "insufficient_scope", "The openid scope is required.")
		return
	}

	writeJson(w, http.StatusOK, &UserInfo{
		Sub:         claims.Subject,
		NetworkId:   claims.NetworkId.String(),
		NetworkName: networkNameForNetwork(r.Context(), claims.NetworkId),
		Principal:   claims.Principal,
	})
}

const signInRequiredDescription = "Sign in to approve an application."

// The consent screen and the approval answer only a person signed in to the
// account, with the network token a sign-in holds. An API key authenticates as
// the network too, but it is a credential for programs, and an application it
// approved would keep its grant after the key is removed. A client token is
// refused at the router as well (api/route_authz.go).
func signedInUser(clientSession *session.ClientSession) bool {
	return !clientSession.ApiKeyAuthenticated &&
		!clientSession.UnsignedIdentity &&
		clientSession.ByJwt != nil &&
		clientSession.ByJwt.ClientId == nil
}

// What the consent page needs to render: who is asking, and for what.
type ConsentRequest struct {
	ClientId            string `json:"client_id"`
	RedirectUri         string `json:"redirect_uri"`
	ResponseType        string `json:"response_type"`
	Scope               string `json:"scope"`
	State               string `json:"state"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Resource            string `json:"resource"`
	Nonce               string `json:"nonce,omitempty"`
	Prompt              string `json:"prompt,omitempty"`
}

type ConsentResult struct {
	ClientName  string   `json:"client_name,omitempty"`
	ClientUri   string   `json:"client_uri,omitempty"`
	LogoUri     string   `json:"logo_uri,omitempty"`
	Scopes      []string `json:"scopes"`
	NetworkName string   `json:"network_name,omitempty"`
	// how the client was registered (ClientType*), whether URnetwork registered
	// it itself, and where approving sends the user: the host of an https
	// redirect, the loopback host of an app on this device, or an app's
	// private-use scheme (RedirectType*). A third-party client's client_uri
	// and logo_uri are given only on its redirect's site (client_trust.go).
	ClientType   string `json:"client_type,omitempty"`
	Verified     bool   `json:"verified"`
	RedirectHost string `json:"redirect_host,omitempty"`
	RedirectType string `json:"redirect_type,omitempty"`
	// the consent page echoes this as `iss` when the user declines: rfc 9207
	// requires the parameter on error responses too, and the page has no other
	// trustworthy source for it
	Issuer          string `json:"issuer"`
	ConsentRequired bool   `json:"consent_required"`
	Error           string `json:"error,omitempty"`
}

// Describes an authorization request to the consent page.
//
// The request is validated here, before anything is rendered, so a hostile
// request never reaches a screen that could be used to phish approval. An
// invalid request is reported to the USER rather than redirected: a redirect
// uri is only trustworthy once it has matched the registered set.
//
// The request is validated before the sign-in is checked, so the page shows a
// request that can never be approved (an unknown client, an unregistered
// redirect_uri, no S256 challenge) as its error and does not ask a signed out
// visitor to sign in first. A valid request without a sign-in is answered
// login_required, and nothing about the account is read until then.
func ConsentHandler(w http.ResponseWriter, r *http.Request) {
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	defer clientSession.Cancel()

	var consentRequest ConsentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}

	authorizationRequest := consentRequest.authorizationRequest()

	// a metadata document the client id names is fetched for this caller
	client, err := ValidateAuthorizationRequest(withCimdFetchCaller(clientSession.Ctx, clientSession.ClientAddress), authorizationRequest)
	if err != nil {
		writeGrantError(w, err)
		return
	}

	if err := clientSession.Auth(r); err != nil {
		writeSignInRequired(w, err)
		return
	}
	if !signedInUser(clientSession) {
		writeOauthError(w, http.StatusForbidden, "access_denied", signInRequiredDescription)
		return
	}

	scopes := FilterSupportedScopes(authorizationRequest.Scopes)

	// `prompt=consent` forces the screen even when the scopes are already
	// approved, per openid connect
	consentRequired := consentRequest.Prompt == "consent" ||
		!ConsentSatisfies(clientSession.Ctx, clientSession.ByJwt.UserId, client.ClientId, scopes)

	result := &ConsentResult{
		Scopes:          scopes,
		NetworkName:     clientSession.ByJwt.NetworkName,
		Issuer:          Issuer(),
		ConsentRequired: consentRequired,
	}
	result.describeClient(client, authorizationRequest.RedirectUri)
	writeJson(w, http.StatusOK, result)
}

// Answers a request to the consent page's routes that did not authenticate. An
// agent key is a credential, and no signed-in user: 403, as signedInUser's
// refusal of an API key is.
func writeSignInRequired(w http.ResponseWriter, err error) {
	if errors.Is(err, session.ErrAgentKeyRouteRefused) {
		writeOauthError(w, http.StatusForbidden, "access_denied", signInRequiredDescription)
		return
	}
	writeOauthError(w, http.StatusUnauthorized, "login_required", "Sign in to continue.")
}

type AuthorizeResult struct {
	// where the consent page should send the user agent
	RedirectUri string `json:"redirect_uri"`
}

// Mints an authorization code for an approved request and returns the redirect
// the consent page should follow.
//
// The caller must be an authenticated user session -- the ur.io consent page
// passes the signed-in user's jwt through. Consent is recorded here rather than
// when the screen is shown, so an abandoned screen grants nothing.
func AuthorizeHandler(w http.ResponseWriter, r *http.Request) {
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	defer clientSession.Cancel()

	if err := clientSession.Auth(r); err != nil {
		writeSignInRequired(w, err)
		return
	}
	if !signedInUser(clientSession) {
		writeOauthError(w, http.StatusForbidden, "access_denied", signInRequiredDescription)
		return
	}

	var consentRequest ConsentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}

	authorizationRequest := consentRequest.authorizationRequest()

	byJwt := clientSession.ByJwt
	// a metadata document the client id names is fetched for this caller
	code, err := Authorize(withCimdFetchCaller(clientSession.Ctx, clientSession.ClientAddress), authorizationRequest, &AuthorizingUser{
		UserId:      byJwt.UserId,
		NetworkId:   byJwt.NetworkId,
		NetworkName: byJwt.NetworkName,
		GuestMode:   byJwt.GuestMode,
		// the principal identifies the user; roles carry through from the
		// authorizing session, which for an ordinary login is empty
		Principal:      byJwt.Principal,
		Roles:          byJwt.Roles,
		AuthTime:       server.NowUtc(),
		CredentialTime: byJwt.CreateTime,
	})
	if err != nil {
		writeGrantError(w, err)
		return
	}

	redirectUri, err := authorizationRedirect(authorizationRequest.RedirectUri, code, authorizationRequest.State)
	if err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The redirect_uri could not be built.")
		return
	}

	writeJson(w, http.StatusOK, &AuthorizeResult{RedirectUri: redirectUri})
}

// Builds the redirect back to the client. `iss` is included per rfc 9207 so
// the client can detect a mix-up attack; the metadata advertises that we send
// it.
func authorizationRedirect(redirectUri string, code string, state string) (string, error) {
	redirectUrl, err := url.Parse(redirectUri)
	if err != nil {
		return "", err
	}

	query := redirectUrl.Query()
	query.Set("code", code)
	query.Set("iss", Issuer())
	if state != "" {
		query.Set("state", state)
	}
	redirectUrl.RawQuery = query.Encode()

	return redirectUrl.String(), nil
}

func (self *ConsentRequest) authorizationRequest() *AuthorizationRequest {
	responseType := self.ResponseType
	if responseType == "" {
		responseType = "code"
	}
	codeChallengeMethod := self.CodeChallengeMethod
	if codeChallengeMethod == "" && self.CodeChallenge != "" {
		codeChallengeMethod = PkceMethodS256
	}

	return &AuthorizationRequest{
		ClientId:            self.ClientId,
		RedirectUri:         self.RedirectUri,
		ResponseType:        responseType,
		Scopes:              ParseScope(self.Scope),
		State:               self.State,
		CodeChallenge:       self.CodeChallenge,
		CodeChallengeMethod: codeChallengeMethod,
		Resource:            self.Resource,
		Nonce:               self.Nonce,
	}
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	const prefix = "bearer "
	if len(prefix) < len(auth) && strings.ToLower(auth[:len(prefix)]) == prefix {
		return auth[len(prefix):]
	}
	return ""
}

// The window a rate limited caller must wait out, for the Retry-After header.
func registrationRetryAfterSeconds() string {
	return strconv.Itoa(int(rateLimitSettings.RegistrationBurstDuration / time.Second))
}
