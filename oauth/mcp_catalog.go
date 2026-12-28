package oauth

// Whether the MCP server lists the whole catalog (server/mcp catalog.go; sidecar
// DESIGN-MCP.md §51.4), read from mcp.yml's `catalog`. The answer is here, beside
// the scopes, since the issuer and the MCP server both need it: the enclave's
// tools are listed with the catalog, and the resource names their scope exactly
// while they are (McpResourceScopes).

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

type mcpConfigYaml struct {
	Mcp struct {
		// false lists no catalog: the server lists providerLocations and fetch
		Catalog *bool `yaml:"catalog"`
	} `yaml:"mcp"`
}

var mcpCatalogListedConfig = sync.OnceValue(func() bool {
	// OPTIONAL: absent, the catalog is listed. One that is there and doesn't
	// read may be the brake, so it stops the list
	resource, err := server.Config.SimpleResource("mcp.yml")
	if err != nil {
		return errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable)
	}
	var config mcpConfigYaml
	if err := resource.UnmarshalYamlE(&config); err != nil {
		glog.Errorf("[oauth]mcp.yml could not be parsed; the catalog is not listed. err = %s\n", err)
		return false
	}
	return config.Mcp.Catalog == nil || *config.Mcp.Catalog
})

var mcpCatalogListedOverride atomic.Pointer[bool]

// Whether the MCP server lists the whole catalog (mcp.yml's `catalog`), read
// once per process.
func McpCatalogListed() bool {
	if listed := mcpCatalogListedOverride.Load(); listed != nil {
		return *listed
	}
	return mcpCatalogListedConfig()
}

// Makes McpCatalogListed answer listed until the returned function restores it.
// Tests only.
func Testing_SetMcpCatalogListed(listed bool) func() {
	previous := mcpCatalogListedOverride.Swap(&listed)
	return func() {
		mcpCatalogListedOverride.Store(previous)
	}
}
