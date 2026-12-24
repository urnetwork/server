package sidecart3

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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
	api := &T3Api{settings: DefaultT3SidecarSettings(), handler: handler, capture: sidecartest.NewPrivacyCapture(),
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

	unmet := add(T3ApiFault{Service: "evs", PathPrefix: "/push", Status: http.StatusServiceUnavailable})
	connect.AssertEqual(t, unmet.Stop(), 0)
	if status, err := send(push); err != nil || status != http.StatusOK {
		t.Fatalf("a request past the fault's end: %d %v", status, err)
	}
	for _, wrong := range []T3ApiFault{{Status: 200}, {Nth: -1}, {Service: "nowhere"}} {
		if _, err := api.AddFault(wrong); err == nil {
			t.Fatalf("a fault that cannot act was taken: %+v", wrong)
		}
	}
}
