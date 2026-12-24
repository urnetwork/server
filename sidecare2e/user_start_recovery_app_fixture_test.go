//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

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
