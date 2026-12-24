//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-5, recovering with the 12 words after every device is lost (INTEGRATION.md): the whole journey in the app, the
// thief's recovery that Dana's laptop shows and she vetoes there, a log forked under a recovering phone, a team where
// the recovery key is one signature of two. An island's is user_start_recovery_island_test.go. The hosted log runs on the world's shared clock, which the
// 72 hour window passes on.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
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

// The window the design gives a member to stop a recovery that is not theirs (§7.9).
const userStart5Window = 72 * time.Hour

// Dana's phone, laptop and mail device are gone. She signs in on a new phone, chooses Recover and types her 12 words.
func TestE2eUserStart5(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted, userVariantIsland)
	if run.Variant == userVariantIsland {
		runUserStart5Island(t, run)
		return
	}
	runUserStart5Hosted(t, run)
}

func runUserStart5Hosted(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, oldSpace, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.NetworkCount = 0
			settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
		})
		defer world.Close()
		defer oldSpace.Close()
		ctx, cancel := world.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.T3().Net().Capture()
		traffic := observeUserStart5RecoveryTraffic(t, world, capture)
		defer world.T3().Api().SetApiHook(nil)

		// what Dana has before she loses it: a delivered message, a shared file, a note in her vault, and the 12 words
		// her old phone showed her
		const subject = "Your cabin booking"
		const body = "The key is under the third stone."
		mailbox := openUserMailInbox(ctx, t, world, "dana-lost-all", subject, body)
		network := mailbox.Network
		login, ready := userStart5FixturePasswordLogin(ctx, network)
		if !ready {
			t.Fatal("Dana's account has no password to sign in with")
		}
		delivered := awaitMailAppPage(t, ctx, mailbox.Mail, DefaultWorldMailSettings(), sidecar.MailFolderInbox, subject, false, false).Entry
		deliveredId, err := sidecar.IdFromBytes(delivered.GetId())
		if err != nil {
			t.Fatal(err)
		}
		letter := captureUserStart5SignedFile(ctx, t, mailbox.Reader.Sidecar(), mailbox.MailboxId,
			sidecar.MailMessagePath(sidecar.MailYearMonthOf(delivered.GetTime()), deliveredId))
		laptop := network.Owner()
		data := seedUserRecoveryData(ctx, t, network)
		file := captureUserStart5SignedFile(ctx, t, laptop.Sidecar(), data.repoId, userRecoveryPath)
		vault := captureUserStart5SignedVault(ctx, t, laptop.Sidecar(), data)
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		original, err := sequencer.Read(ctx, network.NetworkId, 0)
		if err != nil || len(original.SignedGenesis) == 0 {
			t.Fatalf("read the network's signed genesis: %v", err)
		}
		genesis := bridge.GenesisChain(original.SignedGenesis)
		oldPhone := openUserStart5EntryPasswordPhone(ctx, t, oldSpace, network, login, sdk.SidecarComponentEvs)
		userFindAdmitPhone(ctx, t, laptop, oldPhone.app)
		words := readUserStart5PrivateBindingInput(ctx, t, oldPhone.app)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		key := userStart5SubmittedKeyHash(t, words)
		assertUserStart5BindingCoverage(ctx, t, oldPhone.app.Core(), network.MemberId(), key)
		stranger := refuseUserStart5OnAnotherAccount(ctx, t, world, capture, traffic, sequencer, oldSpace, network, words)
		closing.Effects().Refused("admission to "+stranger.Name, "Dana's code on another account")

		// every old device goes
		lost := map[sidecar.Id]string{
			laptop.Sidecar().Identity().SidecarId: "laptop", network.Clients[1].Sidecar().Identity().SidecarId: "mail receiver",
			oldPhone.app.Core().Identity().SidecarId: "old phone",
		}
		oldPhone.close(t)
		for _, device := range network.Clients {
			stop, stopped := context.WithTimeout(ctx, 15*time.Second)
			if err := device.Sidecar().CloseAndWait(stop); err != nil {
				t.Errorf("%s did not stop: %v", device.Name, err)
			}
			stopped()
			device.Close()
		}
		// On a chaos run one of the stores she recovers from goes away and comes back, where the seed says.
		cut := func(at uint64, block string) {
			t.Helper()
			if run.Seed%3 == at {
				cutUserStart(t, run, world, block)
			}
		}

		// a new phone, signed in with her password alone
		newSpace := newUserStart5EntryPhoneSpace(t, world)
		defer newSpace.Close()
		requireUserStart5FreshPhoneSpace(t, newSpace, oldSpace)
		phone := openUserStart5EntryPasswordPhone(ctx, t, newSpace, network, login, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		core := phone.app.Core()
		candidate := core.Identity()
		if lost[candidate.SidecarId] != "" {
			t.Fatal("the new phone has a lost device's identity")
		}
		awaitUserRecoveryJoining(ctx, t, core)
		assertUserRecoveryHeld(t, core)

		// the phone is not Dana's yet, so it makes no code for her
		before := userStart5EntryTip(ctx, t, sequencer, network)
		if refused := readUserStart5AppBinding(ctx, t, phone.app); refused.returnedCode || refused.ok || !refused.held {
			t.Fatalf("a phone nobody admitted made a recovery code (answered=%t, ok=%t, code=%t)", refused.answered, refused.ok, refused.returnedCode)
		}

		// a mistyped word stops in the app
		asked := traffic.snapshot()
		mistyped := makeUserStart5ChecksumInput(t)
		refused := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, mistyped)
		clear(mistyped)
		if refused.Ok || refused.Phase != "" || refused.Code != sdk.SidecarCodeRecoveryChecksum {
			t.Fatalf("a mistyped word was not refused by its checksum: %+v", refused)
		}
		if traffic.snapshot() != asked || !proto.Equal(before, userStart5EntryTip(ctx, t, sequencer, network)) {
			t.Fatal("a mistyped word reached a server")
		}

		pending := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		deadline := requireUserStart5Pending(t, pending, network.MemberId(), clock.Now())
		if now := traffic.snapshot(); now[0] <= asked[0] || now[1] != asked[1]+1 {
			t.Fatalf("the recovery read %d wraps and filed %d statements, want one statement", now[0]-asked[0], now[1]-asked[1])
		}
		filed := traffic.snapshot()
		assertUserStart5SignedRecoveryProposal(ctx, t, sequencer, network, before.GetVersion(), candidate, pending, key)
		cut(0, WorldBlockGkm)
		clock.advanceTo(deadline.Add(-time.Minute))
		if early := activateUserRecovery(ctx, t, network.NetworkId, pending.StatementId); early.N != nil || early.RunAt == nil || !early.RunAt.Equal(deadline) {
			t.Fatalf("a minute before the window's end the recovery answers %+v", early)
		}
		if again := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words); again.Phase != sdk.SidecarRecoveryPhasePending || !bytes.Equal(again.StatementId, pending.StatementId) {
			t.Fatalf("the words typed again inside the window answer %+v", again)
		}
		assertUserRecoveryHeld(t, core)

		clock.advanceTo(deadline)
		if active := activateUserRecovery(ctx, t, network.NetworkId, pending.StatementId); active.N == nil {
			t.Fatalf("the window ended and the recovery did not activate: %+v", active)
		}
		// Admitted, and still held: the phone writes and reads nothing before it checked the log back to the genesis her
		// words signed.
		userRecoveryWait(ctx, t, "the phone's wait at its anchor", func() (bool, error) { return core.RecoveryAwaitingAnchor(), nil })
		if replica := core.MemberReplica(); replica == nil || replica.Evs() != nil {
			t.Fatal("the phone reads files before it checked the log")
		}
		if posts := traffic.snapshot()[1]; posts != filed[1] {
			t.Fatalf("the phone filed %d statements before it checked the log", posts-filed[1])
		}
		cut(1, WorldBlockGkm)
		anchored := anchorUserStart5(ctx, t, capture, phone.app, words)
		if !bytes.Equal(anchored.StatementId, pending.StatementId) || !anchored.OfferRotate {
			t.Fatalf("the anchor ended another recovery, or offers no new code: %+v", anchored)
		}
		assertUserStart5SignedGenesis(t, core, genesis)
		closing.Screens().Showed("recovered phone", "recovery", anchored.Phase)
		closing.Screens().Says("recovered phone", "recovery", sdk.SidecarRecoveryPhaseAnchored)

		// her vault, file and mail again, as they were signed
		cut(2, WorldBlockEvs)
		assertUserRecoveryData(ctx, t, closing, phone.app, data)
		file.readBack(ctx, t, core)
		if again := captureUserStart5SignedVault(ctx, t, core, data); again != vault {
			t.Fatal("the vault's note is not the one her laptop signed")
		}
		message := readUserStart5Message(t, phone.app, awaitUserDecMessage(ctx, t, phone.app, "inbox", subject).Id)
		if message.Subject != subject || strings.TrimSpace(message.Text) != body || message.Trust != string(sidecar.MailTrustUntrusted) {
			t.Fatal("the mailbox's message is not the one that was delivered")
		}
		letter.readBack(ctx, t, core)
		closing.Plant(capture, "message subject", subject)
		closing.Plant(capture, "message body", body)
		closing.Screens().Showed("recovered phone", "message", message.Subject+"\n"+message.Text)
		closing.Screens().Says("recovered phone", "message", subject, body)

		// she takes away each old device from the phone's list
		lines := []string{casePersonDeviceLine(candidate.SidecarId.String(), sdk.SidecarDeviceLive, true)}
		for id := range lost {
			revokeUserStart5(ctx, t, phone.app, id)
			if standing, err := sequencer.Admitted(ctx, network.NetworkId, id); err != nil || standing {
				t.Errorf("the lost %s stands after Dana revoked it: %v", lost[id], err)
			}
			lines = append(lines, casePersonDeviceLine(id.String(), sdk.SidecarDeviceRevoked, false))
		}
		closing.Screens().Reads("recovered phone", "devices", func(ctx context.Context) (string, error) {
			return casePersonDevices(phone.app)()
		})
		closing.Screens().Says("recovered phone", "devices", lines...)

		closing.inboxMessages(core.Mail, subject)
		deviceNames := map[sidecar.Id]string{candidate.SidecarId: "recovered phone"}
		for id, name := range lost {
			deviceNames[id] = name
		}
		closing.expect(&caseNetwork{
			// the mail edge's stream reached the mail receiver
			network: network.T3Network, client: core.ConfigFollower().Client(), deviceNames: deviceNames, reached: true,
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(len(subject + body))},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(data.repoId), path: userRecoveryPath,
				versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(userRecoveryFile)}}}},
			statements: slices.Concat(userRecoveryMailStatements, userRecoveryDataStatements, []string{
				"sidecar_admit by laptop", "recovery_bind by old phone", "authority_proposal by " + caseRecoverySigner,
				"sidecar_revoke by recovered phone", "sidecar_revoke by recovered phone", "sidecar_revoke by recovered phone",
			}),
		}, &caseNetwork{
			network: stranger.T3Network, client: stranger.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{stranger.Owner().Sidecar().Identity().SidecarId: "another person's laptop"},
			// its first device pushes the network's first configuration, and Dana's code, refused there, writes nothing
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, unwritten: "Dana's code is refused on another person's account before any statement",
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Dana's words on a phone that is signed in to another person's account: there they are nobody's code. They reach neither
// the recovery wraps nor the log of either network, and Dana's own phone stays signed in. The answer is that person's network.
func refuseUserStart5OnAnotherAccount(ctx context.Context, t testing.TB, world *World, capture *sidecartest.PrivacyCapture, traffic *userStart5RecoveryTraffic,
	sequencer *model.ConfigLogSequencer, danaSpace *sdk.NetworkSpace, dana *WorldNetwork, words []byte) *WorldNetwork {
	t.Helper()
	stranger := newUserRecoveryNetwork(ctx, t, world, "another-person")
	login, ready := userStart5FixturePasswordLogin(ctx, stranger)
	if !ready {
		t.Fatal("the other person's account has no password to sign in with")
	}
	space := newUserStart5EntryPhoneSpace(t, world)
	defer space.Close()
	requireUserStart5FreshPhoneSpace(t, space, danaSpace)
	phone := openUserStart5EntryPasswordPhone(ctx, t, space, stranger, login, sdk.SidecarComponentEvs)
	defer phone.close(t)
	awaitUserRecoveryJoining(ctx, t, phone.app.Core())
	asked := traffic.snapshot()
	danaTip, strangerTip := userStart5EntryTip(ctx, t, sequencer, dana), userStart5EntryTip(ctx, t, sequencer, stranger)
	if wrong := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words); wrong.Ok || wrong.Phase != "" ||
		wrong.Code != sdk.SidecarCodeRecoveryCodeNotCurrent || wrong.MemberId != nil || len(wrong.StatementId) != 0 {
		t.Fatalf("Dana's words on another person's account answer %+v", wrong)
	}
	assertUserRecoveryHeld(t, phone.app.Core())
	if traffic.snapshot() != asked || !proto.Equal(danaTip, userStart5EntryTip(ctx, t, sequencer, dana)) ||
		!proto.Equal(strangerTip, userStart5EntryTip(ctx, t, sequencer, stranger)) {
		t.Fatal("Dana's words on another person's account reached a server")
	}
	if danaSpace.GetApi().GetByJwt() == "" {
		t.Fatal("the other person's sign-in ended Dana's")
	}
	return stranger
}

// On a chaos run a service the case is about to read from goes away and comes back, which is one fault.
func cutUserStart(t testing.TB, run *userVariantRun, world *World, block string) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if err := world.Restart(block); err != nil {
		t.Fatalf("restart the %s: %v", block, err)
	}
	run.AddFaults(1)
}

// A thief has Dana's password and the paper her words were on. The recovery he starts shows on her laptop, where she
// vetoes it and makes a new code for a compromise. His admits nothing, the old words are dead, and the new ones work.
func TestE2eUserStart5Thief(t *testing.T) {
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
		expectUserStart5Alarms(t, closing, "Dana's desktop", 1, 1)

		words, key := rotateUserStart5Native(t, ctx, laptop.s5NativeUr)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		awaitUserStart5NativeWraps(t, ctx, network, key)

		thief := world.newApp(ctx, t)
		enrollUserSdkPhone(ctx, t, thief)
		awaitUserRecoveryJoining(ctx, t, thief.app.Core())
		thiefId := thief.app.Core().Identity().SidecarId
		stolen := submitUserStart5RecoveryInput(ctx, t, capture, thief.app, words)
		stolenDeadline := requireUserStart5Pending(t, stolen, memberId, clock.Now())

		// the laptop shows it, with the only answer that is hers to give
		shown := awaitUserStart5Window(ctx, t, laptop, thiefId)
		closing.Screens().Showed("laptop", "approvals", shown.line)
		closing.Screens().Says("laptop", "approvals", thiefId.String(), sidecar.SidecarApprovalRecoveryWindow)
		veto := laptop.Terminal(ctx, t, "approve", shown.approvalId, "--deny")
		if question := veto.Await("[y/N] "); !strings.Contains(question, thiefId.String()) {
			t.Errorf("the veto's question does not name the device it refuses: %q", question)
		}
		veto.Answer("yes")
		veto.Finish()
		config := desktop.Follower().Client()
		userRecoveryWait(ctx, t, "the veto in the signed log", func() (bool, error) {
			if err := config.CatchUp(ctx); err != nil {
				return false, err
			}
			window, held := config.State().RecoveryWindow(stolen.StatementId)
			return held && window.ClosedAt != 0, nil
		})
		// his phone still asks to join, as any phone that signs in does, and has no answer
		if listed, err := laptop.run(ctx, "approve"); err != nil || strings.Contains(listed, shown.approvalId) {
			t.Errorf("the laptop still lists the vetoed recovery: %v %q", err, listed)
		}

		// a new code, for the compromise it is
		fresh, freshKey := rotateUserStart5Native(t, ctx, laptop.s5NativeUr, "--compromise")
		defer clear(fresh)
		closing.plantRecoveryCode([]string{string(fresh)})
		if bytes.Equal(key, freshKey) {
			t.Fatal("the new code is the stolen one")
		}
		awaitUserStart5NativeWraps(t, ctx, network, freshKey)

		// the thief tries the old words again, on this device and on another
		tip := userStart5EntryTip(ctx, t, sequencer, network)
		if again := submitUserStart5RecoveryInput(ctx, t, capture, thief.app, words); again.Ok || again.Phase == sdk.SidecarRecoveryPhaseAnchored || again.Phase == sdk.SidecarRecoveryPhaseAdmitted {
			t.Errorf("the vetoed recovery answers %+v", again)
		}
		second := world.newApp(ctx, t)
		enrollUserSdkPhone(ctx, t, second)
		awaitUserRecoveryJoining(ctx, t, second.app.Core())
		if dead := submitUserStart5RecoveryInput(ctx, t, capture, second.app, words); dead.Ok || dead.Phase != "" || dead.Code != sdk.SidecarCodeRecoveryCodeNotCurrent {
			t.Errorf("the stolen words on another phone answer %+v", dead)
		}
		if !proto.Equal(tip, userStart5EntryTip(ctx, t, sequencer, network)) {
			t.Error("the stolen words changed the log after Dana replaced them")
		}

		// the new code works for the person who holds it
		replacement := world.newApp(ctx, t)
		enrollUserSdkPhone(ctx, t, replacement)
		awaitUserRecoveryJoining(ctx, t, replacement.app.Core())
		replacementId := replacement.app.Core().Identity().SidecarId
		cutUserStart(t, run, world.World, WorldBlockGkm)
		pending := submitUserStart5RecoveryInput(ctx, t, capture, replacement.app, fresh)
		deadline := requireUserStart5Pending(t, pending, memberId, clock.Now())
		if deadline.Before(stolenDeadline) {
			t.Fatal("the new recovery's window ends before the vetoed one's")
		}
		clock.advanceTo(deadline)
		if blocked := activateUserRecovery(ctx, t, networkId, stolen.StatementId); blocked.N != nil || blocked.RunAt != nil {
			t.Errorf("the vetoed recovery is still to be activated: %+v", blocked)
		}
		if active := activateUserRecovery(ctx, t, networkId, pending.StatementId); active.N == nil {
			t.Fatalf("the new code's recovery did not activate: %+v", active)
		}
		anchorUserStart5(ctx, t, capture, replacement.app, fresh)
		for _, stranger := range []*userSdkPhone{thief, second} {
			assertUserRecoveryHeld(t, stranger.app.Core())
			if standing, err := sequencer.Admitted(ctx, networkId, stranger.app.Core().Identity().SidecarId); err != nil || standing {
				t.Errorf("a thief's phone stands in Dana's network: %v", err)
			}
		}

		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		closing.Screens().Reads("recovered phone", "devices", func(ctx context.Context) (string, error) {
			return casePersonDevices(replacement.app)()
		})
		closing.Screens().Says("recovered phone", "devices", casePersonDeviceLine(replacementId.String(), sdk.SidecarDeviceLive, true),
			casePersonDeviceLine(laptop.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false))
		closing.Effects().Refused("admission to "+world.Network.Name, "the thief's phone")
		closing.leaveOut("the veto stores and sends nothing of Dana's that a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: world.Network, client: config,
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "desktop", laptop.Binding.SidecarId: "laptop", replacementId: "recovered phone",
			},
			statements: []string{
				"sidecar_admit by desktop", "recovery_bind by laptop", "authority_proposal by " + caseRecoverySigner, "recovery_veto by laptop",
				"recovery_rebind by laptop", "authority_proposal by " + caseRecoverySigner,
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// While Dana's new phone waits out its window, an api somebody took over shows it another history than the network's.
// The phone stops with its alarm, and stays stopped when the true log is back and the window has passed.
func TestE2eUserStart5ForkedLog(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.NetworkCount = 0
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.T3().Net().Capture()
		network := newUserRecoveryNetwork(ctx, t, world, "dana-forked-log")
		laptop := network.Owner()
		rotation := rotateUserRecoveryCode(ctx, t, laptop.Sidecar(), network.MemberId(), false)
		defer clear(rotation.Words)
		closing.plantRecoveryCode(rotation.Words)
		words := []byte(strings.Join(rotation.Words, " "))
		defer clear(words)
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		expectUserStart5Alarms(t, closing, "Dana's laptop, which lies in a drawer", 1, 1)
		if err := closing.Surprises().Expect("the phone was shown two histories of one network", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventHeadAlarm)+"\\b", 0, 1); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("the phone logs which entry of the other history it refused", sidecartest.CaseSurpriseError,
			regexp.QuoteMeta("[config]"+network.NetworkId.String())+" run refused at \\d+: a second A_n at a position this log holds$", 0, 2); err != nil {
			t.Fatal(err)
		}

		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		core := phone.app.Core()
		awaitUserRecoveryJoining(ctx, t, core)
		phoneId := core.Identity().SidecarId
		forks := make(chan struct{}, 1)
		subscription := phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventHeadAlarm) && event.HeadAlarm == string(sidecar.SidecarHeadAlarmFork) {
				closing.Screens().Showed("new phone", "alarm", event.HeadAlarm)
				select {
				case forks <- struct{}{}:
				default:
				}
			}
		}))
		defer subscription.Close()
		pending := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		deadline := requireUserStart5Pending(t, pending, network.MemberId(), clock.Now())
		filed := userStart5EntryTip(ctx, t, sequencer, network)

		fork := forkUserStart5Log(t, world, network, core, filed)
		select {
		case <-forks:
		case <-ctx.Done():
			t.Fatalf("the phone was served %d other histories and raised no alarm: %v", fork.end(), ctx.Err())
		}
		if served := fork.end(); served < 2 {
			t.Fatalf("the phone raised its alarm at %d other histories, and one alone is no fork", served)
		}
		held := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		if held.Ok || held.Phase == sdk.SidecarRecoveryPhaseAnchored {
			t.Errorf("the words on the stopped phone answer %+v", held)
		}

		// the true log again, and the window passes
		cutUserStart(t, run, world, WorldBlockGkm)
		clock.advanceTo(deadline)
		if active := activateUserRecovery(ctx, t, network.NetworkId, pending.StatementId); active.N == nil {
			t.Fatalf("the window ended and the recovery did not activate: %+v", active)
		}
		after := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		if after.Ok || after.Phase == sdk.SidecarRecoveryPhaseAnchored {
			t.Errorf("the phone went on with a log it saw forked: %+v", after)
		}
		if follower := core.ConfigFollower(); follower.Status().State == sidecar.SidecarConfigFollowerStanding {
			t.Errorf("the phone's configuration stands on a log it saw forked: %+v", follower.Status())
		}
		if replica := core.MemberReplica(); replica != nil && replica.Evs() != nil {
			t.Error("the phone opened the network's files on a log it saw forked")
		}
		statements := userStart5StatementsBy(ctx, t, sequencer, network, filed.GetVersion(), phoneId)
		if statements != 0 {
			t.Errorf("the stopped phone signed %d statements", statements)
		}

		closing.leaveOut("the phone stops before it stores anything a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.Screens().Says("new phone", "alarm", string(sidecar.SidecarHeadAlarmFork))
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", phoneId: "new phone"},
			statements:  []string{"recovery_bind by laptop", "authority_proposal by " + caseRecoverySigner},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Team acme, where two of Ana, Ben and Cleo decide. Ben and Cleo each lose their device and recover with their words:
// the words are one signature, and not before the window has passed. Ben has Ana's from the first day, and is admitted
// when it ends. Cleo has nobody's, and is admitted only once Ana signs too.
func TestE2eUserStart5Team(t *testing.T) {
	run := newUserVariantRun(t, "START-5", userVariantHosted)
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.NetworkCount = 0
			settings.T3 = sidecart3.DefaultT3WorldSettings()
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.T3().Net().Capture()
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "acme"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "make the team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		deviceNames := map[sidecar.Id]string{ana.Sidecar().Identity().SidecarId: "Ana's laptop"}

		type admin struct {
			name     string
			member   *WorldTeamMember
			words    []byte
			phone    *userSdkPhone
			pending  *sdk.SidecarRecoveryResult
			deadline time.Time
		}
		join := func(name string) *admin {
			t.Helper()
			person, err := world.NewPerson(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
			if err != nil {
				t.Fatalf("invite %s: %v", name, err)
			}
			member, err := team.Accept(ctx, person, invite)
			if err != nil {
				t.Fatalf("%s joins: %v", name, err)
			}
			if _, err := team.AdmitMember(ctx, ana, member); err != nil {
				t.Fatalf("admit %s: %v", name, err)
			}
			devices, err := team.AddMemberDevices(ctx, member, invite, 1)
			if err != nil {
				t.Fatalf("%s's laptop: %v", name, err)
			}
			deviceNames[devices[0].Sidecar().Identity().SidecarId] = name + "'s laptop"
			rotation := rotateUserRecoveryCode(ctx, t, devices[0].Sidecar(), member.MemberId, false)
			closing.plantRecoveryCode(rotation.Words)
			words := []byte(strings.Join(rotation.Words, " "))
			clear(rotation.Words)
			if err := team.Sync(ctx, rotation.Entry.GetVersion()); err != nil {
				t.Fatal(err)
			}
			return &admin{name: name, member: member, words: words}
		}
		ben, cleo := join("Ben"), join("Cleo")
		defer clear(ben.words)
		defer clear(cleo.words)
		if _, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Owners: [][]byte{team.Owner.MemberId.Bytes()}, Admins: [][]byte{ben.member.MemberId.Bytes(), cleo.member.MemberId.Bytes()},
		}); err != nil {
			t.Fatalf("make Ben and Cleo admins: %v", err)
		}
		if k, n := ana.Follower().Client().State().Threshold(); k != 2 || n != 3 {
			t.Fatalf("the team decides by %d of %d, want 2 of 3", k, n)
		}
		// Ana's laptop sees both recoveries activate, and Ben's new phone sees Cleo's
		expectUserStart5Alarms(t, closing, "a member's device", 0, 3)

		// both lose their laptops, and each starts a recovery on a new phone
		lost, phones := []string{}, []string{}
		for _, each := range []*admin{ben, cleo} {
			for _, device := range each.member.Devices() {
				lost = append(lost, regexp.QuoteMeta(device.Sidecar().Identity().ClientId.String()))
				team.Retire(device)
				device.Close()
			}
			each.phone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(each.member.Root, "Bearer "), sdk.SidecarComponentEvs)
			defer each.phone.close(t)
			awaitUserRecoveryJoining(ctx, t, each.phone.app.Core())
			deviceNames[each.phone.app.Core().Identity().SidecarId] = each.name + "'s new phone"
			each.pending = submitUserStart5RecoveryInput(ctx, t, capture, each.phone.app, each.words)
			each.deadline = requireUserStart5Pending(t, each.pending, each.member.MemberId, clock.Now())
			phones = append(phones, regexp.QuoteMeta(each.phone.app.Core().Identity().ClientId.String()))
		}
		if err := closing.Surprises().Expect("each new phone still calls the lost laptops, which nobody removed, as the case ends", sidecartest.CaseSurpriseError,
			`\[tls\](`+strings.Join(phones, "|")+`) client c=false (`+strings.Join(lost, "|")+`) completeHandshake failed: context canceled$`,
			0, len(phones)*len(lost)); err != nil {
			t.Fatal(err)
		}
		standing := func(each *admin) bool {
			t.Helper()
			admitted, err := sequencer.Admitted(ctx, team.NetworkId, each.phone.app.Core().Identity().SidecarId)
			if err != nil {
				t.Fatal(err)
			}
			return admitted
		}

		// Ana signs Ben's on the first day: hers alone admits nobody, and his does not count yet
		cosignUserStart5(ctx, t, world, team, ana, clock, ben.pending.StatementId)
		clock.advanceTo(ben.deadline.Add(-time.Minute))
		if early := activateUserRecovery(ctx, t, team.NetworkId, ben.pending.StatementId); early.N != nil || early.RunAt == nil || !early.RunAt.Equal(ben.deadline) || standing(ben) {
			t.Fatalf("Ben's words count before their window ended: %+v", early)
		}
		clock.advanceTo(cleo.deadline)
		alone := activateUserRecovery(ctx, t, team.NetworkId, cleo.pending.StatementId)
		if alone.N != nil || alone.RunAt == nil || standing(cleo) {
			t.Fatalf("Cleo's words alone admit her in a team of two signatures: %+v", alone)
		}
		if waiting := submitUserStart5RecoveryInput(ctx, t, capture, cleo.phone.app, cleo.words); waiting.Ok || waiting.Phase != sdk.SidecarRecoveryPhasePending {
			t.Errorf("Cleo's phone, one signature short, answers %+v", waiting)
		}
		assertUserRecoveryHeld(t, cleo.phone.app.Core())
		activateUserStart5(ctx, t, clock, team.NetworkId, ben.pending.StatementId)
		cutUserStart(t, run, world, WorldBlockGkm)
		anchorUserStart5(ctx, t, capture, ben.phone.app, ben.words)
		if !standing(ben) || standing(cleo) {
			t.Fatalf("after the window Ben stands %t and Cleo %t", standing(ben), standing(cleo))
		}

		// with Ana's signature Cleo's are two
		cosignUserStart5(ctx, t, world, team, ana, clock, cleo.pending.StatementId)
		activateUserStart5(ctx, t, clock, team.NetworkId, cleo.pending.StatementId)
		anchorUserStart5(ctx, t, capture, cleo.phone.app, cleo.words)
		if !standing(cleo) {
			t.Fatal("two signatures did not admit Cleo")
		}

		for _, each := range []*admin{ben, cleo} {
			device := each.name + "'s new phone"
			app := each.phone.app
			closing.Screens().Reads(device, "devices", func(ctx context.Context) (string, error) { return casePersonDevices(app)() })
			closing.Screens().Says(device, "devices", casePersonDeviceLine(app.Core().Identity().SidecarId.String(), sdk.SidecarDeviceLive, true))
		}
		closing.leaveOut("a recovery stores nothing of a member's that a balance pays for: TestE2eUserStart5 reads the ledger", sidecartest.CaseCheckMoney)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(), deviceNames: deviceNames,
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "recovery_bind by Ben's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "recovery_bind by Cleo's laptop",
				"admin_set by Ana's laptop", "authority_proposal by " + caseRecoverySigner, "authority_proposal by " + caseRecoverySigner,
				"authority_cosign by Ana's laptop", "authority_cosign by Ana's laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The window a filed recovery opened, as the app shows it, and its end.
func requireUserStart5Pending(t testing.TB, pending *sdk.SidecarRecoveryResult, memberId sidecar.Id, now time.Time) time.Time {
	t.Helper()
	deadline := time.UnixMilli(pending.ActivatesAfterMillis)
	if pending.Ok || pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Code != "" || !pending.Proposal || len(pending.StatementId) == 0 ||
		pending.MemberId == nil || pending.MemberId.String() != memberId.String() {
		t.Fatalf("the words filed no recovery: %+v", pending)
	}
	if deadline.Before(now.Add(userStart5Window-time.Minute)) || deadline.After(now.Add(userStart5Window+time.Minute)) {
		t.Fatalf("the recovery's window ends at %s, not %s after %s", deadline, userStart5Window, now)
	}
	return deadline
}

// Types the words on the admitted device until its check of the log ends, which waits for the network's keys.
func anchorUserStart5(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture, app *sdk.Sidecar, words []byte) *sdk.SidecarRecoveryResult {
	t.Helper()
	var anchored *sdk.SidecarRecoveryResult
	userRecoveryWait(ctx, t, "the recovered phone's check of the log", func() (bool, error) {
		anchored = submitUserStart5RecoveryInput(ctx, t, capture, app, words)
		if anchored.Phase == sdk.SidecarRecoveryPhaseStopped {
			t.Fatal("the phone stopped at the network's own genesis")
		}
		return anchored.Ok && anchored.Phase == sdk.SidecarRecoveryPhaseAnchored, nil
	})
	return anchored
}

// Runs api's activation worker until the proposal's tick lands: ticks of one network keep a minute between them.
func activateUserStart5(ctx context.Context, t testing.TB, clock *caseWorldClock, networkId server.Id, proposalId []byte) {
	t.Helper()
	limit := clock.Now().Add(time.Hour)
	for {
		active := activateUserRecovery(ctx, t, networkId, proposalId)
		if active.N != nil {
			return
		}
		if active.RunAt == nil || active.RunAt.After(limit) {
			t.Fatalf("the recovery does not activate: %+v", active)
		}
		clock.advanceTo(*active.RunAt)
	}
}

// Ana's signature on another admin's recovery. No surface gives an admin this yet: a recovery's card offers the veto
// alone (identity_approvals.go), so her device signs the statement the log takes.
func cosignUserStart5(ctx context.Context, t testing.TB, world *World, team *WorldTeam, signer *sidecart3.T3Device, clock *caseWorldClock, proposalId []byte) {
	t.Helper()
	// the statement's life counts on the log's clock, which runs ahead of the device's
	life := clock.Now().Sub(time.Now()) + time.Hour
	signed, err := controlPlaneSignStatement(team.T3Network, signer, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{ProposalId: proposalId}, life)
	if err != nil {
		t.Fatal(err)
	}
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/config/delta", signer.Bearer(), &controller.NetworkConfigDeltaArgs{Signed: signed})
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s's signature on the recovery: HTTP %d %s %v", signer.Name, status, answer, err)
	}
	if err := signer.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
}

// What the devices that live through a recovery warn of: each of the member's own once of a device under their name that
// none of theirs signed (§5.6), and each of any member's once that it activated too soon, because the 72 hours pass on
// api's clock alone.
func expectUserStart5Alarms(t testing.TB, closing *caseClose, device string, admissionCount int, unseenCount int) {
	t.Helper()
	for _, alarm := range []struct {
		kind   sidecar.SidecarEventKind
		count  int
		reason string
	}{
		{kind: sidecar.SidecarEventAdmissionAlarm, count: admissionCount, reason: device + " warns of a device that none of the member's own signed (§5.6)"},
		{kind: sidecar.SidecarEventRecoveryUnseen, count: unseenCount, reason: device + "'s own clock has not run the 72 hours that passed on api's"},
	} {
		if alarm.count == 0 {
			continue
		}
		if err := closing.Surprises().Expect(alarm.reason, sidecartest.CaseSurpriseAlarm, "^"+string(alarm.kind)+"\\b", alarm.count, alarm.count); err != nil {
			t.Fatal(err)
		}
	}
}

// A recovery as `ur approve` lists it.
type userStart5Listed struct {
	approvalId string
	line       string
}

// A line of `ur approve`'s list: the item's id, its kind and whose, and the answers the device may give.
var userStart5ListedLine = regexp.MustCompile(`(?m)^([0-9a-f-]{36})  (\w+) of sidecar ([0-9a-f-]{36})  (\S+)\r?$`)

// Waits until the device's `ur approve` lists the recovery that admits sidecarId, which only a veto answers.
func awaitUserStart5Window(ctx context.Context, t testing.TB, native *userVariantNative, sidecarId sidecar.Id) *userStart5Listed {
	t.Helper()
	var listed *userStart5Listed
	var screen string
	userRecoveryWait(ctx, t, "the recovery on the laptop's list", func() (bool, error) {
		var err error
		if screen, err = native.run(ctx, "approve"); err != nil {
			return false, err
		}
		for _, line := range userStart5ListedLine.FindAllStringSubmatch(screen, -1) {
			if line[2] == sidecar.SidecarApprovalRecoveryWindow && line[3] == sidecarId.String() {
				listed = &userStart5Listed{approvalId: line[1], line: line[0]}
				if answers := strings.Split(line[4], "|"); !slices.Contains(answers, sidecar.SidecarDecisionDeny) {
					t.Fatalf("the laptop cannot veto the recovery: %q", line[0])
				}
			}
		}
		return listed != nil, nil
	})
	return listed
}

// One delivered message as the app opens it.
func readUserStart5Message(t testing.TB, app *sdk.Sidecar, messageId string) *sidecar.MailInboxRead {
	t.Helper()
	answer, err := app.GetMail().Inbox().Read(messageId)
	decoded := &struct {
		Ok   bool                   `json:"ok"`
		Code string                 `json:"code"`
		Read *sidecar.MailInboxRead `json:"read"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), decoded) != nil || !decoded.Ok || decoded.Read == nil {
		t.Fatalf("the phone did not open the message: %s %v", decoded.Code, err)
	}
	return decoded.Read
}

// The statements signer filed after the log's position after.
func userStart5StatementsBy(ctx context.Context, t testing.TB, sequencer *model.ConfigLogSequencer, network *WorldNetwork, after uint64, signer sidecar.Id) int {
	t.Helper()
	count := 0
	for {
		page, err := sequencer.Read(ctx, network.NetworkId, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, wire := range page.Entries {
			entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
			if err := proto.Unmarshal(wire, entry); err != nil {
				t.Fatal(err)
			}
			if entry.GetKind() != bridge.AuthEntryKindStatement {
				continue
			}
			if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(signed.GetSignerId(), signer.Bytes()) {
				count += 1
			}
		}
		if !page.More || page.Tip.GetVersion() <= after {
			return count
		}
		after = page.Tip.GetVersion()
	}
}

// An api that shows one device another history: right after what the device holds it serves an entry the network never
// had, and another one at each read, until end.
type userStart5Fork struct {
	world *World

	stateLock sync.Mutex
	served    int
}

func (self *userStart5Fork) end() int {
	self.world.T3().Api().SetApiHook(nil)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.served
}

// Serves core the fork after tip. Each entry repeats the last statement of the log, so every signature on it is true and
// only its place is not, and carries a time of its own, which makes each read another history.
func forkUserStart5Log(t testing.TB, world *World, network *WorldNetwork, core *sidecar.Sidecar, tip *bridge.AuthPin) *userStart5Fork {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	page, err := sequencer.Read(t.Context(), network.NetworkId, tip.GetVersion()-1)
	if err != nil || len(page.Entries) == 0 {
		t.Fatalf("read the log's last entry: %v", err)
	}
	last := &bridge.AuthEntry{}
	if err := proto.Unmarshal(page.Entries[len(page.Entries)-1], last); err != nil {
		t.Fatal(err)
	}
	clientId := server.Id(core.Identity().ClientId)
	fork := &userStart5Fork{world: world}
	world.T3().Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if err != nil || request.Method != http.MethodGet || request.URL.Path != "/network/config/projection" || response.StatusCode != http.StatusOK {
			return response, err
		}
		bearer, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if claims, err := session.ParseByJwt(request.Context(), bearer); err != nil || claims.ClientId == nil || *claims.ClientId != clientId {
			return response, nil
		}
		answer, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		read := &controller.NetworkConfigProjectionResult{}
		if err := json.Unmarshal(answer, read); err != nil {
			return nil, err
		}
		if !read.More {
			fork.stateLock.Lock()
			defer fork.stateLock.Unlock()
			fork.served += 1
			entry := &bridge.AuthEntry{
				NetworkId: last.GetNetworkId(), N: tip.GetVersion() + 1, PrevChain: tip.GetChain(), Kind: last.GetKind(),
				TimeMs: last.GetTimeMs() + int64(fork.served), Body: last.GetBody(),
			}
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(entry)
			if err != nil {
				return nil, err
			}
			chain, err := bridge.AuthChainDigest(entry.N, entry.PrevChain, entry.Kind, entry.TimeMs, entry.Body)
			if err != nil {
				return nil, err
			}
			read.Entries = append(read.Entries, encoded)
			read.Tip = &controller.NetworkConfigPinResult{N: entry.N, Chain: chain[:]}
			if answer, err = json.Marshal(read); err != nil {
				return nil, err
			}
		}
		response.Body = io.NopCloser(bytes.NewReader(answer))
		response.ContentLength = int64(len(answer))
		response.Header.Del("Content-Length")
		return response, nil
	})
	return fork
}

// Dana takes a device away from her phone's list as lost: the preview names it, her yes signs the removal, and the list
// then shows it as revoked.
func revokeUserStart5(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) {
	t.Helper()
	approvals := app.GetApprovals()
	device := userStart2Device(app, sidecarId)
	if device == nil {
		t.Fatal("the phone does not list the device it removes")
	}
	callback, plans := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(device.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	var plan *sdk.SidecarRevokePlan
	select {
	case result := <-plans:
		if plan = result.Result; result.Error != nil || plan == nil || plan.Code != "" || plan.SidecarId == nil || plan.SidecarId.String() != sidecarId.String() {
			t.Fatalf("preview the removal on the phone: %v %+v", result.Error, plan)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	userVariantResult(ctx, t, "remove the device", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
	if err := s5Wait(ctx, func() error {
		if standing := userStart2Device(app, sidecarId); standing != nil {
			return fmt.Errorf("the phone still lists it as %s", standing.State)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
