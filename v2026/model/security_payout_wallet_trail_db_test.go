package model

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	schnorrkel "github.com/ChainSafe/go-schnorrkel"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The payout wallet change trail (security_payout_wallet_trail.go), read as an
// investigation reads it: the audit feed's payout_wallet_changed records, by
// their stored fields.

const payoutWalletTrailTestEventType = "payout_wallet_changed"
const payoutWalletTrailTestAddress = "203.0.113.7"
const payoutWalletTrailTestUserAgent = "synthetic-trail-agent/1.0"

type payoutWalletTrailTestRecord struct {
	Changes []struct {
		Destination    string `json:"destination"`
		PreviousWallet string `json:"previous_wallet"`
		NewWallet      string `json:"new_wallet"`
		PreviousUnread bool   `json:"previous_unread"`
		NewUnread      bool   `json:"new_unread"`
		Credential     string `json:"credential"`
	} `json:"changes"`
	Actor *struct {
		Credential   string     `json:"credential"`
		SessionKind  string     `json:"session_kind"`
		UserId       *server.Id `json:"user_id"`
		DeviceId     *server.Id `json:"device_id"`
		ClientId     *server.Id `json:"client_id"`
		SessionId    *server.Id `json:"session_id"`
		DeviceType   string     `json:"device_type"`
		AppVersion   string     `json:"app_version"`
		UserAgent    string     `json:"user_agent"`
		ClientIpHash string     `json:"client_ip_hash"`
	} `json:"actor"`
}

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

// The network's trail records, oldest first.
func payoutWalletTrailTestRecords(t testing.TB, ctx context.Context, networkId server.Id) []*payoutWalletTrailTestRecord {
	t.Helper()
	records := []*payoutWalletTrailTestRecord{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT event_details FROM audit_network_event WHERE network_id = $1 AND event_type = $2 ORDER BY event_time, event_id`,
			networkId,
			payoutWalletTrailTestEventType,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var details string
				server.Raise(result.Scan(&details))
				record := &payoutWalletTrailTestRecord{}
				server.Raise(json.Unmarshal([]byte(details), record))
				records = append(records, record)
			}
		})
	})
	return records
}

// A network with an email sign-in, and the means to change its network wallet
// mapping consent the way POST /sn/wallet does.
type payoutWalletTrailTestNetwork struct {
	networkId   server.Id
	userId      server.Id
	networkName string
	owner       NetworkWalletMappingOwner
}

func newPayoutWalletTrailTestNetwork(t testing.TB, ctx context.Context) *payoutWalletTrailTestNetwork {
	t.Helper()
	f := walletMappingProspectiveFixture(t)
	network := &payoutWalletTrailTestNetwork{
		networkId:   f.owner.NetworkId,
		userId:      f.owner.UserId,
		networkName: "trail-" + f.owner.NetworkId.String()[:8],
	}
	Testing_CreateNetwork(ctx, network.networkId, network.networkName, network.userId)
	rootKey, err := crypto.HexToECDSA(strings.Repeat("42", 32))
	if err != nil {
		t.Fatal(err)
	}
	network.owner = NetworkWalletMappingOwner{
		Domain:    f.owner.Domain,
		UserId:    network.userId,
		NetworkId: network.networkId,
		Prospective: &WalletMappingProspectiveOwner{
			Boundary: protocol.ClientKeyEffectiveBoundary{Epoch: 50, Block: 500, Hash: [32]byte{51}},
			RootKey:  rootKey,
		},
	}
	return network
}

// A sign-in of the network's admin, with a session of the kind registered in
// the session store, or no session for "".
func (self *payoutWalletTrailTestNetwork) signIn(t testing.TB, ctx context.Context, sessionKind string) *session.ByJwt {
	t.Helper()
	byJwt := session.NewByJwt(self.networkId, self.userId, self.networkName, false, false)
	if sessionKind != "" {
		sessionId := server.NewId()
		byJwt.SessionId = &sessionId
		if _, err := session.RegisterNetworkSession(ctx, byJwt, sessionKind, nil, false, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
	}
	return byJwt
}

// Gives the network's subnet earnings to the wallet of seed from fromEpoch,
// under requestCtx, and returns the wallet's address.
func (self *payoutWalletTrailTestNetwork) consent(t testing.TB, requestCtx context.Context, seed byte, fromEpoch uint64) string {
	t.Helper()
	key, address, pubkey := testBittensorKey(t, seed)
	message, err := CreateNetworkWalletMappingChallenge(requestCtx, self.owner, pubkey, fromEpoch, fromEpoch+10)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := key.ExpandEd25519().Sign(schnorrkel.NewSigningContext([]byte("substrate"), []byte(message)))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := AcceptNetworkWalletMappingConsent(requestCtx, self.owner, protocol.WalletMappingConsent{Message: message, Signature: signature.Encode()}, address)
	if err != nil || accepted == nil || !accepted.Applied {
		t.Fatal("network consent", accepted, err)
	}
	return address
}

func payoutWalletTrailTestIpHash(t testing.TB) string {
	t.Helper()
	addressHash, err := server.ClientIpHash(payoutWalletTrailTestAddress)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(addressHash[:])
}

// Each payout wallet change records who made it, by the credential it was made
// with: the network's sign-in with the kind of its session (a password, an SSO
// provider, a wallet, an auth code such as a miner host keeps, and a session
// the store no longer holds), an API key, and one device's client token; and a
// change no request made, with no actor. Each record keeps the bucket hash of
// the address and never the address. Before the trail, a change kept nothing
// of who made it.
func TestPayoutWalletChangeTrailRecordsEachCredential(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		wantIpHash := payoutWalletTrailTestIpHash(t)

		for i, c := range []struct {
			// registered in the session store; "" for none
			registerKind string
			// a session id the store does not hold
			unregistered bool
			apiKey       bool
			credential   string
			sessionKind  string
		}{
			{registerKind: "password", credential: "sign_in", sessionKind: "password"},
			{registerKind: "google", credential: "sign_in", sessionKind: "google"},
			{registerKind: "wallet", credential: "sign_in", sessionKind: "wallet"},
			{registerKind: "auth_code", credential: "sign_in", sessionKind: "auth_code"},
			{unregistered: true, credential: "sign_in", sessionKind: "unknown"},
			{apiKey: true, credential: "api_key"},
		} {
			byJwt := network.signIn(t, ctx, c.registerKind)
			if c.unregistered {
				sessionId := server.NewId()
				byJwt.SessionId = &sessionId
			}
			request := payoutWalletTrailTestRequest(t, byJwt, c.apiKey)
			address := network.consent(t, request.Ctx, byte(221+i), uint64(51+i))

			what := fmt.Sprintf("%s %s", c.credential, c.sessionKind)
			records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
			if len(records) != i+1 {
				t.Fatalf("%s: %d trail records, want %d", what, len(records), i+1)
			}
			record := records[i]
			if len(record.Changes) != 1 || record.Changes[0].Destination != SecurityWalletDestinationSubnetNetworkConsent || record.Changes[0].NewWallet != testMasked(address) || record.Changes[0].Credential != c.credential {
				t.Fatalf("%s: changes %+v", what, record.Changes)
			}
			actor := record.Actor
			if actor == nil || actor.Credential != c.credential || actor.SessionKind != c.sessionKind || actor.ClientId != nil {
				t.Fatalf("%s: actor %+v", what, actor)
			}
			if actor.UserId == nil || *actor.UserId != network.userId {
				t.Fatalf("%s: user %v, want the admin", what, actor.UserId)
			}
			if (actor.SessionId == nil) != (byJwt.SessionId == nil) || byJwt.SessionId != nil && *actor.SessionId != *byJwt.SessionId {
				t.Fatalf("%s: session %v, want %v", what, actor.SessionId, byJwt.SessionId)
			}
			if actor.ClientIpHash != wantIpHash || actor.UserAgent != payoutWalletTrailTestUserAgent || actor.DeviceType != "web" || actor.AppVersion != "9.9.9" {
				t.Fatalf("%s: source %q %q %q %q", what, actor.ClientIpHash, actor.UserAgent, actor.DeviceType, actor.AppVersion)
			}
		}

		// one device's client token sets its own provider wallet
		deviceId, clientId := server.NewId(), server.NewId()
		device := session.NewByJwt(network.networkId, network.userId, network.networkName, false, false).Client(deviceId, clientId)
		request := payoutWalletTrailTestRequest(t, device, false)
		_, deviceColdkey, devicePubkey := testBittensorKey(t, 231)
		SetStWalletOriginal(request.Ctx, network.networkId, &clientId, deviceColdkey, devicePubkey, nil, nil)
		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 7 {
			t.Fatalf("%d trail records after the device's change, want 7", len(records))
		}
		record := records[6]
		if len(record.Changes) == 0 || record.Changes[0].Destination != SecurityWalletDestinationSubnetProvider || record.Changes[0].NewWallet != testMasked(deviceColdkey) || record.Changes[0].Credential != "device" {
			t.Fatalf("the device's changes %+v", record.Changes)
		}
		actor := record.Actor
		if actor == nil || actor.Credential != "device" || actor.ClientId == nil || *actor.ClientId != clientId || actor.DeviceId == nil || *actor.DeviceId != deviceId || actor.ClientIpHash != wantIpHash {
			t.Fatalf("the device's actor %+v", actor)
		}

		// a change no request made: an operator command or a task
		_, opsColdkey, opsPubkey := testBittensorKey(t, 232)
		SetStWalletOriginal(ctx, network.networkId, nil, opsColdkey, opsPubkey, nil, nil)
		records = payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 8 || records[7].Actor != nil || len(records[7].Changes) != 1 || records[7].Changes[0].Destination != SecurityWalletDestinationSubnetNetwork {
			t.Fatalf("a change no request made: %d records", len(records))
		}

		// no record holds the address
		if leaked := countRows(ctx, `SELECT COUNT(*) FROM audit_network_event WHERE network_id = $1 AND event_details LIKE '%`+payoutWalletTrailTestAddress+`%'`, network.networkId); leaked != 0 {
			t.Fatalf("%d audit records hold the client address", leaked)
		}
	})
}

// A notice that fails after its writes is rolled back, and the change goes on
// (guardSecurityNoticeInTx); the change's trail record is kept all the same,
// since it is written after the notice's savepoint.
func TestPayoutWalletChangeTrailSurvivesAFailedNotice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		request := payoutWalletTrailTestRequest(t, network.signIn(t, ctx, "password"), false)
		failed := 0
		faultCtx := context.WithValue(request.Ctx, securityNoticeFaultKey{}, func(notice string, result string) {
			// only the notice's owe, after its writes: a watch's read owes nothing
			if result != "" {
				failed += 1
				panic(errors.New("synthetic notice failure"))
			}
		})
		address := network.consent(t, faultCtx, 241, 51)
		if failed != 1 {
			t.Fatalf("the notice failed %d times, want once", failed)
		}
		if notices := allTestSecurityNotices(ctx, network.networkId); notices != 0 {
			t.Fatalf("a failed notice left %d notices", notices)
		}
		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 1 || len(records[0].Changes) != 1 || records[0].Changes[0].NewWallet != testMasked(address) || records[0].Actor == nil || records[0].Actor.SessionKind != "password" {
			t.Fatalf("after a failed notice: %d trail records", len(records))
		}
	})
}

// A session store that answers the kind read with an error leaves the kind
// "unavailable"; the change and its record go through.
func TestPayoutWalletChangeTrailRecordsAFailingSessionStore(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		byJwt := network.signIn(t, ctx, "")
		sessionId := server.NewId()
		byJwt.SessionId = &sessionId
		// the session's key holds a string, so reading its kind fails
		sessionKey := session.SessionKey(network.networkId, "s:"+sessionId.String())
		if err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.Set(ctx, sessionKey, "synthetic", time.Hour).Err()
		}); err != nil {
			t.Fatal(err)
		}
		request := payoutWalletTrailTestRequest(t, byJwt, false)
		address := network.consent(t, request.Ctx, 242, 51)
		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 1 || len(records[0].Changes) != 1 || records[0].Changes[0].NewWallet != testMasked(address) {
			t.Fatalf("with a failing session store: %d trail records", len(records))
		}
		if actor := records[0].Actor; actor == nil || actor.Credential != "sign_in" || actor.SessionKind != "unavailable" || actor.SessionId == nil || *actor.SessionId != sessionId {
			t.Fatalf("with a failing session store: actor %+v", actor)
		}
	})
}

// A change is never kept without its record: when the record cannot be
// written, the change fails and nothing of it commits.
func TestPayoutWalletChangeFailsWithoutItsTrail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`
				CREATE FUNCTION synthetic_payout_trail_fault() RETURNS trigger AS $fault$
				BEGIN
					RAISE EXCEPTION 'synthetic trail failure';
				END
				$fault$ LANGUAGE plpgsql;
				CREATE TRIGGER synthetic_payout_trail_fault
					BEFORE INSERT ON audit_network_event
					FOR EACH ROW WHEN (NEW.network_id = '%s')
					EXECUTE FUNCTION synthetic_payout_trail_fault();
			`, network.networkId)))
		})
		defer server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				DROP TRIGGER synthetic_payout_trail_fault ON audit_network_event;
				DROP FUNCTION synthetic_payout_trail_fault();
			`))
		})
		request := payoutWalletTrailTestRequest(t, network.signIn(t, ctx, "password"), false)
		_, coldkey, pubkey := testBittensorKey(t, 243)
		var failure any
		func() {
			defer func() {
				failure = recover()
			}()
			SetStWalletOriginal(request.Ctx, network.networkId, nil, coldkey, pubkey, nil, nil)
		}()
		if failure == nil {
			t.Fatal("the change went through without its record")
		}
		if wallets := countRows(ctx, `SELECT COUNT(*) FROM st_wallet WHERE network_id = $1`, network.networkId); wallets != 0 {
			t.Fatalf("the failed change kept %d subnet wallets", wallets)
		}
		if notices := allTestSecurityNotices(ctx, network.networkId); notices != 0 {
			t.Fatalf("the failed change owed %d notices", notices)
		}
	})
}

// A fault that fails the nth read of the notice's wallets in a change, counting
// from 1 (a watch's read before the change, then the read after it): the read
// runs, and its savepoint is then rolled back as a failed read's is.
func payoutWalletTrailTestFailedRead(ctx context.Context, notice string, n int) context.Context {
	reads := 0
	return context.WithValue(ctx, securityNoticeFaultKey{}, func(faultNotice string, result string) {
		// a read owes nothing; the notice's owe returns its result
		if faultNotice != notice || result != "" {
			return
		}
		reads += 1
		if reads == n {
			panic(errors.New("synthetic wallet read failure"))
		}
	})
}

// The USDC payout wallet removed while the watch's read before the removal
// fails: the removal goes on and owes no notice (owner decision 2026-10-29),
// and the trail still records it, the wallet before unread. Before, an
// unwatched change skipped its trail record along with its notice, so the
// removal kept nothing of who made it.
func TestPayoutWalletChangeTrailRecordsAnUnwatchedPayoutWalletRemoval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, _, clientSession := authParityAccount(t, ctx, "trail-unwatched")
		networkId := clientSession.ByJwt.NetworkId
		walletId := CreateAccountWalletExternal(clientSession, &CreateAccountWalletExternalArgs{
			NetworkId: networkId, Blockchain: SOL.String(), WalletAddress: testSolanaAddress(t), DefaultTokenType: "USDC",
		})
		if walletId == nil {
			t.Fatal("the wallet was not created")
		}
		testingSelectPayoutWallet(ctx, networkId, *walletId)

		request := payoutWalletTrailTestRequest(t, clientSession.ByJwt, false)
		request.Ctx = payoutWalletTrailTestFailedRead(request.Ctx, SecurityNoticePayoutWallet, 1)
		if removed := RemoveWallet(*walletId, request); !removed.Success {
			t.Fatalf("remove the payout wallet: %+v", removed)
		}
		if payoutWalletId := GetPayoutWalletId(ctx, networkId); payoutWalletId != nil {
			t.Fatalf("the payout wallet is %v, want none", payoutWalletId)
		}
		requireNoTestNotice(t, ctx, networkId, "an unwatched payout wallet removal")

		records := payoutWalletTrailTestRecords(t, ctx, networkId)
		if len(records) != 1 || len(records[0].Changes) != 1 {
			t.Fatalf("%d trail records of the unwatched removal, want one with one change", len(records))
		}
		change := records[0].Changes[0]
		if change.Destination != SecurityWalletDestinationUsdc || !change.PreviousUnread || change.PreviousWallet != "" || change.NewUnread || change.NewWallet != "" {
			t.Fatalf("the unwatched removal's change %+v", change)
		}
		if actor := records[0].Actor; actor == nil || actor.Credential != "sign_in" || actor.UserId == nil {
			t.Fatalf("the unwatched removal's actor %+v", actor)
		}
	})
}

// The subnet claim wallet set while the watch's read before the set fails: the
// set goes on and owes no notice, and the trail still records it, with the
// wallet after the set. Before, the set kept no trail record.
func TestPayoutWalletChangeTrailRecordsAnUnwatchedSubnetWalletSet(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		request := payoutWalletTrailTestRequest(t, network.signIn(t, ctx, "password"), false)
		_, coldkey, pubkey := testBittensorKey(t, 244)

		SetStWalletOriginal(payoutWalletTrailTestFailedRead(request.Ctx, SecurityNoticeSubnetWallet, 1), network.networkId, nil, coldkey, pubkey, nil, nil)
		if wallet := GetStWallet(ctx, network.networkId); wallet == nil || wallet.ColdkeySs58 != coldkey {
			t.Fatalf("the subnet wallet is %+v after an unwatched set, want the one set", wallet)
		}
		if notices := allTestSecurityNotices(ctx, network.networkId); notices != 0 {
			t.Fatalf("an unwatched set owed %d notices", notices)
		}

		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 1 || len(records[0].Changes) != 1 {
			t.Fatalf("%d trail records of the unwatched set, want one with one change", len(records))
		}
		change := records[0].Changes[0]
		if change.Destination != SecurityWalletDestinationSubnetNetwork || !change.PreviousUnread || change.NewUnread || change.NewWallet != testMasked(coldkey) {
			t.Fatalf("the unwatched set's change %+v", change)
		}
		if actor := records[0].Actor; actor == nil || actor.SessionKind != "password" {
			t.Fatalf("the unwatched set's actor %+v", actor)
		}
	})
}

// A watched set whose read after the set fails owes no notice (what changed is
// not known), and the trail records the set with the wallet before it and the
// wallet after unread. Before, a failed read after the change, under the
// notice's savepoint, left the trail no changes to record.
func TestPayoutWalletChangeTrailRecordsAChangeWhoseReadAfterFailed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newPayoutWalletTrailTestNetwork(t, ctx)
		request := payoutWalletTrailTestRequest(t, network.signIn(t, ctx, "password"), false)
		_, coldkeyX, pubkeyX := testBittensorKey(t, 245)
		_, coldkeyY, pubkeyY := testBittensorKey(t, 246)
		SetStWalletOriginal(request.Ctx, network.networkId, nil, coldkeyX, pubkeyX, nil, nil)
		noticesBefore := allTestSecurityNotices(ctx, network.networkId)

		SetStWalletOriginal(payoutWalletTrailTestFailedRead(request.Ctx, SecurityNoticeSubnetWallet, 2), network.networkId, nil, coldkeyY, pubkeyY, nil, nil)
		if wallet := GetStWallet(ctx, network.networkId); wallet == nil || wallet.ColdkeySs58 != coldkeyY {
			t.Fatalf("the subnet wallet is %+v, want the one set", wallet)
		}
		if notices := allTestSecurityNotices(ctx, network.networkId); notices != noticesBefore {
			t.Fatalf("a set whose read after failed owed %d more notices", notices-noticesBefore)
		}

		records := payoutWalletTrailTestRecords(t, ctx, network.networkId)
		if len(records) != 2 || len(records[1].Changes) != 1 {
			t.Fatalf("%d trail records, want the first set's and this one's", len(records))
		}
		change := records[1].Changes[0]
		if change.Destination != SecurityWalletDestinationSubnetNetwork || change.PreviousUnread || change.PreviousWallet != testMasked(coldkeyX) || !change.NewUnread || change.NewWallet != "" {
			t.Fatalf("the change whose read after failed %+v", change)
		}
	})
}
