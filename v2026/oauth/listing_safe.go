package oauth

// Listing-safe mode (owner 2026-12-18: "Yes, build listing-safe mode").
//
// Curated agent stores refuse a listing whose tools move crypto or sell
// credits inside their window: Claude's Connectors Directory ("We do not
// generally allow cryptocurrency software"), OpenAI's plugin directory
// (commerce only for physical goods, no crypto transfers) and Microsoft's MCP
// certification. A client from such a store is identified by its OAuth
// client, on a configurable allowlist, never by a user agent: the store's
// registered client, as its client ID metadata document or its dynamic
// registration names it. For such a client, on the same mcp.bringyour.com,
// tool descriptions and results carry no x402 terms and no price to pay; the
// usage it causes bills the signed-in network, and a short plan or balance is
// said in plain words pointing to ur.io (sidecar DESIGN-MCP.md §51.8 holds for
// every other client: x402 and the inline 402 as designed).
//
// The allowlist is config/<env>/mcp_listing.yml:
//
//	listing_safe_clients:
//	  - https://store.example/oauth/client.json   # a client ID metadata document
//	  - 3f2c...                                    # a dynamically registered client's id
//	  - https://store.example/oauth/*              # a prefix, for a store whose documents vary
//
// An absent file is an empty list: every client gets x402.

import (
	"strings"
	"sync"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

type listingSafeYaml struct {
	ListingSafeClients []string `yaml:"listing_safe_clients"`
}

type listingSafeClients struct {
	exact    map[string]bool
	prefixes []string
}

func newListingSafeClients(clientIds []string) *listingSafeClients {
	clients := &listingSafeClients{exact: map[string]bool{}}
	for _, clientId := range clientIds {
		clientId = strings.TrimSpace(clientId)
		switch {
		case clientId == "" || clientId == "*":
			// an empty entry, or every client, is never an allowlist entry
		case strings.HasSuffix(clientId, "*"):
			clients.prefixes = append(clients.prefixes, strings.TrimSuffix(clientId, "*"))
		default:
			clients.exact[clientId] = true
		}
	}
	return clients
}

func (self *listingSafeClients) contains(clientId string) bool {
	if clientId == "" {
		return false
	}
	if self.exact[clientId] {
		return true
	}
	for _, prefix := range self.prefixes {
		if prefix != "" && strings.HasPrefix(clientId, prefix) {
			return true
		}
	}
	return false
}

var listingSafeConfig = sync.OnceValue(func() *listingSafeClients {
	resource, err := server.Config.SimpleResource("mcp_listing.yml")
	if err != nil {
		return newListingSafeClients(nil)
	}
	var y listingSafeYaml
	if err := resource.UnmarshalYamlE(&y); err != nil {
		glog.Errorf("[oauth]mcp_listing.yml is unusable, so no client is listing-safe: %s\n", err)
		return newListingSafeClients(nil)
	}
	return newListingSafeClients(y.ListingSafeClients)
})

var listingSafeInstance *listingSafeClients

// Whether the OAuth client is a curated store's: its tools carry no x402
// terms and no price (the file header).
func ListingSafeClient(clientId string) bool {
	if listingSafeInstance != nil {
		return listingSafeInstance.contains(clientId)
	}
	return listingSafeConfig().contains(clientId)
}

// Sets the allowlist for a test, returning the restore.
func Testing_SetListingSafeClients(clientIds ...string) func() {
	previous := listingSafeInstance
	listingSafeInstance = newListingSafeClients(clientIds)
	return func() { listingSafeInstance = previous }
}

// What a listing-safe client is told when the network's plan or balance does
// not cover a call: plain words, no terms, no price, and where to add balance
// outside the store's window.
const ListingSafeShortText = "This network's plan or balance does not cover this call. The network's owner can add balance or a plan for it at https://ur.io (its agent mode lists what agents add), then call again."
