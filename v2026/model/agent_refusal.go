package model

// What an agent is told where a person is offered UR Pro.
//
// Agents don't buy UR Pro (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402"). A refusal that a plan lifts therefore has two texts. Its
// message, which every person's client shows, offers UR Pro. Its agent message
// names no plan to buy, and says that a person can add one. What x402 sells an
// agent is the controller's to add (controller/x402_agent_refusal.go).
//
// auth-client and the hosted MCP pick the text from who asked
// (AuthNetworkClientError.AgentMessage). The other refusals are read by their
// caller only, so each is made with the one text (planRefusalMessage).

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Where a person adds a plan, as the agents' texts name it.
const agentPlanUrl = "https://ur.io"

// The agent message of a refusal a plan lifts that has none of its own.
const agentPlanRequiredMessage = "The network's plan doesn't include this. A person can add a plan at " + agentPlanUrl + "."

// The refusal's text for an agent: never an offer of UR Pro.
func (self *AuthNetworkClientError) AgentMessage() string {
	if self.agentMessage != "" {
		return self.agentMessage
	}
	if self.UpgradeRequired {
		return agentPlanRequiredMessage
	}
	return self.Message
}

// The refusal with its agent text as its message.
func (self *AuthNetworkClientError) ForAgent() *AuthNetworkClientError {
	forAgent := *self
	forAgent.Message = self.AgentMessage()
	return &forAgent
}

// How long a network's agent-only answer is kept: a person who attaches to it
// reads the agent's texts for at most this long.
const agentOnlyVerdictTtl = 1 * time.Minute

// The most networks agent-only answers are kept for in this process.
const agentOnlyVerdictMaxCount = 64 * 1024

type agentOnlyVerdict struct {
	agentOnly bool
	readTime  time.Time
}

// By network id. A refused program retries, and its refusals are answered with
// no other database read.
var agentOnlyVerdicts = newBoundedClientMap[agentOnlyVerdict](agentOnlyVerdictMaxCount)

func agentOnlyNetwork(ctx context.Context, networkId server.Id) bool {
	now := server.NowUtc()
	if verdict, ok := agentOnlyVerdicts.Load(networkId); ok && now.Sub(verdict.readTime) < agentOnlyVerdictTtl {
		return verdict.agentOnly
	}
	verdict := agentOnlyVerdict{agentOnly: IsAgentOnlyNetwork(ctx, networkId), readTime: now}
	agentOnlyVerdicts.Store(networkId, verdict)
	return verdict.agentOnly
}

// Whether the caller is an agent, or another program: it signed in with an API
// key, or as a client an agent key opened, or its network is an agent's own
// sign-up that no person has attached to. An agent behind a person's own
// credential is told apart only by the route it calls (the hosted MCP) or by
// asking for x402 terms.
func IsAgentSession(clientSession *session.ClientSession) bool {
	if clientSession == nil || clientSession.ByJwt == nil {
		return false
	}
	return isAgentSession(clientSession)
}

// The lookups of IsAgentSession, for a caller with a network. Injectable for
// tests.
var isAgentSession = func(clientSession *session.ClientSession) bool {
	return AgentKeyOfSession(clientSession) != nil || agentOnlyNetwork(clientSession.Ctx, clientSession.ByJwt.NetworkId)
}

// Testing_SetIsAgentSession replaces the lookups and returns a function that
// restores them. Tests that use it must not run in parallel.
func Testing_SetIsAgentSession(agent func(clientSession *session.ClientSession) bool) func() {
	previous := isAgentSession
	isAgentSession = agent
	return func() {
		isAgentSession = previous
	}
}

// The text of a refusal a plan lifts, for its caller: message for a person,
// agentMessage for an agent.
func planRefusalMessage(clientSession *session.ClientSession, message string, agentMessage string) string {
	if IsAgentSession(clientSession) {
		return agentMessage
	}
	return message
}
