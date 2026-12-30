//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A native import already has a signed prefix when its next invocation meets
// the network's storage limit. Reads and ordinary removal still work, and
// the same unfinished import can complete after capacity is available.
func TestE2eUserStore3(t *testing.T) {
	qualification := readUserStore3Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newCaseClose(t, "STORE-3", nil)
	requireUserSdkFixture(t)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("requires the paired native ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("the native ur binary must be absolute")
	}
	requireLoopbackOnly(t, "STORE-3")
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	laptopGit := userStoreLaptopGit(t, gitBinary)
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(binary, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	digest, _ := userStoreImportDigest(t, binary)
	t.Logf("native ur SHA-256 %s", digest)

	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		world, space, ingressProfile, _ := userStore5World(ctx, t, binary, closing.join, func(settings *WorldSettings) {
			// the stored count must meet the objects in the stores after an outage of evs, and the limit is set by it
			settings.EvsPurgeDrainTimeout = 0
		})
		defer world.Close()
		defer space.Close()
		// the importer is Dana's laptop, whose daemon runs the git that its PATH finds
		ingressProfile.env = append(ingressProfile.env, "PATH="+userStoreGitPath(laptopGit))
		native, state := startUserStore3DiskDaemon(ctx, t, ingressProfile)
		defer native.close()
		network := userStoreNetwork(ctx, t, world, 2)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		app := phone.app.GetEvs()
		imported := userStoreCreateRepo(ctx, t, network, app, "Dana's imported archive")
		companion := userStoreCreateRepo(ctx, t, network, app, "Dana's temporary files")
		repoId := userStore3RepoId(t, imported)
		companionId := userStore3RepoId(t, companion)

		ownerName, _, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
		if !ok {
			t.Fatal("the private storage fixture has no network owner")
		}
		bearer := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, ownerName, false, false).Testing_Sign()
		binding := enrollUserStartSelectionNetwork(ctx, t, native, world, network, bearer)
		owner := network.Owner()
		approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: binding.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: binding.IdentityPublicKey,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatal(err)
		}
		adminPin, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		})
		if err != nil {
			t.Fatalf("sign the native device's repository administration grant: %v", err)
		}
		if err := s5Wait(ctx, func() error { return native.status(ctx, adminPin.GetVersion()) }); err != nil {
			t.Fatalf("the native importer did not follow its signed grant: %v", err)
		}
		userStoreCatchUp(ctx, t, phone)
		readerDevice := network.Clients[1]
		reader := newUserStoreGitDevice(ctx, t, readerDevice, gitBinary, binDir)
		readerCore := readerDevice.Sidecar()
		t.Log(reader.run("--version"), reader.run("lfs", "version"))
		for _, id := range []sidecar.Id{repoId, companionId} {
			if _, err := worldKeysAwaitGeneration(ctx, readerDevice, id, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatal(err)
			}
		}
		archived := reader.evs.Repo(repoId)
		branch := sidecar.EvsOwnedRefName(binding.SidecarId, "migration")
		refId, err := archived.RefIdOf(ctx, branch)
		if err != nil {
			t.Fatal(err)
		}
		origin := newUserStore5Origin(t, world, repoId)
		key := userStore5PushKey{refId: refId, signerId: binding.SidecarId}
		source, commits, oid, fileBytes := userStoreImportSource(t, reader)
		const prefixIndex = 5
		const prefixRef = "refs/heads/checkpoint"
		prefix, tip := commits[prefixIndex].String(), commits[len(commits)-1].String()
		reader.run("-C", source, "update-ref", prefixRef, prefix)
		checkout := filepath.Join(t.TempDir(), "migration")
		reader.run("init", "--quiet", "--object-format=sha1", "--initial-branch=main", checkout)
		mounted := userStore3Native(t, ctx, native, "mount", "add", checkout, "--repo="+repoId.String())
		bare := userStartReturnBareDir(t, mounted)
		relative, err := filepath.Rel(state, bare)
		if err != nil || relative == "." || !filepath.IsLocal(relative) || reader.run("-C", bare, "rev-parse", "--is-bare-repository") != "true" {
			t.Fatalf("the native mount did not open a bare repository under its private state: %s (%v)", bare, err)
		}
		t.Log("the stock disk-backed daemon mounted a local Git repository")
		userStore3Native(t, ctx, native, "evs", "import", repoId.String(), source, prefixRef, "--target="+string(branch))
		first := userStore3Accepted(t, origin, key, 1)[0]
		prefixNote := userStoreImportNote(prefixIndex)
		userStore3SignedHead(ctx, t, archived, branch, first, prefixNote)
		qualification.checkImport(ctx, t, world, userStore3AfterPrefix, readerCore, archived, branch, first, prefixNote)
		lfs := sidecar.NewEvsLfsStore(archived)
		objects, err := lfs.Newest(ctx, []sidecar.EvsLfsOid{oid}, true)
		if err != nil || len(objects) != 1 || objects[0] == nil || !objects[0].Present() {
			t.Fatalf("the native import did not store its promised LFS object: %v", err)
		}
		// A normal bare clone copies Git objects and pointers. It does not
		// carry a local LFS cache, so the extension uses the hosted object.
		resumeSource := filepath.Join(t.TempDir(), "remainder.git")
		reader.run("clone", "--quiet", "--bare", "--no-local", source, resumeSource)
		archiveOid := oid.String()
		if _, err := os.Stat(filepath.Join(resumeSource, "lfs", "objects", archiveOid[:2], archiveOid[2:4], archiveOid)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the resume source unexpectedly contains a local LFS copy: %v", err)
		}
		if got := reader.run("-C", resumeSource, "rev-parse", "refs/heads/main"); got != tip {
			t.Fatalf("the resume source has a different tip: %s", got)
		}
		const disposable = "discard.txt"
		if result := userStore3AppWrite(ctx, t, app, companion, disposable, "temporary bytes", "off"); !result.Ok {
			t.Fatalf("save the app's temporary versionless file: %+v", result)
		}

		// The quota override starts above the actual stored count. A real
		// app write then crosses it, through the EVS usage producer.
		quota := &controlPlaneQuota{controlPlaneCase: &controlPlaneCase{t: t, world: world}, quota: defaultControlPlaneQuotaSettings()}
		nightly, err := newWorldNightlyCount(world)
		if err != nil {
			t.Fatal(err)
		}
		defer nightly.close()
		stored, err := quota.awaitStoredReconciled(ctx, network, nightly)
		if err != nil {
			t.Fatal(err)
		}
		limit := stored + 1
		liftLimit, err := worldSetNetworkLimit(ctx, network.NetworkId, "storage", limit)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if liftLimit != nil {
				liftLimit()
			}
		}()
		if err := worldReconcileSidecarCounters(ctx, quota.quota.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		if refusal, err := worldStorageOverLimit(ctx, network.NetworkId); err != nil || refusal != nil {
			t.Fatalf("the Pro network must begin below its fixture storage cap: %+v, %v", refusal, err)
		}
		if result := userStore3AppWrite(ctx, t, app, companion, "fills-cap.txt", strings.Repeat("Dana's budget\n", 1800), "on"); !result.Ok {
			t.Fatalf("the real write under the cap did not succeed: %+v", result)
		}
		listedAt, refusal, err := quota.awaitStorageListed(ctx, network, true)
		if err != nil || refusal == nil || refusal.LimitKey != "storage" || refusal.Limit != limit ||
			refusal.Used < limit || refusal.Upgrade || refusal.RetryAfterMs != 0 {
			t.Fatalf("the fixture did not reach the exact Pro storage cap %d: %+v, %v", limit, refusal, err)
		}
		refusedPath := userStore3RequireAppQuota(ctx, t, app, companion, listedAt, quota.quota)

		// The next native import has its own journal. Quota stops its
		// first unpublished update to the already imported prefix.
		args := []string{"evs", "import", repoId.String(), resumeSource, "refs/heads/main", "--target=" + string(branch)}
		userStore3RequireNativeQuota(ctx, t, world, origin, native, repoId, key, limit, args)
		unfinished := userStore3Native(t, ctx, native, "evs", "status", repoId.String())
		importId := userStore3Unfinished(t, unfinished, string(branch), prefix)
		userStore3SignedHead(ctx, t, archived, branch, first, prefixNote)
		qualification.checkImport(ctx, t, world, userStore3AtQuota, readerCore, archived, branch, first, prefixNote)

		partial := filepath.Join(t.TempDir(), "partial.git")
		userStore3Export(t, ctx, native, reader, repoId, branch, source, prefixRef, partial, prefix)
		lfsPath := filepath.Join(t.TempDir(), userStoreImportArchive)
		if err := os.WriteFile(lfsPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lfs.DownloadFile(ctx, oid, lfsPath); err != nil {
			t.Fatalf("a second device could not read the LFS object at the storage cap: %v", err)
		}
		if hash, size := userStoreImportDigest(t, lfsPath); hash != oid.String() || size != fileBytes {
			t.Fatalf("LFS at quota returned %s and %d bytes", hash, size)
		}

		other := reader.evs.Repo(companionId)
		if _, err := other.Write(ctx, &sidecar.EvsWriteArgs{Path: disposable, Remove: true}); err != nil {
			t.Fatalf("the real limit refused removal of an existing versionless file: %v", err)
		}
		for _, path := range []string{disposable, refusedPath} {
			var body bytes.Buffer
			if _, err := other.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
				t.Fatalf("%q did not remain absent at the limit: %v", path, err)
			}
		}
		atLimit, err := quota.awaitStoredReconciled(ctx, network, nightly)
		if err != nil || atLimit < limit {
			t.Fatalf("the quota ledger did not match stored objects at the limit %d: %d (%v)", limit, atLimit, err)
		}
		t.Logf("native Git export and the independent LFS read survived quota at %d bytes with cap %d, and the versionless removal succeeded", atLimit, limit)

		liftLimit()
		liftLimit = nil
		if err := worldReconcileSidecarCounters(ctx, quota.quota.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		clearedAt, _, err := quota.awaitStorageListed(ctx, network, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := controlPlaneAwait(ctx, quota.quota.StoredSettleTimeout, quota.quota.StorageTryInterval, func() (bool, error) {
			result := userStore3AppWrite(ctx, t, app, companion, "capacity-restored.txt", "storage is available", "on")
			if result.Ok {
				return true, nil
			}
			if result.Code != "EVS_QUOTA_LIMIT" || time.Since(clearedAt) >= quota.quota.StorageGateBound {
				return false, fmt.Errorf("the app did not regain storage: %+v", result)
			}
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
		resumed := userStore3Native(t, ctx, native, args...)
		if !strings.Contains(resumed, "import "+importId+": 1 push(es), the target at "+tip) {
			t.Fatalf("the native CLI did not finish the same import at %s: %s", tip, resumed)
		}
		accepted := userStore3Accepted(t, origin, key, 2)
		if accepted[0].pushId != first.pushId || accepted[0].statementHash != first.statementHash || accepted[1].pushId == first.pushId {
			t.Fatalf("the import changed or replayed its accepted prefix: %+v", accepted)
		}
		prefixAttempts := 0
		for _, attempt := range origin.since(0) {
			if attempt.key == key && attempt.pushId == first.pushId {
				prefixAttempts++
			}
		}
		if prefixAttempts != 1 {
			t.Fatalf("the first committed prefix was submitted %d times", prefixAttempts)
		}
		tipNote := userStoreImportNote(len(commits) - 1)
		userStore3SignedHead(ctx, t, archived, branch, accepted[1], tipNote)
		qualification.checkImport(ctx, t, world, userStore3AfterResume, readerCore, archived, branch, accepted[1], tipNote)
		if status := userStore3Native(t, ctx, native, "evs", "status", repoId.String()); strings.Contains(status, "unfinished import ") {
			t.Fatalf("the native import left an unfinished journal: %s", status)
		}
		full := filepath.Join(t.TempDir(), "complete.git")
		userStore3Export(t, ctx, native, reader, repoId, branch, source, "refs/heads/main", full, tip)
		if _, err := quota.awaitStoredReconciled(ctx, network, nightly); err != nil {
			t.Fatal(err)
		}
		t.Logf("native import %s resumed at %s with one new signed owned-ref update", importId, tip)

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "imported note", strings.TrimSpace(tipNote))
		log := reader.run("-C", full, "log", "--format=%an %s", sidecar.EvsGitRefOfName(branch))
		closing.Screens().Showed("reader", "exported log", log)
		closing.Screens().Says("reader", "exported log", strings.TrimSpace(tipNote), strings.TrimSpace(userStoreImportNote(0)))
		closing.Screens().Showed("laptop", "import at the cap", unfinished)
		closing.Screens().Says("laptop", "import at the cap", "unfinished import ")
		effects := closing.Effects()
		effects.Did("import push", "version 1")
		effects.Did("import push", "version 2")
		effects.Read("import push", func(ctx context.Context) ([]string, error) {
			history, err := archived.History(ctx, &sidecar.EvsReadArgs{RefName: branch, Path: "notes.txt", Fresh: true})
			if err != nil {
				return nil, err
			}
			keys := []string{}
			for _, version := range history.Versions {
				keys = append(keys, fmt.Sprintf("version %d", version.Version))
			}
			return keys, nil
		})
		companionFiles := reader.evs.Repo(companionId)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				owner.Sidecar().Identity().SidecarId: "first device", readerCore.Identity().SidecarId: "reader",
				phone.app.Core().Identity().SidecarId: "phone", binding.SidecarId: "laptop",
			},
			files: []*caseRepoFile{
				{repo: companionFiles, path: "fills-cap.txt", versions: []*caseFileWrite{{"phone", len("Dana's budget\n") * 1800}}},
				{repo: companionFiles, path: "capacity-restored.txt", versions: []*caseFileWrite{{"phone", int(fileBytes)}}},
			},
			statements: []string{
				"sidecar_admit by first device", "sidecar_admit by first device", "repo_create by phone", "repo_grant by first device",
				"repo_create by phone", "repo_grant by first device", "sidecar_admit by first device", "repo_admin by first device",
			},
		})
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.finish(t, world)
		}
	})
}

const (
	userStore3AfterPrefix = "after the initial signed prefix"
	userStore3AtQuota     = "while the import journal waits at the storage cap"
	userStore3AfterResume = "after the resumed signed tip"
)

// The runner seed selects which already acknowledged import version the reader checks.
type userStore3Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
	completed  bool
}

// An exact private replay can still run independently of the schedule.
func readUserStore3Qualification(t testing.TB) *userStore3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("STORE-3 scheduled runs require the hosted stack, an explicit chaos mode and a decimal seed")
	}
	checkpoints := [...]string{userStore3AfterPrefix, userStore3AtQuota, userStore3AfterResume}
	return &userStore3Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// An independent admitted reader witnesses the outage and verifies the same
// signed owned-ref head once the private EVS restarts on its existing stores.
func (self *userStore3Qualification) checkImport(ctx context.Context, t testing.TB, world *World, checkpoint string,
	reader *sidecar.Sidecar, repo *sidecar.EvsRepo, branch []byte, push userStore5Push, note string,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	identity := reader.Identity()
	if self.verified || identity == nil || !reader.Admitted() || identity.SidecarId == push.key.signerId {
		t.Fatal("the STORE-3 checkpoint needs its own admitted reader independent of the native importer")
	}
	verify := func() {
		t.Helper()
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		userStore3SignedHead(step, t, repo, branch, push, note)
	}
	verify()
	if self.chaos {
		evs := world.Block(WorldBlockEvs)
		if evs == nil || evs.RunCount() != 1 {
			t.Fatal("the STORE-3 checkpoint needs the original private EVS service")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop private EVS for the selected STORE-3 checkpoint: %v", err)
		}
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		var body bytes.Buffer
		info, err := repo.ReadHead(step, &sidecar.EvsReadArgs{RefName: branch, Path: "notes.txt", Fresh: true, Provenance: true}, &body)
		cancel()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if info != nil || body.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("the independent reader did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("private EVS changed before the independent reader observed its outage")
		}
		t.Logf("STORE-3 independent reader observed a retryable EVS 503 with zero bytes %s", checkpoint)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restore private EVS on its existing stores: %v", err)
		}
		if evs.RunCount() != 2 {
			t.Fatal("private EVS did not start exactly one new run")
		}
		verify()
		self.faults++
	}
	t.Logf("STORE-3 independent reader verified the same signed import %s", checkpoint)
	self.verified = true
}

// The selected read must finish within the original native import journey.
func (self *userStore3Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm, sockets := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(WorldBlockSockets)
	if !self.verified || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 || sockets == nil || sockets.RunCount() != 1 {
		t.Fatalf("STORE-3 selected read completed=%t with %d verified EVS outages, expected %d and the original GKM and sockets runs",
			self.verified, self.faults, wantFaults)
	}
	self.completed = true
}

// The stock runner receives a receipt only after the journey and cleanup pass.
func (self *userStore3Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("STORE-3 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"STORE-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// Keep the proven private TLS ingress and replace only its un-enrolled
// export-only process. Native import needs a disk-backed daemon and system
// Git. Use the same isolated key-file setup as the returning-laptop fixture.
func startUserStore3DiskDaemon(ctx context.Context, t testing.TB, ingressProfile *s5NativeUr) (*s5NativeUr, string) {
	t.Helper()
	ingressProfile.close()
	stateHome := filepath.Join(ingressProfile.dir, "disk-state")
	state := filepath.Join(stateHome, "ur", "s5")
	environment := slices.DeleteFunc(slices.Clone(ingressProfile.env), func(entry string) bool {
		return strings.HasPrefix(entry, "XDG_STATE_HOME=")
	})
	profile := &s5NativeUr{
		binary: ingressProfile.binary,
		dir:    ingressProfile.dir,
		env: append(environment, "HOME="+t.TempDir(), "XDG_STATE_HOME="+stateHome,
			"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(ingressProfile.dir, "no-session-bus")),
	}
	settings := sidecar.DefaultSidecarSettings()
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	if err := hosts.ApplyServiceUrls(settings); err != nil {
		t.Fatal(err)
	}
	const pass = "Dana's private import fixture pass"
	initUserStartReturnPass(t, ctx, state, settings, pass)
	native := startUserStartSelectionDaemon(ctx, t, profile)
	t.Cleanup(native.close)
	if err := native.waitReady(ctx); err != nil {
		t.Fatalf("the disk-backed native daemon did not start: %v", err)
	}
	// the key file holds the key, so no pass is asked (DESIGN.md 5.9)
	if err := userStartReturnTerminal(ctx, native, []string{"unlock"}); err != nil {
		t.Fatalf("unlock the private import keychain: %v", err)
	}
	return native, state
}

func userStore3RepoId(t testing.TB, id *sdk.Id) sidecar.Id {
	t.Helper()
	repoId, err := sidecar.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return repoId
}

// Only the native device's uploads for this repository are observed. The
// normal origin authenticates and judges every request. Quota answers one
// of the history segment PUTs before a target statement can reach /push.
func userStore3RequireNativeQuota(ctx context.Context, t testing.TB, world *World, origin *userStore5Origin,
	native *s5NativeUr, repoId sidecar.Id, key userStore5PushKey, limit int64, args []string) {
	t.Helper()
	type upload struct {
		pushId    sidecar.Id
		segment   string
		status    int
		refusal   *protocol.EvsRefusalReply
		decodeErr error
	}
	var stateLock sync.Mutex
	var uploads []upload
	prefix := "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/segments/"
	witness := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		segment, onRepo := strings.CutPrefix(request.URL.Path, prefix)
		claims := evsConcurrencyBearerClaims(request)
		if request.Method != http.MethodPut || !onRepo || claims == nil || claims.SidecarId != key.signerId.String() {
			origin.ServeHTTP(w, request)
			return
		}
		segmentId, segmentErr := hex.DecodeString(segment)
		pushId, pushErr := sidecar.ParseId(request.URL.Query().Get("push"))
		if segmentErr != nil || len(segmentId) != sha256.Size || pushErr != nil || pushId == (sidecar.Id{}) {
			origin.ServeHTTP(w, request)
			return
		}
		recorder := httptest.NewRecorder()
		origin.ServeHTTP(recorder, request)
		if recorder.Code == http.StatusForbidden || recorder.Code == http.StatusOK {
			result := upload{pushId: pushId, segment: segment, status: recorder.Code}
			if recorder.Code == http.StatusForbidden {
				result.refusal = &protocol.EvsRefusalReply{}
				result.decodeErr = proto.Unmarshal(recorder.Body.Bytes(), result.refusal)
			}
			stateLock.Lock()
			uploads = append(uploads, result)
			stateLock.Unlock()
		}
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(recorder.Code)
		w.Write(recorder.Body.Bytes())
	})
	api, service := world.T3().Api(), world.Block(WorldBlockEvs).service
	serve := func(handler http.Handler) {
		t.Helper()
		if err := api.ServeService(service, nil); err != nil {
			t.Fatal(err)
		}
		if err := api.ServeService(service, handler); err != nil {
			t.Fatal(err)
		}
	}
	serve(witness)
	defer serve(origin)
	before := origin.cursor()
	if output, err := native.run(ctx, args...); err == nil ||
		!strings.Contains(output, "evs refused: 403 EVS_REFUSAL_QUOTA_LIMIT") {
		t.Fatalf("the native import did not report the real storage refusal: %v\n%s", err, output)
	}
	stateLock.Lock()
	observed := slices.Clone(uploads)
	stateLock.Unlock()
	if len(observed) == 0 {
		t.Fatal("the private origin did not see the native import's storage refusal")
	}
	for _, result := range observed {
		quota := result.refusal.GetQuota()
		if result.status != http.StatusForbidden || result.decodeErr != nil ||
			result.refusal.GetCode() != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT ||
			quota == nil || quota.GetLimitKey() != "storage" || quota.GetLimit() != limit ||
			quota.GetUsed() < limit || quota.GetUpgrade() || quota.GetRetryAfterMs() != 0 || result.refusal.GetRetryAfterMs() != 0 {
			t.Fatalf("native history segment %s for push %s returned %d with quota %+v (%v)", result.segment,
				result.pushId, result.status, quota, result.decodeErr)
		}
	}
	for _, push := range origin.since(before) {
		if push.key.refId == key.refId {
			t.Fatalf("the native target push reached EVS after its history upload was refused: %+v", push)
		}
	}
	t.Logf("the real EVS handler refused %d native history segment attempted uploads before any target submission", len(observed))
}

func userStore3Native(t testing.TB, ctx context.Context, native *s5NativeUr, args ...string) string {
	t.Helper()
	output, err := native.run(ctx, args...)
	if err != nil {
		t.Fatalf("native ur %s: %v", strings.Join(args[:2], " "), err)
	}
	return output
}

func userStore3AppWrite(ctx context.Context, t testing.TB, app *sdk.SidecarEvs, id *sdk.Id, path, body, versioning string) *sdk.SidecarResult {
	t.Helper()
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	app.Write(id, path, []byte(body), versioning, callback)
	answer := userStoreAwait(ctx, t, "write "+path+" in the app", result)
	if answer == nil {
		t.Fatalf("the storage app returned no result for %q", path)
	}
	return answer
}

func userStore3RequireAppQuota(ctx context.Context, t testing.TB, app *sdk.SidecarEvs, id *sdk.Id, listedAt time.Time, settings *controlPlaneQuotaSettings) string {
	t.Helper()
	next := 0
	var path string
	err := controlPlaneAwait(ctx, settings.StoredSettleTimeout, settings.StorageTryInterval, func() (bool, error) {
		next++
		path = fmt.Sprintf("quota-probe-%d.txt", next)
		result := userStore3AppWrite(ctx, t, app, id, path, "additional stored bytes", "on")
		switch {
		case result.Code == "EVS_QUOTA_LIMIT" && !result.Ok:
			return true, nil
		case !result.Ok || time.Since(listedAt) >= settings.StorageGateBound:
			return false, fmt.Errorf("the app did not surface the typed storage refusal: %+v", result)
		default:
			return false, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func userStore3Unfinished(t testing.TB, status, target, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(status, "\n") {
		if tail, ok := strings.CutPrefix(line, "unfinished import "); ok {
			importId, rest, found := strings.Cut(tail, " into ")
			if _, err := sidecar.ParseEvsImportId(importId); found && err == nil && rest == target+", at "+prefix {
				return importId
			}
		}
	}
	t.Fatalf("native status did not report an unfinished import at the signed prefix %s: %s", prefix, status)
	return ""
}

func userStore3Accepted(t testing.TB, origin *userStore5Origin, key userStore5PushKey, want int) []userStore5Push {
	t.Helper()
	var accepted []userStore5Push
	for _, push := range origin.since(0) {
		if push.key.refId != key.refId || push.status != http.StatusOK {
			continue
		}
		if push.key != key || push.pushId == (sidecar.Id{}) || push.version != uint64(len(accepted)+1) {
			t.Fatalf("unexpected successful native push: %+v", push)
		}
		accepted = append(accepted, push)
	}
	if len(accepted) != want {
		t.Fatalf("the origin counted %d successful on-ref pushes, want %d", len(accepted), want)
	}
	return accepted
}

func userStore3SignedHead(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, branch []byte, push userStore5Push, note string) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: branch, Path: "notes.txt", Fresh: true, Provenance: true}, &body)
	if err != nil || info == nil || body.String() != note || info.RefId != push.key.refId ||
		info.PushId != push.pushId || info.SignerSidecarId != push.key.signerId ||
		info.HeadVersion != push.version || info.CommitVersion != push.version || info.Provenance == nil || !info.Provenance.Imported {
		t.Fatalf("the independent EVS reader did not verify the native version %d: %+v, %v", push.version, info, err)
	}
}

func userStore3Export(t testing.TB, ctx context.Context, native *s5NativeUr, reader *userStoreGitDevice, id sidecar.Id, branch []byte, source, sourceRef, destination, tip string) {
	t.Helper()
	if report := userStore3Native(t, ctx, native, "evs", "export", id.String(), destination, "--ref="+string(branch)); strings.Contains(report, " refused:") {
		t.Fatalf("native export refused a signed version: %s", report)
	}
	gitRef := sidecar.EvsGitRefOfName(branch)
	if got := reader.run("-C", destination, "rev-parse", gitRef); got != tip {
		t.Fatalf("native export tip %s differs from %s", got, tip)
	}
	want := userStoreImportObjects(reader, source, sourceRef)
	if got := userStoreImportObjects(reader, destination, gitRef); !slices.Equal(got, want) {
		t.Fatalf("native export has %d reachable Git objects, source has %d", len(got), len(want))
	}
	const signerFormat = "--format=%H %cn <%ce>"
	if reader.run("-C", destination, "log", signerFormat, gitRef) != reader.run("-C", source, "log", signerFormat, sourceRef) {
		t.Fatal("the native export changed a Git committer")
	}
	reader.run("-C", destination, "fsck", "--strict", "--no-dangling")
}
