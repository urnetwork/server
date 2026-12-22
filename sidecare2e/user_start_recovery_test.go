//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Hosted recovery from a fresh profile, and the consented device's veto of a recovery.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

const userRecoveryCliEnv = "UR_START5_CLI"

// The original device goes away. The replacement waits out the complete hosted
// window and reads both the old vault note and the file from its own profile.
func TestE2eUserHostedRecoversLostDevice(t *testing.T) {
	binary := requireUserRecoveryCli(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network := newUserRecoveryNetwork(ctx, t, world, "dana-lost")
		laptop := network.Owner()
		oldSidecarId := laptop.Sidecar().Identity().SidecarId
		data := seedUserRecoveryData(ctx, t, network)
		rotation := rotateUserRecoveryCode(ctx, t, laptop.Sidecar(), network.MemberId(), false)
		defer clear(rotation.Words)
		laptop.Close()

		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		fresh := phone.app.Core()
		if fresh.Identity().SidecarId == oldSidecarId {
			t.Fatal("the replacement has the lost device's identity")
		}
		awaitUserRecoveryJoining(ctx, t, fresh)
		assertUserRecoveryHeld(t, fresh)
		cli := newUserRecoveryCli(ctx, t, binary, fresh)
		defer cli.close(t)

		before, err := model.ConfigTip(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		// All twelve words are in the word list. The last word breaks the checksum.
		mistyped := strings.Fields("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon")
		denied := cli.enter(ctx, t, mistyped)
		if !errors.Is(denied.err, sidecar.ErrRecoveryCodeChecksum) || denied.recovery != nil || denied.exit == nil {
			t.Fatal("the terminal did not refuse a word-list checksum error")
		}
		if after, err := model.ConfigTip(ctx, network.NetworkId); err != nil || !proto.Equal(before, after) {
			t.Fatalf("a checksum error changed the authorization log: %v", err)
		}
		pending := cli.enter(ctx, t, rotation.Words)
		window := checkUserRecoveryWindow(t, pending, network.MemberId(), clock.Now())
		assertUserRecoveryHeld(t, fresh)
		clock.advanceTo(window.ActivatesAfter.Add(-time.Minute))
		early := activateUserRecovery(ctx, t, network.NetworkId, window.StatementId)
		if early.N != nil || early.RunAt == nil || !early.RunAt.Equal(window.ActivatesAfter) {
			t.Fatalf("activation before the window's end: %+v", early)
		}
		assertUserRecoveryHeld(t, fresh)
		clock.advanceTo(window.ActivatesAfter)
		if activation := activateUserRecovery(ctx, t, network.NetworkId, window.StatementId); activation.N == nil {
			t.Fatalf("the elapsed window did not activate: %+v", activation)
		}
		// An admission alone does not give the replacement the config or a file client.
		assertUserRecoveryHeld(t, fresh)
		var recovered *sidecar.SidecarRecovery
		userRecoveryWait(ctx, t, "anchored recovery after the second entry of the code", func() (bool, error) {
			answer := cli.enter(ctx, t, rotation.Words)
			if answer.err != nil || answer.exit != nil {
				return false, errors.Join(answer.err, answer.exit)
			}
			recovered = answer.recovery
			return recovered != nil && recovered.Phase == sidecar.SidecarRecoveryAnchored && recovered.OfferRotate, nil
		})
		if !bytes.Equal(recovered.StatementId, window.StatementId) || !fresh.Admitted() || fresh.RecoveryAwaitingAnchor() {
			t.Fatal("recovery did not finish the same proposal on the replacement device")
		}
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		projection, err := sequencer.Read(ctx, network.NetworkId, 0)
		if err != nil || len(projection.SignedGenesis) == 0 {
			t.Fatalf("read the original signed genesis: %v", err)
		}
		genesis := bridge.GenesisChain(projection.SignedGenesis)
		if anchor, err := fresh.Anchor(); err != nil || anchor == nil || !bytes.Equal(anchor.GenesisSha256, genesis[:]) {
			t.Fatalf("the recovered phone is not anchored at Dana's signed genesis: %v", err)
		}
		assertUserRecoveryData(ctx, t, phone.app, data)
		plan, err := fresh.PreviewDeviceRevoke(ctx, oldSidecarId, "lost", time.Time{}, 0)
		if err != nil {
			t.Fatalf("preview removal of the lost laptop: %v", err)
		}
		revoked, err := fresh.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil)
		if err != nil || revoked == nil || revoked.Entry == nil {
			t.Fatalf("revoke the lost laptop from the recovered phone: %v", err)
		}
		client := fresh.ConfigFollower().Client()
		state, err := client.WaitFor(ctx, revoked.Entry.GetVersion())
		if err != nil || state.Sidecar(oldSidecarId) == nil || state.Sidecar(oldSidecarId).Row.GetRevokedAt() == 0 {
			t.Fatalf("the signed device list does not mark the lost laptop revoked: %v", err)
		}
	})
}

// A real SDK approval vetoes the challenger's hosted recovery. Compromise
// rotation retires the old words before a fresh candidate can use the new ones.
func TestE2eUserHostedVetoesRecovery(t *testing.T) {
	binary := requireUserRecoveryCli(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network := newUserRecoveryNetwork(ctx, t, world, "dana-veto")
		laptop := network.Owner()
		owner := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer owner.close(t)
		userFindAdmitPhone(ctx, t, laptop, owner.app)
		rotation := rotateUserRecoveryCode(ctx, t, laptop.Sidecar(), network.MemberId(), false)
		defer clear(rotation.Words)

		challenger := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer challenger.close(t)
		awaitUserRecoveryJoining(ctx, t, challenger.app.Core())
		challengerCli := newUserRecoveryCli(ctx, t, binary, challenger.app.Core())
		defer challengerCli.close(t)
		challengerId := challenger.app.GetSidecarId().String()
		events := make(chan struct{}, 1)
		subscription := owner.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventRecoveryWindow) && event.SidecarId != nil && event.SidecarId.String() == challengerId {
				select {
				case events <- struct{}{}:
				default:
				}
			}
		}))
		defer subscription.Close()
		window := checkUserRecoveryWindow(t, challengerCli.enter(ctx, t, rotation.Words), network.MemberId(), clock.Now())
		ownerConfig := owner.app.Core().ConfigFollower().Client()
		if err := ownerConfig.CatchUp(ctx); err != nil {
			t.Fatalf("follow the challenger's signed recovery proposal: %v", err)
		}
		select {
		case <-events:
		case <-ctx.Done():
			t.Fatalf("the SDK did not raise the recovery window event: %v", ctx.Err())
		}
		approvals := owner.app.GetApprovals()
		pending := approvals.GetPending()
		var veto *sdk.SidecarApprovalItem
		if pending != nil {
			for i := range pending.Len() {
				item := pending.Get(i)
				if item.Kind == sdk.SidecarApprovalKindRecoveryWindow && bytes.Equal(item.ProposalId, window.StatementId) {
					veto = item
					break
				}
			}
		}
		if veto == nil || veto.ApprovalId == nil || veto.SidecarId == nil || veto.SidecarId.String() != challengerId ||
			veto.Decisions == nil || !veto.Decisions.Contains(sdk.SidecarDecisionDeny) {
			t.Fatal("the owner did not see the veto for the challenger's exact proposal")
		}
		s12SdkResult(ctx, t, "veto the challenger's recovery", func(callback sdk.SidecarResultCallback) {
			approvals.Decide(veto.ApprovalId, sdk.SidecarDecisionDeny, callback)
		})
		if err := ownerConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if row, ok := ownerConfig.State().RecoveryWindow(window.StatementId); !ok || row.ClosedAt == 0 {
			t.Fatal("the veto did not close the window in the signed log")
		}
		newCode := rotateUserRecoveryCode(ctx, t, laptop.Sidecar(), network.MemberId(), true)
		defer clear(newCode.Words)
		if !newCode.Compromise || !bytes.Equal(newCode.PreviousKeySha256, rotation.KeySha256) || bytes.Equal(newCode.KeySha256, rotation.KeySha256) {
			t.Fatal("the compromise rotation did not replace the exposed binding")
		}
		replacement := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer replacement.close(t)
		awaitUserRecoveryJoining(ctx, t, replacement.app.Core())
		replacementCli := newUserRecoveryCli(ctx, t, binary, replacement.app.Core())
		defer replacementCli.close(t)
		before, err := model.ConfigTip(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		retired := replacementCli.enter(ctx, t, rotation.Words)
		if !errors.Is(retired.err, sidecar.ErrSidecarRecoveryUnbound) || retired.recovery != nil || retired.exit == nil {
			t.Fatal("a fresh profile could use the retired recovery words")
		}
		if after, err := model.ConfigTip(ctx, network.NetworkId); err != nil || !proto.Equal(before, after) {
			t.Fatalf("the retired code changed the authorization log: %v", err)
		}
		freshWindow := checkUserRecoveryWindow(t, replacementCli.enter(ctx, t, newCode.Words), network.MemberId(), clock.Now())
		if bytes.Equal(freshWindow.StatementId, window.StatementId) {
			t.Fatal("the replacement reused the vetoed proposal")
		}
		clock.advanceTo(freshWindow.ActivatesAfter.Add(time.Second))
		if blocked := activateUserRecovery(ctx, t, network.NetworkId, window.StatementId); blocked.N != nil || blocked.RunAt != nil {
			t.Fatalf("the worker would still activate the vetoed proposal: %+v", blocked)
		}
		assertUserRecoveryHeld(t, challenger.app.Core())
		if active := activateUserRecovery(ctx, t, network.NetworkId, freshWindow.StatementId); active.N == nil {
			t.Fatalf("the new code's proposal did not activate: %+v", active)
		}
		userRecoveryWait(ctx, t, "anchored replacement after compromise rotation", func() (bool, error) {
			answer := replacementCli.enter(ctx, t, newCode.Words)
			return answer.recovery != nil && answer.recovery.Phase == sidecar.SidecarRecoveryAnchored && answer.recovery.OfferRotate,
				errors.Join(answer.err, answer.exit)
		})
		assertUserRecoveryHeld(t, challenger.app.Core())
	})
}

// A message delivered before both of the original devices went away remains
// readable in the same member mailbox after hosted recovery.
func TestE2eUserHostedRecoversMailbox(t *testing.T) {
	binary := requireUserRecoveryCli(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		const subject = "Dana's message before the devices were lost"
		const body = "The receipt Dana kept in the mailbox."
		mailbox := openUserMailInbox(ctx, t, world, "dana-mail-recovery", subject, body)
		network := mailbox.Network
		entry := awaitMailAppPage(t, ctx, mailbox.Mail, DefaultWorldMailSettings(), sidecar.MailFolderInbox, subject, false, false)
		messageId, err := sidecar.IdFromBytes(entry.Entry.GetId())
		if err != nil {
			t.Fatal(err)
		}
		readArgs := &sidecar.MailReadArgs{Id: messageId, Month: sidecar.MailYearMonthOf(entry.Entry.GetTime())}
		rotation := rotateUserRecoveryCode(ctx, t, network.Owner().Sidecar(), network.MemberId(), false)
		defer clear(rotation.Words)
		for _, device := range network.Clients {
			device.Close()
		}

		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		core := phone.app.Core()
		awaitUserRecoveryJoining(ctx, t, core)
		assertUserRecoveryHeld(t, core)
		cli := newUserRecoveryCli(ctx, t, binary, core)
		defer cli.close(t)
		window := checkUserRecoveryWindow(t, cli.enter(ctx, t, rotation.Words), network.MemberId(), clock.Now())
		clock.advanceTo(window.ActivatesAfter)
		if active := activateUserRecovery(ctx, t, network.NetworkId, window.StatementId); active.N == nil {
			t.Fatalf("activate recovery of the device that reads the mailbox: %+v", active)
		}
		userRecoveryWait(ctx, t, "anchor before opening the recovered mailbox", func() (bool, error) {
			answer := cli.enter(ctx, t, rotation.Words)
			return answer.recovery != nil && answer.recovery.Phase == sidecar.SidecarRecoveryAnchored && answer.recovery.OfferRotate,
				errors.Join(answer.err, answer.exit)
		})
		userRecoveryWait(ctx, t, "read the same delivered message in the recovered mailbox", func() (bool, error) {
			mail, err := core.Mail()
			if err != nil {
				return false, err
			}
			message, err := mail.Read(ctx, readArgs)
			if err != nil {
				return false, err
			}
			return message.RepoId == mailbox.MailboxId && message.Entry.GetSubject() == subject &&
				strings.TrimSpace(message.Text) == body && message.Trust == sidecar.MailTrustUntrusted, nil
		})
	})
}

// The production CLI process must be supplied by the isolated runner.
func requireUserRecoveryCli(t *testing.T) string {
	t.Helper()
	requireUserSdkFixture(t)
	binary := os.Getenv(userRecoveryCliEnv)
	if binary == "" {
		t.Skip("requires a local ur binary via " + userRecoveryCliEnv)
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("the local ur binary path must be absolute")
	}
	return binary
}

// The sequencer and activation worker share a calendar that can advance without
// expiring the platform's TLS certificates or service tokens.
type userRecoveryClock struct {
	sidecar.RealClock
	offset atomic.Int64
}

// The shifted calendar still follows real elapsed time between advances.
func (self *userRecoveryClock) Now() time.Time {
	return time.Now().Add(time.Duration(self.offset.Load()))
}

// Moves the calendar to the test's next recovery deadline.
func (self *userRecoveryClock) advanceTo(at time.Time) {
	self.offset.Store(int64(time.Until(at)))
}

// The hosted sequencer comes from the normal constructor over the world's first
// cluster and real write budget, with the test calendar on its private host copy.
func newUserRecoveryWorld(t testing.TB, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace, *userRecoveryClock) {
	t.Helper()
	world, space := newUserSdkWorld(t, configure...)
	return world, space, installUserRecoveryClock(t, world)
}

// Puts api's log of world on a calendar the test moves.
func installUserRecoveryClock(t testing.TB, world *World) *userRecoveryClock {
	t.Helper()
	clock := &userRecoveryClock{}
	host := *world.T3().Host()
	host.Clock = clock
	if budget := world.T3().ApiWriteBudget(); budget != nil {
		host.Budget = budget
	}
	cluster, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	settings := model.NewApiConfigLogSettings()
	sequencer := controller.NewHostedConfigLogSequencer(&host, cluster, settings)
	model.SetConfigLogSequencer(sequencer)
	world.T3().OnClose(model.InstallWorkerConfigLogSequencer(sequencer))
	return clock
}

// Enrolls Dana's only initial sidecar in this test network.
func newUserRecoveryNetwork(ctx context.Context, t testing.TB, world *World, name string) *WorldNetwork {
	t.Helper()
	network, err := world.AddNetwork(ctx, name, 1, nil)
	if err != nil {
		world.FailProgress(t, "open Dana's hosted network", err, nil)
	}
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("enable the hosted recovery fixture: %v", err)
	}
	return network
}

// Uses the production core's confirmed rotation until the SDK exposes it.
func rotateUserRecoveryCode(ctx context.Context, t testing.TB, core *sidecar.Sidecar, memberId sidecar.Id, compromise bool) *sidecar.RecoveryRotation {
	t.Helper()
	rotation, err := core.RotateRecovery(ctx, compromise, sidecar.SidecarActConfirmed, nil)
	if err != nil || rotation == nil || rotation.Entry == nil || len(rotation.Words) != 12 {
		t.Fatalf("bind the recovery code: %v", err)
	}
	state, err := core.ConfigFollower().Client().WaitFor(ctx, rotation.Entry.GetVersion())
	if err != nil {
		t.Fatalf("read the recovery binding on the signing device: %v", err)
	}
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepoId, Role: sidecar.GkmScopeRoleRead}})
	userRecoveryWait(ctx, t, "hosted coverage for the code's recovery wraps", func() (bool, error) {
		err := gkm.CheckRecoveryCoverage(ctx, memberId, rotation.KeySha256)
		return err == nil, err
	})
	return rotation
}

// Only the rows-only config pass should be ready on an unadmitted candidate.
func awaitUserRecoveryJoining(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	userRecoveryWait(ctx, t, "the replacement's joining follower", func() (bool, error) {
		follower := core.ConfigFollower()
		if follower == nil || core.MemberReplica() == nil {
			return false, nil
		}
		status := follower.Status()
		return status.State == sidecar.SidecarConfigFollowerCatchingUp && strings.Contains(status.Reason, "joining: the log applied rows-only"), nil
	})
}

// Checks the read and signing surfaces before the candidate proves its anchor.
func assertUserRecoveryHeld(t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	replica := core.MemberReplica()
	if core.Admitted() || replica == nil || replica.Evs() != nil {
		t.Fatal("the candidate already has standing or file access")
	}
}

// The exact signed proposal must request the complete 72-hour window.
func checkUserRecoveryWindow(t testing.TB, result userRecoveryCliResult, memberId sidecar.Id, now time.Time) *sidecar.SidecarRecovery {
	t.Helper()
	r := result.recovery
	if result.err != nil || result.exit != nil || r == nil || r.Phase != sidecar.SidecarRecoveryPending || r.MemberId != memberId ||
		!r.Proposal || len(r.StatementId) != 32 || r.ActivatesAfter.Before(now.Add(72*time.Hour-time.Minute)) ||
		r.ActivatesAfter.After(now.Add(72*time.Hour+time.Minute)) || !result.filed {
		t.Fatalf("the terminal did not file a 72-hour recovery window: phase %v, %v", r, errors.Join(result.err, result.exit))
	}
	return r
}

// Runs the actual worker task against the signed recovery row.
func activateUserRecovery(ctx context.Context, t testing.TB, networkId server.Id, proposalId []byte) *model.AppendConfigLogActivationResult {
	t.Helper()
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	result, err := model.AppendConfigLogActivationTask(&model.AppendConfigLogActivationArgs{NetworkId: networkId, ProposalId: proposalId}, owner)
	if err != nil || result == nil || result.PublishAtIssuer {
		t.Fatalf("run the hosted recovery activation task: %v", err)
	}
	return result
}

// Waits for actual stores or a background follower, with a bound at each step.
func userRecoveryWait(ctx context.Context, t testing.TB, phase string, check func() (bool, error)) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	interval := time.NewTicker(150 * time.Millisecond)
	defer interval.Stop()
	for {
		ok, err := check()
		if ok {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("waiting for %s: %v", phase, errors.Join(wait.Err(), err))
		case <-interval.C:
		}
	}
}

// Known encrypted data to read after activating a device with no old keychain.
type userRecoveryData struct {
	repoId  sidecar.Id
	vaultId sidecar.Id
	noteId  sidecar.Id
}

const userRecoveryPath = "household.txt"
const userRecoveryFile = "Dana's file before the laptop was lost"
const userRecoveryNote = "Dana's signed vault note before losing the laptop"

// The donor commits both values before it goes offline.
func seedUserRecoveryData(ctx context.Context, t testing.TB, network *WorldNetwork) userRecoveryData {
	t.Helper()
	owner := network.Owner()
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: userRecoveryPath, Content: strings.NewReader(userRecoveryFile), Size: int64(len(userRecoveryFile))}); err != nil {
		t.Fatalf("write Dana's original file: %v", err)
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	record, err := owner.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(owner.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	refs, err := record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceObserved, NoSession: true,
		Body: &protocol.CoordinationBody{Text: userRecoveryNote}})
	if err != nil || len(refs) != 1 || refs[0].LogId != vaultId {
		t.Fatalf("write Dana's original vault note: %v", err)
	}
	if err := record.Land(ctx, refs); err != nil {
		t.Fatal(err)
	}
	return userRecoveryData{repoId: repoId, vaultId: vaultId, noteId: refs[0].EntryId}
}

// Reads the old data using the replacement's SDK client and verified vault reader.
func assertUserRecoveryData(ctx context.Context, t testing.TB, phone *sdk.Sidecar, data userRecoveryData) {
	t.Helper()
	repoId, err := sdk.ParseId(data.repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	callback, read := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
	phone.GetEvs().ReadHead(repoId, userRecoveryPath, callback)
	select {
	case result := <-read:
		if result.Error != nil || result.Result == nil || !result.Result.Ok || !bytes.Equal(result.Result.Data, []byte(userRecoveryFile)) {
			t.Fatalf("the recovered phone could not read Dana's original file: %v", result.Error)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	record, err := phone.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, data.vaultId); err != nil {
		t.Fatalf("sync the old signed vault on the recovered phone: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(data.vaultId, 0, sidecar.RecordKindNote)
	for _, entry := range entries {
		if entry.EntryId == data.noteId && entry.State == sidecar.RecordEntryLive && len(entry.SignedBytes) > 0 {
			var note protocol.CoordinationBody
			if err := proto.Unmarshal(entry.Body, &note); err == nil && note.Text == userRecoveryNote {
				return
			}
		}
	}
	t.Fatal("the recovered phone did not open the donor's signed note")
}

// A local control adapter lets the stock terminal command address the enrolled
// SDK profile. All recovery decisions and keys remain in that profile's core.
type userRecoveryCli struct {
	binary  string
	dir     string
	daemon  *sidecar.Daemon
	done    <-chan error
	results <-chan userRecoveryCliResult
}

// Combines the real terminal command's exit with the profile's recovery state.
type userRecoveryCliResult struct {
	recovery *sidecar.SidecarRecovery
	err      error
	exit     error
	filed    bool
}

// Registers only the two CLI calls this app-host adapter needs.
func newUserRecoveryCli(ctx context.Context, t testing.TB, binary string, core *sidecar.Sidecar) *userRecoveryCli {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-r-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: "recovery", Home: directory, StateDirectory: directory,
		Version: sidecar.Version, SocketPath: filepath.Join(directory, "ur", "recovery.sock"), Local: settings.LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan userRecoveryCliResult, 1)
	for _, method := range []*sidecar.DaemonMethod{
		{Name: "status", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			return map[string]string{"state": string(core.Status().State)}, nil
		}},
		{Name: "recovery.recover", Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Words []byte `json:"words"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			defer clear(request.Words)
			code, err := sidecar.ParseRecoveryCode(string(request.Words))
			if err != nil {
				results <- userRecoveryCliResult{err: err}
				return nil, err
			}
			recovery, err := core.RecoverWithCode(ctx, code, sidecar.SidecarActConfirmed)
			results <- userRecoveryCliResult{recovery: recovery, err: err}
			if recovery == nil {
				return nil, err
			}
			answer := map[string]any{"phase": recovery.Phase, "statement_id": recovery.StatementId,
				"proposal": recovery.Proposal, "waiting": recovery.Waiting, "offer_rotate": recovery.OfferRotate}
			if !recovery.ActivatesAfter.IsZero() {
				answer["activates_after_ms"] = recovery.ActivatesAfter.UnixMilli()
			}
			if err != nil {
				answer["error"] = err.Error()
			}
			return answer, nil
		}},
	} {
		if err := daemon.RegisterMethod(method); err != nil {
			daemon.Close()
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	return &userRecoveryCli{binary: binary, dir: directory, daemon: daemon, done: done, results: results}
}

// Stops the adapter before the profile or hosted world closes.
func (self *userRecoveryCli) close(t testing.TB) {
	t.Helper()
	self.daemon.Close()
	if err := <-self.done; err != nil {
		t.Errorf("close the recovery control listener: %v", err)
	}
}

// The words travel through /dev/tty with echo off. Stdin carries unrelated
// bytes and the process gets a fixed argument list and an isolated environment.
func (self *userRecoveryCli) enter(ctx context.Context, t testing.TB, words []string) userRecoveryCliResult {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	master, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer terminal.Close()
	command := exec.CommandContext(step, self.binary, "login", "--recover")
	command.Dir = self.dir
	command.Env = []string{"HOME=" + self.dir, "XDG_RUNTIME_DIR=" + self.dir, "XDG_CONFIG_HOME=" + self.dir, "XDG_STATE_HOME=" + self.dir, "UR_INSTANCE=recovery", "TERM=dumb"}
	command.Stdin = strings.NewReader("stdin does not contain recovery words\n")
	command.Stdout, command.Stderr = terminal, terminal
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	terminal.Close()
	defer func() {
		command.Process.Kill()
		command.Wait()
	}()
	phrase := []byte(strings.Join(words, " "))
	defer clear(phrase)
	var output bytes.Buffer
	var entered, rotateAnswered bool
	buffer := make([]byte, 4096)
	for {
		n, readErr := master.Read(buffer)
		output.Write(buffer[:n])
		if !entered && bytes.Contains(output.Bytes(), []byte("recovery code (12 words):")) {
			userRecoveryWait(step, t, "terminal echo to turn off", func() (bool, error) {
				mode, err := unix.IoctlGetTermios(int(master.Fd()), unix.TCGETS)
				return err == nil && mode.Lflag&unix.ECHO == 0, err
			})
			line := append(bytes.Clone(phrase), '\n')
			_, err := master.Write(line)
			clear(line)
			if err != nil {
				t.Fatal(err)
			}
			entered = true
		}
		if !rotateAnswered && bytes.Contains(output.Bytes(), []byte("set a new recovery code now?")) {
			if _, err := master.WriteString("n\n"); err != nil {
				t.Fatal(err)
			}
			rotateAnswered = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatal(readErr)
			}
			break
		}
	}
	exit := command.Wait()
	if !entered || bytes.Contains(output.Bytes(), phrase) {
		t.Fatalf("the CLI did not read a private terminal entry (entered=%t): %v", entered, exit)
	}
	select {
	case result := <-self.results:
		result.exit = exit
		result.filed = bytes.Contains(output.Bytes(), []byte("recovery filed as proposal"))
		return result
	default:
		return userRecoveryCliResult{err: errors.New("the terminal command did not reach the profile's recovery method"), exit: exit}
	}
}
