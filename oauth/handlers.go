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
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of the authorization server's handlers.
type OauthHandlerSettings struct {
	// The longest body the consent page's calls send: 64 KiB, past an
	// authorization request with its authorization_details and a receipt.
	ConsentRequestMaxByteCount int64
}

// The defaults, a fresh value each call.
func DefaultOauthHandlerSettings() *OauthHandlerSettings {
	return &OauthHandlerSettings{
		ConsentRequestMaxByteCount: 64 * 1024,
	}
}

// The error codes of an edge login's refusals that the consent page names
// (owner decisions 811, 812, 1145): the visitor is not on an invited endpoint's
// list, a visitors-pay required endpoint's condition of entry was not accepted,
// no charge grant can be issued now, and the visitor's team doesn't pay at other
// networks' sites.
const (
	edgeNotInvitedError              = "not_invited"
	edgeAcceptChargeRequiredError    = "accept_charge_required"
	edgeAcceptChargeUnavailableError = "accept_charge_unavailable"
	edgeTeamChargesOffError          = "team_charges_off"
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
	case errors.Is(err, ErrExchangeUnavailable), errors.Is(err, session.ErrAuthUnavailable):
		writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Please try again.")
	case errors.Is(err, ErrCimdFetchLimited):
		w.Header().Set("Retry-After", cimdFetchRetryAfterSeconds())
		writeOauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many client lookups. Try again later.")
	case errors.Is(err, ErrUnknownClient), errors.Is(err, ErrInvalidClientMeta):
		writeOauthError(w, http.StatusBadRequest, "invalid_client", "The client could not be resolved.")
	case errors.Is(err, ErrPkceFailed), errors.Is(err, ErrInvalidCode),
		errors.Is(err, ErrInvalidRefreshToken), errors.Is(err, ErrInvalidGrant):
		writeOauthError(w, http.StatusBadRequest, "invalid_grant", "The grant is invalid or expired.")
	case errors.Is(err, ErrUrcliReauthenticationRequired):
		writeOauthError(w, http.StatusUnauthorized, "login_required", "Sign in again to approve this command.")
	case errors.Is(err, ErrConsentRequired):
		writeOauthError(w, http.StatusForbidden, "consent_required", "No consent showed this command and its code.")
	case errors.Is(err, ErrInvalidDpopProof):
		writeOauthError(w, http.StatusBadRequest, "invalid_dpop_proof", "The DPoP proof is invalid.")
	case errors.Is(err, ErrInvalidClient):
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		writeOauthError(w, http.StatusUnauthorized, "invalid_client", "The client could not be authenticated.")
	case errors.Is(err, ErrInvalidScope):
		writeOauthError(w, http.StatusBadRequest, "invalid_scope", "The scope is not granted.")
	case errors.Is(err, ErrAuthorizationPending):
		writeOauthError(w, http.StatusBadRequest, "authorization_pending", "The authorization is pending.")
	case errors.Is(err, ErrSlowDown):
		writeOauthError(w, http.StatusBadRequest, "slow_down", "Poll more slowly.")
	case errors.Is(err, ErrAccessDenied):
		writeOauthError(w, http.StatusBadRequest, "access_denied", "The authorization was denied.")
	case errors.Is(err, ErrExpiredToken):
		writeOauthError(w, http.StatusBadRequest, "expired_token", "The device code expired.")
	case errors.Is(err, ErrDeviceGrantUnavailable):
		writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "The device grant is not available.")
	// an edge login's refusals the consent page names (edge_sign_in.go,
	// charge_grant.go)
	case errors.Is(err, ErrEdgeAcceptChargeUnavailable):
		writeOauthError(w, http.StatusServiceUnavailable, edgeAcceptChargeUnavailableError, "Paying for your own data is not available right now.")
	case errors.Is(err, ErrEdgeVisitorNotInvited):
		writeOauthError(w, http.StatusForbidden, edgeNotInvitedError, "Your account is not invited to this site.")
	case errors.Is(err, ErrEdgeAcceptChargeRequired):
		writeOauthError(w, http.StatusForbidden, edgeAcceptChargeRequiredError, "This site asks you to pay for your own data to enter.")
	case errors.Is(err, ErrEdgeTeamChargesOff):
		writeOauthError(w, http.StatusForbidden, edgeTeamChargesOffError, "Your team doesn't pay for data on other people's sites.")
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

// Exchanges a code or refresh token for tokens, or a sidecar's client token for
// a service token. The token exchange names no client_id, so the grant type is
// read first.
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
	if grantType == ExchangeGrantType {
		ExchangeHandler(w, r)
		return
	}
	if grantType == ClientCredentialsGrantType {
		// a network OAuth client's credentials, in the form or HTTP Basic
		// (client_credentials.go), or an agent key's confidential client
		// (agent_client_credentials.go), which answers every other client id
		clientId, clientSecret, basic := r.BasicAuth()
		if !basic {
			clientId, clientSecret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
		}
		if !strings.HasPrefix(clientId, model.NetworkOauthClientIdPrefix) {
			AgentClientCredentialsHandler(w, r)
			return
		}
		response, err := ExchangeClientCredentials(r.Context(), &ClientCredentialsArgs{
			ClientId:     clientId,
			ClientSecret: clientSecret,
			Scopes:       ParseScope(r.PostFormValue("scope")),
			Resource:     r.PostFormValue("resource"),
		})
		if err != nil {
			writeGrantError(w, err)
			return
		}
		writeJson(w, http.StatusOK, response)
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
		exchangeCodeArgs := &ExchangeCodeArgs{
			Code:                r.PostFormValue("code"),
			ClientId:            clientId,
			RedirectUri:         r.PostFormValue("redirect_uri"),
			CodeVerifier:        r.PostFormValue("code_verifier"),
			Resource:            r.PostFormValue("resource"),
			ClientAuthenticated: client.Confidential,
			ClientAddress:       clientAddress,
		}
		// an edge origin's code redeems for its ID token, and its charge grant if
		// it carries one (edge_login.go)
		if _, isOrigin := edgeOriginHost(clientId); isOrigin {
			if _, isEdge, err := resolveEdgeOrigin(r.Context(), clientId); isEdge || err != nil {
				var edgeResponse *EdgeTokenResponse
				if err == nil {
					edgeResponse, err = ExchangeEdgeCode(r.Context(), exchangeCodeArgs)
				}
				if err != nil {
					writeGrantError(w, err)
					return
				}
				writeJson(w, http.StatusOK, edgeResponse)
				return
			}
		}
		var response *TokenResponse
		var err error
		if clientId == UrcliClientId {
			// ur-cli's admin token, bound to the DPoP key its request named
			response, err = ExchangeUrcliCode(r.Context(), exchangeCodeArgs, r.Header.Values(session.DpopHeader))
		} else {
			response, err = ExchangeCode(r.Context(), exchangeCodeArgs)
		}
		if err != nil {
			writeGrantError(w, err)
			return
		}
		writeJson(w, http.StatusOK, response)

	case DeviceCodeGrantType:
		// ur-cli's device code poll, with a proof by the key its authorization
		// named (device_grant.go)
		response, err := ExchangeDeviceCode(r.Context(), &ExchangeDeviceCodeArgs{
			ClientId:   clientId,
			DeviceCode: r.PostFormValue("device_code"),
			Resource:   r.PostFormValue("resource"),
		}, r.Header.Values(session.DpopHeader))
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
		writeOauthError(w, http.StatusBadRequest, "unsupported_grant_type", "Supported: authorization_code, refresh_token, "+ClientCredentialsGrantType+", "+DeviceCodeGrantType+", "+ExchangeGrantType+".")
	}
}

// The token exchange (exchange.go), from a parsed form and the request's DPoP
// headers.
func ExchangeHandler(w http.ResponseWriter, r *http.Request) {
	result, err := Exchange(r.Context(), &ExchangeArgs{
		SubjectToken:     r.PostFormValue("subject_token"),
		SubjectTokenType: r.PostFormValue("subject_token_type"),
		Resources:        r.PostForm["resource"],
		Scope:            r.PostFormValue("scope"),
		Proofs:           r.Header.Values(session.DpopHeader),
	})
	if err != nil {
		writeExchangeError(w, err)
		return
	}
	writeJson(w, http.StatusOK, result)
}

// Maps an exchange error to its code. Descriptions are terse and fixed: the
// detail goes to the service log, never a token, as the errors name none.
func writeExchangeError(w http.ResponseWriter, err error) {
	exchangeLogf("[oauth][exchange]refused: %s\n", err)

	switch {
	case errors.Is(err, ErrInvalidRequest):
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request is malformed.")
	case errors.Is(err, ErrInvalidTarget):
		writeOauthError(w, http.StatusBadRequest, "invalid_target", "The resource is not a service this server issues tokens for.")
	case errors.Is(err, ErrInvalidScope):
		writeOauthError(w, http.StatusBadRequest, "invalid_scope", "The scope is not granted.")
	case errors.Is(err, ErrInvalidDpopProof):
		writeOauthError(w, http.StatusBadRequest, "invalid_dpop_proof", "The DPoP proof is invalid.")
	case errors.Is(err, ErrInvalidGrant):
		writeOauthError(w, http.StatusBadRequest, "invalid_grant", "The grant is invalid or expired.")
	case errors.Is(err, ErrRestoreRequired):
		writeOauthError(w, http.StatusBadRequest, "restore_required", "The network is being restored. Try again later.")
	case errors.Is(err, ErrExchangeUnavailable):
		writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Please try again.")
	default:
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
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
	if err := CheckApplicationStands(r.Context(), claims); errors.Is(err, ErrApplicationUnread) {
		writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Please try again.")
		return
	} else if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeOauthError(w, http.StatusUnauthorized, "invalid_token", "The application was disconnected.")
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
	// ur-cli's alone (urcli.go): its DPoP key's thumbprint, its one command
	// with the consent code, and on approval the receipt /oauth/consent gave
	DpopJkt              string `json:"dpop_jkt,omitempty"`
	AuthorizationDetails string `json:"authorization_details,omitempty"`
	ConsentReceipt       string `json:"consent_receipt,omitempty"`
	// an edge login's alone (edge_sign_in.go): an invited endpoint's invite
	// hashes, the authorization request's ur_invite values as its front sent
	// them, which the page passes through unchanged
	UrInvites []string `json:"ur_invite,omitempty"`
	// an edge login's alone (edge_login.go's community row): the visitors-pay
	// mode the authorization request's ur_visitor_pays states, ask or required,
	// as its front sent it, which the page passes through unchanged; read only
	// for a local network's endpoint, which no grant answers (QD-1712)
	UrVisitorPays string `json:"ur_visitor_pays,omitempty"`
	// an edge login's alone (edge_login.go's program shares row): the audience
	// the authorization request's ur_audience asks, members or accounts, as its
	// front sent it, which the page passes through unchanged; read only for a
	// program share host, where it narrows and never widens
	UrAudience string `json:"ur_audience,omitempty"`
	// an edge login's alone, on approval: the visitor's answer to "pay for
	// your own data", true to accept and false to decline, absent to keep
	// what the visitor's remembered sign-in consented to; refused where the
	// endpoint's visitor_pays is off
	AcceptCharge *bool `json:"accept_charge,omitempty"`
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
	// ur-cli's one command and the code to show beside it, with the receipt the
	// page returns on approval
	AdminCommand *UrcliConsent `json:"admin_command,omitempty"`
	// ur-cli's request on a sign-in older than UrcliSettings.MaxAuthAge: the
	// page signs the person in again before it shows the command
	ReauthenticationRequired bool `json:"reauthentication_required,omitempty"`
	// an edge login's alone (DESIGN-UI.md's consent screen): whom the
	// endpoint signs in, members, accounts or invited; its visitor_pays, ask
	// or required, absent when off, where the page asks accept_charge, a
	// checkbox under ask and a condition of entry under required; and the
	// endpoint's name, its host as the visitor's browser shows it, with its
	// network's name. NetworkName is the network the site learns: the
	// visitor's own under accounts and invited.
	EdgeAudience string `json:"edge_audience,omitempty"`
	VisitorPays  string `json:"visitor_pays,omitempty"`
	// visitor_pays is ask and no charge grant can be issued now: the page says
	// so in place of the checkbox, and the visitor signs in without it
	AcceptChargeUnavailable bool `json:"accept_charge_unavailable,omitempty"`
	// the visitor's network is a team that doesn't pay at other networks' sites
	// (owner decision 1145). Under visitor_pays ask the page says so in place of
	// the checkbox and the site pays; under required the visitor can't enter
	TeamChargesOff      bool   `json:"team_charges_off,omitempty"`
	EndpointName        string `json:"endpoint_name,omitempty"`
	EndpointNetworkName string `json:"endpoint_network_name,omitempty"`
	// when that network's name was another network's until, in unix
	// milliseconds, for the 90 days after (sidecar DESIGN-NAMES.md S10)
	NameChangedMs int64 `json:"name_changed_ms,omitempty"`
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, DefaultOauthHandlerSettings().ConsentRequestMaxByteCount)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}

	authorizationRequest := consentRequest.authorizationRequest()

	if origin, edge, err := resolveEdgeOrigin(clientSession.Ctx, authorizationRequest.ClientId); edge || err != nil {
		if err != nil {
			writeGrantError(w, err)
			return
		}
		if !requireSignedInUser(w, r, clientSession) {
			return
		}
		// asked only where the endpoint's audience or its visitor_pays calls
		// for it, and then only as far as no remembered sign-in covers it
		// (edge_sign_in.go)
		result, err := describeEdgeConsent(clientSession.Ctx, origin, authorizationRequest, edgeAuthorizingUser(clientSession), consentRequest.Prompt)
		if err != nil {
			writeGrantError(w, err)
			return
		}
		writeJson(w, http.StatusOK, result)
		return
	}
	// a metadata document the client id names is fetched for this caller
	client, err := ValidateAuthorizationRequest(withCimdFetchCaller(clientSession.Ctx, clientSession.ClientAddress), authorizationRequest)
	if err != nil {
		writeGrantError(w, err)
		return
	}

	if !requireSignedInUser(w, r, clientSession) {
		return
	}

	if client.ClientId == UrcliClientId {
		// never remembered: every command shows, with its code, on a fresh
		// sign-in
		result := &ConsentResult{
			ClientName:      client.ClientName,
			Scopes:          authorizationRequest.Scopes,
			NetworkName:     clientSession.ByJwt.NetworkName,
			Issuer:          Issuer(),
			ConsentRequired: true,
		}
		adminCommand, err := DescribeUrcliConsent(authorizationRequest, clientSession.ByJwt.UserId, clientSession.ByJwt.CreateTime, server.NowUtc())
		switch {
		case errors.Is(err, ErrUrcliReauthenticationRequired):
			result.ReauthenticationRequired = true
		case err != nil:
			writeGrantError(w, err)
			return
		default:
			result.AdminCommand = adminCommand
		}
		writeJson(w, http.StatusOK, result)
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

// Signs the consent page's request in, or answers it with the sign-in's refusal
// and returns false.
func requireSignedInUser(w http.ResponseWriter, r *http.Request, clientSession *session.ClientSession) bool {
	if err := clientSession.Auth(r); err != nil {
		writeSignInRequired(w, err)
		return false
	}
	if !signedInUser(clientSession) {
		writeOauthError(w, http.StatusForbidden, "access_denied", signInRequiredDescription)
		return false
	}
	return true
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, DefaultOauthHandlerSettings().ConsentRequestMaxByteCount)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}

	authorizationRequest := consentRequest.authorizationRequest()

	if refuseLimitedSignInApproval(w, clientSession, authorizationRequest) {
		return
	}

	byJwt := clientSession.ByJwt
	var code string
	if authorizationRequest.ClientId == UrcliClientId {
		// ur-cli: the sign-in's own time, which must be fresh, and the receipt of
		// the consent that showed this command and its code
		teamIdp, idpErr := byJwt.AuthenticatedWithTeamIdp(clientSession.Ctx)
		if idpErr != nil {
			writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Please try again.")
			return
		}
		code, err = authorizeUrcli(clientSession.Ctx, authorizationRequest, &AuthorizingUser{
			UserId:         byJwt.UserId,
			NetworkId:      byJwt.NetworkId,
			NetworkName:    byJwt.NetworkName,
			GuestMode:      byJwt.GuestMode,
			Principal:      byJwt.Principal,
			Roles:          byJwt.Roles,
			AuthTime:       byJwt.CreateTime,
			CredentialTime: byJwt.CreateTime,
			TeamIdp:        teamIdp,
		}, consentRequest.ConsentReceipt)
	} else if origin, edge, resolveErr := resolveEdgeOrigin(clientSession.Ctx, authorizationRequest.ClientId); edge || resolveErr != nil {
		if resolveErr != nil {
			writeGrantError(w, resolveErr)
			return
		}
		code, err = authorizeEdgeVisitor(clientSession.Ctx, origin, authorizationRequest, edgeAuthorizingUser(clientSession))
	} else {
		// a metadata document the client id names is fetched for this caller
		code, err = authorizeRegisteredClient(withCimdFetchCaller(clientSession.Ctx, clientSession.ClientAddress), authorizationRequest, &AuthorizingUser{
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
	}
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

// Only an authenticated person's own network credential can present the visitor's identity:
// a client's credential, an API key's and an unsigned identity mint no edge login (I-6), so
// the visitor's sign-in holds no client and its token names none (ClientId stays nil).
func edgeAuthorizingUser(s *session.ClientSession) *AuthorizingUser {
	if s.ByJwt == nil || s.ByJwt.ClientId != nil || s.ByJwt.ApiKeyId != nil || s.ApiKeyAuthenticated || s.UnsignedIdentity {
		return nil
	}
	// the visitor's address, invalid where the session holds none: no charge
	// grant can then be issued
	clientAddr, _, err := s.ParseClientIpPort()
	if err != nil {
		clientAddr = netip.Addr{}
	}
	return &AuthorizingUser{
		UserId:         s.ByJwt.UserId,
		NetworkId:      s.ByJwt.NetworkId,
		GuestMode:      s.ByJwt.GuestMode,
		AuthTime:       s.ByJwt.CreateTime,
		CredentialTime: s.ByJwt.CreateTime,
		ClientAddr:     clientAddr,
		edgeCredential: s.ByJwt,
	}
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
		ClientId:             self.ClientId,
		RedirectUri:          self.RedirectUri,
		ResponseType:         responseType,
		Scopes:               ParseScope(self.Scope),
		State:                self.State,
		CodeChallenge:        self.CodeChallenge,
		CodeChallengeMethod:  codeChallengeMethod,
		Resource:             self.Resource,
		Nonce:                self.Nonce,
		DpopJkt:              self.DpopJkt,
		AuthorizationDetails: self.AuthorizationDetails,
		UrInvites:            self.UrInvites,
		UrVisitorPays:        self.UrVisitorPays,
		UrAudience:           self.UrAudience,
		AcceptCharge:         self.AcceptCharge,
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

// RFC 8628 §3.1's device authorization request, ur-cli's alone (device_grant.go).
func DeviceAuthorizationHandler(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The form could not be parsed.")
		return
	}
	response, err := AuthorizeDevice(r.Context(), &DeviceAuthorizationArgs{
		ClientId:             r.PostFormValue("client_id"),
		Scopes:               ParseScope(r.PostFormValue("scope")),
		Resource:             r.PostFormValue("resource"),
		DpopJkt:              r.PostFormValue("dpop_jkt"),
		AuthorizationDetails: r.PostFormValue("authorization_details"),
	})
	if err != nil {
		writeGrantError(w, err)
		return
	}
	writeJson(w, http.StatusOK, response)
}

// What the consent page sends for a device authorization: the user code the
// person typed, and on approval the receipt /oauth/device_consent gave.
type DeviceConsentRequest struct {
	UserCode       string `json:"user_code"`
	ConsentReceipt string `json:"consent_receipt,omitempty"`
	// /oauth/device_approve's answer: true approves, false denies
	Approve bool `json:"approve,omitempty"`
}

// The consent page's description of a device authorization: the command and
// the code to show beside it, with the receipt; or a fresh sign-in owed.
type DeviceConsentResult struct {
	ClientName               string        `json:"client_name,omitempty"`
	NetworkName              string        `json:"network_name,omitempty"`
	AdminCommand             *UrcliConsent `json:"admin_command,omitempty"`
	ReauthenticationRequired bool          `json:"reauthentication_required,omitempty"`
}

// POST /oauth/device_consent: describes a device authorization to the signed-in
// consent page, never remembered (device_grant.go).
func DeviceConsentHandler(w http.ResponseWriter, r *http.Request) {
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	defer clientSession.Cancel()
	if !requireSignedInUser(w, r, clientSession) {
		return
	}
	var consentRequest DeviceConsentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, DefaultOauthHandlerSettings().ConsentRequestMaxByteCount)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}
	result := &DeviceConsentResult{ClientName: urcliClient().ClientName, NetworkName: clientSession.ByJwt.NetworkName}
	adminCommand, err := DescribeDeviceConsent(clientSession.Ctx, consentRequest.UserCode, clientSession.ByJwt.UserId, clientSession.ByJwt.CreateTime)
	switch {
	case errors.Is(err, ErrUrcliReauthenticationRequired):
		result.ReauthenticationRequired = true
	case err != nil:
		writeGrantError(w, err)
		return
	default:
		result.AdminCommand = adminCommand
	}
	writeJson(w, http.StatusOK, result)
}

// POST /oauth/device_approve: the signed-in person's answer to a device
// authorization, approval only with its consent receipt (device_grant.go).
func DeviceApproveHandler(w http.ResponseWriter, r *http.Request) {
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	defer clientSession.Cancel()
	if !requireSignedInUser(w, r, clientSession) {
		return
	}
	var consentRequest DeviceConsentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, DefaultOauthHandlerSettings().ConsentRequestMaxByteCount)).Decode(&consentRequest); err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_request", "The request could not be parsed.")
		return
	}
	byJwt := clientSession.ByJwt
	teamIdp, err := byJwt.AuthenticatedWithTeamIdp(clientSession.Ctx)
	if err != nil {
		writeOauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Please try again.")
		return
	}
	if err := DecideDevice(clientSession.Ctx, consentRequest.UserCode, consentRequest.Approve, consentRequest.ConsentReceipt, &AuthorizingUser{
		UserId:      byJwt.UserId,
		NetworkId:   byJwt.NetworkId,
		NetworkName: byJwt.NetworkName,
		GuestMode:   byJwt.GuestMode,
		Principal:   byJwt.Principal,
		Roles:       byJwt.Roles,
		AuthTime:    byJwt.CreateTime,
		TeamIdp:     teamIdp,
	}); err != nil {
		writeGrantError(w, err)
		return
	}
	writeJson(w, http.StatusOK, map[string]bool{"approved": consentRequest.Approve})
}
