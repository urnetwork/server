package sidecart3

// One T3 device's way onto the network, for a case that cuts it (INTEGRATION.md 10.8 item 2). A device here dials
// server's exchange over a socket and asks api and the services in process, so a sidecartest.CaseLink alone ends the
// first and leaves the second working on a device that has no network. A T3DeviceLink is both: while the device stands
// on no link every request it sends fails as a dial does, and a cut ends the answers it was still reading.
//
// Attach it to a device's settings before StartT3Sidecar, as an enrollment's Settings function does. It holds across
// the device's restarts.

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One device's network: its dials and its api requests go over the link it stands on, and end when it leaves it.
type T3DeviceLink struct {
	link *sidecartest.CaseLink

	// held across a cut and the start of a request, so none starts on the link it leaves and outlives it
	stateLock sync.Mutex
	// what ends each request in flight, by the request
	requests map[*t3LinkRequest]bool
}

// One request in flight on a link.
type t3LinkRequest struct {
	cancel context.CancelCauseFunc
}

// device names it in log, nil keeping the link's log to itself; settings nil takes CaseLink's defaults with an address
// of its own for each link.
func NewT3DeviceLink(log *sidecartest.CaseLog, device string, settings *sidecartest.CaseLinkSettings) (*T3DeviceLink, error) {
	if settings == nil {
		settings = sidecartest.DefaultCaseLinkSettings(true)
	}
	link, err := sidecartest.NewCaseLink(log, device, settings)
	if err != nil {
		return nil, err
	}
	return &T3DeviceLink{link: link, requests: map[*t3LinkRequest]bool{}}, nil
}

// Puts the device started on settings on this link.
func (self *T3DeviceLink) Attach(settings *sidecar.SidecarSettings) {
	settings.Connect.Platform = &t3LinkPlatform{link: self}
}

// Takes the device off its network and answers how many connections and requests that ended.
func (self *T3DeviceLink) Down() (int, error) {
	return self.cut(self.link.Down)
}

// Puts the device on the link named, from none or from another, and answers how many leaving the last one ended.
func (self *T3DeviceLink) Move(link string) (int, error) {
	return self.cut(func() (int, error) { return self.link.Move(link) })
}

// Has move change the link and ends every request in flight on the one the device left; the count adds them to the
// connections move ended.
func (self *T3DeviceLink) cut(move func() (int, error)) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ended, err := move()
	if err != nil {
		return ended, err
	}
	for request := range self.requests {
		request.cancel(sidecartest.ErrCaseLinkDown)
		ended += 1
	}
	clear(self.requests)
	return ended, nil
}

// Starts a request on the link the device stands on; done ends it.
func (self *T3DeviceLink) start(ctx context.Context) (requestCtx context.Context, done func(), returnErr error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.link.Link() == "" {
		return nil, nil, t3LinkDownError()
	}
	requestCtx, cancel := context.WithCancelCause(ctx)
	request := &t3LinkRequest{cancel: cancel}
	self.requests[request] = true
	return requestCtx, func() {
		cancel(nil)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.requests, request)
	}, nil
}

// What a dial answers on a device that has no network.
func t3LinkDownError() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: sidecartest.ErrCaseLinkDown}
}

// The platform a device's settings hold until StartT3Sidecar gives it T3's own (over).
type t3LinkPlatform struct {
	*t3SidecarPlatform
	link *T3DeviceLink
}

// The device's platform over T3's: its client generations dial the exchange over the link, and its requests start on it.
func (self *t3LinkPlatform) over(platform *t3SidecarPlatform) *t3LinkPlatform {
	strategySettings := *platform.exchange.settings.ClientStrategy
	strategySettings.DialContextSettings = &connect.DialContextSettings{
		DialContext:       self.link.link.DialContext,
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) { return self.link.link.ListenPacket(ctx, "udp", "") },
	}
	linked := *platform
	linked.clientStrategy = connect.NewClientStrategy(platform.exchange.ctx, &strategySettings)
	return &t3LinkPlatform{t3SidecarPlatform: &linked, link: self.link}
}

// T3's transport over the link.
func (self *t3LinkPlatform) ApiTransport() http.RoundTripper {
	return &t3LinkTransport{link: self.link, base: self.t3SidecarPlatform.ApiTransport()}
}

// A device's requests over its link.
type t3LinkTransport struct {
	link *T3DeviceLink
	base http.RoundTripper
}

// Sends request over the link, which ends it, and the reading of its answer, when the device leaves.
func (self *t3LinkTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx, done, err := self.link.start(request.Context())
	if err != nil {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, err
	}
	response, err := self.base.RoundTrip(request.WithContext(ctx))
	if errors.Is(context.Cause(ctx), sidecartest.ErrCaseLinkDown) {
		// cut before the device read the answer, whatever the service made of the request
		if err == nil {
			response.Body.Close()
		}
		err = t3LinkDownError()
	}
	if err != nil {
		done()
		return nil, err
	}
	body := &t3LinkBody{ReadCloser: response.Body, ctx: ctx, done: done}
	// a read that waits on a service that has nothing to say ends with the link
	body.stop = context.AfterFunc(ctx, func() { body.ReadCloser.Close() })
	response.Body = body
	response.Request = request
	return response, nil
}

// An answer read over a link.
type t3LinkBody struct {
	io.ReadCloser
	ctx  context.Context
	done func()
	stop func() bool
}

// Reads the answer; a link that went is a network error and not a short answer.
func (self *t3LinkBody) Read(buffer []byte) (int, error) {
	count, err := self.ReadCloser.Read(buffer)
	if err != nil && errors.Is(context.Cause(self.ctx), sidecartest.ErrCaseLinkDown) {
		return count, &net.OpError{Op: "read", Net: "tcp", Err: sidecartest.ErrCaseLinkDown}
	}
	return count, err
}

// Closes the answer and takes its request off the link.
func (self *t3LinkBody) Close() error {
	self.stop()
	self.done()
	return self.ReadCloser.Close()
}
