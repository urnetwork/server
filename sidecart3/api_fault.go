package sidecart3

// A fault a scenario puts on the requests T3Api's transport carries, to api or to a service's origin, in front of
// whatever serves them (SetApiHook, ServeService). It acts on chosen requests alone and counts each one it acted on, so
// a case says what it disturbed and shows that it did.

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
)

// Which requests a fault meets, an empty field matching any, and what becomes of them.
type T3ApiFault struct {
	// The service the request's origin is, as ServeService names it: "" is api itself.
	Service    string
	Method     string
	PathPrefix string
	// Picks further among the requests the fields above match, nil taking each. It reads no body.
	Match func(request *http.Request) bool
	// What the lb answers in the service's place, which never sees the request. 0: the service serves it whole and its
	// answer is lost on the way back.
	Status int
	// The device has no route to the service: its dial fails, and no one answers. Status is 0 then.
	Unreachable bool
	// Which of the matching requests it acts on first, counted from 1; 0 is the first.
	Nth int
	// How many it acts on from there: 0 is every one until Stop.
	Count int
}

// A fault put on a T3Api. Safe for concurrent use.
type T3ApiFaultRun struct {
	fault T3ApiFault
	// the host of the fault's service, "" for api
	host string

	stateLock sync.Mutex
	matched   int
	acted     int
	stopped   bool
	// closed at the first request it acted on
	met chan struct{}
}

// Puts fault on the requests sent from now on. The first of several that match a request takes it.
func (self *T3Api) AddFault(fault T3ApiFault) (*T3ApiFaultRun, error) {
	if fault.Status != 0 && (fault.Status < 400 || 599 < fault.Status) {
		return nil, fmt.Errorf("a fault answers an error status, not %d", fault.Status)
	}
	if fault.Unreachable && fault.Status != 0 {
		return nil, fmt.Errorf("a service that no dial reaches answers no status, not %d", fault.Status)
	}
	if fault.Nth < 0 || fault.Count < 0 {
		return nil, fmt.Errorf("a fault counts its requests from 1: nth %d, count %d", fault.Nth, fault.Count)
	}
	run := &T3ApiFaultRun{fault: fault, met: make(chan struct{})}
	if fault.Service != "" {
		host, err := self.serviceHost(fault.Service)
		if err != nil {
			return nil, err
		}
		run.host = host
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.faults = append(self.faults, run)
	return run, nil
}

// The fault that acts on request, which goes to the service at host, "" for api; nil for none.
func (self *T3Api) takeFault(request *http.Request, host string) *T3ApiFault {
	self.stateLock.Lock()
	faults := self.faults
	self.stateLock.Unlock()
	for _, run := range faults {
		if run.act(request, host) {
			return &run.fault
		}
	}
	return nil
}

// Whether the fault acts on request at host, which it counts as a match. The first act closes met.
func (self *T3ApiFaultRun) act(request *http.Request, host string) bool {
	fault := &self.fault
	if host != self.host || (fault.Method != "" && fault.Method != request.Method) ||
		!strings.HasPrefix(request.URL.Path, fault.PathPrefix) || (fault.Match != nil && !fault.Match(request)) {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.stopped {
		return false
	}
	self.matched += 1
	first := max(fault.Nth, 1)
	if self.matched < first || (0 < fault.Count && first+fault.Count <= self.matched) {
		return false
	}
	self.acted += 1
	if self.acted == 1 {
		close(self.met)
	}
	return true
}

// Closed once the fault has acted.
func (self *T3ApiFaultRun) Met() <-chan struct{} {
	return self.met
}

// Ends the fault and answers how many requests it acted on.
func (self *T3ApiFaultRun) Stop() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stopped = true
	return self.acted
}

// next behind the faults put on service, for a world that serves the service at a front of its own, where no request
// passes T3Api's transport.
func (self *T3Api) WithFaults(service string, next http.Handler) (http.Handler, error) {
	host, err := self.serviceHost(service)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fault := self.takeFault(request, host)
		if fault == nil {
			next.ServeHTTP(writer, request)
			return
		}
		if fault.Status != 0 {
			http.Error(writer, "no upstream", fault.Status)
			return
		}
		if fault.Unreachable {
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(httptest.NewRecorder(), request)
		// the service has done all of it, and its connection ends without the answer
		panic(http.ErrAbortHandler)
	}), nil
}

// Carries request to serve as fault has it.
func (self *T3ApiFault) carry(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if self.Unreachable {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, errServiceUnreachable
	}
	if self.Status != 0 {
		if request.Body != nil {
			request.Body.Close()
		}
		text := "no upstream\n"
		return &http.Response{
			StatusCode: self.Status, Status: fmt.Sprintf("%d %s", self.Status, http.StatusText(self.Status)),
			Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
			Body: io.NopCloser(strings.NewReader(text)), ContentLength: int64(len(text)), Request: request,
		}, nil
	}
	response, err := serve()
	if err != nil {
		return nil, err
	}
	// the service has done all of it once its answer has been read whole
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return nil, errAnswerLost
}

// A dial that finds no route, in the form net/http gives it.
var errServiceUnreachable error = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH}

// An answer lost on its way back, in the form net/http gives it of a connection that its peer reset. A client tells such
// a loss from a host it never reached by that form, and asks again for a read lost so (sidecar's storeAnswerLost).
var errAnswerLost error = &net.OpError{Op: "read", Net: "tcp", Err: resetByPlan{}}

// The reset itself, which reads as errTransport and is ECONNRESET.
type resetByPlan struct{}

func (self resetByPlan) Error() string {
	return errTransport.Error()
}

func (self resetByPlan) Is(target error) bool {
	return target == errTransport
}

func (self resetByPlan) Unwrap() error {
	return syscall.ECONNRESET
}
