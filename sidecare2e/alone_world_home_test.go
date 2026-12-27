//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_home_test.go -- a server on a computer of the person's own at home: the calendar that a company of
// alone_world_mail_test.go has, served by a program on that computer, on a port of its own and without a certificate. No name of
// the internet leads there, only the network's private name of the computer.

import (
	"context"
	"net"
	"net/http/httptest"
	"net/http/httputil"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Answers the port of a calendar server for as long as the world stands. It serves every account that addCalendar made.
func (self *aloneInternet) serveCalendarAtHome(_ context.Context, _ func(name string) string) (any, error) {
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	server := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host = "https", computetest.FakeCalendarCaldavHost
			request.Out.Host = computetest.FakeCalendarCaldavHost
		},
		Transport: self.calendar.HttpClient().Transport,
	})
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	self.t.Cleanup(server.Close)
	return listener.Addr().(*net.TCPAddr).Port, nil
}
