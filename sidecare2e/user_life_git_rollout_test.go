//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Roll distinct stock ur Git helper revisions one device at a time while the
// hosted EVS and GKM blocks restart on their stores. A newly admitted app reads
// the signed work after the writer rolls back. The daemon, SDK and hosts use
// the fixture's build and development wire version.
func TestE2eUserLife6(t *testing.T) {
	qualification := readLife6Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runLifeGitHelperRollout(t)
	if qualification == nil {
		return
	}
	if !t.Run("stock-evs-format-one-rollback", TestE2eUserLife6HostedEvsProcessRollback) {
		return
	}
	if !t.Run("stock-evs-format-transition", func(t *testing.T) { runLife6EvsFormatTransition(t, qualification) }) {
		return
	}
	qualification.completed = true
}

type life6Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	completed  bool
	faults     int
}

func readLife6Qualification(t *testing.T) *life6Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "two-versions" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("LIFE-6 scheduling requires the two-versions stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	requireLoopbackOnly(t, "LIFE-6 stock scheduling")
	for _, name := range []string{"UR_LIFE6_OLDER_BINARY", "UR_LIFE6_NEWER_BINARY", "UR_LIFE6_EVS_OLDER_BINARY",
		"UR_LIFE6_EVS_NEWER_BINARY", "UR_LIFE6_EVS_OLDER_SHA256", "UR_LIFE6_EVS_NEWER_SHA256"} {
		if os.Getenv(name) == "" {
			t.Fatalf("LIFE-6 stock scheduling requires the pinned artifact setting %s", name)
		}
	}
	checkpoints := [...]string{life6AfterLegacyWrite, life6AfterFormatActivation, life6AfterFormatRollback}
	return &life6Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

func (self *life6Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.completed || !self.verified || self.faults != wantFaults {
		t.Fatalf("LIFE-6 completed=%t and verified=%t with %d added stock EVS outages, want %d",
			self.completed, self.verified, self.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-6","leg":"stack","variant":"two-versions","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// Rolls the two builds of ur's Git helper over Dana's devices and back again, with evs and gkm restarted between the
// steps, and reads all of the signed work on a device admitted after that.
func runLifeGitHelperRollout(t *testing.T) {
	t.Helper()
	requireUserSdkFixture(t)
	older := os.Getenv("UR_LIFE6_OLDER_BINARY")
	newer := os.Getenv("UR_LIFE6_NEWER_BINARY")
	if older == "" || newer == "" {
		t.Skip("requires UR_LIFE6_OLDER_BINARY and UR_LIFE6_NEWER_BINARY")
	}
	olderDigest, olderRevision := lifeGitHelperDigest(t, older)
	newerDigest, newerRevision := lifeGitHelperDigest(t, newer)
	if olderDigest == newerDigest {
		t.Fatal("the rollout requires two different ur artifacts")
	}
	if olderRevision == "" || newerRevision == "" || olderRevision == newerRevision {
		t.Fatal("the hosted rollout requires ur artifacts with two distinct recorded source revisions")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	closing := newCaseClose(t, "LIFE-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		origin := newUserStoreEvsOrigin(t, world)

		network := userStoreNetwork(ctx, t, world, 2)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		evs := phone.app.GetEvs()
		repo := userStoreCreateRepo(ctx, t, network, evs, "Git helper rollout")
		userStoreCatchUp(ctx, t, phone)
		repoId, err := sidecar.ParseId(repo.String())
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s cannot open the hosted repo: %v", device.Name, err)
			}
		}

		writerBin, readerBin := t.TempDir(), t.TempDir()
		installLifeGitHelper(t, writerBin, older)
		installLifeGitHelper(t, readerBin, newer)
		deviceNames := map[sidecar.Id]string{
			network.Clients[0].Sidecar().Identity().SidecarId: "laptop", network.Clients[1].Sidecar().Identity().SidecarId: "desktop",
			phone.app.Core().Identity().SidecarId: "phone",
		}
		statements := []string{"sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop"}
		writer := newUserStoreGitDevice(ctx, t, network.Clients[0], git, writerBin)
		reader := newUserStoreGitDevice(ctx, t, network.Clients[1], git, readerBin)
		url := "ur://" + writer.label + "/id:" + repo.String()
		writer.run("clone", "--quiet", url, writer.cloneDir)
		reader.run("clone", "--quiet", url, reader.cloneDir)
		writer.mount(repoId, "Rollout writer")

		writerId := network.Clients[0].Sidecar().Identity().SidecarId.String()
		var previousAck int64
		phases := []lifeGitRolloutPhase{
			{writerArtifact: older, readerArtifact: newer, path: "before.txt", body: "data acknowledged before the client upgrade\n"},
			{writerArtifact: newer, readerArtifact: older, path: "during.txt", body: "data acknowledged after the client upgrade\n"},
			{writerArtifact: older, readerArtifact: newer, path: "after.txt", body: "data acknowledged after the client rollback\n"},
		}
		phases = []lifeGitRolloutPhase{
			{writerArtifact: older, readerArtifact: newer, restart: WorldBlockEvs, path: "before.txt", body: "data acknowledged before the EVS restart\n"},
			{writerArtifact: newer, readerArtifact: newer, restart: WorldBlockGkm, path: "writer-upgraded.txt", body: "data acknowledged before the GKM restart\n"},
			{writerArtifact: newer, readerArtifact: older, path: "reader-rolled-back.txt", body: "data acknowledged with the older reader\n"},
			{writerArtifact: older, readerArtifact: older, path: "writer-rolled-back.txt", body: "data acknowledged after the writer rollback\n"},
			{writerArtifact: older, readerArtifact: newer, path: "reader-upgraded.txt", body: "data acknowledged after the reader upgrade\n"},
		}
		for index := range phases {
			phase := &phases[index]
			if index != 0 && phase.writerArtifact != phases[index-1].writerArtifact {
				installLifeGitHelper(t, writerBin, phase.writerArtifact)
			}
			if index != 0 && phase.readerArtifact != phases[index-1].readerArtifact {
				installLifeGitHelper(t, readerBin, phase.readerArtifact)
			}
			phase.commit = writer.commit(phase.path, phase.body, "Write "+phase.path)
			watch := &userStorePushWatch{path: userStorePushPath(repoId), replies: make(chan userStorePushAck, 1)}
			origin.watch.Store(watch)
			writer.git("push", "origin", "HEAD:refs/heads/main")
			select {
			case ack := <-watch.replies:
				if ack.version <= previousAck {
					t.Fatalf("phase %d acknowledged ref version %d after %d", index+1, ack.version, previousAck)
				}
				previousAck = ack.version
				phase.ack = ack.version
			default:
				t.Fatalf("phase %d Git succeeded without an EVS acknowledgement", index+1)
			}
			if phase.restart != "" {
				block := world.Block(phase.restart)
				runs := block.RunCount()
				if err := world.Restart(phase.restart); err != nil {
					world.FailProgress(t, phase.restart+" restart after the acknowledged Git push", err, nil)
				}
				if got := block.RunCount(); got != runs+1 {
					t.Fatalf("%s ran %d times after one restart, want %d", phase.restart, got, runs+1)
				}
				t.Logf("%s restarted on its stores after Git received EVS version %d", phase.restart, phase.ack)
			}
			reader.git("pull", "--ff-only", "origin", "main")
			if got := reader.git("rev-parse", "HEAD"); got != phase.commit {
				t.Fatalf("phase %d read Git tip %s, want %s", index+1, got, phase.commit)
			}
			phase.awaitSignedFile(ctx, t, evs, repo, writerId)
		}
		reader.git("fsck", "--strict")
		latest := &phases[len(phases)-1]
		freshPhone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer freshPhone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), freshPhone.app)
		userStoreCatchUp(ctx, t, freshPhone)
		freshCore := freshPhone.app.Core()
		if freshCore.Identity().SidecarId == phone.app.Core().Identity().SidecarId {
			t.Fatal("the newly admitted SDK device reused the original reader's identity")
		}
		freshEvs := freshCore.EvsClient()
		if freshEvs == nil {
			t.Fatal("the newly admitted SDK device has no authorized EVS client")
		}
		deviceNames[freshCore.Identity().SidecarId] = "new phone"
		statements = append(statements, "sidecar_admit by laptop")
		latest.awaitReadable(ctx, t, freshEvs.Repo(repoId))
		for _, phase := range phases {
			reader.git("merge-base", "--is-ancestor", phase.commit, latest.commit)
			phase.awaitSignedFile(ctx, t, freshPhone.app.GetEvs(), repo, writerId)
		}
		t.Logf("after helper rollback a newly admitted SDK device verified all %d signed files", len(phases))
		for _, phase := range phases {
			file := userFindRead(ctx, t, evs, repo, phase.path, 0)
			if !phase.matchesSignedFile(file, writerId) {
				t.Errorf("the SDK lost or changed %s after rollback", phase.path)
			}
		}
		ownerEvs, err := network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		files := []*caseRepoFile{}
		for _, phase := range phases {
			files = append(files, &caseRepoFile{repo: ownerEvs.Repo(repoId), path: phase.path,
				versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(phase.body)}}})
			lifePlant(world, "phone", phase.path, phase.body)
		}
		closing.expect(&caseNetwork{network: network.T3Network, client: network.Owner().Follower().Client(), deviceNames: deviceNames, files: files, statements: statements})
		closing.finish(ctx, t)
	})
}

type lifeGitRolloutPhase struct {
	writerArtifact string
	readerArtifact string
	restart        string
	path           string
	body           string
	ack            int64
	commit         string
}

// The authorized app can follow its config before GKM delivers the data repo key.
func (self *lifeGitRolloutPhase) awaitReadable(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.path, Fresh: true}, io.Discard)
		if err == nil {
			if file == nil || file.CommitVersion != uint64(self.ack) {
				t.Fatalf("the newly admitted SDK device did not reach acknowledged version %d", self.ack)
			}
			return
		}
		if !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("open the acknowledged file on the newly admitted SDK device: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the newly admitted SDK device did not receive the repo key: %v (%v)", err, ctx.Err())
		case <-poll.C:
		}
	}
}

func (self *lifeGitRolloutPhase) awaitSignedFile(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repo *sdk.Id, writerId string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "SDK readback of "+self.path, func(ctx context.Context) (bool, error) {
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		evs.ReadHead(repo, self.path, callback)
		file := userStoreAwait(ctx, t, "read "+self.path, result)
		if file == nil {
			return false, fmt.Errorf("SDK returned no file")
		}
		if !file.Ok {
			if file.Code == "EVS_NOT_FOUND" {
				return false, nil
			}
			return false, fmt.Errorf("SDK read failed: %s (%s)", file.Message, file.Code)
		}
		if file.CommitVersion < self.ack {
			return false, nil
		}
		if !self.matchesSignedFile(file, writerId) {
			return false, fmt.Errorf("SDK readback differs from the writer's acknowledged commit %d (read %d)", self.ack, file.CommitVersion)
		}
		return true, nil
	})
}

func (self *lifeGitRolloutPhase) matchesSignedFile(file *sdk.SidecarBytes, writerId string) bool {
	return file.CommitVersion == self.ack && string(file.Data) == self.body &&
		file.SignerSidecarId != nil && file.SignerSidecarId.String() == writerId
}

func lifeGitHelperDigest(t *testing.T, path string) ([sha256.Size]byte, string) {
	t.Helper()
	if !filepath.IsAbs(path) {
		t.Fatal("ur artifact paths must be absolute")
	}
	binary, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer binary.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, binary); err != nil {
		t.Fatal(err)
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// ur's program is cli/ur; until the command became a library, it was cli
	if info.Path != "github.com/urnetwork/sidecar/cli/ur" && info.Path != "github.com/urnetwork/sidecar/cli" {
		t.Fatalf("%s is built from %s, want the ur CLI", path, info.Path)
	}
	var revision, modified string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}
	sum := [sha256.Size]byte(digest.Sum(nil))
	t.Logf("ur artifact %s SHA-256 %x revision %q modified %q", path, sum, revision, modified)
	return sum, revision
}

// Git resolves git-remote-ur on PATH. The mounted clone's hook retains the same
// ur path, which follows the selected artifact between phases.
func installLifeGitHelper(t testing.TB, dir string, binary string) {
	t.Helper()
	path := filepath.Join(dir, "ur")
	staged := path + ".next"
	if err := os.Symlink(binary, staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, "git-remote-ur")
	if _, err := os.Lstat(helper); os.IsNotExist(err) {
		if err := os.Symlink("ur", helper); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}
