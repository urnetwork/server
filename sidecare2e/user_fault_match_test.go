//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a chaos run's fault acts on, and how it ends a request (user_run_fault_test.go puts it there).
package sidecare2e

import (
	"net/http"

	"github.com/urnetwork/sidecar"
)

// How this run's fault ends a request: on an odd seed the lb answers 503 in the service's place, on an even one the
// service serves it and its answer is lost.
func (self *userVariantRun) faultStatus() int {
	if self.Seed%2 == 1 {
		return http.StatusServiceUnavailable
	}
	return 0
}

// Matches the requests one device makes, by the client its credential names.
func userAskedBy(clientId sidecar.Id) func(request *http.Request) bool {
	return newUserStart4Withholder(clientId).asks
}
