//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-5 against a server that keeps a veto to itself: Dana's laptop vetoes the thief's recovery, api says that it took
// the veto and never writes it down, and three days later its log lets the thief's phone in. The laptop holds to the veto
// its person signed (DESIGN.md §7.9's precedence row), and so does her phone where the laptop told it (§6.4's HeadCheck).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// An api that answers each RecoveryVeto posted to it as taken, at the log's tip, and lands none.
type userStart5KeptVetoes struct {
	stateLock sync.Mutex
	kept      int
}

// How many vetoes api kept to itself.
func (self *userStart5KeptVetoes) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.kept
}

// Puts such an api in front of network's log until the test ends.
func keepUserStart5Vetoes(t testing.TB, world *World, network *WorldNetwork) *userStart5KeptVetoes {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	vetoes := &userStart5KeptVetoes{}
	world.T3().Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.Method != http.MethodPost || request.URL.Path != "/network/config/delta" || request.Body == nil {
			return serve()
		}
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		args, signed := &controller.NetworkConfigDeltaArgs{}, &bridge.Signed{}
		if json.Unmarshal(body, args) != nil || proto.Unmarshal(args.Signed, signed) != nil ||
			bridge.SignedType(signed.GetType()) != bridge.SignedType_SIGNED_RECOVERY_VETO {
			return serve()
		}
		tip, err := sequencer.Tip(request.Context(), network.NetworkId)
		if err != nil {
			return nil, err
		}
		answer, err := json.Marshal(&controller.NetworkConfigPinResult{N: tip.GetVersion(), Chain: tip.GetChain()})
		if err != nil {
			return nil, err
		}
		vetoes.stateLock.Lock()
		defer vetoes.stateLock.Unlock()
		vetoes.kept += 1
		return &http.Response{
			StatusCode: http.StatusOK, Status: http.StatusText(http.StatusOK), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(answer)), ContentLength: int64(len(answer)),
			Request: request,
		}, nil
	})
	return vetoes
}

// A thief has Dana's password and the paper her words were on, and api is on his side: it takes her veto and tells
// nobody. When his 72 hours are over the log admits his phone. Her laptop does not go along: it says that it stopped, why
// and which device to revoke. Her answer there revokes the phone, and the laptop follows the network again.
func TestE2eUserStart5KeptVeto(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Phone = false
		world, clock := newUserVariantRecoveryWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.World.T3().Net().Capture()
		laptop, desktop := world.Laptop, world.Owner
		networkId, memberId := world.Network.NetworkId, world.Network.MemberId()
		network := &WorldNetwork{T3Network: world.Network, Clients: []*sidecart3.T3Device{desktop}}
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		// the desktop has not spoken to the laptop since the veto, so it follows the log and warns its person
		expectUserStart5Alarms(t, closing, "Dana's desktop", 1, 1)
		if err := closing.Surprises().Expect("the laptop's own log says where it stopped and why", sidecartest.CaseSurpriseError,
			`\[config\]\S+ fork at [0-9]+: a recovery this device holds a valid veto of took effect$`, 1, 1); err != nil {
			t.Fatal(err)
		}

		words, key := rotateUserStart5Code(t, ctx, laptop.s5NativeUr, desktop.Sidecar(), memberId)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		awaitUserStart5NativeWraps(t, ctx, network, key)

		thief := world.newApp(ctx, t)
		enrollUserSdkPhone(ctx, t, thief)
		awaitUserRecoveryJoining(ctx, t, thief.app.Core())
		thiefId := thief.app.Core().Identity().SidecarId
		stolen := submitUserStart5RecoveryInput(ctx, t, capture, thief.app, words)
		deadline := requireUserStart5Pending(t, stolen, memberId, clock.Now())

		// Dana vetoes it, and api says that it is done
		vetoes := keepUserStart5Vetoes(t, world.World, network)
		defer world.World.T3().Api().SetApiHook(nil)
		vetoUserStart5Kept(ctx, t, laptop, thiefId, vetoes)

		cutUserStart(t, run, world.World, WorldBlockGkm)
		clock.advanceTo(deadline)
		active := activateUserRecovery(ctx, t, networkId, stolen.StatementId)
		if active.N == nil {
			t.Fatalf("api did not let the recovery in, though it told nobody of the veto: %+v", active)
		}
		if admitted, err := sequencer.Admitted(ctx, networkId, thiefId); err != nil || !admitted {
			t.Fatalf("the log does not admit the thief's phone: %v", err)
		}

		// the laptop stands before it and says so, whatever the log says
		stopped := fmt.Sprintf("stopped before position %d", *active.N)
		var status string
		userRecoveryWait(ctx, t, "the laptop's refusal of the recovery", func() (bool, error) {
			var err error
			status, err = laptop.run(ctx, "status")
			return err == nil && strings.Contains(status, stopped), err
		})
		if !strings.Contains(status, fmt.Sprintf("until device %s is revoked as compromised", thiefId)) {
			t.Errorf("the laptop's status does not say how to go on:\n%s", status)
		}
		if devices, err := laptop.run(ctx, "devices"); err != nil || strings.Contains(devices, thiefId.String()) {
			t.Errorf("the laptop lists the phone it refuses as a device: %v\n%s", err, devices)
		}
		offered := awaitUserStart5Unseen(ctx, t, laptop, thiefId)
		closing.Screens().Showed("laptop", "approvals", offered.line)
		closing.Screens().Says("laptop", "approvals", thiefId.String(), sidecar.SidecarApprovalRecoveryUnseen)

		// the way on is hers, on that laptop
		revoke := laptop.Terminal(ctx, t, "approve", offered.approvalId, "--revoke")
		if question := revoke.Await("[y/N] "); !strings.Contains(question, fmt.Sprintf("a compromise revocation of device %s from entry %d", thiefId, *active.N)) {
			t.Errorf("the revocation's question does not name the phone and where it came in: %q", question)
		}
		revoke.Answer("yes")
		revoke.Finish()
		if admitted, err := sequencer.Admitted(ctx, networkId, thiefId); err != nil || admitted {
			t.Errorf("the thief's phone stands in Dana's network: %v", err)
		}
		userRecoveryWait(ctx, t, "the laptop on the network's log again", func() (bool, error) {
			status, err := laptop.run(ctx, "status")
			return err == nil && strings.Contains(status, "followed, at position ") && !strings.Contains(status, "stopped before"), err
		})

		// it signs and seals again: a repository of Dana's
		made := &sidecar.GitRepositoryView{}
		if answer, err := laptop.run(ctx, "repo", "create", "After the thief", "--json"); err != nil || json.Unmarshal([]byte(answer), made) != nil || made.RepoId == (sidecar.Id{}) {
			t.Fatalf("the laptop makes a repository once it follows the network again: %v\n%s", err, answer)
		}
		config := awaitUserStart5Revoked(ctx, t, desktop, sequencer, network, thiefId)
		if config.State().Repo(made.RepoId) == nil {
			t.Error("the desktop does not know the repository that the laptop made")
		}

		// a new code, for the compromise it is
		fresh, freshKey := rotateUserStart5Code(t, ctx, laptop.s5NativeUr, desktop.Sidecar(), memberId, "--compromise")
		defer clear(fresh)
		closing.plantRecoveryCode([]string{string(fresh)})
		if bytes.Equal(key, freshKey) {
			t.Fatal("the new code is the stolen one")
		}
		awaitUserStart5NativeWraps(t, ctx, network, freshKey)
		if kept := vetoes.count(); kept != 1 {
			t.Errorf("the laptop posted its veto %d times to an api that said it took it", kept)
		}
		if asked := userStart5Asked(ctx, t, laptop, thiefId); len(asked) != 0 {
			t.Errorf("the laptop still asks about the phone Dana revoked: %v", asked)
		}

		awaitUserStart5Revoked(ctx, t, desktop, sequencer, network, thiefId)
		closing.leaveOut("the veto stores and sends nothing of Dana's that a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: world.Network, client: config,
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "desktop", laptop.Binding.SidecarId: "laptop", thiefId: "the thief's phone",
			},
			statements: []string{
				"sidecar_admit by desktop", "recovery_bind by desktop", "authority_proposal by " + caseRecoverySigner, "sidecar_revoke by laptop",
				"repo_create by laptop", "recovery_rebind by desktop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Waits until the device's `ur approve` lists the recovery it refuses, which it answers with a revocation.
func awaitUserStart5Unseen(ctx context.Context, t testing.TB, native *userVariantNative, sidecarId sidecar.Id) *userStart5Listed {
	t.Helper()
	var listed *userStart5Listed
	userRecoveryWait(ctx, t, "the refused recovery on the laptop's list", func() (bool, error) {
		screen, err := native.run(ctx, "approve")
		if err != nil {
			return false, err
		}
		for _, line := range userStart5ListedLine.FindAllStringSubmatch(screen, -1) {
			if line[2] != sidecar.SidecarApprovalRecoveryUnseen || line[3] != sidecarId.String() {
				continue
			}
			if !strings.Contains(line[4], sidecar.SidecarDecisionRevoke) || !strings.Contains(screen, "this device refuses that recovery") {
				t.Fatalf("the laptop does not say that it refuses the recovery, or offers no revocation:\n%s", screen)
			}
			listed = &userStart5Listed{approvalId: line[1], line: line[0]}
		}
		return listed != nil, nil
	})
	return listed
}

// The same server, and Dana's phone has met her laptop since she vetoed: the laptop told it of the veto api tells nobody of.
// So her phone does not go along either. Its app says that it refuses the recovery, and her answer there lets both go on.
func TestE2eUserStart5ToldVeto(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.OpenApp = openUserStart5AskingApp
		world, clock := newUserVariantRecoveryBase(t, settings)
		func() {
			ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
			defer cancel()
			world.SignUp(ctx, t)
			// her devices reach each other over a relay, for which a compute plan brings no data
			now := server.NowUtc()
			if err := model.AddBasicTransferBalance(ctx, world.Network.NetworkId, settings.FreeDataByteCount, now, now.Add(settings.PlanDuration)); err != nil {
				t.Fatalf("give Dana's account its data: %v", err)
			}
			world.OpenDevices(ctx, t)
		}()
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.World.T3().Net().Capture()
		laptop, desktop, phone := world.Laptop, world.Owner, world.Phone.app
		networkId, memberId := world.Network.NetworkId, world.Network.MemberId()
		network := &WorldNetwork{T3Network: world.Network, Clients: []*sidecart3.T3Device{desktop}}
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct {
			reason   string
			kind     sidecartest.CaseSurpriseKind
			pattern  string
			minCount int
			maxCount int
		}{
			{reason: "the desktop, which answers no HeadCheck and heard of no veto, warns of a device none of Dana's signed; her phone, which refused it, never does",
				kind: sidecartest.CaseSurpriseAlarm, pattern: "^" + string(sidecar.SidecarEventAdmissionAlarm) + `\b`, minCount: 1, maxCount: 1},
			{reason: "the desktop's own clock has not run the 72 hours that passed on api's, and the phone refuses the recovery",
				kind: sidecartest.CaseSurpriseAlarm, pattern: "^" + string(sidecar.SidecarEventRecoveryUnseen) + `\b`, minCount: 2, maxCount: 2},
			{reason: "the phone's log stops before the recovery: its follower says so, and what stops its sealing",
				kind: sidecartest.CaseSurpriseAlarm, pattern: "^" + string(sidecar.SidecarEventHeadAlarm) + " " + string(sidecar.SidecarHeadAlarmFork) + `\b`, minCount: 1, maxCount: 2},
			{reason: "the laptop's log and the phone's each say where it stopped and why",
				kind: sidecartest.CaseSurpriseError, pattern: `\[config\]\S+ fork at [0-9]+: a recovery this device holds a valid veto of took effect$`, minCount: 2, maxCount: 2},
		} {
			if err := closing.Surprises().Expect(want.reason, want.kind, want.pattern, want.minCount, want.maxCount); err != nil {
				t.Fatal(err)
			}
		}
		core := phone.Core()
		phoneId := core.Identity().SidecarId
		userRevokeWait(ctx, t, "the laptop to agree with the phone", func() (bool, error) {
			return !core.Status().WitnessedAt.IsZero(), nil
		})

		words, key := rotateUserStart5Code(t, ctx, laptop.s5NativeUr, desktop.Sidecar(), memberId)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		awaitUserStart5NativeWraps(t, ctx, network, key)

		thief := world.newApp(ctx, t)
		enrollUserSdkPhone(ctx, t, thief)
		awaitUserRecoveryJoining(ctx, t, thief.app.Core())
		thiefId := thief.app.Core().Identity().SidecarId
		stolen := submitUserStart5RecoveryInput(ctx, t, capture, thief.app, words)
		deadline := requireUserStart5Pending(t, stolen, memberId, clock.Now())

		// the phone shows the recovery, and Dana vetoes it on her laptop
		userRecoveryWait(ctx, t, "the recovery on the phone's list", func() (bool, error) {
			return userStart5AppItem(phone, sdk.SidecarApprovalKindRecoveryWindow, thiefId) != nil, nil
		})
		held := core.ConfigFollower().Client()
		if vetoes := held.Vetoes(); len(vetoes) != 0 {
			t.Fatalf("the phone holds %d vetoes before Dana gave one", len(vetoes))
		}
		vetoes := keepUserStart5Vetoes(t, world.World, network)
		defer world.World.T3().Api().SetApiHook(nil)
		vetoUserStart5Kept(ctx, t, laptop, thiefId, vetoes)
		userRevokeWait(ctx, t, "the laptop to tell the phone of the veto", func() (bool, error) {
			return len(held.Vetoes()) == 1, nil
		})

		cutUserStart(t, run, world.World, WorldBlockGkm)
		clock.advanceTo(deadline)
		active := activateUserRecovery(ctx, t, networkId, stolen.StatementId)
		if active.N == nil {
			t.Fatalf("api did not let the recovery in, though it told nobody of the veto: %+v", active)
		}

		// neither goes along, and the app says so
		var refused *sdk.SidecarApprovalItem
		userRecoveryWait(ctx, t, "the refused recovery on the phone's list", func() (bool, error) {
			refused = userStart5AppItem(phone, sdk.SidecarApprovalKindRecoveryUnseen, thiefId)
			return refused != nil, nil
		})
		if !refused.RecoveryRefused || refused.Position != int64(*active.N) || !refused.Decisions.Contains(sdk.SidecarDecisionRevoke) {
			t.Fatalf("the phone does not say that it refuses the recovery at %d, or offers no revocation: %+v", *active.N, refused)
		}
		closing.Screens().Showed("phone", "approvals", fmt.Sprintf("%s of %s, refused here: %t", refused.Kind, refused.SidecarId, refused.RecoveryRefused))
		closing.Screens().Says("phone", "approvals", thiefId.String(), sdk.SidecarApprovalKindRecoveryUnseen)
		if pin := held.Pin().GetVersion(); *active.N <= pin {
			t.Errorf("the phone stands at %d, past the recovery it refuses at %d", pin, *active.N)
		}
		if devices, err := casePersonDevices(phone)(); err != nil || strings.Contains(devices, thiefId.String()) {
			t.Errorf("the phone lists the device it refuses as one of Dana's: %v\n%s", err, devices)
		}
		awaitUserStart5Unseen(ctx, t, laptop, thiefId)

		// one answer, on the phone, is enough for both
		s12SdkResult(ctx, t, "revoke the phone Dana never had", func(callback sdk.SidecarResultCallback) {
			decideShownApproval(phone.GetApprovals(), refused, sdk.SidecarDecisionRevoke, callback)
		})
		if admitted, err := sequencer.Admitted(ctx, networkId, thiefId); err != nil || admitted {
			t.Errorf("the thief's phone stands in Dana's network: %v", err)
		}
		userRecoveryWait(ctx, t, "the phone on the network's log again", func() (bool, error) {
			row := held.State().SidecarRow(thiefId)
			return held.Fork() == nil && row != nil && row.GetRevokedAt() != 0 && len(held.Vetoes()) == 0, nil
		})
		userRecoveryWait(ctx, t, "the laptop on the network's log again", func() (bool, error) {
			status, err := laptop.run(ctx, "status")
			return err == nil && strings.Contains(status, "followed, at position ") && !strings.Contains(status, "stopped before"), err
		})
		config := awaitUserStart5Revoked(ctx, t, desktop, sequencer, network, thiefId)
		for _, kind := range []string{sdk.SidecarApprovalKindRecoveryUnseen, sdk.SidecarApprovalKindAdmissionAlarm} {
			if item := userStart5AppItem(phone, kind, thiefId); item != nil {
				t.Errorf("the phone still asks about the phone Dana revoked: %s", kind)
			}
		}
		if asked := userStart5Asked(ctx, t, laptop, thiefId); len(asked) != 0 {
			t.Errorf("the laptop still asks about the phone Dana revoked: %v", asked)
		}

		closing.leaveOut("the devices' own relay is all a balance pays for here: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: world.Network, client: config,
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "desktop", laptop.Binding.SidecarId: "laptop", phoneId: "phone", thiefId: "the thief's phone",
			},
			statements: []string{
				"sidecar_admit by desktop", "sidecar_admit by desktop", "recovery_bind by desktop", "authority_proposal by " + caseRecoverySigner,
				"sidecar_revoke by phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Opens an app that asks each device of its network for its heads every ten seconds, not every six hours.
func openUserStart5AskingApp(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(core *sidecar.SidecarSettings) {
		protocol := core.ProtocolSettings
		protocol.HeadCheckInterval, protocol.HeadCheckRoundPeerCount = 10*time.Second, 8
	})
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// Dana's veto on her laptop's terminal of the recovery that admits sidecarId, which api keeps to itself.
func vetoUserStart5Kept(ctx context.Context, t testing.TB, laptop *userVariantNative, sidecarId sidecar.Id, vetoes *userStart5KeptVetoes) {
	t.Helper()
	shown := awaitUserStart5Window(ctx, t, laptop, sidecarId)
	veto := laptop.Terminal(ctx, t, "approve", shown.approvalId, "--deny")
	veto.Await("[y/N] ")
	veto.Answer("yes")
	veto.Finish()
	if kept := vetoes.count(); kept != 1 {
		t.Fatalf("api kept %d vetoes to itself", kept)
	}
}

// The app's open item of kind about sidecarId, nil for none.
func userStart5AppItem(app *sdk.Sidecar, kind string, sidecarId sidecar.Id) *sdk.SidecarApprovalItem {
	items := app.GetApprovals().GetPending()
	for index := range items.Len() {
		if item := items.Get(index); item.Kind == kind && item.SidecarId != nil && item.SidecarId.String() == sidecarId.String() {
			return item
		}
	}
	return nil
}

// The kinds of what the device's `ur approve` asks about sidecarId, its request to join left out: any device that signs in
// has one, and nobody has to answer it.
func userStart5Asked(ctx context.Context, t testing.TB, native *userVariantNative, sidecarId sidecar.Id) []string {
	t.Helper()
	screen, err := native.run(ctx, "approve")
	if err != nil {
		t.Fatalf("list what waits for the device's decision: %v", err)
	}
	kinds := []string{}
	for _, line := range userStart5ListedLine.FindAllStringSubmatch(screen, -1) {
		if line[2] != sidecar.SidecarApprovalAdmission && line[3] == sidecarId.String() {
			kinds = append(kinds, line[2])
		}
	}
	return kinds
}

// Waits until the desktop stands at the log's end with sidecarId revoked there. Answers its client.
func awaitUserStart5Revoked(ctx context.Context, t testing.TB, desktop *sidecart3.T3Device, sequencer *model.ConfigLogSequencer, network *WorldNetwork, sidecarId sidecar.Id) *sidecar.ConfigClient {
	t.Helper()
	config := desktop.Follower().Client()
	userRecoveryWait(ctx, t, "the desktop at the log's end", func() (bool, error) {
		if err := config.CatchUp(ctx); err != nil {
			return false, nil
		}
		row := config.State().SidecarRow(sidecarId)
		return row != nil && row.GetRevokedAt() != 0 && config.State().Pin().GetVersion() == userStart5EntryTip(ctx, t, sequencer, network).GetVersion(), nil
	})
	return config
}
