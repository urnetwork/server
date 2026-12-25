package controller

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// Sign in with Apple for the apps that have no native Apple flow (android,
// windows, linux) and for ur.io, whose /app runs no script of Apple's. Apple
// has no SDK for those platforms, so the app opens
// Apple's authorize page in the system browser (a Custom Tab on android):
//
//	https://appleid.apple.com/auth/authorize?client_id=<services id>
//	    &redirect_uri=<api>/auth/apple/callback&response_type=code%20id_token
//	    &response_mode=form_post&scope=name%20email&state=<state>&nonce=<nonce>
//
// Apple POSTs the result to `redirect_uri` as a form, and this endpoint hands
// it straight back to the app through the app's own scheme:
//
//	<scheme>://oauth/apple?state=<state>&id_token=<jwt>&code=<code>&user=<json>
//	<scheme>://oauth/apple?state=<state>&error=<message>
//	https://ur.io/auth/apple/callback#state=<state>&id_token=<jwt>    (platform "web")
//	https://ur.io/auth/apple/callback#state=<state>&error=<message>   (platform "web")
//
// Nothing is stored or verified here beyond the shape: the app checks that
// `state` is the attempt it started and that the identity token carries the
// nonce it minted, then signs in with the token through /auth/login, which
// verifies the signature and the audience (the Apple Services ID).
//
// `state` is opaque to Apple and to this endpoint, except for one optional
// claim: when it is the base64url encoding of a JSON object with a `platform`
// key, that key picks the redirect scheme (oauthSchemeForState, shared with
// the Google callback). Without it the android scheme is used.
//
//	android (default)           ur://oauth/apple
//	windows, linux, macos, ios  urnetwork://oauth/apple
//	web                         https://ur.io/auth/apple/callback
//
// ur.io's page gets the result in the fragment, which never reaches a server,
// and only what it signs in with: the identity token, not the code and not the
// name. The page's address is fixed here, so a state cannot name another one.

const appleOAuthCallbackMaxBodyBytes = 64 * 1024

const appleOAuthReturnPath = "oauth/apple"

// the state claim of an attempt that returns to ur.io's callback page, and
// that page
const appleOAuthWebPlatform = "web"

const appleOAuthWebReturnUrl = "https://ur.io/auth/apple/callback"

// oauthSchemes is the app redirect scheme per platform claim, for every
// provider callback that hands a browser flow back to an app.
var oauthSchemes = map[string]string{
	"android": "ur",
	"windows": "urnetwork",
	"linux":   "urnetwork",
	// the macOS direct-download build (com.bringyour.urnetwork), which has
	// no native Google or Apple flow and signs in through the browser like
	// the other desktops
	"macos": "urnetwork",
	// the iOS app, which signs in with Microsoft through an authentication
	// session on its registered urnetwork scheme
	"ios": "urnetwork",
}

const oauthDefaultScheme = "ur"

// AppleOAuthCallback is the raw handler for POST and GET /auth/apple/callback.
func AppleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	var params url.Values
	switch r.Method {
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, appleOAuthCallbackMaxBodyBytes)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request.", http.StatusBadRequest)
			return
		}
		params = r.PostForm
	case http.MethodGet:
		params = r.URL.Query()
	default:
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}

	location, ok := AppleOAuthReturnLocation(params)
	if !ok {
		http.Error(w, "Missing state.", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, location, http.StatusFound)
}

// AppleOAuthReturnLocation builds the redirect to the app, or to ur.io's
// callback page, for Apple's callback parameters. False when there is no state to hand back.
func AppleOAuthReturnLocation(params url.Values) (string, bool) {
	state := strings.TrimSpace(params.Get("state"))
	if state == "" {
		return "", false
	}
	web := oauthPlatformForState(state) == appleOAuthWebPlatform

	values := url.Values{}
	values.Set("state", state)
	if errorMessage := strings.TrimSpace(params.Get("error")); errorMessage != "" {
		values.Set("error", errorMessage)
	} else {
		if idToken := strings.TrimSpace(params.Get("id_token")); idToken != "" {
			values.Set("id_token", idToken)
		}
		if code := strings.TrimSpace(params.Get("code")); code != "" && !web {
			values.Set("code", code)
		}
		// the name and email Apple sends on the first authorization only
		if user := strings.TrimSpace(params.Get("user")); user != "" && !web {
			values.Set("user", user)
		}
		if !values.Has("id_token") {
			values.Set("error", "Apple did not return an identity token.")
		}
	}
	if web {
		return appleOAuthWebReturnUrl + "#" + values.Encode(), true
	}
	return oauthSchemeForState(state) + "://" + appleOAuthReturnPath + "?" + values.Encode(), true
}

// oauthSchemeForState reads the optional `platform` claim of an attempt's
// state and picks the app scheme to redirect to.
func oauthSchemeForState(state string) string {
	platform := oauthPlatformForState(state)
	if scheme, ok := oauthSchemes[platform]; ok {
		return scheme
	}
	return oauthDefaultScheme
}

// oauthPlatformForState decodes the state as base64url (any padding or
// alphabet) JSON and returns its lower-cased `platform` claim, "" when the
// state is opaque.
func oauthPlatformForState(state string) string {
	var payload []byte
	for _, encoding := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		decoded, err := encoding.DecodeString(state)
		if err == nil {
			payload = decoded
			break
		}
	}
	if payload == nil {
		return ""
	}
	var claims struct {
		Platform string `json:"platform"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(claims.Platform))
}
