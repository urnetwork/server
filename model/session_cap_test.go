package model

import (
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/session"
)

// The checked-in config/all/pro.yml carries the session cap the owner chose
// on 2026-11-18, 5,000 live sessions per network. It was enforced from
// 2026-12-03, when the owner turned the product limits on (config 66239cd),
// to 2026-12-08, and is count-only again while sessions start: the owner's
// plan counts the would-be refusals first and enforces after reviewing them
// ("Turning it on should be one config change"). Runs against
// URNETWORK_CONFIG_ROOT (a config worktree), or the checkout next to the
// server's.
func TestProSessionCapConfigFile(t *testing.T) {
	data := configRepoFile(t, filepath.Join("all", "pro.yml"))
	var y proConfigYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	connect.AssertEqual(t, 5000, y.MaxSessions)
	connect.AssertEqual(t, false, y.EnforceSessionCap)
	// the other rollout switches stay on
	connect.AssertEqual(t, true, y.EnforceConcurrentClients)
	connect.AssertEqual(t, true, y.EnforceFeatures)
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

// Owner decision 2026-12-08, "Cap follows the allowance": a network on an
// Embed plan has the larger of max_sessions and its client allowance as its
// live cap; every other network keeps max_sessions, and no cap stays no cap.
func TestSessionCapFollowsTheEmbedAllowance(t *testing.T) {
	capped := session.SessionCapPolicy{Live: 5_000, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true}
	uncapped := session.SessionCapPolicy{Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true}
	cases := []struct {
		policy      session.SessionCapPolicy
		clientLimit int
		override    bool
		live        int
	}{
		// a starter pack's allowance
		{policy: capped, clientLimit: 100_000, override: true, live: 100_000},
		// a pilot's allowance never lowers the cap
		{policy: capped, clientLimit: 1_000, override: true, live: 5_000},
		// without an Embed plan the default client limit is no allowance
		{policy: capped, clientLimit: LimitTopLevelClientIdsPerNetwork, override: false, live: 5_000},
		{policy: uncapped, clientLimit: 100_000, override: true, live: 0},
	}
	for _, c := range cases {
		want := c.policy
		want.Live = c.live
		if got := sessionCapPolicyWithAllowance(c.policy, c.clientLimit, c.override); got != want {
			t.Errorf("cap of %+v with allowance %d (override %t) = %+v, want %+v", c.policy, c.clientLimit, c.override, got, want)
		}
	}
}
