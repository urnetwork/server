//go:build sidecar_pending

package model

// QD-1622 (main-merge-server-session-cap-enrollments), on MG0 and MG1: an auth
// key's enrollment is its client's session, freed by the client's removal and
// counted by the session cap only while the client lives, and a top-level
// client that declares no egress is exempt from the cap for its life, as it is
// from the client limits (§20.8, owner decision 4). Every client is minted as
// production mints it, through EnrollNetworkClient or AuthNetworkClient. MG0
// holds the owner row and MG1 the auth keys, so these run under -tags
// sidecar_pending, through .stack/server-test.sh.

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A preview network whose owner made an auth key, as `ur` enrolls sidecars
// with.
type sessionCapEnrollFixture struct {
	*clientOwnerFixture
	authKey string
}

func newSessionCapEnrollFixture(t testing.TB, args *CreateAuthKeyArgs) *sessionCapEnrollFixture {
	t.Helper()
	owner := newClientOwnerFixture(t)
	owner.pushPreview(t)
	created, err := CreateAuthKey(args, owner.root)
	if err != nil || created.Error != nil || created.AuthKey == "" {
		t.Fatalf("create auth key: %v %+v", err, created)
	}
	return &sessionCapEnrollFixture{clientOwnerFixture: owner, authKey: created.AuthKey}
}

// Enrolls a sidecar that declares no egress, or not, with the marks the daemon
// always sends.
func (self *sessionCapEnrollFixture) enroll(t testing.TB, declaresNoEgress bool) (*NetworkEnrollResult, error) {
	t.Helper()
	clientPublicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return EnrollNetworkClient(self.ctx, &NetworkEnrollArgs{
		AuthKey:          self.authKey,
		ClientPublicKey:  clientPublicKey,
		DeviceSpec:       "test",
		DeclaresNoEgress: declaresNoEgress,
		AdminRefused:     true,
		StrictExp:        true,
	}, "192.0.2.9:1")
}

// The enrolled client and its token's claims, which carry its session.
func (self *sessionCapEnrollFixture) requireEnrolled(t testing.TB, declaresNoEgress bool) (server.Id, *session.ByJwt) {
	t.Helper()
	result, err := self.enroll(t, declaresNoEgress)
	if err != nil {
		t.Fatal("enroll", err)
	}
	claims, err := session.ParseByJwt(self.ctx, result.ByClientJwt)
	if err != nil || claims.SessionId == nil {
		t.Fatal("the enrollment's token carries no session", err)
	}
	return result.ClientId, claims
}

// Mints a sign-in of the network's owner, which the cap counts.
func (self *sessionCapEnrollFixture) signIn() error {
	_, err := session.MintNetworkSession(self.ctx, session.NewByJwt(self.networkId, self.userId, "session-cap", false, false), "password")
	return err
}

func sessionLimitReached(err error) bool {
	var refusal *session.SessionError
	return errors.As(err, &refusal) && refusal.Code == "session_limit_reached"
}

// The session's score in the live set, its acceptance horizon, and in the
// exempt index; zero where it has none.
func sessionCapScores(t testing.TB, ctx context.Context, networkId server.Id, sessionId server.Id) (live int64, exempt int64) {
	t.Helper()
	server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		for _, read := range []struct {
			suffix string
			score  *int64
		}{{suffix: "z", score: &live}, {suffix: "xz", score: &exempt}} {
			value, err := r.ZScore(ctx, session.SessionKey(networkId, read.suffix), sessionId.String()).Result()
			if errors.Is(err, server.RedisNil) {
				continue
			}
			if err != nil {
				return err
			}
			*read.score = int64(value)
		}
		return nil
	}))
	return
}

// urnetwork_session_cap_would_refuse_total for the kind and cap.
func sessionCapWouldRefuseCount(t testing.TB, kind string, capacity string) float64 {
	t.Helper()
	for _, metric := range gatheredSessionMetrics(t, "urnetwork_session_cap_would_refuse_total") {
		if metricLabel(metric, "kind") == kind && metricLabel(metric, "cap") == capacity {
			return metric.GetCounter().GetValue()
		}
	}
	return 0
}

// An enrollment's session is its client's: registered as auth_key_client,
// indexed with the API key clients' and counted by the cap while its client
// lives. Its client's removal frees it with no marker, and the cap counts it
// no more. It was a sign-in, which no removal frees.
func TestEnrollmentSessionIsFreedAndUncountedAfterItsRemoval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10})
		ctx := self.ctx
		clientId, claims := self.requireEnrolled(t, false)
		connect.AssertEqual(t, sessionCapKind(t, ctx, self.networkId, *claims.SessionId), session.MintKindAuthKeyClient)
		if !sessionCapMembers(t, ctx, self.networkId, "za")[*claims.SessionId] || sessionCapMembers(t, ctx, self.networkId, "zi")[*claims.SessionId] {
			t.Fatal("the enrollment's session is not indexed as its client's")
		}
		if sessionCapMembers(t, ctx, self.networkId, "xz")[*claims.SessionId] {
			t.Fatal("a sidecar that declares egress is exempt")
		}
		// the enrollment's session is the network's one live session: a cap of
		// one refuses a sign-in
		connect.AssertEqual(t, len(sessionCapMembers(t, ctx, self.networkId, "z")), 1)
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 1, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		if err := self.signIn(); !sessionLimitReached(err) {
			t.Fatal("the cap did not count the enrollment", err)
		}

		before := sessionFreedCount(t, session.SessionFreePathRemoveClient)
		removed, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, self.root)
		if err != nil || removed.Error != nil {
			t.Fatal(removed, err)
		}
		waitSessionFreed(t, ctx, self.networkId, *claims.SessionId)
		if sessionCapMembers(t, ctx, self.networkId, "held")[*claims.SessionId] || sessionCapMembers(t, ctx, self.networkId, "za")[*claims.SessionId] {
			t.Fatal("the freed enrollment kept its retained reservation or its index entry")
		}
		if err := session.CheckSession(ctx, self.networkId, *claims.SessionId); err != nil {
			t.Fatal("the free wrote a marker", err)
		}
		connect.AssertEqual(t, sessionFreedCount(t, session.SessionFreePathRemoveClient)-before, 1.0)
		if err := self.signIn(); err != nil {
			t.Fatal("the cap still counts the removed enrollment", err)
		}
	})
}

// The case QD-1622 names: an ephemeral sidecar's enrollment, reaped at its
// close (POST /sidecar/close, ReapEphemeralClient), frees its session, so a
// network that enrolls and closes sidecars all day keeps none of their
// sessions live.
func TestEphemeralEnrollmentReapFreesItsSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		// an ephemeral key enrolls once the network has its base 1
		defer Testing_SetNetworkEnrollHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return true, nil
		})()
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10, Ephemeral: true})
		ctx := self.ctx
		for range 3 {
			clientId, claims := self.requireEnrolled(t, false)
			connect.AssertEqual(t, liveSessionCount(t, ctx, self.networkId), int64(1))
			reaped, err := ReapEphemeralClient(ctx, clientId)
			if err != nil || !reaped {
				t.Fatal("reap", reaped, err)
			}
			waitSessionFreed(t, ctx, self.networkId, *claims.SessionId)
		}
		connect.AssertEqual(t, liveSessionCount(t, ctx, self.networkId), int64(0))
	})
}

// A sidecar that declares no egress is exempt from the session cap for its
// life, as it is from the client limits (§20.8): its enrollment is admitted at
// an enforced cap, where one that declares egress is refused and mints
// nothing, its session is exempt until its horizon, and its refresh, a mint of
// its own session, records the exemption until the new horizon.
func TestNoEgressEnrollmentIsExemptFromTheSessionCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10})
		ctx := self.ctx
		if err := self.signIn(); err != nil {
			t.Fatal(err)
		}
		// the sign-in fills a cap of one
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 1, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		clientCount := countNetworkClients(self.clientOwnerFixture)
		if _, err := self.enroll(t, false); !sessionLimitReached(err) {
			t.Fatal("an enrollment that declares egress at the cap", err)
		}
		connect.AssertEqual(t, countNetworkClients(self.clientOwnerFixture), clientCount)

		clientId, claims := self.requireEnrolled(t, true)
		live, exempt := sessionCapScores(t, ctx, self.networkId, *claims.SessionId)
		if live == 0 || exempt != live {
			t.Fatal("the no-egress sidecar's session is exempt until", exempt, "not its horizon", live)
		}

		sidecarSession := session.NewLocalClientSession(ctx, "192.0.2.2:1", claims)
		defer sidecarSession.Cancel()
		signed, err := session.RenewSessionCredential(sidecarSession, "owner-"+self.networkId.String(), false, nil)
		if err != nil {
			t.Fatal("refresh", err)
		}
		renewed, err := session.ParseByJwt(ctx, signed)
		if err != nil || renewed.SessionId == nil || *renewed.SessionId != *claims.SessionId || renewed.ClientId == nil || *renewed.ClientId != clientId {
			t.Fatal("the refresh's session", err)
		}
		renewedLive, renewedExempt := sessionCapScores(t, ctx, self.networkId, *claims.SessionId)
		if renewedLive < live || renewedExempt != renewedLive {
			t.Fatal("the refresh recorded the exemption until", renewedExempt, "not the horizon", renewedLive)
		}
		// the sign-in still fills the cap alone
		if err := self.signIn(); !sessionLimitReached(err) {
			t.Fatal("the cap counted the no-egress sidecar", err)
		}
	})
}

// The arguments of a sidecar's own mint with the no-egress declaration, which
// needs strict_exp (QD-1699), so its network must be in preview.
func noEgressSidecarArgs() *AuthNetworkClientArgs {
	return &AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", DeclaresNoEgress: true, StrictExp: true}
}

// Lists the network in preview_networks, where strict_exp clients exist.
func (self *sessionCapTestNetwork) pushPreview(t testing.TB) {
	t.Helper()
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", self.networkId)))
}

// QD-1699: a top-level mint that declares no egress without strict_exp is
// refused and leaves no client and no session, on any credential, while the
// same mint with strict_exp is admitted and exempt from the session cap for its
// life. A client made before the rule keeps its marks at a re-auth, and its
// session counts.
func TestTopLevelNoEgressMintNeedsStrictExp(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		network.pushPreview(t)
		clientCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, network.networkId).Scan(&count))
			})
			return
		}
		sessions := liveSessionCount(t, ctx, network.networkId)
		for _, caller := range []*session.ClientSession{network.signin, network.apiKeySession} {
			for _, args := range []*AuthNetworkClientArgs{
				{Description: "sidecar", DeviceSpec: "test", DeclaresNoEgress: true},
				{Description: "sidecar", DeviceSpec: "test", DeclaresNoEgress: true, AdminRefused: true},
			} {
				result, err := AuthNetworkClient(args, caller)
				if err != nil || result == nil || result.Error == nil || result.Error.Message != clientNoEgressStrictExpMessage ||
					result.ClientId != nil || result.ByClientJwt != nil {
					t.Fatalf("a no-egress mint without strict_exp: %+v %v", result, err)
				}
			}
		}
		if clients, now := clientCount(), liveSessionCount(t, ctx, network.networkId); clients != 0 || now != sessions {
			t.Fatal("the refused mints left clients", clients, "and sessions", now, "of", sessions)
		}

		strict, strictClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(noEgressSidecarArgs(), network.apiKeySession)
		})
		if live, exempt := sessionCapScores(t, ctx, network.networkId, *strictClaims.SessionId); live == 0 || exempt != live {
			t.Fatal("the strict client's session is exempt until", exempt, "not its horizon", live)
		}

		// a client whose row holds the declaration alone, as one minted before
		// the rule, is not exempt, whichever path records it
		var exemptForLife bool
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET strict_exp = false WHERE client_id = $1`, strict))
			var err error
			exemptForLife, err = clientCapExemptForLifeInTx(ctx, tx, strict)
			server.Raise(err)
		})
		if exemptForLife {
			t.Fatal("a no-egress client without strict_exp is exempt")
		}
		server.Raise(session.UpdateSessionCapExemption(ctx, network.networkId, *strictClaims.SessionId, time.Time{}))
		mirrorClientCapSessionExemption(ctx, network.networkId, strict, false, false)
		if _, exempt := sessionCapScores(t, ctx, network.networkId, *strictClaims.SessionId); exempt != 0 {
			t.Fatal("the mirror recorded an exemption until", exempt)
		}
		// and a re-auth of it is no new mint
		renewed, err := AuthNetworkClient(&AuthNetworkClientArgs{ClientId: &strict, Description: "sidecar", DeviceSpec: "test"}, network.apiKeySession)
		if err != nil || renewed.Error != nil || renewed.ClientId == nil || *renewed.ClientId != strict {
			t.Fatalf("the earlier client's re-auth: %+v %v", renewed, err)
		}
	})
}

// A top-level client an API key mints with the no-egress declaration is
// exempt too, the client the create cap's count skips; a child of it carries
// its session and keeps the exemption; at an enforced cap such a client is
// admitted where one that declares egress is refused.
func TestNoEgressTopLevelClientIsExemptFromTheSessionCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		network.pushPreview(t)
		declared, declaredClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(noEgressSidecarArgs(), network.apiKeySession)
		})
		_, plainClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(&AuthNetworkClientArgs{Description: "client", DeviceSpec: "test"}, network.apiKeySession)
		})
		live, exempt := sessionCapScores(t, ctx, network.networkId, *declaredClaims.SessionId)
		if live == 0 || exempt != live {
			t.Fatal("the declared client's session is exempt until", exempt, "not its horizon", live)
		}
		if _, plainExempt := sessionCapScores(t, ctx, network.networkId, *plainClaims.SessionId); plainExempt != 0 {
			t.Fatal("a client that declares egress is exempt")
		}
		// the create cap's count skips the same client: the plain one alone
		var counted int
		server.Tx(ctx, func(tx server.PgTx) {
			counted = countNetworkActiveTopLevelClients(ctx, tx, network.networkId, 10, 10)
		})
		connect.AssertEqual(t, counted, 1)

		// a child carries its root's session, and its mint keeps the exemption
		declaredSession := session.NewLocalClientSession(ctx, "192.0.2.2:1", declaredClaims)
		defer declaredSession.Cancel()
		_, childClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(&AuthNetworkClientArgs{SourceClientId: &declared, Description: "window", DeviceSpec: "test", DeclaresNoEgress: true}, declaredSession)
		})
		connect.AssertEqual(t, *childClaims.SessionId, *declaredClaims.SessionId)
		if _, childExempt := sessionCapScores(t, ctx, network.networkId, *declaredClaims.SessionId); childExempt == 0 {
			t.Fatal("a child's mint cleared its root's exemption")
		}

		// the sign-in and the plain client fill the cap
		connect.AssertEqual(t, liveSessionCount(t, ctx, network.networkId), int64(3))
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 2, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true})()
		_, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "client", DeviceSpec: "test"}, network.apiKeySession)
		if !sessionLimitReached(err) {
			t.Fatal("a client that declares egress at the cap", err)
		}
		_, lateClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(noEgressSidecarArgs(), network.apiKeySession)
		})
		if _, lateExempt := sessionCapScores(t, ctx, network.networkId, *lateClaims.SessionId); lateExempt == 0 {
			t.Fatal("a declared client admitted at the cap is counted")
		}
	})
}

// A write of a client's intent state records the client cap predicate on its
// own session again (mirrorClientCapSessionExemption): a declared no-egress
// client stays exempt for its life whatever its intent state says, where a
// client with neither declaration nor exempt intent state loses an exemption.
func TestIntentStateKeepsANoEgressClientExempt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		network := newSessionCapTestNetwork(t, ctx)
		network.pushPreview(t)
		declared, declaredClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(noEgressSidecarArgs(), network.apiKeySession)
		})
		plain, plainClaims := sessionCapTestClient(t, ctx, func() (*AuthNetworkClientResult, error) {
			return AuthNetworkClient(&AuthNetworkClientArgs{Description: "client", DeviceSpec: "test"}, network.apiKeySession)
		})
		now := server.NowUtc()
		presence := 2 * time.Minute
		// each connects with intent and is pending, then fails qualification
		for _, clientId := range []server.Id{declared, plain} {
			if result := connectProviderIntentAt(ctx, network.networkId, clientId, presence, now); result.State.Status != ProviderIntentStatusPending {
				t.Fatal("the intent connection's state", result.State)
			}
		}
		if _, plainExempt := sessionCapScores(t, ctx, network.networkId, *plainClaims.SessionId); plainExempt != now.Add(presence).UnixMilli() {
			t.Fatal("a pending provider is exempt until", plainExempt)
		}
		for _, clientId := range []server.Id{declared, plain} {
			testingSetProviderIntentState(t, ctx, network.networkId, clientId, &ProviderIntentState{
				Status:      ProviderIntentStatusNormal,
				AttemptTime: now,
				CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
			}, presence, now)
		}
		if _, plainExempt := sessionCapScores(t, ctx, network.networkId, *plainClaims.SessionId); plainExempt != 0 {
			t.Fatal("a failed provider is exempt")
		}
		live, exempt := sessionCapScores(t, ctx, network.networkId, *declaredClaims.SessionId)
		if live == 0 || exempt != live {
			t.Fatal("the declared client's session is exempt until", exempt, "not its horizon", live)
		}
		// a presence refresh finds the recorded end far off and records nothing
		if observed := observeProviderIntentAt(ctx, network.networkId, declared, presence, now.Add(time.Minute)); observed == nil {
			t.Fatal("the presence refresh")
		}
		if _, again := sessionCapScores(t, ctx, network.networkId, *declaredClaims.SessionId); again != live {
			t.Fatal("a presence refresh moved the exemption to", again)
		}
	})
}

// With the cap not enforced, as main ships it until MG0's Gn-out, no
// enrollment is refused: one over the cap is admitted and counted as a mint
// the cap would refuse, and a no-egress one, exempt, is not.
func TestDarkSessionCapAdmitsEveryEnrollment(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		self := newSessionCapEnrollFixture(t, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 10})
		if err := self.signIn(); err != nil {
			t.Fatal(err)
		}
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: 1, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: false})()
		before := sessionCapWouldRefuseCount(t, session.SessionKindClient, "live")
		self.requireEnrolled(t, false)
		connect.AssertEqual(t, sessionCapWouldRefuseCount(t, session.SessionKindClient, "live")-before, 1.0)
		self.requireEnrolled(t, true)
		connect.AssertEqual(t, sessionCapWouldRefuseCount(t, session.SessionKindClient, "live")-before, 1.0)
		connect.AssertEqual(t, liveSessionCount(t, self.ctx, self.networkId), int64(3))
	})
}
