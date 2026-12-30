package oauth

// The urnetwork oauth 2.1 / openid connect authorization server.
//
// Identity here is a user plus the network that user administers: the `sub` is
// the user id, and the network the token acts on is bound at authorization
// time so a token can never silently follow the user to a different network.
//
// Tokens issued here are signed with keys DEDICATED to oauth, loaded from the
// `oauth` block of vault auth.yml (the auth runtime config, beside the byjwt
// gates). They are deliberately disjoint from the ByJwt signing keys (vault
// jwt.yml). This is a hard security boundary, not a convention:
// `jwt.ParseByJwt` parses with claims validation disabled, so it checks
// neither `aud` nor `exp`. If an oauth access token were signed by a ByJwt
// key, a token scoped to `mcp:read` would verify as a full, unscoped,
// effectively non-expiring platform credential on every api route. Disjoint
// key sets make that impossible rather than merely disallowed.

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server"
)

// Lifetimes of what the authorization code grant issues.
type GrantTokenSettings struct {
	// How long an access token lives. Short, so that revoking a refresh token
	// takes effect quickly; the refresh token is the long lived, revocable
	// half.
	AccessTokenDuration time.Duration
	// How long a refresh token lives past its last use. Sliding: each use
	// extends the window.
	RefreshTokenDuration time.Duration
	// How long an authorization code waits for its exchange. A code is single
	// use and redeemed immediately.
	AuthorizationCodeDuration time.Duration
	// How long an id token lives. An id token is proof of an authentication
	// event, not a session.
	IdTokenDuration time.Duration
}

// The defaults, a fresh value each call.
func DefaultGrantTokenSettings() *GrantTokenSettings {
	return &GrantTokenSettings{
		AccessTokenDuration:       1 * time.Hour,
		RefreshTokenDuration:      90 * 24 * time.Hour,
		AuthorizationCodeDuration: 1 * time.Minute,
		IdTokenDuration:           1 * time.Hour,
	}
}

// Scopes. The set is deliberately minimal: one scope for reads, and a separate
// one for the egress tool because that provisions billed clients, so a caller
// can be granted lookups without being granted spend. The egress tool's scope
// is retired at the Bot launch (mcp_scopes.go).
const (
	ScopeOpenid = "openid"
	// requests a refresh token. Never advertised in the protected resource
	// metadata, per the mcp spec: it is not a resource requirement.
	ScopeOfflineAccess = "offline_access"

	ScopeMcpRead  = "mcp:read"
	ScopeMcpFetch = "mcp:fetch"
	// starts, stops and acknowledges for the network's MCP enclave, which
	// is billed (sidecar DESIGN-MCP.md §51.7, §51.8)
	ScopeMcpEnclave = "mcp:enclave"
)

// The resource a token is for when the authorization request names none: the
// mcp server, the one resource this server issues tokens for. Kept equal to
// mcp.McpResource (its test checks).
var DefaultResource = "https://mcp.bringyour.com"

// The scopes a client may request at the authorization server: each one this
// server defines but those the process's mcp scope settings retire
// (mcp_scopes.go).
func SupportedScopes() []string {
	return CurrentMcpScopeSettings().LiveScopes([]string{
		ScopeOpenid,
		ScopeOfflineAccess,
		ScopeMcpRead,
		ScopeMcpFetch,
		ScopeMcpEnclave,
	})
}

// The scopes the mcp resource server advertises: those of the tools it lists
// (mcp/tools.go) and no other, since a client asks its user for every one of
// them. So `mcp:enclave` is one exactly while the catalog is listed, and with it
// the enclave's tools (McpCatalogListed; sidecar DESIGN-MCP.md §51.4).
// `offline_access` is deliberately absent. Those the process's mcp scope
// settings retire are left out.
func McpResourceScopes() []string {
	scopes := []string{
		ScopeMcpRead,
		ScopeMcpFetch,
	}
	if McpCatalogListed() {
		scopes = append(scopes, ScopeMcpEnclave)
	}
	return CurrentMcpScopeSettings().LiveScopes(scopes)
}

type signerKeyConfig struct {
	Kid        string `yaml:"kid"`
	Path       string `yaml:"path"`
	Alg        string `yaml:"alg"`
	CreateTime string `yaml:"create_time"`
}

type oauthConfig struct {
	Issuer                string             `yaml:"issuer"`
	AuthorizationEndpoint string             `yaml:"authorization_endpoint"`
	SignerKeys            []*signerKeyConfig `yaml:"signer_keys"`
}

type authConfig struct {
	Oauth *oauthConfig `yaml:"oauth"`
}

// The oauth block of vault auth.yml. Panics when absent: every route in this
// package depends on it, and a server that silently issued unsigned or
// wrongly-issued tokens would be worse than one that fails to start. Tests
// install their own (Testing_SetIssuer).
func Config() *oauthConfig {
	if config := configOverride.Load(); config != nil {
		return config
	}
	return vaultConfig()
}

// A config tests install in place of auth.yml's.
var configOverride atomic.Pointer[oauthConfig]

// Installs an oauth config naming issuer, with the authorization endpoint under
// it, in place of auth.yml's until the returned pop. Signer keys come from
// Testing_SetSignerKeys.
func Testing_SetIssuer(issuer string) func() {
	previous := configOverride.Swap(&oauthConfig{
		Issuer:                issuer,
		AuthorizationEndpoint: issuer + "/authorize",
	})
	return func() {
		configOverride.Store(previous)
	}
}

var vaultConfig = sync.OnceValue(func() *oauthConfig {
	var auth authConfig
	server.Vault.RequireSimpleResource("auth.yml").UnmarshalYaml(&auth)

	if auth.Oauth == nil {
		panic(fmt.Errorf("auth.yml has no oauth block"))
	}
	if auth.Oauth.Issuer == "" {
		panic(fmt.Errorf("auth.yml oauth.issuer is required"))
	}
	if auth.Oauth.AuthorizationEndpoint == "" {
		panic(fmt.Errorf("auth.yml oauth.authorization_endpoint is required"))
	}
	if len(auth.Oauth.SignerKeys) == 0 {
		panic(fmt.Errorf("auth.yml oauth.signer_keys is empty; run `warpctl oauth keygen <env>`, deploy, then `warpctl oauth promote <env>`"))
	}

	// the issuer is compared verbatim by clients (rfc 9207 forbids
	// normalizing before comparison), so reject a form that would not match
	if strings.HasSuffix(auth.Oauth.Issuer, "/") {
		panic(fmt.Errorf("auth.yml oauth.issuer must not end in a slash"))
	}

	return auth.Oauth
})

func Issuer() string {
	return Config().Issuer
}

func AuthorizationEndpoint() string {
	return Config().AuthorizationEndpoint
}

// Splits a space delimited scope string, per rfc 6749.
func ParseScope(scope string) []string {
	scopes := []string{}
	for _, s := range strings.Fields(scope) {
		scopes = append(scopes, s)
	}
	return scopes
}

func FormatScope(scopes []string) string {
	return strings.Join(scopes, " ")
}

func HasScope(scopes []string, scope string) bool {
	for _, s := range scopes {
		if s == scope {
			return true
		}
	}
	return false
}
