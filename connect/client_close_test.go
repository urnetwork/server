package connect

import (
	"context"
	"encoding/binary"
	"slices"
	"testing"
	"time"

	connectlib "github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func newClientCloseTestEnv(ctx context.Context, t testing.TB, delivery localDeliveryTestMode) *peerDiscoveryEnv {
	server.Testing_EnableKeyspaceNotifications(ctx)
	env := testing_newPeerDiscoveryEnvWithSettings(ctx, t, delivery.after(func(settings *ExchangeSettings) {
		settings.KeyEventDelivery.Enabled = true
		// far outside the test window: delivery must come from key events
		settings.KeyEventDelivery.CorrectivePollInterval = 10 * time.Minute
		settings.KeyEventDelivery.ResyncSpreadTimeout = 1 * time.Second
	}))
	delivery.requireExchange(t, env.exchange)
	return env
}

func waitFor(ctx context.Context, timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return true
}

func (self *Exchange) testingHoldsClient(clientId server.Id) (connections int, resident bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.connections[clientId]), self.residents[clientId] != nil
}

// Close requests added for a client reach it from its resident as one
// `CloseSequences` from the control id (CLIENTCLOSE.md section 2).
func TestExchangeClientCloseRequestsReachTheClient(t *testing.T) {
	testExchangeClientCloseRequestsReachTheClient(t, localDeliveryTestTcp, false)
}

// The same close requests with the client's transport delivered in process to
// its resident.
func TestExchangeClientCloseRequestsReachTheClientInProcess(t *testing.T) {
	testExchangeClientCloseRequestsReachTheClient(t, localDeliveryTestInProcess, false)
}

// The same close requests from a sender that wakes the client's process, whose
// key events are taken away: the wake alone delivers them, on the channel that
// the client's resident record names (model/client_close_wake.go).
func TestExchangeClientCloseRequestsReachTheClientByTheirWake(t *testing.T) {
	testExchangeClientCloseRequestsReachTheClient(t, localDeliveryTestTcp, true)
}

// Drops every close listener's key events, as if their pattern were not
// subscribed.
func (self *keyEventSubscriber) testingDropCloseListeners() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closeListeners = map[server.Id]map[int64]*clientCloseListener{}
}

func testExchangeClientCloseRequestsReachTheClient(t *testing.T, delivery localDeliveryTestMode, byWake bool) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := newClientCloseTestEnv(ctx, t, delivery)
		defer env.Close()
		defer delivery.requireLinksSince(t, snapshotLocalLinkCounts(), 1, 0)

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, _ := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		received := make(chan *protocol.CloseSequences, 16)
		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		removeCallback := clientA.AddReceiveCallback(func(source connectlib.TransferPath, frames []*protocol.Frame, peer connectlib.Peer) {
			if !source.IsControlSource() {
				return
			}
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_TransferCloseSequences {
					continue
				}
				message, err := connectlib.FromFrame(frame)
				if err != nil {
					continue
				}
				select {
				case received <- message.(*protocol.CloseSequences):
				default:
				}
			}
		})
		defer removeCallback()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		if !waitFor(ctx, 10*time.Second, func() bool {
			_, resident := env.exchange.testingHoldsClient(clientIdA)
			return resident
		}) {
			t.Fatal("client a has no resident")
		}
		// past the registration's own take, so the requests below arrive by
		// their key event
		select {
		case <-time.After(time.Second):
		}

		contractIds := []server.Id{server.NewId(), server.NewId()}
		peerId := server.NewId()
		if byWake {
			if !waitFor(ctx, 10*time.Second, func() bool {
				return env.exchange.clientCloseWakes.testingHasListener(clientIdA)
			}) {
				t.Fatal("client a's resident registered no listener for its wakes")
			}
			env.exchange.keyEventSubscriber.testingDropCloseListeners()
			model.DefaultClientCloseSender().Send(
				ctx,
				&model.ClientCloseRequest{ClientId: clientIdA, ContractIds: contractIds, PeerIds: []server.Id{peerId}},
				// another client's requests are not a's
				&model.ClientCloseRequest{ClientId: clientIdB, ContractIds: []server.Id{server.NewId()}},
			)
		} else {
			model.AddClientCloseRequests(ctx, clientIdA, contractIds, []server.Id{peerId})
			// another client's requests are not a's
			model.AddClientCloseRequests(ctx, clientIdB, []server.Id{server.NewId()}, nil)
		}

		select {
		case closeSequences := <-received:
			gotContractIds := []server.Id{}
			for _, contractIdBytes := range closeSequences.ContractIds {
				gotContractIds = append(gotContractIds, server.RequireIdFromBytes(contractIdBytes))
			}
			gotPeerIds := []server.Id{}
			for _, peerIdBytes := range closeSequences.PeerIds {
				gotPeerIds = append(gotPeerIds, server.RequireIdFromBytes(peerIdBytes))
			}
			slices.SortFunc(gotContractIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
			slices.SortFunc(contractIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
			if !slices.Equal(gotContractIds, contractIds) || !slices.Equal(gotPeerIds, []server.Id{peerId}) {
				t.Fatalf("client a got %d contracts and %d peers, want 2 and 1", len(gotContractIds), len(gotPeerIds))
			}
		case <-time.After(10 * time.Second):
			t.Fatal("client a got no CloseSequences")
		}

		// the requests were taken once
		select {
		case <-received:
			t.Fatal("client a got a second CloseSequences")
		case <-time.After(2 * time.Second):
		}
		if requests := model.TakeClientCloseRequests(ctx, clientIdA, 1024); !requests.Empty() {
			t.Fatal("client a's requests were left behind")
		}
		if requests := model.TakeClientCloseRequests(ctx, clientIdB, 1024); len(requests.ContractIds) != 1 {
			t.Fatal("client b's requests were taken without a resident")
		}
	})
}

// An api removal closes the removed client's transports with the typed
// authorization close at once, well inside the 60 s lease recheck, and leaves
// other clients alone (CLIENTCLOSE.md section 4). The resident stays until its
// idle ttl, so peers' forwards to it do not spin on the resident lookup.
func TestExchangeClosesRemovedClient(t *testing.T) {
	testExchangeClosesRemovedClient(t, localDeliveryTestTcp)
}

// The same removal with each transport delivered in process to its resident:
// the typed close must end an attached transport as it ends a socket's.
func TestExchangeClosesRemovedClientInProcess(t *testing.T) {
	testExchangeClosesRemovedClient(t, localDeliveryTestInProcess)
}

func testExchangeClosesRemovedClient(t *testing.T, delivery localDeliveryTestMode) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := newClientCloseTestEnv(ctx, t, delivery)
		defer env.Close()
		defer delivery.requireLinksSince(t, snapshotLocalLinkCounts(), 2, 0)

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		// The active client acknowledges control traffic and keeps its resident
		// alive. The second socket observes the typed close for that same instance.
		instanceIdA := server.NewId()
		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		transportA := env.newTransport(byClientJwtA, instanceIdA, clientA.RouteManager())
		defer transportA.Close()
		ws, closeA, err := dialSessionAdmissionWithInstance(ctx, env, instanceIdA, "h1plus", byClientJwtA, "")
		if err != nil {
			t.Fatal(err)
		}
		defer closeA()
		clientB := env.newClient(clientIdB)
		defer clientB.Close()
		transportB := env.newTransport(byClientJwtB, server.NewId(), clientB.RouteManager())
		defer transportB.Close()
		if !waitFor(ctx, 10*time.Second, func() bool {
			connectionsA, residentA := env.exchange.testingHoldsClient(clientIdA)
			connectionsB, residentB := env.exchange.testingHoldsClient(clientIdB)
			return 2 <= connectionsA && residentA && 0 < connectionsB && residentB
		}) {
			connectionsA, residentA := env.exchange.testingHoldsClient(clientIdA)
			connectionsB, residentB := env.exchange.testingHoldsClient(clientIdB)
			t.Fatalf("clients are not both connected: a connections=%d resident=%t; b connections=%d resident=%t", connectionsA, residentA, connectionsB, residentB)
		}

		removedAt := time.Now()
		result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: clientIdA}, env.userSession)
		if err != nil || result.Error != nil {
			t.Fatalf("remove client a: %v", err)
		}

		want := uint32(session.AuthorizationRejectedCloseCode - 4000)
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				t.Fatalf("client a's transport closed without a typed close: %v", err)
			}
			if len(message) == 5 && message[0] == connectlib.TransportControlClose {
				if got := binary.BigEndian.Uint32(message[1:]); got != want {
					t.Fatalf("client a's transport closed with %d, want %d", got, want)
				}
				break
			}
		}
		if session.AuthorizationRecheckInterval <= time.Since(removedAt) {
			t.Fatal("the close came no sooner than the lease recheck")
		}
		if !waitFor(ctx, 10*time.Second, func() bool {
			connections, _ := env.exchange.testingHoldsClient(clientIdA)
			return connections == 0
		}) {
			t.Fatal("the exchange still holds the removed client's transports")
		}
		// past the asynchronous removal handling: the resident remains
		select {
		case <-time.After(2 * time.Second):
		}
		if _, resident := env.exchange.testingHoldsClient(clientIdA); !resident {
			t.Fatal("the removal canceled the removed client's resident")
		}

		connectionsB, residentB := env.exchange.testingHoldsClient(clientIdB)
		if connectionsB == 0 || !residentB {
			t.Fatal("removing client a closed client b")
		}
	})
}
