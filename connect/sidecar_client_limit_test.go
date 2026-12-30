//go:build sidecar_pending

package connect

// A computer with `ur` alone at the plan's limit of devices (DESIGN.md 20.7, 20.8; owner
// decision 1515): over the limit its connection is refused at nomination and closed with
// 4001, on WebSocket and H3, in the shape of provider_intent_test.go, while a connected one
// that reconnects is served; the resident's poll heartbeats a marked client in its network's
// connected sidecar set, which refuses nobody, and a declared one among the network's
// connected clients too, unlisted; and a sidecar's window clients connect past the limit
// uncounted (§20.8's forwarding row). The owner row is MG0's, so these run under -tags
// sidecar_pending, through .stack/server-test.sh.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Marks a client of the test server's network as a sidecar's.
func (self *providerIntentTestServer) markSidecar(t testing.TB, clientId server.Id, declaresNoEgress bool) {
	t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO network_client_owner (client_id, admin_refused, strict_exp, declares_no_egress)
				VALUES ($1, true, true, $2)
			`,
			clientId,
			declaresNoEgress,
		))
	})
}

// A network at its one device, a declared sidecar's own client: a second one's connection is
// refused at nomination and closed with the client limit signal. byJwt is the second one's,
// and occupantJwt the connected one's. The connected sidecar set is past the number a file
// gives sidecar_clients, which refuses nobody.
func testingSidecarLimitServer(t testing.TB, ctx context.Context) (testServer *providerIntentTestServer, byJwt string, occupantJwt string) {
	t.Helper()
	t.Cleanup(model.Testing_SetEnforceConcurrentClients(true))
	t.Cleanup(model.Testing_SetConcurrentClientsLimit(1, 1))
	t.Cleanup(model.Testing_SetEnforceSidecarLimits(true))
	t.Cleanup(model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{"sidecar_clients": 1}))
	testServer = newProviderIntentTestServer(t, ctx)
	occupant, occupantJwt := testServer.createClient()
	testServer.markSidecar(t, occupant, true)
	model.AddNetworkSidecarPeer(ctx, testServer.networkId, occupant, time.Hour)
	model.Testing_AddNetworkSidecarClient(ctx, testServer.networkId, occupant, time.Hour)
	clientId, byJwt := testServer.createClient()
	testServer.markSidecar(t, clientId, true)
	return testServer, byJwt, occupantJwt
}

// Requires that the connection is served: it reads a message that is no client limit close.
func testingRequireServedH1(t testing.TB, ws *websocket.Conn, name string) {
	t.Helper()
	ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, message, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("%s: the connection closed: %s", name, err)
	}
	if len(message) == 5 && message[0] == transportControlClose {
		t.Fatalf("%s: the limit sent the close", name)
	}
}

func TestConnectSidecarClientLimitRefusalKicksH1(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		testServer, byJwt, _ := testingSidecarLimitServer(t, ctx)

		refusals := nominationRefusedCounter.WithLabelValues("concurrent_client_limit")
		refusalsBefore := testutil.ToFloat64(refusals)
		kicks := clientLimitKicksCounter.WithLabelValues(connectTransportH1, clientLimitKickCauseConcurrentClientLimit, "enforced")
		kicksBefore := testutil.ToFloat64(kicks)
		ws := testServer.dialH1(t, byJwt, false)
		testingReadClientLimitExceededControl(t, ws)
		testingRequireClientLimitExceededClose(t, ws)
		connect.AssertEqual(t, testutil.ToFloat64(kicks), kicksBefore+1)
		if testutil.ToFloat64(refusals) <= refusalsBefore {
			t.Fatal("the refusal was not the limit of devices'")
		}
	})
}

func TestConnectSidecarClientLimitRefusalKicksH3(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		testServer, byJwt, _ := testingSidecarLimitServer(t, ctx)

		refusals := nominationRefusedCounter.WithLabelValues("concurrent_client_limit")
		refusalsBefore := testutil.ToFloat64(refusals)
		h3 := testServer.dialH3(t, byJwt, false)
		testingRequireQuicClientLimitExceeded(t, h3.conn)
		if testutil.ToFloat64(refusals) <= refusalsBefore {
			t.Fatal("the refusal was not the limit of devices'")
		}
	})
}

// Twelve devices of one network connect at once against a limit of three, and the announce of
// each runs before its nomination, as it may while the announce doesn't wait (the time after a
// connect service starts) or a nomination takes long. Exactly three are let in, counted and
// registered, and every other one is closed for the limit. Before the announce waited for the
// client's resident it registered the client at once, and the gate passes a registered one, so
// all twelve got in.
func TestAnnounceBeforeItsNominationTakesNoPlace(t *testing.T) {
	for _, kind := range []struct {
		name string
		// makes the network's clients, none of them connected yet, of the kind
		mark func(t testing.TB, testServer *providerIntentTestServer, clientIds []server.Id)
	}{
		{
			name: "a computer with ur alone",
			mark: func(t testing.TB, testServer *providerIntentTestServer, clientIds []server.Id) {
				for _, clientId := range clientIds {
					testServer.markSidecar(t, clientId, true)
				}
			},
		},
		{
			name: "an isolated client",
			mark: func(t testing.TB, testServer *providerIntentTestServer, clientIds []server.Id) {
				server.Tx(testServer.ctx, func(tx server.PgTx) {
					for _, clientId := range clientIds {
						server.RaisePgResult(tx.Exec(
							testServer.ctx,
							`INSERT INTO network_client_acl_group (client_id, network_id, acl_group, update_time) VALUES ($1, $2, $3, $4)`,
							clientId,
							testServer.networkId,
							model.NetworkClientAclGroupIsolated,
							server.NowUtc(),
						))
					}
				})
			},
		},
		{
			name: "a client of a network whose peers are off",
			mark: func(t testing.TB, testServer *providerIntentTestServer, clientIds []server.Id) {
				testingTurnNetworkPeersOff(t, testServer.ctx, testServer.networkId)
			},
		},
	} {
		limit := 3
		count := 12
		letIn, closed := 0, 0
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			defer model.Testing_SetEnforceConcurrentClients(true)()
			defer model.Testing_SetConcurrentClientsLimit(limit, limit)()
			testServer := newAnnounceResidentWaitServer(t, ctx)
			kicks := clientLimitKicksCounter.WithLabelValues(connectTransportH1, clientLimitKickCauseConcurrentClientLimit, "enforced")
			kicksBefore := testutil.ToFloat64(kicks)

			clientIds := []server.Id{}
			byJwts := []string{}
			for range count {
				clientId, byJwt := testServer.createClient()
				clientIds = append(clientIds, clientId)
				byJwts = append(byJwts, byJwt)
			}
			kind.mark(t, testServer.providerIntentTestServer, clientIds)

			// the exchange nominates none yet
			for _, byJwt := range byJwts {
				testServer.dialH1(t, byJwt, false)
			}
			for range count {
				select {
				case <-testServer.announced:
				case <-ctx.Done():
					t.Fatalf("%s: a connection never announced", kind.name)
				}
			}

			// every connection's next nomination asks the gate
			testServer.refusing.Store(false)
			waitForEmbedCondition(t, ctx, kind.name+": the gate answered every nomination", func() bool {
				letIn = 0
				for _, clientId := range clientIds {
					if model.GetResidentForClient(ctx, clientId, 0) != nil {
						letIn += 1
					}
				}
				closed = int(testutil.ToFloat64(kicks) - kicksBefore)
				return count <= letIn+closed
			})
			if letIn != limit || closed != count-limit {
				return
			}
			// the announce of each one let in registers it, which the count alone doesn't show: the
			// gate's holds are in it
			for range limit {
				testServer.requireLateRegistration(t, ctx, true)
			}
			connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), limit)
		})
		// here, so that every kind is asked: an environment's run ends the test it fails in
		if letIn != limit || closed != count-limit {
			t.Errorf("%s: %d let in and %d closed at a limit of %d", kind.name, letIn, closed, limit)
		}
	}
}

// With the limit of devices dark, the same client connects, however many are in the
// connected sidecar set.
func TestConnectSidecarClientLimitDarkServes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		testServer, byJwt, _ := testingSidecarLimitServer(t, ctx)
		model.Testing_SetEnforceConcurrentClients(false)

		testingRequireServedH1(t, testServer.dialH1(t, byJwt, false), "while dark")
	})
}

// At the limit the connected computer with `ur` alone connects again and is served, its place
// its own, while a further one is still refused.
func TestConnectSidecarClientReconnectsAtTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		testServer, byJwt, occupantJwt := testingSidecarLimitServer(t, ctx)

		testingRequireServedH1(t, testServer.dialH1(t, occupantJwt, false), "a reconnect at the limit")
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), 1)

		ws := testServer.dialH1(t, byJwt, false)
		testingReadClientLimitExceededControl(t, ws)
		testingRequireClientLimitExceededClose(t, ws)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), 1)
	})
}

// The resident's poll heartbeats a marked client in its network's connected sidecar set,
// whatever its category: a declared top-level one is a device, registered among the network's
// connected clients too and no listed peer, and a child, whose device counts already, is in
// the sidecar set alone.
func TestResidentHeartbeatCountsADeclaredSidecarUnlisted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettingsWithBufferSize(4)
		settings.EnableNetworkPeers = true
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "testSidecarHeartbeat", server.NewId())

		heartbeat := func(category model.NetworkPeerCategory, topLevel bool) {
			resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
			resident.residentId, resident.instanceId = server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, networkId, server.NewId(), resident.clientId, "sidecar", "synthetic")
			if topLevel {
				resident.peerNetworkId = &networkId
				resident.peerCategory = category
			}
			resident.sidecarCountNetworkId = &networkId
			send, receive, detach, err := resident.AddTransport()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				detach()
				if err := resident.CloseAndWait(context.Background()); err != nil {
					t.Error(err)
				}
				returnQueuedPooledMessages(send)
				returnQueuedPooledMessages(receive)
			}()
			nominee := &model.NetworkClientResident{
				ClientId:        resident.clientId,
				InstanceId:      resident.instanceId,
				ResidentId:      resident.residentId,
				ResidentHost:    "127.0.0.1",
				ResidentService: "connect",
				ResidentBlock:   "sidecar-heartbeat",
			}
			if !model.NominateResident(ctx, nil, nominee, settings.ExchangeResidentTtl) {
				t.Fatal("resident nomination failed")
			}
			if !resident.exchange.refreshResidentRegistration(resident) {
				t.Fatal("the heartbeat dropped a current resident")
			}
		}

		heartbeat(model.NetworkPeerCategorySidecar, true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))
		connect.AssertEqual(t, model.GetNetworkConnectedCount(ctx, networkId), 1)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		_, peers := model.GetNetworkPeers(ctx, networkId)
		connect.AssertEqual(t, len(peers), 0)

		heartbeat(model.NetworkPeerCategoryClient, false)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(2))
		connect.AssertEqual(t, model.GetNetworkConnectedCount(ctx, networkId), 1)
	})
}

// With push off and sidecar clients counted, a resident reads its client's marks with its
// profile, so a strict_exp client's resident joins the connected sidecar set; dark, it
// reads none, as TestResidentReadsNoMarkWhilePushIsOff holds.
func TestResidentReadsTheMarkWhileSidecarClientsAreCounted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Testing_PushSidecarConfig("sidecar:\n  push: {enabled: false}\n")()
	for _, enforced := range []bool{false, true} {
		func() {
			defer model.Testing_SetEnforceSidecarLimits(enforced)()
			exchange := newTestSidecarPushExchange(ctx, false)
			defer exchange.Close()
			networkId := server.NewId()
			exchange.residentProfileForTest = func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool) {
				return networkId, false, model.NetworkPeerCategoryClient, &model.NetworkPeer{}, true
			}
			marksRead := 0
			exchange.residentPushMarksForTest = func(server.Id) model.SidecarPushMarks {
				marksRead += 1
				return model.SidecarPushMarks{StrictExp: true}
			}
			_, _, _, _, _, marks := exchange.loadResidentProfile(ctx, server.NewId())
			connect.AssertEqual(t, marksRead == 1, enforced)
			connect.AssertEqual(t, marks.StrictExp, enforced)
		}()
	}
}

// §20.8's forwarding row on a real exchange: a network at its limit of one device, a computer
// with `ur` alone connected and counted, still connects the window client of that sidecar's
// link, which the sidecar's own token mints as its child and which inherits its strict_exp,
// and the window client's resident never counts it, its heartbeat included; a second
// computer is still refused at nomination.
func TestExchangeDeviceLimitServesWindowClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		env := testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, nil, func(settings *ConnectHandlerSettings) {
			// the self-signed test identity, not the environment's tls.yml
			settings.transportTlsLoader = func(tlsSettings *server.TransportTlsSettings) (*server.TransportTls, error) {
				return server.NewTransportTls(map[string]bool{}, tlsSettings), nil
			}
		})
		defer env.Close()
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", env.networkId))()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		model.Testing_ForgetSidecarClientMarks()

		connectClient := func(clientId server.Id, byJwt string) {
			client := env.newClient(clientId)
			transport := env.newTransport(byJwt, server.NewId(), client.RouteManager())
			t.Cleanup(func() {
				transport.Close()
				client.Close()
			})
		}
		residentOf := func(clientId server.Id) *Resident {
			if !waitFor(ctx, 30*time.Second, func() bool { return env.exchange.testingResident(clientId) != nil }) {
				return nil
			}
			return env.exchange.testingResident(clientId)
		}

		// both are made while none is connected: a full network refuses the mint too
		furtherClientId, furtherJwt := env.authClient(&model.AuthNetworkClientArgs{Description: "second sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		sidecarClientId, sidecarJwt := env.authClient(&model.AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		connectClient(sidecarClientId, sidecarJwt)
		sidecarResident := residentOf(sidecarClientId)
		if sidecarResident == nil {
			t.Fatal("the sidecar has no resident")
		}
		if sidecarResident.sidecarCountNetworkId == nil || *sidecarResident.sidecarCountNetworkId != env.networkId {
			t.Fatal("the sidecar's resident does not count it")
		}
		if !waitFor(ctx, 30*time.Second, func() bool { return model.GetNetworkSidecarConnectedCount(ctx, env.networkId) == 1 }) {
			t.Fatal("the sidecar is not counted")
		}
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, env.networkId), 1)

		sidecarByJwt, err := session.ParseByJwt(ctx, sidecarJwt)
		if err != nil {
			t.Fatal(err)
		}
		window, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{
			SourceClientId: &sidecarClientId,
			Description:    "window",
			DeviceSpec:     "test",
		}, session.Testing_CreateClientSession(ctx, sidecarByJwt))
		if err != nil {
			t.Fatal(err)
		}
		if window.Error != nil || window.ClientId == nil || window.ByClientJwt == nil || !window.StrictExp {
			t.Fatalf("the window client's mint: %+v %+v", window, window.Error)
		}
		windowClientId := *window.ClientId
		connectClient(windowClientId, *window.ByClientJwt)
		windowResident := residentOf(windowClientId)
		if windowResident == nil {
			t.Fatal("the sidecar's window client was refused at its network's limit of devices")
		}
		connect.AssertEqual(t, windowResident.sidecarCountNetworkId == nil, true)
		// one heartbeat, as the resident's poll runs it, while the window client holds its transport
		if !waitFor(ctx, 30*time.Second, func() bool { return 0 < windowResident.TransportCount() }) {
			t.Fatal("the window client holds no transport")
		}
		connect.AssertEqual(t, env.exchange.refreshResidentRegistration(windowResident), true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, env.networkId), int64(1))
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, env.networkId), 1)

		refusals := nominationRefusedCounter.WithLabelValues("concurrent_client_limit")
		refusalsBefore := testutil.ToFloat64(refusals)
		connectClient(furtherClientId, furtherJwt)
		if !waitFor(ctx, 30*time.Second, func() bool { return refusalsBefore < testutil.ToFloat64(refusals) }) {
			t.Fatal("a second computer was not refused at its network's limit of devices")
		}
		connect.AssertEqual(t, env.exchange.testingResident(furtherClientId) == nil, true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, env.networkId), int64(1))
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, env.networkId), 1)
	})
}
