//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-3's hosted enrollment uses the real enrollment API, SDK approvals and
// signed device and address records. The fixture supplies the QR payload,
// managed profile and private guest startup data.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

type userTeam3Qualification struct {
	seed         uint64
	chaos        bool
	verifiedCuts int
	storeFaults  atomic.Int64
	completed    bool
}

func newUserTeam3Qualification(t *testing.T) *userTeam3Qualification {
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
		t.Fatal("TEAM-3 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	qualification := &userTeam3Qualification{seed: seed, chaos: chaosMode == "1"}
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
			t.Fatalf("TEAM-3 finished=%t, verified %d approver stops (want %d), and observed %d store faults",
				qualification.completed, qualification.verifiedCuts, wantCuts, storeFaults)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-3","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, qualification.chaos, qualification.verifiedCuts)
	})
	return qualification
}

// The phone Ben answers on, as TEAM-3's close names it.
const userTeam3BenPhone = "Ben's phone"

// Ben's admissions join a member phone, two managed laptops, a server and a
// guest enrolled under his membership. A pre-approved key lets a server in by itself, until its creator loses the
// keys permission: its next use is refused, while the devices admitted before stay.
func TestE2eUserTeam3(t *testing.T) {
	qualification := newUserTeam3Qualification(t)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "TEAM-3", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Ben lets devices in, and the case holds what his keys' list shows of a key itself"
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount, settings.CaseClose = 0, closing
		})
		defer world.Close()
		defer space.Close()
		if qualification != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				qualification.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "managed-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("create the enrollment team: %v", err)
		}
		ana := team.Owner.Devices()[0]
		ben, benAdmin := userTeam3Admin(ctx, t, world, team, ana)
		benAdminId := benAdmin.Sidecar().Identity().SidecarId
		if err := closing.Surprises().Expect("Ben's laptop warns of the phone Ana lets in under his name, which none of his own signed (DESIGN.md 5.6)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		benPhone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(ben.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer benPhone.close(t)
		benPhoneCore := benPhone.app.Core()
		phoneIdentity := benPhoneCore.Identity()
		phonePin, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			NetworkId: sidecar.Id(team.NetworkId).Bytes(), SidecarId: phoneIdentity.SidecarId.Bytes(),
			IdentityPublicKey: phoneIdentity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble, MemberId: ben.MemberId.Bytes(),
		})
		if err != nil {
			t.Fatalf("admit the SDK phone as Ben's existing approval device: %v", err)
		}
		benConfig, err := benPhoneCore.ConfigFollower().WaitStanding(ctx)
		if err != nil {
			t.Fatalf("Ben's SDK phone does not follow the signed config: %v", err)
		}
		approvals := benPhone.app.GetApprovals()
		if approvals == nil {
			t.Fatal("Ben's SDK phone has no approval view")
		}
		before, err := benConfig.WaitFor(ctx, phonePin.GetVersion())
		if err != nil {
			t.Fatalf("Ben's SDK phone did not apply its own admission: %v", err)
		}
		if role := before.Member(ben.MemberId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_ADMIN {
			t.Fatalf("Ben's membership has signed role %s at admission", role)
		}
		if !benPhoneCore.Admitted() || before.SidecarRow(phoneIdentity.SidecarId) == nil {
			t.Fatal("Ana's admission did not make the SDK phone a live device")
		}
		beforeConsent, err := before.Acl()
		if err != nil {
			t.Fatal(err)
		}
		if !beforeConsent.ConsentedFor(benAdminId, ben.MemberId) {
			t.Fatal("Ben's first invited device has no consent in the SDK phone's verified state")
		}
		if beforeConsent.ConsentedFor(phoneIdentity.SidecarId, ben.MemberId) {
			t.Fatal("Ana's admission incorrectly consented a phone on Ben's behalf")
		}

		anchor, err := ana.Sidecar().Anchor()
		if err != nil || anchor == nil {
			t.Fatalf("read the enrollment team's expected genesis: %v", err)
		}
		anchorPin := ana.Follower().Client().Pin()
		enrollAnchor := &sidecar.SidecarEnrollAnchor{
			GenesisSha256: anchor.GenesisSha256, HeadVersion: anchorPin.GetVersion(), HeadChain: anchorPin.GetChain(),
		}
		// The QR carrier delivers the issued auth key to the new member device.
		qr := userTeam3IssueKey(ctx, t, world, ben.Root, sidecar.Id{}, 1, false)
		phone := userTeam3Enroll(ctx, t, world, team, "qr-phone", qr.AuthKey, enrollAnchor)

		// Ana's admission named Ben's account. Ben's consented device still has to
		// confirm the SDK phone before it can consent another device of his own.
		observer := ana.Follower().Client()
		// what the close reads of the log, before each saved policy lets go of it
		hear := func() {
			t.Helper()
			hearUserNetLog(ctx, t, closing, observer)
		}
		hear()
		request := userTeam3AdmissionItem(t, benPhoneCore, approvals, ben.MemberId, phone)
		userTeam3ApprovalRefusal(ctx, t, approvals, request.ApprovalId)
		if err := observer.CatchUp(ctx); err != nil || observer.State().SidecarRow(phone.Sidecar().Identity().SidecarId) != nil {
			t.Fatalf("the refused decision did not leave the QR device pending: %v", err)
		}
		confirm, err := team.FileStatement(ctx, benAdmin, bridge.SignedType_SIGNED_OWNER_CONFIRM, &protocol.OwnerConfirm{
			SidecarId: phoneIdentity.SidecarId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Ben's consented device confirms his SDK phone: %v", err)
		}
		confirmed, err := benConfig.WaitFor(ctx, confirm.GetVersion())
		if err != nil {
			t.Fatalf("the phone did not follow Ben's owner confirmation: %v", err)
		}
		confirmedAcl, err := confirmed.Acl()
		if err != nil || !confirmedAcl.ConsentedFor(phoneIdentity.SidecarId, ben.MemberId) {
			t.Fatalf("Ben's confirmation did not confer his consent on the phone: %v", err)
		}
		ready := userTeam3AdmissionItem(t, benPhoneCore, approvals, ben.MemberId, phone)
		if ready.ApprovalId.String() != request.ApprovalId.String() {
			t.Fatal("Ben's consent did not preserve the waiting QR request")
		}
		userTeam3ApproveMember(ctx, t, approvals, ready, phone.Name)
		if err := observer.CatchUp(ctx); err != nil || observer.State().SidecarRow(phone.Sidecar().Identity().SidecarId) == nil {
			t.Fatalf("Ana did not observe the SDK's signed QR admission: %v", err)
		}
		t.Log("Ben's SDK refused the QR request before consent and signed its admission after his OwnerConfirm")

		guestKey := userTeam3IssueKey(ctx, t, world, ben.Root, sidecar.Id{}, 1, false)
		guest := userTeam3Enroll(ctx, t, world, team, "sponsored-guest", guestKey.AuthKey, enrollAnchor)
		guestId := guest.Sidecar().Identity()
		guestJwt, err := session.ParseByJwt(ctx, world.T3().Api().ClientToken(guestId.ClientId))
		if err != nil || guestJwt == nil || guestJwt.MemberId == nil || sidecar.Id(*guestJwt.MemberId) != ben.MemberId || guestJwt.UserId != ben.UserId {
			t.Fatalf("the guest did not enroll on Ben's live membership: %v", err)
		}
		guestItem := userTeam3AdmissionItem(t, benPhoneCore, approvals, ben.MemberId, guest)
		userTeam3ApproveMember(ctx, t, approvals, guestItem, guest.Name)
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatalf("Ana could not follow Ben's signed guest admission before the policy preview: %v", err)
		}
		userTeam3ObserveAdmission(ctx, t, observer, guest, phoneIdentity.SidecarId, ben.MemberId, sidecar.Id{})
		t.Log("Ana verified Ben's signed guest admission before the ACL preview")

		hear()
		// The saved policy expands the tag owners from the signed Admin set.
		policy := `{"tagOwners":{"tag:managed":["autogroup:admin"],"tag:server":["autogroup:admin"]},"grants":[]}`
		policyPin, err := team.SaveAclPolicy(ctx, ana, policy)
		if err != nil {
			t.Fatalf("save the managed and server tags with Ben's signed role: %v", err)
		}
		// A head edit preserves the previous fold. Expand the tags from the
		// signed AdminSet by publishing a base that includes the intervening entries.
		writer := observer.ConfirmedWriter()
		if writer == nil {
			t.Fatal("Ana's device has no confirmed config writer")
		}
		hear()
		foldPin, err := writer.PublishBase(ctx, true)
		if err != nil {
			t.Fatalf("publish the base that folds Ben's signed tag authority: %v", err)
		}
		tagState, err := benAdmin.Follower().Client().WaitFor(ctx, foldPin.GetVersion())
		if err != nil {
			t.Fatalf("Ben's admin device did not apply the tag policy: %v", err)
		}
		if tagState.Base().GetFoldedThrough() < policyPin.GetVersion() {
			t.Fatalf("Ben's verified base folded through %d before the tag policy at %d", tagState.Base().GetFoldedThrough(), policyPin.GetVersion())
		}
		managedTag := userTeam3Tag(t, team, tagState, benAdminId, "managed")
		serverTag := userTeam3Tag(t, team, tagState, benAdminId, "server")
		profile := userTeam3IssueKey(ctx, t, world, ben.Root, managedTag, 2, false)
		serverKey := userTeam3IssueKey(ctx, t, world, ben.Root, serverTag, 1, false)
		// Ben's phone makes the pre-approved key, whose Delegation it signs once it has read the tag's policy. His sign-in is
		// what the Team routes take
		space.GetApi().SetByJwt(strings.TrimPrefix(ben.Root, "Bearer "))
		benPhone.app.Team().SetApi(space.GetApi())
		if _, err := benConfig.WaitFor(ctx, foldPin.GetVersion()); err != nil {
			t.Fatalf("Ben's phone did not apply the tag policy: %v", err)
		}
		preApproved, delegationId := userTeam3PreApprovedKeyInTheApp(t, benPhone.app, serverTag, 2)
		serverDevice := userTeam3Enroll(ctx, t, world, team, "key-server", serverKey.AuthKey, enrollAnchor)
		laptops := []*sidecart3.T3Sidecar{
			userTeam3Enroll(ctx, t, world, team, "managed-laptop-one", profile.AuthKey, enrollAnchor),
			userTeam3Enroll(ctx, t, world, team, "managed-laptop-two", profile.AuthKey, enrollAnchor),
		}

		// The management selection submits one signed admission for each selected tagged device.
		userTeam3AdmitTagged(ctx, t, team, benAdmin, serverDevice, serverTag)
		for _, laptop := range laptops {
			userTeam3AdmitTagged(ctx, t, team, benAdmin, laptop, managedTag)
		}
		if err := benConfig.CatchUp(ctx); err != nil {
			t.Fatalf("follow the completed admissions: %v", err)
		}
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatalf("Ana could not observe Ben's signed admissions: %v", err)
		}
		for _, want := range []struct {
			device *sidecart3.T3Sidecar
			signer sidecar.Id
			tag    sidecar.Id
		}{
			{device: phone, signer: phoneIdentity.SidecarId},
			{device: serverDevice, signer: benAdminId, tag: serverTag},
			{device: laptops[0], signer: benAdminId, tag: managedTag},
			{device: laptops[1], signer: benAdminId, tag: managedTag},
			{device: guest, signer: phoneIdentity.SidecarId},
		} {
			userTeam3ObserveAdmission(ctx, t, observer, want.device, want.signer, ben.MemberId, want.tag)
		}

		userTeam3RefusedEnrollment(ctx, t, world, team, "qr-key-reused", qr.AuthKey)
		userTeam3RefusedEnrollment(ctx, t, world, team, "copied-spent-profile", profile.AuthKey)
		userTeam3RefusedEnrollment(ctx, t, world, team, "server-key-reused", serverKey.AuthKey)
		userTeam3AssertKeyView(ctx, t, world, ben, profile, 2, false)
		userTeam3AssertKeyView(ctx, t, world, ben, serverKey, 1, false)
		// while Ben is an Admin his pre-approved key admits its device by itself, and nobody is asked
		userTeam3AssertKeyView(ctx, t, world, ben, preApproved, 0, true)
		selfAdmitted := userTeam3Start(t, world, "preapproved-server")
		if err := selfAdmitted.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: preApproved.AuthKey}); err != nil {
			t.Fatalf("the pre-approved key does not admit its device: %v", err)
		}
		userTeam3ObserveSelfAdmission(ctx, t, observer, selfAdmitted, delegationId, serverTag)
		userTeam3AssertKeyView(ctx, t, world, ben, preApproved, 1, true)
		// the device that asked while Ben's phone was away
		var late *sidecart3.T3Sidecar
		if qualification != nil && qualification.chaos {
			witnesses := [...]*sidecart3.T3Sidecar{phone, laptops[0], guest}
			witness := witnesses[qualification.seed%uint64(len(witnesses))]
			late = qualification.verifyApproverRestart(ctx, t, world, team, ben, benAdmin, benPhone, observer, enrollAnchor, witness)
		}
		if _, err := team.ChangeRole(ctx, ana, ben, bridge.MemberRole_MEMBER_ROLE_MEMBER); err != nil {
			t.Fatalf("remove Ben's Admin role: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleMember); err != nil {
			t.Fatalf("the server did not apply Ben's signed demotion: %v", err)
		}
		// the key has a use left, and its creator no longer holds the keys permission
		userTeam3RefusedEnrollment(ctx, t, world, team, "preapproved-after-demotion", preApproved.AuthKey)
		userTeam3AssertKeyView(ctx, t, world, ben, preApproved, 1, true)
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatalf("verify the signed role after the refused enrollment: %v", err)
		}
		for _, device := range []*sidecart3.T3Sidecar{serverDevice, selfAdmitted} {
			if row := observer.State().SidecarRow(device.Sidecar().Identity().SidecarId); row == nil || row.GetRevokedAt() != 0 {
				t.Fatalf("Ben's demotion removed the admitted %s", device.Name)
			}
		}
		userTeam3Addresses(ctx, t, ana, phone, serverDevice, laptops[0], laptops[1], guest, selfAdmitted)
		names := map[sidecar.Id]string{
			ana.Sidecar().Identity().SidecarId: userTeam1Ana, benAdminId: "Ben's laptop", phoneIdentity.SidecarId: userTeam3BenPhone,
		}
		for _, device := range append([]*sidecart3.T3Sidecar{phone, serverDevice, guest, selfAdmitted}, laptops...) {
			names[device.Sidecar().Identity().SidecarId] = device.Name
		}
		statements := []string{
			"repo_create(directory) by Ana's laptop",
			// Ben's laptop is his first device, which joins by his invite before Ana gives him the Admin role (7.5)
			"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "admin_set by Ana's laptop",
			"sidecar_admit by Ana's laptop", "owner_confirm by Ben's laptop",
			// the phone he scanned and his guest's
			"sidecar_admit by Ben's phone", "sidecar_admit by Ben's phone",
			// the pre-approved key's, then the server and the two laptops
			"delegation by Ben's phone", "sidecar_admit by Ben's laptop", "sidecar_admit by Ben's laptop", "sidecar_admit by Ben's laptop",
			"sidecar_admit by " + caseDelegationSigner,
		}
		if late != nil {
			names[late.Sidecar().Identity().SidecarId] = late.Name
			statements = append(statements, "sidecar_admit by Ben's laptop")
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: observer, deviceNames: names, draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			// Ben is a member again, and Ana's laptop gives each device its address
			statements: append(append(statements, "member_admit by Ana's laptop"), slices.Repeat([]string{"bridge_address by Ana's laptop"}, 6)...),
		})
		closing.finish(ctx, t)
		if qualification != nil {
			if world.Block(WorldBlockEvs).RunCount() != 1 || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatal("TEAM-3 unexpectedly restarted a shared hosted block")
			}
			qualification.completed = true
		}
	})
}

// Stops the owned SDK approver after it sees the pending request. Ben's other
// consented device can still approve that exact request through its own core.
func (self *userTeam3Qualification) verifyApproverRestart(ctx context.Context, t testing.TB, world *World, team *WorldTeam,
	ben *WorldTeamMember, backup *sidecart3.T3Device, primary *userSdkPhone, observer *sidecar.ConfigClient,
	anchor *sidecar.SidecarEnrollAnchor, witness *sidecart3.T3Sidecar,
) *sidecart3.T3Sidecar {
	t.Helper()
	witnessId := witness.Sidecar().Identity().SidecarId
	witnessRow := observer.State().SidecarRow(witnessId)
	if witnessRow == nil || witnessRow.GetAdmittedAt() == 0 || witnessRow.GetRevokedAt() != 0 {
		t.Fatalf("Ana does not have %s's live admission before the approver stop", witness.Name)
	}
	key := userTeam3IssueKey(ctx, t, world, ben.Root, sidecar.Id{}, 1, false)
	device := userTeam3Enroll(ctx, t, world, team, "pending-during-approver-stop", key.AuthKey, anchor)
	identity := device.Sidecar().Identity()
	primaryApp := primary.app
	primaryIdentity := primaryApp.Core().Identity()
	approvals := primaryApp.GetApprovals()
	if primaryIdentity == nil || approvals == nil {
		t.Fatal("the originally enrolled SDK approver is unavailable before the fixture stop")
	}
	pending := userTeam3AdmissionItem(t, primaryApp.Core(), approvals, ben.MemberId, device)
	if pending.Decisions == nil || !pending.Decisions.Contains(sdk.SidecarDecisionApprove) {
		t.Fatal("Ben's SDK app could not approve the exact waiting request before it stopped")
	}
	if err := primaryApp.CloseAndWait(ctx); err != nil {
		t.Fatalf("stop Ben's owned SDK app: %v", err)
	}
	if primaryApp.GetApprovals() != nil || approvals.GetPending() != nil {
		t.Fatal("the stopped SDK app still exposed working approvals")
	}
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	decideShownApproval(approvals, pending, sdk.SidecarDecisionApprove, callback)
	select {
	case answer := <-result:
		if answer.Error != nil || answer.Result == nil || answer.Result.Ok || answer.Result.Code != sdk.SidecarCodeUnavailable {
			t.Fatalf("the stopped SDK app did not report approval unavailable: %v", answer.Error)
		}
	case <-ctx.Done():
		t.Fatalf("the stopped SDK approval did not answer: %v", ctx.Err())
	}
	if err := observer.CatchUp(ctx); err != nil {
		t.Fatalf("Ana could not follow the team while Ben's SDK app was stopped: %v", err)
	}
	state := observer.State()
	if state.SidecarRow(identity.SidecarId) != nil || device.Sidecar().Admitted() || !proto.Equal(state.SidecarRow(witnessId), witnessRow) {
		t.Fatal("the stopped approver changed the waiting request or an existing signed admission")
	}

	backupCore := backup.Sidecar()
	backupId := backupCore.Identity().SidecarId
	if backupId == primaryIdentity.SidecarId {
		t.Fatal("the backup approval device has the stopped device's identity")
	}
	if err := backup.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("Ben's other device could not follow the team during the stop: %v", err)
	}
	backupApproval, err := backupCore.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: ben.MemberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil || backupApproval.String() != pending.ApprovalId.String() {
		t.Fatalf("Ben's other device did not open the same waiting request: %v", err)
	}
	items, err := backupCore.PendingApprovals()
	if err != nil || !slices.ContainsFunc(items, func(item *sidecar.SidecarApprovalItem) bool {
		return item.ApprovalId == backupApproval && item.Kind == sidecar.SidecarApprovalAdmission &&
			item.SidecarId != nil && *item.SidecarId == identity.SidecarId && item.MemberId != nil && *item.MemberId == ben.MemberId &&
			item.SafetyNumber == pending.SafetyNumber && slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove)
	}) {
		t.Fatalf("Ben's other device did not show the same eligible request and safety number: %v", err)
	}
	if err := backupCore.DecideApproval(ctx, backupApproval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Ben's other consented device could not approve during the stop: %v", err)
	}
	if err := observer.CatchUp(ctx); err != nil {
		t.Fatalf("Ana did not follow the admission filed by Ben's available device: %v", err)
	}
	userTeam3ObserveAdmission(ctx, t, observer, device, backupId, ben.MemberId, sidecar.Id{})
	admittedRow := observer.State().SidecarRow(identity.SidecarId)
	if primaryApp.GetApprovals() != nil || !proto.Equal(observer.State().SidecarRow(witnessId), witnessRow) {
		t.Fatal("the primary approver reopened early or the existing signed admission changed during recovery")
	}

	primary.app = openUserSdkApp(t, primary)
	s12SdkResult(ctx, t, "unlock Ben's reopened approver", func(callback sdk.SidecarResultCallback) { primary.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, primary.app, sidecar.SidecarStateOnline, "")
	reopened := primary.app.Core()
	restored := reopened.Identity()
	if restored == nil || restored.SidecarId != primaryIdentity.SidecarId || restored.ClientId != primaryIdentity.ClientId ||
		restored.NetworkId != primaryIdentity.NetworkId || !bytes.Equal(restored.IdentityPublicKey, primaryIdentity.IdentityPublicKey) {
		t.Fatal("Ben's reopened SDK app did not retain its original enrollment")
	}
	config, err := reopened.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("Ben's reopened SDK app did not resume following the team: %v", err)
	}
	recovered, err := config.WaitFor(ctx, admittedRow.GetAdmittedAt())
	if err != nil || recovered == nil || !proto.Equal(recovered.SidecarRow(identity.SidecarId), admittedRow) ||
		!proto.Equal(recovered.SidecarRow(witnessId), witnessRow) {
		t.Fatalf("Ben's reopened SDK app did not verify both signed admissions: %v", err)
	}
	userTeam3AssertKeyView(ctx, t, world, ben, key, 1, false)
	self.verifiedCuts++
	t.Logf("TEAM-3 approver recovery verified with stable admission for %s", witness.Name)
	return device
}

// Confirms the saved tag's actual owner expansion on Ben's verified follower.
func userTeam3Tag(t testing.TB, team *WorldTeam, state *sidecar.ConfigState, signer sidecar.Id, name string) sidecar.Id {
	t.Helper()
	tag, exists := team.TagId(name)
	if !exists {
		t.Fatalf("the saved Team policy did not assign an id to tag %s", name)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	if !acl.CanApplyTag(signer, tag) {
		var rows protocol.AclRows
		if err := proto.Unmarshal(state.Rows().GetAcl(), &rows); err != nil {
			t.Fatal(err)
		}
		for _, atom := range rows.GetAtoms() {
			if bytes.Equal(atom.GetAtom(), tag.Bytes()) {
				t.Fatalf("Ben cannot apply tag %s at signed version %d. Its owners are %x and Ben's member id is %x",
					name, state.Pin().GetVersion(), atom.GetTagOwnerMemberIds(), state.SidecarRow(signer).GetMemberId())
			}
		}
		t.Fatalf("the signed ACL at version %d has no row for tag %s", state.Pin().GetVersion(), name)
	}
	return tag
}

// Joins and signs in the fixture's Admin through the normal account routes. Their first device is in before the role,
// since no device lets in an admin's first one.
func userTeam3Admin(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ana *sidecart3.T3Device) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, "ben")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	ben, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, ana, ben); err != nil {
		t.Fatal(err)
	}
	benDevice := userTeamIdpAdmitDevice(t, ctx, team, ben, invite)
	if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	status, reply, err := world.T3().Api().Call(ctx, http.MethodPost, "/auth/network-switch", person.PersonalRoot,
		&controller.NetworkSwitchArgs{NetworkId: team.NetworkId})
	var signIn controller.NetworkSwitchResult
	if err != nil || status != http.StatusOK || json.Unmarshal(reply, &signIn) != nil || signIn.Error != nil ||
		signIn.ByJwt == "" || signIn.MemberId == nil || sidecar.Id(*signIn.MemberId) != ben.MemberId || signIn.Role != model.NetworkMemberRoleAdmin {
		t.Fatalf("Ben could not get a Team Admin credential: HTTP %d, %v", status, err)
	}
	ben.Root = "Bearer " + signIn.ByJwt
	return ben, benDevice
}

// Issues a short-lived real network key and keeps its first response private.
func userTeam3IssueKey(ctx context.Context, t testing.TB, world *World, root string, tag sidecar.Id, maxUses int, preApproved bool) model.CreateAuthKeyResult {
	t.Helper()
	args := &model.CreateAuthKeyArgs{DurationSeconds: int64((10 * time.Minute) / time.Second), MaxUses: maxUses, PreApproved: preApproved}
	if tag != (sidecar.Id{}) {
		args.Tags = []string{hex.EncodeToString(tag.Bytes())}
	}
	status, reply, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/auth-keys", root, args)
	var key model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(reply, &key) != nil || key.Error != nil || key.AuthKeyId == nil || key.AuthKey == "" {
		t.Fatalf("issue a fixture enrollment key: HTTP %d, %v", status, err)
	}
	return key
}

// Enrolls a new device with its expected genesis, with no file access before approval.
func userTeam3Enroll(ctx context.Context, t testing.TB, world *World, team *WorldTeam, name, key string, anchor *sidecar.SidecarEnrollAnchor) *sidecart3.T3Sidecar {
	t.Helper()
	device := userTeam3Start(t, world, name)
	if err := device.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: key, Anchor: anchor}); err != nil {
		t.Fatalf("enroll %s: %v", name, err)
	}
	core := device.Sidecar()
	identity := core.Identity()
	if identity == nil || identity.NetworkId != sidecar.Id(team.NetworkId) || core.Admitted() {
		t.Fatalf("%s is not waiting for admission to the expected network", name)
	}
	replica, err := core.OpenMemberReplica(ctx)
	if err != nil || replica == nil || replica.Evs() != nil {
		t.Fatalf("%s did not wait for permission before opening files: %v", name, err)
	}
	return device
}

// Makes a fresh native sidecar whose lifetime stays within the private world.
func userTeam3Start(t testing.TB, world *World, name string) *sidecart3.T3Sidecar {
	t.Helper()
	t3 := world.T3()
	device, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), name, t3.Api(), t3.Exchange(), nil)
	if err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(device.Close)
	return device
}

// A pre-approved key for tag that Ben makes on his phone's Team screen, and the Delegation in its bundle, which his phone
// signed.
func userTeam3PreApprovedKeyInTheApp(t testing.TB, app *sdk.Sidecar, tag sidecar.Id, uses int) (model.CreateAuthKeyResult, []byte) {
	t.Helper()
	answer, err := app.Team().CreateAuthKey(fmt.Sprintf(`{"duration_seconds":600,"max_uses":%d,"pre_approved":true,"tags":["%x"]}`, uses, tag.Bytes()))
	made := userDecTeamAct(t, "Ben's new pre-approved key", answer, err)
	keyId, idErr := server.ParseId(made.AuthKeyId)
	if !made.Ok || idErr != nil {
		t.Fatalf("the app made no pre-approved key: code %q, %s, %v", made.Code, made.Message, idErr)
	}
	authKey, err := sidecar.ParseAuthKey(made.AuthKey, nil)
	if err != nil || authKey.Bundle() == nil {
		t.Fatalf("the app's pre-approved key carries no bundle: %v", err)
	}
	defer authKey.Erase()
	return model.CreateAuthKeyResult{AuthKeyId: &keyId, AuthKey: made.AuthKey}, bytes.Clone(authKey.Bundle().DelegationId)
}

// Reads on another device that device let itself in under the key's Delegation, with the key's tag and nothing else.
func userTeam3ObserveSelfAdmission(ctx context.Context, t testing.TB, observer *sidecar.ConfigClient, device *sidecart3.T3Sidecar, delegationId []byte, tag sidecar.Id) {
	t.Helper()
	core := device.Sidecar()
	sidecarId := core.Identity().SidecarId
	var row *bridge.SidecarRow
	userRecoveryWait(ctx, t, device.Name+"'s own admission in Ana's log", func() (bool, error) {
		if err := observer.CatchUp(ctx); err != nil {
			return false, err
		}
		row = observer.State().SidecarRow(sidecarId)
		return row != nil && row.GetAdmittedAt() != 0, nil
	})
	// the device follows the log once its files are asked for, as the others do when they enroll
	if replica, err := core.OpenMemberReplica(ctx); err != nil || replica == nil {
		t.Fatalf("%s opens no files: %v", device.Name, err)
	}
	userRecoveryWait(ctx, t, device.Name+" to find itself admitted", func() (bool, error) {
		return core.Admitted(), nil
	})
	if row.GetRevokedAt() != 0 || !bytes.Equal(row.GetDelegationId(), delegationId) ||
		len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], tag.Bytes()) || len(row.GetMemberId()) != 0 {
		t.Fatalf("%s's admission under the pre-approved key: %+v", device.Name, row)
	}
}

// Compares the actual device identity with the waiting request in the SDK.
func userTeam3AdmissionItem(t testing.TB, core *sidecar.Sidecar, approvals *sdk.SidecarApprovals, memberId sidecar.Id, device *sidecart3.T3Sidecar) *sdk.SidecarApprovalItem {
	t.Helper()
	identity := device.Sidecar().Identity()
	number, err := device.Sidecar().SafetyNumber()
	if err != nil || number == "" {
		t.Fatalf("%s has no safety number: %v", device.Name, err)
	}
	approvalId, err := core.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: memberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatalf("show Ben %s's enrollment request: %v", device.Name, err)
	}
	pending := approvals.GetPending()
	if pending != nil {
		for i := range pending.Len() {
			item := pending.Get(i)
			if item != nil && item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
				if item.Kind != sdk.SidecarApprovalKindAdmission || item.SidecarId == nil || item.SidecarId.String() != identity.SidecarId.String() || item.SafetyNumber != number {
					t.Fatalf("the SDK did not show %s's matching safety number", device.Name)
				}
				screens := caseCloseRunning.Load().Screens()
				screens.Showed(userTeam3BenPhone, "the card of "+device.Name, item.Text+"\n"+item.SafetyNumber)
				screens.Says(userTeam3BenPhone, "the card of "+device.Name, number)
				return item
			}
		}
	}
	t.Fatalf("Ben's SDK did not show %s waiting", device.Name)
	return nil
}

// A live Admin device without the member's consent must not sign this scoped approval.
func userTeam3ApprovalRefusal(ctx context.Context, t testing.TB, approvals *sdk.SidecarApprovals, approvalId *sdk.Id) {
	t.Helper()
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	decideListedApproval(approvals, approvalId, sdk.SidecarDecisionApprove, callback)
	select {
	case answer := <-result:
		if answer.Error != nil || answer.Result == nil || answer.Result.Ok || answer.Result.Code != sdk.SidecarCodeApprovalNotEligible {
			t.Fatalf("the Admin phone without member consent did not receive the SDK eligibility refusal: %v", answer.Error)
		}
	case <-ctx.Done():
		t.Fatalf("the unconsented phone's approval did not answer: %v", ctx.Err())
	}
}

// Signs the decision only after the SDK shows that the current device is eligible.
func userTeam3ApproveMember(ctx context.Context, t testing.TB, approvals *sdk.SidecarApprovals, item *sdk.SidecarApprovalItem, name string) {
	t.Helper()
	if item.Decisions == nil || !item.Decisions.Contains(sdk.SidecarDecisionApprove) {
		t.Fatalf("Ben's consented phone could not approve %s", name)
	}
	s12SdkResult(ctx, t, "approve "+name, func(callback sdk.SidecarResultCallback) {
		decideShownApproval(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
}

// Files one confirmed admission, with exactly the issued key's tag.
func userTeam3AdmitTagged(ctx context.Context, t testing.TB, team *WorldTeam, admin *sidecart3.T3Device, device *sidecart3.T3Sidecar, tag sidecar.Id) {
	t.Helper()
	target := &sidecart3.T3Device{T3Sidecar: device, Network: team.T3Network, TagIds: []string{hex.EncodeToString(tag.Bytes())}}
	if err := team.AdmitTagged(ctx, admin, target, tag); err != nil {
		t.Fatalf("Ben admits %s: %v", device.Name, err)
	}
}

// Confirms the exact signer in separate verified views on Ana's host and the new device.
func userTeam3ObserveAdmission(ctx context.Context, t testing.TB, observer *sidecar.ConfigClient, device *sidecart3.T3Sidecar, signer, memberId, tag sidecar.Id) {
	t.Helper()
	core := device.Sidecar()
	identity := core.Identity()
	observedState := observer.State()
	observedRow := observedState.SidecarRow(identity.SidecarId)
	if observedRow == nil || observedRow.GetAdmittedAt() == 0 {
		t.Fatalf("Ana did not observe an admission for %s", device.Name)
	}
	local, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("%s did not verify its admission: %v", device.Name, err)
	}
	localState, err := local.WaitFor(ctx, observedRow.GetAdmittedAt())
	if err != nil {
		t.Fatalf("%s did not apply its signed admission: %v", device.Name, err)
	}
	for _, state := range []*sidecar.ConfigState{observedState, localState} {
		row := state.SidecarRow(identity.SidecarId)
		if row == nil || row.GetRevokedAt() != 0 || row.GetAdmittedAt() == 0 || !worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) ||
			len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], signer.Bytes()) {
			t.Fatalf("the verified admission for %s does not carry Ben's device signature", device.Name)
		}
		if tag == (sidecar.Id{}) {
			if !bytes.Equal(row.GetMemberId(), memberId.Bytes()) || len(row.GetTagIds()) != 0 {
				t.Fatalf("%s was admitted outside Ben's membership", device.Name)
			}
		} else if len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], tag.Bytes()) || !bytes.Equal(row.GetSponsor(), memberId.Bytes()) {
			t.Fatalf("%s did not receive its single tag and signed sponsor", device.Name)
		}
	}
}

// Uses the shipped Bridge address allocator and signed assignment command on the admitted devices.
func userTeam3Addresses(ctx context.Context, t testing.TB, admin *sidecart3.T3Device, devices ...*sidecart3.T3Sidecar) {
	t.Helper()
	ids := []sidecar.Id{}
	for _, device := range devices {
		ids = append(ids, device.Sidecar().Identity().SidecarId)
	}
	userTeam3AssignAddresses(ctx, t, admin, ids...)
}

// userTeam3Addresses by sidecar id, for a device that runs elsewhere.
func userTeam3AssignAddresses(ctx context.Context, t testing.TB, admin *sidecart3.T3Device, ids ...sidecar.Id) {
	t.Helper()
	follower := admin.Follower()
	state, head, _, err := follower.Client().ReadMemberView(ctx)
	if err != nil || state == nil || head == nil {
		t.Fatalf("open the signed Team address block: %v", err)
	}
	block, err := sidecar.ReadBridgeBlock(head, state, nil)
	if err != nil || block == nil || block.GetIpv4Prefix() == nil {
		t.Fatalf("read the signed Team address block: %v", err)
	}
	var blockBytes [4]byte
	binary.BigEndian.PutUint32(blockBytes[:], block.GetIpv4Prefix().GetAddress())
	blockPrefix := netip.PrefixFrom(netip.AddrFrom4(blockBytes), int(block.GetIpv4Prefix().GetLength()))
	services := netip.PrefixFrom(blockPrefix.Addr(), 24)
	blockBytes[3] = 53
	filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{Sidecar: admin.Sidecar(), Config: follower.Client(), Heads: follower.Heads()})
	if err != nil {
		t.Fatal(err)
	}
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	if _, err := filer.AssignAddress(ctx, origin, ids[0], netip.AddrFrom4(blockBytes)); !errors.Is(err, sidecar.ErrBridgeAddressInvalid) {
		t.Fatalf("the Bridge allowed its services address to be assigned: %v", err)
	}
	assigned := map[netip.Addr]bool{}
	for _, id := range ids {
		if filed, err := filer.AssignAddress(ctx, origin, id, netip.Addr{}); err != nil || filed == nil ||
			!filed.AddressFiled || !blockPrefix.Contains(filed.Address) || services.Contains(filed.Address) || assigned[filed.Address] {
			t.Fatalf("allocate a distinct device address outside services for %s: %v", id, err)
		} else {
			assigned[filed.Address] = true
		}
	}
}

// A normal enrollment refusal must preserve both the device and server client set.
func userTeam3RefusedEnrollment(ctx context.Context, t testing.TB, world *World, team *WorldTeam, name, key string) {
	t.Helper()
	before, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	device := userTeam3Start(t, world, name)
	if err := device.AwaitState(ctx, sidecar.SidecarStateUnenrolled); err != nil {
		t.Fatal(err)
	}
	err = device.Sidecar().Enroll(ctx, &sidecar.SidecarEnrollCredential{AuthKey: key})
	var refusal *sidecar.SidecarApiError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized || refusal.Code != model.NetworkEnrollCodeAuthKeyInvalid ||
		device.Sidecar().Identity() != nil || device.Sidecar().Admitted() {
		t.Fatalf("%s did not receive the expected enrollment refusal: %v", name, err)
	}
	after, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
	if err != nil || !maps.Equal(before, after) {
		t.Fatalf("%s changed the active client set after refusal: %v", name, err)
	}
}

// The real list reports usage but omits the bearer returned at creation.
func userTeam3AssertKeyView(ctx context.Context, t testing.TB, world *World, member *WorldTeamMember, key model.CreateAuthKeyResult, uses int, preApproved bool) {
	t.Helper()
	status, reply, err := world.T3().Api().Call(ctx, http.MethodGet, "/network/auth-keys", member.Root, nil)
	var listed model.GetNetworkAuthKeysResult
	_, secret, hasSecret := strings.Cut(strings.TrimPrefix(key.AuthKey, "ur-authkey-"), "-")
	if err != nil || status != http.StatusOK || json.Unmarshal(reply, &listed) != nil || !hasSecret || secret == "" || bytes.Contains(reply, []byte(secret)) {
		t.Fatalf("the auth key list did not preserve secret custody: HTTP %d, %v", status, err)
	}
	for _, item := range listed.AuthKeys {
		if item != nil && item.AuthKeyId == *key.AuthKeyId && item.Creator == member.UserId && item.Uses == uses && item.PreApproved == preApproved {
			return
		}
	}
	t.Fatal("the issued key's metadata or durable use count did not match")
}
