package model

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The plan by its name, with "UR" or without: "part of Pro", "Get Pro".
var proOffer = regexp.MustCompile(`\bPro\b`)

// Pure

// Every refusal a plan lifts, as auth-client answers it: the message a person's
// client shows is as it was, and an agent's states the same limit, offers no UR
// Pro and says who can add a plan.
func TestRefusalsOfferAnAgentNoUrPro(t *testing.T) {
	for name, c := range map[string]struct {
		refusal      *AuthNetworkClientError
		message      string
		agentMessage string
	}{
		"the limit of devices": {
			refusal:      concurrentClientLimitRefusal(false, false, 4, 2000, 4),
			message:      "Your plan allows 4 devices at once, and 4 are connected. Disconnect another device, or upgrade to UR Pro to connect more.",
			agentMessage: "Your plan allows 4 devices at once, and 4 are connected. Disconnect or remove another device to connect this one. For more, a person can add a plan at https://ur.io.",
		},
		"the limit of one device": {
			refusal:      concurrentClientLimitRefusal(false, false, 1, 0, 1),
			message:      "Your plan allows one device at once, and one is connected. Disconnect another device, or upgrade to UR Pro to connect more.",
			agentMessage: "Your plan allows one device at once, and one is connected. Disconnect or remove another device to connect this one. For more, a person can add a plan at https://ur.io.",
		},
		"the proxy cap": {
			refusal:      proxyClientLimitRefusal(1, false),
			message:      "Your plan's limit of 1 active proxy is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another, or upgrade to UR Pro for more.",
			agentMessage: "Your plan's limit of 1 active proxy is reached. Remove proxies you no longer use at https://ur.io/app/proxies to create another. For more, a person can add a plan at https://ur.io.",
		},
		"the proxy create rate": {
			refusal:      proxyClientCreateRateRefusal(false, server.NowUtc()),
			message:      proxyClientCreateRateMessage(freeProxyClientCreatesPerMinute, false),
			agentMessage: proxyClientCreateRateMessage(freeProxyClientCreatesPerMinute, true) + " For more, a person can add a plan at https://ur.io.",
		},
		"a plan without hosted proxies": {
			refusal:      hostedProxyProRequiredRefusal(),
			message:      "Hosted proxies and the browser extension come with UR Pro, together with 10 TiB a month. Get UR Pro at ur.io. Special proxy needs? Tell us about your use case: support@ur.io",
			agentMessage: "Hosted proxies need a plan that this network doesn't have. A person can add a plan at https://ur.io. Special proxy needs? Tell us about your use case: support@ur.io",
		},
	} {
		connect.AssertEqual(t, c.refusal.UpgradeRequired, true)
		connect.AssertEqual(t, c.refusal.Message, c.message)
		if agentMessage := c.refusal.AgentMessage(); agentMessage != c.agentMessage || proOffer.MatchString(agentMessage) {
			t.Errorf("%s tells an agent %q, want %q", name, agentMessage, c.agentMessage)
		}
		forAgent := c.refusal.ForAgent()
		connect.AssertEqual(t, forAgent.Message, c.agentMessage)
		connect.AssertEqual(t, forAgent.UpgradeRequired, true)
		connect.AssertEqual(t, forAgent.ClientLimitExceeded, c.refusal.ClientLimitExceeded)
		connect.AssertEqual(t, forAgent.LimitKey, c.refusal.LimitKey)
		connect.AssertEqual(t, forAgent.Limit, c.refusal.Limit)
		connect.AssertEqual(t, forAgent.Used, c.refusal.Used)
		connect.AssertEqual(t, forAgent.Reason, c.refusal.Reason)
		// the refusal itself is the person's still
		connect.AssertEqual(t, c.refusal.Message, c.message)
	}

	// Pro's own limits are one text for both, and so is any other refusal
	full := concurrentClientLimitRefusal(false, true, 2000, 2000, 2000)
	connect.AssertEqual(t, full.Message, "Your plan allows 2000 devices at once, and 2000 are connected. Disconnect or remove another device to connect this one.")
	connect.AssertEqual(t, full.AgentMessage(), full.Message)
	connect.AssertEqual(t, proxyClientLimitRefusal(20, true).AgentMessage(), proxyClientLimitMessage(20, true))
	connect.AssertEqual(t, (&AuthNetworkClientError{Message: "Not a network."}).AgentMessage(), "Not a network.")
	// one a plan lifts, with no agent text of its own
	connect.AssertEqual(t, (&AuthNetworkClientError{UpgradeRequired: true, Message: "Upgrade to UR Pro."}).AgentMessage(), agentPlanRequiredMessage)
}

// Where the sources offer UR Pro in a refusal, an agent has a text: the literal
// sets agentMessage, or its message is planRefusalMessage's, and where the
// message is assigned to a refusal made before, its agentMessage is too, beside
// it. A refusal added without one fails here.
func TestEveryRefusalThatOffersUrProHasAnAgentText(t *testing.T) {
	entries, err := os.ReadDir(".")
	connect.AssertEqual(t, err, nil)
	offers := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, entry.Name(), nil, 0)
		connect.AssertEqual(t, err, nil)
		ast.Inspect(file, func(node ast.Node) bool {
			for _, assigned := range assignedUrProOffers(node) {
				offers += 1
				if !assigned.agentText {
					t.Errorf("%s offers UR Pro in a refusal with no text for an agent", fileSet.Position(assigned.pos))
				}
			}
			literal, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			fields := map[string]ast.Expr{}
			for _, element := range literal.Elts {
				if field, ok := element.(*ast.KeyValueExpr); ok {
					if name, ok := field.Key.(*ast.Ident); ok {
						fields[name.Name] = field.Value
					}
				}
			}
			message, ok := fields["Message"]
			if !ok || !refusalTextOffersUrPro(message) {
				return true
			}
			offers += 1
			if _, ok := fields["agentMessage"]; ok {
				return true
			}
			if call, ok := message.(*ast.CallExpr); ok {
				if called, ok := call.Fun.(*ast.Ident); ok && called.Name == "planRefusalMessage" && len(call.Args) == 3 && !refusalTextOffersUrPro(call.Args[2]) {
					return true
				}
			}
			t.Errorf("%s offers UR Pro in a refusal with no text for an agent", fileSet.Position(literal.Pos()))
			return true
		})
	}
	// the literals found today and the limit of devices, whose message is
	// assigned; the cap's and the rate's texts are built
	// (TestRefusalsOfferAnAgentNoUrPro)
	if offers < 9 {
		t.Fatalf("found %d refusals that offer UR Pro, want at least 9: the check reads nothing", offers)
	}
}

// A Message that offers UR Pro, assigned to a refusal, and whether the same
// statements assign that refusal an agentMessage.
type assignedUrProOffer struct {
	pos       token.Pos
	agentText bool
}

// The offers assigned in node's own statements, where it is a list of them.
func assignedUrProOffers(node ast.Node) (offers []assignedUrProOffer) {
	var statements []ast.Stmt
	switch node := node.(type) {
	case *ast.BlockStmt:
		statements = node.List
	case *ast.CaseClause:
		statements = node.Body
	case *ast.CommClause:
		statements = node.Body
	default:
		return
	}
	// the refusal's name to its offer
	offersByName := map[string]token.Pos{}
	agentTexts := map[string]bool{}
	for _, statement := range statements {
		assign, ok := statement.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			continue
		}
		for i, left := range assign.Lhs {
			field, ok := left.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			refusal, ok := field.X.(*ast.Ident)
			if !ok {
				continue
			}
			switch field.Sel.Name {
			case "Message":
				if refusalTextOffersUrPro(assign.Rhs[i]) {
					offersByName[refusal.Name] = assign.Pos()
				}
			case "agentMessage":
				agentTexts[refusal.Name] = true
			}
		}
	}
	for name, pos := range offersByName {
		offers = append(offers, assignedUrProOffer{pos: pos, agentText: agentTexts[name]})
	}
	return
}

func refusalTextOffersUrPro(expr ast.Expr) (offers bool) {
	ast.Inspect(expr, func(node ast.Node) bool {
		if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING && proOffer.MatchString(literal.Value) {
			offers = true
		}
		// the one such text that is a constant
		if name, ok := node.(*ast.Ident); ok && name.Name == "HostedProxyProRequiredMessage" {
			offers = true
		}
		return true
	})
	return
}

// A session without a network is nobody's: no lookup, and the person's text.
func TestIsAgentSessionNeedsANetwork(t *testing.T) {
	defer Testing_SetIsAgentSession(func(clientSession *session.ClientSession) bool {
		t.Fatal("a caller without a network was looked up")
		return true
	})()
	for _, clientSession := range []*session.ClientSession{nil, {Ctx: context.Background()}} {
		connect.AssertEqual(t, IsAgentSession(clientSession), false)
		connect.AssertEqual(t, planRefusalMessage(clientSession, "person", "agent"), "person")
	}
}

// Database

// The callers that are agents: an API key, the token of a client an agent key
// opened, and any credential of an agent's own sign-up. A person's network is
// not, and an agent's stops being one once a person attaches.
func TestIsAgentSessionKnowsAgentsByTheirCredentialAndNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkSession := func(name string) *session.ClientSession {
			networkId, userId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, name, userId)
			return session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
		}

		person := networkSession("agentrefusalperson")
		connect.AssertEqual(t, IsAgentSession(person), false)

		keyId := server.NewId()
		key := *person
		key.ApiKeyAuthenticated = true
		key.ApiKeyId = &keyId
		connect.AssertEqual(t, IsAgentSession(&key), true)

		agent := networkSession("agentrefusalagent")
		networkId := agent.ByJwt.NetworkId
		AddNetworkAgent(ctx, networkId, false, server.NowUtc())
		connect.AssertEqual(t, IsAgentSession(agent), true)

		connect.AssertEqual(t, MarkNetworkAgentPersonAttached(ctx, networkId, server.NowUtc()), true)
		// kept for agentOnlyVerdictTtl, so refusals in a loop read once
		connect.AssertEqual(t, IsAgentSession(agent), true)
		verdict, ok := agentOnlyVerdicts.Load(networkId)
		connect.AssertEqual(t, ok, true)
		verdict.readTime = verdict.readTime.Add(-agentOnlyVerdictTtl)
		agentOnlyVerdicts.Store(networkId, verdict)
		connect.AssertEqual(t, IsAgentSession(agent), false)
	})
}
