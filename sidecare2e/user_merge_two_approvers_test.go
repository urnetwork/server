//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A site that others must let a member publish, whose devices read her own vault alone: one that takes two people, and
// what becomes of a card whose answer another gave, or whose approver's phone is lost.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What makeUserDayTeamVault writes in a vault.
const merge8PairNote = "Private fixture work notes."

// MERGE-8, where the Team's rule asks for two people. Cleo may not read the Team's record, as a member's devices do not
// unless someone lets them, so Dana's desktop activates what both approved, whichever of the two answers last, and
// Cleo's laptop hears of it from the network's log. A site that Dana refuses stays shut whatever Cleo answers: Dana's word
// reaches Cleo's laptop sealed, and takes the card off her phone.
func TestE2eUserMerge8TwoApprovers(t *testing.T) {
	runMergeTls(t, "MERGE-8 two approvers", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		team, dana := world.team(ctx, t, "dana-pair", mergeTlsRequestsOf(t, "autogroup:member", 2, "cafe", "till", "kiosk"))
		world.closing.Plant(world.T3().Net().Capture(), "the note in each private vault", merge8PairNote)
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 2, world.configure)
		desk := newMerge8PairDesk(ctx, t, world, team, dana, cleo, devices)

		desk.publishBoth(ctx, t, "cafe", desk.member, desk.admin)
		desk.publishBoth(ctx, t, "till", desk.admin, desk.member)
		desk.refuses(ctx, t, "kiosk")
		desk.expectPair()
	})
}

// MERGE-8, where an answer comes from elsewhere or is lost. The shop takes one person's word and an admin's: Dana gives
// both in the Team's record, which Cleo's phone does not read, and the phone's card goes once the network's log holds
// the grant. The till takes two people: Cleo's phone approves first and is lost, so her tablet asks her again, Dana's
// approval beside the lost phone's opens nothing, and the tablet's does. What the phone said no to before it was lost
// stays refused, and nobody is asked for it again, though her laptop reads the no only once the phone is gone.
func TestE2eUserMerge8ApproverGone(t *testing.T) {
	runMergeTls(t, "MERGE-8 approver gone", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		team, dana := world.team(ctx, t, "dana-gone", merge8JoinedRequests(t, mergeTlsRequestsOf(t, "autogroup:member", 1, "shop"), mergeTlsRequestsOf(t, "autogroup:member", 2, "till", "kiosk")))
		world.closing.Plant(world.T3().Net().Capture(), "the note in each private vault", merge8PairNote)
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 3, world.configure)
		desk := newMerge8PairDesk(ctx, t, world, team, dana, cleo, devices)
		world.checkpoint(t)

		shop, service := desk.pairSettings(t, "shop")
		id := desk.ask(ctx, t, shop)
		desk.shown(ctx, t, desk.member, id)
		desk.answer(ctx, t, desk.admin, id, "shop")
		// before her laptop used it, which it notes in the vault that the phone reads
		desk.gone(ctx, t, desk.member, id)
		desk.opens(ctx, t, id, shop, service)

		till, service := desk.pairSettings(t, "till")
		id = desk.ask(ctx, t, till)
		desk.shown(ctx, t, desk.tablet, id)
		desk.answer(ctx, t, desk.member, id, "till")
		desk.gone(ctx, t, desk.tablet, id)
		kiosk, _ := desk.pairSettings(t, "kiosk")
		refused := desk.ask(ctx, t, kiosk)
		desk.denies(ctx, t, desk.member, refused)
		if status, err := desk.laptop.gate.Inbox().Status(refused); err != nil || status.State != sidecar.ApprovalStatusPending {
			t.Fatalf("Cleo's laptop read the phone's no before the phone was lost: %+v, %v", status, err)
		}
		if _, err := team.RevokeDevice(ctx, dana.device, desk.member.device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST); err != nil {
			t.Fatalf("take out Cleo's lost phone: %v", err)
		}
		if err := desk.tablet.device.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		desk.shown(ctx, t, desk.tablet, id)
		desk.answer(ctx, t, desk.admin, id, "till")
		desk.requireUnpublished(ctx, t, "on Dana's word and the lost phone's", "till")
		if status, err := desk.laptop.gate.Inbox().Status(id); err != nil || status.State != sidecar.ApprovalStatusPending {
			t.Fatalf("on Dana's word and the lost phone's: %+v, %v", status, err)
		}
		desk.answer(ctx, t, desk.tablet, id, "till")
		desk.opens(ctx, t, id, till, service)
		for _, who := range []*merge8Approver{desk.tablet, desk.admin} {
			desk.gone(ctx, t, who, refused)
		}
		if status, err := desk.laptop.gate.Inbox().Status(refused); err != nil || status.State != sidecar.ApprovalStatusDenied {
			t.Fatalf("what the lost phone said no to: %+v, %v", status, err)
		}
		if result, err := desk.laptop.device.Sidecar().PublishTls(ctx, kiosk); result != nil || !errors.Is(err, sidecar.ErrApprovalDenied) {
			t.Fatalf("Cleo asks again for what she said no to: %+v, %v", result, err)
		}
		desk.requireUnpublished(ctx, t, "after the lost phone's no", "kiosk")
		desk.expectPair()
		world.checkpoint(t)
	})
}

// One policy of the requests rules of each.
func merge8JoinedRequests(t testing.TB, policies ...string) string {
	t.Helper()
	requests := []json.RawMessage{}
	for _, policy := range policies {
		document := struct {
			Requests []json.RawMessage `json:"requests"`
		}{}
		if err := json.Unmarshal([]byte(policy), &document); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, document.Requests...)
	}
	joined, err := json.Marshal(map[string]any{"requests": requests})
	if err != nil {
		t.Fatal(err)
	}
	return string(joined)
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
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		sidecar.AttachRecordForTest(t, device.Follower(), record, evs)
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
	if 2 < len(devices) {
		self.tablet = approver("Cleo's tablet", devices[2], vaultId)
	}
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

// What Cleo asks to publish at host, and the service behind it.
func (self *merge8Desk) pairSettings(t testing.TB, host string) (*sidecar.TlsPublishSettings, *mergeTlsService) {
	t.Helper()
	service := startMergeTlsService(t)
	return &sidecar.TlsPublishSettings{
		Host: host, SignIn: true, Audience: sidecar.TlsPublishAudienceInvited,
		Target: strings.TrimPrefix(service.server.URL, "http://"), ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond),
	}, service
}

// who's device asks for the request no more.
func (self *merge8Desk) gone(ctx context.Context, t testing.TB, who *merge8Approver, id sidecar.Id) {
	t.Helper()
	self.await(ctx, t, who.name+" asks no more", func(ctx context.Context) error {
		// the hint an app gets as the log moves, which this world's followers do not
		if err := who.device.Follower().Client().CatchUp(ctx); err != nil {
			return err
		}
		items, err := who.approver.Pending(ctx)
		if err == nil && slices.ContainsFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == id }) {
			err = errors.New("its card is still there")
		}
		return err
	})
}

// who says no to the request on the card their app shows.
func (self *merge8Desk) denies(ctx context.Context, t testing.TB, who *merge8Approver, id sidecar.Id) {
	t.Helper()
	self.shown(ctx, t, who, id)
	card := awaitUserRecordApprovalItem(ctx, t, who.approvals, id)
	s12SdkResult(ctx, t, who.name+" says no", func(callback sdk.SidecarResultCallback) {
		userDecideShown(who.approvals, card, sdk.SidecarDecisionDeny, callback)
	})
	if err := flushCaseRecord(ctx, who.record); err != nil {
		t.Fatal(err)
	}
}

// Cleo publishes host once first and then last have approved it. One approval is not enough for either of them.
func (self *merge8Desk) publishBoth(ctx context.Context, t testing.TB, host string, first, last *merge8Approver) {
	t.Helper()
	settings, service := self.pairSettings(t, host)
	id := self.ask(ctx, t, settings)
	screens := self.world.closing.Screens()
	for _, who := range []*merge8Approver{self.member, self.admin} {
		self.shown(ctx, t, who, id)
		screens.Showed(who.name, "the request for "+host, awaitUserRecordApprovalItem(ctx, t, who.approvals, id).Text)
		screens.Says(who.name, "the request for "+host, "host: "+host)
	}
	self.requireUnpublished(ctx, t, "before anyone answered", host)
	answered := func() {}
	if host == "cafe" {
		// evs took the first yes, and the device that sent it hears nothing
		answered = self.world.disturb(t, mergeLostPushOf(first.device))
	}
	self.answer(ctx, t, first, id, host)
	answered()
	if again := self.ask(ctx, t, settings); again != id {
		t.Fatalf("%s: %s's approval filed another request, %s beside %s", host, first.name, again, id)
	}
	self.requireUnpublished(ctx, t, "on the word of "+first.name+" alone", host)
	opened := func() {}
	if host == "till" {
		// what both let is in the network's log, and Dana's desktop, which put it there, hears nothing of it
		opened = self.world.disturb(t, userLostConfigDelta())
	}
	self.answer(ctx, t, last, id, host)
	self.opens(ctx, t, id, settings, service)
	opened()
}

// Dana declines the request to publish host on the card her app shows. Cleo's laptop hears it from the network's log, since
// it does not read the Team's record, and her phone, whose card was open, may answer no more.
func (self *merge8Desk) refuses(ctx context.Context, t testing.TB, host string) {
	t.Helper()
	settings, _ := self.pairSettings(t, host)
	id := self.ask(ctx, t, settings)
	open := self.shown(ctx, t, self.member, id)
	self.shown(ctx, t, self.admin, id)
	card := awaitUserRecordApprovalItem(ctx, t, self.admin.approvals, id)
	if !card.Decisions.Contains(sdk.SidecarDecisionDeny) || !strings.Contains(card.Text, "host: "+host+"\n") {
		t.Fatalf("Dana may not decline the request her app shows for %s: %+v", host, card)
	}
	s12SdkResult(ctx, t, "Dana declines "+host, func(callback sdk.SidecarResultCallback) {
		userDecideShown(self.admin.approvals, card, sdk.SidecarDecisionDeny, callback)
	})
	if err := flushCaseRecord(ctx, self.admin.record); err != nil {
		t.Fatal(err)
	}
	inbox := self.laptop.gate.Inbox()
	self.await(ctx, t, "Cleo's laptop hears that Dana declined "+host, func(ctx context.Context) error {
		if err := errors.Join(self.laptop.device.Follower().Client().CatchUp(ctx), inbox.Poll(ctx), flushCaseRecord(ctx, self.record)); err != nil {
			return err
		}
		status, err := inbox.Status(id)
		if err == nil && status.State != sidecar.ApprovalStatusDenied {
			err = fmt.Errorf("the request is %s", status.State)
		}
		return err
	})
	self.gone(ctx, t, self.member, id)
	late := &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: open.RequestSha256}
	if err := self.member.approver.Decide(ctx, id, late, sidecar.SidecarActConfirmed, nil); err == nil {
		t.Errorf("Cleo's phone approves %s after Dana declined it", host)
	}
	if err := inbox.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := inbox.Status(id); err != nil || status.State != sidecar.ApprovalStatusDenied {
		t.Errorf("after Cleo's late answer the request is %+v, %v", status, err)
	}
	self.requireUnpublished(ctx, t, "after Dana declined it", host)
	self.declined += 1
}

// Cleo's laptop hears that request id has every approval it takes, and publishes and serves what it asked for.
func (self *merge8Desk) opens(ctx context.Context, t testing.TB, id sidecar.Id, settings *sidecar.TlsPublishSettings, service *mergeTlsService) {
	t.Helper()
	host := settings.Host
	heard := errors.New("the laptop has not looked yet")
	self.await(ctx, t, "Cleo's laptop hears that all approved "+host, func(ctx context.Context) error {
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
		t.Fatalf("publish %s once all approved: %+v, %v", host, result, err)
	}
	self.laptop.serve(ctx, t, settings, result, service)
}

// What the Team's signed log holds at the close: one grant for each host both approved and one sealed answer for each
// that Dana declined, all from her desktop.
func (self *merge8Desk) expectPair() {
	names := map[sidecar.Id]string{}
	for name, device := range map[string]*sidecart3.T3Device{self.admin.name: self.admin.device, self.member.name: self.member.device, "Cleo's laptop": self.laptop.device} {
		names[device.Sidecar().Identity().SidecarId] = name
	}
	if self.tablet != nil {
		names[self.tablet.device.Sidecar().Identity().SidecarId] = self.tablet.name
	}
	record := self.world.keepsRecord("Dana's Team", self.dana.device.Follower().Client(), names)
	// Cleo's tablet is admitted beside her phone, which Dana takes out between the two grants
	tablets := 0
	if self.tablet != nil {
		tablets = 1
	}
	for _, entry := range []struct {
		kind, signer string
		count        int
	}{
		// Dana's second device, then the Team's directory and its record
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "repo_create(directory)", signer: self.admin.name, count: 1},
		{kind: "repo_create(team_record)", signer: self.admin.name, count: 1},
		{kind: "member_admit", signer: self.admin.name, count: 1},
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "sidecar_admit", signer: "Cleo's laptop", count: 1 + tablets},
		{kind: "repo_grant", signer: self.admin.name, count: 1}, {kind: "repo_create(vault)", signer: self.admin.name, count: 1},
		{kind: "repo_create(vault)", signer: "Cleo's laptop", count: 1},
		{kind: "grant_activate", signer: self.admin.name, count: 1}, {kind: "sidecar_revoke", signer: self.admin.name, count: tablets},
		{kind: "grant_activate", signer: self.admin.name, count: 1},
		// what Dana declined, sealed to Cleo's laptop
		{kind: "approval_delivery", signer: self.admin.name, count: self.declined},
	} {
		for range entry.count {
			record.Holds(entry.kind, "by "+entry.signer)
		}
	}
}
