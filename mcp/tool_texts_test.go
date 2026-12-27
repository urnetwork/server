package mcp

import (
	"context"
	"regexp"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"
)

// A snake_case or camelCase name in a tool text: a tool's, or a value a
// result carries.
var toolTextName = regexp.MustCompile(`\b(?:[a-z]+(?:_[a-z0-9]+)+|[a-z]+(?:[A-Z][a-z0-9]+)+)\b`)

// The instructions and the tool descriptions name only the tools the server
// lists and the values fetch hands back, and the one thing a fetch payment
// buys, a data pack.
func TestMcpToolTextsNameWhatTheServerLists(t *testing.T) {
	ctx := context.Background()
	for _, listingSafe := range []bool{false, true} {
		clientTransport, serverTransport := mcpsdk.NewInMemoryTransports()
		serverSession, err := newMcpServerFor(DefaultMcpServerSettings(), listingSafe).Connect(ctx, serverTransport, nil)
		connect.AssertEqual(t, err, nil)
		clientSession, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
		connect.AssertEqual(t, err, nil)
		tools, err := clientSession.ListTools(ctx, nil)
		connect.AssertEqual(t, err, nil)

		known := map[string]bool{
			"signed_proxy_id":  true,
			"next_step":        true,
			"payment_required": true,
		}
		texts := map[string]string{"instructions": mcpInstructionsFor(DefaultMcpServerSettings(), listingSafe)}
		for _, tool := range tools.Tools {
			known[tool.Name] = true
			texts[tool.Name] = tool.Description
		}
		for where, text := range texts {
			for _, name := range toolTextName.FindAllString(text, -1) {
				if !known[name] {
					t.Errorf("%s names %q, which the server neither lists nor hands back", where, name)
				}
			}
			if strings.Contains(text, "Team month") {
				t.Errorf("%s offers a plan by payment: a fetch payment buys a data pack", where)
			}
		}
		if !listingSafe {
			for _, where := range []string{"instructions", "fetch"} {
				connect.AssertEqual(t, strings.Contains(texts[where], "a data pack"), true)
			}
		}
		clientSession.Close()
		serverSession.Close()
	}
}
