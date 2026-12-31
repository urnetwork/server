package sidecart3

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A client's wait whose deadline passes when lapse is called, rather than by a clock that a busy machine could outrun. One
// that is over before the call starts would prove nothing: the transport serves no such call, as net/http sends none.
type servedClientWait struct {
	context.Context
	deadline time.Time
	lapsed   chan struct{}
}

func newServedClientWait(ctx context.Context) *servedClientWait {
	return &servedClientWait{Context: ctx, deadline: time.Now(), lapsed: make(chan struct{})}
}

func (self *servedClientWait) lapse() {
	close(self.lapsed)
}

func (self *servedClientWait) Deadline() (time.Time, bool) {
	return self.deadline, true
}

func (self *servedClientWait) Done() <-chan struct{} {
	return self.lapsed
}

func (self *servedClientWait) Err() error {
	select {
	case <-self.lapsed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A handler of the api's or of a service's hears that its client is gone as a server does, as a canceled request, and
// never the deadline that ended the client's wait: that one is the client's alone. Handed it, the api reported each
// over-limit read that evs gave up after its two seconds as an unexpected error of the server's own.
func TestT3ApiKeepsAClientsDeadlineFromItsHandlers(t *testing.T) {
	net := sidecartest.NewNet(t.Context(), nil)
	t.Cleanup(net.Close)
	t3Api := NewT3Api(t.Context(), net, nil)
	ctx, cancel := serviceOriginsTestContext(t)
	defer cancel()
	type served struct {
		path     string
		deadline bool
		err      error
	}
	heard := make(chan *served, 2)
	// the wait of the client whose call is on its way, over as soon as a handler has the call
	waits := make(chan *servedClientWait, 1)
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, deadline := request.Context().Deadline()
		(<-waits).lapse()
		select {
		case <-request.Context().Done():
		case <-ctx.Done():
		}
		heard <- &served{path: request.URL.Path, deadline: deadline, err: request.Context().Err()}
	})
	t3Api.ServeInternalGate(handler)
	if err := t3Api.ServeService("evs", handler); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{
		t3Api.Settings().ApiOrigin + server.InternalGatePathPrefix + "over-limit",
		t3Api.ServiceOrigin("evs") + "/evs/v1/subscriptions",
	} {
		wait := newServedClientWait(ctx)
		waits <- wait
		request, err := http.NewRequestWithContext(wait, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer a-service-token")
		response, err := t3Api.Transport().RoundTrip(request)
		if err == nil {
			response.Body.Close()
		}
		select {
		case call := <-heard:
			if call.deadline {
				t.Errorf("%s was served under its client's deadline", call.path)
			}
			if !errors.Is(call.err, context.Canceled) || !server.IsDoneError(errors.Join(server.DbContextDoneError, call.err)) {
				t.Errorf("%s was served under a request that ended with %v, which the server reports as an error of its own", call.path, call.err)
			}
		case <-ctx.Done():
			t.Fatalf("GET %s reached no handler: %v", url, err)
		}
	}
}
