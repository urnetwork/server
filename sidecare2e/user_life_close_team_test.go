//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life4TeamPath = "studio/rota.txt"
	life4TeamText = "Ana opens the studio on weekdays, and Ben at the weekend.\n"
)

// What Ana's Team runs besides its site: a repo both Owners read, and a private address on Ben's device that Ana's
// dials.
type life4Team struct {
	*merge6Team
	ben       *WorldTeamMember
	anaDevice *sidecart3.T3Device
	benDevice *sidecart3.T3Device
	repoId    sidecar.Id
	listener  *sidecar.SocketListener
}

// LIFE-4's deletion of a Team. Ana confirms the deletion of the Team she and Ben own, and Ben stops her: he signs her out
// of its Owners before she confirms, which is the one way a co-Owner has (QD-2014 gives a deletion no window to stop it
// in). Everything of the Team works on. Later Ben deletes it himself. Its site, private address, files, device
// identities and compute account end with it, its devices are gone after their window, both people keep their sign-ins and
// Ben his own network. Bea's Team never notices.
func TestE2eUserLife4TeamDeletion(t *testing.T) {
	runMerge6For(t, qualifyUserReviewOn(t, "LIFE-4 team", userVariantHosted, 2), func(ctx context.Context, t testing.TB, world *merge6World, qualification *userReviewQualification) {
		bea := world.bea
		team := newLife4Team(ctx, t, world)
		defer team.listener.Close()
		ana, ben := team.Owner, team.ben
		anaId, beaId := sidecar.Id(team.NetworkId), sidecar.Id(bea.NetworkId)
		team.requireRunning(ctx, t, world, "before any deletion")
		anaBefore, beaBefore := merge6Rows(ctx, anaId), merge6Rows(ctx, beaId)
		versionBefore, _ := world.hostMap(ctx, t)
		stateBefore := world.accountState(ctx, t, anaId)

		// Ben stops the deletion Ana is about to confirm
		if _, err := team.FileStatement(ctx, team.benDevice, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Owners: [][]byte{ben.MemberId.Bytes()}, Threshold: 1,
		}); err != nil {
			t.Fatalf("Ben could not sign Ana out of the Owners: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		if status, result := world.deleteTeamBy(ctx, t, team.merge6Team, ana, team.networkName); status != http.StatusForbidden {
			t.Fatalf("Ana, whom Ben stopped, was answered HTTP %d, %+v", status, result)
		}
		// nor does an Owner's confirmation of another Team's name delete this one
		if status, result := world.deleteTeamBy(ctx, t, team.merge6Team, ben, bea.networkName); status != http.StatusForbidden {
			t.Fatalf("Ben's confirmation of another Team's name was answered HTTP %d, %+v", status, result)
		}
		if model.IsNetworkDeleted(ctx, team.NetworkId) || model.IsNetworkDeleted(ctx, bea.NetworkId) {
			t.Fatal("a refused deletion deleted a Team")
		}
		if after := merge6Rows(ctx, anaId); !maps.EqualFunc(after, anaBefore, slices.Equal[[]string]) {
			t.Errorf("the refused deletions changed the Team's rows from %v to %v", anaBefore, after)
		}
		if state := world.accountState(ctx, t, anaId); state != stateBefore || state == computemodel.ComputeAccountStateClosed {
			t.Errorf("the refused deletions moved the Team's compute account from %s to %s", stateBefore, state)
		}
		userTeam9ReadCleanupTask(ctx, t, team.NetworkId, nil)
		team.requireRunning(ctx, t, world, "after the stopped deletion")
		qualification.checkpoint(t, world.World)

		clients, active := userLife4ClientCounts(ctx, t, team.NetworkId)
		if clients < 3 || active != clients {
			t.Fatalf("the Team has %d clients, %d of them active", clients, active)
		}
		ownerOfRecord := life4OwnerOfRecord(ctx, t, team.NetworkId)
		team.expectUnansweredSessions(t, world)
		if status, result := world.deleteTeamBy(ctx, t, team.merge6Team, ben, team.networkName); status != http.StatusOK || result.Error != nil || !model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatalf("Ben could not delete the Team: %d %+v", status, result)
		}
		team.requireGone(ctx, t, world, versionBefore)
		// Ana made the Team of her own network (owner decision 934), so that network is what ended, and she keeps her sign-in
		if ana.PersonalNetworkId != team.NetworkId || ben.PersonalNetworkId == team.NetworkId {
			t.Fatal("the Team is not Ana's converted network alone")
		}
		if model.IsNetworkDeleted(ctx, ben.PersonalNetworkId) {
			t.Error("the Team's deletion took Ben's own network")
		}
		for _, person := range []*WorldTeamMember{ana, ben} {
			if model.GetNetworkUser(ctx, person.UserId) == nil {
				t.Errorf("the Team's deletion took %s's sign-in", person.Name)
			}
			if model.GetNetworkMember(ctx, server.Id(person.MemberId)) != nil {
				t.Errorf("%s is still a member of the deleted Team", person.Name)
			}
		}
		deleted := userTeam9ReadCleanupTask(ctx, t, team.NetworkId, &model.DeletedNetwork{NetworkId: team.NetworkId, UserIds: []server.Id{ownerOfRecord}})
		checkUserTeam9Retention(ctx, t, deleted, clients, false)

		if after := merge6Rows(ctx, beaId); !maps.EqualFunc(after, beaBefore, slices.Equal[[]string]) {
			t.Errorf("the deletion changed Bea's rows from %v to %v", beaBefore, after)
		}
		bea.site.visit(t, ctx, world.stack)
	})
}

// Makes Ben a second Owner of Ana's Team, with a device of his own that reads the Team's repo and listens at the
// Team's private address.
func newLife4Team(ctx context.Context, t testing.TB, world *merge6World) *life4Team {
	t.Helper()
	settings := world.stack.settings
	self := &life4Team{merge6Team: world.ana, anaDevice: world.ana.Owner.Devices()[0]}
	person, err := world.NewPerson(ctx, "life-close-ben")
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := self.Invite(ctx, self.Owner, self.anaDevice, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invitation.invite.Erase()
	if self.ben, err = self.Accept(ctx, person, invitation); err != nil {
		t.Fatal(err)
	}
	if _, err := self.AdmitMember(ctx, self.anaDevice, self.ben); err != nil {
		t.Fatal(err)
	}
	devices, err := self.AddMemberDevices(ctx, self.ben, invitation, 1)
	if err != nil {
		t.Fatal(err)
	}
	self.benDevice = devices[0]
	if _, err := self.FileStatement(ctx, self.anaDevice, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
		Owners: [][]byte{self.Owner.MemberId.Bytes(), self.ben.MemberId.Bytes()}, Threshold: 1,
	}); err != nil {
		t.Fatalf("Ana could not make Ben an Owner: %v", err)
	}
	if err := self.AwaitServerRole(ctx, self.ben, model.NetworkMemberRoleOwner); err != nil {
		t.Fatal(err)
	}
	self.ben.Root = userTeam9NetworkSwitch(ctx, t, world.T3().Api(), self.WorldTeam, self.ben)

	repo, err := self.CreateRepo(ctx, self.anaDevice, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	self.repoId = repo.RepoId()
	if _, err := self.Grant(ctx, self.anaDevice, self.repoId, self.ben.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	capture := world.closing.currentCapture()
	world.closing.Plant(capture, "Team's rota", life4TeamText)
	world.closing.Plant(capture, "Team's rota's path", life4TeamPath)
	if err := worldKeysWrite(ctx, self.anaDevice, self.repoId, life4TeamPath, []byte(life4TeamText)); err != nil {
		t.Fatalf("write the Team's rota: %v", err)
	}
	world.closing.Screens().Showed(self.anaDevice.Name, "the Team's rota", life4TeamPath+": "+life4TeamText)
	self.listener = openUserTeam9Socket(ctx, t, world.World, self.WorldTeam, self.anaDevice, self.benDevice,
		settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife)))
	if err := world.StartSockets(ctx, self.anaDevice); err != nil {
		t.Fatal(err)
	}
	return self
}

// Requires that the Team's site, file, private address and devices all serve.
func (self *life4Team) requireRunning(ctx context.Context, t testing.TB, world *merge6World, when string) {
	t.Helper()
	self.site.visit(t, ctx, world.stack)
	for _, device := range []*sidecart3.T3Device{self.anaDevice, self.benDevice} {
		if err := worldKeysRead(ctx, device, self.repoId, life4TeamPath, []byte(life4TeamText)); err != nil {
			t.Fatalf("%s %s: %v", device.Name, when, err)
		}
		requireUserLife4Identity(ctx, t, world.T3().Api(), device.Sidecar().Identity().SidecarId, device.Bearer(), true)
	}
	visitUserTeam9Socket(ctx, t, self.anaDevice, self.listener)
}

// Accounts for the edge and a device that still ask a device of the deleted Team for a session, which no contract is
// signed for any more. Only the two devices this case reaches after the deletion count.
func (self *life4Team) expectUnansweredSessions(t testing.TB, world *merge6World) {
	t.Helper()
	expectLife4UnansweredSessions(t, world.closing, "the deleted Team",
		self.site.publisher.Device.Sidecar().Identity().ClientId, self.benDevice.Sidecar().Identity().ClientId)
}

// Accounts for peers that still ask the devices with these clients for a session. They are a deleted account's, which
// no contract is signed for any more.
func expectLife4UnansweredSessions(t testing.TB, closing *caseClose, account string, clientIds ...sidecar.Id) {
	t.Helper()
	ids := []string{}
	for _, id := range clientIds {
		ids = append(ids, id.String())
	}
	gone := "(" + strings.Join(ids, "|") + ")"
	for _, end := range [][2]string{
		{"a session with a device of " + account + " was still being opened",
			`\[tls\]` + caseRedisId + ` client c=false ` + gone + ` completeHandshake failed: (tls handshake timeout after 1m0s|context canceled)$`},
		{"there was still something to send a device of " + account,
			`\[s\]` + caseRedisId + `->\[\]\.\.\.` + gone + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
	} {
		if err := closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, 2*len(ids)); err != nil {
			t.Fatal(err)
		}
	}
}

// Requires that nothing of the Team serves any more: its site at the edge, its host in the custom-host map, its domain
// and certificate account, its private address, its hosted file, its devices' identities and its compute account.
func (self *life4Team) requireGone(ctx context.Context, t testing.TB, world *merge6World, versionBefore uint64) {
	t.Helper()
	settings, networkId := world.stack.settings, sidecar.Id(self.NetworkId)
	awaitQuotaDowngradeTlsRefusal(t, ctx, world.World, self.host, dnsCertsSpkiSha256(self.site.leaf), []byte(settings.TlsRequest), settings.Tls)
	if version, hosts := world.hostMap(ctx, t); version <= versionBefore || slices.Contains(hosts, self.host) || !slices.Contains(hosts, world.bea.host) {
		t.Errorf("the custom-host map went from version %d to %d with %v", versionBefore, version, hosts)
	}
	rows := merge6Rows(ctx, networkId)
	for _, table := range append(slices.Clone(merge6GoneTables), "network_domain") {
		if len(rows[table]) != 0 {
			t.Errorf("%d %s rows outlive the Team", len(rows[table]), table)
		}
	}
	if state := world.accountState(ctx, t, networkId); state != computemodel.ComputeAccountStateClosed {
		t.Errorf("the Team's compute account is %s, want closed", state)
	}
	api := world.T3().Api()
	for _, device := range []*sidecart3.T3Device{self.anaDevice, self.benDevice, self.site.publisher.Device} {
		requireUserLife4Identity(ctx, t, api, device.Sidecar().Identity().SidecarId, device.Bearer(), false)
	}
	for _, device := range []*sidecart3.T3Device{self.anaDevice, self.benDevice} {
		client, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		requireUserLife4ReadRefused(ctx, t, api, device, client.Repo(self.repoId), life4TeamPath)
	}
	refuseUserTeam9Socket(ctx, t, self.anaDevice)
}

// The user a Team's network row belongs to, who is nobody's sign-in and goes with the Team.
func life4OwnerOfRecord(ctx context.Context, t testing.TB, networkId server.Id) (userId server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&userId))
	})
	if row := model.GetNetworkUser(ctx, userId); row == nil || row.AuthType != string(model.AuthTypeTeamOwnerOfRecord) {
		t.Fatal("the Team does not belong to an owner of record")
	}
	return userId
}
