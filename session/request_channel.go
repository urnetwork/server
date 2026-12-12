package session

import (
	"context"
	"net/http"
)

// How a request was made, as a notice to the account may say it (the security
// notices, model/security_notice_model.go). Every field is advisory: the client
// chooses its headers, so none of it is evidence for an access decision.
type RequestChannel struct {
	// the device type the client declared in X-UR-ClientInfo ("android",
	// "web", ...; "unknown" when it sent none)
	DeviceType string
	// the request's Origin header, which a browser sets on the website's
	// cross-origin calls and an app does not send
	BrowserOrigin string
	// an API key, not a signed token, authenticated the request
	ApiKey bool
	// the kind of credential that authenticated the request
	// (RequestCredential*), or "" when none did. Unlike the fields above, the
	// server decides it, from the verified credential
	Credential string
}

// The kinds of credential a request authenticates with, as a notice and an
// audit record name them.
const (
	// the network's sign-in token: a password, SSO, wallet, seed phrase or
	// auth code sign-in, with no client
	RequestCredentialSignIn = "sign_in"
	// the client token of one device of the network
	RequestCredentialDevice = "device"
	// an API key, which stands for the network
	RequestCredentialApiKey = "api_key"
	// an OAuth or MCP identity, which is not signed
	RequestCredentialOAuth = "oauth"
)

// The kind of credential that authenticated clientSession, or "".
func requestCredential(clientSession *ClientSession) string {
	switch {
	case clientSession.ApiKeyAuthenticated:
		return RequestCredentialApiKey
	case clientSession.ByJwt == nil:
		return ""
	case clientSession.UnsignedIdentity:
		return RequestCredentialOAuth
	case clientSession.ByJwt.ClientId != nil:
		return RequestCredentialDevice
	default:
		return RequestCredentialSignIn
	}
}

// The channel of the request whose session ctx belongs to, for work that runs
// under the session's context and has no session of its own (a model write).
// False under any other context. It never carries the client address.
func RequestChannelFromContext(ctx context.Context) (RequestChannel, bool) {
	clientSession, ok := ctx.Value(clientObservationContextKey{}).(*ClientSession)
	if !ok || clientSession == nil {
		return RequestChannel{}, false
	}
	channel := RequestChannel{
		DeviceType: clientSession.ClientInfo.DeviceType,
		ApiKey:     clientSession.ApiKeyAuthenticated,
		Credential: requestCredential(clientSession),
	}
	if origins := http.Header(clientSession.Header).Values("Origin"); len(origins) == 1 {
		channel.BrowserOrigin = origins[0]
	}
	return channel, true
}
