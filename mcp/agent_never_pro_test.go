package mcp

// Agents don't buy UR Pro (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402"), so nothing the hosted MCP tells its callers offers it: its
// instructions, the tools it lists, and the fixed texts of its results. The
// refusals it passes on are the model's agent texts
// (model/agent_refusal_test.go).

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"
)

// UR Pro as an offer, "Pro" alone too.
var agentNeverProOffer = regexp.MustCompile(`\bPro\b|[Uu]pgrade to|upgrades the plan|pro_1month`)

func requireNoUrProOffer(t testing.TB, what string, text string) {
	t.Helper()
	if offer := agentNeverProOffer.FindString(text); offer != "" {
		t.Errorf("%s offers an agent UR Pro (%q)", what, offer)
	}
}

func TestMcpToolsAndInstructionsOfferNoUrPro(t *testing.T) {
	ctx := context.Background()
	for _, listingSafe := range []bool{false, true} {
		requireNoUrProOffer(t, "the instructions", mcpInstructionsFor(DefaultMcpServerSettings(), listingSafe))

		clientTransport, serverTransport := mcpsdk.NewInMemoryTransports()
		serverSession, err := newMcpServerFor(DefaultMcpServerSettings(), listingSafe).Connect(ctx, serverTransport, nil)
		connect.AssertEqual(t, err, nil)
		clientSession, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
		connect.AssertEqual(t, err, nil)
		tools, err := clientSession.ListTools(ctx, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 0 < len(tools.Tools), true)
		encoded, err := json.Marshal(tools)
		connect.AssertEqual(t, err, nil)
		requireNoUrProOffer(t, "tools/list", string(encoded))
		clientSession.Close()
		serverSession.Close()
	}
}

// Every string this package's code holds, so a new result text is read too.
func TestMcpSourceTextsOfferNoUrPro(t *testing.T) {
	entries, err := os.ReadDir(".")
	connect.AssertEqual(t, err, nil)
	texts := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, entry.Name(), nil, 0)
		connect.AssertEqual(t, err, nil)
		ast.Inspect(file, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				texts += 1
				requireNoUrProOffer(t, fileSet.Position(literal.Pos()).String(), literal.Value)
			}
			return true
		})
	}
	connect.AssertEqual(t, 100 < texts, true)
	connect.AssertEqual(t, strings.Contains(MsgFetchProxyLimitNextStep, "a person on the account adds a plan at https://ur.io"), true)
}
