//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"net"
	"net/http"

	"github.com/urnetwork/glog"
)

// alone_world_refusals_test.go -- each answer of our services that says no, in the world's log with its words: an app often
// says only that something failed.

// The most bytes of an answer that the log keeps.
const aloneRefusalBytes = 400

// w as it is, unless listener is the journeys': there an answer to request with a status of 400 or more is logged.
func aloneLogsRefusals(listener net.Listener, w http.ResponseWriter, request *http.Request) http.ResponseWriter {
	if _, ok := listener.(*aloneHomeListener); !ok {
		return w
	}
	return &aloneRefusalLog{ResponseWriter: w, from: request.Method + " " + request.Host + request.URL.Path}
}

type aloneRefusalLog struct {
	http.ResponseWriter
	from   string
	status int
}

func (self *aloneRefusalLog) Unwrap() http.ResponseWriter {
	return self.ResponseWriter
}

func (self *aloneRefusalLog) WriteHeader(status int) {
	self.status = status
	self.ResponseWriter.WriteHeader(status)
}

func (self *aloneRefusalLog) Write(content []byte) (int, error) {
	if http.StatusBadRequest <= self.status {
		glog.Infof("[world]%s answers %d: %q", self.from, self.status, content[:min(len(content), aloneRefusalBytes)])
		// the answer's first part is enough
		self.status = 0
	}
	return self.ResponseWriter.Write(content)
}
