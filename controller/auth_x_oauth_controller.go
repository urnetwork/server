package controller

// Sign in with X for every app and ur.io, through the browser as for
// Microsoft (auth_microsoft_oauth_controller.go): no client carries the X
// client id. The app opens
//
//	<api>/auth/x/start?state=<state>&nonce=<nonce>
//
// and this server answers a redirect to X's authorize page with its own
// client (x.yml, session/x_jwt.go), the authorization code flow with PKCE
// (S256) and this server's callback as the redirect:
//
//	https://x.com/i/oauth2/authorize?response_type=code&client_id=<client id>
//	    &redirect_uri=<api>/auth/x/callback&scope=tweet.read%20users.read%20users.email
//	    &state=<state>~<nonce>&code_challenge=<challenge>&code_challenge_method=S256
//
// Nothing is stored. X round-trips only `state`, so the attempt's nonce rides
// in it after a "~" (outside the state's alphabet). The PKCE verifier is an
// HMAC of that X state under the client secret, so the callback derives it
// again: a code is redeemed only with the state its authorization began with,
// and only by this server.
//
// X sends the browser to the callback with `code` and `state` (the code lives
// 30 seconds). The callback exchanges the code at X's token endpoint (HTTP
// Basic with the client id and secret), reads the account (GET /2/users/me:
// its id, handle, display name and the email X confirmed), and hands back an
// identity token of the api's own (session.MintXSignInToken) to where the
// attempt returns:
//
//	<scheme>://oauth/x?state=<state>&id_token=<jwt>
//	<scheme>://oauth/x?state=<state>&error=<message>
//	<web return url>#state=<state>&id_token=<jwt>        (platform "web")
//
// The app checks `state` and the token's `nonce` (sdk oauth_x.go), then signs
// in or adds the sign-in with the token. An X account without a confirmed
// email does not sign in: the email is the account identity, as for every
// other provider, and an address the api made up would receive account mail.
// X's OAuth 2.0 user lookups are paid per request (pay-per-use credits), so
// each completed sign-in reads one user.
//
// Without x.yml's sign_in_oauth both endpoints answer the app with
// `error=not_configured`, and GET /auth/sign-in-methods leaves X out.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const xOAuthReturnPath = "oauth/x"

const xOAuthCallbackPath = "/auth/x/callback"

const xOAuthAuthorizeUrl = "https://x.com/i/oauth2/authorize"

// the user lookup needs tweet.read and users.read; users.email adds the
// confirmed email
const xOAuthScope = "tweet.read users.read users.email"

const xOAuthDefaultWebReturnUrl = "https://ur.io/auth/x/callback"

const xOAuthExchangeTimeout = 10 * time.Second

// X's state parameter is at most 500 characters: the attempt's state and
// nonce and the separator fit in it.
const (
	xOAuthMaxStateLength = 400
	xOAuthMaxNonceLength = 64
	xOAuthStateSeparator = "~"
)

// X's token and user endpoints; tests point them at fakes.
var (
	xOAuthTokenUrl = "https://api.x.com/2/oauth2/token"
	xOAuthUserUrl  = "https://api.x.com/2/users/me?user.fields=confirmed_email,username,name"
)

// xOAuthClientFunc yields the client from the vault; tests replace it.
var xOAuthClientFunc = func() (*session.XSignInClient, bool) {
	return session.XSignInClientFromVault()
}

// mints the api's identity token; tests replace the clock
var xOAuthNow = time.Now

func xOAuthValidState(state string) bool {
	return len(state) <= xOAuthMaxStateLength && microsoftOAuthTokenPattern.MatchString(state)
}

func xOAuthValidNonce(nonce string) bool {
	return microsoftOAuthMinNonceLength <= len(nonce) && len(nonce) <= xOAuthMaxNonceLength && microsoftOAuthTokenPattern.MatchString(nonce)
}

// The state X round-trips: the attempt's state and nonce.
func xOAuthProviderState(state string, nonce string) string {
	return state + xOAuthStateSeparator + nonce
}

// The attempt's state and nonce from the state X returned.
func xOAuthSplitProviderState(providerState string) (state string, nonce string, ok bool) {
	state, nonce, found := strings.Cut(providerState, xOAuthStateSeparator)
	if !found || !xOAuthValidState(state) || !xOAuthValidNonce(nonce) {
		return "", "", false
	}
	return state, nonce, true
}

// The PKCE verifier of an X state: 43 characters of the base64url alphabet.
func xOAuthCodeVerifier(client *session.XSignInClient, providerState string) string {
	mac := hmac.New(sha256.New, []byte(client.ClientSecret))
	mac.Write([]byte("urnetwork x pkce v1\n"))
	mac.Write([]byte(providerState))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// The S256 challenge of a verifier.
func xOAuthCodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Where an attempt's result goes: the app's scheme, or ur.io's callback page
// with the result in the fragment for the web platform.
func xOAuthReturnLocation(state string, values url.Values) string {
	if oauthPlatformForState(state) == microsoftOAuthWebPlatform {
		webReturnUrl := xOAuthDefaultWebReturnUrl
		if client, ok := xOAuthClientFunc(); ok && client.WebReturnUrl != "" {
			webReturnUrl = client.WebReturnUrl
		}
		return webReturnUrl + "#" + values.Encode()
	}
	return oauthSchemeForState(state) + "://" + xOAuthReturnPath + "?" + values.Encode()
}

// XOAuthStart is the raw handler for GET /auth/x/start.
func XOAuthStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	params := r.URL.Query()
	state := strings.TrimSpace(params.Get("state"))
	if !xOAuthValidState(state) {
		http.Error(w, "Missing or malformed state.", http.StatusBadRequest)
		return
	}
	nonce := strings.TrimSpace(params.Get("nonce"))
	answer := func(errorMessage string) {
		values := url.Values{}
		values.Set("state", state)
		values.Set("error", errorMessage)
		http.Redirect(w, r, xOAuthReturnLocation(state, values), http.StatusFound)
	}
	if !xOAuthValidNonce(nonce) {
		answer("invalid_request")
		return
	}
	client, ok := xOAuthClientFunc()
	if !ok {
		answer("not_configured")
		return
	}
	providerState := xOAuthProviderState(state, nonce)
	query := url.Values{}
	query.Set("response_type", "code")
	query.Set("client_id", client.ClientId)
	query.Set("redirect_uri", xOAuthRedirectUri(r, client))
	query.Set("scope", xOAuthScope)
	query.Set("state", providerState)
	query.Set("code_challenge", xOAuthCodeChallenge(xOAuthCodeVerifier(client, providerState)))
	query.Set("code_challenge_method", "S256")
	http.Redirect(w, r, xOAuthAuthorizeUrl+"?"+query.Encode(), http.StatusFound)
}

// XOAuthCallback is the raw handler for GET /auth/x/callback.
func XOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	params := r.URL.Query()
	providerState := strings.TrimSpace(params.Get("state"))
	if strings.HasPrefix(providerState, networkNameXStatePrefix) {
		// a claim on a network name comes back here too: X knows one callback
		networkNameXCallback(w, r, providerState)
		return
	}
	state, nonce, ok := xOAuthSplitProviderState(providerState)
	if !ok {
		http.Error(w, "Missing or malformed state.", http.StatusBadRequest)
		return
	}

	values := url.Values{}
	values.Set("state", state)
	if errorCode := strings.TrimSpace(params.Get("error")); errorCode != "" {
		// X's own error (access_denied when the person backs out), passed
		// through as the microsoft callback does
		values.Set("error", errorCode)
	} else if code := strings.TrimSpace(params.Get("code")); code == "" {
		values.Set("error", "X did not return an authorization code.")
	} else if client, ok := xOAuthClientFunc(); !ok {
		values.Set("error", "not_configured")
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), xOAuthExchangeTimeout)
		defer cancel()
		idToken, err := xOAuthSignIn(ctx, client, code, xOAuthRedirectUri(r, client), xOAuthCodeVerifier(client, providerState), nonce)
		if err != nil {
			values.Set("error", err.Error())
		} else {
			values.Set("id_token", idToken)
		}
	}
	http.Redirect(w, r, xOAuthReturnLocation(state, values), http.StatusFound)
}

// The callback url the code was issued for: the pinned one from the vault,
// else this request's own origin, as for microsoft.
func xOAuthRedirectUri(r *http.Request, client *session.XSignInClient) string {
	if client != nil && client.RedirectUri != "" {
		return client.RedirectUri
	}
	scheme := "https"
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		scheme = strings.ToLower(strings.Split(forwarded, ",")[0])
	} else if r.TLS == nil && (strings.HasPrefix(r.Host, "localhost") || strings.HasPrefix(r.Host, "127.")) {
		scheme = "http"
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	host = strings.TrimSpace(strings.Split(host, ",")[0])
	return scheme + "://" + host + xOAuthCallbackPath
}

// The message an X account without a confirmed email gets.
const xOAuthNoEmailMessage = "Your X account has no confirmed email address. Add one in X's settings and try again, or sign in another way."

// xOAuthSignIn redeems the code, reads the account and mints the api's
// identity token. The error is what the app shows, so it names the failure
// without the client secret, the code or the access token.
func xOAuthSignIn(ctx context.Context, client *session.XSignInClient, code string, redirectUri string, codeVerifier string, nonce string) (string, error) {
	accessToken, err := xOAuthExchangeCode(ctx, client, code, redirectUri, codeVerifier)
	if err != nil {
		return "", err
	}
	user, err := xOAuthReadUser(ctx, accessToken)
	if err != nil {
		return "", err
	}
	if user.ConfirmedEmail == "" {
		return "", errors.New(xOAuthNoEmailMessage)
	}
	idToken, err := session.MintXSignInToken(session.XSignInClaims{
		UserId:   user.Id,
		Username: user.Username,
		Name:     user.Name,
		Email:    user.ConfirmedEmail,
		Nonce:    nonce,
	}, xOAuthNow())
	if err != nil {
		return "", errors.New("The X sign-in could not be completed.")
	}
	return idToken, nil
}

func xOAuthExchangeCode(ctx context.Context, client *session.XSignInClient, code string, redirectUri string, codeVerifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectUri)
	form.Set("code_verifier", codeVerifier)

	type tokenResponse struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	response, err := server.HttpPostForm(
		ctx,
		xOAuthTokenUrl,
		form,
		func(header http.Header) {
			// a confidential client authenticates with http basic
			header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(client.ClientId)+":"+url.QueryEscape(client.ClientSecret))))
		},
		func(httpResponse *http.Response, body []byte) (*tokenResponse, error) {
			parsed := &tokenResponse{}
			// X answers a 400 with a json error for a used or expired code;
			// its error_description is not passed on
			if jsonErr := json.Unmarshal(body, parsed); jsonErr != nil && httpResponse.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("X's token endpoint answered %d.", httpResponse.StatusCode)
			} else if jsonErr != nil {
				return nil, errors.New("X's token endpoint answered with an unreadable body.")
			}
			if parsed.Error != "" {
				return nil, fmt.Errorf("X rejected the sign-in: %s.", parsed.Error)
			}
			if httpResponse.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("X's token endpoint answered %d.", httpResponse.StatusCode)
			}
			return parsed, nil
		},
	)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", errors.New("X's token endpoint did not answer in time.")
		}
		return "", err
	}
	if response.AccessToken == "" {
		return "", errors.New("X did not return an access token.")
	}
	return response.AccessToken, nil
}

// The fields of GET /2/users/me the sign-in reads.
type xOAuthUser struct {
	Id             string `json:"id"`
	Name           string `json:"name"`
	Username       string `json:"username"`
	ConfirmedEmail string `json:"confirmed_email"`
}

func xOAuthReadUser(ctx context.Context, accessToken string) (*xOAuthUser, error) {
	type userResponse struct {
		Data *xOAuthUser `json:"data"`
	}
	response, err := server.HttpGet(
		ctx,
		xOAuthUserUrl,
		func(header http.Header) {
			header.Set("Authorization", "Bearer "+accessToken)
		},
		func(httpResponse *http.Response, body []byte) (*userResponse, error) {
			if httpResponse.StatusCode != http.StatusOK {
				// 402 or 429: the api's X credits or rate are exhausted
				return nil, fmt.Errorf("X's account lookup answered %d.", httpResponse.StatusCode)
			}
			parsed := &userResponse{}
			if err := json.Unmarshal(body, parsed); err != nil {
				return nil, errors.New("X's account lookup answered with an unreadable body.")
			}
			return parsed, nil
		},
	)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("X's account lookup did not answer in time.")
		}
		return nil, err
	}
	if response.Data == nil || strings.TrimSpace(response.Data.Id) == "" {
		return nil, errors.New("X did not return the account.")
	}
	user := response.Data
	user.Id = strings.TrimSpace(user.Id)
	user.Username = strings.TrimPrefix(strings.TrimSpace(user.Username), "@")
	user.Name = strings.TrimSpace(user.Name)
	user.ConfirmedEmail = strings.TrimSpace(user.ConfirmedEmail)
	return user, nil
}

// Whether the api completes an X sign-in: x.yml has its client.
func XSignInConfigured() bool {
	_, ok := xOAuthClientFunc()
	return ok
}
