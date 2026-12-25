//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The mailing lists' own web servers for Block Wizard's cases, which a device reaches only through a public exit: each
// host answers as a case scripts it, and every request is kept with the exit it came by, so a case can say who asked
// what, from where, and that nobody asked at all.

package sidecare2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// One scripted answer of a list's server.
type bwListAnswer struct {
	// 200 where 0.
	Status int
	// A redirect's Location, none where empty.
	Location string
	// Takes the request and never answers it.
	Silent bool
	// How large a body follows, sent only as fast as it is read.
	BodyByteCount int64
}

// One request a list's server took.
type bwListRequest struct {
	At time.Time
	// The device that asked and the exit provider it came by.
	Device string
	Exit   sidecar.Id
	Host   string
	Method string
	// The path and query.
	Target string
	Header http.Header
	// The parts of a multipart form and its files, or the raw body of any other request.
	Form      map[string][]string
	FileCount int
	Body      string
}

// The lists' servers behind one listener, each named by the host it was asked for. Safe for concurrent use.
type bwListServers struct {
	server *httptest.Server
	hosts  []string
	// ends the silent answers
	done chan struct{}

	stateLock sync.Mutex
	answers   map[string][]bwListAnswer
	requests  []*bwListRequest
	sessions  int
	dials     int
	// who dialed, by the address each connection came from
	callers map[string]*bwExitSession
	// the providers the next sessions leave by, a new one each where none is left
	exits []sidecar.Id
}

// A server for each host, answering 200 until a case scripts another answer.
func openBwListServers(t testing.TB, hosts ...string) *bwListServers {
	t.Helper()
	self := &bwListServers{
		hosts: hosts, done: make(chan struct{}), answers: map[string][]bwListAnswer{}, callers: map[string]*bwExitSession{},
	}
	names := map[string]bool{}
	for _, host := range hosts {
		names[host] = true
	}
	authority, authorityKey := userSdkWorldAuthority(t)
	certificate, _ := signS12SdkCertificate(t, names, authority, authorityKey)
	self.server = httptest.NewUnstartedServer(http.HandlerFunc(self.serve))
	self.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	self.server.StartTLS()
	t.Cleanup(func() {
		close(self.done)
		self.server.Close()
	})
	return self
}

// Scripts host's next answers: each request takes one, and the last one answers every request after it.
func (self *bwListServers) Script(host string, answers ...bwListAnswer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers[host] = slices.Clone(answers)
}

// Names the providers the next exit sessions leave by, in order, whichever device opens them.
func (self *bwListServers) LeaveBy(exits ...sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.exits = append(self.exits, exits...)
}

// The requests host took, oldest first, or every host's where host is empty.
func (self *bwListServers) Requests(host string) []*bwListRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	taken := []*bwListRequest{}
	for _, request := range self.requests {
		if host == "" || request.Host == host {
			taken = append(taken, request)
		}
	}
	return taken
}

// What left any device for a list: the exits taken, the connections made and the requests that arrived.
func (self *bwListServers) Used() (sessions int, dials int, requests int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sessions, self.dials, len(self.requests)
}

// Puts the lists outside a device: its fetches leave by this fake's exits and reach these servers alone. Again after
// the device's app is opened anew.
func (self *bwListServers) Outside(t testing.TB, device string, core *sidecar.Sidecar) {
	t.Helper()
	authority, _ := userSdkWorldAuthority(t)
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	if err := sidecar.InstallWebFetchOutsideForTest(core, roots, func(context.Context) (sidecar.FetchSession, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.sessions += 1
		exit := sidecar.NewId()
		if 0 < len(self.exits) {
			exit, self.exits = self.exits[0], self.exits[1:]
		}
		return &bwExitSession{servers: self, device: device, id: exit}, nil
	}); err != nil {
		t.Fatalf("put the lists' servers outside the %s: %v", device, err)
	}
}

// The answer to host's next request.
func (self *bwListServers) nextWithLock(host string) bwListAnswer {
	answers := self.answers[host]
	if len(answers) == 0 {
		return bwListAnswer{Status: http.StatusOK}
	}
	if 1 < len(answers) {
		self.answers[host] = answers[1:]
	}
	return answers[0]
}

// Notes the request as the list's server sees it, then answers as the list does.
func (self *bwListServers) serve(writer http.ResponseWriter, request *http.Request) {
	host, _, err := net.SplitHostPort(request.Host)
	if err != nil {
		host = request.Host
	}
	taken := &bwListRequest{At: time.Now(), Host: host, Method: request.Method, Target: request.URL.RequestURI(), Header: request.Header.Clone()}
	const formMaxByteCount = 64 * 1024
	request.Body = http.MaxBytesReader(writer, request.Body, formMaxByteCount)
	if strings.HasPrefix(request.Header.Get("Content-Type"), "multipart/form-data") {
		if err := request.ParseMultipartForm(formMaxByteCount); err == nil {
			taken.Form, taken.FileCount = request.MultipartForm.Value, len(request.MultipartForm.File)
		}
	} else if body, err := io.ReadAll(request.Body); err == nil {
		taken.Body = string(body)
	}
	answer := func() bwListAnswer {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if caller := self.callers[request.RemoteAddr]; caller != nil {
			taken.Device, taken.Exit = caller.device, caller.id
		}
		self.requests = append(self.requests, taken)
		return self.nextWithLock(host)
	}()
	if answer.Silent {
		select {
		case <-self.done:
		case <-request.Context().Done():
		}
		return
	}
	if answer.Location != "" {
		writer.Header().Set("Location", answer.Location)
	}
	if answer.Status == 0 {
		answer.Status = http.StatusOK
	}
	writer.WriteHeader(answer.Status)
	// a reader that hangs up ends it
	for part := make([]byte, 64*1024); 0 < answer.BodyByteCount; {
		size := min(answer.BodyByteCount, int64(len(part)))
		if _, err := writer.Write(part[:size]); err != nil {
			return
		}
		answer.BodyByteCount -= size
	}
}

// One exit session a device took: another provider's each, unless the case says which.
type bwExitSession struct {
	servers *bwListServers
	device  string
	id      sidecar.Id
}

// The provider this session leaves by.
func (self *bwExitSession) Exit() (sidecar.Id, string) { return self.id, "US" }

// See sidecar.FetchSession: a documentation address, standing for a public one.
func (self *bwExitSession) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if !slices.Contains(self.servers.hosts, host) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return []netip.Addr{netip.MustParseAddr("192.0.2.80")}, nil
}

// See sidecar.FetchSession.
func (self *bwExitSession) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", self.servers.server.Listener.Addr().String())
	if err != nil {
		return nil, err
	}
	self.servers.stateLock.Lock()
	defer self.servers.stateLock.Unlock()
	self.servers.dials += 1
	self.servers.callers[conn.LocalAddr().String()] = self
	return conn, nil
}

// See sidecar.FetchSession.
func (self *bwExitSession) Close() error { return nil }
