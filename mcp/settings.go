package mcp

// The MCP server's settings (QD-702): one value per server, which Routes makes
// from the defaults as it builds the server.

import (
	"context"
	"time"

	"github.com/urnetwork/server/oauth"
)

// Settings of one MCP server.
type McpServerSettings struct {
	// The longest request body the endpoint reads: 2 MiB. A larger declared
	// length is answered 413 before the body is read, and a body that runs
	// past it fails to read.
	RequestBodyMaxByteCount int64
	// How far past its expiry an access token is still taken, so a token from
	// an authorization server whose clock runs slightly fast is not refused at
	// the boundary: 30 s. Zero takes none.
	AccessTokenClockSkew time.Duration
	// Which of the resource's scopes are live: the authorization server's
	// setting, whose default stays in oauth beside the scope (QD-702;
	// oauth's mcp_scopes.go). While mcp:fetch is retired, at the Bot launch
	// (Q-OB-23; QD-1498), the server lists no fetch tool and answers a call to
	// it as an unknown tool, reads a token's mcp:fetch as absent, leaves the
	// scope out of its protected resource metadata, and gives the instructions
	// that say fetch went; providerLocations is unchanged. The defaults copy
	// the process's (oauth.CurrentMcpScopeSettings), so the server lists fetch
	// exactly while an issuer in the same process grants its scope.
	Scopes *oauth.McpScopeSettings
	// Whether the application a verified token was issued to still stands, asked
	// at every request: oauth.CheckApplicationStands, which reads the mark an
	// end leaves in Redis. Tests that run without Redis replace it.
	CheckApplicationStands func(ctx context.Context, claims *oauth.AccessTokenClaims) error
}

// The defaults, a fresh value each call.
func DefaultMcpServerSettings() *McpServerSettings {
	return &McpServerSettings{
		RequestBodyMaxByteCount: 2 * 1024 * 1024,
		AccessTokenClockSkew:    30 * time.Second,
		Scopes:                  oauth.CurrentMcpScopeSettings(),
		CheckApplicationStands:  oauth.CheckApplicationStands,
	}
}

// Whether the fetch tool is listed and its scope taken: while the scope
// settings leave mcp:fetch live.
func (self *McpServerSettings) fetchLive() bool {
	return !self.Scopes.Retired(oauth.ScopeMcpFetch)
}
