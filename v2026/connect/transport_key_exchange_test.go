// The key exchange of client connections (transport_key_exchange.go): what
// refuses one, the operator's switch, and the refusal as a client of each carrier
// receives it. The hermetic tests need no database; the others run the production
// Connect entry points over real tls.
package connect

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/client_golang/prometheus/testutil"
	quic "github.com/urnetwork/quic-go/v2026"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A release at the tests' minimum, and one before it.
const (
	testKeyExchangeMinVersion = "2026.12.15"
	testKeyExchangeNewVersion = "2026.12.15-1075000000"
	testKeyExchangeOldVersion = "2026.12.14-1074999999"
)

// Only when all of the conditions hold: each alone, taken away, accepts.
func TestKeyExchangeRefusalNeedsEveryCondition(t *testing.T) {
	refused := server.KeyExchangeConnection{
		Target:     server.KeyExchangeTargetConnect,
		Transport:  server.KeyExchangeTransportH1,
		Group:      tls.X25519,
		GroupKnown: true,
		AppVersion: testKeyExchangeNewVersion,
		DeviceType: "android",
	}
	if !keyExchangeRefused(&refused, testKeyExchangeMinVersion) {
		t.Fatal("a plain connection of a new app is accepted")
	}
	for name, change := range map[string]func(connection *server.KeyExchangeConnection){
		"hybrid":                    func(connection *server.KeyExchangeConnection) { connection.Group = tls.X25519MLKEM768 },
		"another hybrid":            func(connection *server.KeyExchangeConnection) { connection.Group = tls.SecP384r1MLKEM1024 },
		"tls that ended elsewhere":  func(connection *server.KeyExchangeConnection) { connection.GroupKnown = false },
		"an older app":              func(connection *server.KeyExchangeConnection) { connection.AppVersion = testKeyExchangeOldVersion },
		"no version":                func(connection *server.KeyExchangeConnection) { connection.AppVersion = "" },
		"a version of another form": func(connection *server.KeyExchangeConnection) { connection.AppVersion = "connectctl 9.9.9" },
		"a browser":                 func(connection *server.KeyExchangeConnection) { connection.DeviceType = "web" },
		"a command line program":    func(connection *server.KeyExchangeConnection) { connection.DeviceType = "cli" },
		"a server":                  func(connection *server.KeyExchangeConnection) { connection.DeviceType = "server" },
		"no platform":               func(connection *server.KeyExchangeConnection) { connection.DeviceType = "unknown" },
	} {
		connection := refused
		change(&connection)
		if keyExchangeRefused(&connection, testKeyExchangeMinVersion) {
			t.Errorf("%s: refused", name)
		}
	}
	for _, minVersion := range []string{"", "on", "2026.12"} {
		if keyExchangeRefused(&refused, minVersion) {
			t.Errorf("a minimum of %q refuses", minVersion)
		}
	}
	for _, group := range []tls.CurveID{tls.CurveP256, tls.CurveP384, 0} {
		connection := refused
		connection.Group = group
		if !keyExchangeRefused(&connection, testKeyExchangeMinVersion) {
			t.Errorf("group %d is accepted", group)
		}
	}
	for _, deviceType := range []string{"ios", "macos", "windows", "linux"} {
		connection := refused
		connection.DeviceType = deviceType
		if !keyExchangeRefused(&connection, testKeyExchangeMinVersion) {
			t.Errorf("%s is accepted", deviceType)
		}
	}
}

// How a connection arrived, and whose tls it was.
func TestNewKeyExchangeConnection(t *testing.T) {
	clientInfo := session.ParseClientInfo(`{"v":1,"device_type":"ios","app_version":"2026.12.15"}`, "")
	client := netip.MustParseAddr("192.0.2.9")
	state := &tls.ConnectionState{HandshakeComplete: true, CurveID: tls.X25519}
	connection := newKeyExchangeConnection(server.KeyExchangeTargetConnect, state, server.KeyExchangeTransportH1, client, clientInfo)
	want := server.KeyExchangeConnection{
		Target: "connect", Transport: "h1", Carrier: "h1", Group: tls.X25519, GroupKnown: true, AppVersion: "2026.12.15", DeviceType: "ios",
	}
	if *connection != want {
		t.Errorf("connection %+v, want %+v", *connection, want)
	}
	// behind a front that ends the tls, and a handshake that is not over
	for _, state := range []*tls.ConnectionState{nil, {CurveID: tls.X25519}} {
		if connection := newKeyExchangeConnection(server.KeyExchangeTargetApi, state, server.KeyExchangeTransportH3, netip.Addr{}, clientInfo); connection.GroupKnown || connection.Plain() {
			t.Errorf("the group of %+v is known: %+v", state, connection)
		}
	}
	for carrier, transport := range map[ResidentCarrier]string{
		ResidentCarrierH3:      server.KeyExchangeTransportH3,
		ResidentCarrierH3Dns:   server.KeyExchangeTransportDns,
		ResidentCarrierUnknown: server.KeyExchangeTransportH3,
	} {
		if got := keyExchangeTransportForCarrier(carrier); got != transport {
			t.Errorf("carrier %v is %s, want %s", carrier, got, transport)
		}
	}
}

func testKeyExchangeControl(store *testTransportDelayControlStore) *connectKeyExchangeControl {
	return newConnectKeyExchangeControlWithStore(context.Background(), DefaultConnectHandlerSettings(), store.read)
}

// The code's release before the first read and whenever the field is absent. The
// field moves it later or turns it off, never earlier. A read that fails or
// raises keeps the last value, whatever chose it.
func TestConnectKeyExchangeControl(t *testing.T) {
	store := &testTransportDelayControlStore{}
	control := testKeyExchangeControl(store)
	unavailable := errors.New("synthetic redis unavailable")
	field := func(value string) map[string]string {
		return map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: value}
	}
	if DefaultKeyExchangeMinVersion != "2026.12.1" {
		t.Errorf("the code's minimum is %q", DefaultKeyExchangeMinVersion)
	}
	if control.minimum() != (connectKeyExchangeMinVersion{version: DefaultKeyExchangeMinVersion}) {
		t.Fatalf("before the first read the minimum is %+v", control.minimum())
	}
	if (*connectKeyExchangeControl)(nil).minimum() != (connectKeyExchangeMinVersion{}) {
		t.Fatal("a handler without a control has a minimum")
	}
	for _, step := range []struct {
		name   string
		fields map[string]string
		err    error
		raise  bool
		want   string
	}{
		{name: "a first read that fails", err: unavailable, want: DefaultKeyExchangeMinVersion},
		{name: "a first read that raises", raise: true, want: DefaultKeyExchangeMinVersion},
		{name: "absent", want: DefaultKeyExchangeMinVersion},
		{name: "absent beside the mover's fields", fields: map[string]string{model.ConnectMoveControlFieldMode: "on"}, want: DefaultKeyExchangeMinVersion},
		{name: "the code's release, set", fields: field(DefaultKeyExchangeMinVersion), want: DefaultKeyExchangeMinVersion},
		{name: "an earlier release", fields: field("2026.1.1"), want: DefaultKeyExchangeMinVersion},
		{name: "off", fields: field(model.ConnectKeyExchangeMinVersionOff)},
		{name: "a failed read after off", err: unavailable},
		{name: "set", fields: field(testKeyExchangeMinVersion), want: testKeyExchangeMinVersion},
		{name: "a failed read after set", err: unavailable, want: testKeyExchangeMinVersion},
		{name: "a raised read after set", raise: true, want: testKeyExchangeMinVersion},
		{name: "another release", fields: field(" 2026.12.20 \n"), want: "2026.12.20"},
		{name: "on is no release", fields: field("on")},
		{name: "set again", fields: field(testKeyExchangeMinVersion), want: testKeyExchangeMinVersion},
		{name: "no day", fields: field("2026.12")},
		{name: "no such day", fields: field("2026.2.30")},
		{name: "empty", fields: field("")},
		{name: "set a third time", fields: field(testKeyExchangeMinVersion), want: testKeyExchangeMinVersion},
		{name: "deleted", want: DefaultKeyExchangeMinVersion},
		{name: "a failed read after deleted", err: unavailable, want: DefaultKeyExchangeMinVersion},
	} {
		store.set(step.fields, step.err, step.raise)
		control.refresh()
		if got := control.minimum().version; got != step.want {
			t.Errorf("%s: %q, want %q", step.name, got, step.want)
		}
		if step.err == nil && !step.raise {
			enabled := 0.0
			if step.want != "" {
				enabled = 1
			}
			if got := testutil.ToFloat64(keyExchangeRefusalEnabledGauge); got != enabled {
				t.Errorf("%s: the gauge is %v, want %v", step.name, got, enabled)
			}
		}
	}
	// a program that embeds the handler without a minimum has none to loosen
	none := DefaultConnectHandlerSettings()
	none.KeyExchangeMinVersion = ""
	store.set(field(testKeyExchangeMinVersion), nil, false)
	embedded := newConnectKeyExchangeControlWithStore(context.Background(), none, store.read)
	embedded.refresh()
	if embedded.minimum() != (connectKeyExchangeMinVersion{}) {
		t.Errorf("a handler without a minimum took %+v from the control", embedded.minimum())
	}
	reads := store.readCount()
	handler := &ConnectHandler{keyExchangeControl: control}
	handler.refuseKeyExchange(&server.KeyExchangeConnection{})
	if store.readCount() != reads {
		t.Error("judging a connection read the control")
	}
}

// The loop reads at start, then every interval, and ends with its context; a
// switch reaches new connections within a quarter of a minute.
func TestConnectKeyExchangeControlLoop(t *testing.T) {
	settings := DefaultConnectHandlerSettings()
	if settings.KeyExchangeControlRefreshInterval <= 0 || settings.KeyExchangeControlReadTimeout <= 0 ||
		15*time.Second < settings.KeyExchangeControlRefreshInterval+settings.KeyExchangeControlReadTimeout {
		t.Errorf("a switch takes %s plus a read of %s", settings.KeyExchangeControlRefreshInterval, settings.KeyExchangeControlReadTimeout)
	}
	settings.KeyExchangeControlRefreshInterval = 5 * time.Millisecond
	store := &testTransportDelayControlStore{fields: map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: testKeyExchangeMinVersion}}
	ctx, cancel := context.WithCancel(context.Background())
	control := newConnectKeyExchangeControlWithStore(ctx, settings, store.read)
	done := make(chan struct{})
	go func() {
		defer close(done)
		control.run()
	}()
	await := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for control.minimum().version != want {
			if time.Now().After(deadline) {
				t.Fatalf("the loop did not apply %q", want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	await(testKeyExchangeMinVersion)
	store.set(nil, nil, false)
	await(DefaultKeyExchangeMinVersion)
	store.set(map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: model.ConnectKeyExchangeMinVersionOff}, nil, false)
	await("")
	store.set(map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: "2026.12.31"}, nil, false)
	await("2026.12.31")
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not end with its context")
	}
	settings.KeyExchangeControlRefreshInterval = 0
	once := &testTransportDelayControlStore{}
	newConnectKeyExchangeControlWithStore(context.Background(), settings, once.read).run()
	if once.readCount() != 1 {
		t.Errorf("a non-positive interval read %d times", once.readCount())
	}
}

// The code's minimum needs a sign that the carrier brings the app's own key
// exchange: one post-quantum handshake of an app there. A front that ends the
// clients' tls and dials on with a plain one would otherwise have every new app
// refused. The control's word needs no sign.
func TestConnectKeyExchangeDefaultNeedsAHybridOnTheCarrier(t *testing.T) {
	connection := func(carrier string, transport string, group tls.CurveID, deviceType string) *server.KeyExchangeConnection {
		return &server.KeyExchangeConnection{
			Target: server.KeyExchangeTargetConnect, Transport: transport, Carrier: carrier,
			Group: group, GroupKnown: true, AppVersion: testKeyExchangeNewVersion, DeviceType: deviceType,
		}
	}
	const h1 = server.KeyExchangeTransportH1
	const h3 = server.KeyExchangeTransportH3
	const extender = server.KeyExchangeTransportExtender
	for _, c := range []struct {
		name string
		// what the process saw before
		seen []*server.KeyExchangeConnection
		// the control's field, "" for absent
		field   string
		judged  *server.KeyExchangeConnection
		refused bool
	}{
		{name: "nothing seen", judged: connection(h1, h1, tls.X25519, "android")},
		{name: "only plain ones seen", seen: []*server.KeyExchangeConnection{connection(h1, h1, tls.X25519, "android"), connection(h1, h1, tls.CurveP256, "ios")}, judged: connection(h1, h1, tls.X25519, "android")},
		{name: "a hybrid of an app seen", seen: []*server.KeyExchangeConnection{connection(h1, h1, tls.X25519MLKEM768, "ios")}, judged: connection(h1, h1, tls.X25519, "android"), refused: true},
		{name: "a hybrid of a browser seen", seen: []*server.KeyExchangeConnection{connection(h1, h1, tls.X25519MLKEM768, "web")}, judged: connection(h1, h1, tls.X25519, "android")},
		{name: "a hybrid on another carrier", seen: []*server.KeyExchangeConnection{connection(h3, h3, tls.X25519MLKEM768, "ios")}, judged: connection(h1, h1, tls.X25519, "android")},
		{name: "a hybrid through an extender on another carrier", seen: []*server.KeyExchangeConnection{connection(h3, extender, tls.X25519MLKEM768, "ios")}, judged: connection(h1, extender, tls.X25519, "android")},
		{name: "a hybrid through an extender on the carrier", seen: []*server.KeyExchangeConnection{connection(h1, extender, tls.X25519MLKEM768, "ios")}, judged: connection(h1, h1, tls.X25519, "android"), refused: true},
		{name: "the control says so, nothing seen", field: DefaultKeyExchangeMinVersion, judged: connection(h1, h1, tls.X25519, "android"), refused: true},
		{name: "the control says off, a hybrid seen", field: model.ConnectKeyExchangeMinVersionOff, seen: []*server.KeyExchangeConnection{connection(h1, h1, tls.X25519MLKEM768, "ios")}, judged: connection(h1, h1, tls.X25519, "android")},
	} {
		for _, redis := range []string{"answers", "has never answered"} {
			if c.field != "" && redis != "answers" {
				continue
			}
			store := &testTransportDelayControlStore{}
			if c.field != "" {
				store.set(map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: c.field}, nil, false)
			}
			if redis != "answers" {
				store.set(nil, errors.New("synthetic redis unavailable"), false)
			}
			handler := &ConnectHandler{keyExchangeControl: testKeyExchangeControl(store)}
			handler.keyExchangeControl.refresh()
			for _, seen := range c.seen {
				if handler.refuseKeyExchange(seen) {
					t.Errorf("%s: refused %+v", c.name, seen)
				}
			}
			if refused := handler.refuseKeyExchange(c.judged); refused != c.refused {
				t.Errorf("%s, the store %s: refused=%t, want %t", c.name, redis, refused, c.refused)
			}
		}
	}
}

// An admitted connection is counted with its labels, and once more when the
// code's minimum would refuse it: before a sign that the carrier brings the
// app's key exchange, and when the control loosened the minimum.
func TestConnectCountsKeyExchanges(t *testing.T) {
	store := &testTransportDelayControlStore{}
	handler := &ConnectHandler{keyExchangeControl: testKeyExchangeControl(store)}
	plain := &server.KeyExchangeConnection{
		Target: server.KeyExchangeTargetConnect, Transport: server.KeyExchangeTransportDns, Carrier: server.KeyExchangeTransportDns,
		Group: tls.CurveP384, GroupKnown: true, AppVersion: testKeyExchangeNewVersion, DeviceType: "macos",
	}
	group, version, platform := plain.Labels(time.Now())
	if group != "other" || platform != "macos" {
		t.Fatalf("labels %s %s %s", group, version, platform)
	}
	wouldRefuse := keyExchangeWouldRefuseCounter.WithLabelValues(plain.Transport, group, version, platform)
	refusals := keyExchangeRefusalsCounter.WithLabelValues(plain.Transport, group, version, platform)
	before, refusalsBefore := testutil.ToFloat64(wouldRefuse), testutil.ToFloat64(refusals)

	if handler.refuseKeyExchange(plain) {
		t.Fatal("refused before a post-quantum key exchange was seen")
	}
	handler.countKeyExchange(plain)
	if got := testutil.ToFloat64(wouldRefuse) - before; got != 1 {
		t.Errorf("%v admitted ones counted, want 1", got)
	}
	hybrid := *plain
	hybrid.Group = tls.X25519MLKEM768
	handler.countKeyExchange(&hybrid)
	if got := testutil.ToFloat64(wouldRefuse) - before; got != 1 {
		t.Errorf("a hybrid counted as one the minimum would refuse: %v", got)
	}
	if got := testutil.ToFloat64(refusals) - refusalsBefore; got != 0 {
		t.Errorf("%v refusals counted, want none", got)
	}

	if handler.refuseKeyExchange(&hybrid) || !handler.refuseKeyExchange(plain) {
		t.Error("the minimum does not refuse the plain one only")
	}
	if got := testutil.ToFloat64(refusals) - refusalsBefore; got != 1 {
		t.Errorf("%v refusals counted, want 1", got)
	}

	store.set(map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: model.ConnectKeyExchangeMinVersionOff}, nil, false)
	handler.keyExchangeControl.refresh()
	if handler.refuseKeyExchange(plain) {
		t.Error("the control's off still refuses")
	}
	handler.countKeyExchange(plain)
	if got := testutil.ToFloat64(wouldRefuse) - before; got != 2 {
		t.Errorf("%v admitted ones counted with the minimum off, want 2", got)
	}
}

// What one client dial came to.
type testKeyExchangeOutcome struct {
	// the dial was admitted: its auth was answered and the connection stayed
	admitted bool
	// the refusal, as the carrier tells it
	refused bool
	detail  string
}

// Dials each carrier over tls that settles on group, with the app's release and
// platform, against the env's handler.
func dialKeyExchange(
	t testing.TB,
	ctx context.Context,
	env *peerDiscoveryEnv,
	carrier string,
	group tls.CurveID,
	token string,
	appVersion string,
	deviceType string,
) testKeyExchangeOutcome {
	t.Helper()
	instance := server.NewId()
	clientInfo := session.ClientInfo{Version: 1, DeviceType: deviceType, AppVersion: appVersion}
	headers := authenticationDeadlineHeaders(token, instance)
	headers.Set("X-UR-AppVersion", appVersion)
	headers.Set("X-UR-StreamLeaseVersion", "1")
	headers.Set(session.ClientInfoHeader, clientInfo.Json())
	authBytes, err := clientconnect.EncodeFrame(&protocol.Auth{
		ByJwt: token, InstanceId: instance.Bytes(), AppVersion: appVersion, ClientInfo: clientInfo.Json(), StreamLeaseVersion: 1,
	}, clientconnect.DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer clientconnect.MessagePoolReturn(authBytes)
	// the client's hello offers this group alone
	clientTls := &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1", CurvePreferences: []tls.CurveID{group}}

	if carrier == "h3" {
		conn, err := dialLoopbackQuic(ctx, fmt.Sprintf("127.0.0.1:%d", env.h3Port), clientTls, &quic.Config{MaxIdleTimeout: 20 * time.Second})
		if err != nil {
			t.Fatalf("h3: %v", err)
		}
		defer conn.CloseWithError(0, "")
		stream, err := conn.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SetDeadline(time.Now().Add(20 * time.Second))
		framer := clientconnect.NewFramer(env.handler.settings.FramerSettings)
		if err := framer.Write(stream, authBytes); err != nil {
			t.Fatal(err)
		}
		message, err := framer.Read(stream)
		if err == nil {
			clientconnect.MessagePoolReturn(message)
			return testKeyExchangeOutcome{admitted: true}
		}
		var applicationErr *quic.ApplicationError
		refused := errors.As(err, &applicationErr) && applicationErr.Remote &&
			applicationErr.ErrorCode == quic.ApplicationErrorCode(4007) && applicationErr.ErrorMessage == "key exchange not post-quantum"
		return testKeyExchangeOutcome{refused: refused, detail: err.Error()}
	}

	listener := httptest.NewUnstartedServer(http.HandlerFunc(env.handler.Connect))
	listener.TLS = &tls.Config{}
	listener.StartTLS()
	defer listener.Close()
	address := "wss" + listener.URL[len("https"):] + "/"
	dialer := &websocket.Dialer{HandshakeTimeout: 20 * time.Second, TLSClientConfig: clientTls}
	if carrier == "h1plus" {
		conn, err := clientconnect.DialFramedUpgrade(ctx, address, headers, dialer, clientconnect.H1FramerProtocol)
		if err == nil {
			conn.Close()
			return testKeyExchangeOutcome{admitted: true}
		}
		var rejection *clientconnect.HTTPUpgradeError
		refused := errors.As(err, &rejection) && rejection.StatusCode == http.StatusUpgradeRequired && rejection.KeyExchange
		return testKeyExchangeOutcome{refused: refused, detail: err.Error()}
	}
	frameAuth := carrier == "h1frame"
	if frameAuth {
		headers.Del("Authorization")
	}
	ws, response, err := dialer.DialContext(ctx, address, headers)
	if err != nil {
		outcome := testKeyExchangeOutcome{detail: err.Error()}
		if response != nil {
			outcome.refused = response.StatusCode == http.StatusUpgradeRequired &&
				response.Header.Get("X-UR-Close-Code") == strconv.Itoa(4007)
			outcome.detail = fmt.Sprintf("%s: status %d, close code %q", err, response.StatusCode, response.Header.Get("X-UR-Close-Code"))
			response.Body.Close()
		}
		return outcome
	}
	defer ws.Close()
	if !frameAuth {
		return testKeyExchangeOutcome{admitted: true}
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, authBytes); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, message, err := ws.ReadMessage()
	if err != nil {
		return testKeyExchangeOutcome{detail: err.Error()}
	}
	if len(message) != 5 || message[0] != clientconnect.TransportControlClose {
		return testKeyExchangeOutcome{admitted: true}
	}
	reason := binary.BigEndian.Uint32(message[1:])
	_, _, err = ws.ReadMessage()
	var closeErr *websocket.CloseError
	refused := reason == 7 && errors.As(err, &closeErr) && closeErr.Code == 4007 && closeErr.Text == "key exchange not post-quantum"
	return testKeyExchangeOutcome{refused: refused, detail: fmt.Sprintf("reason %d: %v", reason, err)}
}

// Every carrier refuses a plain connection of a new app, saying why, under the
// minimum the control sets, and admits it with the control's off. With no field
// the code's minimum refuses it once the carrier brought a post-quantum one.
// What the minimum does not cover is admitted throughout.
func TestConnectRefusesAPlainKeyExchange(t *testing.T) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()
		claims := newConnectAuthenticationWorkClaims(ctx)
		token := claims.Testing_Sign()
		// the test drives the reads in the loop's place
		store := &testTransportDelayControlStore{}
		control := testKeyExchangeControl(store)
		env.handler.keyExchangeControl = control
		carriers := []string{"websocket", "h1frame", "h1plus", "h3"}

		setMinVersion := func(value string) {
			if value == "" {
				store.set(nil, nil, false)
			} else {
				store.set(map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: value}, nil, false)
			}
			control.refresh()
		}
		for _, step := range []struct {
			minVersion string
			group      tls.CurveID
			appVersion string
			deviceType string
			refused    bool
		}{
			{minVersion: "", group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: model.ConnectKeyExchangeMinVersionOff, group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: testKeyExchangeMinVersion, group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android", refused: true},
			{minVersion: testKeyExchangeMinVersion, group: tls.CurveP256, appVersion: testKeyExchangeNewVersion, deviceType: "ios", refused: true},
			{minVersion: testKeyExchangeMinVersion, group: tls.X25519MLKEM768, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: testKeyExchangeMinVersion, group: tls.X25519, appVersion: testKeyExchangeOldVersion, deviceType: "android"},
			{minVersion: testKeyExchangeMinVersion, group: tls.X25519, appVersion: "", deviceType: "android"},
			{minVersion: testKeyExchangeMinVersion, group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "web"},
			{minVersion: "not a release", group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: model.ConnectKeyExchangeMinVersionOff, group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: "", group: tls.X25519, appVersion: testKeyExchangeNewVersion, deviceType: "android", refused: true},
			{minVersion: "", group: tls.X25519MLKEM768, appVersion: testKeyExchangeNewVersion, deviceType: "android"},
			{minVersion: "", group: tls.X25519, appVersion: "2026.11.30", deviceType: "android"},
		} {
			setMinVersion(step.minVersion)
			for _, carrier := range carriers {
				outcome := dialKeyExchange(t, ctx, env, carrier, step.group, token, step.appVersion, step.deviceType)
				if outcome.refused != step.refused || outcome.admitted == step.refused {
					t.Errorf("%s %+v: outcome %+v", carrier, step, outcome)
				}
			}
		}

		// plain http behind a front that ends the tls: the group is unknown
		setMinVersion(testKeyExchangeMinVersion)
		headers := authenticationDeadlineHeaders(token, server.NewId())
		headers.Set("X-UR-AppVersion", testKeyExchangeNewVersion)
		headers.Set(session.ClientInfoHeader, session.ClientInfo{Version: 1, DeviceType: "android", AppVersion: testKeyExchangeNewVersion}.Json())
		ws, _, err := (&websocket.Dialer{HandshakeTimeout: 20 * time.Second}).DialContext(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", env.port), headers)
		if err != nil {
			t.Errorf("a connection whose tls ended elsewhere is refused: %v", err)
		} else {
			ws.Close()
		}
	})
}

// A refused connection never reaches the credential's lookup, whatever it is.
func TestConnectKeyExchangeRefusalComesBeforeTheCredential(t *testing.T) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()
		token := testingRefusedClientToken(t, ctx)
		store := &testTransportDelayControlStore{fields: map[string]string{model.ConnectMoveControlFieldKeyExchangeMinVersion: testKeyExchangeMinVersion}}
		control := testKeyExchangeControl(store)
		control.refresh()
		env.handler.keyExchangeControl = control
		h1Queries := connectStateQueryMetric(t, "connect_h1", "handshake", "client", "no_active_row")
		h3Queries := connectStateQueryMetric(t, "connect_h3", "handshake", "client", "no_active_row")
		for _, carrier := range []string{"websocket", "h1frame", "h1plus", "h3"} {
			if outcome := dialKeyExchange(t, ctx, env, carrier, tls.X25519, token, testKeyExchangeNewVersion, "android"); !outcome.refused {
				t.Errorf("%s: outcome %+v", carrier, outcome)
			}
		}
		if got := connectStateQueryMetric(t, "connect_h1", "handshake", "client", "no_active_row") - h1Queries; got != 0 {
			t.Errorf("%v h1 state queries for refused connections", got)
		}
		if got := connectStateQueryMetric(t, "connect_h3", "handshake", "client", "no_active_row") - h3Queries; got != 0 {
			t.Errorf("%v h3 state queries for refused connections", got)
		}
	})
}

// The metrics push as the connect process pushes them: a label the push reserves
// would stop every metric of the process.
func TestKeyExchangeMetricsPushUnderStatsPushGrouping(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(keyExchangeRefusalEnabledGauge, keyExchangeRefusalsCounter, keyExchangeWouldRefuseCounter, server.Testing_KeyExchangeConnectionsCounter())
	labels := []string{"h1", "push-labels-test", "other", "unknown"}
	keyExchangeRefusalsCounter.WithLabelValues(labels...).Inc()
	keyExchangeWouldRefuseCounter.WithLabelValues(labels...).Inc()
	server.Testing_KeyExchangeConnectionsCounter().WithLabelValues(append([]string{"api"}, labels...)...).Inc()
	defer func() {
		keyExchangeRefusalsCounter.DeleteLabelValues(labels...)
		keyExchangeWouldRefuseCounter.DeleteLabelValues(labels...)
		server.Testing_KeyExchangeConnectionsCounter().DeleteLabelValues(append([]string{"api"}, labels...)...)
	}()
	pushServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer pushServer.Close()
	// the job is the push client's own label; every other reserved name groups
	pusher := push.New(pushServer.URL, "connect").Gatherer(registry)
	for _, labelName := range server.StatsPushReservedLabelNames() {
		if labelName != "job" {
			pusher = pusher.Grouping(labelName, "test")
		}
	}
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
}
