package oauth

// The mcp resource's live scopes. mcp:fetch is retired at the Bot launch
// (mmm/outbound/PLAN.md Q-OB-23, decided 2026-11-27, the owner: "Disclose;
// retire it at Bot launch"; QD-1498).
//
// mcp:fetch gates the MCP server's fetch tool (server/mcp), which runs on
// URnetwork's server: the server loads each page through an exit, so it reads
// the request, the page and its cookies. At the Bot launch every fetch runs on
// the device through web_fetch instead (DESIGN-COMPUTE §22), and the tool and
// its scope go together, behind one setting, McpScopeSettings.FetchEnabled.
// While it is off:
//   - the authorization server grants mcp:fetch to no one. SupportedScopes
//     leaves it out, so FilterSupportedScopes drops it from a request as it
//     drops a scope it does not know: the consent screen never shows it,
//     Authorize never records it, and a request for it alone is refused for
//     naming no supported scope. issueTokens drops it from every token it
//     mints, so a code approved, or a refresh token granted, before the switch
//     no longer carries it either. Neither metadata document lists it.
//   - the MCP server lists no fetch tool and answers a call to it as an
//     unknown tool, reads a token's mcp:fetch as absent, leaves the scope out
//     of its protected resource metadata, and its instructions say fetch went.
//
// mcp:read and providerLocations are unchanged. A refresh token that recorded
// mcp:fetch keeps the record, unused, so turning the setting back on gives the
// scope back to that grant's next tokens.
//
// The setting is the issuer's and the MCP server's alike, so its one default is
// here, beside the scope (QD-702). The Bot launch turns it off there, in
// DefaultMcpScopeSettings, and deploys api and mcp; a process may instead
// install other settings before it serves (SetMcpScopeSettings). The issuer
// reads the installed settings at each request, and the MCP server takes a copy
// as its settings are made (server/mcp settings.go).

import (
	"sync/atomic"
)

// Which of the mcp resource's scopes are live.
type McpScopeSettings struct {
	// Whether mcp:fetch is live, and with it the MCP server's fetch tool. On
	// until the Bot launch, which turns it off; off retires both, as the file
	// header says.
	FetchEnabled bool
}

// The defaults, a fresh value each call: fetch stays on until the Bot launch.
func DefaultMcpScopeSettings() *McpScopeSettings {
	return &McpScopeSettings{
		FetchEnabled: true,
	}
}

// Whether the settings retire the scope: mcp:fetch while FetchEnabled is off,
// and no other scope.
func (self *McpScopeSettings) Retired(scope string) bool {
	return scope == ScopeMcpFetch && !self.FetchEnabled
}

// The scopes without those the settings retire, in their order, as a new
// slice.
func (self *McpScopeSettings) LiveScopes(scopes []string) []string {
	liveScopes := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if !self.Retired(scope) {
			liveScopes = append(liveScopes, scope)
		}
	}
	return liveScopes
}

var mcpScopeSettings atomic.Pointer[McpScopeSettings]

// Installs the process's mcp scope settings, which the issuer and the MCP
// server both read; nil restores the defaults. Install before serving. Returns
// what puts back the settings installed before, for a test.
func SetMcpScopeSettings(settings *McpScopeSettings) func() {
	var installed *McpScopeSettings
	if settings != nil {
		settingsCopy := *settings
		installed = &settingsCopy
	}
	previous := mcpScopeSettings.Swap(installed)
	return func() {
		mcpScopeSettings.Store(previous)
	}
}

// A copy of the installed settings, or the defaults when none are installed.
func CurrentMcpScopeSettings() *McpScopeSettings {
	if installed := mcpScopeSettings.Load(); installed != nil {
		settings := *installed
		return &settings
	}
	return DefaultMcpScopeSettings()
}
