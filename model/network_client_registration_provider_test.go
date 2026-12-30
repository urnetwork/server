package model

// A provider's versioned registration (provide_intent) and the refusal of an
// over limit registration before its transaction, against the real allocation
// path. A fleet of provider slots registered as devices was refused by the
// create cap and kept registering against the full network, each request
// taking the network's registration gate, its allocation lock and a
// transaction.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Gives the network an Embed row's create cap and fills it with active devices.
func testingFillTopLevelClientCap(ctx context.Context, networkId server.Id) {
	const createCap = 3
	server.Raise(SetNetworkTopLevelClientLimit(ctx, networkId, createCap))
	for range createCap {
		Testing_CreateDevice(ctx, networkId, server.NewId(), server.NewId(), "synthetic", "synthetic")
	}
}

// Decodes a registration from its wire form, as the route does.
func testingDecodeRegistration(t testing.TB, raw string) RegisterNetworkClientArgs {
	t.Helper()
	var request RegisterNetworkClientArgs
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		t.Fatalf("registration did not decode: %s", err)
	}
	return request
}

// provide_intent is accepted only as true, and its absence keeps the request
// bytes, so every earlier registration keeps its request hash.
func TestNetworkClientRegistrationProvideIntentWire(t *testing.T) {
	base := `{"schema":"` + NetworkClientRegistrationSchema + `","registration_id":"` + strings.Repeat("12", 32) + `","scope_sha256":"` + strings.Repeat("34", 32) + `","description":"provider","device_spec":""}`
	request := testingDecodeRegistration(t, base)
	connect.AssertEqual(t, request.ProvideIntent, false)
	encoded, err := json.Marshal(request)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, string(encoded), base)

	provider := strings.TrimSuffix(base, "}") + `,"provide_intent":true}`
	request = testingDecodeRegistration(t, provider)
	connect.AssertEqual(t, request.ProvideIntent, true)
	encoded, err = json.Marshal(request)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, string(encoded), provider)

	for _, value := range []string{`false`, `null`, `"true"`, `1`} {
		var refused RegisterNetworkClientArgs
		if err := json.Unmarshal([]byte(strings.TrimSuffix(base, "}")+`,"provide_intent":`+value+`}`), &refused); err == nil {
			t.Errorf("provide_intent %s was accepted", value)
		}
	}
}

// With enforcement on and the network full, a provider's registration is
// admitted as a provider install, while a device's is refused. The install
// gains nothing at connection: without intent it is counted and checked like
// any client.
func TestNetworkClientRegistrationProviderPassesFullNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		clientSession, request := newNetworkClientRegistrationTest(t, ctx)
		networkId := clientSession.ByJwt.NetworkId
		testingFillTopLevelClientCap(ctx, networkId)
		// the row's number is also how many of its devices may be connected at once, in place of the plan's
		limit := networkConcurrentClientLimit(ctx, networkId)
		if limit <= 0 {
			t.Fatalf("the network's limit of connected devices is %d", limit)
		}
		for range limit {
			peerId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), peerId, "synthetic", "synthetic")
			AddNetworkPeer(ctx, networkId, &NetworkPeer{ClientId: peerId}, server.NewId(), time.Hour)
		}

		device, err := RegisterNetworkClient(&request, clientSession)
		connect.AssertEqual(t, err, nil)
		if device.Error == nil || device.Error.Code != "client_limit" || device.ClientId != nil {
			t.Fatalf("a device registration on a full network was not refused: %+v", device.Error)
		}

		provider := request
		provider.RegistrationId = strings.Repeat("56", 32)
		provider.ScopeSha256 = strings.Repeat("78", 32)
		provider.ProvideIntent = true
		result, err := RegisterNetworkClient(&provider, clientSession)
		requireNetworkClientRegistrationTestResult(t, provider, result, err)
		var install bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_client_provider_intent WHERE client_id = $1)`, *result.ClientId).Scan(&install))
		})
		connect.AssertEqual(t, install, true)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, *result.ClientId, false), false)
	})
}

// A device's registration over the limit with no binding is refused while the
// network's allocation lock is held elsewhere: it never waits for the lock,
// the transaction or the network's registration gate.
func TestNetworkClientRegistrationOverLimitRefusedBeforeTx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		clientSession, request := newNetworkClientRegistrationTest(t, ctx)
		networkId := clientSession.ByJwt.NetworkId
		testingFillTopLevelClientCap(ctx, networkId)

		connection, err := server.AcquireMaintenanceDbConn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Release()
		lock, err := connection.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cleanup, cancelCleanup := context.WithTimeout(context.Background(), time.Minute)
			defer cancelCleanup()
			_ = lock.Rollback(cleanup)
		}()
		server.RaisePgResult(lock.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "network-client-registration/v1:"+networkId.String()))

		type outcome struct {
			result     *RegisterNetworkClientResult
			err        error
			panicValue any
		}
		results := make(chan outcome, 1)
		go func() {
			var value outcome
			value.panicValue = server.HandleError(func() { value.result, value.err = RegisterNetworkClient(&request, clientSession) })
			results <- value
		}()
		select {
		case value := <-results:
			if value.panicValue != nil || value.err != nil || value.result == nil || value.result.Error == nil || value.result.Error.Code != "client_limit" {
				t.Fatalf("the over limit registration was not refused: %v %v %+v", value.panicValue, value.err, value.result)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the over limit registration waited for the network's allocation lock")
		}
		connect.AssertEqual(t, networkClientRegistrations.refCountFor(networkId), 0)
	})
}

// A registration bound before the network filled up still resumes its
// original identity over the limit: the refusal before the transaction reads
// the binding first.
func TestNetworkClientRegistrationBoundResumesOverLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		clientSession, request := newNetworkClientRegistrationTest(t, ctx)
		networkId := clientSession.ByJwt.NetworkId
		first, err := RegisterNetworkClient(&request, clientSession)
		requireNetworkClientRegistrationTestResult(t, request, first, err)

		testingFillTopLevelClientCap(ctx, networkId)
		other := request
		other.RegistrationId = fmt.Sprintf("%064x", 7)
		other.ScopeSha256 = fmt.Sprintf("%064x", 8)
		refused, err := RegisterNetworkClient(&other, clientSession)
		connect.AssertEqual(t, err, nil)
		if refused.Error == nil || refused.Error.Code != "client_limit" {
			t.Fatalf("a new device registration over the cap was not refused: %+v", refused)
		}

		replay, err := RegisterNetworkClient(&request, clientSession)
		requireNetworkClientRegistrationTestResult(t, request, replay, err)
		connect.AssertEqual(t, *replay.ClientId, *first.ClientId)
		connect.AssertEqual(t, *replay.DeviceId, *first.DeviceId)
	})
}
