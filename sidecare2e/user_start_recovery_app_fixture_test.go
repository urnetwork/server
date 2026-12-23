//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// Exercises the hosted SDK fixture and its reusable signed readback witnesses.
// The replacement is normally admitted. There is deliberately no recovery UI,
// code handling on that device, clock advance, CLI, or coverage for START-5 here.
func TestE2eUserStart5HostedAppFixture(t *testing.T) {
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, _ := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.NetworkCount = 0
			settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		const subject = "Dana's original signed mailbox record"
		const body = "A private delivery before opening the replacement profile."
		mailbox := openUserMailInbox(ctx, t, world, "dana-app-fixture", subject, body)
		network := mailbox.Network
		owner := network.Owner()
		if len(network.Clients) != 2 {
			t.Fatal("the test requires two separate pre-existing device identities")
		}
		ownerId := owner.Sidecar().Identity().SidecarId
		mailReceiverId := network.Clients[1].Sidecar().Identity().SidecarId
		if ownerId == mailReceiverId {
			t.Fatal("the rack did not supply two distinct old device identities")
		}
		before, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatalf("open the hosted config log: %v", err)
		}
		projection, err := before.Read(ctx, network.NetworkId, 0)
		if err != nil || projection == nil || len(projection.SignedGenesis) == 0 {
			t.Fatalf("read the network's original signed genesis: %v", err)
		}
		genesis := bridge.GenesisChain(projection.SignedGenesis)

		data := seedUserRecoveryData(ctx, t, network)
		file := captureUserStart5SignedFile(ctx, t, owner.Sidecar(), data.repoId, userRecoveryPath)
		if file.info.SignerSidecarId != ownerId || file.contents != sha256.Sum256([]byte(userRecoveryFile)) {
			t.Fatal("the fixture file did not identify its original signed writer and bytes")
		}
		vault := captureUserStart5SignedVault(ctx, t, owner.Sidecar(), data)
		entry := awaitMailAppPage(t, ctx, mailbox.Mail, DefaultWorldMailSettings(), sidecar.MailFolderInbox, subject, false, false)
		mailId, err := sidecar.IdFromBytes(entry.Entry.GetId())
		if err != nil || mailId == (sidecar.Id{}) || entry.Entry.GetMessageId() == "" {
			t.Fatal("the accepted fixture delivery did not identify the signed mailbox record")
		}
		mailRead := &sidecar.MailReadArgs{Id: mailId, Month: sidecar.MailYearMonthOf(entry.Entry.GetTime())}
		mailFile := captureUserStart5SignedFile(ctx, t, mailbox.Reader.Sidecar(), mailbox.MailboxId, sidecar.MailMessagePath(mailRead.Month, mailId))

		// The password API supplies the real account session. The resulting SDK
		// profile has its own freshly generated keys and strict sidecar child.
		phone := openUserStart5PasswordPhone(ctx, t, space, network, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		core := phone.app.Core()
		if identity := core.Identity(); identity == nil || identity.NetworkId != sidecar.Id(network.NetworkId) ||
			identity.SidecarId == ownerId || identity.SidecarId == mailReceiverId {
			t.Fatal("password sign-in did not open a new sidecar on Dana's original network")
		}
		awaitUserRecoveryJoining(ctx, t, core)
		assertUserRecoveryHeld(t, core)
		beforeRefusal, err := before.Tip(ctx, network.NetworkId)
		if err != nil || beforeRefusal == nil {
			t.Fatalf("read the authorization tip before the held app call: %v", err)
		}
		if refused := readUserStart5AppBinding(ctx, t, phone.app); refused.returnedCode || refused.ok || !refused.held {
			t.Fatalf("the joining SDK app did not return an explicit standing refusal (callback=%t, ok=%t, returned-code=%t)", refused.answered, refused.ok, refused.returnedCode)
		}
		if afterRefusal, err := before.Tip(ctx, network.NetworkId); err != nil || !proto.Equal(beforeRefusal, afterRefusal) {
			t.Fatalf("the held SDK call changed the authorization tip: %v", err)
		}
		assertUserRecoveryHeld(t, core)
		userFindAdmitPhone(ctx, t, owner, phone.app)
		assertUserStart5SignedGenesis(t, core, genesis)
		if core.ConfigFollower().Client().VerifiedState().CurrentBinding(network.MemberId()) != nil {
			t.Fatal("the fixture already held a recovery binding before the SDK call")
		}
		made := readUserStart5AppBinding(ctx, t, phone.app)
		if !made.ok || !made.returnedCode || len(made.keySha256) != sha256.Size {
			t.Fatal("the consented SDK app did not return a newly bound recovery code")
		}
		config := owner.Follower().Client()
		userRecoveryWait(ctx, t, "the other profile's independently verified SDK recovery binding", func() (bool, error) {
			if err := config.CatchUp(ctx); err != nil {
				return false, err
			}
			bound := config.VerifiedState().CurrentBinding(network.MemberId())
			return bound != nil && bound.GetAt() > 0 && bytes.Equal(bound.GetSigner(), core.Identity().SidecarId.Bytes()) &&
				bytes.Equal(bound.GetKeySha256(), made.keySha256), nil
		})
		assertUserStart5BindingCoverage(ctx, t, core, network.MemberId(), made.keySha256)
		t.Log("the hosted API accepted the ordinary SDK password session, and the consented app's signed binding and wraps stood")

		// No old device supplies a local cache or responds while the phone reads.
		for _, lost := range network.Clients {
			stop, stopWaiting := context.WithTimeout(ctx, 15*time.Second)
			err := lost.Sidecar().CloseAndWait(stop)
			stopWaiting()
			lost.Close()
			if err != nil {
				t.Fatalf("an old fixture sidecar did not stop before the readback: %v", err)
			}
		}
		assertUserStart5SignedGenesis(t, core, genesis)
		file.readBack(ctx, t, core)
		mailFile.readBack(ctx, t, core)
		if reopened := captureUserStart5SignedVault(ctx, t, core, data); reopened != vault {
			t.Fatal("the SDK profile did not reopen the identical signed vault note")
		}
		userRecoveryWait(ctx, t, "the original delivered message from the SDK profile's mail client", func() (bool, error) {
			mail, err := core.Mail()
			if err != nil {
				return false, err
			}
			message, err := mail.Read(ctx, mailRead)
			if err == nil && message != nil {
				closing.Screens().Showed("recovered phone", "message", message.Entry.GetSubject()+"\n"+message.Text)
			}
			return err == nil && message != nil && message.RepoId == mailbox.MailboxId &&
				bytes.Equal(message.Entry.GetId(), mailId.Bytes()) && message.Entry.GetMessageId() == entry.Entry.GetMessageId() &&
				message.Entry.GetSubject() == subject && strings.TrimSpace(message.Text) == body, err
		})
		t.Log("the independent, normally admitted profile reopened the original signed file, vault note, and mailbox delivery")

		assertUserRecoveryData(ctx, t, closing, phone.app, data)
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "message subject", subject)
		closing.Plant(capture, "message body", body)
		closing.Screens().Says("recovered phone", "message", subject, body)
		closing.inboxMessages(core.Mail, subject)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: core.ConfigFollower().Client(),
			draws:       map[string]int64{sidecar.QuotaMeterMx: int64(len(subject + body))},
			deviceNames: map[sidecar.Id]string{ownerId: "laptop", mailReceiverId: "mail receiver", core.Identity().SidecarId: "recovered phone"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(data.repoId), path: userRecoveryPath,
				versions: []*caseFileWrite{{"laptop", len(userRecoveryFile)}}}},
			statements: slices.Concat(userRecoveryMailStatements, userRecoveryDataStatements,
				[]string{"sidecar_admit by laptop", "recovery_bind by recovered phone"}),
		})
		closing.finish(ctx, t)
	})
}

func openUserStart5PasswordPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, components ...string) *userSdkPhone {
	t.Helper()
	_, login, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
	if !ok || login == "" {
		t.Fatal("the private account fixture did not provision a password login")
	}
	api := space.GetApi()
	if api.GetByJwt() != "" {
		t.Fatal("the fresh phone sign-in must have no existing account token")
	}
	const fixturePassword = "password"
	denied, err := api.AuthLoginWithPasswordSyncWithContext(ctx, &sdk.AuthLoginWithPasswordArgs{UserAuth: login, Password: "not-" + fixturePassword})
	if err != nil || denied == nil || denied.Error == nil || denied.Network != nil {
		t.Fatal("the hosted password API did not reject the incorrect fixture password")
	}
	result, err := api.AuthLoginWithPasswordSyncWithContext(ctx, &sdk.AuthLoginWithPasswordArgs{UserAuth: login, Password: fixturePassword})
	if err != nil || result == nil || result.Error != nil || result.VerificationRequired != nil || result.Network == nil || result.Network.ByJwt == "" {
		t.Fatal("the private account did not complete ordinary hosted password sign-in")
	}
	return openUserSdkPhoneWithRoot(ctx, t, space, result.Network.ByJwt, components...)
}

func assertUserStart5SignedGenesis(t testing.TB, core *sidecar.Sidecar, original [sha256.Size]byte) {
	t.Helper()
	anchor, err := core.LogAnchor()
	if err != nil || anchor == nil || !bytes.Equal(anchor.GenesisSha256, original[:]) || !core.Admitted() || core.RecoveryAwaitingAnchor() {
		t.Fatal("the SDK profile did not verify standing at the original signed genesis")
	}
}

type userStart5AppBinding struct {
	answered     bool
	ok           bool
	held         bool
	returnedCode bool
	keySha256    []byte
}

// The callback consumes the words locally and exposes only the public key hash
// to the surrounding fixture. Do not pass this call through a generic result
// assertion, which may print the result. Return neither words nor parser errors.
func readUserStart5AppBinding(ctx context.Context, t testing.TB, app *sdk.Sidecar) userStart5AppBinding {
	t.Helper()
	read := make(chan userStart5AppBinding, 1)
	app.GetApprovals().CreateRecoveryCode(connect.NewApiCallback(func(result *sdk.SidecarResult, err error) {
		if result == nil || err != nil {
			read <- userStart5AppBinding{}
			return
		}
		answer := userStart5AppBinding{answered: true, ok: result.Ok, returnedCode: result.Value != ""}
		switch result.Code {
		case sdk.SidecarCodeFailedPrecondition:
			answer.held = strings.HasPrefix(result.Message, sidecar.ErrRecoveryBindingNotReady.Error())
		case sdk.SidecarCodeApprovalNotEligible:
			answer.held = result.Message == sidecar.ErrRecoveryBindingNotEligible.Error()
		case sdk.SidecarCodeUnavailable:
			answer.held = result.Message == sidecar.ErrSidecarActNoAuthority.Error()
		}
		value := result.Value
		result.Value = ""
		if answer.returnedCode {
			if parsed, err := sidecar.ParseRecoveryCode(value); err == nil {
				if keys, err := parsed.Keys(); err == nil {
					answer.keySha256 = keys.KeySha256()
					keys.Erase()
				}
				parsed.Erase()
			}
		}
		read <- answer
	}))
	select {
	case answer := <-read:
		return answer
	case <-ctx.Done():
		t.Fatal("the app recovery binding callback did not complete")
		return userStart5AppBinding{}
	}
}

func assertUserStart5BindingCoverage(ctx context.Context, t testing.TB, core *sidecar.Sidecar, memberId sidecar.Id, keyHash []byte) {
	t.Helper()
	config := core.ConfigFollower().Client()
	configRepo, err := sidecar.IdFromBytes(config.VerifiedState().Genesis().GetConfigRepoId())
	if err != nil || configRepo == (sidecar.Id{}) {
		t.Fatal("the verifier's genesis did not name its config repo")
	}
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatalf("read app GKM arguments: %v", err)
	}
	api, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatalf("open the app GKM client: %v", err)
	}
	api.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	userRecoveryWait(ctx, t, "hosted coverage for the SDK code's recovery wraps", func() (bool, error) {
		err := api.CheckRecoveryCoverage(ctx, memberId, keyHash)
		return err == nil, err
	})
}

// A closed-over, public signed identity of an exact file revision, and a digest
// of the fixture content. No old client's session, cached payload or keys.
type userStart5SignedFile struct {
	repoId   sidecar.Id
	info     sidecar.EvsFileInfo
	contents [sha256.Size]byte
}

const userStart5MaxFile = 128 << 10

func captureUserStart5SignedFile(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, path string) userStart5SignedFile {
	t.Helper()
	var witness userStart5SignedFile
	userRecoveryWait(ctx, t, "the fixture file's signed original version", func() (bool, error) {
		evs := core.EvsClient()
		if evs == nil {
			return false, errors.New("the fixture writer has no EVS client")
		}
		var data bytes.Buffer
		file, err := evs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: userStart5MaxFile}, &data)
		if err != nil {
			return false, err
		}
		if file == nil || file.Path != path || repoId == (sidecar.Id{}) || file.RefId == (sidecar.Id{}) || file.ClientId == (sidecar.Id{}) ||
			file.PushId == (sidecar.Id{}) || file.SignerSidecarId == (sidecar.Id{}) || file.Version == 0 || file.CommitVersion == 0 || data.Len() == 0 {
			return false, errors.New("the fixture file has no exact signed identity or bytes")
		}
		witness = userStart5SignedFile{repoId: repoId, info: *file, contents: sha256.Sum256(data.Bytes())}
		return true, nil
	})
	return witness
}

func (self userStart5SignedFile) readBack(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	userRecoveryWait(ctx, t, "the replacement's verified original file revision", func() (bool, error) {
		evs := core.EvsClient()
		if evs == nil {
			return false, errors.New("the replacement has no EVS client")
		}
		want := self.info
		var data bytes.Buffer
		file, err := evs.Repo(self.repoId).ReadVersion(ctx, &sidecar.EvsReadArgs{
			Path: want.Path, RefId: &want.RefId, Version: want.Version, Fresh: true, MaxByteCount: userStart5MaxFile,
		}, &data)
		if err != nil {
			return false, err
		}
		if file == nil || file.Path != want.Path || file.RefId != want.RefId || file.PushId != want.PushId ||
			file.Version != want.Version || file.CommitVersion != want.CommitVersion || file.ClientId != want.ClientId ||
			file.SignerSidecarId != want.SignerSidecarId || !file.Time.Equal(want.Time) || sha256.Sum256(data.Bytes()) != self.contents {
			return false, errors.New("the reopened verification did not identify the original file revision and bytes")
		}
		return true, nil
	})
}

type userStart5SignedVault struct {
	header [sha256.Size]byte
	body   [sha256.Size]byte
}

func captureUserStart5SignedVault(ctx context.Context, t testing.TB, core *sidecar.Sidecar, data userRecoveryData) userStart5SignedVault {
	t.Helper()
	var witness userStart5SignedVault
	userRecoveryWait(ctx, t, "the exact verified header and body of the original vault note", func() (bool, error) {
		record, err := core.Record()
		if err != nil {
			return false, err
		}
		reader := record.Reader()
		if err := reader.Sync(ctx, data.vaultId); err != nil {
			return false, err
		}
		entries, _ := reader.EntriesOfKinds(data.vaultId, 0, sidecar.RecordKindNote)
		for _, entry := range entries {
			if entry == nil || entry.LogId != data.vaultId || entry.EntryId != data.noteId || entry.State != sidecar.RecordEntryLive ||
				len(entry.SignedBytes) == 0 || entry.BodyInvalid {
				continue
			}
			var note protocol.CoordinationBody
			if err := proto.Unmarshal(entry.Body, &note); err != nil || note.Text != userRecoveryNote {
				return false, errors.New("the signed vault note did not contain the original body")
			}
			witness = userStart5SignedVault{header: sha256.Sum256(entry.SignedBytes), body: sha256.Sum256(entry.Body)}
			return true, nil
		}
		return false, nil
	})
	return witness
}
