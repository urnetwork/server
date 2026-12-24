//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const userStoreImportArchive = "archive.bin"

func userStoreImportNote(index int) string {
	return fmt.Sprintf("Imported revision %02d\n", index)
}

// Stock Git creates the commits and stock Git LFS writes the source object.
func userStoreImportSource(t testing.TB, git *userStoreGitDevice) (string, []sidecar.EvsGitOid, sidecar.EvsLfsOid, int64) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "source")
	git.run("init", "--quiet", "--object-format=sha1", "--initial-branch=main", dir)
	git.run("-C", dir, "lfs", "install", "--local")
	git.run("-C", dir, "lfs", "track", userStoreImportArchive)
	const size = 6 * 1024 * 1024
	path := filepath.Join(dir, userStoreImportArchive)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	content := rand.NewChaCha8([32]byte{3})
	if _, err := io.CopyN(file, content, size); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	digest, count := userStoreImportDigest(t, path)
	oid, err := sidecar.EvsLfsOidDecodeHex(digest)
	if err != nil {
		t.Fatal(err)
	}
	commits := make([]sidecar.EvsGitOid, 0, 9)
	for index := range 9 {
		name, email := "Morgan Archive", "morgan@authors.example"
		if index%2 != 0 {
			name, email = "Sam Archive", "sam@authors.example"
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(userStoreImportNote(index)), 0o600); err != nil {
			t.Fatal(err)
		}
		git.run("-C", dir, "add", "--", ".")
		git.run("-C", dir, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "--quiet", "-m", userStoreImportNote(index))
		commit, err := hex.DecodeString(git.run("-C", dir, "rev-parse", "HEAD"))
		if err != nil || len(commit) != len(sidecar.EvsGitOid{}) {
			t.Fatalf("source commit %d does not have a SHA-1 Git ID: %x, %v", index, commit, err)
		}
		commits = append(commits, sidecar.EvsGitOid(commit))
	}
	if got := git.run("-C", dir, "show", "HEAD:"+userStoreImportArchive); got != strings.TrimSpace(string(sidecar.EvsLfsPointerText(oid[:], uint64(count)))) {
		t.Fatal("the source's committed blob is not the archive's Git LFS pointer")
	}
	return dir, commits, oid, count
}

func userStoreImportObjects(git *userStoreGitDevice, dir, ref string) []string {
	objects := strings.Fields(git.run("-C", dir, "rev-list", "--objects", "--no-object-names", ref))
	slices.Sort(objects)
	return objects
}

func userStoreImportDigest(t testing.TB, path string) (string, int64) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	sha := sha256.New()
	count, err := io.Copy(sha, file)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(sha.Sum(nil)), count
}

// Observe every main push before forwarding it to the real EVS handler.
type userStoreImportOrigin struct {
	next      http.Handler
	path      string
	refId     sidecar.Id
	stateLock sync.Mutex
	pushes    []sidecar.Id
}

func (self *userStoreImportOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == self.path {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			http.Error(w, "read the import request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		request := &protocol.EvsPushRequest{}
		if proto.Unmarshal(body, request) == nil {
			statement, err := sidecar.ParseEvsStatementFormat2(request.GetStatement())
			if err == nil && bytes.Equal(statement.Push.GetRefId(), self.refId.Bytes()) {
				if id, err := sidecar.IdFromBytes(statement.Push.GetPushId()); err == nil {
					self.stateLock.Lock()
					self.pushes = append(self.pushes, id)
					self.stateLock.Unlock()
				}
			}
		}
	}
	self.next.ServeHTTP(w, r)
}

func (self *userStoreImportOrigin) pushIds() []sidecar.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.pushes)
}
