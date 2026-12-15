package oauth

// Client authentication at the token and revocation endpoints (rfc 6749
// section 2.3, oauth 2.1 section 2.4).
//
// Two kinds of client:
//   - public (token_endpoint_auth_method none): mcp clients, native and
//     browser apps. They hold no secret, so pkce is what binds a code to the
//     client that started the flow, and it is required.
//   - confidential (client_secret_basic or client_secret_post): a server-side
//     integration such as Zapier or Make, registered with a secret. The secret
//     authenticates the client at the token endpoint. Such a client should
//     still send pkce, and when it does pkce is checked, but a code minted
//     without a challenge is accepted from it, since many integration
//     platforms do not send one.
//
// A secret is returned once, at registration, and stored only as its sha-256
// hash; it has 256 bits of entropy, so an unsalted hash is not guessable.

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

const (
	TokenEndpointAuthNone        = "none"
	TokenEndpointAuthSecretBasic = "client_secret_basic"
	TokenEndpointAuthSecretPost  = "client_secret_post"
)

var ErrInvalidClient = errors.New("invalid_client")

func TokenEndpointAuthMethodsSupported() []string {
	return []string{
		TokenEndpointAuthNone,
		TokenEndpointAuthSecretBasic,
		TokenEndpointAuthSecretPost,
	}
}

// A client authenticated (or identified, for a public client) at the token or
// revocation endpoint.
type AuthenticatedClient struct {
	ClientId string
	// true when the client proved a secret
	Confidential bool
	// how the credentials arrived, so a failed basic authentication can be
	// answered with a Basic challenge
	UsedBasic bool
}

// Reads and checks the client credentials of a token or revocation request.
// The form must already be parsed.
//
// Per rfc 6749 a client uses one method only: credentials in both the
// Authorization header and the body are refused. A public client presenting
// any secret is refused rather than ignored, so a misconfigured client fails
// loudly instead of silently running as public.
func AuthenticateClient(ctx context.Context, r *http.Request) (*AuthenticatedClient, error) {
	basicId, basicSecret, hasBasic := r.BasicAuth()
	formId := r.PostFormValue("client_id")
	formSecret := r.PostFormValue("client_secret")

	var clientId, secret string
	if hasBasic {
		if formSecret != "" {
			return nil, fmt.Errorf("%w: use one client authentication method", ErrInvalidClient)
		}
		// rfc 6749 2.3.1: the id and secret are form-urlencoded before being
		// placed in the header
		var err error
		if clientId, err = url.QueryUnescape(basicId); err != nil {
			return nil, fmt.Errorf("%w: malformed basic credentials", ErrInvalidClient)
		}
		if secret, err = url.QueryUnescape(basicSecret); err != nil {
			return nil, fmt.Errorf("%w: malformed basic credentials", ErrInvalidClient)
		}
		if formId != "" && formId != clientId {
			return nil, fmt.Errorf("%w: client_id does not match the credentials", ErrInvalidClient)
		}
	} else {
		clientId = formId
		secret = formSecret
	}

	if clientId == "" {
		return nil, fmt.Errorf("%w: client_id is required", ErrInvalidClient)
	}

	client, err := GetClient(ctx, clientId)
	if err != nil {
		// a client id that resolves to no client is the client's mistake,
		// answered invalid_client (rfc 6749 5.2) and never a server error: an
		// unregistered id, or a metadata document that cannot be fetched or
		// does not hold (a client_id other than its url, no or bad
		// redirect_uris, a reserved name)
		if errors.Is(err, ErrUnknownClient) || errors.Is(err, ErrInvalidClientMeta) || errors.Is(err, ErrInvalidRedirect) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidClient, err)
		}
		return nil, err
	}

	authenticated := &AuthenticatedClient{
		ClientId:  client.ClientId,
		UsedBasic: hasBasic,
	}

	if !client.Confidential() {
		if secret != "" {
			return nil, fmt.Errorf("%w: this client is public and has no secret", ErrInvalidClient)
		}
		return authenticated, nil
	}

	if secret == "" {
		return nil, fmt.Errorf("%w: client authentication is required", ErrInvalidClient)
	}
	if subtle.ConstantTimeCompare(tokenHash(secret), client.SecretHash) != 1 {
		return nil, fmt.Errorf("%w: client authentication failed", ErrInvalidClient)
	}
	authenticated.Confidential = true
	return authenticated, nil
}

// Answers a failed client authentication, per rfc 6749 5.2: 401 with a Basic
// challenge when the client tried basic, otherwise 400. A metadata fetch over
// the caller's limit is 429. Any other error is a server fault, answered 500.
func writeClientAuthError(w http.ResponseWriter, authErr error, usedBasic bool) {
	// the client's metadata document is not fetched for this caller now
	// (rate_limit.go): neither the client's mistake nor a server fault
	if errors.Is(authErr, ErrCimdFetchLimited) {
		w.Header().Set("Retry-After", cimdFetchRetryAfterSeconds())
		writeOauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many client lookups. Try again later.")
		return
	}
	if !errors.Is(authErr, ErrInvalidClient) {
		writeOauthError(w, http.StatusInternalServerError, "server_error", "Please try again.")
		return
	}
	if usedBasic {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		writeOauthError(w, http.StatusUnauthorized, "invalid_client", "Client authentication failed.")
		return
	}
	writeOauthError(w, http.StatusBadRequest, "invalid_client", "Client authentication failed.")
}
