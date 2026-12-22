//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const userStoreImportArchive = "archive.bin"

// Two acknowledged cuts survive interruption. Another device clones and
// fetches the LFS object, then exports the verified history to plain Git.
func TestE2eUserStore3HostedImport(t *testing.T) {
	closing := newCaseClose(t, "STORE-3", nil)
	requireUserSdkFixture(t)
	urBinary := os.Getenv("UR_S5_NATIVE_BINARY")
	if urBinary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired ur binary")
	}
	if !filepath.IsAbs(urBinary) {
		t.Fatal("UR_S5_NATIVE_BINARY must be absolute")
	}
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	urDigest, _ := userStoreImportDigest(t, urBinary)
	t.Logf("ur binary SHA-256 %s", urDigest)
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(urBinary, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 2)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		appEvs := phone.app.GetEvs()
		appRepoId := userStoreCreateRepo(ctx, t, network, appEvs, "Imported archive")
		repoId, err := sidecar.ParseId(appRepoId.String())
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		if _, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: owner.Sidecar().Identity().SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("authorize the importer's device: %v", err)
		}
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatal(err)
			}
		}
		userStoreCatchUp(ctx, t, phone)
		laptop := newUserStoreGitDevice(ctx, t, owner, gitBinary, binDir)
		reader := newUserStoreGitDevice(ctx, t, network.Clients[1], gitBinary, binDir)
		t.Log(laptop.run("--version"), laptop.run("lfs", "version"))
		awaitPassiveVaultT3(t, ctx, "Format 2 admission on both devices", func(context.Context) (bool, error) {
			return laptop.evs.Format2Admitted() && reader.evs.Format2Admitted(), nil
		})
		url := "ur://" + laptop.label + "/id:" + repoId.String()
		laptop.run("clone", "--quiet", url, laptop.cloneDir)
		laptop.mount(repoId, "Dana")
		laptopRepo := laptop.evs.Repo(repoId)
		readerRepo := reader.evs.Repo(repoId)
		refId, err := laptopRepo.RefIdOf(ctx, sidecar.EvsMainRefName)
		if err != nil {
			t.Fatal(err)
		}
		origin := newUserStoreImportOrigin(t, world, repoId, refId)
		source, commits, oid, size := userStoreImportSource(t, laptop)
		args := &sidecar.EvsImportArgs{Dir: source, Ref: "refs/heads/main", Cuts: []sidecar.EvsGitOid{commits[2], commits[5]}}
		var importId sidecar.EvsImportId
		var pushed []sidecar.Id
		for _, cut := range []int{2, 5} {
			result := userStoreInterruptImport(ctx, t, laptopRepo, args, repoId, refId)
			if len(result.PushIds) != 1 || (len(pushed) != 0 && result.ImportId != importId) {
				t.Fatalf("import cut %d resumed with %+v", cut, result)
			}
			importId = result.ImportId
			pushed = append(pushed, result.PushIds[0])
			file := userStoreAwaitHead(ctx, t, appEvs, appRepoId, "notes.txt", int64(len(pushed)), func(file *sdk.SidecarBytes) int64 {
				return file.CommitVersion
			})
			if string(file.Data) != userStoreImportNote(cut) || file.SignerSidecarId == nil || file.SignerSidecarId.String() != owner.Sidecar().Identity().SidecarId.String() {
				t.Fatalf("the app did not read the acknowledged cut at %s", commits[cut])
			}
		}
		result, err := laptopRepo.Import(ctx, args)
		tip := commits[len(commits)-1].String()
		if err != nil || result == nil || result.ImportId != importId || result.Tip.String() != tip || len(result.PushIds) != 1 {
			t.Fatalf("finish the same import at %s: %+v, %v", tip, result, err)
		}
		pushed = append(pushed, result.PushIds[0])
		if observed := origin.pushIds(); !slices.Equal(observed, pushed) {
			t.Fatalf("main received %v, want the three acknowledged pushes %v", observed, pushed)
		}
		if pushed[0] == pushed[1] || pushed[0] == pushed[2] || pushed[1] == pushed[2] {
			t.Fatalf("an acknowledged push was sent again: %v", pushed)
		}
		t.Logf("two interruptions resumed import %s with three distinct main pushes", importId)

		var downloads atomic.Int32
		userStoreServeImportLfs(t, reader, repoId, oid, &downloads)
		reader.environment = append(reader.environment, "GIT_LFS_SKIP_SMUDGE=1")
		reader.run("clone", "--quiet", url, reader.cloneDir)
		if downloads.Load() != 0 {
			t.Fatal("the second device downloaded an LFS object before the explicit fetch")
		}
		reader.git("lfs", "install", "--local")
		reader.git("lfs", "fetch", "--include="+userStoreImportArchive, "origin", "main")
		reader.git("lfs", "checkout", userStoreImportArchive)
		if digest, count := userStoreImportDigest(t, filepath.Join(reader.cloneDir, userStoreImportArchive)); digest != oid.String() || count != size || downloads.Load() != 1 {
			t.Fatalf("the fetched archive has SHA-256 %s and %d bytes from %d transfers", digest, count, downloads.Load())
		}

		exportDir := filepath.Join(t.TempDir(), "export.git")
		exported, err := readerRepo.Export(ctx, &sidecar.EvsExportArgs{Dir: exportDir, RefNames: [][]byte{sidecar.EvsMainRefName}})
		if err != nil || exported == nil || len(exported.Refs) != 1 {
			t.Fatalf("second device exports the imported history: %+v, %v", exported, err)
		}
		ref := exported.Refs[0]
		if ref.Tip.String() != tip || ref.Versions != uint64(len(pushed)) || ref.Rewritten != 0 || len(ref.Refused) != 0 || len(ref.Ignored) != 0 {
			t.Fatalf("exported ref %+v differs from the original history at %s", ref, tip)
		}
		objects := userStoreImportObjects(laptop, source, "refs/heads/main")
		committerLog := laptop.run("-C", source, "log", "--format=%H %cn <%ce>", "refs/heads/main")
		for _, dir := range []string{reader.cloneDir, exportDir} {
			if got := userStoreImportObjects(reader, dir, "refs/heads/main"); !slices.Equal(objects, got) {
				t.Fatalf("%s reached %d Git objects, different from the source's %d", dir, len(got), len(objects))
			}
			if got := reader.run("-C", dir, "log", "--format=%H %cn <%ce>", "refs/heads/main"); got != committerLog {
				t.Fatalf("%s changed the original committers", dir)
			}
			reader.run("-C", dir, "fsck", "--strict", "--no-dangling")
		}
		t.Logf("clone and export verified %d reachable Git objects and %d commits, with a %d-byte LFS fetch", len(objects), len(commits), size)

		capture := world.T3().Net().Capture()
		ownerId := owner.Sidecar().Identity().SidecarId
		log := reader.git("log", "--format=%an <%ae> %s", "HEAD")
		for _, words := range []string{"Morgan Archive", "morgan@authors.example", "sam@authors.example", strings.TrimSpace(userStoreImportNote(len(commits) - 1))} {
			closing.Plant(capture, "imported history", words)
		}
		closing.Screens().Showed("second clone", "log", log)
		closing.Screens().Says("second clone", "log", strings.TrimSpace(userStoreImportNote(0)), strings.TrimSpace(userStoreImportNote(len(commits)-1)))
		effects := closing.Effects()
		for index := range pushed {
			effects.Did("import push", fmt.Sprintf("version %d", index+1))
		}
		effects.Read("import push", func(ctx context.Context) ([]string, error) {
			history, err := readerRepo.History(ctx, &sidecar.EvsReadArgs{Path: "notes.txt", Fresh: true})
			if err != nil {
				return nil, err
			}
			keys := []string{}
			for _, version := range history.Versions {
				if version.SignerSidecarId != ownerId {
					return nil, fmt.Errorf("version %d is signed by another device", version.Version)
				}
				keys = append(keys, fmt.Sprintf("version %d", version.Version))
			}
			return keys, nil
		})
		imported := &caseFileWrite{"laptop", int(size)}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				ownerId: "laptop", network.Clients[1].Sidecar().Identity().SidecarId: "second clone", phone.app.Core().Identity().SidecarId: "phone",
			},
			files: []*caseRepoFile{{repo: readerRepo, path: userStoreImportArchive, versions: []*caseFileWrite{imported}}},
			statements: []string{
				"sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop", "repo_admin by laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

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

// Cancel the operation after the real publish and local replay of one cut.
func userStoreInterruptImport(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, args *sidecar.EvsImportArgs, repoId, refId sidecar.Id) *sidecar.EvsImportResult {
	t.Helper()
	step, cancel := context.WithCancel(ctx)
	defer cancel()
	key := sidecar.EvsKeyId(repoId) + ":" + sidecar.EvsKeyId(refId)
	var stopped atomic.Bool
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, at string) {
		if name == "evs.local.import.step_sent" && at == key {
			stopped.Store(true)
			cancel()
		}
	}})
	defer sidecar.SetTestHooks(nil)
	result, err := repo.Import(step, args)
	if !stopped.Load() || !errors.Is(err, context.Canceled) || result == nil {
		t.Fatalf("interrupt after the acknowledged import cut: %+v, %v", result, err)
	}
	return result
}

// The test's daemon composition exposes the agent's download RPC through the
// reader's real EVS client. The transfer process is the shipped ur lfs-agent.
func userStoreServeImportLfs(t testing.TB, reader *userStoreGitDevice, repoId sidecar.Id, oid sidecar.EvsLfsOid, count *atomic.Int32) {
	t.Helper()
	store := sidecar.NewEvsLfsStore(reader.evs.Repo(repoId))
	if err := reader.daemon.RegisterMethod(&sidecar.DaemonMethod{
		Name: "evs.lfs.download",
		Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Repo string `json:"repo"`
				Oid  string `json:"oid"`
				Path string `json:"path"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			_, repoName, qualified := strings.Cut(request.Repo, "/")
			if !qualified {
				repoName = request.Repo
			}
			if repoName != "id:"+repoId.String() || request.Oid != oid.String() {
				return nil, errors.New("unexpected repository or LFS object in the fixture")
			}
			count.Add(1)
			if _, err := store.DownloadFile(ctx, oid, request.Path); err != nil {
				return nil, err
			}
			return struct{}{}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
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

func newUserStoreImportOrigin(t testing.TB, world *World, repoId, refId sidecar.Id) *userStoreImportOrigin {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	origin := &userStoreImportOrigin{next: &worldLb{block: block}, path: userStorePushPath(repoId), refId: refId}
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, origin); err != nil {
		t.Fatal(err)
	}
	return origin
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
