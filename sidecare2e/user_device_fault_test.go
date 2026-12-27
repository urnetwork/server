//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The fault a chaos run adds to the calls one device sends through its world's front.
package sidecare2e

import (
	"net/http"
	"testing"
)

// A push of device's to evs, which carries what it recorded or stored. Its other calls there are mostly the looks for news
// that no step waits for.
func userVariantPushOf(device string) userVariantFault {
	return userVariantFault{Device: device, Service: "evs", Method: http.MethodPost, PathSuffix: "/push"}
}

// DisturbFront on calls of one device of the world's, one call unless fault counts them. The front refuses it with a 503
// or, where the seed says so, the service takes it and its answer is lost.
func (self *userVariantRun) DisturbDevice(t testing.TB, world *userVariantWorld, point, count uint64, fault userVariantFault) (over func()) {
	t.Helper()
	if !self.Picks(point, count) {
		return func() {}
	}
	if fault.Count == 0 {
		fault.Count = 1
	}
	if self.Seed/count%2 == 1 {
		fault.Status = http.StatusServiceUnavailable
	}
	return self.DisturbFront(t, world.Ingress, point, count, fault)
}
