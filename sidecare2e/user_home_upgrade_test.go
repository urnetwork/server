//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What several cases read of a file in the hosted store: that it is there, that it is not, and what a sealed object of a
// device's own disk holds.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The exact immutable source path for the sealed object.
func userHomeUpgradeKey(object *userHomeStoreObject) string {
	return userHomeStoreObjectPrefix + hex.EncodeToString(object.id[:])
}

// Opens the actual source ciphertext before it is written to hosted EVS.
func openUserHomeUpgradePayload(key *sidecar.EvsRepoKey, object *userHomeStoreObject, sealed []byte) ([]byte, error) {
	if sha256.Sum256(sealed) != object.id {
		return nil, errors.New("the source seal did not match the selected object")
	}
	manifest, err := sidecar.NewEvsManifestKey(key)
	if err != nil {
		return nil, err
	}
	fek, err := sidecar.NewEvsFekKey(key)
	if err != nil {
		return nil, err
	}
	segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		return nil, err
	}
	header, body, err := segment.OpenRecord(manifest, object.place, object.fileId, nil)
	if err != nil {
		return nil, err
	}
	if header.RecordId != object.recordId || header.Generation != key.Generation() {
		return nil, errors.New("the source carried a different record or generation")
	}
	return io.ReadAll(body)
}

// The independent hosted client sees no committed file after a blocked move.
func assertUserHomeUpgradeAbsent(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if !errors.Is(err, sidecar.ErrEvsPathAbsent) || info != nil || body.Len() != 0 {
		t.Fatalf("hosted file %q was visible before its valid move: %v", path, err)
	}
}

// The other device reads the exact bytes, signed writer and commit identity.
func assertUserHomeUpgradeFile(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, want string, ack *sidecar.EvsWriteResult, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var body bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || file == nil || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
		file.PushId != ack.PushId || file.SignerSidecarId != signer || body.String() != want {
		t.Fatalf("independent signed readback of %s at commit %d: %v", path, ack.Version, err)
	}
	return file
}
