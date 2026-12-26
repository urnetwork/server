//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The variant worlds' front by itself, over synthetic origins: which device it says a call is from, and what its
// faults and its cuts do.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/sidecar"
)

// A service that takes the whole request and answers with the origin and path it was asked for.
type userVariantEcho struct{ served chan string }

// See http.RoundTripper.
func (self *userVariantEcho) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		if _, err := io.Copy(io.Discard, request.Body); err != nil {
			return nil, err
		}
	}
	self.served <- request.URL.Path
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Origin": {request.URL.Host}}, Body: io.NopCloser(strings.NewReader(request.URL.Path)), Request: request}, nil
}

// A front over synthetic origins on a free port, and a client for each device: the phone's by name, the laptop's
// through its proxy.
func newTestUserVariantIngress(t *testing.T, settings *userVariantIngressSettings) (*userVariantIngress, *userVariantEcho, map[string]*http.Client, string) {
	t.Helper()
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	origin := func(scheme string, service string) string {
		return fmt.Sprintf("%s://%s.variant.example:%d", scheme, service, port)
	}
	client := sidecar.DefaultSidecarSettings()
	client.ApiUrl, client.AuthUrl, client.PlatformUrl = origin("https", "api"), origin("https", "auth"), origin("wss", "connect")
	client.EvsUrl, client.GkmUrl, client.DnsUrl, client.SocketsUrl = origin("https", "evs"), origin("https", "gkm"), origin("https", "dns"), origin("https", "sockets")
	ingress := newUserVariantIngress(t, client, settings)
	echo := &userVariantEcho{served: make(chan string, 100)}
	if err := ingress.serve(echo, "ws://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(ingress.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("the front's root is no certificate")
	}
	proxy, err := url.Parse(ingress.proxyFor(t, "laptop"))
	if err != nil {
		t.Fatal(err)
	}
	clients := map[string]*http.Client{}
	for device, through := range map[string]func(*http.Request) (*url.URL, error){userVariantPhone: nil, "laptop": http.ProxyURL(proxy)} {
		transport := &http.Transport{Proxy: through, TLSClientConfig: &tls.Config{RootCAs: roots}}
		if through == nil {
			// in the container the hosts file has the names
			transport.DialContext = func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ingress.address)
			}
		}
		t.Cleanup(transport.CloseIdleConnections)
		clients[device] = &http.Client{Transport: transport, Timeout: 10 * time.Second}
	}
	return ingress, echo, clients, origin("https", "api")
}

// Each device reaches the service at its own origin, and the log names the device behind each call.
func TestUserVariantIngressNamesTheDeviceOfEachCall(t *testing.T) {
	ingress, _, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	for _, device := range []string{userVariantPhone, "laptop"} {
		reply, err := clients[device].Get(api + "/from/" + device + "?secret=synthetic")
		if err != nil {
			t.Fatalf("%s: %v", device, err)
		}
		body, err := io.ReadAll(reply.Body)
		reply.Body.Close()
		if err != nil || reply.StatusCode != http.StatusOK || string(body) != "/from/"+device || "https://"+reply.Header.Get("X-Origin") != api {
			t.Fatalf("%s: %d %q from %q (%v)", device, reply.StatusCode, body, reply.Header.Get("X-Origin"), err)
		}
		calls := ingress.Calls(device, "api", "/from/")
		if len(calls) != 1 || calls[0].Path != "/from/"+device || calls[0].Status != http.StatusOK || calls[0].Fault != "" {
			t.Fatalf("%s's calls: %+v", device, calls)
		}
	}
}

// A fault that hangs takes the call, body and all, and holds it until its device gives up: the service never sees it, and
// once the fault is over the next call is served.
func TestUserVariantIngressHoldsACallNobodyAnswers(t *testing.T) {
	ingress, echo, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	held := ingress.AddFault(userVariantFault{Device: "laptop", Service: "api", Hangs: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/push/one", strings.NewReader("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		reply, err := clients["laptop"].Do(request)
		if err == nil {
			reply.Body.Close()
		}
		answered <- err
	}()
	waitCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if err := s5Wait(waitCtx, func() error {
		if held.Acted() != 1 {
			return errors.New("the front took no call")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-answered; !errors.Is(err, context.Canceled) {
		t.Fatalf("a held call ended in %v before its device gave it up", err)
	}
	if err := s5Wait(waitCtx, func() error {
		if calls := ingress.Calls("laptop", "api", "/push/"); len(calls) != 1 || calls[0].Fault != "held" || calls[0].Status != 0 {
			return fmt.Errorf("the calls kept are %+v", calls)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(echo.served) != 0 {
		t.Fatalf("the service served %d held calls", len(echo.served))
	}
	held.Stop()
	reply, err := clients["laptop"].Get(api + "/push/two")
	if err != nil {
		t.Fatal(err)
	}
	reply.Body.Close()
	if reply.StatusCode != http.StatusOK || held.Acted() != 1 {
		t.Fatalf("after the fault a call answers %d, and it acted %d times", reply.StatusCode, held.Acted())
	}
}

// A fault acts on the calls it matches and no more often than it was put for: a refusal never reaches the service,
// and a lost answer always does.
func TestUserVariantIngressFaultsCountWhereTheyActed(t *testing.T) {
	ingress, echo, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	refused := ingress.AddFault(userVariantFault{Device: "laptop", Service: "api", PathPrefix: "/push", Status: http.StatusBadGateway, Count: 1})
	lost := ingress.AddFault(userVariantFault{Service: "api", Method: http.MethodPost, PathPrefix: "/bind"})
	get := func(device string, path string) (int, error) {
		reply, err := clients[device].Get(api + path)
		if err != nil {
			return 0, err
		}
		reply.Body.Close()
		return reply.StatusCode, nil
	}
	for i, want := range []int{http.StatusBadGateway, http.StatusOK} {
		if status, err := get("laptop", "/push/one"); err != nil || status != want {
			t.Fatalf("push %d: %d %v", i, status, err)
		}
	}
	if status, err := get(userVariantPhone, "/push/two"); err != nil || status != http.StatusOK {
		t.Fatalf("another device's push: %d %v", status, err)
	}
	if refused.Acted() != 1 || len(echo.served) != 2 {
		t.Fatalf("the refusal acted %d times and %d pushes were served", refused.Acted(), len(echo.served))
	}
	if reply, err := clients["laptop"].Post(api+"/bind", "text/plain", strings.NewReader("x")); err == nil {
		reply.Body.Close()
		t.Fatalf("a lost answer arrived: %d", reply.StatusCode)
	}
	if len(echo.served) != 3 || lost.Stop() != 1 {
		t.Fatalf("the lost answer's call was served %d times, the fault acting %d", len(echo.served)-2, lost.Acted())
	}
	reply, err := clients["laptop"].Post(api+"/bind", "text/plain", strings.NewReader("x"))
	if err != nil || reply.StatusCode != http.StatusOK {
		t.Fatalf("after the fault: %v", err)
	}
	reply.Body.Close()
}

// One device offline reaches nothing and loses the connection it had, while the other goes on; back online it is served.
func TestUserVariantIngressTakesOneDeviceOffline(t *testing.T) {
	ingress, _, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	for _, offline := range []string{userVariantPhone, "laptop"} {
		for _, step := range []struct{ cut, served bool }{{false, true}, {true, false}, {false, true}} {
			// only a cut ends connections, and each device kept the one it asked on before
			if closed := ingress.SetOffline(offline, step.cut); (0 < closed) != step.cut {
				t.Fatalf("%s offline %t ended %d connections", offline, step.cut, closed)
			}
			for device, client := range clients {
				reply, err := client.Get(api + "/still/here")
				if err == nil {
					// read to its end, so that the client keeps the connection
					_, err = io.Copy(io.Discard, reply.Body)
					reply.Body.Close()
				}
				if served := err == nil; served != (step.served || device != offline) {
					t.Fatalf("%s with %s offline %t: %v", device, offline, step.cut, err)
				}
			}
		}
	}
}

// A platform's socket that ended leaves nothing at the front: the next device that dials from its port is not taken for
// the one before, so an offline phone's call from there is refused. One that is still open ends with its device's network.
func TestUserVariantIngressForgetsAPlatformSocketThatEnded(t *testing.T) {
	ingress, echo, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	exchange := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		socket, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if err != nil {
			return // the upgrader has answered
		}
		defer socket.Close()
		// open until the device's end is gone
		_, _, _ = socket.ReadMessage()
	}))
	t.Cleanup(exchange.Close)
	if err := ingress.serve(echo, "ws"+strings.TrimPrefix(exchange.URL, "http")); err != nil {
		t.Fatal(err)
	}
	laptop := clients["laptop"].Transport.(*http.Transport)
	dialer := &websocket.Dialer{Proxy: laptop.Proxy, TLSClientConfig: laptop.TLSClientConfig, HandshakeTimeout: 10 * time.Second}
	// opens a socket of the laptop's, and answers the address the front knows it by
	open := func() (*websocket.Conn, string) {
		t.Helper()
		socket, _, err := dialer.DialContext(t.Context(), ingress.client.PlatformUrl, nil)
		if err != nil {
			t.Fatalf("the laptop's platform socket: %v", err)
		}
		t.Cleanup(func() { socket.Close() })
		ingress.stateLock.Lock()
		defer ingress.stateLock.Unlock()
		addresses := slices.Collect(maps.Keys(ingress.devices))
		if len(addresses) != 1 || ingress.devices[addresses[0]] != "laptop" || len(ingress.conns) != 1 {
			t.Fatalf("with one socket open the front knows %d connections, by the names %v", len(ingress.conns), ingress.devices)
		}
		return socket, addresses[0]
	}
	waitCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()

	socket, address := open()
	socket.Close()
	if err := s5Wait(waitCtx, func() error {
		// kept once the front is done with it
		if calls := ingress.Calls("laptop", "platform", ""); len(calls) != 1 {
			return fmt.Errorf("%d platform sockets ended, not the laptop's one", len(calls))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// the phone dials from the port the laptop's socket had
	ingress.SetOffline(userVariantPhone, true)
	call := httptest.NewRequest(http.MethodPost, api+"/renew", nil)
	call.RemoteAddr = address
	func() {
		defer func() {
			if ended := recover(); ended != http.ErrAbortHandler {
				t.Errorf("the offline phone's call from a port of the laptop's was not refused (%v)", ended)
			}
		}()
		ingress.ServeHTTP(httptest.NewRecorder(), call)
	}()
	if calls := ingress.Calls("", "api", "/renew"); len(calls) != 1 || calls[0].Device != userVariantPhone || calls[0].Fault != "offline" || len(echo.served) != 0 {
		t.Fatalf("the offline phone's call was %+v, and the service saw %d", calls, len(echo.served))
	}

	socket, _ = open()
	if closed := ingress.SetOffline("laptop", true); closed != 1 {
		t.Fatalf("the laptop's cut ended %d connections, not its one socket", closed)
	}
	if err := socket.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := socket.ReadMessage(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the laptop's platform socket outlived its network: %v", err)
	}
}

// A device cut while it sends loses its network within that transfer, and it alone, until it is let back.
func TestUserVariantIngressCutsADeviceWhileItSends(t *testing.T) {
	ingress, _, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	body := bytes.Repeat([]byte("transfer"), 1024*1024)
	cut := ingress.CutAfter("laptop", int64(len(body)/2))
	if reply, err := clients["laptop"].Post(api+"/large", "application/octet-stream", bytes.NewReader(body)); err == nil {
		reply.Body.Close()
		t.Fatal("the transfer went through a network that ended half way")
	}
	select {
	case <-cut:
	case <-t.Context().Done():
		t.Fatal("the cut was not told")
	}
	for _, step := range []struct {
		device string
		served bool
	}{{"laptop", false}, {userVariantPhone, true}} {
		reply, err := clients[step.device].Get(api + "/still/here")
		if err == nil {
			reply.Body.Close()
		}
		if (err == nil) != step.served {
			t.Fatalf("%s after the laptop's cut: %v", step.device, err)
		}
	}
	ingress.SetOffline("laptop", false)
	reply, err := clients["laptop"].Post(api+"/large", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("the same transfer once the network is back: %v", err)
	}
	reply.Body.Close()
}

// A cut told what it waits for lets everything through that the device sends before, however much, and then counts.
func TestUserVariantIngressCutsOnceTheTransferBegan(t *testing.T) {
	ingress, _, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	body := bytes.Repeat([]byte("transfer"), 1024*1024)
	var begun atomic.Bool
	cut := ingress.CutAfterBegun("laptop", int64(len(body)/2), begun.Load)
	reply, err := clients["laptop"].Post(api+"/earlier", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("a transfer before the one to cut: %v", err)
	}
	reply.Body.Close()
	select {
	case <-cut:
		t.Fatal("the cut came before the transfer began")
	default:
	}
	begun.Store(true)
	if reply, err := clients["laptop"].Post(api+"/large", "application/octet-stream", bytes.NewReader(body)); err == nil {
		reply.Body.Close()
		t.Fatal("the transfer went through a network that ended half way")
	}
	select {
	case <-cut:
	case <-t.Context().Done():
		t.Fatal("the cut was not told")
	}
}

// An answer cut on its way reaches its device as a connection that ended, as often as was asked and no more, and shorter
// answers, other services and other devices' go through.
func TestUserVariantIngressCutsAnswers(t *testing.T) {
	ingress, _, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	read := func(device string) (int, error) {
		reply, err := clients[device].Get(api + "/read")
		if err != nil {
			t.Fatal(err)
		}
		defer reply.Body.Close()
		body, err := io.ReadAll(reply.Body)
		return len(body), err
	}
	whole, err := read("laptop")
	if err != nil || whole < 2 {
		t.Fatalf("%d bytes, %v", whole, err)
	}
	ingress.CutAnswers("laptop", "api", int64(whole), 1)
	if byteCount, err := read("laptop"); err != nil || byteCount != whole {
		t.Fatalf("an answer no longer than the cut: %d bytes, %v", byteCount, err)
	}
	done := ingress.CutAnswers("laptop", "api", 1, 2)
	if byteCount, err := read(userVariantPhone); err != nil || byteCount != whole {
		t.Fatalf("another device's answer: %d bytes, %v", byteCount, err)
	}
	for range 2 {
		if byteCount, err := read("laptop"); !errors.Is(err, io.ErrUnexpectedEOF) || byteCount != 1 {
			t.Fatalf("a cut answer: %d bytes, %v", byteCount, err)
		}
	}
	select {
	case <-done:
	default:
		t.Fatal("the cuts were not told")
	}
	if byteCount, err := read("laptop"); err != nil || byteCount != whole {
		t.Fatalf("after the cuts: %d bytes, %v", byteCount, err)
	}
}

// A name the host table does not have is refused by name, from a proxy and at the front.
func TestUserVariantIngressRefusesAnotherOrigin(t *testing.T) {
	ingress, echo, clients, api := newTestUserVariantIngress(t, DefaultUserVariantIngressSettings())
	if reply, err := clients["laptop"].Get("https://elsewhere.example/"); err == nil {
		reply.Body.Close()
		t.Fatal("the laptop's proxy tunneled to another origin")
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "elsewhere.example"
	reply, err := clients[userVariantPhone].Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	words, err := bufio.NewReader(reply.Body).ReadString('\n')
	if err != nil || reply.StatusCode != http.StatusMisdirectedRequest || !strings.Contains(words, errUserVariantOrigin.Error()) {
		t.Fatalf("%d %q (%v)", reply.StatusCode, words, err)
	}
	if len(echo.served) != 0 || len(ingress.Calls("", "", "")) != 2 {
		t.Fatalf("%d calls were served of %+v", len(echo.served), ingress.Calls("", "", ""))
	}
}

// The log keeps its newest calls under its bound and says how many it dropped.
func TestUserVariantIngressBoundsItsLog(t *testing.T) {
	settings := DefaultUserVariantIngressSettings()
	settings.CallMaxCount = 2
	ingress, _, clients, api := newTestUserVariantIngress(t, settings)
	for _, path := range []string{"/1", "/2", "/3"} {
		reply, err := clients["laptop"].Get(api + path)
		if err != nil {
			t.Fatal(err)
		}
		reply.Body.Close()
	}
	calls := ingress.Calls("", "", "")
	if len(calls) != 2 || calls[0].Path != "/2" || calls[1].Path != "/3" || ingress.droppedCalls != 1 {
		t.Fatalf("%+v, %d dropped", calls, ingress.droppedCalls)
	}
}

// What a fault that meets each request once takes for one request: whatever id a path names, by a number, a UUID, an evs
// key's hex or a longer token, with a digit or a letter first.
func TestUserVariantPathNamesNoId(t *testing.T) {
	for path, want := range map[string]string{
		"/evs/v1/repos/90de114e708926702bdfde56abc3cfd9/log":                   "/evs/v1/repos/*/log",
		"/evs/v1/repos/ab0de114e708926702bdfde56abc3cfd/push/17/lease":         "/evs/v1/repos/*/push/*/lease",
		"/sidecar/01a2ab0c-0284-5e3d-0447-e91d9e304069":                        "/sidecar/*",
		"/token/zyxwvutsrqponmlkjihgfedcbazyxwvutsrqponmlkjihgfedcba/redeemed": "/token/*/redeemed",
		"/network/config/delta":                                                "/network/config/delta",
		"/3d/models":                                                           "/3d/models",
	} {
		if named := userVariantPathId.ReplaceAllString(path, "/*"); named != want {
			t.Errorf("%s is named %s, not %s", path, named, want)
		}
	}
}
