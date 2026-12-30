//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// TEAM-4's socket scope uses the hosted team, the ACL planner, the signed
// authority log and the real socket transport. A counted suspension targets
// an Admin's device, where an individual Admin has no unilateral authority.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam4BuildRuleName = "contractor-build-access"
	userTeam4BuildRuleNote = "Team fixture access to the build console"
)

// Invited devices exchange build notes, then a counted suspension ends one stream until the team lifts it.
func TestE2eUserTeam4(t *testing.T) {
	userTeam4HostedSockets(t, userTeam4StockQualification(t))
}

type userTeam4Qualification struct {
	seed         uint64
	chaos        bool
	verifiedCuts int
	storeFaults  atomic.Int64
	completed    bool
}

func userTeam4StockQualification(t *testing.T) *userTeam4Qualification {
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
		t.Fatal("TEAM-4 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	qualification := &userTeam4Qualification{seed: seed, chaos: chaosMode == "1"}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		wantCuts := 0
		if qualification.chaos {
			wantCuts = 1
		}
		if storeFaults := qualification.storeFaults.Load(); !qualification.completed ||
			qualification.verifiedCuts != wantCuts || storeFaults != 0 {
			t.Fatalf("TEAM-4 finished=%t, verified %d EVS cuts (want %d), and observed %d extra store faults",
				qualification.completed, qualification.verifiedCuts, wantCuts, storeFaults)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-4","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, qualification.chaos, qualification.verifiedCuts)
	})
	return qualification
}

// Runs the socket scope of TEAM-4: a grant, the suspension that Ben proposes and Ana signs, and the grant after it is
// lifted. qualification is nil where no scheduled row asked for the run.
func userTeam4HostedSockets(t *testing.T, qualification *userTeam4Qualification) {
	t.Helper()
	requireLoopbackOnly(t, "the hosted authority fixture")
	closing := newCaseClose(t, "TEAM-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount, settings.CaseClose = 0, closing
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewWorld(t, settings)
		defer world.Close()
		if qualification != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				qualification.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "team-authority"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "create the hosted team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		userTeam4OwnerSession(ctx, t, team.Owner)
		benJoin := userTeam4Enroll(ctx, t, world, team, ana, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, true)
		fayJoin := userTeam4Enroll(ctx, t, world, team, ana, "fay", bridge.MemberRole_MEMBER_ROLE_ADMIN, true)
		cleoJoin := userTeam4Enroll(ctx, t, world, team, ana, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, true)
		ben, fay, cleo := benJoin.device, fayJoin.device, cleoJoin.device
		if _, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Owners: [][]byte{team.Owner.MemberId.Bytes()}, Admins: [][]byte{benJoin.member.MemberId.Bytes(), fayJoin.member.MemberId.Bytes()},
		}); err != nil {
			world.FailProgress(t, "set two of three counted signers", err, nil)
		}
		state := ana.Follower().Client().State()
		if k, n := state.Threshold(); k != 2 || n != 3 {
			t.Fatalf("the team's authority is %d of %d, want 2 of 3", k, n)
		}

		const buildName = "build1-shell-fixture"
		const restrictedName = "build1-maintenance-fixture"
		installUserTeam4SocketKey(ctx, t, team, ana)
		policy := userTeam4SocketPolicy(t, ana, fay, cleo, buildName, restrictedName)
		plan, err := ben.Sidecar().PlanAclPolicy(ctx, policy)
		if err != nil {
			t.Fatalf("Ben previews the socket permissions: %v", err)
		}
		if err := plan.Tests.Err(); err != nil || plan.Tests.TestCount != 2 || plan.Tests.CheckCount != 4 {
			t.Fatalf("Ben's policy preview did not judge the subject and socket matrix: %+v, %v", plan.Tests, err)
		}
		before := ana.Follower().Client().Pin().GetVersion()
		pin, err := ben.Sidecar().SaveAclPolicy(ctx, policy, plan.Digest, sidecar.SidecarActConfirmed)
		if err != nil || pin.GetVersion() != before+1 {
			world.FailProgress(t, "save the initial socket rules", fmt.Errorf("pin %v after %d: %v", pin, before, err), nil)
		}
		if err := team.Sync(ctx, pin.GetVersion()); err != nil {
			world.FailProgress(t, "sync the socket rules", err, nil)
		}
		for _, device := range []*sidecart3.T3Device{ana, fay, cleo} {
			if err := world.StartSockets(ctx, device); err != nil {
				t.Fatalf("start %s's native sockets: %v", device.Name, err)
			}
		}
		build, err := world.Listen(ctx, ana, buildName, nil, nil)
		if err != nil {
			world.FailProgress(t, "listen on the team's build socket", err, nil)
		}
		defer build.Close()
		fayBinding := userTeam4ReadBinding(ctx, t, world, team, ana, fayJoin, pin)
		cleoBinding := userTeam4ReadBinding(ctx, t, world, team, ana, cleoJoin, pin)
		restricted, err := world.Listen(ctx, ana, restrictedName, nil, nil)
		if err != nil {
			world.FailProgress(t, "listen on the team's maintenance socket", err, nil)
		}
		defer restricted.Close()
		for _, peer := range []*sidecart3.T3Device{fay, cleo} {
			checkUserTeam4Socket(t, ana, peer, buildName, true)
			checkUserTeam4Socket(t, ana, peer, restrictedName, false)
			denyUserTeam4Socket(ctx, t, peer, restrictedName)
		}
		grantId := userTeam4BuildGrant(t, ana, fay, buildName)
		fayFlow := openUserTeam4Socket(ctx, t, fay, build, buildName)
		cleoFlow := openUserTeam4Socket(ctx, t, cleo, build, buildName)
		fayTicket := userTeam4VerifiedTicket(t, ana, fayJoin.member.Name, fayFlow, fayBinding, pin, grantId)
		cleoGrantId := userTeam4BuildGrant(t, ana, cleo, buildName)
		cleoTicket := userTeam4VerifiedTicket(t, ana, cleoJoin.member.Name, cleoFlow, cleoBinding, pin, cleoGrantId)
		if fayTicket == cleoTicket {
			t.Fatal("the two invited clients used the same admission ticket")
		}
		fayFlow.converse(t, closing, userTeam4Fay, "Fay before the proposal")
		cleoFlow.converse(t, closing, userTeam4Cleo, "Cleo before the proposal")
		t.Logf("Fay and Cleo exchanged their first build notes on distinct verified tickets at or above policy position %d", pin.GetVersion())

		fayId := fay.Sidecar().Identity().SidecarId
		suspendId := sidecar.NewId()
		suspend := &bridge.Suspend{Subject: fayId.Bytes(), SuspendId: suspendId.Bytes()}
		signed, err := controlPlaneSignStatement(team.T3Network, ben, bridge.SignedType_SIGNED_SUSPEND, suspend, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/config/delta", ben.Bearer(), &controller.NetworkConfigDeltaArgs{Signed: signed})
		var refusal model.ConfigLogRefusal
		if err != nil || status != http.StatusForbidden || json.Unmarshal(answer, &refusal) != nil || refusal.Code != "config_refused" ||
			refusal.Tip == nil || refusal.Tip.N != pin.GetVersion() || !bytes.Equal(refusal.Tip.Chain, pin.GetChain()) {
			t.Fatalf("Ben's unilateral suspension did not receive the config refusal at the same tip: HTTP %d, %v", status, err)
		}
		first, proposalId := proposeUserTeam4Authority(ctx, t, team, ben, bridge.SignedType_SIGNED_SUSPEND, suspend)
		if first.GetVersion() != pin.GetVersion()+1 || ana.Follower().Client().State().Suspended(fayId) {
			t.Fatal("Ben's signed proposal did not stay pending at the next position")
		}
		userTeam4CheckStanding(t, first, fayId, false, ana, fay, cleo)
		checkUserTeam4Socket(t, ana, fay, buildName, true)
		fayFlow.converse(t, closing, userTeam4Fay, "Fay with one signature")
		cleoFlow.converse(t, closing, userTeam4Cleo, "Cleo with one signature")

		if !userTeam4ContractForwards(ctx, ana, fay) {
			t.Fatal("Fay's open socket runs on no contract")
		}
		const adoptionBound = 5 * time.Second
		start := time.Now()
		revokeCtx, cancelRevoke := context.WithTimeout(ctx, adoptionBound)
		denial, err := team.FileStatement(revokeCtx, ana, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{ProposalId: proposalId})
		cancelRevoke()
		if err != nil || denial.GetVersion() != first.GetVersion()+1 {
			world.FailProgress(t, "Ana's completing signature", fmt.Errorf("pin %v after %d: %v", denial, first.GetVersion(), err), nil)
		}
		if state := ana.Follower().Client().State(); !state.Suspended(fayId) || len(state.OpenProposalIds()) != 0 {
			t.Fatal("the completing signature did not close the proposal and suspend Fay")
		}
		userTeam4CheckStanding(t, denial, fayId, true, ana, fay, cleo)
		fayFlow.expectRevoked(t, start.Add(adoptionBound))
		revokeElapsed := time.Since(start)
		if adoptionBound < revokeElapsed {
			t.Fatalf("both ends observed the counted suspension after %s, want at most %s", revokeElapsed, adoptionBound)
		}
		t.Logf("both ends observed the counted suspension by %s, at position %d", revokeElapsed, denial.GetVersion())
		cleoFlow.converse(t, closing, userTeam4Cleo, "Cleo after the completing signature")
		checkUserTeam4Socket(t, ana, fay, buildName, false)
		checkUserTeam4Socket(t, ana, cleo, buildName, true)
		denyUserTeam4Socket(ctx, t, fay, buildName)
		awaitUserTeam4SuspensionAtApi(ctx, t, team, ana, fay, denial)
		// api voids every service token from before the suspension and from the moments after it (§7.8), one signed for Fay
		// anew among them. The lift comes later than that: her laptop still holds its old token for the sockets service
		// then, and her first dial goes through on a new one.
		select {
		case <-time.After(model.DefaultSidecarRevSettings().NotBeforeMargin + time.Second):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		lift, liftId := proposeUserTeam4Authority(ctx, t, team, ben, bridge.SignedType_SIGNED_UNSUSPEND, &bridge.Unsuspend{
			Subject: fayId.Bytes(), SuspendId: suspendId.Bytes(),
		})
		if !ana.Follower().Client().State().Suspended(fayId) {
			t.Fatal("one signature lifted the counted suspension")
		}
		userTeam4CheckStanding(t, lift, fayId, true, ana, fay, cleo)
		grantStart := time.Now()
		grantCtx, cancelGrant := context.WithTimeout(ctx, adoptionBound)
		defer cancelGrant()
		grant, err := team.FileStatement(grantCtx, ana, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{ProposalId: liftId})
		if err != nil || grant.GetVersion() != lift.GetVersion()+1 || ana.Follower().Client().State().Suspended(fayId) {
			world.FailProgress(t, "lift the suspension by two signatures", fmt.Errorf("pin %v after %d: %v", grant, lift.GetVersion(), err), nil)
		}
		userTeam4CheckStanding(t, grant, fayId, false, ana, fay, cleo)
		var fayReturn *userTeam4SocketFlow
		// Fay's device first takes up again what a suspension that lasted took from it, and has the whole bound for that. The
		// service may still be on the way to the lift too, for as long as a server's gate has (§8.9): its ticket then names
		// the earlier position it was judged at, and Ana's laptop lets Fay in by its own reading of the newer one
		userRecoveryWait(grantCtx, t, fmt.Sprintf("Fay's ticket at the lift's position %d", grant.GetVersion()), func() (bool, error) {
			dial, err := fay.Sidecar().Dial(grantCtx, buildName, nil)
			if errors.Is(err, sidecar.ErrSocketUnavailable) {
				return false, err
			}
			if err != nil {
				t.Fatalf("%s opens %s after %s: %v", fay.Name, buildName, time.Since(grantStart), err)
			}
			flow := acceptUserTeam4Socket(grantCtx, t, fay, dial, build, buildName)
			if position := flow.listener.Ticket().GetPolicyVersion(); position < grant.GetVersion() {
				flow.dialer.Close()
				flow.listener.Close()
				return false, fmt.Errorf("the service judged Fay at position %d", position)
			}
			fayReturn = flow
			return true, nil
		})
		restoredGrantId := userTeam4BuildGrant(t, ana, fay, buildName)
		restoredTicket := userTeam4VerifiedTicket(t, ana, fayJoin.member.Name, fayReturn, fayBinding, grant, restoredGrantId)
		if !bytes.Equal(restoredGrantId, grantId) || restoredTicket == fayTicket || restoredTicket == cleoTicket {
			t.Fatal("Fay's restored socket did not use a fresh ticket for the original build rule")
		}
		fayReturn.converse(t, closing, userTeam4Fay, "Fay after the suspension lifts")
		if elapsed := time.Since(grantStart); adoptionBound < elapsed {
			t.Fatalf("Fay could use the restored grant after %s, want at most %s", elapsed, adoptionBound)
		} else {
			t.Logf("Fay used the restored grant in %s, at position %d", elapsed, grant.GetVersion())
		}
		cleoFlow.converse(t, closing, userTeam4Cleo, "Cleo after Fay reconnects")
		if qualification != nil {
			// Consecutive seeds use the owner's, an admin's and a member's normal reads.
			readers := [...]*sidecart3.T3Device{ana, ben, cleo}
			reader := readers[qualification.seed%uint64(len(readers))]
			qualification.verifiedCuts = checkUserTeam4ConfigAvailability(ctx, t, world, reader, grant, policy, qualification.chaos)
		}
		checkUserTeam4HostedLog(ctx, t, team, before, grant, ben, ana, grantId, buildName, restrictedName)
		// what each of them read of the other's words on the build socket
		screens := closing.Screens()
		screens.Says(userTeam1Ana, userTeam4Socket, "Fay before the proposal", "Fay after the suspension lifts", "Cleo after Fay reconnects")
		screens.Says(userTeam4Fay, userTeam4Socket, "Fay with one signature", "Fay after the suspension lifts")
		screens.Says(userTeam4Cleo, userTeam4Socket, "Cleo after the completing signature", "Cleo after Fay reconnects")
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: userTeam1Ana, ben.Sidecar().Identity().SidecarId: "Ben's laptop",
				fayId: userTeam4Fay, cleo.Sidecar().Identity().SidecarId: userTeam4Cleo,
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, reached: true,
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"admin_set by Ana's laptop",
				// Ben proposes to suspend Fay and to lift it, and Ana signs both
				"authority_proposal by Ben's laptop", "authority_cosign by Ana's laptop",
				"authority_proposal by Ben's laptop", "authority_cosign by Ana's laptop",
			},
		})
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// Uses the admitted device's fresh EVS ref read to witness the cut and verify
// the signed configuration served after the same private service restarts.
func checkUserTeam4ConfigAvailability(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device,
	grant *bridge.AuthPin, policy []byte, chaos bool) int {
	t.Helper()
	follower := device.Follower()
	state := follower.Client().State()
	base := state.Base()
	reader, ok := follower.Heads().(sidecar.ConfigHeadTipReader)
	if !ok || !state.OnChain(grant) || base.GetConfigVersion() == 0 {
		t.Fatalf("%s has no signed config ref at Team authority position %d", device.Name, grant.GetVersion())
	}
	read := func() (*sidecar.ConfigHead, uint64, [sha256.Size]byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return reader.CurrentConfigHead(window)
	}
	verifyPolicy := func() {
		t.Helper()
		head, version, chain, err := read()
		if err != nil || head == nil || version != base.GetConfigVersion() || !bytes.Equal(chain[:], base.GetConfigHeadSha256()) {
			t.Fatalf("%s did not read the config ref named by the signed base: %v", device.Name, err)
		}
		source, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
		if err != nil || !bytes.Equal(source, policy) {
			t.Fatalf("%s did not read the exact authored policy: %v", device.Name, err)
		}
	}
	verifyPolicy()
	t.Logf("TEAM-4 %s read the authored policy at signed config version %d", device.Name, base.GetConfigVersion())
	if !chaos {
		return 0
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS block: %v", err)
	}
	head, version, _, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if head != nil || version != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("%s's authorized config read did not see a retryable EVS 503: %v", device.Name, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("the private EVS block changed before the admitted device witnessed the cut")
	}
	t.Logf("TEAM-4 %s observed the hosted EVS 503 on an authorized config read", device.Name)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS block: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("the private EVS block did not start exactly one new run")
	}
	verifyPolicy()
	t.Logf("TEAM-4 %s recovered the same signed config version %d and exact authored policy", device.Name, base.GetConfigVersion())
	return 1
}

// Uses the normal invite, join and device-admission path for each signer.
func enrollUserTeam4Member(ctx context.Context, t testing.TB, world *World, team *WorldTeam, inviter *sidecart3.T3Device, name string, role bridge.MemberRole) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	join := userTeam4Enroll(ctx, t, world, team, inviter, name, role, false)
	return join.member, join.device
}

type userTeam4Join struct {
	member          *WorldTeamMember
	device          *sidecart3.T3Device
	admissionSha256 []byte
}

func userTeam4Enroll(ctx context.Context, t testing.TB, world *World, team *WorldTeam, inviter *sidecart3.T3Device, name string, role bridge.MemberRole, verifyInvitation bool) *userTeam4Join {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if verifyInvitation {
		userTeam4PersonalSession(ctx, t, person)
	}
	invite, err := team.Invite(ctx, team.Owner, inviter, person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := team.AdmitMember(ctx, inviter, member)
	if err != nil {
		t.Fatal(err)
	}
	if verifyInvitation {
		userTeam4SwitchToTeam(ctx, t, world, team, member)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatal(err)
	}
	join := &userTeam4Join{member: member, device: devices[0]}
	if verifyInvitation {
		join.admissionSha256 = userTeam4VerifyInvitation(t, inviter, join, invite.invite.Fragment(), pin)
	}
	return join
}

// Opens the normal network session for a fixture person's verified personal account.
func userTeam4PersonalSession(ctx context.Context, t testing.TB, person *WorldPerson) {
	t.Helper()
	token, signIn, err := model.MintNetworkSignIn(ctx, person.UserId, person.PersonalNetworkId, "password", false)
	if err != nil || token == "" || signIn == nil || signIn.UserId != person.UserId || signIn.NetworkId != person.PersonalNetworkId || signIn.MemberId != nil {
		t.Fatalf("open %s's personal network session: %v", person.Name, err)
	}
	person.PersonalRoot = "Bearer " + token
}

// Opens the Owner's session on her own network, which became the team in place (decision 854) and so names her membership.
func userTeam4OwnerSession(ctx context.Context, t testing.TB, owner *WorldTeamMember) {
	t.Helper()
	token, signIn, err := model.MintNetworkSignIn(ctx, owner.UserId, owner.PersonalNetworkId, "password", false)
	if err != nil || token == "" || signIn == nil || signIn.UserId != owner.UserId || signIn.NetworkId != owner.PersonalNetworkId ||
		signIn.MemberId == nil || sidecar.Id(*signIn.MemberId) != owner.MemberId {
		t.Fatalf("open %s's session on the team: %v", owner.Name, err)
	}
	owner.Root = "Bearer " + token
}

func userTeam4SwitchToTeam(ctx context.Context, t testing.TB, world *World, team *WorldTeam, member *WorldTeamMember) {
	t.Helper()
	status, reply, err := world.T3().Api().Call(ctx, http.MethodPost, "/auth/network-switch", member.PersonalRoot,
		&controller.NetworkSwitchArgs{NetworkId: team.NetworkId})
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s switches to the invited team: HTTP %d, %v", member.Name, status, err)
	}
	var switched controller.NetworkSwitchResult
	if err := json.Unmarshal(reply, &switched); err != nil || switched.Error != nil || switched.ByJwt == "" ||
		switched.NetworkId == nil || *switched.NetworkId != team.NetworkId ||
		switched.MemberId == nil || sidecar.Id(*switched.MemberId) != member.MemberId {
		t.Fatalf("%s's team session did not bind the expected membership: %v", member.Name, err)
	}
	member.Root = "Bearer " + switched.ByJwt
}

// Checks the invitation pin and its signed admission on both devices before later policy bases roll history forward.
func userTeam4VerifyInvitation(t testing.TB, inviter *sidecart3.T3Device, join *userTeam4Join, fragment *sidecar.MemberInviteFragment, memberPin *bridge.AuthPin) []byte {
	t.Helper()
	inviterIdentity := inviter.Sidecar().Identity()
	identity := join.device.Sidecar().Identity()
	invitePin := fragment.Pin()
	if fragment.InviterSidecarId != inviterIdentity.SidecarId || !worldAdmissionKeyMatchesHash(inviterIdentity.IdentityPublicKey, fragment.InviterIdentityKeySha256) ||
		invitePin.GetVersion() >= memberPin.GetVersion() || join.device.MemberId != join.member.MemberId || identity.SidecarId == inviterIdentity.SidecarId {
		t.Fatalf("%s's invite did not precede the signed membership on a distinct device", join.member.Name)
	}
	inviterState := inviter.Follower().Client().State()
	joinedState := join.device.Follower().Client().State()
	for _, state := range []*sidecar.ConfigState{inviterState, joinedState} {
		if !state.OnChain(invitePin) || !state.OnChain(memberPin) ||
			!bytes.Equal(state.Member(join.member.MemberId).GetMemberId(), join.member.MemberId.Bytes()) {
			t.Fatalf("%s's invite and membership did not verify on both devices", join.member.Name)
		}
	}
	anchor, err := join.device.Sidecar().Anchor()
	if err != nil || !bytes.Equal(anchor.GenesisSha256, fragment.GenesisSha256) {
		t.Fatalf("%s's follower did not verify the invitation's network: %v", join.member.Name, err)
	}
	admission := joinedState.SidecarRow(identity.SidecarId)
	signers := admission.GetAdmissionSigners()
	if !proto.Equal(admission, inviterState.SidecarRow(identity.SidecarId)) ||
		!bytes.Equal(admission.GetSidecarId(), identity.SidecarId.Bytes()) || !bytes.Equal(admission.GetMemberId(), join.member.MemberId.Bytes()) ||
		!worldAdmissionKeyEqual(inviterState.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) ||
		!worldAdmissionKeyEqual(joinedState.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) || admission.GetIdentityAlg() != model.SidecarIdentityAlgDouble ||
		admission.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) ||
		admission.GetAdmittedAt() <= memberPin.GetVersion() || admission.GetRevokedAt() != 0 || admission.GetParkedAt() != 0 ||
		len(admission.GetAdmissionSha256()) != sha256.Size || len(signers) != 1 || !bytes.Equal(signers[0], inviterIdentity.SidecarId.Bytes()) {
		t.Fatalf("%s's first device lacked Ana's matching signed invitation admission", join.member.Name)
	}
	return bytes.Clone(admission.GetAdmissionSha256())
}

// Reads the current, dual-signed client binding through Ana's own authenticated client.
func userTeam4ReadBinding(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device, join *userTeam4Join, pin *bridge.AuthPin) *sidecar.SidecarIdentityBinding {
	t.Helper()
	identity := join.device.Sidecar().Identity()
	for _, device := range []*sidecart3.T3Device{ana, join.device} {
		state := device.Follower().Client().State()
		admission := state.SidecarRow(identity.SidecarId)
		if !state.OnChain(pin) || state.Member(join.member.MemberId).GetRole() != join.member.Role ||
			!bytes.Equal(admission.GetAdmissionSha256(), join.admissionSha256) ||
			admission.GetRevokedAt() != 0 || admission.GetParkedAt() != 0 {
			t.Fatalf("%s did not verify %s's admission and role at the saved socket rules", device.Name, join.member.Name)
		}
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/identity/"+identity.SidecarId.String(), ana.Bearer(), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("Ana reads %s's same-team client binding: HTTP %d, %v", join.member.Name, status, err)
	}
	var record controller.GetSidecarIdentityResult
	if err := json.Unmarshal(body, &record); err != nil || record.SidecarId != server.Id(identity.SidecarId) ||
		record.Status != model.SidecarIdentityStatusActive || record.IdentityAlg != model.SidecarIdentityAlgDouble ||
		!bytes.Equal(record.IdentityPublicKey, identity.IdentityPublicKey) || len(record.Bindings) != 1 || !bytes.Equal(record.Binding, record.Bindings[0]) {
		t.Fatalf("%s's stored first binding did not match the admitted identity: %v", join.member.Name, err)
	}
	binding, err := sidecar.VerifySidecarIdentityBinding(record.Binding)
	if err != nil || binding.Generation != 1 || binding.Generation != identity.Generation || binding.NetworkId != sidecar.Id(team.NetworkId) ||
		binding.SidecarId != identity.SidecarId || binding.ClientId != identity.ClientId ||
		!bytes.Equal(binding.IdentityPublicKey, identity.IdentityPublicKey) || !bytes.Equal(binding.ClientPublicKey, identity.ClientPublicKey) {
		t.Fatalf("%s's signed first binding did not verify for that enrolled client: %v", join.member.Name, err)
	}
	return binding
}

// Matches the listener's service-verified ticket to the invited client and local rule.
func userTeam4VerifiedTicket(t testing.TB, ana *sidecart3.T3Device, peerName string, flow *userTeam4SocketFlow, binding *sidecar.SidecarIdentityBinding, pin *bridge.AuthPin, grantId []byte) sidecar.Id {
	t.Helper()
	ticket := flow.listener.Ticket()
	ticketId, err := sidecar.IdFromBytes(ticket.GetTicketId())
	if err != nil || len(flow.listener.SignedTicket()) == 0 || !proto.Equal(ticket, flow.dialer.Ticket()) ||
		!bytes.Equal(ticket.GetNetworkId(), binding.NetworkId.Bytes()) || !bytes.Equal(ticket.GetDialerNetworkId(), binding.NetworkId.Bytes()) ||
		!bytes.Equal(ticket.GetDialerClientId(), binding.ClientId.Bytes()) ||
		!bytes.Equal(ticket.GetListenerClientId(), ana.Sidecar().Identity().ClientId.Bytes()) ||
		ticket.GetPolicyVersion() < pin.GetVersion() || !bytes.Equal(ticket.GetGrantId(), grantId) ||
		ticket.GetName() != "" || len(ticket.GetNameToken()) == 0 {
		t.Fatalf("%s's accepted ticket at position %d, for position %d, did not bind the invited client, listener and authored build rule: %v",
			peerName, ticket.GetPolicyVersion(), pin.GetVersion(), err)
	}
	return ticketId
}

// Saves the ordinary encrypted socket key file through the confirmed config writer.
func installUserTeam4SocketKey(ctx context.Context, t testing.TB, team *WorldTeam, owner *sidecart3.T3Device) {
	t.Helper()
	writer := owner.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the owner has no verified config writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	encoded, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(encoded)
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadSocketKeyPath, encoded)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
}

// Gives both peers the build socket and leaves the live maintenance socket closed to them.
func userTeam4SocketPolicy(t testing.TB, owner, fay, cleo *sidecart3.T3Device, buildName, restrictedName string) []byte {
	t.Helper()
	selector := func(device *sidecart3.T3Device) string {
		return "sidecar:" + device.Sidecar().Identity().SidecarId.String()
	}
	build, restricted := "sock:"+buildName, "sock:"+restrictedName
	source, err := json.Marshal(map[string]any{
		"grants": []map[string]any{
			{"src": []string{selector(owner)}, "dst": []string{build, restricted}, "allow": []string{"listen"}},
			{"id": userTeam4BuildRuleName, "note": userTeam4BuildRuleNote, "src": []string{selector(fay), selector(cleo)}, "dst": []string{build}, "allow": []string{"dial"}},
		},
		"tests": []map[string]any{
			{"src": selector(fay), "accept": []string{build + "#dial"}, "deny": []string{restricted + "#dial"}},
			{"src": selector(cleo), "accept": []string{build + "#dial"}, "deny": []string{restricted + "#dial"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// Opens one ordinary authority proposal on the signer's current verified pin.
func proposeUserTeam4Authority(ctx context.Context, t testing.TB, team *WorldTeam, signer *sidecart3.T3Device, kind bridge.SignedType, body proto.Message) (*bridge.AuthPin, []byte) {
	t.Helper()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	header := &bridge.StatementHeader{
		NetworkId: sidecar.Id(team.NetworkId).Bytes(), At: signer.Follower().Client().Pin(),
		Nonce: nonce[:], NotAfterMs: time.Now().Add(time.Minute).UnixMilli(),
	}
	switch statement := body.(type) {
	case *bridge.Suspend:
		statement.Header = header
	case *bridge.Unsuspend:
		statement.Header = header
	default:
		t.Fatalf("unexpected authority statement %T", body)
	}
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := team.FileStatement(ctx, signer, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, &protocol.AuthorityProposal{
		StatementType: uint32(kind), Statement: wire,
	})
	if err != nil {
		t.Fatalf("file %s's %s proposal: %v", signer.Name, kind, err)
	}
	proposals := signer.Follower().Client().State().OpenProposalIds()
	if len(proposals) != 1 {
		t.Fatalf("%s's %s left %d open proposals, want 1", signer.Name, kind, len(proposals))
	}
	return pin, proposals[0]
}

// Checks the signed authority position and its effect in each device's verified configuration.
func userTeam4CheckStanding(t testing.TB, pin *bridge.AuthPin, subject sidecar.Id, suspended bool, devices ...*sidecart3.T3Device) {
	t.Helper()
	for _, device := range devices {
		state := device.Follower().Client().State()
		if !state.OnChain(pin) || state.Suspended(subject) != suspended {
			t.Fatalf("%s did not verify suspension=%t at the signed position %d", device.Name, suspended, pin.GetVersion())
		}
	}
}

// Reads the same decision and opaque rule id used by the ACL check surface.
func checkUserTeam4Socket(t testing.TB, listener, peer *sidecart3.T3Device, name string, allowed bool) []byte {
	t.Helper()
	decision := listener.Follower().AclEngine().Check(sidecar.AclSidecarSubject(peer.Sidecar().Identity().SidecarId),
		protocol.AclAction_ACL_ACTION_DIAL, sidecar.AclResource{Kind: sidecar.AclResourceSocket, Name: name}, time.Now())
	if decision.Allowed != allowed || (allowed && len(decision.GrantId) == 0) {
		t.Fatalf("ACL check for %s on %s: %+v, want allowed=%t", peer.Name, name, decision, allowed)
	}
	return decision.GrantId
}

func userTeam4BuildGrant(t testing.TB, ana, peer *sidecart3.T3Device, name string) []byte {
	t.Helper()
	grantId := checkUserTeam4Socket(t, ana, peer, name, true)
	if !slices.ContainsFunc(ana.Follower().AclLocal().Rules, func(rule sidecar.AclLocalRule) bool {
		return bytes.Equal(rule.RuleId.Bytes(), grantId) && rule.DocumentId == userTeam4BuildRuleName && rule.Note == userTeam4BuildRuleNote
	}) {
		t.Fatal("the device's ACL check did not name the authored rule")
	}
	return grantId
}

// Reads api's stored log and projection for the five writes. The device's
// decision links to the stored rule id and its authored text stays private.
func checkUserTeam4HostedLog(ctx context.Context, t testing.TB, team *WorldTeam, before uint64, tip *bridge.AuthPin, ben, ana *sidecart3.T3Device, ruleId []byte, buildName, restrictedName string) {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	read, err := sequencer.Read(ctx, team.NetworkId, before)
	if err != nil || read.More || !proto.Equal(read.Tip, tip) || len(read.Entries) != 5 || len(read.Rows) != 1 {
		t.Fatalf("the hosted log did not retain the one base and four authority entries ending at %d: %v", tip.GetVersion(), err)
	}
	benId, anaId := ben.Sidecar().Identity().SidecarId, ana.Sidecar().Identity().SidecarId
	for i, expected := range []struct {
		kind   uint32
		signed bridge.SignedType
		signer sidecar.Id
	}{
		{bridge.AuthEntryKindBase, bridge.SignedType_SIGNED_PROJECTION_HEADER, benId},
		{bridge.AuthEntryKindStatement, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, benId},
		{bridge.AuthEntryKindStatement, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, anaId},
		{bridge.AuthEntryKindStatement, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, benId},
		{bridge.AuthEntryKindStatement, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, anaId},
	} {
		entry := &bridge.AuthEntry{}
		signed := &bridge.Signed{}
		if proto.Unmarshal(read.Entries[i], entry) != nil || proto.Unmarshal(entry.GetBody(), signed) != nil ||
			entry.GetN() != before+uint64(i)+1 || entry.GetKind() != expected.kind || signed.GetType() != uint32(expected.signed) ||
			!bytes.Equal(signed.GetSignerId(), expected.signer.Bytes()) {
			t.Fatalf("stored log entry %d has an unexpected signer or statement", before+uint64(i)+1)
		}
	}
	rows := &bridge.ProjectionRows{}
	acl := &protocol.AclRows{}
	if proto.Unmarshal(read.Rows[0], rows) != nil || proto.Unmarshal(rows.GetAcl(), acl) != nil || !acl.GetHasDocument() ||
		!slices.ContainsFunc(acl.GetRules(), func(rule *protocol.AclRule) bool { return bytes.Equal(rule.GetRuleId(), ruleId) }) {
		t.Fatal("the hosted projection missed the rule id the device served")
	}
	for _, wire := range append(read.Entries, read.Rows[0]) {
		for _, text := range []string{userTeam4BuildRuleName, userTeam4BuildRuleNote, buildName, restrictedName} {
			if bytes.Contains(wire, []byte(text)) {
				t.Fatal("the hosted log or projection exposed plaintext rule details")
			}
		}
	}
}

// Whether a contract between the two devices still forwards at the platform, whichever of them opened it.
func userTeam4ContractForwards(ctx context.Context, a, b *sidecart3.T3Device) bool {
	aId, bId := server.Id(a.Sidecar().Identity().ClientId), server.Id(b.Sidecar().Identity().ClientId)
	return model.HasOpenContractHole(ctx, aId, bId) || model.HasOpenContractHole(ctx, bId, aId)
}

// Waits until api's worker carried the suspension out (§8.6's one switch): the network's admin events name the entry
// that took effect and the device it suspended, and no contract the device opened before it forwards any more.
func awaitUserTeam4SuspensionAtApi(ctx context.Context, t testing.TB, team *WorldTeam, peer, suspended *sidecart3.T3Device, pin *bridge.AuthPin) {
	t.Helper()
	suspendedId := server.Id(suspended.Sidecar().Identity().SidecarId)
	userRecoveryWait(ctx, t, fmt.Sprintf("what entry %d ends at api", pin.GetVersion()), func() (bool, error) {
		recorded := slices.ContainsFunc(model.GetNetworkAdminEvents(ctx, team.NetworkId, 0, 1000), func(event *model.NetworkAdminEvent) bool {
			return event.Action == model.AdminEventActionConfigPrefix+"authority_cosign" && event.TargetKind == model.AdminEventTargetSidecar &&
				event.TargetId != nil && *event.TargetId == suspendedId
		})
		if !recorded {
			return false, errors.New("no admin event names the suspended device")
		}
		if userTeam4ContractForwards(ctx, peer, suspended) {
			return false, errors.New("a contract of the suspended device still forwards")
		}
		return true, nil
	})
}

// Checks the genuine dial refusal against a listener that is otherwise available. A service that has not read the
// network's log to its end answers unavailable and a time to ask again (§9.10), which is no verdict and is waited out.
func denyUserTeam4Socket(ctx context.Context, t testing.TB, device *sidecart3.T3Device, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	userRecoveryWait(ctx, t, fmt.Sprintf("the policy's denial of %s's dial to %s", device.Name, name), func() (bool, error) {
		conn, err := device.Sidecar().Dial(ctx, name, nil)
		if conn != nil {
			conn.Close()
			t.Fatalf("%s reached %s", device.Name, name)
		}
		var code *sidecar.SocketCodeError
		if errors.Is(err, sidecar.ErrSocketUnavailable) && errors.As(err, &code) && 0 < code.RetryAfter {
			return false, err
		}
		if !errors.Is(err, sidecar.ErrSocketDenied) && !errors.Is(err, sidecar.ErrSocketNoListener) {
			t.Fatalf("%s's dial to %s returned a different result from the policy denial: %v", device.Name, name, err)
		}
		return true, nil
	})
}

// The two application ends of one admitted socket stream.
type userTeam4SocketFlow struct {
	dialer   *sidecar.SocketConn
	listener *sidecar.SocketConn
}

// Opens a fresh socket through the hosted service and consumes its matching accept.
func openUserTeam4Socket(ctx context.Context, t testing.TB, device *sidecart3.T3Device, listener *sidecar.SocketListener, name string) *userTeam4SocketFlow {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var dial *sidecar.SocketConn
	// a service that has not read the statement that let the device in yet answers as in denyUserTeam4Socket
	userRecoveryWait(ctx, t, fmt.Sprintf("%s's dial to %s", device.Name, name), func() (bool, error) {
		conn, err := device.Sidecar().Dial(ctx, name, nil)
		var code *sidecar.SocketCodeError
		if errors.Is(err, sidecar.ErrSocketUnavailable) && errors.As(err, &code) && 0 < code.RetryAfter {
			return false, err
		}
		if err != nil {
			t.Fatalf("%s opens %s: %v", device.Name, name, err)
		}
		dial = conn
		return true, nil
	})
	return acceptUserTeam4Socket(ctx, t, device, dial, listener, name)
}

// Takes device's dial of name at its listener.
func acceptUserTeam4Socket(ctx context.Context, t testing.TB, device *sidecart3.T3Device, dial *sidecar.SocketConn, listener *sidecar.SocketListener, name string) *userTeam4SocketFlow {
	t.Helper()
	t.Cleanup(func() { dial.Close() })
	accept, err := listener.AcceptSocket(ctx)
	if err != nil {
		t.Fatalf("accept %s's %s: %v", device.Name, name, err)
	}
	t.Cleanup(func() { accept.Close() })
	if dial.LocalAddr().String() != accept.RemoteAddr().String() || dial.RemoteAddr().String() != accept.LocalAddr().String() {
		t.Fatal("the accepted socket has different endpoints from the dial")
	}
	return &userTeam4SocketFlow{dialer: dial, listener: accept}
}

// Sends and reads a fresh challenge in both directions on the existing stream.
func (self *userTeam4SocketFlow) exchange(t testing.TB, challenge string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, pair := range [][2]*sidecar.SocketConn{{self.dialer, self.listener}, {self.listener, self.dialer}} {
		if err := pair[0].SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := pair[1].SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(pair[0], challenge); err != nil {
			t.Fatalf("the socket could not write %q: %v", challenge, err)
		}
		received := make([]byte, len(challenge))
		if _, err := io.ReadFull(pair[1], received); err != nil || !bytes.Equal(received, []byte(challenge)) {
			t.Fatalf("the socket's %q challenge returned %q: %v", challenge, received, err)
		}
	}
}

// TEAM-4's devices beside Ana's, and what each of the four reads of the others' words, as its close names them.
const (
	userTeam4Fay    = "Fay's laptop"
	userTeam4Cleo   = "Cleo's laptop"
	userTeam4Socket = "the build socket"
)

// As exchange, for TEAM-4's close: device and Ana's laptop each read what the other wrote, and no service holds it.
func (self *userTeam4SocketFlow) converse(t testing.TB, closing *caseClose, device string, challenge string) {
	t.Helper()
	self.exchange(t, challenge)
	closing.Plant(closing.currentCapture(), "words on a socket", challenge)
	closing.Screens().Showed(userTeam1Ana, userTeam4Socket, challenge)
	closing.Screens().Showed(device, userTeam4Socket, challenge)
}

// Waits for the real revocation reset on both ends within one absolute deadline.
func (self *userTeam4SocketFlow) expectRevoked(t testing.TB, deadline time.Time) {
	t.Helper()
	for _, end := range []*sidecar.SocketConn{self.dialer, self.listener} {
		if err := end.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		var data [1]byte
		_, err := end.Read(data[:])
		var reset *sidecar.SocketCodeError
		if !errors.As(err, &reset) || reset.ResetCode != protocol.StreamResetCode_RST_REVOKED {
			t.Fatalf("the counted suspension did not reset the stream at %s: %v", end.LocalAddr(), err)
		}
	}
}
