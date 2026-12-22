//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// START-1's hosted enrollment path, from the phone's first unlock to its
// recovered identity after restart. An account provisioned by T3 stands in
// for signing up, and the case ends before genesis, recovery and Burner.
func TestE2eUserStart1HostedEnrollment(t *testing.T) {
	runUserStart1Enrollment(t, false, nil)
}

// Dana signs up and anchors her first device. Her SDK app follows the signed
// admission and retains its identity and private file across an app restart.
func TestE2eUserStart1(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantIsland {
		runUserStart1Island(t, newUserVariantRun(t, "START-1", userVariantIsland))
		return
	}
	qualification := readUserStart1Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStart1Enrollment(t, true, qualification)
}

func runUserStart1Enrollment(t *testing.T, signedOnboarding bool, qualification *userStart1Qualification) {
	t.Helper()
	closing := newCaseClose(t, "START-1", nil)
	if !signedOnboarding {
		closing.settings.Close.NoObjectsReason = "the case ends at the phone's enrollment, before Dana keeps a file"
	}
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		timeout := 90 * time.Second
		if signedOnboarding {
			timeout = 4 * time.Minute
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		var mailbox *userStart1SignupMailbox
		if signedOnboarding {
			mailbox = newUserStart1SignupMailbox(t)
		}
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.CaseClose = closing
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			if signedOnboarding {
				settings.NetworkCount = 0
			}
		})
		defer world.Close()
		defer space.Close()

		var network *sidecart3.T3Network
		var credential string
		if signedOnboarding {
			network, credential = signUpUserStart1(ctx, t, world, space, mailbox)
			// the hosted store is a compute plan's (§48.11), which T3's own networks are given and a signed-up one buys
			if err := sidecart3.GrantComputePlan(ctx, network.NetworkId, world.settings.T3.NetworkBalanceDuration); err != nil {
				t.Fatalf("give Dana's account its compute plan: %v", err)
			}
		} else {
			var err error
			network, err = world.T3().AddNetwork(ctx, "dana")
			if err != nil {
				t.Fatalf("provision Dana's account: %v", err)
			}
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("give Dana's fixture its hosted plan: %v", err)
		}
		requireUserEnrollmentCount(ctx, t, network.NetworkId, userEnrollmentCount{})
		closing.Effects().Read("enrollment", func(ctx context.Context) ([]string, error) {
			return caseEnrolledSidecars(ctx, network.NetworkId)
		})

		var first *sidecart3.T3Device
		var phone *userSdkPhone
		want := userEnrollmentCount{identities: 1, bindings: 1, children: 1}
		if signedOnboarding {
			first = bootstrapUserStart1(ctx, t, network)
			closing.Effects().Did("enrollment", first.Sidecar().Identity().SidecarId.String())
			requireUserEnrollmentCount(ctx, t, network.NetworkId, userEnrollmentCount{identities: 1, bindings: 1})
			phone = openUserSdkPhoneWithRoot(ctx, t, space, credential, sdk.SidecarComponentEvs)
			want.identities++
			want.bindings++
		} else {
			phone = openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId)
		}
		defer phone.close(t)
		original := phone.app.GetSidecarId()
		if original == nil {
			t.Fatal("the enrolled phone exposes no ID")
		}
		sidecarId, err := server.ParseId(original.String())
		if err != nil {
			t.Fatalf("parse the SDK's sidecar ID: %v", err)
		}
		closing.Effects().Did("enrollment", original.String())
		requireUserEnrollmentCount(ctx, t, network.NetworkId, want)
		bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{sidecarId})
		if err != nil {
			t.Fatalf("read the phone's binding: %v", err)
		}
		binding := bindings[sidecarId]
		if binding == nil || binding.Generation != 1 {
			t.Fatal("the phone has no generation-one binding")
		}

		token := world.T3().Api().ClientToken(sidecar.Id(binding.ClientId))
		claims, err := session.ParseByJwt(ctx, token)
		if err != nil {
			t.Fatal("the enrolled phone's child has no valid credential")
		}
		parent := phone.device.GetClientId()
		if parent == nil || claims.RootClientId == nil || claims.RootClientId.String() != parent.String() ||
			claims.ClientId == nil || *claims.ClientId != binding.ClientId || claims.NetworkId != network.NetworkId || !claims.AdminRefused || !claims.StrictExp {
			t.Fatal("the enrolled phone's child has the wrong credential scope")
		}
		if claims.IssuedAt == nil || claims.ExpiresAt == nil || claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time) != 7*24*time.Hour {
			t.Fatal("the enrolled phone's child has the wrong credential lifetime")
		}
		codeArgs := &model.AuthCodeCreateArgs{Uses: 1, DurationMinutes: 5}
		status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/auth/code-create", "Bearer "+token, codeArgs)
		if err != nil {
			t.Fatalf("call code-create with the enrolled credential: %v", err)
		}
		if status != http.StatusForbidden || strings.TrimSpace(string(answer)) != router.StrictExpCredentialRefusedMessage {
			t.Fatalf("code-create did not refuse the enrolled credential with the expected 403, got %d", status)
		}

		var signed *userStart1SignedDevice
		if signedOnboarding {
			signed = admitUserStart1Phone(ctx, t, network, first, phone)
			signed.arrangeClose(t, closing, world, network, first)
			signed.write(ctx, t, phone.app)
			closing.Effects().Did("file version", caseFileVersion(userStart1PrivatePath, 1, "phone"))
			if qualification != nil {
				qualification.captureFile(ctx, t, first, phone.app, signed)
				qualification.checkFile(ctx, t, world, userStart1OwnerReadsAfterWrite)
			}
		}
		pushToken := "fixture-wake-" + sidecar.NewId().String()
		s12SdkResult(ctx, t, "register a push token", func(callback sdk.SidecarResultCallback) {
			phone.app.SetPushToken(sdk.SidecarPushPlatformApns, pushToken, callback)
		})
		pushRow, err := model.GetPushToken(ctx, binding.ClientId)
		if err != nil || pushRow == nil || pushRow.Platform != sdk.SidecarPushPlatformApns || pushRow.Token != pushToken {
			t.Fatal("the phone's binding has no matching push registration")
		}
		if qualification != nil {
			qualification.checkFile(ctx, t, world, userStart1OwnerReadsAfterPushRegistration)
		}

		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the enrolled app before restart: %v", err)
		}
		reopened := openUserSdkApp(t, phone)
		phone.app = reopened
		s12SdkResult(ctx, t, "unlock after restart", func(callback sdk.SidecarResultCallback) { reopened.Unlock("", callback) })
		awaitUserSdkState(ctx, t, reopened, sidecar.SidecarStateOnline, "")
		if restored := reopened.GetSidecarId(); restored == nil || restored.String() != original.String() {
			t.Fatal("the reopened app did not recover the original sidecar ID")
		}
		requireUserEnrollmentCount(ctx, t, network.NetworkId, want)
		bindings, err = model.GetSidecarCurrentClients(ctx, []server.Id{sidecarId})
		if err != nil || bindings[sidecarId] == nil || *bindings[sidecarId] != *binding {
			t.Fatal("reopening the phone changed its authoritative binding")
		}
		if signedOnboarding {
			signed.verify(ctx, t, reopened)
			opened := signed.read(ctx, t, reopened)
			closing.Screens().Showed("phone", "note", userStart1PrivatePath+"\n"+string(opened.Data))
			closing.Screens().Says("phone", "note", userStart1PrivatePath, userStart1PrivateBody)
			registered, err := model.GetPushToken(ctx, binding.ClientId)
			if err != nil || registered == nil || registered.Token != pushToken || registered.Platform != sdk.SidecarPushPlatformApns ||
				registered.Rev != pushRow.Rev || registered.RemovedTime != nil {
				t.Fatal("reopening did not retain the same push registration")
			}
			t.Log("The reopened SDK app verified the same signed admission and its own private file without another enrollment.")
			if qualification != nil {
				qualification.checkFile(ctx, t, world, userStart1OwnerReadsAfterAppRestart)
			}
		}

		if err := reopened.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app before checking lost key-store state: %v", err)
		}
		phone.keyStore = &s12SdkKeyStore{values: map[string]string{}}
		unrecoverable := openUserSdkApp(t, phone)
		phone.app = unrecoverable
		awaitUserSdkState(ctx, t, unrecoverable, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		if unrecoverable.GetSidecarId() != nil {
			t.Fatal("the app exposed an identity without its key-store material")
		}
		requireUserEnrollmentCount(ctx, t, network.NetworkId, want)
		if qualification != nil {
			qualification.finish(t, world)
		}

		closing.Screens().Reads("phone", "state", func(ctx context.Context) (string, error) {
			return unrecoverable.GetState() + " " + unrecoverable.GetStateReason(), nil
		})
		closing.Screens().Says("phone", "state", string(sidecar.SidecarStateUnenrolled), string(sidecar.SidecarReasonKeystoreLost))
		if !signedOnboarding {
			const covered = "this enrollment signs no genesis and writes nothing of Dana's: TestE2eUserStart1 reads it over her whole first run"
			closing.LeaveOut(sidecartest.CaseCheckPrivacy, covered)
			closing.LeaveOut(sidecartest.CaseCheckMoney, covered)
			closing.LeaveOut(sidecartest.CaseCheckRecord, covered)
		} else {
			closing.TurnOn(sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord)
		}
		closing.TurnOn(sidecartest.CaseCheckOnce, sidecartest.CaseCheckScreen)
		closing.turnOnWorld(t)
		closing.CheckWorld(ctx)
	})
}

// What the shared close reads of Dana's first run: her note where no server may have it, its one version, the bytes it
// drew, the record both devices signed, and both devices showing it.
func (self *userStart1SignedDevice) arrangeClose(t testing.TB, closing *caseClose, world *World, network *sidecart3.T3Network,
	first *sidecart3.T3Device,
) {
	t.Helper()
	capture := world.T3().Net().Capture()
	closing.Plant(capture, "note", userStart1PrivateBody)
	closing.Plant(capture, "note's path", userStart1PrivatePath)
	names := map[sidecar.Id]string{self.ownerId: "first device", self.identity.SidecarId: "phone"}
	reader := func() (*sidecar.EvsRepo, error) {
		evs, err := first.EvsClient()
		if err != nil {
			return nil, err
		}
		if self.fileRepo == nil {
			return nil, errors.New("Dana has no repo yet")
		}
		repoId, err := sidecar.ParseId(self.fileRepo.String())
		if err != nil {
			return nil, err
		}
		return evs.Repo(repoId), nil
	}
	closing.Effects().Read("file version", func(ctx context.Context) ([]string, error) {
		repo, err := reader()
		if err != nil {
			return nil, err
		}
		return caseFileVersions(ctx, repo, names, userStart1PrivatePath)
	})
	closing.transferLedger(network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(userStart1PrivateBody)))
	record := closing.authorityRecord("Dana's network", first.Follower().Client(), names)
	record.Holds("sidecar_admit", "by first device")
	record.Holds("repo_create(vault)", "by phone")
	closing.Screens().Reads("first device", "note", func(ctx context.Context) (string, error) {
		repo, err := reader()
		if err != nil {
			return "", err
		}
		_, body, err := userStart1ReadFreshFile(ctx, repo)
		return string(body), err
	})
	closing.Screens().Says("first device", "note", userStart1PrivateBody)
}

// The only signup substitute is delivery of the live verification message.
type userStart1SignupMailbox struct {
	networkName string
	address     string
	// what Dana signs in with again on another device
	password string
	codes    chan string
}

func newUserStart1SignupMailbox(t testing.TB) *userStart1SignupMailbox {
	t.Helper()
	name := "dana" + strings.ReplaceAll(server.NewId().String(), "-", "")[:12]
	mailbox := &userStart1SignupMailbox{networkName: name, address: name + "@signup.example", password: "Da3!" + rand.Text(), codes: make(chan string, 1)}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	t.Cleanup(func() { controller.SetMessageSender(previous) })
	return mailbox
}

func (self *userStart1SignupMailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	if recipient != self.address {
		return errors.New("the fixture mailbox has only the new account")
	}
	if verification, ok := template.(*controller.AuthVerifyTemplate); ok {
		select {
		case self.codes <- verification.VerifyCode:
		default:
			return errors.New("a second signup verification reached the fixture mailbox")
		}
	}
	return nil
}

func signUpUserStart1(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace,
	mailbox *userStart1SignupMailbox,
) (*sidecart3.T3Network, string) {
	t.Helper()
	api := space.GetApi()
	signupCallback, signupResults := connect.NewBlockingApiCallback[*sdk.NetworkCreateResult](ctx)
	api.NetworkCreate(&sdk.NetworkCreateArgs{
		UserName: "Dana", NetworkName: mailbox.networkName, UserAuth: mailbox.address,
		Password: mailbox.password, Terms: true, VerifyOtpNumeric: true, ProductUpdatesOptOut: true,
	}, signupCallback)
	var signup *sdk.NetworkCreateResult
	select {
	case reply := <-signupResults:
		if reply.Error != nil {
			t.Fatalf("the SDK signup request failed (error type %T)", reply.Error)
		}
		signup = reply.Result
	case <-ctx.Done():
		t.Fatalf("wait for the SDK signup: %v", ctx.Err())
	}
	if signup == nil || signup.Error != nil || signup.Network == nil || signup.Network.NetworkId == nil ||
		signup.Network.NetworkName != mailbox.networkName || signup.Network.ByJwt != "" ||
		signup.VerificationRequired == nil || signup.VerificationRequired.UserAuth != mailbox.address ||
		signup.VerificationRequired.SendError != nil {
		t.Fatal("the new account did not wait for its privately delivered verification")
	}
	var code string
	select {
	case code = <-mailbox.codes:
		if code == "" {
			t.Fatal("the verification delivery contained no code")
		}
	case <-ctx.Done():
		t.Fatalf("wait for Dana's verification delivery: %v", ctx.Err())
	}
	verifyCallback, verifyResults := connect.NewBlockingApiCallback[*sdk.AuthVerifyResult](ctx)
	api.AuthVerify(&sdk.AuthVerifyArgs{UserAuth: mailbox.address, VerifyCode: code}, verifyCallback)
	var credential string
	select {
	case reply := <-verifyResults:
		if reply.Error != nil || reply.Result == nil || reply.Result.Error != nil || reply.Result.Network == nil ||
			reply.Result.Network.ByJwt == "" {
			t.Fatal("the SDK did not receive a session for Dana after verification")
		}
		credential = reply.Result.Network.ByJwt
	case <-ctx.Done():
		t.Fatalf("wait for the SDK verification: %v", ctx.Err())
	}
	claims, err := session.ParseByJwt(ctx, credential)
	if err != nil || claims == nil || claims.ClientId != nil || claims.UserId == (server.Id{}) ||
		claims.NetworkId.String() != signup.Network.NetworkId.String() {
		t.Fatal("Dana's verified session does not name the new network")
	}
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: mailbox.networkName, NetworkId: claims.NetworkId, OwnerUserId: claims.UserId,
		OwnerMemberId: sidecar.Id(claims.UserId), Root: "Bearer " + credential,
	})
	if err != nil {
		t.Fatalf("register Dana's new network with the private test world (error type %T)", err)
	}
	return network, credential
}

// The hosted sequencer takes genesis from the new account owner's first
// top-level Sidecar. The SDK app uses its regular child enrollment afterward.
func bootstrapUserStart1(ctx context.Context, t testing.TB, network *sidecart3.T3Network) *sidecart3.T3Device {
	t.Helper()
	devices, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatalf("enroll Dana's first native Sidecar: %v", err)
	}
	first := devices[0]
	if err := network.Bootstrap(ctx, first); err != nil {
		t.Fatalf("bootstrap Dana's signed genesis: %v", err)
	}
	config := first.Follower().Client()
	tip, err := model.ConfigTip(ctx, network.NetworkId)
	if err != nil || tip == nil || tip.GetVersion() == 0 {
		t.Fatalf("the hosted sequencer did not publish a first base: %v", err)
	}
	state, err := config.WaitFor(ctx, tip.GetVersion())
	if err != nil || state == nil || !state.OnChain(tip) {
		t.Fatalf("Dana's first native Sidecar did not verify the hosted authorization base: %v", err)
	}
	identity := first.Sidecar().Identity()
	genesis := state.Genesis()
	members, sidecars := state.MemberIds(), state.SidecarIds()
	if identity == nil || len(members) != 1 || members[0] != network.MemberId() ||
		len(sidecars) != 1 || sidecars[0] != identity.SidecarId ||
		!bytes.Equal(genesis.GetNetworkId(), sidecar.Id(network.NetworkId).Bytes()) ||
		!bytes.Equal(genesis.GetOwnerMemberId(), network.MemberId().Bytes()) ||
		!bytes.Equal(genesis.GetOwnerSidecarId(), identity.SidecarId.Bytes()) ||
		!bytes.Equal(genesis.GetOwnerIdentityPublicKey(), identity.IdentityPublicKey) ||
		state.Member(network.MemberId()).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatal("Dana's signed genesis did not name her member and only first device")
	}
	return first
}

type userStart1SignedDevice struct {
	identity *sidecar.SidecarIdentity
	genesis  []byte
	memberId sidecar.Id
	ownerId  sidecar.Id
	pin      *bridge.AuthPin
	hash     []byte
	fileRepo *sdk.Id
	version  int64
	commit   int64
}

func admitUserStart1Phone(ctx context.Context, t testing.TB, network *sidecart3.T3Network,
	owner *sidecart3.T3Device, phone *userSdkPhone,
) *userStart1SignedDevice {
	t.Helper()
	core := phone.app.Core()
	identity := core.Identity()
	ownerCore := owner.Sidecar()
	ownerId := ownerCore.Identity().SidecarId
	if identity == nil || identity.SidecarId == ownerId || identity.NetworkId != sidecar.Id(network.NetworkId) || core.Admitted() {
		t.Fatal("Dana's new SDK phone did not begin as an unadmitted client of her own network")
	}
	anchor, err := ownerCore.Anchor()
	if err != nil || anchor == nil {
		t.Fatalf("load Dana's first device genesis: %v", err)
	}
	if err := core.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatalf("pin Dana's own genesis on her SDK phone: %v", err)
	}
	approvalId, err := ownerCore.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatalf("request Dana's SDK phone admission: %v", err)
	}
	if err := ownerCore.DecideApproval(ctx, approvalId, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve Dana's own phone from her first device: %v", err)
	}
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("the Owner did not follow the signed admission: %v", err)
	}
	row := config.State().SidecarRow(identity.SidecarId)
	position := row.GetAdmittedAt()
	chain, ok := config.ChainAt(position)
	if !ok || position <= 1 || len(row.GetAdmissionSha256()) == 0 {
		t.Fatal("the Owner did not verify a signed admission for the SDK phone")
	}
	witness := &userStart1SignedDevice{
		identity: identity, genesis: bytes.Clone(anchor.GenesisSha256), memberId: network.MemberId(), ownerId: ownerId,
		pin: &bridge.AuthPin{Version: position, Chain: chain}, hash: bytes.Clone(row.GetAdmissionSha256()),
	}
	witness.verify(ctx, t, phone.app)
	return witness
}

func (self *userStart1SignedDevice) verify(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	core := app.Core()
	identity := core.Identity()
	if identity == nil || identity.SidecarId != self.identity.SidecarId || identity.NetworkId != self.identity.NetworkId ||
		identity.ClientId != self.identity.ClientId || identity.Generation != self.identity.Generation ||
		!bytes.Equal(identity.IdentityPublicKey, self.identity.IdentityPublicKey) ||
		!bytes.Equal(identity.ClientPublicKey, self.identity.ClientPublicKey) {
		t.Fatal("Dana's SDK app did not retain her signed public identity and original client")
	}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	follower := core.ConfigFollower()
	for follower == nil {
		select {
		case <-wait.Done():
			t.Fatalf("wait for Dana's SDK config follower: %v", wait.Err())
		case <-poll.C:
		}
		follower = core.ConfigFollower()
	}
	config, err := follower.WaitStanding(wait)
	if err != nil {
		t.Fatalf("wait for Dana's SDK signed standing: %v", err)
	}
	state, err := config.WaitFor(wait, self.pin.GetVersion())
	if err != nil || state == nil || !state.OnChain(self.pin) {
		t.Fatalf("Dana's SDK app did not verify the Owner's admission pin: %v", err)
	}
	anchor, err := core.Anchor()
	if err != nil || anchor == nil || !bytes.Equal(anchor.GenesisSha256, self.genesis) {
		t.Fatal("Dana's SDK app verified a different Owner genesis")
	}
	row := state.SidecarRow(identity.SidecarId)
	signers := row.GetAdmissionSigners()
	acl, err := state.Acl()
	if err != nil || len(signers) != 1 || !bytes.Equal(signers[0], self.ownerId.Bytes()) ||
		row.GetAdmittedAt() != self.pin.GetVersion() || !bytes.Equal(row.GetAdmissionSha256(), self.hash) ||
		!bytes.Equal(row.GetMemberId(), self.memberId.Bytes()) || !worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) ||
		row.GetRevokedAt() != 0 || !acl.ConsentedFor(identity.SidecarId, self.memberId) {
		t.Fatal("Dana's SDK app did not verify the retained admission and consent for her device")
	}
	approvals := app.GetApprovals()
	if approvals == nil {
		t.Fatal("Dana's SDK app does not expose device approvals")
	}
	devices := approvals.GetDevices()
	if devices == nil || devices.Len() != 2 {
		t.Fatal("Dana's app did not show her two live signed devices")
	}
	own, first := devices.Get(0), devices.Get(1)
	if own == nil || own.SidecarId == nil || own.SidecarId.String() != identity.SidecarId.String() || !own.This || own.State != sdk.SidecarDeviceLive ||
		first == nil || first.SidecarId == nil || first.SidecarId.String() != self.ownerId.String() || first.This || first.State != sdk.SidecarDeviceLive {
		t.Fatal("Dana's app did not distinguish this phone from her first native Sidecar")
	}
	// The SDK may still be attaching its EVS wrapper after the core follows.
	for app.GetEvs() == nil {
		select {
		case <-wait.Done():
			t.Fatalf("wait for Dana's SDK file client: %v", wait.Err())
		case <-poll.C:
		}
	}
}

const userStart1PrivatePath = "welcome.txt"
const userStart1PrivateBody = "Dana's private first-run note."

func (self *userStart1SignedDevice) write(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	replica := app.Core().MemberReplica()
	evs := app.GetEvs()
	if replica == nil || replica.Evs() == nil || evs == nil {
		t.Fatal("Dana's admitted app has no verified file replica")
	}
	repo, err := replica.Evs().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &self.memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create Dana's own encrypted repo: %v", err)
	}
	self.fileRepo, err = sdk.IdFromBytes(repo.RepoId().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	s12SdkResult(ctx, t, "write Dana's startup file", func(callback sdk.SidecarResultCallback) {
		evs.Write(self.fileRepo, userStart1PrivatePath, []byte(userStart1PrivateBody), sidecar.EvsVersioningOn, callback)
	})
	file := userFindRead(ctx, t, evs, self.fileRepo, userStart1PrivatePath, 1)
	if file.SignerSidecarId == nil || file.SignerSidecarId.String() != self.identity.SidecarId.String() ||
		string(file.Data) != userStart1PrivateBody || file.Version != 1 || file.CommitVersion < 1 {
		t.Fatal("Dana's SDK app did not verify the first version it signed")
	}
	self.version, self.commit = file.Version, file.CommitVersion
}

func (self *userStart1SignedDevice) read(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarBytes {
	t.Helper()
	evs := app.GetEvs()
	if evs == nil {
		t.Fatal("the restarted app has no SDK file client")
	}
	file := userFindRead(ctx, t, evs, self.fileRepo, userStart1PrivatePath, self.version)
	if file.SignerSidecarId == nil || file.SignerSidecarId.String() != self.identity.SidecarId.String() ||
		string(file.Data) != userStart1PrivateBody || file.Version != self.version || file.CommitVersion != self.commit {
		t.Fatal("Dana's restarted SDK app did not verify the file version it originally signed")
	}
	return file
}

type userEnrollmentCount struct {
	identities int
	bindings   int
	children   int
}

// The backing store includes every binding and child, including any left by
// a partial enrollment that does not appear in the client's device view.
func requireUserEnrollmentCount(ctx context.Context, t testing.TB, networkId server.Id, want userEnrollmentCount) {
	t.Helper()
	var got userEnrollmentCount
	var err error
	server.Db(ctx, func(conn server.PgConn) {
		err = conn.QueryRow(ctx, `
			SELECT
				(SELECT count(*) FROM sidecar_identity WHERE network_id = $1),
				(SELECT count(*) FROM sidecar_identity_binding
					JOIN sidecar_identity USING (sidecar_id) WHERE network_id = $1),
				(SELECT count(*) FROM network_client WHERE network_id = $1 AND source_client_id IS NOT NULL)
		`, networkId).Scan(&got.identities, &got.bindings, &got.children)
	})
	if err != nil {
		t.Fatalf("read the network's enrollment counts: %v", err)
	}
	if got != want {
		t.Fatalf("network enrollment counts were %+v, want %+v", got, want)
	}
}

const (
	userStart1OwnerReadsAfterWrite            = "owner-reads-after-phone-write"
	userStart1OwnerReadsAfterPushRegistration = "owner-reads-after-push-registration"
	userStart1OwnerReadsAfterAppRestart       = "owner-reads-after-app-restart"
)

type userStart1Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	witnessed  bool
	faults     int
	completed  bool
	reader     *sidecar.EvsRepo
	file       *sidecar.EvsFileInfo
}

func readUserStart1Qualification(t testing.TB) *userStart1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("START-1 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{
		userStart1OwnerReadsAfterWrite, userStart1OwnerReadsAfterPushRegistration, userStart1OwnerReadsAfterAppRestart,
	}
	return &userStart1Qualification{
		seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1",
	}
}

// The native Owner catches up to the phone's existing member vault and opens
// its own EVS client. Neither client exchanges keys or reads fixture storage.
func (self *userStart1Qualification) captureFile(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, app *sdk.Sidecar, signed *userStart1SignedDevice) {
	t.Helper()
	repoId, err := sidecar.IdFromBytes(signed.fileRepo.Bytes())
	if err != nil {
		t.Fatalf("parse the SDK phone's startup repo: %v", err)
	}
	writer := app.Core().EvsClient()
	if writer == nil {
		t.Fatal("the signed-in phone did not retain its EVS client")
	}
	file, body, err := userStart1ReadFreshFile(ctx, writer.Repo(repoId))
	if err != nil || file == nil || file.RefId == (sidecar.Id{}) || file.PushId == (sidecar.Id{}) ||
		file.Path != userStart1PrivatePath || file.SignerSidecarId != signed.identity.SidecarId || file.ClientId != signed.identity.ClientId ||
		file.Version != uint64(signed.version) || file.CommitVersion != uint64(signed.commit) || string(body) != userStart1PrivateBody {
		t.Fatalf("the phone's fresh signed file does not match its acknowledged SDK write: %v", err)
	}
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("the Owner did not follow the phone's signed vault creation: %v", err)
	}
	state := config.State()
	if state == nil || !state.OnChain(signed.pin) {
		t.Fatal("the Owner did not verify the phone's signed admission before opening its file")
	}
	repo := state.Repo(repoId)
	readers := state.RepoReaders(repoId)
	if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT || !bytes.Equal(repo.GetOwnerMemberId(), signed.memberId.Bytes()) ||
		!slices.Contains(readers, signed.ownerId) || !slices.Contains(readers, signed.identity.SidecarId) ||
		signed.ownerId == signed.identity.SidecarId {
		t.Fatal("the independently verified vault did not name both consented devices as readers")
	}
	ownerEvs, err := owner.EvsClient()
	if err != nil || ownerEvs == nil {
		t.Fatalf("open the native Owner's independently enrolled EVS client: %v", err)
	}
	self.reader, self.file = ownerEvs.Repo(repoId), file
}

// The seed selects when the Owner reads the original note. Only full injects
// a private EVS outage. Recovery must return the same verified file.
func (self *userStart1Qualification) checkFile(ctx context.Context, t testing.TB, world *World, checkpoint string) {
	t.Helper()
	if checkpoint != self.checkpoint {
		return
	}
	if self.witnessed {
		t.Fatal("START-1 reached its selected Owner read twice")
	}
	self.verifyOwnerRead(ctx, t)
	if self.chaos {
		block := world.Block(WorldBlockEvs)
		if block == nil || block.RunCount() != 1 {
			t.Fatal("START-1 needs the original private EVS block for the selected Owner read")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the private EVS block: %v", err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		file, body, err := userStart1ReadFreshFile(readCtx, self.reader)
		cancel()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || len(body) != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("START-1 %s did not see a retryable EVS 503 with no file bytes", checkpoint)
		}
		if _, available := block.Status(); available || block.RunCount() != 1 {
			t.Fatal("the private EVS block changed during the Owner's failed read")
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the private EVS block on its existing stores: %v", err)
		}
		if block.RunCount() != 2 {
			t.Fatal("the private EVS block did not start exactly one new run")
		}
		self.verifyOwnerRead(ctx, t)
		self.faults++
		t.Logf("START-1 %s saw the private EVS outage and recovered the same signed file", checkpoint)
	} else {
		t.Logf("START-1 %s verified the signed file", checkpoint)
	}
	self.witnessed = true
}

func userStart1ReadFreshFile(ctx context.Context, repo *sidecar.EvsRepo) (*sidecar.EvsFileInfo, []byte, error) {
	var body bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{
		Path: userStart1PrivatePath, Fresh: true, MaxByteCount: int64(len(userStart1PrivateBody)),
	}, &body)
	return file, body.Bytes(), err
}

// Signed configuration and delivery of each device's repo key finish separately.
func (self *userStart1Qualification) verifyOwnerRead(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		file, body, err := userStart1ReadFreshFile(ctx, self.reader)
		if err == nil {
			if file == nil || file.RefId != self.file.RefId || file.Path != self.file.Path || file.PushId != self.file.PushId ||
				file.Version != self.file.Version || file.CommitVersion != self.file.CommitVersion ||
				file.SignerSidecarId != self.file.SignerSidecarId || file.ClientId != self.file.ClientId ||
				string(body) != userStart1PrivateBody {
				t.Fatal("the Owner did not verify the phone's original signed file")
			}
			return
		}
		if !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("fresh signed read by the native Owner: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the Owner did not receive the vault key: %v (%v)", err, ctx.Err())
		case <-poll.C:
		}
	}
}

func (self *userStart1Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !self.witnessed || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("START-1 selected Owner read completed=%t with %d verified EVS outages, expected %d and the original GKM run",
			self.witnessed, self.faults, wantFaults)
	}
	self.completed = true
}

func (self *userStart1Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("START-1 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}
