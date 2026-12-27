package sidecart3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The api closes once the calls it was serving have ended, and ends a service's stream itself, so that no call goes on in
// the stores after its test let them go (REC-4).
func TestT3ApiClosesWithTheCallsItServes(t *testing.T) {
	net := sidecartest.NewNet(t.Context(), nil)
	t.Cleanup(net.Close)
	worldCtx, closeWorld := context.WithCancel(t.Context())
	defer closeWorld()
	t3Api := NewT3Api(worldCtx, net, nil)
	ctx, cancel := serviceOriginsTestContext(t)
	defer cancel()
	serving := make(chan string, 2)
	var ended atomic.Int32
	t3Api.ServeInternalGate(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		serving <- request.URL.Path
		// still at work once the api refuses a new call, which is where it waits for this one
		for ctx.Err() == nil {
			end, err := t3Api.calls.begin(t3ApiCallName(request))
			if err != nil {
				break
			}
			end()
			runtime.Gosched()
		}
		ended.Add(1)
	}))
	if err := t3Api.ServeService("evs", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
		serving <- request.URL.Path
		<-request.Context().Done()
		ended.Add(1)
	})); err != nil {
		t.Fatal(err)
	}

	gate := t3Api.Settings().ApiOrigin + server.InternalGatePathPrefix + "contract"
	stream := t3Api.ServiceOrigin("evs") + "/evs/v1/subscriptions"
	statuses := make(chan int, 2)
	for _, url := range []string{gate, stream} {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer a-service-token")
		go func() {
			response, err := t3Api.Transport().RoundTrip(request)
			if err == nil {
				_, err = io.Copy(io.Discard, response.Body)
				response.Body.Close()
			}
			if err != nil {
				t.Errorf("POST %s: %v", url, err)
				statuses <- 0
				return
			}
			statuses <- response.StatusCode
		}()
	}
	for range 2 {
		select {
		case <-serving:
		case <-ctx.Done():
			t.Fatal("the api and evs did not both serve a call")
		}
	}
	closeWorld()
	if err := t3Api.close(); err != nil {
		t.Fatal(err)
	}
	if count := ended.Load(); count != 2 {
		t.Errorf("the api closed with %d of its 2 calls ended", count)
	}
	for range 2 {
		if status := <-statuses; status != http.StatusOK {
			t.Errorf("a call the api was serving as its world closed was answered %d", status)
		}
	}
}

// A close names what is still served once its time is up, and has nothing to say once that has ended.
func TestT3CallsNameWhatTheirCloseLeft(t *testing.T) {
	calls := &t3Calls{}
	const name = "POST /connect/control"
	end, err := calls.begin(name)
	if err != nil {
		t.Fatal(err)
	}
	late, cancel := context.WithCancel(t.Context())
	cancel()
	if err := calls.close(late); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), name) {
		t.Errorf("the close with a call left says %v", err)
	}
	if _, err := calls.begin(name); err == nil {
		t.Error("a closed server took a call")
	}
	end()
	end()
	if err := calls.close(t.Context()); err != nil {
		t.Errorf("the close with no call left says %v", err)
	}
}
