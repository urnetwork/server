package mcp

import (
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026/oauth"
)

// A token minted for a request that named no resource must verify here.
func TestOauthDefaultResourceIsTheMcpResource(t *testing.T) {
	connect.AssertEqual(t, oauth.DefaultResource, McpResource)
}
