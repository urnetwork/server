//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A site that two people must let a member publish, whose device reads her own vault alone.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// What makeUserDayTeamVault writes in a vault.
const merge8PairNote = "Private fixture work notes."

// MERGE-8, where the Team's rule asks for two people. Cleo may not read the Team's record, as a member's devices do not
// unless someone lets them, so Dana's desktop activates what both approved, whichever of the two answers last, and
// Cleo's laptop hears of it from the network's log.
func TestE2eUserMerge8TwoApprovers(t *testing.T) {
	runMergeTls(t, "MERGE-8 two approvers", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		team, dana := world.team(ctx, t, "dana-pair", mergeTlsRequestsOf(t, "autogroup:member", 2, "cafe", "till"))
		world.closing.Plant(world.T3().Net().Capture(), "the note in each private vault", merge8PairNote)
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 2, world.configure)
		desk := newMerge8PairDesk(ctx, t, world, team, dana, cleo, devices)
		world.checkpoint(t)

		desk.publishBoth(ctx, t, "cafe", desk.member, desk.admin)
		desk.publishBoth(ctx, t, "till", desk.admin, desk.member)
		desk.expectPair()
		world.checkpoint(t)
	})
}

// The desk of MERGE-8 with a Team's record that Dana alone reads, and each device's record sent and read by itself, as
// its daemon has it.
func newMerge8PairDesk(ctx context.Context, t testing.TB, world *mergeTlsWorld, team *WorldTeam, dana *mergeTlsPublisher, cleo *WorldTeamMember, devices []*sidecart3.T3Device) *merge8Desk {
	t.Helper()
	recordId := team.RecordId()
	if _, err := team.Grant(ctx, dana.device, recordId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("let Dana write the Team's record: %v", err)
	}
	makeUserDayTeamVault(ctx, t, dana.device, team.Owner.MemberId)
	if err := devices[0].Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	vaultId := makeUserDayTeamVault(ctx, t, devices[0], cleo.MemberId)
	open := func(device *sidecart3.T3Device, logId sidecar.Id) *sidecar.SidecarRecord {
		t.Helper()
		record, _ := userDayTeamRecord(ctx, t, device)
		if _, err := worldKeysAwaitGeneration(ctx, device, logId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s reads its log: %v", device.Name, err)
		}
		sidecar.AttachRecordForTest(t, device.Follower(), record)
		return record
	}
	approver := func(name string, device *sidecart3.T3Device, logId sidecar.Id) *merge8Approver {
		t.Helper()
		record := open(device, logId)
		approver, err := device.Sidecar().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		return &merge8Approver{name: name, device: device, record: record, approver: approver, approvals: sdk.NewSidecarApprovalsForTest(t, device.Sidecar())}
	}
	self := &merge8Desk{world: world, dana: dana, record: open(devices[0], vaultId)}
	self.laptop = world.publisher(ctx, t, team.WorldNetwork, devices[0])
	self.member, self.admin = approver("Cleo's phone", devices[1], vaultId), approver("Dana's desktop", dana.device, recordId)
	// what Cleo's laptop keeps in her vault, her phone reads there, and no server does
	phone, err := devices[1].EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var note bytes.Buffer
	if _, err := phone.Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDayTeamPrivatePath, Fresh: true}, &note); err != nil {
		t.Fatalf("Cleo's phone reads her note: %v", err)
	}
	world.closing.Screens().Showed(self.member.name, "her note", note.String())
	world.closing.Screens().Says(self.member.name, "her note", merge8PairNote)
	for _, device := range devices {
		if slices.Contains(device.Follower().VerifiedState().RepoReaders(recordId), device.Sidecar().Identity().SidecarId) {
			t.Fatalf("%s reads the Team's record", device.Name)
		}
	}
	return self
}

// Cleo publishes host once first and then last have approved it. One approval is not enough for either of them.
func (self *merge8Desk) publishBoth(ctx context.Context, t testing.TB, host string, first, last *merge8Approver) {
	t.Helper()
	service := startMergeTlsService(t)
	settings := &sidecar.TlsPublishSettings{
		Host: host, SignIn: true, Audience: sidecar.TlsPublishAudienceInvited,
		Target: strings.TrimPrefix(service.server.URL, "http://"), ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond),
	}
	id := self.ask(ctx, t, settings)
	screens := self.world.closing.Screens()
	for _, who := range []*merge8Approver{self.member, self.admin} {
		self.shown(ctx, t, who, id)
		screens.Showed(who.name, "the request for "+host, awaitUserRecordApprovalItem(ctx, t, who.approvals, id).Text)
		screens.Says(who.name, "the request for "+host, "host: "+host)
	}
	self.requireUnpublished(ctx, t, "before anyone answered", host)
	self.answer(ctx, t, first, id, host)
	if again := self.ask(ctx, t, settings); again != id {
		t.Fatalf("%s: %s's approval filed another request, %s beside %s", host, first.name, again, id)
	}
	self.requireUnpublished(ctx, t, "on the word of "+first.name+" alone", host)
	self.answer(ctx, t, last, id, host)
	heard := errors.New("the laptop has not looked yet")
	self.await(ctx, t, "Cleo's laptop hears that both approved "+host, func(ctx context.Context) error {
		// the hint a daemon gets as the log moves, which this world's followers do not
		inbox := self.laptop.gate.Inbox()
		if err := errors.Join(self.laptop.device.Follower().Client().CatchUp(ctx), inbox.Poll(ctx)); err != nil {
			return errors.Join(err, heard)
		}
		status, err := inbox.Status(id)
		if err == nil && status.State != sidecar.ApprovalStatusApproved {
			published := self.laptop.device.Follower().AclEngine().State().PublishedNames(time.Now())
			err = fmt.Errorf("the request is %s, and the network's rules let %d names be published", status.State, len(published))
		}
		heard = err
		return err
	})
	result, err := self.laptop.publishTls(ctx, settings)
	if err != nil || len(result.GrantId) == 0 {
		t.Fatalf("publish %s once both approved: %+v, %v", host, result, err)
	}
	self.laptop.serve(ctx, t, settings, result, service)
}

// What the Team's signed log holds at the close: one grant for each host, both from Dana's desktop.
func (self *merge8Desk) expectPair() {
	names := map[sidecar.Id]string{}
	for name, device := range map[string]*sidecart3.T3Device{self.admin.name: self.admin.device, self.member.name: self.member.device, "Cleo's laptop": self.laptop.device} {
		names[device.Sidecar().Identity().SidecarId] = name
	}
	record := self.world.keepsRecord("Dana's Team", self.dana.device.Follower().Client(), names)
	for _, entry := range []struct {
		kind, signer string
		count        int
	}{
		// Dana's second device, then the Team's directory and its record
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "repo_create(directory)", signer: self.admin.name, count: 1},
		{kind: "repo_create(team_record)", signer: self.admin.name, count: 1},
		{kind: "member_admit", signer: self.admin.name, count: 1},
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "sidecar_admit", signer: "Cleo's laptop", count: 1},
		{kind: "repo_grant", signer: self.admin.name, count: 1}, {kind: "repo_create(vault)", signer: self.admin.name, count: 1},
		{kind: "repo_create(vault)", signer: "Cleo's laptop", count: 1},
		{kind: "grant_activate", signer: self.admin.name, count: 2},
	} {
		for range entry.count {
			record.Holds(entry.kind, "by "+entry.signer)
		}
	}
}
