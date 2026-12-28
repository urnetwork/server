package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Owner decision 2026-12-08, "Cap follows the allowance", over the composed
// path: a starter pack (CommitNetworkEmbedStarterAt) sets the network's
// client allowance, the network's API key creates installations
// (AuthNetworkClient), each with a session of its own, and the mint script
// admits or refuses each at the network's cap, enforced, with pro.yml's
// max_sessions of 5,000.

// Gives the network a starter pack of clientLimit installations, as
// bringyourctl network embed-starter commits one.
func sessionCapEmbedStarter(t testing.TB, ctx context.Context, networkId server.Id, clientLimit int) {
	t.Helper()
	args := NetworkEmbedStarterArgs{
		NetworkId:        networkId,
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: Tib,
		Months:           12,
		ClientLimit:      clientLimit,
	}
	now := server.NowUtc()
	plan := PlanNetworkEmbedStarterAt(ctx, args, now)
	if 0 < len(plan.Refusals) {
		t.Fatal("the starter pack's dry run refused", plan.Refusals)
	}
	if _, err := CommitNetworkEmbedStarterAt(ctx, args, plan.Digest, now); err != nil {
		t.Fatal(err)
	}
}

// Fills the network's live sessions to count with synthetic ones, live for an
// hour, as installations hold theirs. The mint script counts the live set's
// members; these carry nothing else.
func sessionCapEmbedFill(t testing.TB, ctx context.Context, networkId server.Id, count int) {
	t.Helper()
	acceptUntil := float64(server.NowUtc().Add(time.Hour).UnixMilli())
	members := []redis.Z{}
	for range count - len(sessionCapMembers(t, ctx, networkId, "z")) {
		members = append(members, redis.Z{Score: acceptUntil, Member: server.NewId().String()})
	}
	if 0 < len(members) {
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.ZAdd(ctx, session.SessionKey(networkId, "z"), members...).Err()
		}))
	}
	if live := len(sessionCapMembers(t, ctx, networkId, "z")); live != count {
		t.Fatal("live sessions", live, "want", count)
	}
}

// The next installation the network's API key creates.
func sessionCapEmbedInstall(network *sessionCapTestNetwork) (*AuthNetworkClientResult, error) {
	return AuthNetworkClient(&AuthNetworkClientArgs{Description: "installation", DeviceSpec: "test"}, network.apiKeySession)
}

func sessionCapEmbedRefused(t testing.TB, err error) {
	t.Helper()
	var refusal *session.SessionError
	if !errors.As(err, &refusal) || refusal.Code != "session_limit_reached" {
		t.Fatal("the installation was not refused at the session cap", err)
	}
}

// A starter pack's allowance of 100,000 is the network's session cap: the
// API key's 5,001st installation has its session, where max_sessions refused
// it.
func TestEmbedNetworkSessionCapIsItsClientAllowance(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceSessionCap(true)()
		defer Testing_SetMaxSessions(5_000)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		sessionCapEmbedStarter(t, ctx, network.networkId, 100_000)
		sessionCapEmbedFill(t, ctx, network.networkId, 5_000)
		_, claims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return sessionCapEmbedInstall(network)
		})
		live := sessionCapMembers(t, ctx, network.networkId, "z")
		if !live[*claims.SessionId] || len(live) != 5_001 {
			t.Fatal("the 5,001st installation's session", *claims.SessionId, "is not live among", len(live))
		}
	})
}

// A network without an Embed allowance keeps max_sessions: the API key's
// 5,001st installation is refused with session_limit_reached.
func TestNetworkWithoutEmbedAllowanceKeepsMaxSessions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceSessionCap(true)()
		defer Testing_SetMaxSessions(5_000)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		sessionCapEmbedFill(t, ctx, network.networkId, 5_000)
		_, err := sessionCapEmbedInstall(network)
		sessionCapEmbedRefused(t, err)
		if live := len(sessionCapMembers(t, ctx, network.networkId, "z")); live != 5_000 {
			t.Fatal("live sessions after the refusal", live)
		}
	})
}

// An allowance below max_sessions, a pilot's 1,000, never lowers the cap: the
// 1,001st installation has its session, and the 5,001st is refused.
func TestPilotEmbedAllowanceKeepsMaxSessions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceSessionCap(true)()
		defer Testing_SetMaxSessions(5_000)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		sessionCapEmbedStarter(t, ctx, network.networkId, 1_000)
		sessionCapEmbedFill(t, ctx, network.networkId, 1_000)
		sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return sessionCapEmbedInstall(network)
		})
		sessionCapEmbedFill(t, ctx, network.networkId, 5_000)
		_, err := sessionCapEmbedInstall(network)
		sessionCapEmbedRefused(t, err)
	})
}

// GET /network/sessions reports the network's own cap: a starter pack's
// allowance.
func TestEmbedNetworkSessionsReportItsAllowance(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceSessionCap(true)()
		defer Testing_SetMaxSessions(5_000)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		sessionCapEmbedStarter(t, ctx, network.networkId, 100_000)
		result, err := session.GetNetworkSessionsPage(network.signin, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Counts.Limit != 100_000 || !result.Counts.LimitEnforced {
			t.Fatal("the sessions list's cap", result.Counts.Limit, result.Counts.LimitEnforced, "want 100000, enforced")
		}
	})
}
