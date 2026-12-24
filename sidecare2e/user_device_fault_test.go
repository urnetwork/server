//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The fault a chaos run adds to the calls one device sends through its world's front (user_run_fault_test.go has those on
// the services).
package sidecare2e

import (
	"net/http"
	"testing"
)

// Puts fault on calls of a device's where the run's seed picks this point, one call unless fault counts them: the front
// refuses it with a 503 or, where the seed says so, the service takes it and its answer is lost. The func it returns is
// called once the step is over: it ends the fault, which must have met a call by then, and counts it.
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
	run := world.Ingress.AddFault(fault)
	return func() {
		t.Helper()
		acted := run.Stop()
		if acted == 0 {
			t.Fatalf("%s: no call of the %s's to %s met the fault at point %d", self.Case, fault.Device, fault.Service, point)
		}
		self.AddFaults(acted)
		t.Logf("%s: %d calls of the %s's to %s%s met the fault at point %d, status %d", self.Case, acted, fault.Device, fault.Service, fault.PathPrefix, point, fault.Status)
	}
}
