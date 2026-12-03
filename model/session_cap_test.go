package model

import (
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/session"
)

// The checked-in config/all/pro.yml carries the session cap the owner chose
// on 2026-11-18: 5,000 live sessions per network, not enforced until the next
// release ("Turning it on should be one config change"). Runs against
// URNETWORK_CONFIG_ROOT (a config worktree), or the checkout next to the
// server's.
func TestProSessionCapConfigFile(t *testing.T) {
	data := configRepoFile(t, filepath.Join("all", "pro.yml"))
	var y proConfigYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	connect.AssertEqual(t, 5000, y.MaxSessions)
	connect.AssertEqual(t, false, y.EnforceSessionCap)
	// the switch sits beside the other rollout switches, which stay dark too
	connect.AssertEqual(t, false, y.EnforceConcurrentClients)
	connect.AssertEqual(t, false, y.EnforceFeatures)
}

// The cap reaches every mint through session's policy source, and the switch
// alone decides refusal.
func TestSessionCapPolicyFollowsPro(t *testing.T) {
	c := &ProConfig{MaxSessions: 5000}
	connect.AssertEqual(t, session.SessionCapPolicy{Live: 5000, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: false}, c.SessionCapPolicy())
	c.EnforceSessionCap = true
	connect.AssertEqual(t, true, c.SessionCapPolicy().Enforce)
	// an absent or unusable value is no cap, never a cap of zero that refuses
	// every mint
	connect.AssertEqual(t, 0, (&ProConfig{}).SessionCapPolicy().Live)
	connect.AssertEqual(t, 0, (&ProConfig{MaxSessions: -1}).SessionCapPolicy().Live)
}
