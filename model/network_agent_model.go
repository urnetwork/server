package model

// An agent's own sign-up (sidecar DESIGN-MCP.md §51.5, §51.6; AGENTS-HANDOFF.md
// item 2; D-AG-2; CO-148; Q-AG-3, "free under the limit, paid skips it").
//
// An agent creates its network with its own wallet key (`wallet_auth`) or a
// seedphrase, with no person: `POST /auth/network-create` with `agent: true`.
// The network is agent_only (§2.8's new field) while network_agent holds it
// with no person_attach_time; a person who attaches ends that
// (MarkNetworkAgentPersonAttached), and from then on the network is a network
// with a person (§51.6).
//
// The per-source limit. A sign-up with no purchase gets the free plan under
// today's per-source limit, unchanged. A sign-up that buys in the same flow,
// by an x402 payment that settles, for a sku of at least the minimum
// (controller X402SkipSignupLimitMinUsd, $3; owner 2026-12-20: "Minimum $3 to
// skip limit"), is not counted against it, so agents behind shared cloud
// addresses can join; a cheaper sku is under the limit, as a free sign-up is.
// Paid sign-ups have a daily budget of their own across all sources
// (AgentSignupSettings.PaidDailyMax), alarmed when reached. Neither keeps an
// address: the budget counts network_agent rows.

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// The paid agent sign-ups' own budget.
type AgentSignupSettings struct {
	// paid agent sign-ups a UTC day across every source; past it a paid
	// sign-up is refused, before its payment settles, and the alarm counts it
	PaidDailyMax int
}

func DefaultAgentSignupSettings() *AgentSignupSettings {
	return &AgentSignupSettings{
		PaidDailyMax: 500,
	}
}

var agentSignupSettingsInstance *AgentSignupSettings

func GetAgentSignupSettings() *AgentSignupSettings {
	if agentSignupSettingsInstance != nil {
		return agentSignupSettingsInstance
	}
	return DefaultAgentSignupSettings()
}

func Testing_SetAgentSignupSettings(settings *AgentSignupSettings) func() {
	previous := agentSignupSettingsInstance
	agentSignupSettingsInstance = settings
	return func() { agentSignupSettingsInstance = previous }
}

// Agent sign-ups by result: free, paid, and paid refused at the daily budget
// (the alarm's series), and paid refused or failed for its payment.
var agentSignupsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "agent",
		Name:      "signups_total",
		Help:      "Agent sign-ups (network-create with agent), by result: free, paid, paid_budget_refused, paid_payment_refused.",
	},
	[]string{"result"},
)

func init() {
	prometheus.MustRegister(agentSignupsCounter)
}

const (
	AgentSignupResultFree               = "free"
	AgentSignupResultPaid               = "paid"
	AgentSignupResultPaidBudgetRefused  = "paid_budget_refused"
	AgentSignupResultPaidPaymentRefused = "paid_payment_refused"
)

func CountAgentSignup(result string) {
	agentSignupsCounter.WithLabelValues(result).Inc()
}

// An agent-only network's record.
type NetworkAgent struct {
	NetworkId        server.Id
	CreateTime       time.Time
	PaidSignup       bool
	PersonAttachTime *time.Time
}

// Whether no person has attached.
func (self *NetworkAgent) AgentOnly() bool {
	return self != nil && self.PersonAttachTime == nil
}

// Records the network as an agent's own sign-up, once.
func AddNetworkAgent(ctx context.Context, networkId server.Id, paidSignup bool, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_agent (network_id, create_time, paid_signup)
				VALUES ($1, $2, $3)
				ON CONFLICT (network_id) DO NOTHING
			`,
			networkId,
			now,
			paidSignup,
		))
	})
}

// The network's agent record, or nil for a network a person signed up.
func GetNetworkAgent(ctx context.Context, networkId server.Id) (agent *NetworkAgent) {
	server.Db(ctx, func(conn server.PgConn) {
		agent = getNetworkAgentWithQuery(ctx, conn, networkId)
	})
	return
}

func getNetworkAgentWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) (agent *NetworkAgent) {
	result, err := query.Query(
		ctx,
		`SELECT network_id, create_time, paid_signup, person_attach_time FROM network_agent WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			agent = &NetworkAgent{}
			server.Raise(result.Scan(&agent.NetworkId, &agent.CreateTime, &agent.PaidSignup, &agent.PersonAttachTime))
		}
	})
	return
}

// Whether the network is agent_only: an agent's own sign-up no person has
// attached to. The interface for tracks B and C (§51.6's rules that hold only
// in an agent-only network: disclosure_ack, approval_answer, born in the
// enclave).
func IsAgentOnlyNetwork(ctx context.Context, networkId server.Id) bool {
	return GetNetworkAgent(ctx, networkId).AgentOnly()
}

// A person attached (§51.6): the network is no longer agent_only. false when
// it was not an agent's sign-up, or a person had attached already.
func MarkNetworkAgentPersonAttached(ctx context.Context, networkId server.Id, now time.Time) (marked bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_agent SET person_attach_time = $2
				WHERE network_id = $1 AND person_attach_time IS NULL
			`,
			networkId,
			now,
		))
		marked = tag.RowsAffected() == 1
	})
	return
}

// The paid agent sign-ups of the UTC day of now.
func CountPaidAgentSignupsDay(ctx context.Context, now time.Time) (count int) {
	day := now.UTC().Truncate(24 * time.Hour)
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COUNT(*) FROM network_agent
				WHERE paid_signup AND $1 <= create_time AND create_time < $2
			`,
			day,
			day.Add(24*time.Hour),
		).Scan(&count))
	})
	return
}
