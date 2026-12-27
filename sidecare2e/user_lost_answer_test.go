//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Faults that meet a request of a reviewed case's own: a device's push whose answer is lost, and an outside service that
// serves a message whole and is not heard.
package sidecare2e

import (
	"net/http"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Loses the answer of the next push the device of clientId makes to repoId, which evs took. Another device's push to the
// same repo, such as a deposit of its own, goes by.
func userLostPushBy(clientId sidecar.Id, repoId sidecar.Id) sidecart3.T3ApiFault {
	fault := userLostPush(1, repoId)
	pushes, theirs := fault.Match, userAskedBy(clientId)
	fault.Match = func(request *http.Request) bool { return pushes(request) && theirs(request) }
	return fault
}

// The next point of the journey, as disturb, where the fault meets a request to an outside service: party serves one POST
// whole and its answer is lost, so whoever sent it sends it again.
func (self *userReviewQualification) loseOutsideAnswer(t testing.TB, party *sidecartest.OutsideParty) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	lost := party.AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
	return func() {
		t.Helper()
		if acted := lost.ActedCount(); acted != 1 {
			t.Fatalf("%s: %d answers of %s were lost, want 1", self.name, acted, party.Name())
		}
		self.faults++
		t.Logf("%s: the answer to one message was lost", self.name)
	}
}
