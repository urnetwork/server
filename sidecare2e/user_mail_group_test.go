//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A shared inbox on a hosted Team, whose creator's own device receives its mail. The invite joins the team first, and a
// separate group grant controls whether the member sees the inbox's history; a removal rotates the group's key before
// the next delivery. MAIL-5's journey over the apps and `ur` is runUserMail5 (user_mail_group_variant_test.go).
func TestE2eMailGroupHistoryAndRemoval(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserMailWorld(t)
		defer world.Close()
		caseTimeout := 8 * time.Minute
		ctx, cancel := world.StepContext(t.Context(), caseTimeout)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "studio-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{"mail"}
		settings.Grants = defaultWorldSmokeMailSettings().AclGrants
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "creating the shared inbox's team", err, nil)
		}
		owner := team.Owner.Devices()[0]
		if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		mailSettings := DefaultWorldMailSettings()
		enableMail := func(device *sidecart3.T3Device, receive bool) *sidecar.MailClient {
			t.Helper()
			approved := []sidecar.SidecarActionKind{sidecar.SidecarActionAliasCreate}
			if _, err := world.InstallDeviceGate(ctx, device, approved...); err != nil {
				t.Fatalf("%s's alias approval gate: %v", device.Name, err)
			}
			mail, err := world.StartMail(ctx, device, receive, mailSettings)
			if err != nil {
				t.Fatalf("starting %s's mail: %v", device.Name, err)
			}
			if _, err := world.EnableMail(ctx, device, mail, mailSettings); err != nil {
				t.Fatalf("setting up %s's mailbox: %v", device.Name, err)
			}
			return mail
		}
		ownerMail := enableMail(owner, true)
		ownerAlias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "ana"})
		if err != nil || ownerAlias == nil || !ownerAlias.Known {
			t.Fatalf("creating Ana's personal address: %v", err)
		}
		const groupName = "bookings"
		group, err := ownerMail.CreateGroup(ctx, &sidecar.MailCreateGroupArgs{
			LocalPart: groupName, DisplayName: "Studio bookings", Confirmed: true,
		})
		if err != nil {
			t.Fatalf("creating the team inbox: %v", err)
		}
		groupId := group.RepoId()
		if err := ownerMail.AddGroupMember(ctx, groupName, team.Owner.MemberId); err != nil {
			t.Fatalf("adding Ana to her group: %v", err)
		}
		groupAddress := requireMailGroup(t, ctx, ownerMail, groupId, groupName, true, team.Owner.MemberId)
		domain := strings.TrimPrefix(groupAddress, groupName+"@")
		if domain == groupAddress || domain == "" {
			t.Fatalf("the group address has no network domain: %q", groupAddress)
		}
		if _, err := world.AwaitMailReceiver(ctx, owner, ownerMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		key, err := owner.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		const sender = "customer@tuning-shop.example"
		deliver := func(address, subject, messageId, body string) []byte {
			t.Helper()
			delivery := &WorldMailDelivery{
				Dns: dns, From: sender, To: []string{address},
				Message: worldMailMessageBytes(sender, address, subject, messageId, body),
			}
			deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, mailSettings)
			return delivery.Message
		}
		read := func(device *sidecart3.T3Device, mail *sidecar.MailClient, subject string) *WorldMailMessage {
			t.Helper()
			got, err := world.AwaitMailMessage(ctx, device, mail, subject, nil, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		syncTeam := func() uint64 {
			t.Helper()
			tip := owner.Follower().Client().Pin().GetVersion()
			if err := team.Sync(ctx, tip); err != nil {
				t.Fatalf("waiting for the team's verified pin %d: %v", tip, err)
			}
			return tip
		}
		join := func(name string) (*WorldTeamMember, *sidecart3.T3Device) {
			t.Helper()
			person, err := world.NewPerson(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			if err != nil {
				t.Fatalf("inviting %s to the team: %v", name, err)
			}
			member, err := team.Accept(ctx, person, invite)
			if err != nil {
				t.Fatalf("%s's team invite: %v", name, err)
			}
			if _, err := team.AdmitMember(ctx, owner, member); err != nil {
				t.Fatalf("admitting %s to the team: %v", name, err)
			}
			devices, err := team.AddMemberDevices(ctx, member, invite, 1)
			if err != nil {
				t.Fatalf("%s's first device: %v", name, err)
			}
			return member, devices[0]
		}
		ben, benDevice := join("ben")
		benMail := enableMail(benDevice, false)
		if err := ownerMail.AddGroupMember(ctx, groupName, ben.MemberId); err != nil {
			t.Fatalf("adding Ben to the group: %v", err)
		}
		syncTeam()
		requireMailGroup(t, ctx, benMail, groupId, groupName, false, team.Owner.MemberId, ben.MemberId)

		type reader struct {
			device *sidecart3.T3Device
			mail   *sidecar.MailClient
		}
		active := []reader{{owner, ownerMail}, {benDevice, benMail}}
		memberIds := []sidecar.Id{team.Owner.MemberId, ben.MemberId}

		const firstSubject = "A studio customer asks for a second booking"
		const firstId = "second-booking@tuning-shop.example"
		const firstBody = "Is the larger room available for another rehearsal?"
		deliver(groupAddress, firstSubject, firstId, firstBody)
		firstOwner := read(owner, ownerMail, firstSubject)
		for _, reader := range active {
			message, err := awaitUserMailGroupMessage(ctx, reader.mail, groupId, groupAddress, firstSubject, mailSettings)
			if err != nil {
				t.Fatalf("%s's original group message: %v", reader.device.Name, err)
			}
			if message.Read.RepoId != groupId || message.Read.Trust != sidecar.MailTrustUntrusted ||
				message.Header("Message-ID") != "<"+firstId+">" || strings.TrimSpace(message.Read.Text) != firstBody {
				t.Fatal("a reader did not open the customer's original group message")
			}
			if !bytes.Equal(firstOwner.Entry.Entry.GetId(), message.Entry.Entry.GetId()) {
				t.Fatalf("%s read a different entry for the customer message", reader.device.Name)
			}
		}
		benAlias, err := benMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "ben"})
		if err != nil || benAlias == nil || !benAlias.Known {
			t.Fatalf("creating Ben's personal address: %v", err)
		}
		const replySubject = "Re: A studio customer asks for a second booking"
		const replyBody = "I can make the larger room available."
		sent, err := benMail.Send(ctx, &sidecar.MailSendArgs{
			From: benAlias.Address, To: []string{ownerAlias.Address},
			Subject: replySubject, Text: replyBody, InReplyTo: firstId,
		})
		if err != nil || sent == nil || !slices.Equal(sent.Delivered(), []string{ownerAlias.Address}) || !sent.SentCopy || len(sent.EffectKey) != 0 {
			t.Fatalf("Ben's internal reply did not deliver directly: %v", err)
		}
		reply := read(owner, ownerMail, replySubject)
		if reply.Read.Trust != sidecar.MailTrustMember || !strings.Contains(reply.Header("From"), benAlias.Address) ||
			reply.Header("In-Reply-To") != "<"+firstId+">" || strings.TrimSpace(reply.Read.Text) != replyBody {
			t.Fatal("Ana did not receive Ben's signed reply to the original message")
		}

		groupSubjects := []string{firstSubject}

		cleo, cleoDevice := join("cleo")
		cleoMail := enableMail(cleoDevice, false)
		requireMailGroup(t, ctx, cleoMail, groupId, groupName, false, memberIds...)
		mailGroupSubjects(t, ctx, cleoMail, groupAddress)
		if worldEvsAccess(cleoDevice, groupId).Rights.Has(sidecar.AclEvsRead) {
			t.Fatal("team membership alone opened the shared inbox")
		}
		if err := benMail.AddGroupMember(ctx, groupName, cleo.MemberId); !errors.Is(err, sidecar.ErrMailConfigNotOwner) {
			t.Fatalf("a group reader's attempt to add a member: %v", err)
		}
		if err := benMail.RemoveGroupMember(ctx, groupName, team.Owner.MemberId); !errors.Is(err, sidecar.ErrMailConfigNotOwner) {
			t.Fatalf("a group reader's attempt to remove a member: %v", err)
		}
		requireMailGroup(t, ctx, ownerMail, groupId, groupName, true, memberIds...)
		if err := ownerMail.AddGroupMember(ctx, groupName, cleo.MemberId); err != nil {
			t.Fatalf("adding Cleo to the shared inbox: %v", err)
		}
		syncTeam()
		if history := read(cleoDevice, cleoMail, firstSubject); history.Read.RepoId != groupId ||
			!bytes.Equal(history.Entry.Entry.GetId(), firstOwner.Entry.Entry.GetId()) {
			t.Fatal("Cleo did not see the original message after joining the shared inbox")
		}
		mailGroupSubjects(t, ctx, cleoMail, groupAddress, groupSubjects...)
		memberIds = append(memberIds, cleo.MemberId)

		previousKey, err := owner.Gkm.CurrentRepoKey(ctx, groupId)
		if err != nil {
			t.Fatalf("the group writer's initial key: %v", err)
		}
		if err := ownerMail.RemoveGroupMember(ctx, groupName, ben.MemberId); err != nil {
			t.Fatalf("removing Ben from the shared inbox: %v", err)
		}
		shrinkAt := owner.Follower().VerifiedState().Repo(groupId).GetHoldersShrunkAt()
		coveringKey, keyErr := owner.Gkm.CurrentRepoKey(ctx, groupId)
		tip := syncTeam()
		if shrinkAt <= previousKey.Auth().GetVersion() {
			t.Fatalf("the signed group removal did not advance its holder watermark at pin %d", tip)
		}
		if worldEvsAccess(benDevice, groupId).Rights.Has(sidecar.AclEvsRead) ||
			!worldEvsAccess(cleoDevice, groupId).Rights.Has(sidecar.AclEvsRead) {
			t.Fatalf("the signed removal at pin %d did not end just Ben's group access", tip)
		}
		benMailbox, ok := worldMemberMailboxId(benDevice)
		if !ok {
			t.Fatal("Ben lost his personal mailbox")
		}
		personalRead, groupRead := controlPlaneRepoScope(benMailbox, "r"), controlPlaneRepoScope(groupId, "r")
		granted, err := controlPlaneGrantedScopes(ctx, world, benDevice, WorldBlockEvs, []string{personalRead, groupRead})
		if err != nil || !granted[personalRead] || granted[groupRead] {
			t.Fatalf("Ben's EVS exchange did not retain personal read alone: %v", err)
		}
		requireMailGroup(t, ctx, ownerMail, groupId, groupName, true, slices.DeleteFunc(memberIds, func(memberId sidecar.Id) bool { return memberId == ben.MemberId })...)
		const nextSubject = "The room is booked"
		const nextBody = "Thank you. Please confirm the reservation."
		deliver(groupAddress, nextSubject, "booking-confirmation@tuning-shop.example", nextBody)
		// Check the key observed as soon as removal returned, before the first delivery.
		if keyErr != nil || coveringKey.Generation() <= previousKey.Generation() ||
			coveringKey.Cause() != sidecar.GkmCauseRemove || coveringKey.Auth().GetVersion() < shrinkAt {
			t.Fatalf("the group writer did not rotate to cover revocation at pin %d: %v", shrinkAt, keyErr)
		}
		dropKey, err := owner.Gkm.DropKey(ctx, groupId)
		if err != nil || dropKey.Generation != coveringKey.Generation() || !bytes.Equal(dropKey.Commitment, coveringKey.Commitment()) {
			t.Fatalf("the receiver's drop key did not cover the removal: %v", err)
		}
		nextOwner := read(owner, ownerMail, nextSubject)
		nextCleo := read(cleoDevice, cleoMail, nextSubject)
		if nextCleo.Read.RepoId != groupId || !bytes.Equal(nextCleo.Entry.Entry.GetId(), nextOwner.Entry.Entry.GetId()) ||
			strings.TrimSpace(nextCleo.Read.Text) != nextBody {
			t.Fatal("the remaining readers did not share the new group message")
		}
		groupSubjects = append(groupSubjects, nextSubject)
		mailGroupSubjects(t, ctx, ownerMail, groupAddress, groupSubjects...)
		mailGroupSubjects(t, ctx, cleoMail, groupAddress, groupSubjects...)
		page, err := benMail.ListAddress(ctx, groupAddress, nil)
		if err != nil || page.Next != nil || slices.ContainsFunc(page.Entries, func(entry *sidecar.MailViewEntry) bool {
			return entry.Entry.GetSubject() == nextSubject
		}) {
			t.Fatalf("the removed member's inbox view has the new group message or did not answer: %v", err)
		}
		nextId, err := sidecar.IdFromBytes(nextOwner.Entry.Entry.GetId())
		if err != nil {
			t.Fatal(err)
		}
		month := sidecar.MailYearMonthOf(nextOwner.Entry.Entry.GetTime())
		if _, err := benMail.Read(ctx, &sidecar.MailReadArgs{Id: nextId, Month: month}); !errors.Is(err, sidecar.ErrMailViewEntryAbsent) {
			t.Fatalf("the removed member's read of the new message: %v", err)
		}
	})
}

func requireMailGroup(t testing.TB, ctx context.Context, client *sidecar.MailClient, repoId sidecar.Id, name string, manages bool, members ...sidecar.Id) string {
	t.Helper()
	want := slices.Clone(members)
	slices.SortFunc(want, sidecar.Id.Cmp)
	settings := DefaultWorldMailSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		groups, err := client.Groups(ctx)
		if err == nil {
			for _, group := range groups {
				if group.Known && group.RepoId == repoId && group.LocalPart == name && group.Manages == manages && slices.Equal(group.MemberIds, want) {
					return group.Address
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the %s group with %d members and manages=%t: %v (%v)", name, len(members), manages, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

func mailGroupSubjects(t testing.TB, ctx context.Context, client *sidecar.MailClient, address string, subjects ...string) {
	t.Helper()
	page, err := client.ListAddress(ctx, address, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox})
	if err != nil || page.Next != nil || page.Unreadable != 0 {
		t.Fatalf("listing the shared inbox: %v", err)
	}
	got := make([]string, 0, len(page.Entries))
	for _, entry := range page.Entries {
		got = append(got, entry.Entry.GetSubject())
	}
	want := slices.Clone(subjects)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("shared inbox subjects: got %q, want %q", got, want)
	}
}

// Reads an address's inbox as its own entries arrive, excluding the sender's separate sent copy.
func awaitUserMailGroupMessage(ctx context.Context, mail *sidecar.MailClient, repoId sidecar.Id, address, subject string, settings *WorldMailSettings) (*WorldMailMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	startedAt := time.Now()
	for {
		page, err := mail.ListAddress(ctx, address, nil)
		if err == nil {
			for _, entry := range page.Entries {
				if entry.RepoId != repoId || entry.Entry.GetSubject() != subject {
					continue
				}
				id, err := sidecar.IdFromBytes(entry.Entry.GetId())
				if err != nil {
					return nil, err
				}
				message, err := mail.Read(ctx, &sidecar.MailReadArgs{Id: id, Month: sidecar.MailYearMonthOf(entry.Entry.GetTime())})
				if err != nil {
					return nil, err
				}
				return &WorldMailMessage{Entry: entry, Read: message, ListedIn: time.Since(startedAt)}, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for inbox subject %q (last list error %v): %w", subject, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Binds the device's record and directory to its own encrypted EVS and verified config.
func bindUserMailTeamDirectory(t testing.TB, ctx context.Context, device *sidecart3.T3Device, directoryId sidecar.Id,
	pin uint64, settings *WorldMailSettings) (*sidecar.SidecarRecord, *sidecar.DirectoryClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	if directoryId == (sidecar.Id{}) {
		t.Fatal("the hosted Team has no filed directory")
	}
	config := device.Follower().Client()
	state, err := config.WaitFor(ctx, pin)
	if err != nil {
		t.Fatalf("%s did not verify the Team's directory at pin %d: %v", device.Name, pin, err)
	}
	if current, live := sidecar.NewDirectoryAuthView(state).Directory(); !live || current != directoryId {
		t.Fatalf("%s's verified pin %d does not name the Team's live directory %s", device.Name, pin, directoryId)
	}
	core := device.Sidecar()
	evs := core.EvsClient()
	if evs == nil {
		t.Fatalf("%s has no enrolled EVS client for the directory", device.Name)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatalf("%s's own record client: %v", device.Name, err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatalf("%s's record binding to the verified member replica: %v", device.Name, err)
	}
	cards, err := sidecar.NewDirectoryEvsCards(&sidecar.DirectoryEvsCardsArgs{Client: evs})
	if err != nil {
		t.Fatalf("%s's directory EVS binding: %v", device.Name, err)
	}
	directory, err := core.DirectoryClient()
	if err != nil {
		t.Fatalf("%s's own directory client: %v", device.Name, err)
	}
	directory.Bind(cards, func() sidecar.DirectoryAuthView {
		return sidecar.NewDirectoryAuthView(config.State())
	})
	directory.BindFormat2Gate(evs.Format2Admitted)
	if current, live := directory.DirectoryId(); !live || current != directoryId {
		t.Fatalf("%s's directory view did not open the verified Team directory %s", device.Name, directoryId)
	}
	return record, directory
}

// Verifies Ana's signed directory marker through Cleo's independent directory replica.
func checkUserMailPrivateDirectory(t testing.TB, ctx context.Context, directory *sidecar.DirectoryClient,
	repoId, creatorSidecarId sidecar.Id, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		err := directory.Sync(ctx)
		if err == nil {
			item, known := directory.RepoItem(repoId)
			if known {
				if item.Display != sidecar.DirectoryItemPrivate || !item.Announcement.GetWhere().GetPrivate() ||
					item.SignerSidecarId != creatorSidecarId || item.PushPin.GetVersion() == 0 || item.Seq == 0 ||
					!bytes.Equal(item.Announcement.GetWho().GetSidecarId(), creatorSidecarId.Bytes()) ||
					item.Announcement.GetWhat().GetTitle() != "" {
					t.Fatal("Cleo's directory did not verify Ana's private marker for the group")
				}
				items, err := directory.List(&sidecar.DirectoryFilter{RepoId: &repoId})
				if err != nil || len(items) != 0 {
					t.Fatalf("the private group appeared in Cleo's regular directory: %v", err)
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the signed private group marker: %v (%v)", ctx.Err(), err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Hands off Team ownership, runs handedOver while both own it, then makes the real member removal and checks the
// creator's address grant on the survivor.
func departUserMailGroupCreator(t testing.TB, ctx context.Context, world *World, team *WorldTeam, owner *sidecart3.T3Device,
	successor *WorldTeamMember, device *sidecart3.T3Device, mail *sidecar.MailClient, address string, handedOver func()) {
	t.Helper()
	creatorId := owner.Sidecar().Identity().SidecarId
	if _, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
		Owners: [][]byte{team.Owner.MemberId.Bytes(), successor.MemberId.Bytes()}, Threshold: 1,
	}); err != nil {
		t.Fatalf("Ana could not promote Cleo to co-owner: %v", err)
	}
	if err := team.AwaitServerRole(ctx, successor, model.NetworkMemberRoleOwner); err != nil {
		t.Fatal(err)
	}
	handedOver()
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/auth/network-switch", successor.PersonalRoot,
		&controller.NetworkSwitchArgs{NetworkId: team.NetworkId})
	var switched controller.NetworkSwitchResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &switched) != nil || switched.Error != nil ||
		switched.ByJwt == "" || switched.NetworkId == nil || *switched.NetworkId != team.NetworkId ||
		switched.MemberId == nil || sidecar.Id(*switched.MemberId) != successor.MemberId {
		t.Fatalf("Cleo's refreshed credential did not bind her Team membership: HTTP %d, %v", status, err)
	}
	successor.Root = "Bearer " + switched.ByJwt
	if _, err := team.FileStatement(ctx, device, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
		Owners: [][]byte{successor.MemberId.Bytes()}, Threshold: 1,
	}); err != nil {
		t.Fatalf("Cleo could not take over Team ownership: %v", err)
	}
	if err := team.AwaitServerRole(ctx, team.Owner, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	removed, err := team.RemoveMember(ctx, successor, device, team.Owner)
	if err != nil {
		t.Fatalf("removing Ana following the signed handoff: %v", err)
	}
	state, err := device.Follower().Client().WaitFor(ctx, removed.GetVersion())
	if err != nil || state == nil || state.Member(team.Owner.MemberId) != nil ||
		state.Member(successor.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
		state.SidecarRow(creatorId).GetRevokedAt() != removed.GetVersion() {
		t.Fatalf("Cleo did not verify Ana's signed departure: %v", err)
	}
	if model.GetNetworkMember(ctx, server.Id(team.Owner.MemberId)) != nil {
		t.Fatal("the server still holds Ana in the Team after departure")
	}
	userRecoveryWait(ctx, t, "the departed creator's group address to end", func() (bool, error) {
		aliases, err := mail.Aliases(ctx)
		return err == nil && !slices.ContainsFunc(aliases, func(alias *sidecar.MailAddressLookup) bool {
			return alias.Address == address && alias.Known
		}), err
	})
}
