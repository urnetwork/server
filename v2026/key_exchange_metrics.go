package server

// The key exchange of the client connections our tls ends: which group each one
// settled on, by target, transport, app release and platform. It shows who still
// connects without a post-quantum key exchange, before anything refuses
// them (connect/transport_key_exchange.go).
//
// Every label is a closed set, whatever a client sends, and no label carries an
// address, a name or an id. A series appears when it is first seen, and a
// process holds at most keyExchangeMaxSeries of them: past that, a new one is
// counted under version and platform other.
//
// Safe for concurrent use.

import (
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
)

// What a client connected to. The label is not service, which the metrics push
// adds itself (StatsPushReservedLabelNames).
const (
	KeyExchangeTargetConnect = "connect"
	KeyExchangeTargetApi     = "api"
)

// How a client connection arrived.
const (
	// tls over tcp: h1 (WebSocket and H1+) to connect, h1 and h2 to the api
	KeyExchangeTransportH1 = "h1"
	// quic
	KeyExchangeTransportH3 = "h3"
	// quic carried in dns
	KeyExchangeTransportDns = "dns"
	// any of these, from the address of an active extender
	KeyExchangeTransportExtender = "extender"
)

const (
	keyExchangeGroupHybrid      = "X25519MLKEM768"
	keyExchangeGroupX25519      = "X25519"
	keyExchangeGroupOtherHybrid = "other_hybrid"
	keyExchangeGroupOther       = "other"
	// our process did not end the connection's tls
	keyExchangeGroupUnknown = "unknown"

	keyExchangeVersionOlder = "older"

	// no platform reported, or none that is known
	keyExchangePlatformUnknown = "unknown"
	// of the series past the cap
	keyExchangePlatformOther = "other"

	// the release months, the current one included, that keep their own label
	keyExchangeVersionMonths = 3
	// the series one process holds. An expected process has 100 to 200; this
	// bounds whatever clients send.
	keyExchangeMaxSeries = 400
)

// KeyExchangeConnection is one client connection's key exchange and who made it.
type KeyExchangeConnection struct {
	// KeyExchangeTarget...
	Target string
	// KeyExchangeTransport...
	Transport string
	// the transport the connection arrived on whoever carried it: Transport,
	// but never KeyExchangeTransportExtender
	Carrier string
	// the group the handshake settled on, when GroupKnown: false for a
	// connection whose tls ended before this process
	Group      tls.CurveID
	GroupKnown bool
	// as the client reports them, empty for a client that does not
	AppVersion string
	DeviceType string
}

// Plain reports whether the connection's key exchange is known to have no
// ML-KEM part.
func (self *KeyExchangeConnection) Plain() bool {
	return self.GroupKnown && !connect.IsPostQuantumKeyExchange(self.Group)
}

// Labels are the group, version and platform the connection is counted under.
func (self *KeyExchangeConnection) Labels(now time.Time) (group string, version string, platform string) {
	return keyExchangeGroupLabel(self.Group, self.GroupKnown),
		keyExchangeVersionLabel(self.AppVersion, now),
		keyExchangePlatformLabel(self.DeviceType)
}

// The bounded release and platform labels of what a client reports, as the
// key exchange counter labels them: the release month of the newest months,
// older, other or unknown, and a known platform or unknown.
func ClientReleaseLabels(appVersion string, deviceType string, now time.Time) (version string, platform string) {
	return keyExchangeVersionLabel(appVersion, now), keyExchangePlatformLabel(deviceType)
}

// App reports whether one of our apps made the connection, by the device type it
// declared. A browser (web) chooses its key exchange itself, and cli and server
// are other programs.
func (self *KeyExchangeConnection) App() bool {
	switch self.DeviceType {
	case "android", "ios", "macos", "windows", "linux":
		return true
	default:
		return false
	}
}

// The group's label.
func keyExchangeGroupLabel(group tls.CurveID, known bool) string {
	switch {
	case !known:
		return keyExchangeGroupUnknown
	case group == tls.X25519MLKEM768:
		return keyExchangeGroupHybrid
	case group == tls.X25519:
		return keyExchangeGroupX25519
	case connect.IsPostQuantumKeyExchange(group):
		return keyExchangeGroupOtherHybrid
	default:
		return keyExchangeGroupOther
	}
}

// The release month of an app version for the newest keyExchangeVersionMonths
// months, older before them, and AppVersionLabel's words for no version and for
// anything else.
func keyExchangeVersionLabel(appVersion string, now time.Time) string {
	// a release inside its window has its day, and an older one its month
	label := AppVersionLabel(appVersion, now)
	if label == AppVersionLabelUnknown || label == AppVersionLabelOther {
		return label
	}
	var year, month int
	if n, err := fmt.Sscanf(label, "%d.%d", &year, &month); n < 2 || err != nil {
		return AppVersionLabelOther
	}
	now = now.UTC()
	if keyExchangeVersionMonths <= (now.Year()*12+int(now.Month()))-(year*12+month) {
		return keyExchangeVersionOlder
	}
	return fmt.Sprintf("%d.%d", year, month)
}

// The platform of a declared device type (session.ClientInfo).
func keyExchangePlatformLabel(deviceType string) string {
	switch deviceType {
	case "android", "ios", "macos", "windows", "linux", "web", "cli", "server":
		return deviceType
	default:
		return keyExchangePlatformUnknown
	}
}

var keyExchangeConnectionsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "key_exchange_connections_total",
		Help:      "Client connections by the key exchange their tls settled on: target (connect: authenticated transports; api: connections that made a request), transport (h1, h3, dns, extender: from an active extender's address), group (X25519MLKEM768, X25519, other_hybrid, other; unknown: tls ended elsewhere), version (the app's release month for the newest three, older, other, unknown) and platform (android, ios, macos, windows, linux, web, cli, server, unknown); version and platform other past 400 series",
	},
	[]string{"target", "transport", "group", "version", "platform"},
)

func init() {
	prometheus.MustRegister(keyExchangeConnectionsCounter)
}

// Counts connections under at most maxSeries label sets.
type keyExchangeCounts struct {
	counter   *prometheus.CounterVec
	maxSeries int

	stateLock sync.Mutex
	labelSets map[[5]string]bool
}

func newKeyExchangeCounts(counter *prometheus.CounterVec, maxSeries int) *keyExchangeCounts {
	return &keyExchangeCounts{
		counter:   counter,
		maxSeries: maxSeries,
		labelSets: map[[5]string]bool{},
	}
}

var defaultKeyExchangeCounts = newKeyExchangeCounts(keyExchangeConnectionsCounter, keyExchangeMaxSeries)

// Counts one connection at now.
func (self *keyExchangeCounts) count(connection *KeyExchangeConnection, now time.Time) {
	group, version, platform := connection.Labels(now)
	labelSet := [5]string{connection.Target, connection.Transport, group, version, platform}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.labelSets[labelSet] && self.maxSeries <= len(self.labelSets) {
			// the folded sets are few, and always have room
			labelSet[3] = AppVersionLabelOther
			labelSet[4] = keyExchangePlatformOther
		}
		self.labelSets[labelSet] = true
	}()
	self.counter.WithLabelValues(labelSet[:]...).Inc()
}

// CountKeyExchangeConnection counts one client connection.
func CountKeyExchangeConnection(connection *KeyExchangeConnection) {
	defaultKeyExchangeCounts.count(connection, time.Now())
}

// Testing_KeyExchangeConnectionsCounter is the counter of
// CountKeyExchangeConnection.
func Testing_KeyExchangeConnectionsCounter() *prometheus.CounterVec {
	return keyExchangeConnectionsCounter
}
