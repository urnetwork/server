//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The one private TLS front of a hosted, store or island world (INTEGRATION.md 10.8, items 10 and 11). The sdk's app
// and each stock `ur` process reach every service at the origins of the host table built into both, so a sign-in, a
// DPoP proof and a store's name mean the same on each device. The front names the device behind each call, keeps the
// calls, takes a device offline, and acts a fault out where a test put it, counting each time it did.

package sidecare2e

import (
	"bytes"
	"crypto/tls"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
)

// The device a call came from when no `ur` process made it: the sdk's app runs in the test's own process.
const userVariantPhone = "phone"

// A call for an origin the front does not serve: a name outside its host table.
var errUserVariantOrigin = errors.New("the variant world serves no such origin")

// A log's move between its device and our servers, and each question about it, goes to this path of api.
const userVariantLogMovePath = "/network/config/adopt"

// Whether body asks api where the network's log stands and says nothing besides (controller's NetworkLogMoveStepState):
// it names no move and carries no Genesis, entry, row or config of a log.
func userVariantLogQuestion(body []byte) bool {
	members := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &members); err != nil {
		return false
	}
	step := ""
	if err := json.Unmarshal(members["step"], &step); err != nil || step != controller.NetworkLogMoveStepState {
		return false
	}
	delete(members, "step")
	for _, member := range members {
		if string(member) != "null" {
			return false
		}
	}
	return true
}

// One call the front took. It keeps no query, header or body, which may carry a credential.
type userVariantCall struct {
	Device string
	// when the front took it and when it was over, a platform's socket once it closed
	At   time.Time
	Over time.Time
	// api, auth, evs, gkm, sockets, dns or platform, "" for an origin the front does not serve
	Service string
	// the host and port an origin the front does not serve was asked for, "" for a service's
	Origin string
	Method string
	Path   string
	// the body's bytes as its caller declared them, -1 where it declared none
	ByteCount int64
	// a call to userVariantLogMovePath that only asks (userVariantLogQuestion)
	LogQuestion bool
	// 0 for a call that got no answer
	Status int
	// how the front itself ended it: "origin", "offline", "status", "held", "lost" or "cut"
	Fault string
}

// A fault on the calls it matches, "" matching any. With Status the front answers that and the service never sees the
// call; with Hangs the front takes the call and never answers, until its device gives it up; without either, the service
// serves the call and its answer is lost on the way back.
type userVariantFault struct {
	Device     string
	Service    string
	Method     string
	PathPrefix string
	// what the path ends with, for one route of any repo's
	PathSuffix string
	Status     int
	Hangs      bool
	// how many calls it acts on, 0 for every one until it is stopped
	Count int
	// acts on the first call alone of each service, method and path, whatever ids the path names; never on the
	// platform's sockets, which have no one answer
	FirstOfEach bool
}

// The ids and numbers in a path, which make no other request of it.
var userVariantPathId = regexp.MustCompile(`/([0-9a-fA-F-]{16,}|[^/]{40,}|[0-9]+)\b`)

// Whether the fault is meant for a call like this one.
func (self *userVariantFault) matches(call *userVariantCall) bool {
	return (self.Device == "" || self.Device == call.Device) && (self.Service == "" || self.Service == call.Service) &&
		(self.Method == "" || self.Method == call.Method) && strings.HasPrefix(call.Path, self.PathPrefix) &&
		strings.HasSuffix(call.Path, self.PathSuffix)
}

// A fault put on the front.
type userVariantFaultRun struct {
	ingress *userVariantIngress
	fault   userVariantFault
	acted   int
	stopped bool
	// each call a FirstOfEach fault has acted on
	acts map[string]bool
	// the calls it acted on, in order, with no id of a path: what a run's log says the fault met
	met []string
}

// Whether the fault acts on a call it matches, which it then counts. Called with the front's lock.
func (self *userVariantFaultRun) actWithLock(call *userVariantCall) bool {
	if self.stopped || (0 < self.fault.Count && self.fault.Count <= self.acted) || !self.fault.matches(call) {
		return false
	}
	name := call.Service + " " + call.Method + " " + userVariantPathId.ReplaceAllString(call.Path, "/*")
	if self.fault.FirstOfEach {
		if call.Service == "platform" || self.acts[name] {
			return false
		}
		self.acts[name] = true
	}
	self.acted += 1
	self.met = append(self.met, name)
	return true
}

// How many calls it acted on.
func (self *userVariantFaultRun) Acted() int {
	self.ingress.stateLock.Lock()
	defer self.ingress.stateLock.Unlock()
	return self.acted
}

// The calls it acted on, in order.
func (self *userVariantFaultRun) Met() []string {
	self.ingress.stateLock.Lock()
	defer self.ingress.stateLock.Unlock()
	return slices.Clone(self.met)
}

// Ends it, and answers how many calls it acted on.
func (self *userVariantFaultRun) Stop() int {
	self.ingress.stateLock.Lock()
	defer self.ingress.stateLock.Unlock()
	self.stopped = true
	return self.acted
}

// How a front serves.
type userVariantIngressSettings struct {
	// The most calls kept, the oldest dropped first and counted.
	CallMaxCount int
	// How long the front's certificate holds, longer for a device whose clock a case moves on.
	CertificateLifetime time.Duration
	// Given the head and body of each request a service gets from a device, but for the platform's sockets; nil for none.
	// They hold the device's credentials, so a case keeps nothing of them past its end.
	Tee func(device string, head []byte, body []byte)
	// The browser origins that may call a service, as the load balancer's cors_origins name them.
	CorsOrigins []string
}

// The settings of a world whose devices share the machine's clock.
func DefaultUserVariantIngressSettings() *userVariantIngressSettings {
	return &userVariantIngressSettings{CallMaxCount: 20000, CertificateLifetime: time.Hour, CorsOrigins: []string{"https://ur.io", "https://sidecar.ur.io"}}
}

// The load balancer's lists for a browser origin it serves (warp's addCorsHeaders).
var userVariantCorsHeaders = map[string]string{
	"Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, OPTIONS",
	"Access-Control-Allow-Headers": "DNT,User-Agent,X-Requested-With,If-Modified-Since,Cache-Control,Content-Type,Range,X-Client-Version,X-UR-ClientInfo," +
		"X-UR-Intended-Network-Id,Authorization,Accept,Mcp-Session-Id,MCP-Protocol-Version,Last-Event-ID,DPoP,If-Match,If-None-Match,X-UR-X402," +
		"PAYMENT-SIGNATURE,X-PAYMENT,Idempotency-Key,X-UR-Idempotency-Key",
	"Access-Control-Expose-Headers": "Content-Length,Content-Range,Accept,Mcp-Session-Id,MCP-Protocol-Version,Last-Event-ID,ETag,Retry-After,Date," +
		"Sidecar-Tls-Group,PAYMENT-REQUIRED,PAYMENT-RESPONSE,X-PAYMENT-RESPONSE,Idempotent-Replayed",
}

// What the load balancer adds to every answer: the TLS group of the connection it ended, which a page cannot see, and
// for a browser origin it serves, what that origin may send and read.
func (self *userVariantIngress) addBalancerHeaders(writer http.ResponseWriter, request *http.Request) {
	if request.TLS != nil {
		writer.Header().Set("Sidecar-Tls-Group", request.TLS.CurveID.String())
	}
	if origin := request.Header.Get("Origin"); slices.Contains(self.settings.CorsOrigins, origin) {
		writer.Header().Set("Access-Control-Allow-Origin", origin)
		for name, value := range userVariantCorsHeaders {
			writer.Header().Set(name, value)
		}
	}
}

// The one front that every device of a variant world reaches the services through. It knows which device each call is
// from, keeps the calls, takes a device off its network, and makes the faults that a case asks for.
type userVariantIngress struct {
	settings *userVariantIngressSettings
	client   *sidecar.SidecarSettings
	address  string
	// each served host to its service, and the authorities a device may tunnel to
	services    map[string]string
	authorities map[string]bool
	// The certificate authority both kinds of device add to their roots.
	RootPath string

	stateLock sync.Mutex
	api       http.RoundTripper
	platform  http.Handler
	conns     map[string]net.Conn
	devices   map[string]string
	offline   map[string]bool
	cuts      map[string]*userVariantCut
	answerCut *userVariantAnswerCut
	// what each device's proxy sent the front since the world opened
	sentByteCounts map[string]int64
	calls          []userVariantCall
	droppedCalls   int
	faults         []*userVariantFaultRun
}

// Listens at the port the host table names, on loopback. The world behind it comes with serve, since the world is made
// from the origins this front has.
func newUserVariantIngress(t testing.TB, client *sidecar.SidecarSettings, settings *userVariantIngressSettings) *userVariantIngress {
	t.Helper()
	self := &userVariantIngress{settings: settings, client: client, services: map[string]string{}, authorities: map[string]bool{},
		conns: map[string]net.Conn{}, devices: map[string]string{}, offline: map[string]bool{}, cuts: map[string]*userVariantCut{}, sentByteCounts: map[string]int64{}}
	port := ""
	names := map[string]bool{}
	for service, origin := range map[string]string{"api": client.ApiUrl, "auth": client.AuthUrl, "platform": client.PlatformUrl, "evs": client.EvsUrl,
		"gkm": client.GkmUrl, "dns": client.DnsUrl, "sockets": client.SocketsUrl} {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "wss") {
			t.Fatalf("the host table's %s origin is no TLS origin: %q", service, origin)
		}
		at := parsed.Port()
		if at == "" {
			at = "443"
		}
		if port != "" && port != at {
			t.Fatal("the variant world needs one TLS port for every origin of its host table")
		}
		port = at
		self.services[parsed.Hostname()] = service
		self.authorities[net.JoinHostPort(parsed.Hostname(), at)] = true
		names[parsed.Hostname()] = true
	}
	// a host of the table no service here answers for has a certificate its callers trust, as the real one has
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range table.Hosts {
		names[entry.Host] = true
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatalf("bind the variant world's private TLS port: %v", err)
	}
	self.address = listener.Addr().String()
	// named, since OpenSSL takes a certificate whose issuer and subject are both empty for one that signed itself
	root, rootKey, err := newS12SdkAuthority(pkix.Name{CommonName: "variant world ingress root"}, settings.CertificateLifetime)
	if err != nil {
		t.Fatal(err)
	}
	certificate, rootPath := signS12SdkCertificate(t, names, root, rootKey)
	self.RootPath = rootPath
	server := httptest.NewUnstartedServer(self)
	server.Listener.Close()
	server.Listener = &userVariantFrontListener{Listener: listener, ingress: self}
	server.Config.ConnState = self.track
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	userVariantCleanup(t, func() {
		self.closeConns(func(string) bool { return true })
		server.Close()
	})
	t.Setenv(connect.ExtraRootCAFileEnv, rootPath)
	return self
}

// The sdk's app has no proxy setting and finds the front by name, so the worker's hosts file names each origin of the
// table the binaries were built with, as testdata/store5 and its hosts file do (container/needs.tsv).
func (self *userVariantIngress) requireHosts(t testing.TB) {
	t.Helper()
	for host := range self.services {
		addresses, err := net.DefaultResolver.LookupNetIP(t.Context(), "ip", host)
		if err != nil || slices.ContainsFunc(addresses, func(address netip.Addr) bool { return !address.Unmap().IsLoopback() }) {
			t.Skipf("requires binaries built with a host table whose names the hosts file has on loopback (e2e run --host-table store5): %s is not there", host)
		}
	}
}

// Starts forwarding: every service through api, the platform's sockets to the exchange at platformUrl.
func (self *userVariantIngress) serve(api http.RoundTripper, platformUrl string) error {
	exchange, err := url.Parse(platformUrl)
	if err != nil {
		return err
	}
	exchange.Scheme = "http"
	platform := httputil.NewSingleHostReverseProxy(exchange)
	platform.Transport = &http.Transport{}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.api, self.platform = api, platform
	return nil
}

// Keeps each live connection until it closes (forget), so a device that goes offline loses the ones it has, the
// platform's sockets among them.
func (self *userVariantIngress) track(conn net.Conn, state http.ConnState) {
	if state != http.StateNew {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.conns[conn.RemoteAddr().String()] = conn
}

// Forgets the connection from address, and whose it was.
func (self *userVariantIngress) forget(address string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.conns, address)
	delete(self.devices, address)
}

// The front's listener, whose connections tell the front as they close. net/http does not: a connection that a
// platform's socket took over is http.StateHijacked to it for good, never http.StateClosed.
type userVariantFrontListener struct {
	net.Listener
	ingress *userVariantIngress
}

// See net.Listener.
func (self *userVariantFrontListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &userVariantFrontConn{Conn: conn, ingress: self.ingress}, nil
}

// One device's connection at the front.
type userVariantFrontConn struct {
	net.Conn
	ingress *userVariantIngress
	closing sync.Once
}

// Has the front forget the connection before its port is free again. A name kept past it would be the next device's that
// dials from the port: the phone's calls would be a laptop's, and go on while the phone is offline. Once, since a second
// close may come after another connection has the port.
func (self *userVariantFrontConn) Close() error {
	self.closing.Do(func() { self.ingress.forget(self.RemoteAddr().String()) })
	return self.Conn.Close()
}

// Closes the connections of each device chosen, and counts them. Each keeps its name until it closes, so a call that
// comes on it meanwhile is still that device's.
func (self *userVariantIngress) closeConns(chosen func(device string) bool) (closed int) {
	self.stateLock.Lock()
	var closing []net.Conn
	for address, conn := range self.conns {
		if chosen(self.deviceWithLock(address)) {
			closing = append(closing, conn)
		}
	}
	self.stateLock.Unlock()
	for _, conn := range closing {
		conn.Close()
	}
	return len(closing)
}

// The device whose connection this is. One that no proxy told of is the phone's.
func (self *userVariantIngress) deviceWithLock(address string) string {
	if device, ok := self.devices[address]; ok {
		return device
	}
	return userVariantPhone
}

// Cuts device from every service, its live connections included, or lets it back. The count is of the connections that
// ended, which tells whether a cut that is over at once met anything.
func (self *userVariantIngress) SetOffline(device string, offline bool) (closed int) {
	self.stateLock.Lock()
	self.offline[device] = offline
	self.stateLock.Unlock()
	if offline {
		closed = self.closeConns(func(other string) bool { return other == device })
	}
	return closed
}

// A device's network that ends while it sends.
type userVariantCut struct {
	left int64
	done chan struct{}
	// Whether the transfer to cut is under way: what the device sends before that is not counted. Nil once it is.
	begun func() bool
}

// Takes device offline once it has sent byteCount more bytes, so a transfer under way stops half way through. The answer
// closes then, and SetOffline lets the device back. It counts what a `ur` device sends through its own proxy; the sdk's
// app has none.
func (self *userVariantIngress) CutAfter(device string, byteCount int64) <-chan struct{} {
	return self.CutAfterBegun(device, byteCount, nil)
}

// CutAfter, counted from the device's first write that finds the transfer under way. A device back from an outage first
// sends again what it had not heard of, up to its resend queue, which would spend the count of a cut set by then. Asked
// at each write of the device until it says so.
func (self *userVariantIngress) CutAfterBegun(device string, byteCount int64, begun func() bool) <-chan struct{} {
	cut := &userVariantCut{left: byteCount, done: make(chan struct{}), begun: begun}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cuts[device] = cut
	return cut.done
}

// Answers of a service that lose their connection on the way to their device.
type userVariantAnswerCut struct {
	device    string
	service   string
	byteCount int64
	left      int
	done      chan struct{}
}

// Ends the connection of the next count answers of service to device that are longer than byteCount, once so much of each
// went out, so a read under way loses its answer in the middle. The device stays online. Closed once all were cut.
func (self *userVariantIngress) CutAnswers(device string, service string, byteCount int64, count int) <-chan struct{} {
	cut := &userVariantAnswerCut{device: device, service: service, byteCount: byteCount, left: count, done: make(chan struct{})}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answerCut = cut
	return cut.done
}

// Copies an answer to its device, and says whether CutAnswers cut it instead.
func (self *userVariantIngress) copyAnswer(writer http.ResponseWriter, body io.Reader, call *userVariantCall) (cut bool) {
	self.stateLock.Lock()
	answerCut := self.answerCut
	self.stateLock.Unlock()
	if answerCut != nil && answerCut.device == call.Device && answerCut.service == call.Service {
		next := make([]byte, 1)
		if _, err := io.CopyN(writer, body, answerCut.byteCount); err != nil {
			return false
		}
		if _, err := io.ReadFull(body, next); err != nil {
			return false
		}
		cut = func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if answerCut.left <= 0 {
				return false
			}
			answerCut.left -= 1
			if answerCut.left == 0 {
				close(answerCut.done)
			}
			return true
		}()
		if cut {
			_ = http.NewResponseController(writer).Flush()
			return true
		}
		_, _ = writer.Write(next)
	}
	_, _ = io.Copy(writer, body)
	return false
}

// What each device's proxy has sent the front so far.
func (self *userVariantIngress) sentSoFar() map[string]int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.sentByteCounts)
}

// What a device's proxy sends to the front, counted against its cut.
type userVariantUpload struct {
	ingress  *userVariantIngress
	device   string
	upstream io.Writer
}

// Passes the bytes on, and counts them.
func (self *userVariantUpload) Write(data []byte) (int, error) {
	n, err := self.upstream.Write(data)
	self.ingress.sent(self.device, int64(n))
	return n, err
}

// Counts what a device sent. Once that uses its cut up, the device is offline and its connections end.
func (self *userVariantIngress) sent(device string, byteCount int64) {
	self.stateLock.Lock()
	self.sentByteCounts[device] += byteCount
	cut := self.cuts[device]
	var begun func() bool
	if cut != nil {
		begun = cut.begun
	}
	self.stateLock.Unlock()
	if cut == nil || begun != nil && !begun() {
		return
	}
	self.stateLock.Lock()
	cut.begun = nil
	cut.left -= byteCount
	ended := cut.left <= 0 && self.cuts[device] == cut
	if ended {
		delete(self.cuts, device)
		self.offline[device] = true
	}
	self.stateLock.Unlock()
	if ended {
		self.closeConns(func(other string) bool { return other == device })
		close(cut.done)
	}
}

// Lets devices reach hosts of the table through their proxies, or no longer. A host this world runs no service for then
// answers a TLS handshake, which is all that a check of the hosts asks of it, and no request.
func (self *userVariantIngress) Reach(reached bool, hosts ...string) {
	_, port, _ := net.SplitHostPort(self.address)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, host := range hosts {
		self.authorities[net.JoinHostPort(host, port)] = reached
	}
}

// Puts a fault on the calls it matches.
func (self *userVariantIngress) AddFault(fault userVariantFault) *userVariantFaultRun {
	run := &userVariantFaultRun{ingress: self, fault: fault, acts: map[string]bool{}}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.faults = append(self.faults, run)
	return run
}

// Disturb for a world whose devices reach it through a front of their own, where a fault may pick one device's calls. The
// front loses the answer of a call it meets, unless the fault names a status.
func (self *userVariantRun) DisturbFront(t testing.TB, front *userVariantIngress, point, count uint64, fault userVariantFault) (over func()) {
	t.Helper()
	if !self.Picks(point, count) {
		return func() {}
	}
	run := front.AddFault(fault)
	return func() {
		t.Helper()
		acted := run.Stop()
		if acted == 0 {
			t.Fatalf("%s: no call met the fault at point %d: %+v", self.Case, point, fault)
		}
		self.AddFaults(acted)
		t.Logf("%s: %d calls of %q (%s %s%s%s) met the fault at point %d: %q", self.Case, acted, fault.Device, fault.Method, fault.Service, fault.PathPrefix, fault.PathSuffix, point, run.Met())
	}
}

// The calls kept that match, "" matching any, oldest first.
func (self *userVariantIngress) Calls(device string, service string, pathPrefix string) []userVariantCall {
	filter := &userVariantFault{Device: device, Service: service, PathPrefix: pathPrefix}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	kept := []userVariantCall{}
	for i := range self.calls {
		if filter.matches(&self.calls[i]) {
			kept = append(kept, self.calls[i])
		}
	}
	return kept
}

// Keeps a call that is over. The oldest goes where there are more than the settings allow.
func (self *userVariantIngress) keep(call *userVariantCall) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	call.Over = time.Now()
	if call.At.IsZero() {
		call.At = call.Over
	}
	if over := len(self.calls) + 1 - self.settings.CallMaxCount; 0 < over {
		self.calls = append([]userVariantCall{}, self.calls[over:]...)
		self.droppedCalls += over
	}
	self.calls = append(self.calls, *call)
}

// Notes what the platform answers where it opens no socket, such as the 403 of an origin it does not admit. An open one
// is taken over from the writer beneath and says nothing here.
type userVariantPlatformReply struct {
	http.ResponseWriter
	call *userVariantCall
}

// Notes the status, and passes it on.
func (self *userVariantPlatformReply) WriteHeader(status int) {
	self.call.Status = status
	self.ResponseWriter.WriteHeader(status)
}

// For http.ResponseController, through which the proxy takes the connection over.
func (self *userVariantPlatformReply) Unwrap() http.ResponseWriter {
	return self.ResponseWriter
}

// Answers one call: by its fault, by the platform, or by the service its host stands for. A connection dropped without
// an answer is http.ErrAbortHandler, as net/http has it.
func (self *userVariantIngress) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	host := request.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	call := &userVariantCall{At: time.Now(), Service: self.services[host], Method: request.Method, Path: request.URL.Path, ByteCount: request.ContentLength}
	defer self.keep(call)
	if call.Service == "api" && call.Path == userVariantLogMovePath {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			// the device went away while it sent
			panic(http.ErrAbortHandler)
		}
		call.LogQuestion = userVariantLogQuestion(body)
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	self.addBalancerHeaders(writer, request)
	api, platform, fault := func() (http.RoundTripper, http.Handler, *userVariantFault) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		call.Device = self.deviceWithLock(request.RemoteAddr)
		switch {
		case call.Service == "":
			call.Fault, call.Origin = "origin", request.Host
		case self.offline[call.Device]:
			call.Fault = "offline"
		default:
			for _, run := range self.faults {
				if run.actWithLock(call) {
					acting := run.fault
					return self.api, self.platform, &acting
				}
			}
		}
		return self.api, self.platform, nil
	}()
	switch {
	case call.Fault == "origin":
		call.Status = http.StatusMisdirectedRequest
		http.Error(writer, fmt.Sprintf("%s: %s", errUserVariantOrigin, host), call.Status)
		return
	case call.Fault == "offline":
		panic(http.ErrAbortHandler)
	case fault != nil && fault.Status != 0:
		call.Fault, call.Status = "status", fault.Status
		http.Error(writer, "the test's fault", fault.Status)
		return
	case fault != nil && fault.Hangs:
		call.Fault = "held"
		// read whole, since the server sees a caller leave only then
		_, _ = io.Copy(io.Discard, request.Body)
		<-request.Context().Done()
		panic(http.ErrAbortHandler)
	case api == nil || platform == nil:
		call.Status = http.StatusServiceUnavailable
		http.Error(writer, "the variant world is not serving yet", call.Status)
		return
	case call.Service == "platform":
		call.Status = http.StatusSwitchingProtocols
		platform.ServeHTTP(&userVariantPlatformReply{ResponseWriter: writer, call: call}, request)
		return
	}
	forwarded, err := caseIngressRequest(writer, request)
	if err != nil {
		call.Status = http.StatusInternalServerError
		http.Error(writer, "the front cannot answer while it reads the request", call.Status)
		return
	}
	forwarded.URL.Scheme, forwarded.URL.Host = "https", strings.TrimSuffix(request.Host, ":443")
	if self.settings.Tee != nil {
		head := &bytes.Buffer{}
		fmt.Fprintf(head, "%s %s%s\n", request.Method, request.Host, request.URL.RequestURI())
		request.Header.Write(head)
		body, err := io.ReadAll(request.Body)
		if err != nil {
			// the device went away while it sent
			panic(http.ErrAbortHandler)
		}
		self.settings.Tee(call.Device, head.Bytes(), body)
		forwarded.Body = io.NopCloser(bytes.NewReader(body))
	}
	reply, err := api.RoundTrip(forwarded)
	if err != nil {
		call.Status = http.StatusBadGateway
		http.Error(writer, "the private service did not answer", call.Status)
		return
	}
	defer reply.Body.Close()
	if fault != nil {
		// served whole, so its effect stands and only the answer is gone
		_, _ = io.Copy(io.Discard, reply.Body)
		call.Fault = "lost"
		panic(http.ErrAbortHandler)
	}
	if request.Context().Err() != nil {
		// The device went away while api worked on its call. api's route then ends and writes nothing, which reads as an
		// empty 200 here, where api answers through a recorder and no connection that breaks.
		if count, _ := io.CopyN(io.Discard, reply.Body, 1); count == 0 {
			panic(http.ErrAbortHandler)
		}
	}
	call.Status = reply.StatusCode
	for name, values := range reply.Header {
		writer.Header()[name] = values
	}
	self.addBalancerHeaders(writer, request)
	writer.WriteHeader(reply.StatusCode)
	if self.copyAnswer(writer, reply.Body, call) {
		call.Fault = "cut"
		panic(http.ErrAbortHandler)
	}
}

// A CONNECT proxy for device's own process, which tunnels to the front alone and tells it whose connection each is.
func (self *userVariantIngress) proxyFor(t testing.TB, device string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		self.stateLock.Lock()
		offline, reached := self.offline[device], self.authorities[request.Host]
		self.stateLock.Unlock()
		if request.Method != http.MethodConnect || !reached {
			self.keep(&userVariantCall{Device: device, Origin: request.Host, Method: request.Method, Path: request.URL.Path, Status: http.StatusForbidden, Fault: "origin"})
			http.Error(writer, errUserVariantOrigin.Error(), http.StatusForbidden)
			return
		}
		if offline {
			// the front never sees this call, so it names no service
			self.keep(&userVariantCall{Device: device, Method: request.Method, Fault: "offline"})
			panic(http.ErrAbortHandler)
		}
		upstream, err := (&net.Dialer{}).DialContext(request.Context(), "tcp", self.address)
		if err != nil {
			http.Error(writer, "no private front", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		// named before any byte passes, so the front knows the device at its first request
		self.stateLock.Lock()
		self.devices[upstream.LocalAddr().String()] = device
		self.stateLock.Unlock()
		client, buffered, err := http.NewResponseController(writer).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffered.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(&userVariantUpload{ingress: self, device: device, upstream: upstream}, buffered)
			upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		client.Close()
		<-done
	}))
	userVariantCleanup(t, proxy.Close)
	return proxy.URL
}

// Ends a piece of the world once the case's callback is over and before its database and Redis go, the newest first:
// the devices, then the world, whose blocks settle their last usage and whose close reads the leases and ledgers.
func userVariantCleanup(t testing.TB, end func()) {
	t.Helper()
	if environment, ok := t.(interface{ BeforeTeardown(end func()) }); ok {
		environment.BeforeTeardown(end)
		return
	}
	t.Cleanup(end)
}

// The front tells a question about a network's log from a call that names a move or brings something of the log, also one
// of the same length.
func TestUserVariantLogQuestionIsToldByItsKind(t *testing.T) {
	for body, question := range map[string]bool{
		`{"step":"state","entries":null,"rows":null}`: true,
		`{"step":"state"}`: true,
		`{"step":"check","entries":null,"rows":null}`:                          false,
		`{"step":"state","entries":["AA=="],"rows":0}`:                         false,
		`{"step":"state","entries":null,"rows":["AA=="]}`:                      false,
		`{"step":"state","genesis":"AA==","entries":null,"rows":null}`:         false,
		`{"step":"state","config_pushes":["AA=="],"entries":null,"rows":null}`: false,
		`{"step":"state","move_id":"00000000-0000-0000-0000-000000000001"}`:    false,
		`{"entries":null,"rows":null}`:                                         false,
		`{"step":"state"`:                                                      false,
		``:                                                                     false,
	} {
		if told := userVariantLogQuestion([]byte(body)); told != question {
			t.Errorf("%q is told as a question: %t", body, told)
		}
	}
}
