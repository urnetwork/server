//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

// alone_world_ingress_test.go -- compute at the server's door: its block's own origin, and who asked it for what.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
)

// The block's origin on the server's own ingress, with answers that stream and connections that change their protocol.
func aloneComputeIngress(transport http.RoundTripper) http.Handler {
	return &httputil.ReverseProxy{Transport: transport, FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "https", r.In.Host, r.In.Host
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "local platform error", http.StatusBadGateway)
	}}
}

// The requests to compute, by the network that the request's credential names.
type aloneComputeRequests struct {
	stateLock sync.Mutex
	paths     map[string][]string
}

var aloneComputeAsked = &aloneComputeRequests{paths: map[string][]string{}}

func (self *aloneComputeRequests) of(networkId string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.paths[networkId]...)
}

// Takes a request at the server's door, whether the block has it or the api, before anything answers it.
func (self *aloneComputeRequests) saw(r *http.Request, toBlock bool) {
	if r.Method == http.MethodOptions || !toBlock && !strings.HasPrefix(r.URL.Path, "/compute/") {
		return
	}
	named := struct {
		NetworkId string `json:"network_id"`
	}{}
	if parts := strings.Split(r.Header.Get("Authorization"), "."); len(parts) == 3 {
		if claims, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			// a credential of another shape names nobody
			_ = json.Unmarshal(claims, &named)
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if paths := self.paths[named.NetworkId]; len(paths) < 1000 {
		self.paths[named.NetworkId] = append(paths, r.Method+" "+r.URL.Path)
	}
}
