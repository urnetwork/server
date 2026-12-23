//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-1's hosted invitation path, with a local mailbox and adapters for the app's invitation
// and team management UI. The API, SDK enrollment, signed configuration, EVS and GKM run in the World.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Ana creates a team. Ben and Cleo each accept a delivered invitation, enroll their own phone,
// and follow the same signed configuration. Cleo opens a shared file she finds in the team directory.
func TestE2eUserTeam1HostedInvitations(t *testing.T) {
	runUserTeam1HostedInvitations(t, false)
}

// The newly invited Admin issues the returning member's invitation and
// authenticates her first device on her new membership.
func TestE2eUserTeam1(t *testing.T) {
	runUserTeam1HostedInvitations(t, true)
}

func runUserTeam1HostedInvitations(t *testing.T, adminReturn bool) {
	var stock *userTeam1StockRun
	if adminReturn {
		stock = newUserTeam1StockRun(t)
	}
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
		})
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "first-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.Grants = []string{
			`{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}`,
		}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create Ana's team", err, nil)
		}
		if tier := model.NetworkTierOf(ctx, team.NetworkId); tier != model.NetworkTierTeam {
			t.Fatalf("created network has tier %s", tier)
		}
		ana := team.Owner.Devices()[0]

		// Mail delivery keeps the full link in this process. The real accept handler receives the bearer.
		mailbox := map[string]string{}
		var wireLock sync.RWMutex
		invitedRoles := map[string]model.NetworkMemberRole{}
		rememberDelivery := func(invite *WorldTeamInvite) {
			t.Helper()
			wantRole, ok := model.NetworkMemberRoleOfBridge(invite.Role)
			if !ok {
				t.Fatal("the delivered link does not name a Team role")
			}
			t.Cleanup(invite.invite.Erase)
			mailbox[invite.Email] = invite.Link
			wireLock.Lock()
			invitedRoles[invite.invite.Bearer()] = wantRole
			wireLock.Unlock()
		}
		issue := func(person *WorldPerson, role bridge.MemberRole) *WorldTeamInvite {
			t.Helper()
			invite, err := team.Invite(ctx, team.Owner, ana, person.Email, role)
			if err != nil {
				t.Fatalf("invite %s to the team: %v", person.Name, err)
			}
			rememberDelivery(invite)
			return invite
		}
		deliver := func(name string, role bridge.MemberRole) (*WorldPerson, *WorldTeamInvite) {
			t.Helper()
			person, err := world.NewPerson(ctx, name)
			if err != nil {
				t.Fatalf("create %s's account: %v", name, err)
			}
			return person, issue(person, role)
		}
		benPerson, benInvite := deliver("ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
		cleoPerson, cleoInvite := deliver("cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if len(mailbox) != 2 || benInvite.InviteId == cleoInvite.InviteId {
			t.Fatal("the invitations did not address two different recipients")
		}

		var acceptRequests atomic.Int32
		api := world.T3().Api()
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			if request.Method != http.MethodPost || request.URL.Path != "/network/member-invite-accept" {
				return serve()
			}
			var args model.AcceptNetworkMemberInviteArgs
			decoder := json.NewDecoder(request.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&args); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || request.URL.RawQuery != "" {
				return nil, errors.New("the invitation accept body must carry only the bearer")
			}
			wireLock.RLock()
			invitedRole := invitedRoles[args.InviteBearer]
			wireLock.RUnlock()
			if invitedRole == "" {
				return nil, errors.New("the invitation accept body must carry only the bearer")
			}
			acceptRequests.Add(1)
			reply, err := serve()
			if err != nil {
				return nil, err
			}
			defer reply.Body.Close()
			body, err := io.ReadAll(reply.Body)
			if err != nil {
				return nil, err
			}
			var result model.AcceptNetworkMemberInviteResult
			if err := json.Unmarshal(body, &result); err != nil || (result.Error == nil && result.InvitedRole != invitedRole) {
				return nil, errors.New("the invitation accept response did not confirm the invited role")
			}
			reply.Body = io.NopCloser(bytes.NewReader(body))
			return reply, nil
		})
		defer api.SetApiHook(nil)
		userTeam1InviteRefusal(t, ctx, world, benPerson, cleoInvite, "The invite is for another email address.")
		expiredPerson, expiredInvite := deliver("eli", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		// The live accept handler uses wall time. Give only this fixture invite
		// an elapsed deadline, then let the API consume it as expired.
		server.Tx(ctx, func(tx server.PgTx) {
			result := server.RaisePgResult(tx.Exec(ctx, `UPDATE network_invite SET expire_time=$2 WHERE invite_id=$1`,
				server.Id(expiredInvite.InviteId), server.NowUtc().Add(-time.Second)))
			if result.RowsAffected() != 1 {
				t.Fatal("the expired fixture did not name one invitation")
			}
		})
		userTeam1InviteRefusal(t, ctx, world, expiredPerson, expiredInvite, "The invite expired.")
		userTeam1InviteRefusal(t, ctx, world, expiredPerson, expiredInvite, "The invite is not valid.")
		accept := func(person *WorldPerson, invitation *WorldTeamInvite) (*WorldTeamMember, *sidecar.MemberInvite) {
			t.Helper()
			received, err := sidecar.ParseMemberInvite(mailbox[person.Email], nil)
			if err != nil || received.InviteId() != invitation.InviteId || received.Fragment() == nil {
				t.Fatalf("%s could not open the delivered invitation: %v", person.Name, err)
			}
			t.Cleanup(received.Erase)
			recipientInvite := *invitation
			recipientInvite.invite = received
			member, err := team.Accept(ctx, person, &recipientInvite)
			if err != nil {
				t.Fatalf("%s accepts the invitation: %v", person.Name, err)
			}
			if _, err := team.AdmitMember(ctx, ana, member); err != nil {
				t.Fatalf("Ana admits %s as a member: %v", person.Name, err)
			}
			status, answer, err := api.Call(ctx, http.MethodPost, "/auth/network-switch", person.PersonalRoot,
				&controller.NetworkSwitchArgs{NetworkId: team.NetworkId})
			if err != nil || status != http.StatusOK {
				t.Fatalf("%s signs in to the team: HTTP %d, %v", person.Name, status, err)
			}
			var switched controller.NetworkSwitchResult
			if err := json.Unmarshal(answer, &switched); err != nil || switched.Error != nil || switched.ByJwt == "" ||
				switched.NetworkId == nil || *switched.NetworkId != team.NetworkId ||
				switched.MemberId == nil || sidecar.Id(*switched.MemberId) != member.MemberId {
				t.Fatalf("%s's switch did not mint a credential for the invited membership: %v", person.Name, err)
			}
			member.Root = "Bearer " + switched.ByJwt
			return member, received
		}
		ben, benLink := accept(benPerson, benInvite)
		cleo, cleoLink := accept(cleoPerson, cleoInvite)
		if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
			t.Fatalf("Ana gives Ben his invited Admin role: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatalf("Ben's Admin role reaches the server: %v", err)
		}

		benPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(ben.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer benPhone.close(t)
		benConfig, _ := admitUserTeam1Phone(ctx, t, team, ben, benInvite, benLink, benPhone, nil)
		cleoPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(cleo.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer cleoPhone.close(t)
		cleoConfig, _ := admitUserTeam1Phone(ctx, t, team, cleo, cleoInvite, cleoLink, cleoPhone, nil)
		if benPhone.app.GetSidecarId().String() == cleoPhone.app.GetSidecarId().String() {
			t.Fatal("Ben and Cleo's phones share a device identity")
		}

		// The link used twice (§7.5): Cleo's own sign-in, run again, hears of the same membership, and a spent link
		// admits nobody else.
		userTeam1InviteAgain(t, ctx, world, cleoPerson, cleoInvite, cleo)
		userTeam1InviteRefusal(t, ctx, world, expiredPerson, cleoInvite, "The invite is not valid.")
		if acceptRequests.Load() != 7 {
			t.Fatal("the API did not receive the expected seven bearer-only requests")
		}
		requireUserTeam1Roles(ctx, t, world, team, ben, cleo, cleoConfig.State(), model.NetworkMemberRoleMember, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if seats := model.CountTeamSeats(ctx, team.NetworkId, server.NowUtc()); seats != 3 {
			t.Fatalf("the Team seat meter counted %d seats for the three enrolled members", seats)
		}

		repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create Ana's shared repo: %v", err)
		}
		repoId := repo.RepoId()
		grant, err := team.Grant(ctx, ana, repoId, cleo.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil {
			t.Fatalf("grant Cleo the shared repo: %v", err)
		}
		if _, err := cleoConfig.WaitFor(ctx, grant.GetVersion()); err != nil {
			t.Fatalf("Cleo follows the repo grant: %v", err)
		}
		const path = "team/welcome.txt"
		const welcome = "Welcome to Ana's team."
		ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(welcome), Size: int64(len(welcome))})
		if err != nil || ack == nil {
			t.Fatalf("Ana writes to the shared repo: %v", err)
		}

		anaEvs, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		anaCore := ana.Sidecar()
		anaConfig := ana.Follower().Client()
		anaRecord, err := anaCore.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := anaRecord.BindMemberReplica(anaConfig, anaEvs); err != nil {
			t.Fatalf("bind Ana's record to real EVS: %v", err)
		}
		anaDirectory := bindUserTeam1Directory(t, anaCore, anaEvs, anaConfig)
		announcement, err := anaDirectory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{RepoId: repoId, DisplayName: "Welcome", Confirmed: true})
		if err != nil {
			t.Fatalf("Ana announces the shared repo: %v", err)
		}
		if announcement.Entry != nil {
			if err := anaRecord.Flush(ctx); err != nil {
				t.Fatalf("publish Ana's directory announcement: %v", err)
			}
		}
		cleoCore := cleoPhone.app.Core()
		cleoReplica := cleoCore.MemberReplica()
		if cleoReplica == nil {
			t.Fatal("Cleo's phone has no verified member replica")
		}
		bindUserTeam1Directory(t, cleoCore, cleoReplica.Evs(), cleoConfig)
		directory := cleoPhone.app.GetDirectory()
		if directory == nil || directory.GetRepoId() == nil || directory.GetRepoId().String() != team.DirectoryId().String() {
			t.Fatal("Cleo's SDK directory does not identify the team's directory repo")
		}
		discovered := awaitUserTeam1Repo(ctx, t, directory, repoId, ana.Sidecar().Identity().SidecarId)
		evs := cleoPhone.app.GetEvs()
		if evs == nil {
			t.Fatal("Cleo's phone has no EVS client")
		}
		userTeam1AwaitReadable(ctx, t, cleoReplica.Evs().Repo(repoId), path, ack.PathVersion)
		opened := userFindRead(ctx, t, evs, discovered, path, int64(ack.PathVersion))
		if string(opened.Data) != welcome || opened.SignerSidecarId == nil || opened.SignerSidecarId.String() != ana.Sidecar().Identity().SidecarId.String() {
			t.Fatal("Cleo did not read Ana's signed welcome file from the discovered repo")
		}
		stock.checkEvs(ctx, t, world, userTeam1WelcomeRead, cleoReplica.Evs().Repo(repoId), path, welcome, ack, anaCore.Identity().SidecarId)
		userTeam1PrivateRepos(ctx, t, ana, anaEvs, benPhone, benConfig, cleo, cleoPhone, cleoConfig)
		oldKey, err := worldKeysAwaitGeneration(ctx, ana, repoId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}

		pin := changeUserTeam1Role(ctx, t, world, team, benPhone.app.Core(), benConfig, cleo.MemberId)
		if _, err := benConfig.WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("Ben follows the role he signed: %v", err)
		}
		cleoState, err := cleoConfig.WaitFor(ctx, pin.GetVersion())
		if err != nil {
			t.Fatalf("Cleo follows the role Ben signed: %v", err)
		}
		if err := team.AwaitServerRole(ctx, cleo, model.NetworkMemberRoleAuditor); err != nil {
			t.Fatalf("Cleo's Auditor role reaches the server: %v", err)
		}
		requireUserTeam1Roles(ctx, t, world, team, ben, cleo, cleoState, model.NetworkMemberRoleAuditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR)
		if seats := model.CountTeamSeats(ctx, team.NetworkId, server.NowUtc()); seats != 2 {
			t.Fatalf("the Team seat meter counted %d seats after Cleo became Auditor", seats)
		}

		oldIdentity := cleoCore.Identity()
		removed, err := team.RemoveMember(ctx, ben, ana, cleo)
		if err != nil {
			t.Fatalf("remove Cleo through the Team API and signed log: %v", err)
		}
		state, err := benConfig.WaitFor(ctx, removed.GetVersion())
		if err != nil || state == nil || state.Member(cleo.MemberId) != nil || state.SidecarRow(oldIdentity.SidecarId).GetRevokedAt() == 0 ||
			model.GetNetworkMember(ctx, server.Id(cleo.MemberId)) != nil || model.GetNetworkClient(ctx, server.Id(oldIdentity.ClientId)) != nil {
			t.Fatalf("Cleo's prior member and device survived removal: %v", err)
		}
		userTeam1DeadNetworkCredential(t, ctx, world, cleo.Root)
		const rotationBody = "A Team file written after the former reader left."
		const rotationPath = "team/rotation.txt"
		rotation, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: rotationPath, Content: strings.NewReader(rotationBody), Size: int64(len(rotationBody)),
		})
		if err != nil || rotation == nil {
			t.Fatalf("the live owner cannot write after removing the old reader: %v", err)
		}
		newKey, err := worldKeysAwaitGeneration(ctx, ana, repoId, oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || newKey.Auth().GetVersion() < removed.GetVersion() || bytes.Equal(newKey.Commitment(), oldKey.Commitment()) {
			t.Fatalf("the shared repo's new reader generation does not cover the signed removal: %v", err)
		}

		stock.checkEvs(ctx, t, world, userTeam1RotationRead, anaEvs.Repo(repoId), rotationPath, rotationBody, rotation, anaCore.Identity().SidecarId)

		var returnInvite *WorldTeamInvite
		var fileAdmission func(*protocol.SidecarAdmit) *bridge.AuthPin
		var admissionHash [sha256.Size]byte
		if adminReturn {
			benCore := benPhone.app.Core()
			returnInvite = issueUserTeam1AdminInvite(ctx, t, world, team, ben, benCore, benConfig, cleoPerson.Email)
			rememberDelivery(returnInvite)
			fileAdmission = func(admit *protocol.SidecarAdmit) *bridge.AuthPin {
				var pin *bridge.AuthPin
				pin, admissionHash = fileUserTeam1SdkStatement(ctx, t, world, team, benCore, benConfig, bridge.SignedType_SIGNED_SIDECAR_ADMIT,
					func(header *bridge.StatementHeader) proto.Message {
						admit.Header = header
						return admit
					})
				return pin
			}
		} else {
			returnInvite = issue(cleoPerson, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		}
		if returnInvite.InviteId == cleoInvite.InviteId {
			t.Fatal("the returning member did not receive a fresh invitation")
		}
		returning, returnLink := accept(cleoPerson, returnInvite)
		if returning.MemberId == cleo.MemberId || returning.UserId != cleo.UserId {
			t.Fatal("Cleo's new invitation did not establish a new membership for the same person")
		}
		newPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(returning.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer newPhone.close(t)
		newConfig, admission := admitUserTeam1Phone(ctx, t, team, returning, returnInvite, returnLink, newPhone, fileAdmission)
		if newPhone.app.Core().Identity().SidecarId == oldIdentity.SidecarId {
			t.Fatal("Cleo's new phone reused the revoked device identity")
		}
		if adminReturn {
			verifyUserTeam1AdminAdmission(ctx, t, anaConfig, newConfig, admission, admissionHash, returning, newPhone, returnLink)
		}
		regrant, err := team.Grant(ctx, ana, repoId, returning.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil {
			t.Fatal(err)
		}
		newState, err := newConfig.WaitFor(ctx, regrant.GetVersion())
		if err != nil {
			t.Fatal(err)
		}
		requireUserTeam1Roles(ctx, t, world, team, ben, returning, newState, model.NetworkMemberRoleMember, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		newIdentity := newPhone.app.Core().Identity()
		newRow := newState.SidecarRow(newIdentity.SidecarId)
		if newRow == nil || !bytes.Equal(newRow.GetMemberId(), returning.MemberId.Bytes()) || newRow.GetRevokedAt() != 0 {
			t.Fatal("the signed state does not name the returning membership's live phone")
		}
		newAcl, err := newState.Acl()
		if err != nil {
			t.Fatal(err)
		}
		for _, audience := range []sidecar.AclTokenAudience{sidecar.AclTokenAudienceEvs, sidecar.AclTokenAudienceGkm} {
			access := newAcl.EvsAccess(sidecar.AclSidecarSubject(newIdentity.SidecarId), repoId, audience, server.NowUtc())
			if !access.Rights.Has(sidecar.AclEvsRead) || access.Rights.Has(sidecar.AclEvsWrite) {
				t.Fatalf("the returning phone did not receive the signed reader grant at %v", audience)
			}
		}
		t.Logf("Cleo returned as member %s with device %s and reader rights at signed version %d; the owner holds generation %d",
			returning.MemberId, newIdentity.SidecarId, regrant.GetVersion(), newKey.Generation())
		const latestPath, latestBody = "team/returned.txt", "Welcome back to the team."
		latest, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: latestPath, Content: strings.NewReader(latestBody), Size: int64(len(latestBody))})
		if err != nil || latest == nil {
			t.Fatalf("Ana writes a new file after rotating the repo: %v", err)
		}
		newReplica := newPhone.app.Core().MemberReplica()
		if newReplica == nil || newReplica.Evs() == nil {
			t.Fatal("the returning phone has no member EVS replica")
		}
		userTeam1AwaitReadable(ctx, t, newReplica.Evs().Repo(repoId), latestPath, latest.PathVersion)
		if read := userFindRead(ctx, t, newPhone.app.GetEvs(), discovered, latestPath, int64(latest.PathVersion)); string(read.Data) != latestBody || read.SignerSidecarId == nil || read.SignerSidecarId.String() != ana.Sidecar().Identity().SidecarId.String() {
			t.Fatal("Cleo's new membership could not read the freshly shared file")
		}
		userTeam1DeadNetworkCredential(t, ctx, world, cleo.Root)
		stock.checkEvs(ctx, t, world, userTeam1ReturnedRead, newReplica.Evs().Repo(repoId), latestPath, latestBody, latest, anaCore.Identity().SidecarId)
		userTeam1RefusedRead(ctx, t, cleoReplica.Evs().Repo(repoId), latestPath, "Cleo's revoked phone")
		if acceptRequests.Load() != 7 {
			t.Fatal("the returning phone did not bring the expected seventh bearer-only accept request")
		}
		if stock != nil {
			if world.Block(WorldBlockEvs).RunCount() != 1+stock.cuts || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatal("the hosted block run counts do not match the verified EVS outage count")
			}
			stock.completed = true
		}
	})
}

const (
	userTeam1WelcomeRead  = "shared-welcome"
	userTeam1RotationRead = "owner-rotation"
	userTeam1ReturnedRead = "returning-welcome"
)

type userTeam1StockRun struct {
	checkpoint  string
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func newUserTeam1StockRun(t *testing.T) *userTeam1StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("TEAM-1 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	run := &userTeam1StockRun{}
	chaos := chaosMode == "1"
	wantCuts := 0
	if chaos {
		run.checkpoint = [...]string{userTeam1WelcomeRead, userTeam1RotationRead, userTeam1ReturnedRead}[seed%3]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if extra := run.storeFaults.Load(); !run.completed || run.cuts != wantCuts || extra != 0 {
			t.Fatalf("TEAM-1 completed=%t, verified EVS outages=%d (want %d), store faults=%d", run.completed, run.cuts, wantCuts, extra)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-1","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`, leg, variant, seedText, chaos, run.cuts)
	})
	return run
}

// Exercises the same enrolled reader and acknowledged signed file through the
// World load balancer before, during and after a real hosted EVS restart.
func (run *userTeam1StockRun) checkEvs(ctx context.Context, t testing.TB, world *World, checkpoint string,
	repo *sidecar.EvsRepo, path, body string, ack *sidecar.EvsWriteResult, signer sidecar.Id,
) {
	t.Helper()
	if run == nil || run.checkpoint != checkpoint {
		return
	}
	if run.cuts != 0 {
		t.Fatal("the scheduled TEAM-1 checkpoint has already completed an EVS outage")
	}
	args := &sidecar.EvsReadArgs{Path: path, Version: ack.PathVersion, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadVersion(readCtx, args, &content)
		return info, content.String(), err
	}
	check := func() *sidecar.EvsFileInfo {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || content != body || info.Path != path ||
			info.Version != ack.PathVersion || info.CommitVersion != ack.Version ||
			info.PushId != ack.PushId || info.SignerSidecarId != signer {
			t.Fatalf("%s did not open the acknowledged signed file through its enrolled reader: %v", checkpoint, err)
		}
		return info
	}
	before := check()
	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("%s could not stop its hosted EVS block: %v", checkpoint, err)
	}
	info, content, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("%s did not observe a retryable EVS HTTP 503 with no file or bytes: %v", checkpoint, err)
	}
	if _, serving := block.Status(); serving || block.RunCount() != runs {
		t.Fatalf("%s did not witness the EVS outage on the stopped run", checkpoint)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("%s could not restart its hosted EVS block: %v", checkpoint, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatalf("%s did not restart exactly one hosted EVS run", checkpoint)
	}
	after := check()
	if after.RefId != before.RefId {
		t.Fatalf("%s recovered a different signed ref", checkpoint)
	}
	run.cuts++
	t.Logf("TEAM-1 %s observed a retryable EVS HTTP 503 with no file or bytes and reopened the acknowledged signed file", checkpoint)
}

// The grant has reached the verified state. The encrypted repo key arrives on the separate GKM path.
func userTeam1AwaitReadable(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, version uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, Version: version}, io.Discard)
		if err == nil {
			if file == nil || file.Version != version {
				t.Fatal("the phone read a different file version")
			}
			return
		}
		if !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("the phone could not read its granted file: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the phone did not receive the shared repo key: %v (%v)", err, ctx.Err())
		case <-poll.C:
		}
	}
}

func userTeam1InviteRefusal(t testing.TB, ctx context.Context, world *World, person *WorldPerson, invite *WorldTeamInvite, message string) {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/member-invite-accept", person.PersonalRoot,
		&model.AcceptNetworkMemberInviteArgs{InviteBearer: invite.invite.Bearer()})
	if err != nil || status != http.StatusOK {
		t.Fatalf("the invitation accept route returned HTTP %d: %v", status, err)
	}
	var result model.AcceptNetworkMemberInviteResult
	if err := json.Unmarshal(answer, &result); err != nil || result.Error == nil || result.Error.Message != message ||
		result.MemberId != nil || result.NetworkId != nil {
		t.Fatalf("the invitation did not return its expected %q refusal", message)
	}
}

// The person who spent invite accepts it again and is answered the membership it made, with nothing to wait for.
func userTeam1InviteAgain(t testing.TB, ctx context.Context, world *World, person *WorldPerson, invite *WorldTeamInvite, member *WorldTeamMember) {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/member-invite-accept", person.PersonalRoot,
		&model.AcceptNetworkMemberInviteArgs{InviteBearer: invite.invite.Bearer()})
	if err != nil || status != http.StatusOK {
		t.Fatalf("the invitation accept route returned HTTP %d: %v", status, err)
	}
	var result model.AcceptNetworkMemberInviteResult
	if err := json.Unmarshal(answer, &result); err != nil || result.Error != nil || result.MemberId == nil ||
		sidecar.Id(*result.MemberId) != member.MemberId || result.WaitingForSeat {
		t.Fatalf("%s's spent invitation did not answer the membership it made: %s", person.Name, answer)
	}
}

func userTeam1DeadNetworkCredential(t testing.TB, ctx context.Context, world *World, root string) {
	t.Helper()
	// The role gate for a signed Team credential refuses once it loses its membership.
	status, _, err := world.T3().Api().Call(ctx, http.MethodGet, "/network/user", root, nil)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("the removed membership's credential returned HTTP %d, want 403: %v", status, err)
	}
}

func userTeam1RefusedRead(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, subject string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var shared bytes.Buffer
	_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &shared)
	if err == nil || ctx.Err() != nil || shared.Len() != 0 {
		t.Fatalf("%s did not receive an immediate refusal before reading any protected bytes: %v", subject, err)
	}
}

func userTeam1PrivateRepos(ctx context.Context, t testing.TB, ana *sidecart3.T3Device, anaEvs *sidecar.EvsClient,
	ben *userSdkPhone, benConfig *sidecar.ConfigClient, cleo *WorldTeamMember, phone *userSdkPhone, config *sidecar.ConfigClient) {
	t.Helper()
	cleoReplica, benReplica := phone.app.Core().MemberReplica(), ben.app.Core().MemberReplica()
	if cleoReplica == nil || benReplica == nil {
		t.Fatal("the admitted phones do not have verified member replicas")
	}
	cleoEvs, benEvs := cleoReplica.Evs(), benReplica.Evs()
	if cleoEvs == nil || benEvs == nil {
		t.Fatal("the admitted phones have no verified EVS replicas")
	}
	for _, kind := range []protocol.RepoKind{protocol.RepoKind_REPO_KIND_VAULT, protocol.RepoKind_REPO_KIND_MAILBOX} {
		repo, err := cleoEvs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: kind, OwnerMemberId: &cleo.MemberId, Confirmed: true})
		if err != nil {
			t.Fatalf("Cleo creates her %s: %v", kind, err)
		}
		const path, body = "private/example.txt", "Private to the member's consented device."
		written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
		if err != nil || written == nil {
			t.Fatalf("Cleo writes her %s: %v", kind, err)
		}
		repoId := repo.RepoId()
		sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		read := userFindRead(ctx, t, phone.app.GetEvs(), sdkRepoId, path, int64(written.PathVersion))
		if string(read.Data) != body {
			t.Fatalf("Cleo's SDK phone did not read its own %s", kind)
		}
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state, err := benConfig.WaitFor(ctx, config.Pin().GetVersion())
		if err != nil {
			t.Fatal(err)
		}
		acl, err := state.Acl()
		if err != nil {
			t.Fatal(err)
		}
		for _, admin := range []struct {
			name      string
			sidecarId sidecar.Id
			evs       *sidecar.EvsClient
		}{
			{name: "Ana", sidecarId: ana.Sidecar().Identity().SidecarId, evs: anaEvs},
			{name: "Ben", sidecarId: ben.app.Core().Identity().SidecarId, evs: benEvs},
		} {
			access := acl.EvsAccess(sidecar.AclSidecarSubject(admin.sidecarId), repoId, sidecar.AclTokenAudienceEvs, server.NowUtc())
			if access.Rights.Has(sidecar.AclEvsRead) {
				t.Fatalf("the signed state grants %s read access to Cleo's %s", admin.name, kind)
			}
			userTeam1RefusedRead(ctx, t, admin.evs.Repo(repoId), path, admin.name)
		}
	}
}

// Applies a delivered invitation to the SDK device and confirms its consent, chain and device list.
func admitUserTeam1Phone(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite,
	received *sidecar.MemberInvite, phone *userSdkPhone, fileAdmission func(*protocol.SidecarAdmit) *bridge.AuthPin,
) (*sidecar.ConfigClient, *bridge.AuthPin) {
	t.Helper()
	core := phone.app.Core()
	identity := core.Identity()
	if identity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) || core.Admitted() {
		t.Fatalf("%s's phone did not start with its own unadmitted Team identity", member.Name)
	}
	fragment := received.Fragment()
	issuer := invite.invite.Fragment()
	if fragment == issuer || fragment.InviterSidecarId != issuer.InviterSidecarId ||
		len(fragment.InviterIdentityKeySha256) != bridge.SigningKeyHashSize ||
		!bytes.Equal(fragment.InviterIdentityKeySha256, issuer.InviterIdentityKeySha256) ||
		!bytes.Equal(fragment.GenesisSha256, issuer.GenesisSha256) || !proto.Equal(fragment.Pin(), issuer.Pin()) {
		t.Fatalf("%s received a different invitation authority than the issuer used", member.Name)
	}
	join := &sidecar.MemberInviteJoin{
		NetworkId:         sidecar.Id(team.NetworkId),
		InviteId:          invite.InviteId,
		SidecarId:         identity.SidecarId,
		IdentityPublicKey: identity.IdentityPublicKey,
		MemberId:          member.MemberId,
	}
	mac, err := fragment.JoinMac(join)
	if err != nil {
		t.Fatalf("%s's phone prepares its invitation join: %v", member.Name, err)
	}
	if err := sidecar.VerifyMemberInviteJoin(issuer, join, mac); err != nil {
		t.Fatalf("the inviter verifies %s's invitation join: %v", member.Name, err)
	}
	if err := core.TrustFirstUse(fragment.GenesisSha256); err != nil {
		t.Fatalf("the invitation adapter could not pin %s's expected genesis: %v", member.Name, err)
	}
	otherGenesis := bytes.Clone(fragment.GenesisSha256)
	otherGenesis[0] ^= 1
	if err := core.TrustFirstUse(otherGenesis); !errors.Is(err, sidecar.ErrSidecarAnchorMismatch) {
		t.Fatalf("%s's sidecar did not refuse a different genesis after pinning: %v", member.Name, err)
	}
	admit := &protocol.SidecarAdmit{
		NetworkId:         join.NetworkId.Bytes(),
		SidecarId:         join.SidecarId.Bytes(),
		IdentityPublicKey: join.IdentityPublicKey,
		IdentityAlg:       model.SidecarIdentityAlgDouble,
		MemberId:          join.MemberId.Bytes(),
		Capabilities:      uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED),
	}
	var pin *bridge.AuthPin
	if fileAdmission == nil {
		pin, err = team.FileStatement(ctx, invite.Inviter, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit)
		if err != nil {
			t.Fatalf("the Owner admits %s's first phone: %v", member.Name, err)
		}
	} else {
		pin = fileAdmission(admit)
	}
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("%s's phone follows the team: %v", member.Name, err)
	}
	state, err := config.WaitFor(ctx, pin.GetVersion())
	if err != nil {
		t.Fatalf("%s's phone applies its admission: %v", member.Name, err)
	}
	anchor, err := core.Anchor()
	if err != nil {
		t.Fatalf("read %s's verified genesis: %v", member.Name, err)
	}
	inviteAnchor := &sidecar.SidecarAnchor{GenesisSha256: fragment.GenesisSha256, Head: fragment.Pin()}
	if err := inviteAnchor.Check(anchor.GenesisSha256, state.Pin()); err != nil || !state.OnChain(fragment.Pin()) || !state.OnChain(pin) {
		t.Fatalf("%s's phone did not verify the delivered invitation's chain: %v", member.Name, err)
	}
	acl, err := state.Acl()
	if err != nil || !acl.ConsentedFor(identity.SidecarId, member.MemberId) || acl.ConsentedFor(identity.SidecarId, team.Owner.MemberId) {
		t.Fatalf("%s's phone lacks its own member's consent: %v", member.Name, err)
	}
	approvals := phone.app.GetApprovals()
	if approvals == nil {
		t.Fatalf("%s's phone has no approvals client", member.Name)
	}
	devices := approvals.GetDevices()
	if devices == nil || devices.Len() != 1 {
		t.Fatalf("%s's approval view does not show one first device", member.Name)
	}
	device := devices.Get(0)
	if !device.This || device.State != sdk.SidecarDeviceLive || device.SidecarId == nil || device.SidecarId.String() != identity.SidecarId.String() {
		t.Fatalf("%s's approval view does not show its own live device", member.Name)
	}
	return config, pin
}

// Uses Ben's signed-in Admin account for the invite. The Admin phone's
// verified Team state supplies the separately delivered private fragment.
func issueUserTeam1AdminInvite(ctx context.Context, t testing.TB, world *World, team *WorldTeam, admin *WorldTeamMember,
	core *sidecar.Sidecar, config *sidecar.ConfigClient, email string,
) *WorldTeamInvite {
	t.Helper()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("Ben follows the Team before inviting Cleo: %v", err)
	}
	identity := core.Identity()
	state := config.State()
	if identity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) || state == nil {
		t.Fatal("Ben has no verified Team identity for the invitation")
	}
	row := state.SidecarRow(identity.SidecarId)
	acl, err := state.Acl()
	if err != nil {
		t.Fatalf("verify Ben's Team admission: %v", err)
	}
	if !core.Admitted() || !acl.ConsentedFor(identity.SidecarId, admin.MemberId) ||
		state.Member(admin.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_ADMIN ||
		!bytes.Equal(row.GetMemberId(), admin.MemberId.Bytes()) || !worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) {
		t.Fatal("Ben's Team invitation device is not the consented Admin's active phone")
	}
	anchor, err := core.Anchor()
	if err != nil {
		t.Fatalf("load Ben's verified Team anchor: %v", err)
	}
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/member-invite", admin.Root,
		&model.CreateNetworkMemberInviteArgs{
			Email: email, Role: model.NetworkMemberRoleMember, ExpireDays: team.settings.InviteExpireDays,
		})
	if err != nil || status != http.StatusOK {
		t.Fatalf("Ben issues the returning member's invite: HTTP %d, %v", status, err)
	}
	var result model.CreateNetworkMemberInviteResult
	if err := json.Unmarshal(answer, &result); err != nil || result.Error != nil || result.InviteId == nil ||
		result.ExpireTime == nil || result.InviteBearer == "" {
		t.Fatal("Ben's signed-in Admin account received no fresh invitation")
	}
	fragment, err := sidecar.NewMemberInviteFragment(anchor.GenesisSha256, state.Pin(), identity.SidecarId, identity.IdentityPublicKey)
	if err != nil {
		t.Fatalf("Ben's phone prepares the private invitation fragment: %v", err)
	}
	defer fragment.Erase()
	link, err := sidecar.FormatMemberInvite(result.InviteBearer, fragment)
	if err != nil {
		t.Fatal("Ben's phone could not combine its invite material")
	}
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil || invite.InviteId() != sidecar.Id(*result.InviteId) {
		t.Fatal("Ben's phone could not retain the issued invitation")
	}
	return &WorldTeamInvite{Email: email, Role: bridge.MemberRole_MEMBER_ROLE_MEMBER, InviteId: invite.InviteId(), Link: link, invite: invite}
}

// The Owner's independent follower and the newly enrolled phone both verify
// the same admission, made by the Admin named in the delivered invitation.
func verifyUserTeam1AdminAdmission(ctx context.Context, t testing.TB, ownerConfig, newConfig *sidecar.ConfigClient,
	pin *bridge.AuthPin, admissionHash [sha256.Size]byte, member *WorldTeamMember, phone *userSdkPhone, received *sidecar.MemberInvite,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fragment := received.Fragment()
	identity := phone.app.Core().Identity()
	for _, verifier := range []struct {
		name   string
		config *sidecar.ConfigClient
	}{
		{name: "Cleo's new phone", config: newConfig},
		{name: "Ana's Owner device", config: ownerConfig},
	} {
		state, err := verifier.config.WaitFor(ctx, pin.GetVersion())
		if err != nil || state == nil || !state.OnChain(pin) || !state.OnChain(fragment.Pin()) {
			t.Fatalf("%s did not verify the invitation and admission on the same Team chain: %v", verifier.name, err)
		}
		issuer := state.SidecarRow(fragment.InviterSidecarId)
		row := state.SidecarRow(identity.SidecarId)
		signers := row.GetAdmissionSigners()
		if issuer == nil || !worldAdmissionKeyMatchesHash(state.IdentityKey(fragment.InviterSidecarId), fragment.InviterIdentityKeySha256) ||
			len(signers) != 1 || !bytes.Equal(signers[0], fragment.InviterSidecarId.Bytes()) ||
			row.GetAdmittedAt() != pin.GetVersion() || !worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) ||
			!bytes.Equal(row.GetMemberId(), member.MemberId.Bytes()) || row.GetRevokedAt() != 0 ||
			row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) ||
			!bytes.Equal(row.GetAdmissionSha256(), admissionHash[:]) {
			t.Fatalf("%s did not verify Ben's signature on the new member's invited phone", verifier.name)
		}
	}
	t.Log("The returning phone and Owner device verified the same invitation chain and Ben's signed first-device admission.")
}

// Compares the actual admin member list and signed roles for the three accounts.
func requireUserTeam1Roles(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ben, cleo *WorldTeamMember, state *sidecar.ConfigState, cleoServerRole model.NetworkMemberRole, cleoSignedRole bridge.MemberRole) {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, http.MethodGet, "/network/members", ben.Root, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("Ben reads the team member list: HTTP %d, %v", status, err)
	}
	var members model.GetNetworkMembersResult
	if err := json.Unmarshal(answer, &members); err != nil || members.More || len(members.Members) != 3 || len(state.MemberIds()) != 3 {
		t.Fatalf("the team does not hold three members on both views: %v", err)
	}
	membersById := make(map[server.Id]*model.NetworkMemberResult, len(members.Members))
	for _, member := range members.Members {
		membersById[member.MemberId] = member
	}
	for _, expected := range []struct {
		member     *WorldTeamMember
		serverRole model.NetworkMemberRole
		signedRole bridge.MemberRole
	}{
		{member: team.Owner, serverRole: model.NetworkMemberRoleOwner, signedRole: bridge.MemberRole_MEMBER_ROLE_OWNER},
		{member: ben, serverRole: model.NetworkMemberRoleAdmin, signedRole: bridge.MemberRole_MEMBER_ROLE_ADMIN},
		{member: cleo, serverRole: cleoServerRole, signedRole: cleoSignedRole},
	} {
		listed := membersById[server.Id(expected.member.MemberId)]
		signed := state.Member(expected.member.MemberId)
		if listed == nil || listed.UserId != expected.member.UserId || listed.Role != expected.serverRole || listed.Pending ||
			signed == nil || signed.GetRole() != expected.signedRole {
			t.Fatalf("%s's server and signed roles disagree with the team role", expected.member.Name)
		}
	}
}

// Connects the app's directory reader and the owner's publisher to real EVS cards with verified member state.
func bindUserTeam1Directory(t testing.TB, core *sidecar.Sidecar, evs *sidecar.EvsClient, config *sidecar.ConfigClient) *sidecar.DirectoryClient {
	t.Helper()
	if evs == nil {
		t.Fatal("the verified member has no directory EVS client")
	}
	cards, err := sidecar.NewDirectoryEvsCards(&sidecar.DirectoryEvsCardsArgs{Client: evs})
	if err != nil {
		t.Fatal(err)
	}
	client, err := core.DirectoryClient()
	if err != nil {
		t.Fatal(err)
	}
	client.Bind(cards, func() sidecar.DirectoryAuthView { return sidecar.NewDirectoryAuthView(config.State()) })
	client.BindFormat2Gate(evs.Format2Admitted)
	return client
}

// Adapts the SDK's directory change listener for the scenario.
type userTeam1DirectoryListener func(*sdk.SidecarDirectoryPage)

// Delivers the next page to the waiting scenario.
func (self userTeam1DirectoryListener) DirectoryChanged(page *sdk.SidecarDirectoryPage) {
	self(page)
}

// Waits for Cleo's directory view to show Ana's signed repo item and returns the repo id from that view.
func awaitUserTeam1Repo(ctx context.Context, t testing.TB, directory *sdk.SidecarDirectory, repoId, ownerId sidecar.Id) *sdk.Id {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	found := make(chan *sdk.Id, 1)
	var lastMessage atomic.Value
	lastMessage.Store("")
	sub := directory.List(&sdk.SidecarDirectoryFilter{Kind: "repo", ActiveOnly: true, AllowMetered: true}, userTeam1DirectoryListener(func(page *sdk.SidecarDirectoryPage) {
		if page == nil || page.Announcements == nil {
			return
		}
		lastMessage.Store(page.Message)
		for i := range page.Announcements.Len() {
			item := page.Announcements.Get(i)
			if item.RepoId != nil && item.RepoId.String() == repoId.String() && item.SidecarId != nil && item.SidecarId.String() == ownerId.String() {
				select {
				case found <- item.RepoId:
				default:
				}
			}
		}
	}))
	defer sub.Close()
	select {
	case id := <-found:
		return id
	case <-ctx.Done():
		t.Fatalf("Cleo's directory did not show Ana's shared repo (last message %q): %v", lastMessage.Load(), ctx.Err())
		return nil
	}
}

// Uses the admitted SDK admin's signer and its genuine API-issued child credential for the role change.
func changeUserTeam1Role(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ben *sidecar.Sidecar, config *sidecar.ConfigClient, memberId sidecar.Id) *bridge.AuthPin {
	t.Helper()
	pin, _ := fileUserTeam1SdkStatement(ctx, t, world, team, ben, config, bridge.SignedType_SIGNED_MEMBER_ADMIT,
		func(header *bridge.StatementHeader) proto.Message {
			return &protocol.MemberAdmit{Header: header, MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_AUDITOR}
		})
	return pin
}

// Signs the Team statement with Ben's SDK identity and files it on the
// regular sequencer route with the phone's issued child credential.
func fileUserTeam1SdkStatement(ctx context.Context, t testing.TB, world *World, team *WorldTeam, phone *sidecar.Sidecar,
	config *sidecar.ConfigClient, signedType bridge.SignedType, makeStatement func(*bridge.StatementHeader) proto.Message,
) (*bridge.AuthPin, [sha256.Size]byte) {
	t.Helper()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("Ben follows the Team before filing %s: %v", signedType, err)
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	marshal := proto.MarshalOptions{Deterministic: true}
	header := &bridge.StatementHeader{
		NetworkId:  sidecar.Id(team.NetworkId).Bytes(),
		At:         config.Pin(),
		Nonce:      nonce,
		NotAfterMs: time.Now().Add(2 * time.Minute).UnixMilli(),
	}
	statement, err := marshal.Marshal(makeStatement(header))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := phone.Sign(bridge.SignedPurposeAuthority, signedType, statement, nil)
	if err != nil {
		t.Fatalf("Ben signs %s: %v", signedType, err)
	}
	wire, err := marshal.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	api := world.T3().Api()
	token := api.ClientToken(phone.Identity().ClientId)
	if token == "" {
		t.Fatal("Ben's admitted phone has no fixture-issued client token")
	}
	status, answer, err := api.Call(ctx, http.MethodPost, "/network/config/delta", "Bearer "+token, &controller.NetworkConfigDeltaArgs{Signed: wire})
	if err != nil || status != http.StatusOK {
		t.Fatalf("Ben's phone files %s: HTTP %d, %v", signedType, status, err)
	}
	var result controller.NetworkConfigPinResult
	if err := json.Unmarshal(answer, &result); err != nil || result.N == 0 || len(result.Chain) != sha256.Size {
		t.Fatalf("Ben's %s returned no authorization pin: %v", signedType, err)
	}
	hash := bridge.SignedBytesSha256(bridge.SignedPurposeAuthority, signedType, statement)
	return &bridge.AuthPin{Version: result.N, Chain: result.Chain}, hash
}
