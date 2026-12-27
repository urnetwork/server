package sidecart3

// The end of what T3 serves in process, its api and the control of its exchange's clients (exchange.go). Once stopped, each
// hears no new call and is gone once the calls it was serving are, so its world does not close over one: a client still
// ends its contracts as its device closes, and server, halfway through that, would go on in the stores that the test has
// let go or that the next one has opened.

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/urnetwork/glog"
)

// The calls that a part of T3 is serving. The zero value serves none and takes more. Safe for concurrent use.
type t3Calls struct {
	stateLock sync.Mutex
	closed    bool
	nextCall  uint64
	// each call being served, by its name
	names map[uint64]string
	// closed with the last call served once closed is set, nil before
	ended chan struct{}
}

// Takes the call named so until the returned end, or refuses it once the calls are closed, as a stopped server's port does.
func (self *t3Calls) begin(name string) (end func(), err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return nil, fmt.Errorf("%s: its server closed with its world", name)
	}
	if self.names == nil {
		self.names = map[uint64]string{}
	}
	call := self.nextCall
	self.nextCall += 1
	self.names[call] = name
	return sync.OnceFunc(func() { self.end(call) }), nil
}

// Takes call off what is being served, and tells close when it was the last.
func (self *t3Calls) end(call uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.names, call)
	if self.closed && len(self.names) == 0 {
		close(self.ended)
	}
}

// Refuses every later call and waits for the ones being served, until ctx ends: an error then names those. Safe to call
// again.
func (self *t3Calls) close(ctx context.Context) error {
	ended, serving := func() (chan struct{}, string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return self.ended, ""
		}
		self.closed = true
		self.ended = make(chan struct{})
		if len(self.names) == 0 {
			close(self.ended)
		}
		return self.ended, self.namesWithLock()
	}()
	if serving != "" {
		glog.Infof("[t3]a server ends with the calls it still serves: %s\n", serving)
	}
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.names) == 0 {
		return nil
	}
	return fmt.Errorf("still serving %s: %w", self.namesWithLock(), ctx.Err())
}

// What is being served, in one line. Called with the lock.
func (self *t3Calls) namesWithLock() string {
	return strings.Join(slices.Sorted(maps.Values(self.names)), ", ")
}

// What the api's calls name request: its method and path.
func t3ApiCallName(request *http.Request) string {
	return request.Method + " " + request.URL.Path
}

// Has the calls count each request that handler serves for as long as it does. A service's request ends with the api too,
// since its answer may be a stream that nothing else ends.
func (self *T3Api) serviceCall(handler http.Handler, request *http.Request) (http.Handler, error) {
	end, err := self.calls.begin(t3ApiCallName(request))
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, served *http.Request) {
		defer end()
		ctx, cancel := context.WithCancel(served.Context())
		defer cancel()
		defer context.AfterFunc(self.ctx, cancel)()
		handler.ServeHTTP(writer, served.WithContext(ctx))
	}), nil
}

// Refuses what is still sent to the api and its services, and waits for what they are serving, CloseTimeout at most. Its
// world calls it once its context has ended.
func (self *T3Api) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), self.settings.CloseTimeout)
	defer cancel()
	if err := self.calls.close(ctx); err != nil {
		return fmt.Errorf("the api: %w", err)
	}
	return nil
}
