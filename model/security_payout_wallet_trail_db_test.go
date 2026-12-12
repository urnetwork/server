package model

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ChainSafe/go-schnorrkel"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/urfoundation/sn/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const payoutWalletTrailTestAddress = "203.0.113.7"
const payoutWalletTrailTestUserAgent = "synthetic-trail-agent/1.0"

// A request the way the api makes one, authenticated with byJwt.
func payoutWalletTrailTestRequest(t testing.TB, byJwt *session.ByJwt, apiKey bool) *session.ClientSession {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "https://api.example/sn/wallet", nil)
	req.RemoteAddr = payoutWalletTrailTestAddress + ":40001"
	req.Header.Set("User-Agent", payoutWalletTrailTestUserAgent)
	req.Header.Set(session.ClientInfoHeader, `{"v":1,"device_type":"web","app_version":"9.9.9"}`)
	clientSession, err := session.NewClientSessionFromRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clientSession.Cancel)
	clientSession.ByJwt = byJwt
	clientSession.ApiKeyAuthenticated = apiKey
	return clientSession
}

// The network's payout wallet change trail, oldest first.
func payoutWalletTrailsForTest(t testing.TB, ctx context.Context, networkId server.Id) []*PayoutWalletChangeTrail {
	t.Helper()
	trails := []*PayoutWalletChangeTrail{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT event_details FROM audit_network_event WHERE network_id = $1 AND event_type = $2 ORDER BY event_time, event_id`,
			networkId,
			AuditEventTypePayoutWalletChanged,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var details string
				server.Raise(result.Scan(&details))
				trail := &PayoutWalletChangeTrail{}
				server.Raise(json.Unmarshal([]byte(details), trail))
				trails = append(trails, trail)
			}
		})
	})
	return trails
}

// Each payout wallet change records who made it, by the credential it was made
// with: the network's sign-in, with the kind of its session (a password, an SSO
// provider, a wallet, an auth code such as a miner host keeps), an API key,
// and one device's client token; and the change no request made, with no
// actor. Each record keeps the bucket hash of the address and never the
// address.
func TestPayoutWalletChangeTrailRecordsEachCredential(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		f := walletMappingProspectiveFixture(t)
		networkId, userId := f.owner.NetworkId, f.owner.UserId
		networkName := "trail-" + networkId.String()[:8]
		Testing_CreateNetwork(ctx, networkId, networkName, userId)
		rootKey, err := crypto.HexToECDSA(strings.Repeat("42", 32))
		if err != nil {
			t.Fatal(err)
		}
		owner := NetworkWalletMappingOwner{
			Domain:    f.owner.Domain,
			UserId:    userId,
			NetworkId: networkId,
			Prospective: &WalletMappingProspectiveOwner{
				Boundary: protocol.ClientKeyEffectiveBoundary{Epoch: 50, Block: 500, Hash: [32]byte{51}},
				RootKey:  rootKey,
			},
		}
		consent := func(requestCtx context.Context, seed byte, fromEpoch uint64) string {
			key, address, pubkey := testBittensorKey(t, seed)
			message, err := CreateNetworkWalletMappingChallenge(requestCtx, owner, pubkey, fromEpoch, fromEpoch+10)
			if err != nil {
				t.Fatal(err)
			}
			signature, err := key.ExpandEd25519().Sign(schnorrkel.NewSigningContext([]byte("substrate"), []byte(message)))
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := AcceptNetworkWalletMappingConsent(requestCtx, owner, protocol.WalletMappingConsent{Message: message, Signature: signature.Encode()}, address)
			if err != nil || accepted == nil || !accepted.Applied {
				t.Fatal("network consent", accepted, err)
			}
			return address
		}
		addressHash, err := server.ClientIpHash(payoutWalletTrailTestAddress)
		if err != nil {
			t.Fatal(err)
		}
		wantIpHash := hex.EncodeToString(addressHash[:])
		requireActor := func(what string, actor *PayoutWalletChangeActor) {
			t.Helper()
			if actor == nil {
				t.Fatalf("%s: no actor", what)
			}
			if actor.UserId == nil || *actor.UserId != userId {
				t.Fatalf("%s: user %v, want the admin", what, actor.UserId)
			}
			if actor.ClientIpHash != wantIpHash || actor.UserAgent != payoutWalletTrailTestUserAgent || actor.DeviceType != "web" || actor.AppVersion != "9.9.9" {
				t.Fatalf("%s: source %q %q %q %q", what, actor.ClientIpHash, actor.UserAgent, actor.DeviceType, actor.AppVersion)
			}
		}

		// the network's sign-in, by the kind of its session, and an API key
		for i, c := range []struct {
			sessionKind string
			apiKey      bool
			credential  string
		}{
			{sessionKind: "password", credential: session.RequestCredentialSignIn},
			{sessionKind: "google", credential: session.RequestCredentialSignIn},
			{sessionKind: "wallet", credential: session.RequestCredentialSignIn},
			{sessionKind: "auth_code", credential: session.RequestCredentialSignIn},
			{apiKey: true, credential: session.RequestCredentialApiKey},
		} {
			byJwt := session.NewByJwt(networkId, userId, networkName, false, false)
			if c.sessionKind != "" {
				sessionId := server.NewId()
				byJwt.SessionId = &sessionId
				if _, err := session.RegisterNetworkSession(ctx, byJwt, c.sessionKind, nil, false, server.NowUtc()); err != nil {
					t.Fatal(err)
				}
			}
			request := payoutWalletTrailTestRequest(t, byJwt, c.apiKey)
			address := consent(request.Ctx, byte(221+i), uint64(51+i))

			trails := payoutWalletTrailsForTest(t, ctx, networkId)
			if len(trails) != i+1 {
				t.Fatalf("%s %s: %d trail records, want %d", c.credential, c.sessionKind, len(trails), i+1)
			}
			trail := trails[i]
			if len(trail.Changes) != 1 || trail.Changes[0].Destination != SecurityWalletDestinationSubnetNetworkConsent || trail.Changes[0].NewWallet != testMasked(address) || trail.Changes[0].Credential != c.credential {
				t.Fatalf("%s %s: changes %+v", c.credential, c.sessionKind, trail.Changes)
			}
			requireActor(c.credential+" "+c.sessionKind, trail.Actor)
			if trail.Actor.Credential != c.credential || trail.Actor.SessionKind != c.sessionKind || trail.Actor.ClientId != nil {
				t.Fatalf("%s %s: actor %+v", c.credential, c.sessionKind, trail.Actor)
			}
			if (trail.Actor.SessionId == nil) != (byJwt.SessionId == nil) || byJwt.SessionId != nil && *trail.Actor.SessionId != *byJwt.SessionId {
				t.Fatalf("%s %s: session %v, want %v", c.credential, c.sessionKind, trail.Actor.SessionId, byJwt.SessionId)
			}
		}

		// one device's client token sets its own provider wallet
		deviceId, clientId := server.NewId(), server.NewId()
		device := session.NewByJwt(networkId, userId, networkName, false, false).Client(deviceId, clientId)
		request := payoutWalletTrailTestRequest(t, device, false)
		_, deviceColdkey, devicePubkey := testBittensorKey(t, 231)
		SetStWalletOriginal(request.Ctx, networkId, &clientId, deviceColdkey, devicePubkey, nil, nil)
		trails := payoutWalletTrailsForTest(t, ctx, networkId)
		if len(trails) != 6 {
			t.Fatalf("%d trail records after the device's change, want 6", len(trails))
		}
		trail := trails[5]
		if len(trail.Changes) == 0 || trail.Changes[0].Destination != SecurityWalletDestinationSubnetProvider || trail.Changes[0].NewWallet != testMasked(deviceColdkey) {
			t.Fatalf("the device's changes %+v", trail.Changes)
		}
		requireActor("device", trail.Actor)
		if trail.Actor.Credential != session.RequestCredentialDevice || trail.Actor.ClientId == nil || *trail.Actor.ClientId != clientId || trail.Actor.DeviceId == nil || *trail.Actor.DeviceId != deviceId {
			t.Fatalf("the device's actor %+v", trail.Actor)
		}

		// a change no request made: an operator command or a task
		_, opsColdkey, opsPubkey := testBittensorKey(t, 232)
		SetStWalletOriginal(ctx, networkId, nil, opsColdkey, opsPubkey, nil, nil)
		trails = payoutWalletTrailsForTest(t, ctx, networkId)
		if len(trails) != 7 || trails[6].Actor != nil || len(trails[6].Changes) != 1 || trails[6].Changes[0].Destination != SecurityWalletDestinationSubnetNetwork {
			t.Fatalf("a change no request made: %d records, last %+v", len(trails), trails[len(trails)-1])
		}

		// no record holds the address
		server.Db(ctx, func(conn server.PgConn) {
			var leaked int
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM audit_network_event WHERE network_id = $1 AND event_details LIKE '%' || $2 || '%'`,
				networkId,
				payoutWalletTrailTestAddress,
			).Scan(&leaked))
			if leaked != 0 {
				t.Fatalf("%d audit records hold the client address", leaked)
			}
		})
	})
}
