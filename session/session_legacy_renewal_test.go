package session

// Flag 4 (owner, 2026-11-20, "Renew it uncounted"): a legacy token's first
// renewal, the renewal of a top-level token that carried no session, starts
// the session derived from its lineage. It is admitted at any count, live or
// retained, and the cap never counts that session while it is live. Before,
// the mint counted it as a new session, so at an enforced cap the renewal was
// refused 409 session_limit_reached or session_retention_limit_reached.
//
// Every other mint keeps its rule: a tagged token whose session must start
// again, a new sign-in, a code sign-in and a child client's legacy token are
// counted and refused at an enforced cap.

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// Renews credential as POST /auth/network-refresh and GET /auth/refresh do,
// and parses the token.
func legacyRenewalTestRenew(t testing.TB, ctx context.Context, credential *ByJwt) (*ByJwt, error) {
	t.Helper()
	clientSession := NewLocalClientSession(ctx, "192.0.2.1:1", credential)
	defer clientSession.Cancel()
	signed, err := RenewSessionCredential(clientSession, "legacy-renewal", false, nil)
	if err != nil {
		return nil, err
	}
	return ParseByJwt(ctx, signed)
}

// Fills the network's live set with count new sign-in sessions.
func legacyRenewalTestSignIns(t testing.TB, ctx context.Context, networkId server.Id, count int) {
	t.Helper()
	now := server.NowUtc()
	for range count {
		if _, err := RegisterNetworkSession(ctx, sessionFixtureCredential(networkId, now), "password", nil, false, now); err != nil {
			t.Fatal(err)
		}
	}
}

// The network's legacy network token: a sign-in from before sessions, which
// carries no session.
func legacyRenewalTestNetworkToken(t testing.TB, network *testingStateRefusalNetwork) *ByJwt {
	t.Helper()
	credential := NewByJwt(network.networkId, network.userId, "legacy-renewal", false, false)
	if credential.SessionId != nil {
		t.Fatal("the legacy token carries a session")
	}
	return credential
}

// Root cause: at an enforced live cap that is full, a legacy network token's
// first renewal was refused 409 session_limit_reached. It is admitted on the
// session its lineage derives, which the cap does not count.
func TestLegacyNetworkTokenFirstRenewalIsAdmittedAtAFullEnforcedCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 2, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		legacyRenewalTestSignIns(t, ctx, network.networkId, 2)
		legacy := legacyRenewalTestNetworkToken(t, network)
		derived := LegacySessionId(legacy, server.NewId())
		refusedBefore := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindSignin, "live"))
		wouldBefore := testutil.ToFloat64(sessionCapWouldRefuse.WithLabelValues(SessionKindSignin, "live"))

		renewed, err := legacyRenewalTestRenew(t, ctx, legacy)
		if err != nil {
			t.Fatalf("a legacy token's first renewal at a full enforced cap was refused: %v", err)
		}
		if renewed.SessionId == nil || *renewed.SessionId != derived {
			t.Fatalf("the renewal carries session %v, want its lineage's %s", renewed.SessionId, derived)
		}
		if live := sessionLiveMembers(t, ctx, network.networkId, "z"); len(live) != 3 || !sessionContains(live, derived) {
			t.Fatalf("live sessions %v, want the 2 sign-ins and %s", live, derived)
		}
		if !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), derived) {
			t.Fatal("the renewal's session is counted toward the cap")
		}
		if got := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindSignin, "live")) - refusedBefore; got != 0 {
			t.Errorf("counted %.0f refusals, want none", got)
		}
		if got := testutil.ToFloat64(sessionCapWouldRefuse.WithLabelValues(SessionKindSignin, "live")) - wouldBefore; got != 0 {
			t.Errorf("counted %.0f would-refusals, want none", got)
		}
	})
}

// Root cause: a legacy token's first renewal at the enforced retained-marker
// cap was refused 409 session_retention_limit_reached. It is admitted.
func TestLegacyNetworkTokenFirstRenewalIsAdmittedAtTheRetainedCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		now := server.NowUtc()
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.Eval(ctx, `for i=1,tonumber(ARGV[2]) do redis.call('ZADD',KEYS[1],ARGV[1],'retained-'..i) end;return 1`, []string{SessionKey(network.networkId, "held")}, now.Add(90*24*time.Hour).UnixMilli(), DefaultNetworkSessionSettings().RetainedLimit).Err()
		}))
		// a new sign-in is refused there
		if _, err := RegisterNetworkSession(ctx, sessionFixtureCredential(network.networkId, now), "password", nil, false, now); !isSessionCode(err, "session_retention_limit_reached") {
			t.Fatalf("a sign-in at the retained cap: %v, want session_retention_limit_reached", err)
		}
		legacy := legacyRenewalTestNetworkToken(t, network)
		renewed, err := legacyRenewalTestRenew(t, ctx, legacy)
		if err != nil {
			t.Fatalf("a legacy token's first renewal at the retained cap was refused: %v", err)
		}
		if renewed.SessionId == nil || !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), *renewed.SessionId) {
			t.Fatal("the renewal's session is not live and uncounted", renewed.SessionId)
		}
	})
}

// Root cause, the top-level client token: an app's legacy client token
// renewing at a full enforced cap was refused. It is admitted uncounted, and
// its client's exemption from the client caps never moves it into the exempt
// index, so the cap subtracts it once.
func TestLegacyClientTokenFirstRenewalIsAdmittedAtAFullEnforcedCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 1, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		legacyRenewalTestSignIns(t, ctx, network.networkId, 1)
		top := network.client(ctx, nil, true)

		renewed, err := legacyRenewalTestRenew(t, ctx, top)
		if err != nil {
			t.Fatalf("a legacy client token's first renewal at a full enforced cap was refused: %v", err)
		}
		if renewed.SessionId == nil || *renewed.SessionId != LegacySessionId(top, server.NewId()) {
			t.Fatalf("the renewal carries session %v, want its lineage's", renewed.SessionId)
		}
		sid := *renewed.SessionId
		if !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "zl"), sid) || !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), sid) {
			t.Fatal("the renewal's session is not a live, uncounted per-client lineage")
		}
		if err := UpdateSessionCapExemption(ctx, network.networkId, sid, server.NowUtc().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xz"), sid) || !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), sid) {
			t.Fatal("an exemption moved the uncounted session into the exempt index")
		}
	})
}

// Root cause, uncounted: the session a legacy token's first renewal started
// takes no slot, before or after its later renewals. Counted, as before, it
// filled the cap and the next sign-in was refused.
func TestLegacyTokenFirstRenewalNeverCountsTowardTheCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 2, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		now := server.NowUtc()
		network := newTestingStateRefusalNetwork(ctx)
		legacyRenewalTestSignIns(t, ctx, network.networkId, 1)
		renewed, err := legacyRenewalTestRenew(t, ctx, legacyRenewalTestNetworkToken(t, network))
		if err != nil {
			t.Fatal(err)
		}
		// the session's next renewal carries it, still uncounted
		again, err := legacyRenewalTestRenew(t, ctx, renewed)
		if err != nil || again.SessionId == nil || *again.SessionId != *renewed.SessionId {
			t.Fatal("the later renewal", again, err)
		}
		if !sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), *renewed.SessionId) {
			t.Fatal("the later renewal counted the session")
		}
		// one counted sign-in: the second fits, and the third is refused
		if _, err := RegisterNetworkSession(ctx, sessionFixtureCredential(network.networkId, now), "password", nil, false, now); err != nil {
			t.Fatalf("a sign-in beside the uncounted session was refused: %v", err)
		}
		if _, err := RegisterNetworkSession(ctx, sessionFixtureCredential(network.networkId, now), "password", nil, false, now); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a sign-in over the cap: %v, want session_limit_reached", err)
		}
		// the sessions list and the level sample count what the cap counts
		actor := NewLocalClientSession(ctx, "192.0.2.1:1", again)
		defer actor.Cancel()
		page, err := GetNetworkSessionsPage(actor, nil)
		if err != nil {
			t.Fatal(err)
		}
		if counts := page.Counts; counts.Live != 3 || counts.Capped != 2 || counts.Provider != 0 || counts.Signin != 3 {
			t.Fatalf("counts %+v, want 3 live and 2 capped sign-ins", *counts)
		}
		server.Raise(publishSessionIndex(ctx, network.networkId, now.Add(time.Hour), server.NewId().String()))
		count, sum := levelHistogram(t)
		if observed, complete, err := SampleSessionLevels(ctx, server.NowUtc()); err != nil || !complete || observed != 1 {
			t.Fatal("level sample", observed, complete, err)
		}
		if afterCount, afterSum := levelHistogram(t); afterCount-count != 1 || afterSum-sum != 2 {
			t.Fatalf("the level sample observed %d networks with %.0f sessions, want 1 with 2", afterCount-count, afterSum-sum)
		}
	})
}

// Adjacent: a tagged token whose session left the live set (the store lost
// it) starts its session again, and that renewal is counted: at a full
// enforced cap it is refused. Renewals register with the legacy kind whatever
// they carry, so Flag 4 keys on the presented token carrying no session.
func TestTaggedTokenRenewalThatStartsItsSessionIsRefusedAtAFullEnforcedCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 2, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		now := server.NowUtc()
		network := newTestingStateRefusalNetwork(ctx)
		tagged := network.sessionCredential()
		tagged.ExpiresAt = sessionFixtureCredential(network.networkId, now).ExpiresAt
		if _, err := RegisterNetworkSession(ctx, tagged, "password", nil, false, now); err != nil {
			t.Fatal(err)
		}
		sid := *tagged.SessionId
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			if err := r.ZRem(ctx, SessionKey(network.networkId, "z"), sid.String()).Err(); err != nil {
				return err
			}
			if err := r.ZRem(ctx, SessionKey(network.networkId, "zi"), sid.String()).Err(); err != nil {
				return err
			}
			return r.Del(ctx, SessionKey(network.networkId, "s:"+sid.String())).Err()
		}))
		legacyRenewalTestSignIns(t, ctx, network.networkId, 2)
		refusedBefore := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindSignin, "live"))

		if _, err := legacyRenewalTestRenew(t, ctx, tagged); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a tagged renewal that starts its session at a full enforced cap: %v, want session_limit_reached", err)
		}
		if got := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindSignin, "live")) - refusedBefore; got != 1 {
			t.Errorf("counted %.0f refusals, want 1", got)
		}
		if sessionContains(sessionLiveMembers(t, ctx, network.networkId, "z"), sid) || sessionContains(sessionLiveMembers(t, ctx, network.networkId, "xu"), sid) {
			t.Fatal("the refused renewal's session is live or uncounted")
		}
	})
}

// Adjacent: a new sign-in at a full enforced cap is still refused, beside a
// legacy token's uncounted renewal. Sign-ins mint through MintNetworkSession,
// as every password, SSO, wallet and verification sign-in does.
func TestSignInAtAFullEnforcedCapIsRefusedBesideALegacyRenewal(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 2, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		signIn := func() error {
			_, err := MintNetworkSession(ctx, NewByJwt(network.networkId, network.userId, "sign-in", false, false), "password")
			return err
		}
		for range 2 {
			if err := signIn(); err != nil {
				t.Fatal(err)
			}
		}
		if err := signIn(); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a sign-in at the full cap: %v, want session_limit_reached", err)
		}
		if _, err := legacyRenewalTestRenew(t, ctx, legacyRenewalTestNetworkToken(t, network)); err != nil {
			t.Fatalf("a legacy token's first renewal at the full cap was refused: %v", err)
		}
		if err := signIn(); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a sign-in beside the legacy renewal: %v, want session_limit_reached", err)
		}
		if live := sessionLiveMembers(t, ctx, network.networkId, "z"); len(live) != 3 {
			t.Fatalf("%d live sessions, want the 2 sign-ins and the legacy renewal's", len(live))
		}
	})
}

// Adjacent: a code sign-in follows its own rule (decision 2): each redemption
// is a new, independent session, counted toward the cap and refused at an
// enforced one, even when the code was created by a legacy token's renewed
// session, which itself takes no slot.
func TestCodeSignInIsCountedBesideALegacyRenewal(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 2, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		now := server.NowUtc()
		network := newTestingStateRefusalNetwork(ctx)
		creator, err := legacyRenewalTestRenew(t, ctx, legacyRenewalTestNetworkToken(t, network))
		if err != nil {
			t.Fatal(err)
		}
		redeem := func() error {
			_, err := RegisterNetworkSession(ctx, sessionFixtureCredential(network.networkId, now), MintKindAuthCode, creator.SessionId, true, now)
			return err
		}
		for range 2 {
			if err := redeem(); err != nil {
				t.Fatalf("a code sign-in under the cap was refused: %v", err)
			}
		}
		refusedBefore := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindCode, "live"))
		if err := redeem(); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a code sign-in at the full cap: %v, want session_limit_reached", err)
		}
		if got := testutil.ToFloat64(sessionCapRefused.WithLabelValues(SessionKindCode, "live")) - refusedBefore; got != 1 {
			t.Errorf("counted %.0f code refusals, want 1", got)
		}
		if codes := sessionLiveMembers(t, ctx, network.networkId, "zco"); len(codes) != 2 {
			t.Fatalf("%d live code sessions, want 2", len(codes))
		}
		// the creator's session is the only uncounted one
		if uncounted := sessionLiveMembers(t, ctx, network.networkId, "xu"); len(uncounted) != 1 || uncounted[0] != creator.SessionId.String() {
			t.Fatalf("uncounted sessions %v, want only the creator's %s", uncounted, creator.SessionId)
		}
	})
}

// The boundary of "top-level": a child client's legacy token carries its
// root's lineage, and when its renewal starts that session it is counted as
// before, so at a full enforced cap it is refused.
func TestChildClientLegacyRenewalIsCountedAtAFullEnforcedCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetSessionCapPolicy(SessionCapPolicy{Live: 1, Retained: DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		ctx := t.Context()
		network := newTestingStateRefusalNetwork(ctx)
		legacyRenewalTestSignIns(t, ctx, network.networkId, 1)
		top := network.client(ctx, nil, true)
		child := network.client(ctx, top.ClientId, true)
		if _, err := legacyRenewalTestRenew(t, ctx, child); !isSessionCode(err, "session_limit_reached") {
			t.Fatalf("a child's legacy renewal at a full enforced cap: %v, want session_limit_reached", err)
		}
	})
}
