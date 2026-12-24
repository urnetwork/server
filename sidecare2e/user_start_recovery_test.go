//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the hosted recovery cases share: the network, its data and the worker that activates a recovery.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// The log of openUserMailInbox's network: its second device, then the zone's and the mailbox's repos.
var userRecoveryMailStatements = []string{"sidecar_admit by laptop", "repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop"}

// The code the person wrote down, which no server may learn. They type it with no echo, so no device shows it.
func (self *caseClose) plantRecoveryCode(words []string) {
	const kind = "recovery code"
	self.settings.Privacy.UnshownKindReasons[kind] = "the person types it from paper, and the terminal does not echo it"
	self.Plant(self.currentCapture(), kind, strings.Join(words, " "))
}

// Holds the inbox openMail reads to one message of each of subjects.
func (self *caseClose) inboxMessages(openMail func() (*sidecar.MailClient, error), subjects ...string) {
	for _, subject := range subjects {
		self.Effects().Did("inbox message", subject)
	}
	self.Effects().Read("inbox message", func(ctx context.Context) ([]string, error) {
		mail, err := openMail()
		if err != nil {
			return nil, err
		}
		page, err := mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 2 * len(subjects)})
		if err != nil {
			return nil, err
		}
		if page.Next != nil || page.Unreadable != 0 {
			return nil, fmt.Errorf("the inbox holds more than the case sent, or %d it cannot read", page.Unreadable)
		}
		keys := []string{}
		for _, entry := range page.Entries {
			keys = append(keys, entry.Entry.GetSubject())
		}
		return keys, nil
	})
}

// The hosted sequencer comes from the normal constructor over the world's first
// cluster and real write budget, on the world's shared clock.
func newUserRecoveryWorld(t testing.TB, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace, *caseWorldClock) {
	t.Helper()
	world, space := newUserSdkWorld(t, configure...)
	return world, space, installUserRecoveryClock(t, world)
}

// Puts api's log of world on its shared clock, which the test moves.
func installUserRecoveryClock(t testing.TB, world *World) *caseWorldClock {
	t.Helper()
	clock := newCaseWorldClock(t, world.settings.CaseClose)
	clock.runSequencer(world)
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
		if follower == nil {
			return false, errors.New("it follows no config log")
		}
		status := follower.Status()
		if core.MemberReplica() == nil {
			return false, fmt.Errorf("it has no copy of its member's repos, and its follower is %s (%s)", status.State, status.Reason)
		}
		if status.State == sidecar.SidecarConfigFollowerCatchingUp && strings.Contains(status.Reason, "joining: the log applied rows-only") {
			return true, nil
		}
		return false, fmt.Errorf("the follower is %s (%s)", status.State, status.Reason)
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

// Known encrypted data to read after activating a device with no old keychain.
type userRecoveryData struct {
	repoId  sidecar.Id
	vaultId sidecar.Id
	noteId  sidecar.Id
}

const userRecoveryPath = "household.txt"
const userRecoveryFile = "Dana's file before the laptop was lost"
const userRecoveryNote = "Dana's signed vault note before losing the laptop"

// What seedUserRecoveryData signs: the shared repo with its grant, then the vault's.
var userRecoveryDataStatements = []string{"repo_create by laptop", "repo_grant by laptop", "repo_create(vault) by laptop"}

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

// Reads the old data using the replacement's SDK client and verified vault reader, and tells the close what it showed.
func assertUserRecoveryData(ctx context.Context, t testing.TB, closing *caseClose, phone *sdk.Sidecar, data userRecoveryData) {
	t.Helper()
	closing.Plant(closing.currentCapture(), "file", userRecoveryFile)
	closing.Plant(closing.currentCapture(), "vault note", userRecoveryNote)
	closing.Screens().Says("recovered phone", "file", userRecoveryFile)
	closing.Screens().Says("recovered phone", "vault note", userRecoveryNote)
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
		closing.Screens().Showed("recovered phone", "file", string(result.Result.Data))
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
				closing.Screens().Showed("recovered phone", "vault note", note.Text)
				return
			}
		}
	}
	t.Fatal("the recovered phone did not open the donor's signed note")
}
