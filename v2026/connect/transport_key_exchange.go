// The key exchange of the client connections. Every admitted transport is counted
// (server.CountKeyExchangeConnection) by what its tls settled on, and so is every
// connection the front serves the api on, at its first request.
//
// A connection of a new enough app without a post-quantum key exchange is
// refused. DefaultKeyExchangeMinVersion is the first app release it applies to;
// the field `keyExchangeMinVersion` of the Redis move control
// (model/connect_move_control.go), absent by default, moves it to a later
// release or turns it off. A connection is refused only when all of these hold:
//   - the app's release is known, and at or after the minimum;
//   - the tls ended in this process, and its group has no ML-KEM part. Behind a
//     front that ends the tls itself, such as nginx, the group is unknown and
//     nothing is refused;
//   - one of our apps made it (server.KeyExchangeConnection.App). A browser
//     chooses its key exchange itself, so it is never refused;
//   - under the code's own minimum, this process has ended a post-quantum key
//     exchange of an app on the same carrier. A front that ends the clients'
//     tls and opens its own to this process, in an operator's deployment, may
//     offer no post-quantum group; every connection behind it then looks plain,
//     whatever the app offered, and refusing them would lock every new app out.
//     The sign counts for the carrier, not for each front: where apps also reach
//     this process directly on the carrier of such a front, the deployment sets
//     the field to off. A minimum the control sets is an operator's word, and
//     needs no such sign.
//
// An admitted connection that DefaultKeyExchangeMinVersion would refuse, because
// the control loosened it or nothing post-quantum was seen yet, is counted.
//
// The app offers the hybrid on every dial and drops a plain answer itself
// (connect net_key_exchange.go), so a refusal here is for a dial where that
// failed. It comes before the credential is looked up, and tells the app why:
//   - H1 (WebSocket and H1+) whose headers carry the release: 426 in place of
//     the 101, with the close code in X-UR-Close-Code. A client takes any answer
//     but 101 as a failed dial, and waits before the next;
//   - WebSocket with an auth frame: after its 101, one 5 byte binary message,
//     transport control 3 and the big-endian uint32 close reason 7, then a close
//     frame with code 4007, then the socket closes;
//   - H3 (QUIC, also DNS-carried): the connection closes with application error
//     code 4007, in place of the auth response.
//
// Each handler reads the control at start and every
// KeyExchangeControlRefreshInterval on its own goroutine, and keeps what it read.
// A read that fails keeps the last value, and before the first good read the
// code's minimum holds. A connection is judged once, when it is made.
//
// The api's connections are counted and never refused: an app that has to update
// learns that from the api.
//
// Safe for concurrent use.
package connect

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// the close code of the refusal: WebSocket's, QUIC's application error code, and
// the 426 answer's connect.HeaderCloseCode
const keyExchangeCloseCode = connect.KeyExchangeCloseCode

const keyExchangeCloseText = "key exchange not post-quantum"

// The first app release refused without a post-quantum key exchange, while the
// control sets none (ConnectHandlerSettings.KeyExchangeMinVersion). Every app
// from it on offers one on each dial.
const DefaultKeyExchangeMinVersion = "2026.12.1"

var errConnectKeyExchange = errors.New(keyExchangeCloseText)

var keyExchangeRefusalEnabledGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "key_exchange_refusal_enabled",
		Help:      "Whether this process's connect handler has a minimum app release for connections without a post-quantum key exchange: the code's, or the Redis control's keyExchangeMinVersion as last read, 1 a release, 0 none",
	},
)

var keyExchangeRefusalsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "key_exchange_refusals_total",
		Help:      "Client connections refused because their tls settled on no post-quantum key exchange, with the labels of key_exchange_connections_total",
	},
	[]string{"transport", "group", "version", "platform"},
)

var keyExchangeWouldRefuseCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "key_exchange_would_refuse_total",
		Help:      "Client connections admitted that a minimum release of " + DefaultKeyExchangeMinVersion + " would refuse, with the labels of key_exchange_connections_total",
	},
	[]string{"transport", "group", "version", "platform"},
)

func init() {
	prometheus.MustRegister(keyExchangeRefusalEnabledGauge, keyExchangeRefusalsCounter, keyExchangeWouldRefuseCounter)
}

// A client connection's key exchange, from its tls state: nil when the tls ended
// before this process. transport is server.KeyExchangeTransport..., by its
// carrier.
func newKeyExchangeConnection(
	target string,
	state *tls.ConnectionState,
	transport string,
	clientIp netip.Addr,
	clientInfo session.ClientInfo,
) *server.KeyExchangeConnection {
	carrier := transport
	if model.ActiveExtenderAddressPublished(clientIp) {
		transport = server.KeyExchangeTransportExtender
	}
	connection := &server.KeyExchangeConnection{
		Target:     target,
		Transport:  transport,
		Carrier:    carrier,
		AppVersion: clientInfo.AppVersion,
		DeviceType: clientInfo.DeviceType,
	}
	if state != nil && state.HandshakeComplete {
		connection.Group = state.CurveID
		connection.GroupKnown = true
	}
	return connection
}

// Counts a client connection to the api by its first request, which carries what
// the app reports. See nginx.TlsSettings.ApiConnectionObserver.
func countFrontApiKeyExchange(r *http.Request, transport string, clientAddr netip.Addr) {
	server.CountKeyExchangeConnection(newKeyExchangeConnection(
		server.KeyExchangeTargetApi,
		r.TLS,
		transport,
		clientAddr,
		session.ClientInfoFromHeader(r.Header),
	))
}

// The transport of a QUIC connection's carrier.
func keyExchangeTransportForCarrier(carrier ResidentCarrier) string {
	if carrier == ResidentCarrierH3Dns {
		return server.KeyExchangeTransportDns
	}
	return server.KeyExchangeTransportH3
}

// Whether a minimum release refuses the connection. An empty minimum refuses
// none.
func keyExchangeRefused(connection *server.KeyExchangeConnection, minVersion string) bool {
	return minVersion != "" &&
		connection.Plain() &&
		connection.App() &&
		server.AppVersionAtLeast(connection.AppVersion, minVersion)
}

// Whether to refuse the connection, counting it. The caller tells the client
// why and closes it.
func (self *ConnectHandler) refuseKeyExchange(connection *server.KeyExchangeConnection) bool {
	self.keyExchangeControl.observe(connection)
	if !keyExchangeRefused(connection, self.keyExchangeControl.minVersionFor(connection)) {
		return false
	}
	group, version, platform := connection.Labels(time.Now())
	keyExchangeRefusalsCounter.WithLabelValues(connection.Transport, group, version, platform).Inc()
	return true
}

// Counts an admitted transport, once.
func (self *ConnectHandler) countKeyExchange(connection *server.KeyExchangeConnection) {
	server.CountKeyExchangeConnection(connection)
	if keyExchangeRefused(connection, DefaultKeyExchangeMinVersion) {
		group, version, platform := connection.Labels(time.Now())
		keyExchangeWouldRefuseCounter.WithLabelValues(connection.Transport, group, version, platform).Inc()
	}
}

// Answers a refused H1 connection in place of its 101.
func writeConnectH1KeyExchangeRefusal(w http.ResponseWriter) {
	w.Header().Set(connect.HeaderCloseCode, strconv.Itoa(keyExchangeCloseCode))
	http.Error(w, keyExchangeCloseText, http.StatusUpgradeRequired)
}

// The H1 close message: transport control 3 and the key exchange reason.
func keyExchangeControlMessage() []byte {
	message := make([]byte, 5)
	message[0] = transportControlClose
	binary.BigEndian.PutUint32(message[1:5], connect.TransportCloseReasonKeyExchange)
	return message
}

// Sends the refusal on a WebSocket after its 101. The caller must be the
// connection's only writer and closes the connection afterwards.
func writeConnectH1KeyExchangeClose(ws connect.H1MessageConn, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if err := ws.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, keyExchangeControlMessage()); err != nil {
		return err
	}
	if websocketConn, ok := connect.H1WebSocketConn(ws); ok {
		return websocketConn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(keyExchangeCloseCode, keyExchangeCloseText),
			deadline,
		)
	}
	return nil
}

// Sends the refusal on an H3 connection, closing it.
func closeConnectQuicKeyExchange(conn *quic.Conn) error {
	return conn.CloseWithError(quic.ApplicationErrorCode(keyExchangeCloseCode), keyExchangeCloseText)
}

// A minimum release: empty refuses none.
type connectKeyExchangeMinVersion struct {
	version string
	// the control set it, rather than the code
	set bool
}

// The minimum of one handler, as the control last chose it. See the file
// header.
type connectKeyExchangeControl struct {
	ctx      context.Context
	settings *ConnectHandlerSettings
	read     func(ctx context.Context, ceiling model.ConnectMoveControlCeiling) (*model.ConnectMoveControl, error)

	// the minimum of the last good read; nil before it, when the code's holds
	value atomic.Pointer[connectKeyExchangeMinVersion]

	// the carriers (server.KeyExchangeConnection.Carrier) this process ended a
	// post-quantum key exchange of an app on. At most one entry a carrier.
	hybridCarriers sync.Map

	// owned by the loop: the last read failed. A failure is logged once until
	// a read succeeds.
	failing bool
}

// The handler's minimum, which reads the control until ctx ends.
func newConnectKeyExchangeControl(ctx context.Context, settings *ConnectHandlerSettings) *connectKeyExchangeControl {
	control := newConnectKeyExchangeControlWithStore(ctx, settings, model.GetConnectMoveControl)
	setKeyExchangeRefusalEnabledGauge(settings.KeyExchangeMinVersion != "")
	go server.HandleError(control.run)
	return control
}

// The minimum over an explicit store, without its loop. Tests drive its reads
// directly.
func newConnectKeyExchangeControlWithStore(
	ctx context.Context,
	settings *ConnectHandlerSettings,
	read func(ctx context.Context, ceiling model.ConnectMoveControlCeiling) (*model.ConnectMoveControl, error),
) *connectKeyExchangeControl {
	return &connectKeyExchangeControl{
		ctx:      ctx,
		settings: settings,
		read:     read,
	}
}

// The minimum as of the last good read, and the code's before it. A handler
// without a control refuses nothing.
func (self *connectKeyExchangeControl) minimum() connectKeyExchangeMinVersion {
	if self == nil {
		return connectKeyExchangeMinVersion{}
	}
	if value := self.value.Load(); value != nil {
		return *value
	}
	return connectKeyExchangeMinVersion{version: self.settings.KeyExchangeMinVersion}
}

// The minimum release the connection is held to, empty to admit it: the code's
// own holds on a carrier only once observe saw a post-quantum key exchange
// there.
func (self *connectKeyExchangeControl) minVersionFor(connection *server.KeyExchangeConnection) string {
	minimum := self.minimum()
	if minimum.version == "" || minimum.set {
		return minimum.version
	}
	if _, ok := self.hybridCarriers.Load(connection.Carrier); !ok {
		return ""
	}
	return minimum.version
}

// Notes that the connection's carrier reaches this process with the key
// exchange its app chose.
func (self *connectKeyExchangeControl) observe(connection *server.KeyExchangeConnection) {
	if self == nil || !connection.GroupKnown || connection.Plain() || !connection.App() {
		return
	}
	if _, ok := self.hybridCarriers.Load(connection.Carrier); !ok {
		self.hybridCarriers.Store(connection.Carrier, true)
	}
}

// Reads the control now, then every KeyExchangeControlRefreshInterval until ctx
// ends. A non-positive interval reads once.
func (self *connectKeyExchangeControl) run() {
	for {
		self.refresh()
		if self.settings.KeyExchangeControlRefreshInterval <= 0 {
			return
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.KeyExchangeControlRefreshInterval):
		}
	}
}

// Reads the control once. A read that fails or raises keeps the last value.
// Called only by the loop; tests call it in the loop's place.
func (self *connectKeyExchangeControl) refresh() {
	var control *model.ConnectMoveControl
	var err error
	server.HandleError(func() {
		readCtx, readCancel := context.WithTimeout(self.ctx, self.settings.KeyExchangeControlReadTimeout)
		defer readCancel()
		control, err = self.read(readCtx, model.ConnectMoveControlCeiling{
			KeyExchangeMinVersion: self.settings.KeyExchangeMinVersion,
		})
	}, func(readErr error) {
		err = readErr
	})
	if err != nil {
		if self.ctx.Err() != nil {
			// the handler is closing
			return
		}
		if !self.failing {
			self.failing = true
			glog.Infof("[c]key exchange control unavailable, keeping min version=%q (%s)\n", self.minimum().version, err)
		} else if glog.V(1) {
			glog.Infof("[c]key exchange control unavailable (%s)\n", err)
		}
		return
	}
	self.failing = false
	minimum := connectKeyExchangeMinVersion{
		version: control.KeyExchangeMinVersion,
		set:     control.KeyExchangeMinVersionSet,
	}
	if self.minimum() != minimum {
		glog.Infof("[c]key exchange control: min version=%q set=%t\n", minimum.version, minimum.set)
	}
	self.value.Store(&minimum)
	setKeyExchangeRefusalEnabledGauge(minimum.version != "")
}

// Exports whether the process's handler has a minimum release.
func setKeyExchangeRefusalEnabledGauge(enabled bool) {
	if enabled {
		keyExchangeRefusalEnabledGauge.Set(1)
	} else {
		keyExchangeRefusalEnabledGauge.Set(0)
	}
}
