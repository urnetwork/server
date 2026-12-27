//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

// alone_world_ingress_test.go -- the server's door: who asked compute for what, and whose question about Sidecar is lost there.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
)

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
	networkId := aloneNetworkOf(r)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if paths := self.paths[networkId]; len(paths) < 1000 {
		self.paths[networkId] = append(paths, r.Method+" "+r.URL.Path)
	}
}

// The network that the request's credential names, unverified: "" for none.
func aloneNetworkOf(r *http.Request) string {
	named := struct {
		NetworkId string `json:"network_id"`
	}{}
	if parts := strings.Split(r.Header.Get("Authorization"), "."); len(parts) == 3 {
		if claims, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			// a credential of another shape names nobody
			_ = json.Unmarshal(claims, &named)
		}
	}
	return named.NetworkId
}

// The networks whose apps get no answer to the question whether they have Sidecar, each with how often they asked.
type aloneLostAnswers struct {
	stateLock sync.Mutex
	counts    map[string]int
}

var aloneShellAsked = &aloneLostAnswers{counts: map[string]int{}}

func (self *aloneLostAnswers) loses(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/sidecar/availability" {
		return false
	}
	networkId := aloneNetworkOf(r)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, lost := self.counts[networkId]; !lost {
		return false
	}
	self.counts[networkId] += 1
	return true
}

// Loses the answers to the network's apps from now on, or no longer. The count is of those lost until now.
func (self *aloneLostAnswers) lose(networkId string, lose bool) (count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count = self.counts[networkId]
	if lose {
		self.counts[networkId] = count
	} else {
		delete(self.counts, networkId)
	}
	return count
}
