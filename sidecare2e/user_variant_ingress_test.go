//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The one private TLS front of a hosted, store or island world (INTEGRATION.md 10.8, items 10 and 11). The sdk's app
// and each stock `ur` process reach every service at the origins of the host table built into both, so a sign-in, a
// DPoP proof and a store's name mean the same on each device. The front names the device behind each call, keeps the
// calls, takes a device offline, and acts a fault out where a test put it, counting each time it did.

package sidecare2e

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
)

// The device a call came from when no `ur` process made it: the sdk's app runs in the test's own process.
const userVariantPhone = "phone"

// A call for an origin the front does not serve: a name outside its host table.
var errUserVariantOrigin = errors.New("the variant world serves no such origin")

// One call the front took. It keeps no query, header or body, which may carry a credential.
type userVariantCall struct {
	Device string
	// api, auth, evs, gkm, sockets, dns or platform, "" for an origin the front does not serve
	Service string
	Method  string
	Path    string
	// 0 for a call that got no answer
	Status int
	// how the front itself ended it: "origin", "offline", "status" or "lost"
	Fault string
}

// A fault on the calls it matches, "" matching any. With Status the front answers that and the service never sees the
// call; without, the service serves the call and its answer is lost on the way back.
type userVariantFault struct {
	Device     string
	Service    string
	Method     string
	PathPrefix string
	Status     int
	// how many calls it acts on, 0 for every one until it is stopped
	Count int
}

func (self *userVariantFault) matches(call *userVariantCall) bool {
	return (self.Device == "" || self.Device == call.Device) && (self.Service == "" || self.Service == call.Service) &&
		(self.Method == "" || self.Method == call.Method) && strings.HasPrefix(call.Path, self.PathPrefix)
}

// A fault put on the front.
type userVariantFaultRun struct {
	ingress *userVariantIngress
	fault   userVariantFault
	acted   int
	stopped bool
}

// How many calls it acted on.
func (self *userVariantFaultRun) Acted() int {
	self.ingress.stateLock.Lock()
	defer self.ingress.stateLock.Unlock()
	return self.acted
}

// Ends it, and answers how many calls it acted on.
func (self *userVariantFaultRun) Stop() int {
	self.ingress.stateLock.Lock()
	defer self.ingress.stateLock.Unlock()
	self.stopped = true
	return self.acted
}

type userVariantIngressSettings struct {
	// The most calls kept, the oldest dropped first and counted.
	CallMaxCount int
}

func DefaultUserVariantIngressSettings() *userVariantIngressSettings {
	return &userVariantIngressSettings{CallMaxCount: 20000}
}

type userVariantIngress struct {
	settings *userVariantIngressSettings
	client   *sidecar.SidecarSettings
	address  string
	// each served host to its service, and the authorities a device may tunnel to
	services    map[string]string
	authorities map[string]bool
	// The certificate authority both kinds of device add to their roots.
	RootPath string

	stateLock    sync.Mutex
	api          http.RoundTripper
	platform     http.Handler
	conns        map[string]net.Conn
	devices      map[string]string
	offline      map[string]bool
	cuts         map[string]*userVariantCut
	calls        []userVariantCall
	droppedCalls int
	faults       []*userVariantFaultRun
}

// Listens at the port the host table names, on loopback. The world behind it comes with serve, since the world is made
// from the origins this front has.
func newUserVariantIngress(t testing.TB, client *sidecar.SidecarSettings, settings *userVariantIngressSettings) *userVariantIngress {
	t.Helper()
	self := &userVariantIngress{settings: settings, client: client, services: map[string]string{}, authorities: map[string]bool{},
		conns: map[string]net.Conn{}, devices: map[string]string{}, offline: map[string]bool{}, cuts: map[string]*userVariantCut{}}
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
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatalf("bind the variant world's private TLS port: %v", err)
	}
	self.address = listener.Addr().String()
	certificate, rootPath := s12SdkCertificate(t, names)
	self.RootPath = rootPath
	server := httptest.NewUnstartedServer(self)
	server.Listener.Close()
	server.Listener = listener
	server.Config.ConnState = self.track
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(func() {
		self.closeConns(func(string) bool { return true })
		server.Close()
	})
	t.Setenv(connect.ExtraRootCAFileEnv, rootPath)
	return self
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

// Keeps each live connection, so a device that goes offline loses the ones it has.
func (self *userVariantIngress) track(conn net.Conn, state http.ConnState) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch state {
	case http.StateNew:
		self.conns[conn.RemoteAddr().String()] = conn
	case http.StateClosed:
		delete(self.conns, conn.RemoteAddr().String())
		delete(self.devices, conn.RemoteAddr().String())
	}
}

// Closes the connections of each device chosen.
func (self *userVariantIngress) closeConns(chosen func(device string) bool) {
	self.stateLock.Lock()
	var closing []net.Conn
	for address, conn := range self.conns {
		if chosen(self.deviceWithLock(address)) {
			closing = append(closing, conn)
			delete(self.conns, address)
			delete(self.devices, address)
		}
	}
	self.stateLock.Unlock()
	for _, conn := range closing {
		conn.Close()
	}
}

func (self *userVariantIngress) deviceWithLock(address string) string {
	if device, ok := self.devices[address]; ok {
		return device
	}
	return userVariantPhone
}

// Cuts device from every service, its live connections included, or lets it back.
func (self *userVariantIngress) SetOffline(device string, offline bool) {
	self.stateLock.Lock()
	self.offline[device] = offline
	self.stateLock.Unlock()
	if offline {
		self.closeConns(func(other string) bool { return other == device })
	}
}

// A device's network that ends while it sends.
type userVariantCut struct {
	left int64
	done chan struct{}
}

// Takes device offline once it has sent byteCount more bytes, so a transfer under way stops half way through. The answer
// closes then, and SetOffline lets the device back. It counts what a `ur` device sends through its own proxy; the sdk's
// app has none.
func (self *userVariantIngress) CutAfter(device string, byteCount int64) <-chan struct{} {
	cut := &userVariantCut{left: byteCount, done: make(chan struct{})}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cuts[device] = cut
	return cut.done
}

// What a device's proxy sends to the front, counted against its cut.
type userVariantUpload struct {
	ingress  *userVariantIngress
	device   string
	upstream io.Writer
}

func (self *userVariantUpload) Write(data []byte) (int, error) {
	n, err := self.upstream.Write(data)
	self.ingress.sent(self.device, int64(n))
	return n, err
}

func (self *userVariantIngress) sent(device string, byteCount int64) {
	self.stateLock.Lock()
	cut := self.cuts[device]
	if cut != nil {
		cut.left -= byteCount
		if 0 < cut.left {
			cut = nil
		} else {
			delete(self.cuts, device)
			self.offline[device] = true
		}
	}
	self.stateLock.Unlock()
	if cut != nil {
		self.closeConns(func(other string) bool { return other == device })
		close(cut.done)
	}
}

// Puts a fault on the calls it matches.
func (self *userVariantIngress) AddFault(fault userVariantFault) *userVariantFaultRun {
	run := &userVariantFaultRun{ingress: self, fault: fault}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.faults = append(self.faults, run)
	return run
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

func (self *userVariantIngress) keep(call *userVariantCall) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if over := len(self.calls) + 1 - self.settings.CallMaxCount; 0 < over {
		self.calls = append([]userVariantCall{}, self.calls[over:]...)
		self.droppedCalls += over
	}
	self.calls = append(self.calls, *call)
}

func (self *userVariantIngress) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	host := request.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	call := &userVariantCall{Service: self.services[host], Method: request.Method, Path: request.URL.Path}
	defer self.keep(call)
	api, platform, fault := func() (http.RoundTripper, http.Handler, *userVariantFault) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		call.Device = self.deviceWithLock(request.RemoteAddr)
		switch {
		case call.Service == "":
			call.Fault = "origin"
		case self.offline[call.Device]:
			call.Fault = "offline"
		default:
			for _, run := range self.faults {
				if run.stopped || (0 < run.fault.Count && run.fault.Count <= run.acted) || !run.fault.matches(call) {
					continue
				}
				run.acted += 1
				acting := run.fault
				return self.api, self.platform, &acting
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
	case api == nil || platform == nil:
		call.Status = http.StatusServiceUnavailable
		http.Error(writer, "the variant world is not serving yet", call.Status)
		return
	case call.Service == "platform":
		call.Status = http.StatusSwitchingProtocols
		platform.ServeHTTP(writer, request)
		return
	}
	forwarded := request.Clone(request.Context())
	forwarded.RequestURI = ""
	forwarded.URL.Scheme, forwarded.URL.Host = "https", strings.TrimSuffix(request.Host, ":443")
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
	call.Status = reply.StatusCode
	for name, values := range reply.Header {
		writer.Header()[name] = values
	}
	writer.WriteHeader(reply.StatusCode)
	_, _ = io.Copy(writer, reply.Body)
}

// A CONNECT proxy for device's own process, which tunnels to the front alone and tells it whose connection each is.
func (self *userVariantIngress) proxyFor(t testing.TB, device string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		self.stateLock.Lock()
		offline := self.offline[device]
		self.stateLock.Unlock()
		if request.Method != http.MethodConnect || !self.authorities[request.Host] {
			self.keep(&userVariantCall{Device: device, Method: request.Method, Path: request.URL.Path, Status: http.StatusForbidden, Fault: "origin"})
			http.Error(writer, errUserVariantOrigin.Error(), http.StatusForbidden)
			return
		}
		if offline {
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
	t.Cleanup(proxy.Close)
	return proxy.URL
}

// Resolves hosts to loopback in this process until the test ends, and every other name to nothing: the sdk's app has no
// proxy setting, so it finds the front by name.
func resolveUserVariantHosts(t testing.TB, hosts []string) {
	t.Helper()
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := map[string]bool{}
	for _, host := range hosts {
		served[strings.ToLower(dns.Fqdn(host))] = true
	}
	ready := make(chan struct{})
	server := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(ready) },
		Handler: dns.HandlerFunc(func(writer dns.ResponseWriter, query *dns.Msg) {
			reply := new(dns.Msg).SetReply(query)
			switch {
			case len(query.Question) != 1 || !served[strings.ToLower(query.Question[0].Name)]:
				reply.Rcode = dns.RcodeNameError
			case query.Question[0].Qtype == dns.TypeA:
				reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(127, 0, 0, 1)}}
			}
			_ = writer.WriteMsg(reply)
		})}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	select {
	case <-ready:
	case err := <-done:
		packet.Close()
		t.Fatalf("start the variant world's private resolver: %v", err)
	}
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", packet.LocalAddr().String())
	}}
	t.Cleanup(func() {
		net.DefaultResolver = previous
		if err := server.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}
