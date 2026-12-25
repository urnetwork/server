package oauth

// Visitors paying at the TLS edge, the issuer's half (charge_grant.go; owner decisions 812, 813): the grant minted at
// consent verifies under sidecar's verifier with the issuer's chg- keys and under no other set's key; it waits sealed,
// so no address is stored in the clear; a sign-in renews the grant under its id; a revoke sets the edge's mark until
// the grant's expiry and asks for consent again; a revoke between consent and redemption wins; two sign-ins at once
// share one grant; with no key or no address accept_charge is refused, closed; and the two routes answer only a
// person about its own sign-ins.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// An accounts site whose visitors pay as visitorPays says, and a visitor of another network signed in from
// testEdgeVisitorAddr.
type testChargeSite struct {
	source        *testEdgeLoginSource
	siteNetworkId server.Id
	origin        string
	visitor       *AuthorizingUser
}

func newTestChargeSite(t testing.TB, ctx context.Context, visitorPays protocol.AclVisitorPays) *testChargeSite {
	t.Helper()
	source := installTestEdgeLoginSource(t)
	siteNetworkId, _ := testEdgeNetwork(t, ctx)
	_, visitor := testEdgeNetwork(t, ctx)
	origin := source.add("shop.net1.root.example", siteNetworkId, "shop", false)
	source.setEndpoint(siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, visitorPays))
	return &testChargeSite{source: source, siteNetworkId: siteNetworkId, origin: origin, visitor: visitor}
}

func (self *testChargeSite) setVisitorPays(visitorPays protocol.AclVisitorPays) {
	self.source.setEndpoint(self.siteNetworkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, visitorPays))
}

// A consent of the visitor's with accept_charge as given: its code.
func (self *testChargeSite) consent(t testing.TB, ctx context.Context, acceptCharge *bool) string {
	t.Helper()
	request := testEdgeRequest(self.origin, "nonce")
	request.AcceptCharge = acceptCharge
	code, err := Authorize(ctx, request, self.visitor)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// A consent that accepts the charge, and its redemption: the token response.
func (self *testChargeSite) signIn(t testing.TB, ctx context.Context) *EdgeTokenResponse {
	t.Helper()
	accepted := true
	response, err := testEdgeRedeem(ctx, self.origin, self.consent(t, ctx, &accepted))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// The issuer's chg- public keys as tlsedge reads them: the document warpctl writes beside auth.yml
// (oauth-jwks-chg.json), parsed by sidecar.
func testChargeVerifierKeys(t testing.TB) *sidecar.TlsChargeGrantKeys {
	t.Helper()
	document, err := json.Marshal(&PublicJwksDocument{Issuer: Issuer(), Keys: PublicJwks(SignerKeySetCharge).Keys})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := sidecar.ParseTlsChargeGrantKeys(document)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// The seal an unredeemed code's row holds, nil for none.
func testChargeSeal(t testing.TB, ctx context.Context, code string) (seal []byte) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT charge_grant_seal FROM oauth_authorization_code WHERE code_hash = $1`, tokenHash(code)).Scan(&seal))
	})
	return
}

// The grant's mark's remaining life, 0 for none.
func testChargeMarkTtl(t testing.TB, ctx context.Context, grantId sidecar.Id) (ttl time.Duration) {
	t.Helper()
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		ttl, err = r.PTTL(ctx, sidecar.TlsChargeRevokedKey(grantId)).Result()
		server.Raise(err)
	})
	if ttl < 0 {
		return 0
	}
	return
}

// A person's network credential, as GET /oauth/charge-grants takes it.
func testChargeSession(ctx context.Context, user *AuthorizingUser) *session.ClientSession {
	return session.Testing_CreateClientSession(ctx, session.NewByJwt(user.NetworkId, user.UserId, "edge", false, false))
}

// The grant a consent mints is sidecar's TlsChargeGrant: under the issuer's chg- key, it verifies with the keys as
// tlsedge loads them, and names the visitor, its network, the endpoint, the visitor's /32 or /64 and visitors_pay, for
// 30 days. The redemption answers that grant beside the ID token and clears the code's seal.
func TestChargeGrantMintedAtConsentVerifiesUnderTheSidecarFormat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		keys := installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		site.visitor.ClientAddr = netip.MustParseAddr("2001:db8:7:8:9:a:b:c")

		accepted := true
		code := site.consent(t, ctx, &accepted)
		chargeGrant, ok := openChargeGrant(code, testChargeSeal(t, ctx, code))
		if !ok {
			t.Fatal("the code's seal does not open under the code")
		}
		now := server.NowUtc()
		claims, err := sidecar.VerifyTlsChargeGrant(chargeGrant, testChargeVerifierKeys(t), now, nil)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, claims.Issuer, testIssuer)
		connect.AssertEqual(t, server.Id(claims.UserId), site.visitor.UserId)
		connect.AssertEqual(t, server.Id(claims.NetworkId), site.visitor.NetworkId)
		connect.AssertEqual(t, claims.ClientId == nil, true)
		connect.AssertEqual(t, server.Id(claims.EndpointNetworkId), site.siteNetworkId)
		connect.AssertEqual(t, claims.Host, "shop.net1.root.example")
		connect.AssertEqual(t, claims.Port, 443)
		connect.AssertEqual(t, claims.Prefix, "2001:db8:7:8::/64")
		connect.AssertEqual(t, claims.VisitorPays, sidecar.TlsChargeVisitorPaysAsk)
		connect.AssertEqual(t, claims.ExpireAt-claims.IssuedAt, int64((30 * 24 * time.Hour).Seconds()))
		connect.AssertEqual(t, sidecar.TlsChargeGrantPrefixContains(claims.Prefix, site.visitor.ClientAddr), true)
		header, _, _ := strings.Cut(chargeGrant, ".")
		headerBytes, err := base64.RawURLEncoding.DecodeString(header)
		if err != nil || !strings.Contains(string(headerBytes), keys.charge.Kid) {
			t.Fatalf("the grant's header does not name the chg- key")
		}

		response, err := testEdgeRedeem(ctx, site.origin, code)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, response.ChargeGrant, chargeGrant)
		connect.AssertEqual(t, len(testChargeSeal(t, ctx, code)), 0)
		if _, err := VerifyEdgeIdToken(response.IdToken, site.origin, "nonce", now); err != nil {
			t.Fatal(err)
		}
		grants := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, now)
		if len(grants) != 1 || grants[0].GrantId != server.Id(claims.GrantId) || !grants[0].ExpireTime.Equal(claims.ExpireTime()) ||
			grants[0].VisitorPays != sidecar.TlsChargeVisitorPaysAsk || grants[0].Host != claims.Host || grants[0].EndpointNetworkId != site.siteNetworkId {
			t.Fatalf("the grant's row %+v", grants)
		}
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin).AcceptCharge, true)

		// a visitor with no IPv6 address gets its /32
		site.visitor.ClientAddr = testEdgeVisitorAddr
		response = site.signIn(t, ctx)
		claims, err = sidecar.VerifyTlsChargeGrant(response.ChargeGrant, testChargeVerifierKeys(t), now, nil)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, claims.Prefix, "198.51.100.7/32")
	})
}

// No other set's key verifies a grant: the same claims signed under the id- key, or under any key that is not the
// set's, are refused, and a key document naming another set's key is not a chg- set at all.
func TestChargeGrantAnotherSetsKeyVerifiesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		keys := installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED)
		chargeGrant := site.signIn(t, ctx).ChargeGrant
		verifierKeys := testChargeVerifierKeys(t)
		now := server.NowUtc()
		claims, err := sidecar.VerifyTlsChargeGrant(chargeGrant, verifierKeys, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, claims.VisitorPays, sidecar.TlsChargeVisitorPaysRequired)

		// the pairs of the other sets, as a forger holding one would sign
		others := []*SignerKey{keys.mcp, keys.admin, keys.service, keys.id}
		for _, other := range others {
			// under its own kid, which the chg- set does not hold, and signed by it under the chg- key's kid
			for _, kid := range []string{other.Kid, keys.charge.Kid} {
				forged := testSignChargeGrantUnchecked(t, claims, kid, other)
				if _, err := sidecar.VerifyTlsChargeGrant(forged, verifierKeys, now, nil); !errors.Is(err, sidecar.ErrTlsChargeGrantRefused) {
					t.Fatalf("a grant signed by %s under %s: %v", other.Kid, kid, err)
				}
			}
			document, err := json.Marshal(&PublicJwksDocument{Issuer: testIssuer, Keys: []*Jwk{NewSignerPairJwk(other.PairPublicKey())}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sidecar.ParseTlsChargeGrantKeys(document); !errors.Is(err, sidecar.ErrTlsChargeGrantKeysRefused) {
				t.Fatalf("a document of %s loads as chg- keys: %v", other.Kid, err)
			}
		}
	})
}

// claims signed by key, which is no chg- key, with kid in its header: what a forger holding another set's key makes.
// The key signs under its own chg- styled kid, which sidecar's signer requires, and the header then names kid.
func testSignChargeGrantUnchecked(t testing.TB, claims *sidecar.TlsChargeGrantClaims, kid string, key *SignerKey) string {
	t.Helper()
	thumbprint, err := SignerPairKid(&key.RsaKey.PublicKey, key.MlDsaKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	ownKid := SignerKeySetCharge.KidPrefix() + thumbprint
	signed, err := sidecar.SignTlsChargeGrant(claims, ownKid, chargeGrantPair(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	header, rest, _ := strings.Cut(signed, ".")
	headerBytes, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	headerBytes = bytes.Replace(headerBytes, []byte(ownKid), []byte(kid), 1)
	return base64.RawURLEncoding.EncodeToString(headerBytes) + "." + rest
}

// What api stores of a consent holds no address in the clear: the seal holds neither the address, its prefix nor any
// part of the grant, and opens only under its own code; the grant's row has no address column, and none of its values
// names the address or the prefix.
func TestChargeGrantSealHoldsNoAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		site.visitor.ClientAddr = netip.MustParseAddr("2001:db8:aa:bb:1:2:3:4")
		accepted := true
		code := site.consent(t, ctx, &accepted)
		seal := testChargeSeal(t, ctx, code)
		chargeGrant, ok := openChargeGrant(code, seal)
		if !ok {
			t.Fatal("the seal does not open")
		}
		addr := site.visitor.ClientAddr
		prefix, _ := sidecar.TlsChargeGrantPrefix(addr)
		payload := strings.Split(chargeGrant, ".")[1]
		for _, secret := range [][]byte{[]byte(addr.String()), []byte(prefix), addr.AsSlice()[:8], []byte(payload), []byte(chargeGrant)} {
			if bytes.Contains(seal, secret) {
				t.Fatalf("the seal holds %q in the clear", secret)
			}
		}
		connect.AssertEqual(t, seal[0], byte(chargeGrantSealVersion))
		if _, ok := openChargeGrant(code+"x", seal); ok {
			t.Fatal("another code opens the seal")
		}
		tampered := bytes.Clone(seal)
		tampered[len(tampered)-1] ^= 1
		if _, ok := openChargeGrant(code, tampered); ok {
			t.Fatal("a changed seal opens")
		}
		other := bytes.Clone(seal)
		other[0] = chargeGrantSealVersion + 1
		if _, ok := openChargeGrant(code, other); ok {
			t.Fatal("a seal of another version opens")
		}

		if _, err := testEdgeRedeem(ctx, site.origin, code); err != nil {
			t.Fatal(err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT column_name, data_type
				FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'network_tls_charge_grant'
			`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var column, dataType string
					server.Raise(result.Scan(&column, &dataType))
					if dataType == "inet" || dataType == "cidr" || strings.Contains(column, "prefix") || strings.Contains(column, "addr") || strings.HasSuffix(column, "_ip") {
						t.Errorf("%s (%s) reads as an address", column, dataType)
					}
				}
			})
			var rows string
			server.Raise(conn.QueryRow(ctx, `SELECT json_agg(charge_grant)::text FROM network_tls_charge_grant charge_grant`).Scan(&rows))
			for _, secret := range []string{addr.String(), prefix, "2001:db8:aa"} {
				if strings.Contains(rows, secret) {
					t.Fatalf("the grant's row holds %q", secret)
				}
			}
		})
	})
}

// Each sign-in renews the visitor's grant under its id, from wherever the visitor is: a new prefix, a later expiry, the
// same issue time. A revoked grant's id never comes back: the next sign-in draws a new one.
func TestChargeGrantRenewalKeepsTheId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED)
		verifierKeys := testChargeVerifierKeys(t)
		now := server.NowUtc()
		first, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, verifierKeys, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		before := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, now)[0]

		// the visitor moved: the remembered consent renews without accept_charge stated, at its new address
		site.visitor.ClientAddr = netip.MustParseAddr("203.0.113.9")
		code := site.consent(t, ctx, nil)
		response, err := testEdgeRedeem(ctx, site.origin, code)
		if err != nil {
			t.Fatal(err)
		}
		second, err := sidecar.VerifyTlsChargeGrant(response.ChargeGrant, verifierKeys, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, second.GrantId, first.GrantId)
		connect.AssertEqual(t, second.Prefix, "203.0.113.9/32")
		after := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, now)
		if len(after) != 1 || !after[0].IssueTime.Equal(before.IssueTime) || after[0].ExpireTime.Before(before.ExpireTime) || !after[0].RenewTime.After(before.RenewTime) {
			t.Fatalf("the renewed row %+v from %+v", after, before)
		}

		grantId := server.Id(first.GrantId)
		if _, err := model.RevokeTlsChargeGrants(ctx, &model.RevokeTlsChargeGrantsArgs{VisitorUserId: site.visitor.UserId, VisitorNetworkId: site.visitor.NetworkId, GrantId: &grantId}); err != nil {
			t.Fatal(err)
		}
		third, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, verifierKeys, server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if third.GrantId == first.GrantId {
			t.Fatal("a revoked grant's id came back")
		}
	})
}

// An expired, unrevoked grant keeps its history while a later consent receives a fresh id.
func TestChargeGrantConsentAfterExpiryUsesANewId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		keys := testChargeVerifierKeys(t)
		first, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, keys, server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_tls_charge_grant SET expire_time = $2 WHERE grant_id = $1`,
				server.Id(first.GrantId), server.NowUtc().Add(-time.Minute)))
		})
		accepted := true
		code := site.consent(t, ctx, &accepted)
		sealed, ok := openChargeGrant(code, testChargeSeal(t, ctx, code))
		if !ok {
			t.Fatal("consent did not seal a grant")
		}
		second, err := sidecar.VerifyTlsChargeGrant(sealed, keys, server.NowUtc(), nil)
		if err != nil || first.GrantId == second.GrantId {
			t.Fatalf("consent did not issue a fresh id after expiration: %v", err)
		}
		response, err := testEdgeRedeem(ctx, site.origin, code)
		if err != nil || response.ChargeGrant != sealed {
			t.Fatalf("redemption changed the new grant: %v", err)
		}
		rows := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())
		if len(rows) != 2 || rows[0].GrantId != server.Id(second.GrantId) || rows[1].GrantId != server.Id(first.GrantId) {
			t.Fatalf("grant history after expiration: %+v", rows)
		}
	})
}

// A revoke by grant id sets {tcr_<grant_id>} until the grant's expiry, the listing shows the grant revoked, and the
// remembered sign-in asks for accept_charge again (QD-1719); a second revoke keeps the first's time and sets the mark
// again. Another's grant id is unknown to the caller.
func TestChargeGrantRevokeSetsTheMarkUntilExpiry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		claims, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		resolved, _, err := resolveEdgeOrigin(ctx, site.origin)
		if err != nil {
			t.Fatal(err)
		}
		consentRequired := func() bool {
			result, err := describeEdgeConsent(ctx, resolved, testEdgeRequest(site.origin, "nonce"), site.visitor, "")
			if err != nil {
				t.Fatal(err)
			}
			return result.ConsentRequired
		}
		connect.AssertEqual(t, consentRequired(), false)
		connect.AssertEqual(t, testChargeMarkTtl(t, ctx, claims.GrantId), time.Duration(0))

		// another's credential knows no such grant
		grantId := server.Id(claims.GrantId)
		_, stranger := testEdgeNetwork(t, ctx)
		answer, err := RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, stranger))
		if err != nil || answer.Error == nil || answer.Error.Code != chargeGrantUnknownError {
			t.Fatalf("another's revoke: %+v, %v", answer, err)
		}
		// A sign-in's recorded time can be ahead of the revoking process's clock.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_tls_sign_in SET last_time = $3 WHERE user_id = $1 AND origin = $2`,
				site.visitor.UserId, site.origin, server.NowUtc().Add(time.Hour)))
		})

		answer, err = RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, site.visitor))
		if err != nil || answer.Error != nil || len(answer.GrantIds) != 1 || answer.GrantIds[0] != grantId {
			t.Fatalf("the revoke: %+v, %v", answer, err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			expiry, err := r.PExpireTime(ctx, sidecar.TlsChargeRevokedKey(claims.GrantId)).Result()
			if err != nil || expiry.Milliseconds() != claims.ExpireTime().UnixMilli() {
				t.Fatalf("mark expiry = %d, %v, want %d", expiry.Milliseconds(), err, claims.ExpireTime().UnixMilli())
			}
		})
		listed, err := GetChargeGrants(testChargeSession(ctx, site.visitor))
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Sites) != 1 || listed.Sites[0].Charge == nil || !listed.Sites[0].Charge.Revoked || listed.Sites[0].Charge.RevokeTime == nil ||
			listed.Sites[0].Charge.GrantId != grantId || listed.Sites[0].AcceptCharge {
			t.Fatalf("the listing %+v", listed.Sites)
		}
		// the next sign-in asks again, rather than renewing a charge the visitor stopped
		connect.AssertEqual(t, consentRequired(), true)

		revokeTime := *listed.Sites[0].Charge.RevokeTime
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, sidecar.TlsChargeRevokedKey(claims.GrantId)).Err())
		})
		answer, err = RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, site.visitor))
		if err != nil || len(answer.GrantIds) != 1 {
			t.Fatalf("the second revoke: %+v, %v", answer, err)
		}
		if testChargeMarkTtl(t, ctx, claims.GrantId) <= 0 {
			t.Fatal("a second revoke does not set the mark again")
		}
		listed, _ = GetChargeGrants(testChargeSession(ctx, site.visitor))
		connect.AssertEqual(t, listed.Sites[0].Charge.RevokeTime.Equal(revokeTime), true)

		// A retry for the old id cannot clear consent explicitly granted after the revocation.
		site.signIn(t, ctx)
		if _, err = RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, site.visitor)); err != nil {
			t.Fatal(err)
		}
		if signIn := model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin); signIn == nil || !signIn.AcceptCharge {
			t.Fatal("retrying the old revoke cleared newer consent")
		}
	})
}

// A revoke by origin revokes the site's grant, sets its mark and forgets the site, so the next sign-in asks for
// consent, and the listing names it no more. An origin with nothing to forget answers nothing done.
func TestChargeGrantRevokeByOriginForgetsTheSite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		claims, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := RevokeChargeGrant(&RevokeChargeGrantArgs{Origin: site.origin}, testChargeSession(ctx, site.visitor))
		if err != nil || answer.Error != nil || !answer.Forgotten || len(answer.GrantIds) != 1 || answer.GrantIds[0] != server.Id(claims.GrantId) {
			t.Fatalf("the revoke by origin: %+v, %v", answer, err)
		}
		if testChargeMarkTtl(t, ctx, claims.GrantId) <= 0 {
			t.Fatal("no mark")
		}
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin) == nil, true)
		listed, err := GetChargeGrants(testChargeSession(ctx, site.visitor))
		if err != nil || len(listed.Sites) != 0 {
			t.Fatalf("the listing after a forget %+v, %v", listed, err)
		}
		answer, err = RevokeChargeGrant(&RevokeChargeGrantArgs{Origin: "https://other.net1.root.example:8443"}, testChargeSession(ctx, site.visitor))
		if err != nil || answer.Forgotten || len(answer.GrantIds) != 0 {
			t.Fatalf("an origin with nothing to forget: %+v, %v", answer, err)
		}
	})
}

// Origin revocation withdraws a pending consent even while the visitor has never redeemed a charge grant.
func TestChargeGrantForgetWithdrawsTheFirstPendingCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		declined, accepted := false, true
		if _, err := testEdgeRedeem(ctx, site.origin, site.consent(t, ctx, &declined)); err != nil {
			t.Fatal(err)
		}
		code := site.consent(t, ctx, &accepted)
		if len(testChargeSeal(t, ctx, code)) == 0 {
			t.Fatal("test consent did not seal a charge grant")
		}
		answer, err := RevokeChargeGrant(&RevokeChargeGrantArgs{Origin: site.origin}, testChargeSession(ctx, site.visitor))
		if err != nil || !answer.Forgotten || len(answer.GrantIds) != 0 {
			t.Fatalf("forget the site before the first charge grant: %+v, %v", answer, err)
		}
		if response, err := testEdgeRedeem(ctx, site.origin, code); response != nil || !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("the withdrawn code redeemed: %+v, %v", response, err)
		}
		if model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin) != nil ||
			len(model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())) != 0 {
			t.Fatal("redeeming the withdrawn code restored the forgotten site or charged the visitor")
		}
		if response := site.signIn(t, ctx); response.ChargeGrant == "" {
			t.Fatal("a fresh consent should issue a grant")
		}
	})
}

// Neither half of a first sign-in is visible while redemption writes its grant and remembers consent.
func TestChargeGrantRedemptionPublishesConsentAtomically(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		accepted := true
		code := site.consent(t, ctx, &accepted)
		ready, release := make(chan struct{}), make(chan struct{})
		var readyOnce, releaseOnce sync.Once
		var workers sync.WaitGroup
		resume := func() { releaseOnce.Do(func() { close(release) }) }
		defer func() {
			resume()
			workers.Wait()
		}()
		exchangeCtx := context.WithValue(ctx, edgeBeforeRememberSignInKey{}, func() {
			readyOnce.Do(func() { close(ready) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		exchanged := make(chan error, 1)
		workers.Go(func() {
			var err error
			server.HandleError(func() { _, err = testEdgeRedeem(exchangeCtx, site.origin, code) }, func(failure error) { err = failure })
			exchanged <- err
		})
		select {
		case <-ready:
		case err := <-exchanged:
			t.Fatalf("redemption ended before writing consent: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if len(model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())) != 0 ||
			model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin) != nil {
			t.Fatal("the grant or remembered consent was visible before redemption committed")
		}
		revoked := make(chan error, 1)
		workers.Go(func() {
			var err error
			server.HandleError(func() {
				answer, revokeErr := RevokeChargeGrant(&RevokeChargeGrantArgs{Origin: site.origin}, testChargeSession(ctx, site.visitor))
				err = revokeErr
				if err == nil && (answer == nil || !answer.Forgotten || len(answer.GrantIds) != 1) {
					err = errors.New("forget did not revoke the grant and remove remembered consent")
				}
			}, func(failure error) { err = failure })
			revoked <- err
		})
		resume()
		for _, result := range []<-chan error{exchanged, revoked} {
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin) != nil {
			t.Fatal("redemption restored the forgotten site")
		}
	})
}

// A visitor who revokes after consenting and before the code is redeemed has the last word: the redemption answers
// no grant, extends nothing, and remembers no accept_charge; the mark outlives every token of the grant.
func TestChargeGrantRevokedBeforeRedemptionIsNotAnswered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		first, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		accepted := true
		code := site.consent(t, ctx, &accepted)
		grantId := server.Id(first.GrantId)
		before := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())[0]
		if _, err := RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, site.visitor)); err != nil {
			t.Fatal(err)
		}
		response, err := testEdgeRedeem(ctx, site.origin, code)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, response.ChargeGrant, "")
		connect.AssertEqual(t, response.IdToken != "", true)
		after := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())
		if len(after) != 1 || !after[0].ExpireTime.Equal(before.ExpireTime) || after[0].RevokeTime == nil {
			t.Fatalf("the revoked row after the redemption %+v", after)
		}
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin).AcceptCharge, false)
	})
}

// Two sign-ins of a visitor at once, before either has a row, share one grant: the second to redeem takes the first's
// id, re-signed, so one revoke ends both.
func TestChargeGrantTwoSignInsShareOneGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED)
		verifierKeys := testChargeVerifierKeys(t)
		accepted := true
		codeA := site.consent(t, ctx, &accepted)
		codeB := site.consent(t, ctx, &accepted)
		codeC := site.consent(t, ctx, &accepted)
		sealedA, _ := openChargeGrant(codeA, testChargeSeal(t, ctx, codeA))
		sealedB, _ := openChargeGrant(codeB, testChargeSeal(t, ctx, codeB))
		claimsA, err := sidecar.VerifyTlsChargeGrant(sealedA, verifierKeys, server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		claimsB, err := sidecar.VerifyTlsChargeGrant(sealedB, verifierKeys, server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if claimsA.GrantId == claimsB.GrantId {
			t.Fatal("two consents with no row drew one id")
		}
		responseA, err := testEdgeRedeem(ctx, site.origin, codeA)
		if err != nil {
			t.Fatal(err)
		}
		responseB, err := testEdgeRedeem(ctx, site.origin, codeB)
		if err != nil {
			t.Fatal(err)
		}
		answeredB, err := sidecar.VerifyTlsChargeGrant(responseB.ChargeGrant, verifierKeys, server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, responseA.ChargeGrant, sealedA)
		connect.AssertEqual(t, answeredB.GrantId, claimsA.GrantId)
		connect.AssertEqual(t, answeredB.Prefix, claimsB.Prefix)
		connect.AssertEqual(t, len(model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())), 1)
		// The revocation is newer than the last pending consent, even though its sealed candidate had another id.
		grantId := server.Id(claimsA.GrantId)
		if _, err := RevokeChargeGrant(&RevokeChargeGrantArgs{GrantId: &grantId}, testChargeSession(ctx, site.visitor)); err != nil {
			t.Fatal(err)
		}
		responseC, err := testEdgeRedeem(ctx, site.origin, codeC)
		if err != nil || responseC.ChargeGrant != "" {
			t.Fatalf("redemption after revocation should carry no charge: %v", err)
		}
	})
}

// With no chg- key, or no address to read, no grant can be issued, so accept_charge is refused and consent says so:
// under required the consent page and the authorization refuse with accept_charge_unavailable; under ask the page
// offers no checkbox and asks nothing more of a remembered sign-in, an explicit accept is refused, and a remembered
// accept signs in without a grant, the site paying.
func TestChargeGrantRefusedWithoutAKeyOrAnAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		keys := installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		// a remembered accept, while the key is there
		if site.signIn(t, ctx).ChargeGrant == "" {
			t.Fatal("no grant with the key")
		}
		resolved, _, err := resolveEdgeOrigin(ctx, site.origin)
		if err != nil {
			t.Fatal(err)
		}
		describe := func() (*ConsentResult, error) {
			return describeEdgeConsent(ctx, resolved, testEdgeRequest(site.origin, "nonce"), site.visitor, "")
		}
		accepted := true

		for _, unavailable := range []func(){
			func() { t.Cleanup(Testing_SetSignerKeys(keys.mcp, keys.admin, keys.service, keys.id)) },
			func() { site.visitor.ClientAddr = netip.Addr{} },
		} {
			unavailable()
			site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
			result, err := describe()
			if err != nil || !result.AcceptChargeUnavailable || result.VisitorPays != "ask" || result.ConsentRequired {
				t.Fatalf("the consent under ask: %+v, %v", result, err)
			}
			request := testEdgeRequest(site.origin, "nonce")
			request.AcceptCharge = &accepted
			_, err = Authorize(ctx, request, site.visitor)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
			// remembered: the visitor signs in, the site pays
			code := site.consent(t, ctx, nil)
			connect.AssertEqual(t, len(testChargeSeal(t, ctx, code)), 0)
			response, err := testEdgeRedeem(ctx, site.origin, code)
			if err != nil || response.ChargeGrant != "" {
				t.Fatalf("a remembered sign-in with no grant to issue: %+v, %v", response, err)
			}

			site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED)
			_, err = describe()
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
			_, err = Authorize(ctx, request, site.visitor)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
			site.visitor.ClientAddr = testEdgeVisitorAddr
		}

		recorder := httptest.NewRecorder()
		writeGrantError(recorder, ErrEdgeAcceptChargeUnavailable)
		connect.AssertEqual(t, recorder.Code, http.StatusServiceUnavailable)
		var answer oauthError
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, answer.Error, edgeAcceptChargeUnavailableError)
	})
}

// A site that stops asking visitors to pay between the consent and the redemption gets no grant, and the sign-in
// remembers no accept_charge.
func TestChargeGrantDroppedWhenTheSiteStopsAsking(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		accepted := true
		code := site.consent(t, ctx, &accepted)
		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)
		response, err := testEdgeRedeem(ctx, site.origin, code)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, response.ChargeGrant, "")
		connect.AssertEqual(t, model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin).AcceptCharge, false)
		connect.AssertEqual(t, len(model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc())), 0)
	})
}

func TestChargeGrantDroppedWhenTheSiteChangesMode(t *testing.T) {
	if !server.SidecarMg5Linked() {
		t.Skip("charge-grant rows require sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		ask := protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK
		required := protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED
		accepted := true
		for _, change := range []struct{ from, to protocol.AclVisitorPays }{{ask, required}, {required, ask}} {
			site := newTestChargeSite(t, ctx, change.from)
			code := site.consent(t, ctx, &accepted)
			site.setVisitorPays(change.to)
			response, err := testEdgeRedeem(ctx, site.origin, code)
			if err != nil {
				t.Fatal(err)
			}
			if response.ChargeGrant != "" || model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin).AcceptCharge {
				t.Errorf("the %v grant survived the change to %v", change.from, change.to)
			}
			if grants := model.ListTlsChargeGrants(ctx, site.visitor.UserId, site.visitor.NetworkId, server.NowUtc()); len(grants) != 0 {
				t.Errorf("the %v grant was stored after the change to %v", change.from, change.to)
			}
		}
	})
}

// The two routes answer a person about its own sign-ins alone: a client's token, an API key, a token an API key made
// and an unsigned identity are refused 403; the listing is the caller's network's; a revoke names exactly one of a
// grant and a site's origin.
func TestChargeGrantRoutesAnswerOnlyTheCallersOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		site.signIn(t, ctx)

		own := testChargeSession(ctx, site.visitor)
		listed, err := GetChargeGrants(own)
		if err != nil || len(listed.Sites) != 1 || listed.Sites[0].Origin != site.origin || listed.Sites[0].Host != "shop.net1.root.example" ||
			listed.Sites[0].Port != 443 || listed.Sites[0].FirstSignInTime == nil || listed.Sites[0].Charge == nil ||
			listed.Sites[0].Charge.Revoked || listed.Sites[0].Charge.VisitorPays != "ask" {
			t.Fatalf("the caller's listing %+v, %v", listed, err)
		}
		// another network of the same person holds nothing here
		elsewhere := *site.visitor
		elsewhere.NetworkId = server.NewId()
		listed, err = GetChargeGrants(testChargeSession(ctx, &elsewhere))
		if err != nil || len(listed.Sites) != 0 {
			t.Fatalf("another network's listing %+v, %v", listed, err)
		}

		clientId, apiKeyId := server.NewId(), server.NewId()
		client := testChargeSession(ctx, site.visitor)
		client.ByJwt.ClientId = &clientId
		apiKey := testChargeSession(ctx, site.visitor)
		apiKey.ApiKeyAuthenticated = true
		apiKeyToken := testChargeSession(ctx, site.visitor)
		apiKeyToken.ByJwt.ApiKeyId = &apiKeyId
		unsigned := testChargeSession(ctx, site.visitor)
		unsigned.UnsignedIdentity = true
		for _, refused := range []*session.ClientSession{client, apiKey, apiKeyToken, unsigned} {
			if _, err := GetChargeGrants(refused); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Fatalf("a listing for a credential that is no person's: %v", err)
			}
			if _, err := RevokeChargeGrant(&RevokeChargeGrantArgs{Origin: site.origin}, refused); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Fatalf("a revoke by a credential that is no person's: %v", err)
			}
		}

		someId := server.NewId()
		for _, args := range []*RevokeChargeGrantArgs{
			{},
			{GrantId: &someId, Origin: site.origin},
			{Origin: "http://shop.net1.root.example"},
			{Origin: "https://shop.net1.root.example:443"},
			{Origin: "https://shop.net1.root.example/path"},
			{Origin: "https://Shop.net1.root.example"},
			{Origin: "https://shop.net1.root.example:08443"},
		} {
			if _, err := RevokeChargeGrant(args, own); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
				t.Fatalf("revoke %+v: %v", args, err)
			}
		}
	})
}

// A BR5 Off cutover's end (QD-1868), once the endpoint asks nothing: its own network ends every visitor's grant there,
// each with its mark set through the grant's expiry, and leaves the visitor's remembered sign-in and its accept_charge
// alone. Calling again is safe and sets a lost mark again, keeping the revocation's time; another network ends nothing
// there; a client token is refused, and so is a host or port no origin takes.
func TestChargeGrantEndpointEndStopsEveryVisitorsGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		site := newTestChargeSite(t, ctx, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK)
		claims, err := sidecar.VerifyTlsChargeGrant(site.signIn(t, ctx).ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
		if err != nil {
			t.Fatal(err)
		}
		grantId := server.Id(claims.GrantId)
		siteSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(site.siteNetworkId, server.NewId(), "site", false, false))
		args := &EndEndpointChargesArgs{Host: "shop.net1.root.example", Port: 443}

		// another network holds no endpoint of this name
		_, stranger := testEdgeNetwork(t, ctx)
		ended, err := EndEndpointCharges(args, testChargeSession(ctx, stranger))
		if err != nil || len(ended.GrantIds) != 0 || testChargeMarkTtl(t, ctx, claims.GrantId) != 0 {
			t.Fatalf("another network's end: %+v, %v", ended, err)
		}

		site.setVisitorPays(protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF)
		ended, err = EndEndpointCharges(args, siteSession)
		if err != nil || len(ended.GrantIds) != 1 || ended.GrantIds[0] != grantId {
			t.Fatalf("the end: %+v, %v", ended, err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			expiry, err := r.PExpireTime(ctx, sidecar.TlsChargeRevokedKey(claims.GrantId)).Result()
			if err != nil || expiry.Milliseconds() != claims.ExpireTime().UnixMilli() {
				t.Fatalf("mark expiry = %d, %v, want %d", expiry.Milliseconds(), err, claims.ExpireTime().UnixMilli())
			}
		})
		if signIn := model.GetTlsSignIn(ctx, site.visitor.UserId, site.origin); signIn == nil || !signIn.AcceptCharge {
			t.Fatal("the end changed the visitor's remembered consent")
		}
		listed, err := GetChargeGrants(testChargeSession(ctx, site.visitor))
		if err != nil || len(listed.Sites) != 1 || listed.Sites[0].Charge == nil || !listed.Sites[0].Charge.Revoked ||
			listed.Sites[0].Charge.RevokeTime == nil {
			t.Fatalf("the visitor's listing after the end %+v, %v", listed, err)
		}
		revokeTime := *listed.Sites[0].Charge.RevokeTime

		// a lost mark comes back with the next call, which keeps the revocation's time
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, sidecar.TlsChargeRevokedKey(claims.GrantId)).Err())
		})
		ended, err = EndEndpointCharges(args, siteSession)
		if err != nil || len(ended.GrantIds) != 1 || testChargeMarkTtl(t, ctx, claims.GrantId) <= 0 {
			t.Fatalf("the second end: %+v, %v", ended, err)
		}
		listed, _ = GetChargeGrants(testChargeSession(ctx, site.visitor))
		connect.AssertEqual(t, listed.Sites[0].Charge.RevokeTime.Equal(revokeTime), true)

		clientId := server.NewId()
		client := session.Testing_CreateClientSession(ctx, session.NewByJwt(site.siteNetworkId, server.NewId(), "site", false, false))
		client.ByJwt.ClientId = &clientId
		if _, err := EndEndpointCharges(args, client); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a client token's end: %v", err)
		}
		for _, refused := range []*EndEndpointChargesArgs{
			{Host: "shop.net1.root.example", Port: 0},
			{Host: "shop.net1.root.example", Port: 70000},
			{Host: "Shop.net1.root.example", Port: 443},
			{Host: "shop.net1.root.example/path", Port: 443},
			{Host: "", Port: 443},
		} {
			if _, err := EndEndpointCharges(refused, siteSession); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
				t.Fatalf("end %+v: %v", refused, err)
			}
		}
	})
}
