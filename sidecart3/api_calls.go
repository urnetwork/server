package sidecart3

// The end of T3's api. A stopped api hears no new call and is gone once the calls it was serving are, so its world does not
// close over one: a client still ends its contracts as its device closes, and api, halfway through that, would go on in
// the stores that the test has let go or that the next one has opened.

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

// The calls T3Api and its services are serving. The zero value serves none and takes more. Safe for concurrent use.
type t3ApiCalls struct {
	stateLock sync.Mutex
	closed    bool
	nextCall  uint64
	// each call being served, as its method and path
	routes map[uint64]string
	// closed with the last call served once closed is set, nil before
	ended chan struct{}
}

// Takes request until the returned end, or refuses it once the calls are closed, as a stopped api's port does.
func (self *t3ApiCalls) begin(request *http.Request) (end func(), err error) {
	route := request.Method + " " + request.URL.Path
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return nil, fmt.Errorf("%s: the api closed with its world", route)
	}
	if self.routes == nil {
		self.routes = map[uint64]string{}
	}
	call := self.nextCall
	self.nextCall += 1
	self.routes[call] = route
	return sync.OnceFunc(func() { self.end(call) }), nil
}

func (self *t3ApiCalls) end(call uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.routes, call)
	if self.closed && len(self.routes) == 0 {
		close(self.ended)
	}
}

// Refuses every later call and waits for the ones being served, until ctx ends: an error then names those. Safe to call
// again.
func (self *t3ApiCalls) close(ctx context.Context) error {
	ended := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.closed {
			self.closed = true
			self.ended = make(chan struct{})
			if len(self.routes) == 0 {
				close(self.ended)
			} else {
				glog.Infof("[t3]the api ends with the calls it still serves: %s\n", self.routesWithLock())
			}
		}
		return self.ended
	}()
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.routes) == 0 {
		return nil
	}
	return fmt.Errorf("the api still serves %s: %w", self.routesWithLock(), ctx.Err())
}

// What is being served, in one line. Called with the lock.
func (self *t3ApiCalls) routesWithLock() string {
	return strings.Join(slices.Sorted(maps.Values(self.routes)), ", ")
}

// Has the calls count each request that handler serves for as long as it does. A service's request ends with the api too,
// since its answer may be a stream that nothing else ends.
func (self *T3Api) serviceCall(handler http.Handler, request *http.Request) (http.Handler, error) {
	end, err := self.calls.begin(request)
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
	return self.calls.close(ctx)
}
