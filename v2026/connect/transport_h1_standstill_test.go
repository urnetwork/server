// A client's whole h1 connection stands still while the client goes on sending:
// from the resident's writer over the exchange connection, or in process, to the
// client's socket.
package connect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const h1StandstillTestMessageByteCount = 1400

// One client whose connections go to one exchange, and what its resident writes
// to it.
type h1StandstillFixture struct {
	t        testing.TB
	ctx      context.Context
	env      *peerDiscoveryEnv
	front    *httptest.Server
	finished <-chan struct{}
	clientId server.Id
	instance server.Id
	token    string
}

// Runs test with the exchange connection to the resident over a socket, and in
// process.
func runH1StandstillTest(t *testing.T, configure func(settings *ConnectHandlerSettings), test func(f *h1StandstillFixture)) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	for name, local := range map[string]bool{"exchange": false, "in process": true} {
		t.Run(name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				env := testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, func(settings *ExchangeSettings) {
					settings.EnableNetworkPeers = false
					settings.EnableLocalTransport = local
				}, func(settings *ConnectHandlerSettings) {
					settings.ConnectionAnnounceSettings.EnableNetworkPeers = false
					settings.ConnectionTestConfig = &TestConfig{}
					settings.MinPingTimeout = time.Hour
					settings.MaxPingTimeout = time.Hour
					settings.H1UnsentByteCount = 32 * 1024
					configure(settings)
				})
				defer env.Close()
				clientId, token := env.authClient(&model.AuthNetworkClientArgs{Description: "standstill fixture", DeviceSpec: "synthetic"})
				front, finished := connectH1LifecycleFront(t, env.handler)
				test(&h1StandstillFixture{
					t:        t,
					ctx:      ctx,
					env:      env,
					front:    front,
					finished: finished,
					clientId: clientId,
					instance: server.NewId(),
					token:    token,
				})
			})
		})
	}
}

// A connection of the client, which sends all the time until it is closed. It
// reads only what the caller reads.
func (self *h1StandstillFixture) connect() (conn *websocket.Conn, closeConn func()) {
	self.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(self.front.URL, "http"), authenticationDeadlineHeaders(self.token, self.instance))
	if err != nil || response == nil || response.StatusCode != http.StatusSwitchingProtocols {
		self.t.Fatalf("the client did not connect: %v", err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// the platform reads this as a ping
				if conn.WriteMessage(websocket.BinaryMessage, nil) != nil {
					return
				}
			}
		}
	}()
	return conn, func() {
		close(stop)
		conn.Close()
		<-stopped
	}
}

// Reads the next message of the resident's writer, past the platform's own.
func (self *h1StandstillFixture) readIndex(conn *websocket.Conn) int {
	self.t.Helper()
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			self.t.Fatalf("the client's connection ended: %v", err)
		}
		if len(message) == h1StandstillTestMessageByteCount {
			return localTransportTestMessageIndex(message)
		}
	}
}

// Writes messages to the client as the resident's sequences do, which wait
// while no connection of the client has room. accepted counts those that a
// connection took.
func (self *h1StandstillFixture) startWriter(ctx context.Context, resident *Resident, accepted *atomic.Int64) <-chan struct{} {
	routeManager := resident.client.RouteManager()
	writer := routeManager.OpenMultiRouteWriter(clientconnect.DestinationId(clientconnect.Id(self.clientId)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer routeManager.CloseMultiRouteWriter(writer)
		for index := 0; ; index += 1 {
			message := newLocalTransportTestMessage(index, h1StandstillTestMessageByteCount)
			if delivered, err := writer.WriteDetailed(ctx, message, time.Hour); err != nil || !delivered {
				clientconnect.MessagePoolReturn(message)
				return
			}
			accepted.Add(1)
		}
	}()
	return done
}

// The client's connection takes nothing any more, though the client goes on
// sending. The platform ends that connection after its time for a standstill,
// and the resident stays: from the first message that this connection had not
// taken, all reach the client over its next one, in order.
func TestConnectH1ThatStandsStillEndsAndTheResidentStays(t *testing.T) {
	const stallTimeout = 3 * time.Second
	runH1StandstillTest(t, func(settings *ConnectHandlerSettings) {
		settings.ReadTimeout = stallTimeout
		// a write that hangs is not what ends the connection
		settings.WriteTimeout = time.Hour
	}, func(f *h1StandstillFixture) {
		closed := map[string]string{"carrier": "websocket", "reason": "write_error"}
		closedBefore := connectH1LifecycleMetric(f.t, "urnetwork_connect_h1_sessions_closed_total", closed)
		_, closeFirst := f.connect()
		defer closeFirst()
		resident := waitForResidentMoveTestResident(f.ctx, f.t, f.env.exchange, f.clientId, anyResidentMoveTestResident)

		writerCtx, cancelWriter := context.WithCancel(f.ctx)
		accepted := atomic.Int64{}
		startTime := time.Now()
		written := f.startWriter(writerCtx, resident, &accepted)
		defer func() {
			cancelWriter()
			<-written
		}()
		select {
		case <-f.finished:
		case <-time.After(20 * time.Second):
			f.t.Fatalf("the connection still stands still after %s, with %d messages", time.Since(startTime), accepted.Load())
		}
		if stood := time.Since(startTime); stood < stallTimeout {
			f.t.Errorf("the connection ended after %s, before its %s for a standstill", stood, stallTimeout)
		}
		if got := connectH1LifecycleMetric(f.t, "urnetwork_connect_h1_sessions_closed_total", closed) - closedBefore; got != 1 {
			f.t.Errorf("%v connections ended for their writer, want 1", got)
		}
		lost := int(accepted.Load())
		if lost == 0 {
			f.t.Error("premise: the connection that stood still took no message")
		}

		second, closeSecond := f.connect()
		defer closeSecond()
		// the resident may give the first connection a few more until it sees it end
		first := f.readIndex(second)
		if first < lost {
			f.t.Errorf("message %d came again, though the first connection had taken %d", first, lost)
		}
		for want := first + 1; want <= first+100; want += 1 {
			if index := f.readIndex(second); index != want {
				f.t.Fatalf("message %d came in the place of %d", index, want)
			}
		}
		if current := f.env.exchange.localResident(f.clientId); current != resident || resident.IsDone() {
			f.t.Error("the resident was replaced")
		}
	})
}

// The client's connection takes nothing for longer than a write may take, and
// then goes on. It stays, and every message arrives in order.
func TestConnectH1OutlastsAStandstill(t *testing.T) {
	const writeTimeout = 500 * time.Millisecond
	runH1StandstillTest(t, func(settings *ConnectHandlerSettings) {
		settings.WriteTimeout = writeTimeout
	}, func(f *h1StandstillFixture) {
		conn, closeConn := f.connect()
		defer closeConn()
		resident := waitForResidentMoveTestResident(f.ctx, f.t, f.env.exchange, f.clientId, anyResidentMoveTestResident)
		routeManager := resident.client.RouteManager()
		writer := routeManager.OpenMultiRouteWriter(clientconnect.DestinationId(clientconnect.Id(f.clientId)))
		defer routeManager.CloseMultiRouteWriter(writer)

		count := 0
		write := func(timeout time.Duration) bool {
			f.t.Helper()
			message := newLocalTransportTestMessage(count, h1StandstillTestMessageByteCount)
			delivered, err := writer.WriteDetailed(f.ctx, message, timeout)
			if err != nil || !delivered {
				clientconnect.MessagePoolReturn(message)
			}
			if err != nil {
				f.t.Fatal(err)
			}
			if delivered {
				count += 1
			}
			return delivered
		}
		// the first one waits for the connection, and the refused one stands for
		// the length of the standstill
		if !write(20 * time.Second) {
			f.t.Fatal("premise: the client's connection took nothing")
		}
		for write(4 * writeTimeout) {
		}
		select {
		case <-f.finished:
			f.t.Fatal("the connection ended during the standstill")
		default:
		}
		held := count
		for want := range held {
			if index := f.readIndex(conn); index != want {
				f.t.Fatalf("message %d came in the place of %d", index, want)
			}
		}
		for want := held; want < held+100; want += 1 {
			if !write(20 * time.Second) {
				f.t.Fatal("the connection takes nothing after the standstill")
			}
			if index := f.readIndex(conn); index != want {
				f.t.Fatalf("message %d came in the place of %d", index, want)
			}
		}
	})
}
