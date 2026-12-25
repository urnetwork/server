package sidecart3

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The api closes once the calls it was serving have ended, and ends a service's stream itself: a call that was halfway
// through as its world closed went on in the stores, which the test had let go, and opened them again (REC-4).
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
			end, err := t3Api.calls.begin(request)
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
		go func() {
			response, err := roundTripServiceOrigin(t, ctx, t3Api, http.MethodPost, url, "{}")
			if err != nil {
				t.Errorf("POST %s: %v", url, err)
				statuses <- 0
				return
			}
			status, _ := readServiceAnswer(t, response)
			statuses <- status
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

// A close names what the api still serves once its time is up, and has nothing to say once that has ended.
func TestT3ApiNamesTheCallsItsCloseLeft(t *testing.T) {
	calls := &t3ApiCalls{}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example/connect/control", nil)
	if err != nil {
		t.Fatal(err)
	}
	end, err := calls.begin(request)
	if err != nil {
		t.Fatal(err)
	}
	late, cancel := context.WithCancel(t.Context())
	cancel()
	if err := calls.close(late); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "POST /connect/control") {
		t.Errorf("the close with a call left says %v", err)
	}
	if _, err := calls.begin(request); err == nil {
		t.Error("a closed api took a call")
	}
	end()
	end()
	if err := calls.close(t.Context()); err != nil {
		t.Errorf("the close with no call left says %v", err)
	}
}
