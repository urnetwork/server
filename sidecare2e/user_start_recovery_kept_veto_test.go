//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-5 against a server that keeps a veto to itself: Dana's laptop vetoes the thief's recovery, api says that it took
// the veto and never writes it down, and three days later its log lets the thief's phone in. The laptop holds to the veto
// its person signed (DESIGN.md §7.9's precedence row).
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

	"google.golang.org/protobuf/proto"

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
		// the desktop hears of the veto from the laptop or not at all, as the two happen to speak; either way its person
		// is told of the recovery once
		expectUserStart5Alarms(t, closing, "Dana's desktop", 1, 1)
		if err := closing.Surprises().Expect("a device that heard of the veto stops where the log lets the recovery in", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventHeadAlarm)+"\\b", 0, 1); err != nil {
			t.Fatal(err)
		}

		words, key := rotateUserStart5Native(t, ctx, laptop.s5NativeUr)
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
		shown := awaitUserStart5Window(ctx, t, laptop, thiefId)
		veto := laptop.Terminal(ctx, t, "approve", shown.approvalId, "--deny")
		veto.Await("[y/N] ")
		veto.Answer("yes")
		veto.Finish()
		if kept := vetoes.count(); kept != 1 {
			t.Fatalf("api kept %d vetoes to itself", kept)
		}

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
		if listed, err := laptop.run(ctx, "approve"); err != nil || strings.Contains(listed, thiefId.String()+"  ") && strings.Contains(listed, sidecar.SidecarApprovalRecoveryUnseen) {
			t.Errorf("the laptop still asks about the revoked phone: %v\n%s", err, listed)
		}

		// it signs and seals again: a new code, for the compromise it is
		fresh, freshKey := rotateUserStart5Native(t, ctx, laptop.s5NativeUr, "--compromise")
		defer clear(fresh)
		closing.plantRecoveryCode([]string{string(fresh)})
		if bytes.Equal(key, freshKey) {
			t.Fatal("the new code is the stolen one")
		}
		awaitUserStart5NativeWraps(t, ctx, network, freshKey)
		if kept := vetoes.count(); kept != 1 {
			t.Errorf("the laptop posted its veto %d times to an api that said it took it", kept)
		}

		config := desktop.Follower().Client()
		userRecoveryWait(ctx, t, "the desktop at the log's end", func() (bool, error) {
			if err := config.CatchUp(ctx); err != nil {
				return false, nil
			}
			row := config.State().SidecarRow(thiefId)
			return row != nil && row.GetRevokedAt() != 0 && config.State().Pin().GetVersion() == userStart5EntryTip(ctx, t, sequencer, network).GetVersion(), nil
		})
		closing.Effects().Refused("a place in "+world.Network.Name, "the thief's phone")
		closing.leaveOut("the veto stores and sends nothing of Dana's that a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: world.Network, client: config,
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "desktop", laptop.Binding.SidecarId: "laptop", thiefId: "the thief's phone",
			},
			statements: []string{
				"sidecar_admit by desktop", "recovery_bind by laptop", "authority_proposal by " + caseRecoverySigner, "sidecar_revoke by laptop",
				"recovery_rebind by laptop",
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
