//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a chaos run's fault does to one device's pushes and reads in the template cases (user_tmpl_fault_test.go has the git
// host's and the model's): evs's answer to a push is lost, so that a person's yes or an enclave's claim is sent twice, or
// evs refuses while a person or a run waits for it.
package sidecare2e

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

const (
	// Fewer than the tries of one push or one read, each a second apart (sidecar.DefaultEvsSettings), so whoever waits
	// is held up for a moment and then served.
	tmplRefusedPushes, tmplRefusedReads = 2, 3
)

// Whether request is a push of the device whose core this is.
func tmplPushes(core *sidecar.Sidecar) func(request *http.Request) bool {
	asks := userAskedBy(core.Identity().ClientId)
	return func(request *http.Request) bool { return strings.HasSuffix(request.URL.Path, "/push") && asks(request) }
}

// Whether request reads a repository for the device whose core this is.
func tmplReads(core *sidecar.Sidecar) func(request *http.Request) bool {
	asks := userAskedBy(core.Identity().ClientId)
	return func(request *http.Request) bool {
		return slices.ContainsFunc([]string{"/read", "/refs", "/log"}, func(end string) bool { return strings.HasSuffix(request.URL.Path, end) }) && asks(request)
	}
}

// evs takes the nth push the device makes from now on, and its answer is lost. The device sends the same push again,
// which must stay one: one yes, one claim of a run, one mark.
func tmplLostPush(core *sidecar.Sidecar, nth int) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: WorldBlockEvs, Method: http.MethodPost, Nth: nth, Count: 1, Match: tmplPushes(core)}
}

// evs refuses the nth push the device makes from now on, and refuses it once more, before it takes it.
func tmplRefusedPush(core *sidecar.Sidecar, nth int) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: WorldBlockEvs, Method: http.MethodPost, Status: http.StatusServiceUnavailable, Nth: nth, Count: tmplRefusedPushes, Match: tmplPushes(core)}
}

// evs refuses the device's next reads.
func tmplRefusedRead(core *sidecar.Sidecar) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: WorldBlockEvs, Status: http.StatusServiceUnavailable, Count: tmplRefusedReads, Match: tmplReads(core)}
}

// evs's answers to the device's next reads are lost.
func tmplLostRead(core *sidecar.Sidecar) sidecart3.T3ApiFault {
	fault := tmplRefusedRead(core)
	fault.Status = 0
	return fault
}

// evs refuses the reads by which the device's run proves its approval, from its next push on, the claim it starts with.
func tmplRefusedProof(core *sidecar.Sidecar) sidecart3.T3ApiFault {
	pushes, reads := tmplPushes(core), tmplReads(core)
	claimed := &atomic.Bool{}
	fault := tmplRefusedRead(core)
	fault.Match = func(request *http.Request) bool {
		if pushes(request) {
			claimed.Store(true)
			return false
		}
		return claimed.Load() && reads(request)
	}
	return fault
}

// The next point of the journey, as checkpoint, where the run's fault is evs's own absence while a person acts. act
// answers what they were told, which must be a refusal.
func (self *userReviewQualification) away(t testing.TB, world *World, act func() error) {
	t.Helper()
	if !self.falls() {
		return
	}
	run := &userVariantRun{Case: self.name, Chaos: true}
	run.TakeDown(t, world, 0, 1, WorldBlockEvs, act)
	self.faults++
}
