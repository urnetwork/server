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

// A client's wait with a deadline, which is over once the test says so and not by the clock.
type t3EndedWait struct {
	context.Context
	over chan struct{}
}

func newT3EndedWait(ctx context.Context) *t3EndedWait {
	return &t3EndedWait{Context: ctx, over: make(chan struct{})}
}

func (self *t3EndedWait) Deadline() (time.Time, bool) {
	return time.Now().Add(time.Second), true
}

func (self *t3EndedWait) Done() <-chan struct{} {
	return self.over
}

func (self *t3EndedWait) Err() error {
	select {
	case <-self.over:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A handler of the api's or of a service's hears that its client is gone as a server does, as a canceled request, and
// never the deadline that ended the client's wait: that one is the client's alone. Handed it, the api reported each
// over-limit read that evs gave up after its two seconds as an unexpected error of the server's own. A client that gave up
// before its call was sent reaches no handler, as net/http sends nothing for it.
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
	waits := make(chan *t3EndedWait, 1)
	heard := make(chan *served, 2)
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, deadline := request.Context().Deadline()
		select {
		// the client's wait ends while its call is served
		case wait := <-waits:
			close(wait.over)
		default:
		}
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
	send := func(clientCtx context.Context, url string) error {
		t.Helper()
		request, err := http.NewRequestWithContext(clientCtx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer a-service-token")
		response, err := t3Api.Transport().RoundTrip(request)
		if err == nil {
			response.Body.Close()
		}
		return err
	}
	for _, url := range []string{
		t3Api.Settings().ApiOrigin + server.InternalGatePathPrefix + "over-limit",
		t3Api.ServiceOrigin("evs") + "/evs/v1/subscriptions",
	} {
		gone := newT3EndedWait(ctx)
		close(gone.over)
		if err := send(gone, url); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("GET %s, given up before it was sent: %v", url, err)
		}
		select {
		case call := <-heard:
			t.Errorf("%s was served for a client that had given up before", call.path)
		default:
		}

		wait := newT3EndedWait(ctx)
		waits <- wait
		send(wait, url)
		select {
		case call := <-heard:
			if call.deadline {
				t.Errorf("%s was served under its client's deadline", call.path)
			}
			if !errors.Is(call.err, context.Canceled) || !server.IsDoneError(errors.Join(server.DbContextDoneError, call.err)) {
				t.Errorf("%s was served under a request that ended with %v, which the server reports as an error of its own", call.path, call.err)
			}
		case <-ctx.Done():
			t.Fatalf("GET %s reached no handler", url)
		}
	}
}
