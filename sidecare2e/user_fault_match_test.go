//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a chaos run's fault acts on, and how it ends a request (user_run_fault_test.go puts it there).
package sidecare2e

import (
	"net/http"

	"github.com/urnetwork/sidecar"
)

// How this run's fault ends a request at the point the seed picked of count (Picks): the lb answers 503 in the service's
// place, or the service serves it and its answer is lost. The seed picks it apart from the point, so that seeds bring
// both at every point.
func (self *userVariantRun) faultStatus(count uint64) int {
	if self.Seed/count%2 == 1 {
		return http.StatusServiceUnavailable
	}
	return 0
}

// Matches the requests one device makes, by the client its credential names.
func userAskedBy(clientId sidecar.Id) func(request *http.Request) bool {
	return newUserStart4Withholder(clientId).asks
}
