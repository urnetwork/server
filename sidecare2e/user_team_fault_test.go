//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The points of a team case where the run's one fault meets a request of the case's own: the answer to what a person or a
// device did is lost once the service has done it, so it is asked for again. It counts only once a request met it.
package sidecare2e

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// Whether the run's fault falls on the next point of the journey, for a case that makes its own there.
func (self *userTeamQualification) falls() bool {
	index := self.reached
	self.reached++
	return self.chaos && index == self.at
}

// Puts the run's one fault on the world's requests from now on. The func it returns ends the fault, which must have acted
// by then.
func (self *userTeamQualification) put(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	run := &userReviewQualification{name: self.name}
	ended := run.put(t, world, fault)
	return func() {
		t.Helper()
		ended()
		self.faults += run.faults
	}
}

// The next point of the journey, as checkpoint, where the run's fault meets a request of the case's own (put).
func (self *userTeamQualification) disturb(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	return self.put(t, world, fault)
}

// userReviewQualification.loseAnswer at the next point of a team case.
func (self *userTeamQualification) loseAnswer(t testing.TB, world *World, path string, ask func() (status int, body []byte, err error)) (status int, body []byte, lost bool) {
	t.Helper()
	run := &userReviewQualification{name: self.name, chaos: self.falls()}
	status, body, lost = run.loseAnswer(t, world, path, ask)
	self.faults += run.faults
	return status, body, lost
}

// Loses api's answer to the next statement that the device of clientId posts and api takes. The device keeps what it
// signed and posts the same bytes again, so the log holds them once (§5.9).
func userLostStatement(clientId sidecar.Id) sidecart3.T3ApiFault {
	fault := userLostConfigDelta()
	fault.Match = userAskedBy(clientId)
	return fault
}

// The device posts what it signed and heard no answer to now, not at its next round half a minute on. Nothing may stay
// owed: api knows each statement for the one it holds.
func userPostAgain(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	if err := core.PostPendingStatements(ctx); err != nil {
		t.Fatalf("a statement whose answer was lost, posted again: %v", err)
	}
}

// The log's tip as reader verifies it, which holds what a device signed whose answer was lost.
func userTeamTip(ctx context.Context, t testing.TB, reader *sidecart3.T3Device) uint64 {
	t.Helper()
	config := reader.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return config.Pin().GetVersion()
}

// remover, an Owner or Admin, removes member as RemoveMember does, at the next point of the case. Where a chaos run loses
// api's answer the membership ended all the same, and remover, told of nothing, asks again: nobody is left to remove, and
// the signature that ends member's devices for the log is still remover's to make.
func (self *userTeamQualification) removeMember(ctx context.Context, t testing.TB, world *World, team *WorldTeam, remover *WorldTeamMember,
	admin *sidecart3.T3Device, member *WorldTeamMember,
) {
	t.Helper()
	if !self.falls() {
		if _, err := team.RemoveMember(ctx, remover, admin, member); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, device := range member.Devices() {
		team.Retire(device)
	}
	lost := self.put(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/member-remove", Count: 1})
	if err := team.DenyMember(ctx, remover, member); err == nil {
		t.Fatalf("%s is told that %s is removed, and the answer was lost", remover.Name, member.Name)
	}
	lost()
	if model.GetNetworkMemberOfUser(ctx, team.NetworkId, member.UserId) != nil {
		t.Errorf("the removal whose answer was lost left %s a member", member.Name)
	}
	args, err := team.RemovalArgs(ctx, remover, member)
	if err != nil {
		t.Fatal(err)
	}
	again := &controller.RemoveNetworkMemberResult{}
	userTeamIdpApi(t, ctx, world, http.MethodPost, "/network/member-remove", remover.Root, args, http.StatusOK, again)
	if again.Error == nil || again.Error.Message != model.ErrNetworkMemberNotFound.Error() {
		t.Errorf("%s's removal asked again answered %+v", member.Name, again.Error)
	}
	if _, err := team.RevokeMember(ctx, admin, member); err != nil {
		t.Fatal(err)
	}
}
