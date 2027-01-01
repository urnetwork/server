//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The agents of DAY-4: two participants' agents work on one task over the outage. The first hands its claim to the
// second once the services are back, the claim the second made while both were down lands once, and nothing of the
// first runs after its person left.

package sidecare2e

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
)

// One participant, their agent, and the record and directory of their device.
type userDay4Agent struct {
	person    *userDay4Person
	agent     userDayTeamAgent
	record    *sidecar.SidecarRecord
	directory *sidecar.DirectoryClient
}

// Two people's agents on the Team's files, over the day.
type userDay4Agents struct {
	repoId sidecar.Id
	// leaving's person is removed from the Team later in the day, and staying's goes on
	leaving, staying *userDay4Agent
	// the claim staying's agent made during the outage, and what it says
	claim     *sidecar.RecordAppendResult
	claimText string
}

// Opens an agent on each person's device and publishes its run.
func startUserDay4Agents(ctx context.Context, t testing.TB, repoId sidecar.Id, leaving, staying *userDay4Person) *userDay4Agents {
	t.Helper()
	open := func(person *userDay4Person, name string) *userDay4Agent {
		device := person.device.device
		record, directory := userDayTeamRecord(ctx, t, device)
		agent := &userDay4Agent{person: person, record: record, directory: directory}
		agent.agent = newUserDayTeamAgent(ctx, t, device, directory, repoId, name)
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatalf("%s's agent publishes its run: %v", person.member.Name, err)
		}
		return agent
	}
	return &userDay4Agents{repoId: repoId, leaving: open(leaving, "builder"), staying: open(staying, "reviewer")}
}

// With both services down, an agent's claim is signed and kept on its own device.
func (self *userDay4Agents) claimWhileDown(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	projection, err := self.staying.person.device.device.Sidecar().RecordProjection()
	if err != nil {
		t.Fatal(err)
	}
	claim, err := projection.Append(ctx, &sidecar.RecordAppendArgs{
		Kind: sidecar.RecordKindClaim, RunId: &self.staying.agent.runId, Targets: []string{"demo.txt"}, Text: text,
	})
	if err != nil || claim == nil || claim.AnnouncementId == nil || !claim.Spooled {
		t.Fatalf("%s's agent did not keep its claim while the services were down: %v", self.staying.person.member.Name, err)
	}
	self.claim, self.claimText = claim, text
}

// The claim of the outage lands, and the first agent hands its own to the second.
func (self *userDay4Agents) handOver(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	leaving, staying := self.leaving, self.staying
	if err := flushCaseRecord(ctx, staying.record); err != nil {
		t.Fatalf("%s's agent publishes the claim it made during the outage: %v", staying.person.member.Name, err)
	}
	// what the directory's own schedule does at its next sync: a claim the card could not take is written then
	if err := errors.Join(staying.directory.Sync(ctx), staying.directory.Runs().Reconcile()); err != nil {
		t.Fatalf("%s's directory writes the claim made during the outage: %v", staying.person.member.Name, err)
	}
	item := readUserDayTeamRun(ctx, t, leaving.directory, *self.claim.AnnouncementId, staying.person.device.device.Sidecar().Identity().SidecarId,
		self.claim.Version, sidecar.DirectoryItemActive)
	if claims := item.Announcement.GetClaims(); len(claims) != 1 || claims[0].GetText() != self.claimText {
		t.Fatalf("the claim of the outage landed as %d claims, or says something else", len(claims))
	}
	closing.Screens().Showed(leaving.person.member.Name, "the other agent's claim", item.Announcement.GetClaims()[0].GetText())
	handoffUserDayTeamRun(ctx, t, leaving.person.device.device, leaving.record, leaving.directory, staying.directory, leaving.agent,
		leaving.person.member.MemberId, staying.person.member.MemberId, staying.agent.name)
}

// The first agent's person left: the Team's directory shows one active run of the second's device and none of theirs.
func (self *userDay4Agents) requireOnlyStaying(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.staying.directory.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := self.staying.directory.List(&sidecar.DirectoryFilter{RepoId: &self.repoId, ActiveOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	stayingId := self.staying.person.device.device.Sidecar().Identity().SidecarId
	leavingId := self.leaving.person.device.device.Sidecar().Identity().SidecarId
	runs := 0
	for _, item := range items {
		switch item.SignerSidecarId {
		case leavingId:
			t.Errorf("the directory still shows a run of %s's device after they left", self.leaving.person.member.Name)
		case stayingId:
			runs++
		}
	}
	if runs != 1 {
		t.Errorf("the directory shows %d active runs of %s's agent, want one", runs, self.staying.person.member.Name)
	}
}
