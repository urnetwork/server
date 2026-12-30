//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTeamIdpDomain       = "team2.example"
	userTeamIdpStaffDomain  = "staff.team2.example"
	userTeamIdpCallbackPath = "/auth/sso/callback"
	userTeamScimUserSchema  = "urn:ietf:params:scim:schemas:core:2.0:User"
	userTeamScimGroupSchema = "urn:ietf:params:scim:schemas:core:2.0:Group"
	userTeamScimPatchSchema = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
)

// Riley enrolls from the renamed subject's real OIDC session. The reviewed
// group move gives that same enrolled device a signed Auditor read.
func TestE2eUserTeam2(t *testing.T) {
	runUserTeam2HostedIdpLifecycle(t, newUserTeam2StockRun(t))
}

const (
	userTeam2SignedRole    = "after the signed Auditor role"
	userTeam2SignedRemoval = "after the signed SCIM removal"
	userTeam2ScimRotation  = "after SCIM bearer rotation"
)

type userTeam2StockRun struct {
	checkpoint  string
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func newUserTeam2StockRun(t *testing.T) *userTeam2StockRun {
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
		t.Fatal("TEAM-2 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	run := &userTeam2StockRun{}
	chaos := chaosMode == "1"
	wantCuts := 0
	if chaos {
		checkpoints := [...]string{userTeam2SignedRole, userTeam2SignedRemoval, userTeam2ScimRotation}
		run.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if extra := run.storeFaults.Load(); !run.completed || run.cuts != wantCuts || extra != 0 {
			t.Fatalf("TEAM-2 completed=%t, verified EVS outages=%d (want %d), store faults=%d", run.completed, run.cuts, wantCuts, extra)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-2","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`, leg, variant, seedText, chaos, run.cuts)
	})
	return run
}

// Ed's device, as TEAM-2's close names it.
const userTeam2EdLaptop = "Ed's laptop"

// Runs the Team's IdP through its people's stay: sign-in by subject and not by address, a move of group that gives the
// Auditor's read, and a removal that ends every access. stock is nil where no scheduled row asked for the run.
func runUserTeam2HostedIdpLifecycle(t *testing.T, stock *userTeam2StockRun) {
	t.Setenv("WARP_DOMAIN", userTeamIdpDomain)
	closing := newCaseClose(t, "TEAM-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.CaseClose = closing
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = userTeamIdpDomain
		settings.T3.Sidecar.ApiOrigin = "https://api." + userTeamIdpDomain
		settings.T3.Sidecar.AuthOrigin = "https://auth." + userTeamIdpDomain
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + userTeamIdpDomain
		world := NewWorld(t, settings)
		defer world.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "ana"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 60
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "open Ana's team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		oidc := newUserTeamIdp(t, world)
		oidc.connectProvider(ctx, t, team)
		oidc.signInOwner(t, ctx, team)
		var required model.NetworkIdpChangeResult
		userTeamIdpApi(t, ctx, world, http.MethodPost, "/network/sso-required", team.Owner.Root,
			&model.NetworkSsoRequiredArgs{Required: true}, http.StatusOK, &required)
		if required.Error != nil || required.Idp == nil || !required.Idp.SsoRequired {
			t.Fatalf("Ana could not require her team's IdP: %v", required.Error)
		}

		dee, err := world.NewPerson(ctx, "dee")
		if err != nil {
			t.Fatal(err)
		}
		riley, err := world.NewPerson(ctx, "riley")
		if err != nil {
			t.Fatal(err)
		}
		ed, err := world.NewPerson(ctx, "ed")
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range []*computetest.FakeOauthUserArgs{
			{Name: "dee", Subject: "synthetic-dee-subject", Email: "dee@" + userTeamIdpStaffDomain},
			{Name: "different-subject", Subject: "synthetic-unlinked-subject", Email: "dee@" + userTeamIdpStaffDomain},
			{Name: "riley", Subject: "synthetic-riley-subject", Email: "riley@" + userTeamIdpStaffDomain},
			{Name: "riley-renamed", Subject: "synthetic-riley-subject", Email: "riley-renamed@" + userTeamIdpStaffDomain},
			{Name: "ed", Subject: "synthetic-ed-subject", Email: "ed@" + userTeamIdpStaffDomain},
		} {
			if err := oidc.issuer.AddUser(user); err != nil {
				t.Fatal(err)
			}
		}

		scim := newUserTeamScim(t, ctx, world, team)
		var provisioned userTeamScimResource
		scim.call(t, ctx, http.MethodPost, "/Users", map[string]any{
			"schemas": []string{userTeamScimUserSchema}, "userName": "dee@" + userTeamIdpStaffDomain,
			"externalId": "synthetic-dee-directory-id", "active": true,
		}, http.StatusCreated, &provisioned)
		queued := scim.changes(t, ctx)
		if provisioned.Id == "" || !slices.ContainsFunc(queued, func(change *model.NetworkScimChange) bool {
			return change.ChangeId.String() == provisioned.Id && change.Kind == model.NetworkScimChangeKindUserCreate && change.MemberId == nil
		}) || model.GetNetworkMemberOfUser(ctx, team.NetworkId, dee.UserId) != nil {
			t.Fatal("SCIM provisioning did not leave Dee's invitation waiting for Ana")
		}

		unlinked := oidc.signIn(t, ctx, "different-subject", "")
		if unlinked.Error != nil || !unlinked.LinkRequired {
			t.Fatalf("the unmatched IdP subject did not require linking: %v", unlinked.Error)
		}
		if unlinked.Linked || unlinked.Pending || unlinked.ByJwt != "" || model.GetNetworkMemberOfUser(ctx, team.NetworkId, dee.UserId) != nil {
			t.Fatal("the matching email without a linked subject established a Team identity")
		}

		oidc.assertPending(t, ctx, team, ana, dee)
		rileyMember, rileyInvite := oidc.admitInvite(t, ctx, team, ana, riley)
		reauthStart := server.NowUtc()
		next := oidc.signIn(t, ctx, "riley-renamed", "")
		reauthEnd := server.NowUtc()
		oidc.assertCredential(t, ctx, team, rileyMember, next)
		if member := model.GetNetworkMemberOfUser(ctx, team.NetworkId, riley.UserId); next.Linked || member == nil || member.MemberId != server.Id(rileyMember.MemberId) {
			t.Fatal("the provider's renamed email changed Riley's durable subject or team membership")
		}
		var passwordSwitch controller.NetworkSwitchResult
		userTeamIdpApi(t, ctx, world, http.MethodPost, "/auth/network-switch", riley.PersonalRoot,
			&controller.NetworkSwitchArgs{NetworkId: team.NetworkId}, http.StatusOK, &passwordSwitch)
		if passwordSwitch.ByJwt != "" || passwordSwitch.Error == nil ||
			passwordSwitch.Error.Message != model.ErrNetworkSsoRequired.Error() {
			t.Fatal("Riley's personal session switched into a team that requires its own IdP")
		}
		rileyMember.Root = "Bearer " + next.ByJwt
		requireUserTeam2Account(t, ctx, world, rileyMember.Root, riley.UserId)
		rileyDevice := userTeamIdpAdmitDevice(t, ctx, team, rileyMember, rileyInvite)
		if row := rileyDevice.Follower().VerifiedState().Member(rileyMember.MemberId); row.GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
			t.Fatal("Riley's admitted device did not verify the original signed role")
		}
		var auditorRepo *sidecar.EvsRepo
		verifyUserTeam2Invitation(t, team, ana, rileyDevice, rileyMember, rileyInvite)
		audit := newUserTeam2AuditFile(ctx, t, team, ana)
		scim.moveToAudit(t, ctx, rileyMember.MemberId)
		if held := model.GetNetworkMemberOfUser(ctx, team.NetworkId, riley.UserId); held == nil || held.Role != model.NetworkMemberRoleMember {
			t.Fatal("a provider group update changed Riley's role without a signature")
		}
		audit.checkAccess(ctx, t, world, rileyDevice, rileyMember, bridge.MemberRole_MEMBER_ROLE_MEMBER, false)
		t.Log("Riley's OIDC-enrolled device could deposit Team records while the provider's group move awaited a signature.")
		rileyMember.Role = bridge.MemberRole_MEMBER_ROLE_AUDITOR
		rolePin, err := team.ChangeRole(ctx, ana, rileyMember, rileyMember.Role)
		if err != nil {
			t.Fatalf("Ana signs the role for Riley's reviewed group change: %v", err)
		}
		if err := team.AwaitServerRole(ctx, rileyMember, model.NetworkMemberRoleAuditor); err != nil {
			t.Fatal(err)
		}
		if row := rileyDevice.Follower().VerifiedState().Member(rileyMember.MemberId); row.GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR {
			t.Fatal("Riley's device did not verify the signed auditor role")
		}
		for _, verifier := range []*sidecart3.T3Device{ana, rileyDevice} {
			state := verifier.Follower().VerifiedState()
			if !state.OnChain(rolePin) || state.Member(rileyMember.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR {
				t.Fatal("the owner and the enrolled device did not verify the same signed Auditor role")
			}
		}
		reauthStart = server.NowUtc()
		renewed := oidc.signIn(t, ctx, "riley-renamed", "")
		reauthEnd = server.NowUtc()
		oidc.assertCredential(t, ctx, team, rileyMember, renewed)
		if renewed.Linked {
			t.Fatal("the reviewed Auditor signed in as a newly linked identity")
		}
		requireUserTeam2Account(t, ctx, world, "Bearer "+renewed.ByJwt, riley.UserId)
		audit.checkAccess(ctx, t, world, rileyDevice, rileyMember, bridge.MemberRole_MEMBER_ROLE_AUDITOR, true)
		auditorRepo = audit.reader(ctx, t, rileyDevice)
		audit.read(ctx, t, auditorRepo)
		t.Log("The same enrolled device acquired Auditor read scope and opened Ana's exact signed Team record sample.")
		stock.checkEvs(ctx, t, world, userTeam2SignedRole, audit, auditorRepo)

		edMember, edInvite := oidc.admitInvite(t, ctx, team, ana, ed)
		edDevice := userTeamIdpAdmitDevice(t, ctx, team, edMember, edInvite)
		edIdentity := edDevice.Sidecar().Identity()
		var account controller.GetNetworkUserResult
		userTeamIdpApi(t, ctx, world, http.MethodGet, "/network/user", edMember.Root, nil, http.StatusOK, &account)
		if account.Error != nil || account.NetworkUser == nil || account.NetworkUser.UserId != ed.UserId {
			t.Fatal("Ed's live Team credential did not reach his account")
		}
		repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		if _, err := team.Grant(ctx, ana, repoId, edMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		const path = "staff/readme.txt"
		const body = "synthetic team handbook"
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, edDevice, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		evs, err := edDevice.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		edRepo := evs.Repo(repoId)
		var read bytes.Buffer
		if _, err := edRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &read); err != nil || read.String() != body {
			t.Fatalf("Ed's authorized device could not read the team handbook: %v", err)
		}
		closing.Plant(world.T3().Net().Capture(), "a team's file", body)
		closing.Screens().Showed(userTeam2EdLaptop, "an opened file", read.String())
		closing.Screens().Says(userTeam2EdLaptop, "an opened file", body)

		// Ana designates her device in the real signed config head. The normal
		// SCIM signer then consumes the route's removal queue.
		userTeamIdpDesignateSigner(t, ctx, team, ana)
		scim.call(t, ctx, http.MethodDelete, "/Users/"+edMember.MemberId.String(), nil, http.StatusNoContent, nil)
		// The Team role gate refuses the once-valid member credential with 403.
		userTeamIdpApi(t, ctx, world, http.MethodGet, "/network/user", edMember.Root, nil, http.StatusForbidden, nil)
		if model.GetNetworkMember(ctx, server.Id(edMember.MemberId)) != nil ||
			model.GetNetworkClient(ctx, server.Id(edIdentity.ClientId)) != nil {
			t.Fatal("SCIM deletion did not immediately remove Ed's membership and active client")
		}
		if !slices.ContainsFunc(scim.changes(t, ctx), func(change *model.NetworkScimChange) bool {
			return change.Kind == model.NetworkScimChangeKindMemberRevoke &&
				change.MemberId != nil && *change.MemberId == server.Id(edMember.MemberId)
		}) {
			t.Fatal("SCIM deletion did not queue Ed's signed removal")
		}
		team.Retire(edDevice)
		signSettings := sidecar.DefaultConfigScimSignerSettings()
		signSettings.PollInterval = 0
		source := ana.Sidecar().NewScimChangeSource(signSettings)
		signer := sidecar.NewConfigScimSigner(ctx, ana.Sidecar(), source, signSettings)
		defer signer.Close()
		pass, err := signer.Pass(ctx)
		if err != nil || pass == nil || !pass.Designated || !slices.Equal(pass.Signed, []sidecar.Id{edMember.MemberId}) {
			t.Fatalf("the assigned SCIM signer did not sign Ed's queued removal: %v", err)
		}
		log := ana.Follower().Client()
		if err := log.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		tip := log.Pin().GetVersion()
		if err := team.Sync(ctx, tip); err != nil {
			t.Fatal(err)
		}
		state := rileyDevice.Follower().VerifiedState()
		if state.Member(edMember.MemberId) != nil || state.SidecarRow(edIdentity.SidecarId).GetRevokedAt() == 0 {
			t.Fatal("Riley's independent follower did not verify Ed's signed device revocation")
		}
		if pending, err := source.ScimMemberRevokes(ctx); err != nil || len(pending) != 0 {
			t.Fatalf("Ed's signed removal remained in the signer's queue: %v", err)
		}
		if _, err := edRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard); err == nil {
			t.Fatal("Ed's revoked device read the handbook again")
		}
		stock.checkEvs(ctx, t, world, userTeam2SignedRemoval, audit, auditorRepo)

		retired := scim.bearer
		scim = newUserTeamScim(t, ctx, world, team)
		if retired == scim.bearer {
			t.Fatal("SCIM bearer rotation reused the old credential")
		}
		userTeamIdpApi(t, ctx, world, http.MethodGet, scim.path+"/Users", retired, nil, http.StatusUnauthorized, nil)
		scim.call(t, ctx, http.MethodGet, "/Users", nil, http.StatusOK, nil)
		userTeamIdpApi(t, ctx, world, http.MethodPost, "/network/scim-token", team.Owner.Root,
			&model.NetworkScimTokenArgs{Remove: true}, http.StatusOK, nil)
		scim.call(t, ctx, http.MethodGet, "/Users", nil, http.StatusUnauthorized, nil)
		row := model.GetNetworkMember(ctx, server.Id(rileyMember.MemberId))
		const reauthWindow = 7 * 24 * time.Hour
		if row == nil || row.ReauthDeadline == nil || row.ReauthDeadline.Before(reauthStart.Add(reauthWindow)) ||
			row.ReauthDeadline.After(reauthEnd.Add(reauthWindow)) {
			t.Fatal("Riley's IdP sign-in did not set the seven-day reauthentication window")
		}
		expiry := *row.ReauthDeadline
		if model.ResolveNetworkSignIn(ctx, riley.UserId, team.NetworkId, expiry.Add(-time.Second)) == nil ||
			model.ResolveNetworkSignIn(ctx, riley.UserId, team.NetworkId, expiry) != nil {
			t.Fatal("the real sign-in lookup did not cut off Riley at the deadline with SCIM disabled")
		}
		t.Log("Verified the IdP subject, signed admission and role, SCIM denial and signed removal, bearer rotation, and reauthentication cutoff.")
		stock.checkEvs(ctx, t, world, userTeam2ScimRotation, audit, auditorRepo)
		oidc.goneForGood(t, ctx, team)
		oidc.changeProvider(t, ctx, team, rileyMember)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: log,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: userTeam1Ana, rileyDevice.Sidecar().Identity().SidecarId: "Riley's laptop", edIdentity.SidecarId: userTeam2EdLaptop,
			},
			files: []*caseRepoFile{{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: userTeam1Ana, byteCount: len(body)}}}},
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				// Riley and their device, the audited repo's grant, and the role their provider's group gives them
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "repo_grant by Ana's laptop", "member_admit by Ana's laptop",
				// Ed and their device, the repo they read, and their end at the provider
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "repo_create by Ana's laptop", "repo_grant by Ana's laptop",
				"member_revoke by Ana's laptop",
			},
		})
		closing.finish(ctx, t)
		if stock != nil {
			if world.Block(WorldBlockEvs).RunCount() != 1+stock.cuts || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatal("the hosted block run counts do not match the verified EVS outage count")
			}
			stock.completed = true
		}
	})
}

// The provider closes for good. The team requires it, so Ana's own account doesn't let her in, and her last sign-in there
// is good for 7 days. The company proves its domain to URnetwork's operator, whose calls are those of `sidecarctl team
// idp-gone`, which this binary cannot link; then her own account takes her in again, past that day and as the Owner she
// was, and the team's log says what was done.
func (self *userTeamIdp) goneForGood(t testing.TB, ctx context.Context, team *WorldTeam) {
	t.Helper()
	self.issuer.Close()
	ana := team.Owner
	requireHeld := func(when string) {
		t.Helper()
		if root, refusal := self.signInByPassword(t, ctx, ana); root != "" || !strings.Contains(refusal, "team_sso_required") {
			t.Fatalf("%s: Ana's own account was not refused for her team's provider: %s", when, refusal)
		}
	}
	bound := model.GetNetworkMemberOfUser(ctx, team.NetworkId, ana.UserId)
	if bound == nil || bound.ReauthDeadline == nil {
		t.Fatal("Ana's last sign-in at her provider has no end")
	}
	requireHeld("the provider gone")
	gone := model.NewNetworkIdpGone(model.DefaultNetworkIdpGoneSettings())
	args := &model.NetworkIdpGoneArgs{NetworkId: team.NetworkId, Domain: userTeamIdpStaffDomain}
	proof, err := gone.IssueProof(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	defer model.SetNetworkDomainResolver(nil)
	model.SetNetworkDomainResolver(userTeamIdpTxt{name: proof.TxtName, value: "synthetic-unrelated-record"})
	if change, err := gone.End(ctx, args); change != nil || !errors.Is(err, model.ErrNetworkIdpGoneNotFound) {
		t.Fatalf("the operator let the team out with no proof of its domain: %v", err)
	}
	requireHeld("no record published")
	model.SetNetworkDomainResolver(userTeamIdpTxt{name: proof.TxtName, value: proof.TxtValue})
	change, err := gone.End(ctx, args)
	if err != nil || !change.EndsSsoRequired || !slices.Equal(change.FreedMemberIds, []server.Id{bound.MemberId}) {
		t.Fatalf("the proven domain did not let the team out: %+v %v", change, err)
	}
	root, refusal := self.signInByPassword(t, ctx, ana)
	if root == "" || model.ResolveNetworkSignIn(ctx, ana.UserId, team.NetworkId, *bound.ReauthDeadline) == nil {
		t.Fatalf("Ana's own account does not take her in to her team: %s", refusal)
	}
	requireUserTeam2Account(t, ctx, self.world, root, ana.UserId)
	if held := model.GetNetworkMemberOfUser(ctx, team.NetworkId, ana.UserId); held == nil || held.Role != bound.Role {
		t.Fatal("Ana's role changed as she was let in")
	}
	var log model.GetNetworkAdminEventsResult
	userTeamIdpApi(t, ctx, self.world, http.MethodGet, "/network/admin-events", root, nil, http.StatusOK, &log)
	for _, action := range []string{model.AdminEventActionMemberReauthClear, model.AdminEventActionSsoRequiredOff} {
		if !slices.ContainsFunc(log.Events, func(event *model.NetworkAdminEventResult) bool {
			return event.Action == action && event.ActorKind == model.AdminEventActorSystem
		}) {
			t.Fatalf("the team's log does not hold %s", action)
		}
	}
	t.Log("The provider gone for good, Ana signed in with her own account once the company had proved its domain again.")
}

// The person's sign-in with her own account: her credential, or what the api refused it with.
func (self *userTeamIdp) signInByPassword(t testing.TB, ctx context.Context, member *WorldTeamMember) (root string, refusal string) {
	t.Helper()
	status, raw, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/auth/login-with-password", "",
		&model.AuthLoginWithPasswordArgs{UserAuth: member.Email, Password: "password"})
	if err != nil {
		t.Fatal(err)
	}
	var result model.AuthLoginWithPasswordResult
	if status != http.StatusOK {
		return "", fmt.Sprintf("%d %s", status, raw)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Network == nil || result.Network.ByJwt == nil {
		return "", string(raw)
	}
	return "Bearer " + *result.Network.ByJwt, ""
}

// The company takes a new provider after the closed one. Added beside it, the new one is reached by nobody: the domain
// leads to the closed one until Ana takes that away, which Riley can't. Riley keeps the access and the deadline her last
// sign-in there gave her, and her first sign-in through the new one moves it. Ana signs in through it too and requires
// it; then her own account doesn't let her in. The only provider's plan says whom its removal would free, and changes
// nothing.
func (self *userTeamIdp) changeProvider(t testing.TB, ctx context.Context, team *WorldTeam, riley *WorldTeamMember) {
	t.Helper()
	ana := team.Owner
	next := newUserTeamIdpForAddress(t, self.world, "next-idp."+userTeamIdpDomain, self.discoveryEmail)
	next.registerProvider(ctx, t, team)
	// her app hears that the team's provider doesn't answer
	var discovery controller.NetworkSsoDiscoverResult
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/auth/sso-discover", "", &controller.NetworkSsoDiscoverArgs{Email: self.discoveryEmail,
		State:         base64.RawURLEncoding.EncodeToString([]byte(`{"platform":"android"}`)),
		CodeChallenge: controller.NetworkSsoCodeChallenge(server.NewId().String()),
	}, http.StatusOK, &discovery)
	if discovery.AuthorizationUrl != "" || discovery.Error == nil || discovery.Error.Code != controller.NetworkSsoErrorProviderUnavailable {
		t.Fatalf("a sign-in through the closed provider was answered %+v, %+v", discovery, discovery.Error)
	}

	read := func() *model.NetworkTeamIdpState {
		t.Helper()
		result := &model.GetNetworkTeamSettingsResult{}
		userTeamIdpApi(t, ctx, self.world, http.MethodGet, "/network/team-settings", ana.Root, nil, http.StatusOK, result)
		if result.Idp == nil {
			t.Fatal("Ana's team settings show no provider state")
		}
		return result.Idp
	}
	remove := func(args *model.NetworkIdpRemoveArgs) *model.NetworkIdpChangeResult {
		t.Helper()
		result := &model.NetworkIdpChangeResult{}
		userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/idp-remove", ana.Root, args, http.StatusOK, result)
		return result
	}
	listed := read()
	if len(listed.Providers) != 2 || listed.Providers[0].Issuer != self.issuer.Issuer() || !listed.Providers[0].Used ||
		listed.Providers[1].Issuer != next.issuer.Issuer() || listed.Providers[1].Used {
		t.Fatalf("Ana's list of the team's providers: %+v", listed)
	}
	closed := &model.NetworkIdpRemoveArgs{IdpId: listed.Providers[0].IdpId}
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/idp-remove", riley.Root, closed, http.StatusForbidden, nil)
	bound := model.GetNetworkMember(ctx, server.Id(riley.MemberId))
	if bound == nil || bound.ReauthDeadline == nil {
		t.Fatal("Riley's last sign-in at the closed provider has no end")
	}
	// before and after, Ana reads that Riley, by her address, has to sign in through the next one by the end she had
	planned := remove(&model.NetworkIdpRemoveArgs{IdpId: closed.IdpId, Plan: true})
	if planned.Idp == nil || len(planned.Idp.Providers) != 2 || model.GetNetworkIdp(ctx, closed.IdpId) == nil {
		t.Fatalf("Ana's plan took the closed provider away: %+v", planned)
	}
	removed := remove(closed)
	if removed.Idp == nil || len(removed.Idp.Providers) != 1 || removed.Idp.Providers[0].IdpId != listed.Providers[1].IdpId || !removed.Idp.Providers[0].Used {
		t.Fatalf("Ana's removal of the closed provider: %+v %+v", removed, removed.Error)
	}
	for name, answer := range map[string]*model.NetworkIdpChangeResult{"plan": planned, "removal": removed} {
		if answer.Error != nil || answer.UnlinkedMemberCount != 1 || answer.FreedMemberCount != 0 || answer.LapsedMemberCount != 0 || len(answer.Members) != 1 ||
			answer.Members[0].MemberId != server.Id(riley.MemberId) || answer.Members[0].Email == nil || *answer.Members[0].Email != riley.Email ||
			answer.Members[0].Access != model.NetworkIdpRemoveAccessBounded || !answer.Members[0].ReauthDeadline.Equal(*bound.ReauthDeadline) {
			t.Fatalf("the %s of the closed provider's removal: %+v %+v", name, answer, answer.Error)
		}
	}
	// a second try, as after a lost answer, says that it is gone and changes nothing
	if again := remove(closed); again.Error == nil || again.Error.Code != model.NetworkIdpErrorProviderGone || len(read().Providers) != 1 {
		t.Fatalf("Ana's second removal of the closed provider: %+v %+v", again, again.Error)
	}
	requireUserTeam2Account(t, ctx, self.world, riley.Root, riley.UserId)
	if held := model.GetNetworkMember(ctx, server.Id(riley.MemberId)); held == nil || held.ReauthDeadline == nil || !held.ReauthDeadline.Equal(*bound.ReauthDeadline) {
		t.Fatal("the removal moved the end of Riley's access")
	}

	if err := next.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "riley", Subject: "synthetic-riley-next-subject", Email: "riley@" + userTeamIdpStaffDomain}); err != nil {
		t.Fatal(err)
	}
	signedIn := next.signIn(t, ctx, "riley", riley.PersonalRoot)
	if !signedIn.Linked {
		t.Fatalf("Riley's first sign-in through the new provider did not link her: %v", signedIn.Error)
	}
	next.assertCredential(t, ctx, team, riley, signedIn)
	if moved := model.GetNetworkMember(ctx, server.Id(riley.MemberId)); moved == nil || moved.ReauthDeadline == nil || !moved.ReauthDeadline.After(*bound.ReauthDeadline) {
		t.Fatal("Riley's sign-in through the new provider did not move the end of her access")
	}
	next.signInOwner(t, ctx, team)
	var required model.NetworkIdpChangeResult
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/sso-required", ana.Root, &model.NetworkSsoRequiredArgs{Required: true}, http.StatusOK, &required)
	if required.Error != nil || required.Idp == nil || !required.Idp.SsoRequired {
		t.Fatalf("Ana could not require the new provider: %v", required.Error)
	}
	if root, refusal := self.signInByPassword(t, ctx, ana); root != "" || !strings.Contains(refusal, "team_sso_required") {
		t.Fatalf("Ana's own account was not refused for the new provider: %s", refusal)
	}
	// without one nobody's access would end any more, which the plan says of Ana and Riley by name
	only := remove(&model.NetworkIdpRemoveArgs{IdpId: removed.Idp.Providers[0].IdpId, Plan: true})
	if only.Error != nil || only.FreedMemberCount != 2 || only.UnlinkedMemberCount != 0 || only.LapsedMemberCount != 0 || len(only.Members) != 2 ||
		!slices.ContainsFunc(only.Members, func(member *model.NetworkIdpRemoveMember) bool {
			return member.MemberId == server.Id(riley.MemberId) && member.Access == model.NetworkIdpRemoveAccessOpen
		}) {
		t.Fatalf("the plan of the only provider's removal: %+v %+v", only, only.Error)
	}
	if kept := read(); len(kept.Providers) != 1 || !kept.SsoRequired {
		t.Fatalf("the plan changed the team that requires its only provider: %+v", kept)
	}
	var log model.GetNetworkAdminEventsResult
	userTeamIdpApi(t, ctx, self.world, http.MethodGet, "/network/admin-events", ana.Root, nil, http.StatusOK, &log)
	removals := slices.DeleteFunc(log.Events, func(event *model.NetworkAdminEventResult) bool {
		return event.Action != model.AdminEventActionIdpRemove
	})
	if len(removals) != 1 || removals[0].ActorKind != model.AdminEventActorUser {
		t.Fatalf("the team's log holds %d removals of a provider", len(removals))
	}
	t.Log("Ana took the closed provider away, and the team signs in through its new one.")
}

func requireUserTeam2Account(t testing.TB, ctx context.Context, world *World, credential string, userId server.Id) {
	t.Helper()
	var account controller.GetNetworkUserResult
	userTeamIdpApi(t, ctx, world, http.MethodGet, "/network/user", credential, nil, http.StatusOK, &account)
	if account.Error != nil || account.NetworkUser == nil || account.NetworkUser.UserId != userId {
		t.Fatal("the fresh Team IdP session did not reach the linked user's account")
	}
}

func verifyUserTeam2Invitation(t testing.TB, team *WorldTeam, owner, joined *sidecart3.T3Device, member *WorldTeamMember, invite *WorldTeamInvite) {
	t.Helper()
	identity := joined.Sidecar().Identity()
	ownerIdentity := owner.Sidecar().Identity()
	fragment := invite.invite.Fragment()
	anchor, err := joined.Sidecar().Anchor()
	if err != nil || anchor == nil || identity == nil || ownerIdentity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) ||
		identity.SidecarId == ownerIdentity.SidecarId || joined.MemberId != member.MemberId ||
		fragment.InviterSidecarId != ownerIdentity.SidecarId ||
		!worldAdmissionKeyMatchesHash(ownerIdentity.IdentityPublicKey, fragment.InviterIdentityKeySha256) ||
		!bytes.Equal(anchor.GenesisSha256, fragment.GenesisSha256) {
		t.Fatal("the invited device did not verify the issuing Owner and Team genesis")
	}
	ownerConfig := owner.Follower().Client()
	ownerRow := ownerConfig.State().SidecarRow(identity.SidecarId)
	chain, ok := ownerConfig.ChainAt(ownerRow.GetAdmittedAt())
	if !ok || ownerRow.GetAdmittedAt() <= fragment.PinVersion || len(ownerRow.GetAdmissionSha256()) != sha256.Size {
		t.Fatal("the Owner did not verify an admission after the invitation")
	}
	admission := &bridge.AuthPin{Version: ownerRow.GetAdmittedAt(), Chain: chain}
	state := joined.Follower().VerifiedState()
	row := state.SidecarRow(identity.SidecarId)
	signers := row.GetAdmissionSigners()
	acl, err := state.Acl()
	if err != nil || !state.OnChain(admission) || !state.OnChain(fragment.Pin()) ||
		len(signers) != 1 || !bytes.Equal(signers[0], ownerIdentity.SidecarId.Bytes()) ||
		row.GetAdmittedAt() != admission.GetVersion() || !bytes.Equal(row.GetAdmissionSha256(), ownerRow.GetAdmissionSha256()) ||
		!bytes.Equal(row.GetMemberId(), member.MemberId.Bytes()) || !worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) ||
		row.GetRevokedAt() != 0 || row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) ||
		!acl.ConsentedFor(identity.SidecarId, member.MemberId) {
		t.Fatal("the joined device did not verify its Owner-signed, consented first admission")
	}
}

const userTeam2AuditPath = "audit/onboarding.txt"
const userTeam2AuditBody = "Synthetic Team audit sample written before the group review."

type userTeam2AuditFile struct {
	repoId     sidecar.Id
	ownerId    sidecar.Id
	generation uint64
	written    *sidecar.EvsWriteResult
}

// The audit file is present before the provider moves the member. Only Ana
// gets an explicit repo grant. Riley gains read through the Auditor role.
func newUserTeam2AuditFile(ctx context.Context, t testing.TB, team *WorldTeam, ana *sidecart3.T3Device) *userTeam2AuditFile {
	t.Helper()
	repo, err := team.RecordRepo(ana)
	if err != nil {
		t.Fatalf("create the Team audit repo: %v", err)
	}
	repoId := repo.RepoId()
	if _, err := team.Grant(ctx, ana, repoId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("grant Ana the Team record's writer scope: %v", err)
	}
	key, err := worldKeysAwaitGeneration(ctx, ana, repoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatalf("Ana did not get the Team record key: %v", err)
	}
	written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: userTeam2AuditPath, Content: strings.NewReader(userTeam2AuditBody), Size: int64(len(userTeam2AuditBody)),
	})
	if err != nil || written == nil || written.PushId == (sidecar.Id{}) {
		t.Fatalf("Ana could not write the Team audit sample: %v", err)
	}
	return &userTeam2AuditFile{repoId: repoId, ownerId: ana.Sidecar().Identity().SidecarId, generation: key.Generation(), written: written}
}

// Check both repo audiences against the live scope exchange. The config
// scope in the same request makes refusal of the audit scope unambiguous.
func (self *userTeam2AuditFile) checkAccess(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device,
	member *WorldTeamMember, role bridge.MemberRole, read bool,
) {
	t.Helper()
	state := device.Follower().VerifiedState()
	if state.Member(member.MemberId).GetRole() != role {
		t.Fatalf("the device's signed membership does not hold role %s", role)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil || configRepoId == self.repoId {
		t.Fatal("the audit witness has no separate Team config control repo")
	}
	core := device.Sidecar()
	subject := sidecar.AclSidecarSubject(core.Identity().SidecarId)
	controlScope := "repo:" + configRepoId.String() + ":r"
	auditScope := "repo:" + self.repoId.String() + ":r"
	for _, service := range []struct {
		block    string
		audience sidecar.AclTokenAudience
	}{
		{block: WorldBlockEvs, audience: sidecar.AclTokenAudienceEvs},
		{block: WorldBlockGkm, audience: sidecar.AclTokenAudienceGkm},
	} {
		access := acl.EvsAccess(subject, self.repoId, service.audience, server.NowUtc())
		if !access.Rights.Has(sidecar.AclEvsDeposit) || access.Rights.Has(sidecar.AclEvsRead) != read ||
			access.Rights.Has(sidecar.AclEvsWrite) || access.Rights.Has(sidecar.AclEvsAdmin) {
			t.Fatalf("signed %s scope for role %s did not match the Team record policy", service.block, role)
		}
		awaitUserTeam2AuditScope(ctx, t, core, world.T3().Api().ServiceOrigin(service.block), controlScope, auditScope, read)
	}
	if !read && core.GkmHeldKey(self.repoId, self.generation) != nil {
		t.Fatal("Riley's deposit-only device held Ana's living Team record key")
	}
}

func awaitUserTeam2AuditScope(ctx context.Context, t testing.TB, core *sidecar.Sidecar, origin, controlScope, auditScope string, read bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	scopes := []string{controlScope, auditScope}
	core.ForgetServiceToken(origin, scopes)
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		token, granted, err := core.GrantedServiceToken(ctx, origin, scopes)
		if err != nil || token == "" || !slices.Contains(granted, controlScope) {
			t.Fatalf("the Team scope exchange did not grant its config control (error type %T)", err)
		}
		if slices.Contains(granted, auditScope) == read {
			return
		}
		if !read {
			t.Fatal("the scope exchange granted Team audit reads before Ana signed the new role")
		}
		// The live projection can take a short time to apply the verified role.
		select {
		case <-ctx.Done():
			t.Fatalf("the signed Auditor role did not reach the Team scope exchange: %v", ctx.Err())
		case <-poll.C:
		}
	}
}

func (self *userTeam2AuditFile) reader(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.EvsRepo {
	t.Helper()
	if _, err := worldKeysAwaitGeneration(ctx, device, self.repoId, self.generation, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Riley's Auditor device did not get the Team record key: %v", err)
	}
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return evs.Repo(self.repoId)
}

func (self *userTeam2AuditFile) readVersion(ctx context.Context, repo *sidecar.EvsRepo) (*sidecar.EvsFileInfo, string, error) {
	var body bytes.Buffer
	file, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{
		Path: userTeam2AuditPath, Version: self.written.PathVersion, Fresh: true,
	}, &body)
	return file, body.String(), err
}

func (self *userTeam2AuditFile) read(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) *sidecar.EvsFileInfo {
	t.Helper()
	file, body, err := self.readVersion(ctx, repo)
	if err != nil || file == nil || file.Path != userTeam2AuditPath || file.Version != self.written.PathVersion ||
		file.CommitVersion != self.written.Version || file.PushId != self.written.PushId || file.SignerSidecarId != self.ownerId ||
		body != userTeam2AuditBody {
		t.Fatalf("the Auditor could not read and verify Ana's exact Team record sample: %v", err)
	}
	return file
}

func (run *userTeam2StockRun) checkEvs(ctx context.Context, t testing.TB, world *World, checkpoint string,
	audit *userTeam2AuditFile, repo *sidecar.EvsRepo,
) {
	t.Helper()
	if run == nil || run.checkpoint != checkpoint {
		return
	}
	if run.cuts != 0 {
		t.Fatal("the scheduled TEAM-2 checkpoint already verified an EVS outage")
	}
	before := audit.read(ctx, t, repo)
	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS %s: %v", checkpoint, err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	file, body, err := audit.readVersion(readCtx, repo)
	cancel()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if file != nil || body != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("Riley's Auditor device did not observe a retryable EVS HTTP 503 with no file or bytes %s: %v", checkpoint, err)
	}
	if _, serving := block.Status(); serving || block.RunCount() != runs {
		t.Fatalf("the private EVS did not stay stopped until Riley witnessed its outage %s", checkpoint)
	}
	t.Logf("TEAM-2 Riley's Auditor device observed a retryable EVS HTTP 503 with no file or bytes %s", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS %s: %v", checkpoint, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatalf("the private EVS did not start exactly one new run %s", checkpoint)
	}
	after := audit.read(ctx, t, repo)
	if before.RefId == (sidecar.Id{}) || after.RefId != before.RefId {
		t.Fatalf("Riley's Auditor device recovered a different signed ref %s", checkpoint)
	}
	run.cuts++
	t.Logf("TEAM-2 Riley's Auditor device recovered the exact signed Team record %s at path version %d, commit %d, ref %s, push %s and signer %s %s",
		after.Path, after.Version, after.CommitVersion, after.RefId, after.PushId, after.SignerSidecarId, checkpoint)
}

type userTeamIdp struct {
	world          *World
	issuer         *computetest.FakeOauthIssuer
	secret         string
	discoveryEmail string
}

func newUserTeamIdp(t testing.TB, world *World) *userTeamIdp {
	t.Helper()
	return newUserTeamIdpForAddress(t, world, "idp."+userTeamIdpDomain, "staff-lookup@"+userTeamIdpStaffDomain)
}

func newUserTeamIdpForAddress(t testing.TB, world *World, issuerHost, discoveryEmail string) *userTeamIdp {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Host: issuerHost, Realm: "staff", Clock: sidecar.RealClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	secret := "synthetic-" + server.NewId().String()
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{
		Id: "synthetic-team-client", Platform: computetest.FakeOauthPlatformAny, Secret: secret,
		RedirectUris: []string{world.apiOrigin() + userTeamIdpCallbackPath},
	}); err != nil {
		t.Fatal(err)
	}
	transport := issuer.HttpClient().Transport.(*http.Transport).Clone()
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != issuerHost || port != "443" {
			return nil, errors.New("the private IdP transport only reaches its fixture")
		}
		conn, err := issuer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		secured := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: issuer.RootCAs(), MinVersion: tls.VersionTLS12})
		if err := secured.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return secured, nil
	}
	settings := controller.DefaultHttpNetworkOidcClientSettings()
	settings.Transport = transport
	controller.SetNetworkOidcClient(controller.NewHttpNetworkOidcClient(settings))
	t.Cleanup(func() { controller.SetNetworkOidcClient(nil) })
	secretKey := make([]byte, 32)
	if _, err := rand.Read(secretKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(model.Testing_SetNetworkIdpSecretKey(secretKey))
	return &userTeamIdp{world: world, issuer: issuer, secret: secret, discoveryEmail: discoveryEmail}
}

// DNS proof is supplied by this fixture's domain owner. Production does the verification.
type userTeamIdpTxt struct {
	name, value string
}

func (self userTeamIdpTxt) LookupTxt(_ context.Context, name string) ([]string, error) {
	if strings.TrimSuffix(name, ".") != self.name {
		return nil, errors.New("the fixture owns only its team's DNS proof")
	}
	return []string{self.value}, nil
}

func (self *userTeamIdp) registerProvider(ctx context.Context, t testing.TB, team *WorldTeam) {
	t.Helper()
	var created model.CreateNetworkIdpResult
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/idp", team.Owner.Root, &model.CreateNetworkIdpArgs{
		Issuer: self.issuer.Issuer(), ClientId: "synthetic-team-client", ClientAuth: model.NetworkIdpClientAuthClientSecret, ClientSecret: self.secret,
	}, http.StatusOK, &created)
	if created.Error != nil || created.IdpId == nil {
		t.Fatalf("the Owner's IdP registration did not succeed: %v", created.Error)
	}
	held := model.GetNetworkIdp(ctx, *created.IdpId)
	if held == nil || held.NetworkId != team.NetworkId || held.Issuer != self.issuer.Issuer() {
		t.Fatal("the production IdP row did not retain the team's issuer")
	}
}

func (self *userTeamIdp) connectProvider(ctx context.Context, t testing.TB, team *WorldTeam) {
	t.Helper()
	self.registerProvider(ctx, t, team)
	self.verifyDomain(ctx, t, team)
}

// The domain whose people the sign-in page sends to the team's provider.
func (self *userTeamIdp) verifyDomain(ctx context.Context, t testing.TB, team *WorldTeam) {
	t.Helper()
	var challenge model.NetworkDomainResult
	input := &model.NetworkDomainArgs{Domain: userTeamIdpStaffDomain}
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/domain-add", team.Owner.Root, input, http.StatusOK, &challenge)
	if challenge.Error != nil || challenge.Domain == nil || challenge.Domain.Verified ||
		challenge.Domain.TxtName != model.NetworkDomainChallengeName(userTeamIdpStaffDomain) || challenge.Domain.TxtValue == "" {
		t.Fatal("the Team API did not issue its synthetic DNS proof")
	}
	model.SetNetworkDomainResolver(userTeamIdpTxt{name: challenge.Domain.TxtName, value: challenge.Domain.TxtValue})
	defer model.SetNetworkDomainResolver(nil)
	var verified model.NetworkDomainResult
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/network/domain-verify", team.Owner.Root, input, http.StatusOK, &verified)
	if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified {
		t.Fatal("the Team API did not verify the fixture's DNS proof")
	}
}

// Signs in as the person's app does: discovery by the address, the provider's
// page in a browser, the browser's return to the app, and the app's redeem.
// With a personalRoot, the person's own sign-in, the app links an identity that
// belongs to nobody yet.
func (self *userTeamIdp) signIn(t testing.TB, ctx context.Context, user, personalRoot string) *controller.NetworkSsoSignInResult {
	t.Helper()
	appState := base64.RawURLEncoding.EncodeToString([]byte(`{"platform":"android","token":"` + server.NewId().String() + `"}`))
	verifier := strings.ReplaceAll(server.NewId().String()+server.NewId().String(), "-", "")
	var discovery controller.NetworkSsoDiscoverResult
	userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/auth/sso-discover", "", &controller.NetworkSsoDiscoverArgs{
		Email: self.discoveryEmail, State: appState, CodeChallenge: controller.NetworkSsoCodeChallenge(verifier),
	}, http.StatusOK, &discovery)
	if discovery.AuthorizationUrl == "" {
		t.Fatal("the API did not discover the verified team's IdP")
	}
	reply, err := self.issuer.SignIn(ctx, discovery.AuthorizationUrl, &computetest.FakeOauthConsent{User: user})
	if err != nil || reply == nil || reply.Code == "" || reply.State == "" {
		t.Fatal("the fixture issuer did not complete the regular authorization")
	}
	callback, err := url.Parse(reply.Url)
	if err != nil || callback.Scheme+"://"+callback.Host != self.world.apiOrigin() ||
		callback.Path != userTeamIdpCallbackPath {
		t.Fatal("the IdP did not redirect to the synthetic API callback")
	}
	beforeCallback := len(self.issuer.Requests())
	returned := userTeamIdpReturn(t, ctx, self.world, callback.RequestURI())
	var exchanged bool
	for _, request := range self.issuer.Requests()[beforeCallback:] {
		if request.Endpoint == computetest.FakeOauthEndpointToken {
			if length := len(request.Form.Get("code_verifier")); length < 43 || 128 < length {
				t.Fatalf("IdP exchange sent a PKCE verifier of %d characters, want 43–128", length)
			}
			exchanged = request.Status == http.StatusOK
		}
	}
	if !exchanged {
		t.Fatalf("the private issuer did not accept the code exchange: %q", returned.Get("error"))
	}
	if returned.Get("state") != appState || returned.Get("code") == "" || returned.Has("error") {
		t.Fatalf("the browser did not come back to the app with its state and a code: %q", returned.Get("error"))
	}
	redeem := func(code, credential string) *controller.NetworkSsoSignInResult {
		result := &controller.NetworkSsoSignInResult{}
		userTeamIdpApi(t, ctx, self.world, http.MethodPost, "/auth/sso-sign-in", credential, &controller.NetworkSsoSignInArgs{
			Code: code, CodeVerifier: verifier, Link: credential != "",
		}, http.StatusOK, result)
		return result
	}
	result := redeem(returned.Get("code"), "")
	if result.LinkRequired && personalRoot != "" {
		result = redeem(result.LinkCode, personalRoot)
	}
	return result
}

// Where the API's callback sends the browser: the app's own address, with the
// answer in its query.
func userTeamIdpReturn(t testing.TB, ctx context.Context, world *World, path string) url.Values {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, world.apiOrigin()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := world.T3().Api().Transport().RoundTrip(request)
	if err != nil {
		t.Fatalf("the API's callback failed (%T)", err)
	}
	defer response.Body.Close()
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil || response.StatusCode != http.StatusFound || location.Scheme+"://"+location.Host+location.Path != "ur://oauth/sso" {
		t.Fatalf("the API's callback answered %d and did not return to the app", response.StatusCode)
	}
	return location.Query()
}

func (self *userTeamIdp) assertPending(t testing.TB, ctx context.Context, team *WorldTeam, ana *sidecart3.T3Device, person *WorldPerson) {
	t.Helper()
	pending := self.signIn(t, ctx, person.Name, person.PersonalRoot)
	if !pending.Linked || !pending.Pending || pending.ByJwt != "" || pending.Error != nil ||
		pending.NetworkId == nil || *pending.NetworkId != team.NetworkId {
		t.Fatalf("%s's linked IdP attempt did not wait for a Team admission: %v", person.Name, pending.Error)
	}
	row := model.GetNetworkMemberOfUser(ctx, team.NetworkId, person.UserId)
	if row == nil || !row.Pending || ana.Follower().VerifiedState().Member(sidecar.Id(row.MemberId)) != nil {
		t.Fatalf("%s's pending identity had no durable pending row or already had signed admission", person.Name)
	}
	returning := self.signIn(t, ctx, person.Name, "")
	if returning.Linked || !returning.Pending || returning.ByJwt != "" || returning.Error != nil ||
		returning.NetworkId == nil || *returning.NetworkId != team.NetworkId {
		t.Fatalf("%s's returning IdP session did not find the same pending identity: %v", person.Name, returning.Error)
	}
	if held := model.GetNetworkMemberOfUser(ctx, team.NetworkId, person.UserId); held == nil || !held.Pending || held.MemberId != row.MemberId {
		t.Fatalf("%s's returning session changed the pending membership", person.Name)
	}
}

// The Owner's own first sign-in through the provider, which links her subject to
// the membership she has. As anybody's, it counts by the address that the
// provider gives her in the team's own domain, whatever her account's is.
func (self *userTeamIdp) signInOwner(t testing.TB, ctx context.Context, team *WorldTeam) {
	t.Helper()
	owner := team.Owner
	if err := self.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "owner", Subject: "synthetic-owner-subject", Email: "owner@" + userTeamIdpStaffDomain}); err != nil {
		t.Fatal(err)
	}
	signedIn := self.signIn(t, ctx, "owner", owner.PersonalRoot)
	if !signedIn.Linked {
		t.Fatalf("the Owner's own sign-in did not link her IdP subject: %v", signedIn.Error)
	}
	self.assertCredential(t, ctx, team, owner, signedIn)
}

// The admission a pending person waits for (DESIGN.md 7.6): Ana's device invites the email the provider verified, the
// person accepts it, Ana signs the membership, and the person's next sign-in reaches the team.
func (self *userTeamIdp) admitPending(t testing.TB, ctx context.Context, team *WorldTeam, ana *sidecart3.T3Device, person *WorldPerson) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s, whom the provider signed in, accepts the invitation: %v", person.Name, err)
	}
	if _, err := team.AdmitMember(ctx, ana, member); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	active := self.signIn(t, ctx, person.Name, "")
	self.assertCredential(t, ctx, team, member, active)
	member.Root = "Bearer " + active.ByJwt
	return member, invite
}

// The JIT pending row is witnessed separately. An ordinary accepted invite
// provides the live member for the device, group, and revocation checks.
func (self *userTeamIdp) admitInvite(t testing.TB, ctx context.Context, team *WorldTeam, ana *sidecart3.T3Device, person *WorldPerson) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, ana, member); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	active := self.signIn(t, ctx, person.Name, person.PersonalRoot)
	if !active.Linked {
		t.Fatalf("%s's own sign-in did not establish the durable IdP subject: %v", person.Name, active.Error)
	}
	self.assertCredential(t, ctx, team, member, active)
	member.Root = "Bearer " + active.ByJwt
	return member, invite
}

func (self *userTeamIdp) assertCredential(t testing.TB, ctx context.Context, team *WorldTeam, member *WorldTeamMember, result *controller.NetworkSsoSignInResult) {
	t.Helper()
	if result.Error != nil || result.Pending || result.ByJwt == "" || result.NetworkId == nil || *result.NetworkId != team.NetworkId {
		t.Fatalf("%s's admitted IdP identity could not sign in to its Team: %v", member.Name, result.Error)
	}
	claims, err := session.ParseByJwt(ctx, result.ByJwt)
	if err != nil || claims.NetworkId != team.NetworkId || claims.UserId != member.UserId ||
		claims.MemberId == nil || *claims.MemberId != server.Id(member.MemberId) || claims.ClientId != nil {
		t.Fatalf("%s's IdP token did not name the existing user and Team membership", member.Name)
	}
	tracked, err := claims.AuthenticatedWithTeamIdp(ctx)
	if err != nil || !tracked {
		t.Fatalf("%s's durable session was not established by the Team IdP", member.Name)
	}
}

func userTeamIdpAdmitDevice(t testing.TB, ctx context.Context, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite) *sidecart3.T3Device {
	t.Helper()
	devices, err := team.EnrollMemberDevices(ctx, member, 1, member.Name)
	if err != nil {
		t.Fatal(err)
	}
	device := devices[0]
	if device.Sidecar().Admitted() || device.Follower() != nil {
		t.Fatalf("%s's new device already held the Team", member.Name)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	return device
}

func userTeamIdpDesignateSigner(t testing.TB, ctx context.Context, team *WorldTeam, device *sidecart3.T3Device) {
	t.Helper()
	cli := device.Follower().Client()
	writer := cli.ConfirmedWriter()
	if writer == nil {
		t.Fatal("Ana's device has no confirmed configuration writer")
	}
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		settings, _, err := head.ServiceSettings()
		if err != nil {
			return nil, err
		}
		if settings == nil {
			settings = &protocol.ServiceSettings{}
		} else {
			settings = proto.Clone(settings).(*protocol.ServiceSettings)
		}
		settings.ScimSigner = device.Sidecar().Identity().SidecarId.Bytes()
		if err := sidecar.CheckServiceSettings(settings); err != nil {
			return nil, err
		}
		signedType := bridge.SignedType_SIGNED_SERVICE_SETTINGS
		purpose, ok := sidecar.ConfigStatementPurpose(signedType)
		if !ok {
			return nil, errors.New("ServiceSettings has no signing purpose")
		}
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(settings)
		if err != nil {
			return nil, err
		}
		signed, err := device.Sidecar().Sign(purpose, signedType, body, nil)
		if err != nil {
			return nil, err
		}
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
		if err != nil {
			return nil, err
		}
		return head.WithFile(sidecar.ConfigHeadServiceSettingsPath, encoded)
	})
	if err != nil {
		t.Fatalf("Ana could not set the SCIM signer in the signed head: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
}

type userTeamScim struct {
	world  *World
	team   *WorldTeam
	path   string
	bearer string
}

type userTeamScimMember struct {
	Value string `json:"value"`
}

type userTeamScimResource struct {
	Id      string               `json:"id"`
	Members []userTeamScimMember `json:"members"`
}

func newUserTeamScim(t testing.TB, ctx context.Context, world *World, team *WorldTeam) *userTeamScim {
	t.Helper()
	var result model.NetworkScimTokenResult
	userTeamIdpApi(t, ctx, world, http.MethodPost, "/network/scim-token", team.Owner.Root, &model.NetworkScimTokenArgs{}, http.StatusOK, &result)
	base, err := url.Parse(result.ScimUrl)
	if err != nil || result.Error != nil || !result.ScimOn || result.ScimBearer == "" || base.Scheme != "https" ||
		base.Host != "api."+userTeamIdpDomain || base.Path != "/scim/v2/"+team.NetworkId.String() {
		t.Fatal("Ana's SCIM bearer was not issued for the synthetic Team API")
	}
	return &userTeamScim{world: world, team: team, path: base.Path, bearer: "Bearer " + result.ScimBearer}
}

func (self *userTeamScim) call(t testing.TB, ctx context.Context, method, path string, body any, status int, result any) {
	t.Helper()
	userTeamIdpApi(t, ctx, self.world, method, self.path+path, self.bearer, body, status, result)
}

func (self *userTeamScim) changes(t testing.TB, ctx context.Context) []*model.NetworkScimChange {
	t.Helper()
	var result model.GetNetworkScimChangesResult
	userTeamIdpApi(t, ctx, self.world, http.MethodGet, "/network/scim-changes", self.team.Owner.Root, nil, http.StatusOK, &result)
	return result.Changes
}

func (self *userTeamScim) moveToAudit(t testing.TB, ctx context.Context, member sidecar.Id) {
	t.Helper()
	var staff, audit userTeamScimResource
	self.call(t, ctx, http.MethodPost, "/Groups", map[string]any{
		"schemas": []string{userTeamScimGroupSchema}, "displayName": "staff",
		"members": []userTeamScimMember{{Value: member.String()}},
	}, http.StatusCreated, &staff)
	self.call(t, ctx, http.MethodPost, "/Groups", map[string]any{
		"schemas": []string{userTeamScimGroupSchema}, "displayName": "audit",
	}, http.StatusCreated, &audit)
	if staff.Id == "" || audit.Id == "" || staff.Id == audit.Id {
		t.Fatal("SCIM did not create two distinct groups")
	}
	self.call(t, ctx, http.MethodPatch, "/Groups/"+staff.Id, map[string]any{
		"schemas": []string{userTeamScimPatchSchema},
		"Operations": []map[string]any{{
			"op": "remove", "path": fmt.Sprintf("members[value eq %q]", member.String()),
		}},
	}, http.StatusNoContent, nil)
	self.call(t, ctx, http.MethodPatch, "/Groups/"+audit.Id, map[string]any{
		"schemas": []string{userTeamScimPatchSchema},
		"Operations": []map[string]any{{
			"op": "add", "path": "members", "value": []userTeamScimMember{{Value: member.String()}},
		}},
	}, http.StatusNoContent, nil)
	var staffAfter, auditAfter userTeamScimResource
	self.call(t, ctx, http.MethodGet, "/Groups/"+staff.Id, nil, http.StatusOK, &staffAfter)
	self.call(t, ctx, http.MethodGet, "/Groups/"+audit.Id, nil, http.StatusOK, &auditAfter)
	if len(staffAfter.Members) != 0 || !slices.Equal(auditAfter.Members, []userTeamScimMember{{Value: member.String()}}) {
		t.Fatal("the SCIM directory did not move the member from staff to audit")
	}
	var added, removed bool
	for _, change := range self.changes(t, ctx) {
		if change.Kind != model.NetworkScimChangeKindGroup {
			continue
		}
		var detail model.NetworkScimGroupDetail
		if err := json.Unmarshal(change.Detail, &detail); err != nil {
			t.Fatal(err)
		}
		if detail.GroupId.String() == audit.Id && slices.Contains(detail.AddMemberIds, server.Id(member)) {
			added = true
		}
		if detail.GroupId.String() == staff.Id && slices.Contains(detail.RemoveMemberIds, server.Id(member)) {
			removed = true
		}
	}
	if !added || !removed {
		t.Fatal("Ana's Team queue did not include both parts of the provider's group move")
	}
}

func userTeamIdpApi(t testing.TB, ctx context.Context, world *World, method, path, credential string, body any, want int, result any) {
	t.Helper()
	status, response, err := world.T3().Api().Call(ctx, method, path, credential, body)
	if err != nil || status != want {
		// Some responses contain credentials. Report only the route without its query.
		route, _, _ := strings.Cut(path, "?")
		t.Fatalf("%s %s returned status %d, want %d (transport error type %T)", method, route, status, want, err)
	}
	if result != nil {
		if err := json.Unmarshal(response, result); err != nil {
			t.Fatalf("decode the Team API response: %v", err)
		}
	}
}
