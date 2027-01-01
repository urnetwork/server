package connect

// A device that closes its connection gives its place in the plan's limit of
// devices back (resident_client_left.go).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect"
	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The plan has one place, and Dana's laptop has it. Her phone is refused. She
// quits URnetwork on the laptop, which closes its connection, and the phone gets
// in. The laptop's resident would otherwise have stayed for five minutes, and
// its place with it.
func TestDeviceThatClosesItsConnectionGivesItsPlaceBack(t *testing.T) {
	for _, mode := range []connect.TransportMode{connect.TransportModeH1, connect.TransportModeH3} {
		t.Run(string(mode), func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				defer model.Testing_SetEnforceConcurrentClients(true)()
				defer model.Testing_SetConcurrentClientsLimit(1, 1)()
				ended := make(chan server.Id, 4)
				env := testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, func(settings *ExchangeSettings) {
					localDeliveryTestInProcess.apply(settings)
					settings.ExchangeResidentTtl = DefaultExchangeSettings().ExchangeResidentTtl
					settings.ClientLeftTimeout = time.Nanosecond
				}, func(settings *ConnectHandlerSettings) {
					// the self-signed test identity, not the environment's tls.yml
					settings.transportTlsLoader = func(tlsSettings *server.TransportTlsSettings) (*server.TransportTls, error) {
						return server.NewTransportTls(map[string]bool{}, tlsSettings), nil
					}
				})
				defer env.Close()
				env.exchange.afterResidentCleanupForTest = func(resident *Resident) {
					ended <- resident.clientId
				}
				// both signed in while the plan had room
				laptopId, laptopJwt := env.authClient(&model.AuthNetworkClientArgs{Description: "laptop", DeviceSpec: "laptop"})
				phoneId, _ := env.authClient(&model.AuthNetworkClientArgs{Description: "phone", DeviceSpec: "phone"})
				phoneComes := func() (nominated bool, limited bool) {
					nominated, limited, _ = env.exchange.nominateLocalResident(ctx, phoneId, server.NewId(), nil, residentNominationArgs{})
					return
				}

				laptop := env.newClient(laptopId)
				defer laptop.Close()
				transport := env.newTransportWithMode(laptopJwt, server.NewId(), laptop.RouteManager(), mode)
				defer transport.Close()
				waitForResidentMoveTestResident(ctx, t, env.exchange, laptopId, func(resident *Resident) bool {
					return 0 < resident.TransportCount()
				})
				if nominated, limited := phoneComes(); nominated || !limited {
					t.Fatalf("the phone with the laptop connected: let in %t, refused for the limit %t", nominated, limited)
				}

				transport.Close()
				select {
				case clientId := <-ended:
					connect.AssertEqual(t, clientId, laptopId)
				case <-ctx.Done():
					t.Fatalf("the laptop closed its connection and keeps its place: %d connected", model.GetNetworkEnforceableConnectedCount(context.Background(), env.networkId))
				}
				connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, env.networkId), 0)
				if nominated, limited := phoneComes(); !nominated || limited {
					t.Fatalf("the phone with the laptop gone: let in %t, refused for the limit %t", nominated, limited)
				}
			})
		})
	}
}

// What a resident does with the ends of its client's connections, in a bubble's
// time with the production settings.
func TestResidentWaitsForAClientThatMayComeBack(t *testing.T) {
	// the package's one pool worker starts outside the bubble
	connect.MessagePoolReturn(connect.MessagePoolGet(1))
	defer model.Testing_SetEnforceConcurrentClients(true)()
	settings := DefaultExchangeSettings()
	left, idle := settings.ClientLeftTimeout, settings.ExchangeResidentTtl
	if left <= 0 || idle <= 2*left {
		t.Fatalf("a client that closed its connection is waited for %s and any other %s", left, idle)
	}
	attach := func(t testing.TB, resident *Resident) (detach func()) {
		t.Helper()
		send, receive, closeTransport, err := resident.AddTransport()
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			closeTransport()
			returnQueuedPooledMessages(send)
			returnQueuedPooledMessages(receive)
		}
	}
	for _, test := range []struct {
		name     string
		category model.NetworkPeerCategory
		// what the client does, and how long after that the resident ends
		act  func(t testing.TB, resident *Resident)
		ends time.Duration
	}{
		{
			name:     "closes its connection",
			category: model.NetworkPeerCategorySidecar,
			act: func(t testing.TB, resident *Resident) {
				attach(t, resident)()
				resident.clientConnectionEnded(true)
			},
			ends: left,
		},
		{
			name:     "closes its connection while another device still sends to it",
			category: model.NetworkPeerCategoryClient,
			act: func(t testing.TB, resident *Resident) {
				resident.localAttachments.Add(1)
				attach(t, resident)()
				resident.clientConnectionEnded(true)
			},
			ends: left,
		},
		{
			name:     "falls silent",
			category: model.NetworkPeerCategorySidecar,
			act: func(t testing.TB, resident *Resident) {
				attach(t, resident)()
				resident.clientConnectionEnded(false)
			},
			ends: idle,
		},
		{
			name:     "closes one connection and falls silent on the other",
			category: model.NetworkPeerCategorySidecar,
			act: func(t testing.TB, resident *Resident) {
				detach := attach(t, resident)
				attach(t, resident)()
				resident.clientConnectionEnded(true)
				detach()
				resident.clientConnectionEnded(false)
			},
			ends: idle,
		},
		{
			name:     "closes one connection long before it falls silent on the other",
			category: model.NetworkPeerCategorySidecar,
			act: func(t testing.TB, resident *Resident) {
				detach := attach(t, resident)
				attach(t, resident)()
				resident.clientConnectionEnded(true)
				time.Sleep(2 * left)
				detach()
				resident.UpdateActivity()
			},
			ends: idle,
		},
		{
			name:     "closes its connection, comes back in time and falls silent",
			category: model.NetworkPeerCategorySidecar,
			act: func(t testing.TB, resident *Resident) {
				attach(t, resident)()
				resident.clientConnectionEnded(true)
				time.Sleep(left / 2)
				attach(t, resident)()
				resident.UpdateActivity()
			},
			ends: idle,
		},
		{
			name:     "is a provider, whose place has rules of its own",
			category: model.NetworkPeerCategoryProvider,
			act: func(t testing.TB, resident *Resident) {
				attach(t, resident)()
				resident.clientConnectionEnded(true)
			},
			ends: idle,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
				defer func() {
					if err := resident.CloseAndWait(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				networkId := server.NewId()
				resident.peerNetworkId, resident.peerCategory = &networkId, test.category
				resident.clientLeftWake = make(chan struct{}, 1)
				resident.UpdateActivity()
				watched := make(chan struct{})
				go func() {
					defer close(watched)
					resident.runIdleWatcher()
				}()
				synctest.Wait()

				test.act(t, resident)
				start := time.Now()
				<-watched
				// the watcher's sweep comes up to two ticks late
				if waited := time.Since(start); waited < test.ends || test.ends+left/2 < waited {
					t.Errorf("the resident ended after %s, not %s", waited, test.ends)
				}
			})
		})
	}
}

// Nobody is kept out while no limit holds, so a resident then waits for its
// client as it always did.
func TestResidentWaitsLongWhileNoLimitHolds(t *testing.T) {
	defer model.Testing_SetEnforceConcurrentClients(false)()
	networkId := server.NewId()
	resident := &Resident{
		exchange:      &Exchange{settings: DefaultExchangeSettings()},
		peerNetworkId: &networkId,
		peerCategory:  model.NetworkPeerCategorySidecar,
	}
	resident.clientConnectionEnded(true)
	if !resident.clientLeftTime.IsZero() {
		t.Error("a client that closed its connection left, with no limit to give a place back to")
	}
}

// Which ends of a connection are the client's own.
func TestClientClosedConnection(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{&websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: io.ErrUnexpectedEOF.Error()}, true},
		{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{&net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}, true},
		{io.EOF, true},
		{fmt.Errorf("read: %w", &quic.ApplicationError{Remote: true}), true},
		{errConnectRequestCanceled, true},
		// this side closed it
		{&quic.ApplicationError{Remote: false}, false},
		{net.ErrClosed, false},
		{context.Canceled, false},
		// nobody was heard any more
		{&net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, false},
		{&quic.IdleTimeoutError{}, false},
		{errors.New("websocket: read limit exceeded"), false},
		{nil, false},
	} {
		if closed := clientClosedConnection(test.err); closed != test.want {
			t.Errorf("%v: the client closed the connection: %t, not %t", test.err, closed, test.want)
		}
	}
}
