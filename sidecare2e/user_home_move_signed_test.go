//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Original signed EVS history survives the private holder move and release.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const userHomeMoveSignedRefFile = "signed-move-history.json"

var errUserHomeMoveReleaseInterrupted = errors.New("the coordinator stopped after the first durable source removal")

// Observes successful GETs on the resumed laptop's own signed socket only.
type userHomeMoveReadWitness struct {
	base           http.RoundTripper
	stateLock      sync.Mutex
	readPathCounts map[string]int
}

// Leaves the request and reply in place while recording the real response.
func (self *userHomeMoveReadWitness) RoundTrip(request *http.Request) (*http.Response, error) {
	reply, err := self.base.RoundTrip(request)
	if err == nil && reply != nil && request.Method == http.MethodGet && reply.StatusCode == http.StatusOK {
		self.stateLock.Lock()
		self.readPathCounts[request.URL.Path]++
		self.stateLock.Unlock()
	}
	return reply, err
}

// Confirms each selected destination read happened before the next removal.
func (self *userHomeMoveReadWitness) checkedEvery(ids ...[sha256.Size]byte) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.readPathCounts) != len(ids) {
		return false
	}
	for _, id := range ids {
		if self.readPathCounts[userHomeMoveObjectPath(id)] != 1 {
			return false
		}
	}
	return true
}

// Reads a generation through the coordinator's own verified GKM delivery.
func userHomeMoveGeneration(device *sidecart3.T3Device, repoId sidecar.Id) func(context.Context, uint64) (*sidecar.EvsRepoKey, error) {
	return func(ctx context.Context, generation uint64) (*sidecar.EvsRepoKey, error) {
		return device.Gkm.RepoKey(ctx, repoId, generation)
	}
}

// Resolves the content key of a selected sealed segment within this repo.
func (self *userHomeMove) keyForSegment(ctx context.Context, sealed []byte) (*sidecar.EvsRepoKey, error) {
	if self.repoKeyAt == nil {
		return self.repoKey, nil
	}
	header, err := sidecar.ParseEvsSegmentHeader(sealed)
	if err != nil {
		return nil, err
	}
	if header.RepoId != self.repoKey.RepoId() {
		return nil, errors.New("the selected segment belongs to another repo")
	}
	key, err := self.repoKeyAt(ctx, header.Generation)
	if err != nil {
		return nil, err
	}
	if key == nil || key.RepoId() != header.RepoId || key.Generation() != header.Generation {
		return nil, sidecar.ErrGkmKeyMissing
	}
	return key, nil
}

// Stores the original signed batch records beside the copied ciphertext and
// syncs the directory before the fixture allows release of any source data.
func saveUserHomeMoveSignedRef(destination string, ref *userHomeBackupSignedRef) error {
	file, err := os.OpenFile(filepath.Join(destination, userHomeMoveSignedRefFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(json.NewEncoder(file).Encode(ref), file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncUserHomeMoveDirectory(destination)
}

// Opens the saved signed proof from the new disk. The phone recomputes its
// original verified chain and opens both referenced objects over the NAS socket.
func checkUserHomeMoveSignedRef(ctx context.Context, t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id,
	client *http.Client, destination string, original sidecar.EvsMirrorRef, contents []string,
) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(destination, userHomeMoveSignedRefFile))
	if err != nil {
		t.Fatalf("reopen the destination's signed history: %v", err)
	}
	var ref userHomeBackupSignedRef
	if err := json.Unmarshal(data, &ref); err != nil || ref.RefId != original.RefId || ref.Chain != original.Chain {
		t.Fatalf("the destination's persisted history does not match the original verified ref: %v", err)
	}
	keyOf := userHomeMoveGeneration(device, repoId)
	checkpoints, err := ref.checkpoints(device.Follower().VerifiedState(), repoId, func(generation uint64) (*sidecar.EvsRepoKey, error) {
		return keyOf(ctx, generation)
	})
	if err != nil || len(checkpoints) != len(contents) {
		t.Fatalf("verify the destination's original signed file revisions: %v", err)
	}
	reader := &userHomeMove{destination: client}
	for index, checkpoint := range checkpoints {
		locator := userHomeMoveLocator{Id: checkpoint.digest, PaddedSize: int64(checkpoint.size)}
		sealed, err := reader.request(ctx, http.MethodGet, locator, nil, "")
		if err != nil {
			t.Fatalf("read signed revision %d at the destination holder: %v", index+1, err)
		}
		_, body, err := checkpoint.open(sealed)
		if err != nil || string(body) != contents[index] {
			t.Fatalf("open independent signed revision %d on the destination: %v", index+1, err)
		}
	}
}
