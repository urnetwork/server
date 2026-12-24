package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The lines the http servers' error log writes, from now until the test ends.
type httpErrorLogTestLines struct {
	stateLock sync.Mutex
	lines     []string
}

func captureHttpErrorLogTestLines(t *testing.T) *httpErrorLogTestLines {
	t.Helper()
	lines := &httpErrorLogTestLines{}
	record := func(format string, args ...any) {
		lines.stateLock.Lock()
		defer lines.stateLock.Unlock()
		lines.lines = append(lines.lines, fmt.Sprintf(format, args...))
	}
	errorLogf, panicLogf := httpServerErrorLogf, httpServerPanicLogf
	httpServerErrorLogf, httpServerPanicLogf = record, record
	t.Cleanup(func() {
		httpServerErrorLogf, httpServerPanicLogf = errorLogf, panicLogf
	})
	return lines
}

func (self *httpErrorLogTestLines) get() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string(nil), self.lines...)
}

// Waits for the first line, which the server writes after the client is done.
func (self *httpErrorLogTestLines) waitFirst(t *testing.T) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if lines := self.get(); 0 < len(lines) {
			return lines[0]
		}
	}
	t.Fatal("the server's error log wrote nothing")
	return ""
}

func requireHttpErrorLogLineHoldsNo(t *testing.T, line string, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(line, value) {
			t.Errorf("error log line %q holds %q", line, value)
		}
	}
	for _, lineStart := range strings.Split(line, "\n") {
		if strings.HasPrefix(lineStart, "goroutine ") {
			t.Errorf("error log line %q starts a line with the scrubber's crash marker", line)
		}
	}
}

// Each net/http message is counted by its kind and logged as its kind only: no
// client address, and for a handler panic its value and stack without the
// address (owner 2026-12-01: no logs, full stop).
func TestHttpServerErrorLogWritesNoClientAddress(t *testing.T) {
	lines := captureHttpErrorLogTestLines(t)
	for _, c := range []struct {
		message  string
		kind     string
		wantLine string
	}{
		{
			message:  "http: TLS handshake error from 203.0.113.5:51820: Server name not allowed.\n",
			kind:     httpServerErrorTlsHandshake,
			wantLine: "[http]server error: tls_handshake\n",
		},
		{
			message:  "http: panic serving [2001:db8::5]:443: synthetic handler panic\ngoroutine 7 [running]:\nnet/http.(*conn).serve.func1()\n",
			kind:     httpServerErrorPanic,
			wantLine: "[http]handler panic: http: panic serving: synthetic handler panic\n\tgoroutine 7 [running]:\n\tnet/http.(*conn).serve.func1()\n",
		},
		{
			message:  "http: Accept error: accept tcp [::]:443: accept4: too many open files; retrying in 5ms\n",
			kind:     httpServerErrorAccept,
			wantLine: "[http]server error: accept\n",
		},
		{
			message:  "http2: server: error reading preface from client 203.0.113.5:4444: bogus greeting\n",
			kind:     httpServerErrorOther,
			wantLine: "[http]server error: other\n",
		},
	} {
		before := testutil.ToFloat64(httpServerErrorsCounter.WithLabelValues(c.kind))
		newHttpServerErrorLog().Print(c.message)
		if after := testutil.ToFloat64(httpServerErrorsCounter.WithLabelValues(c.kind)); after != before+1 {
			t.Errorf("%q counted %v times as %s, want once", c.message, after-before, c.kind)
		}
		got := lines.get()
		line := got[len(got)-1]
		if line != c.wantLine {
			t.Errorf("logged %q, want %q", line, c.wantLine)
		}
		requireHttpErrorLogLineHoldsNo(t, line, "203.0.113.5", "2001:db8::5", "51820", "4444")
	}
	if count := testutil.CollectAndCount(httpServerErrorsCounter); count != len(httpServerErrorKinds) {
		t.Errorf("error kinds = %d series, want %d", count, len(httpServerErrorKinds))
	}
}

// A free loopback address for one server.
func httpErrorLogTestAddr(t *testing.T) string {
	t.Helper()
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()
	return addr
}

func httpErrorLogTestOptions() HttpServerOptions {
	return HttpServerOptions{
		ReadTimeout:     5 * time.Second,
		WriteTimeout:    5 * time.Second,
		IdleTimeout:     5 * time.Second,
		ShutdownTimeout: time.Second,
	}
}

// Dials addr until the server listens.
func dialHttpErrorLogTestServer(t *testing.T, addr string) net.Conn {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if err == nil {
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start: %v", err)
		}
	}
}

// A handler panic on HttpListenAndServeWithReusePort reaches the error log
// with its value, without the client's address or port.
func TestHttpListenAndServeLogsAPanicWithoutTheClientAddress(t *testing.T) {
	lines := captureHttpErrorLogTestLines(t)
	addr := httpErrorLogTestAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- HttpListenAndServeWithReusePort(ctx, addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("synthetic handler panic")
		}), false, httpErrorLogTestOptions())
	}()
	defer func() {
		cancel()
		<-served
	}()

	conn := dialHttpErrorLogTestServer(t, addr)
	defer conn.Close()
	_, clientPort, _ := net.SplitHostPort(conn.LocalAddr().String())
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// net/http closes the connection after a handler panic
	http.ReadResponse(bufio.NewReader(conn), nil)

	line := lines.waitFirst(t)
	if !strings.HasPrefix(line, "[http]handler panic: http: panic serving: synthetic handler panic\n") {
		t.Errorf("logged %q, want the panic's value", line)
	}
	requireHttpErrorLogLineHoldsNo(t, line, "127.0.0.1", clientPort)
}

// A handshake HttpListenAndServeTlsWithReusePort refuses for its server name
// reaches the error log as its kind, with neither the client's address nor
// the SNI it sent (tls.go).
func TestHttpListenAndServeTlsLogsARefusedHandshakeWithoutTheClient(t *testing.T) {
	lines := captureHttpErrorLogTestLines(t)
	addr := httpErrorLogTestAddr(t)
	transportTls := NewTransportTls(map[string]bool{}, DefaultTransportTlsSettings())
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- HttpListenAndServeTlsWithReusePort(ctx, "tcp4", addr, http.NotFoundHandler(), false, httpErrorLogTestOptions(), &tls.Config{
			GetConfigForClient: transportTls.GetTlsConfigForClient,
		})
	}()
	defer func() {
		cancel()
		<-served
	}()

	conn := dialHttpErrorLogTestServer(t, addr)
	_, clientPort, _ := net.SplitHostPort(conn.LocalAddr().String())
	tlsConn := tls.Client(conn, &tls.Config{ServerName: "client-chosen-sni.example", InsecureSkipVerify: true})
	if err := tlsConn.Handshake(); err == nil {
		t.Fatal("the handshake for a server name the server does not serve succeeded")
	}
	tlsConn.Close()

	line := lines.waitFirst(t)
	if line != "[http]server error: tls_handshake\n" {
		t.Errorf("logged %q, want the handshake's kind", line)
	}
	requireHttpErrorLogLineHoldsNo(t, line, "127.0.0.1", clientPort, "client-chosen-sni")
}
