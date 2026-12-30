package sidecart3

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A fault meets the requests it names and no other: the lb's status in the service's place, or the service's answer lost
// after it served, from the request asked for on, and it counts what it met.
func TestAFaultMeetsTheRequestsItNames(t *testing.T) {
	servedPaths := []string{}
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		servedPaths = append(servedPaths, request.URL.Path+" "+string(body))
		fmt.Fprint(writer, "served")
	})
	api := &T3Api{ctx: t.Context(), settings: DefaultT3SidecarSettings(), handler: handler, capture: sidecartest.NewPrivacyCapture(),
		secrets: map[string]bool{}, clientIdTokens: map[server.Id]string{}, serviceHostHandlers: map[string]http.Handler{}}
	connect.AssertEqual(t, api.ServeService("evs", handler), nil)
	send := func(url string) (int, error) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := api.Transport().RoundTrip(request)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		if _, err := io.ReadAll(response.Body); err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, nil
	}
	add := func(fault T3ApiFault) *T3ApiFaultRun {
		t.Helper()
		run, err := api.AddFault(fault)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	push, other, mint := api.ServiceOrigin("evs")+"/push/1", api.ServiceOrigin("evs")+"/read", api.settings.ApiOrigin+"/push/1"

	refused := add(T3ApiFault{Service: "evs", Method: http.MethodPost, PathPrefix: "/push", Status: http.StatusServiceUnavailable, Nth: 2, Count: 1})
	statuses := []int{}
	for _, url := range []string{push, other, mint, push, push} {
		status, err := send(url)
		if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, status)
	}
	connect.AssertEqual(t, statuses, []int{200, 200, 200, 503, 200})
	connect.AssertEqual(t, len(servedPaths), 4)
	connect.AssertEqual(t, refused.Stop(), 1)

	lost := add(T3ApiFault{PathPrefix: "/push", Count: 1})
	if _, err := send(mint); !errors.Is(err, errTransport) {
		t.Fatalf("an answer that was lost came back as %v", err)
	}
	<-lost.Met()
	connect.AssertEqual(t, servedPaths[4], "/push/1 body")
	if status, err := send(mint); err != nil || status != http.StatusOK {
		t.Fatalf("the request after the lost one: %d %v", status, err)
	}
	connect.AssertEqual(t, lost.Stop(), 1)

	away, servedCount := add(T3ApiFault{Service: "evs", PathPrefix: "/push", Unreachable: true, Count: 1}), len(servedPaths)
	_, err := send(push)
	if dial := (*net.OpError)(nil); !errors.As(err, &dial) || dial.Op != "dial" || len(servedPaths) != servedCount {
		t.Fatalf("a service with no route to it came back as %v and served %d requests", err, len(servedPaths)-servedCount)
	}
	connect.AssertEqual(t, away.Stop(), 1)

	unmet := add(T3ApiFault{Service: "evs", PathPrefix: "/push", Status: http.StatusServiceUnavailable})
	connect.AssertEqual(t, unmet.Stop(), 0)
	if status, err := send(push); err != nil || status != http.StatusOK {
		t.Fatalf("a request past the fault's end: %d %v", status, err)
	}
	for _, wrong := range []T3ApiFault{{Status: 200}, {Nth: -1}, {Service: "nowhere"}, {Status: 503, Unreachable: true}} {
		if _, err := api.AddFault(wrong); err == nil {
			t.Fatalf("a fault that cannot act was taken: %+v", wrong)
		}
	}
}

// A service behind a front of its own meets the same faults: the front's status in its place, or its connection ended
// once it has served.
func TestAFaultMeetsAServicesOwnFront(t *testing.T) {
	served := make(chan string, 8)
	api := &T3Api{ctx: t.Context(), settings: DefaultT3SidecarSettings(), serviceHostHandlers: map[string]http.Handler{}}
	handler, err := api.WithFaults("evs", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		served <- request.URL.Path
		fmt.Fprint(writer, "served")
	}))
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(handler)
	defer front.Close()
	send := func() (int, error) {
		response, err := front.Client().Post(front.URL+"/push/1", "text/plain", strings.NewReader("body"))
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		return response.StatusCode, nil
	}
	for _, fault := range []T3ApiFault{{Service: "evs", PathPrefix: "/push", Status: http.StatusServiceUnavailable, Count: 1}, {Service: "evs", PathPrefix: "/push", Count: 1}} {
		run, err := api.AddFault(fault)
		if err != nil {
			t.Fatal(err)
		}
		status, err := send()
		if fault.Status != 0 && (err != nil || status != fault.Status || len(served) != 0) {
			t.Fatalf("the front answered %d, %v, and the service served %d requests, want its %d alone", status, err, len(served), fault.Status)
		}
		if fault.Status == 0 {
			if err == nil {
				t.Fatalf("an answer that was lost came back as %d", status)
			}
			connect.AssertEqual(t, <-served, "/push/1")
		}
		if status, err := send(); err != nil || status != http.StatusOK {
			t.Fatalf("the request after the fault: %d %v", status, err)
		}
		<-served
		connect.AssertEqual(t, run.Stop(), 1)
	}
	if _, err := api.WithFaults("nowhere", http.NotFoundHandler()); err == nil {
		t.Fatal("a front of no service was taken")
	}
}

// An answer that a fault loses fails its request as a connection does that the peer reset once it had the request: a
// client that asks again for a read lost so asks again for both.
func TestALostAnswerFailsAsAResetConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	took := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			took <- err
			return
		}
		// the whole request first, so that the reset meets the read of its answer
		_, err = http.ReadRequest(bufio.NewReader(conn))
		// what closes now is reset
		took <- errors.Join(err, conn.(*net.TCPConn).SetLinger(0), conn.Close())
	}()
	api := &T3Api{ctx: t.Context(), settings: DefaultT3SidecarSettings(), handler: http.NotFoundHandler(), capture: sidecartest.NewPrivacyCapture(),
		secrets: map[string]bool{}, clientIdTokens: map[server.Id]string{}, serviceHostHandlers: map[string]http.Handler{}}
	lost, err := api.AddFault(T3ApiFault{Method: http.MethodGet, PathPrefix: "/read", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	reset := &http.Transport{}
	defer reset.CloseIdleConnections()
	for _, test := range []struct {
		name      string
		transport http.RoundTripper
		origin    string
	}{
		{name: "a connection its peer reset", transport: reset, origin: "http://" + listener.Addr().String()},
		{name: "a fault's lost answer", transport: api.Transport(), origin: api.settings.ApiOrigin},
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, test.origin+"/read", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := test.transport.RoundTrip(request)
		if err == nil {
			response.Body.Close()
			t.Fatalf("%s: answered %d", test.name, response.StatusCode)
		}
		var operation *net.OpError
		if !errors.As(err, &operation) || operation.Op != "read" || operation.Net != "tcp" || operation.Timeout() || !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("%s: %v", test.name, err)
		}
	}
	if err := <-took; err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, lost.Stop(), 1)
}
