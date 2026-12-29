//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Two enrolled devices keep one repo of versioned and versionless files while the stock EVS under them is replaced by a
// newer release and rolled back.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	life6AfterOlderWrite = "after-older-write"
	life6AfterNewerWrite = "after-newer-write"
	life6AfterRollback   = "after-rollback"
)

func runLife6EvsVersionlessRollback(t *testing.T, qualification *life6Qualification) {
	t.Helper()
	olderPath, newerPath := os.Getenv("UR_LIFE6_EVS_OLDER_BINARY"), os.Getenv("UR_LIFE6_EVS_NEWER_BINARY")
	olderDigest, newerDigest := os.Getenv("UR_LIFE6_EVS_OLDER_SHA256"), os.Getenv("UR_LIFE6_EVS_NEWER_SHA256")
	if olderPath == "" && newerPath == "" && olderDigest == "" && newerDigest == "" {
		t.Skip("requires the two pinned stock EVS binaries and their SHA-256 digests")
	}
	requireLoopbackOnly(t, "the EVS format fixture")
	if olderDigest == newerDigest {
		t.Fatal("the EVS format fixture needs two different binaries")
	}
	closing := newLife6EvsClose(t)
	older := copyLife6EvsArtifact(t, olderPath, olderDigest, life6EvsOlderServer)
	newer := copyLife6EvsArtifact(t, newerPath, newerDigest, life6EvsNewerServer)
	e2eTestEnv().Run(t, func(t testing.TB) {
		useLife6OlderAuthFeatures(t)
		var clusters []*server.FileClusterConfig
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Net = sidecart3.DefaultSettings()
		settings.T3.Net.ObserveFileClusters = func(configs []*server.FileClusterConfig) { clusters = configs }
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		process := newLife6EvsProcessFixture(ctx, t, world, clusters)
		block, err := world.newBlock(WorldBlockEvs)
		if err != nil {
			t.Fatal(err)
		}
		world.blocks = append(world.blocks, block)
		start := func(artifact life6EvsArtifact) {
			t.Helper()
			phase := block.RunCount() + 1
			if phase > 1 {
				if err := world.Stop(WorldBlockEvs); err != nil {
					t.Fatalf("drain and reap EVS before phase %d: %v", phase, err)
				}
			}
			startup := &life6EvsStartupLog{}
			block.run = func(ctx context.Context, listeners *worldBlockListeners) error {
				return process.run(ctx, artifact, listeners, startup)
			}
			if err := world.Start(WorldBlockEvs); err != nil {
				t.Logf("Stock EVS phase %d observed startup stages %v and quota over-limit responses %s.",
					phase, startup.stages(), process.quotaStartup.summary())
				t.Fatalf("start EVS revision %.12s: %v", artifact.revision, err)
			}
			if block.RunCount() != phase || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatalf("phase %d did not replace exactly one EVS process", phase)
			}
		}
		start(older)
		network, err := world.AddNetwork(ctx, "life6-evs-format", 2, func(_ string, settings *sidecar.SidecarSettings) {
			// Keep the native core poll and bound the public unavailable reply's retry window in this fixture.
			settings.ProtocolSettings.SyncRefetchInterval = time.Second
			settings.Evs.PushRetryCount = 2
			settings.Evs.PushRetryMaxWait = time.Second
		})
		if err != nil {
			t.Fatal(err)
		}
		writerDevice, readerDevice := network.Owner(), network.Clients[1]
		writer, reader := writerDevice.Sidecar().Identity(), readerDevice.Sidecar().Identity()
		if writer == nil || reader == nil || writer.SidecarId == reader.SidecarId || writer.ClientId == reader.ClientId {
			t.Fatal("the EVS format test needs independent enrolled writer and reader devices")
		}
		writerEvs, err := writerDevice.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		readerEvs, err := readerDevice.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		openRepo := func() (*sidecar.EvsRepo, *sidecar.EvsRepo) {
			t.Helper()
			repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
			if err != nil {
				t.Fatal(err)
			}
			for _, device := range network.Clients {
				if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
					t.Fatalf("%s did not receive the signed repo generation: %v", device.Name, err)
				}
			}
			return writerEvs.Repo(repoId), readerEvs.Repo(repoId)
		}
		fileWriter, fileReader := openRepo()
		kept := writeLife6FormatFile(ctx, t, fileWriter, fileReader, nil, "retained.txt", "a file whose versions are kept\n", sidecar.EvsVersioningOn)
		// both pinned releases place a repo in format 1, and its first versionless write moves it to format 2 for good
		verifyLife6FormatRepo(ctx, t, fileReader, sidecar.EvsRepoFormat1)
		verifyLife6FormatFile(ctx, t, fileReader, writer, kept, kept.ack.result.Version)
		qualification.verifyRead(ctx, t, world, life6AfterOlderWrite, older, fileReader, writer, kept)

		// The short file stages its versionless segment in its own record, on a ref of its own.
		scratchRef := []byte("scratch")
		start(newer)
		verifyLife6FormatFile(ctx, t, fileReader, writer, kept, kept.ack.result.Version)
		versionless := writeLife6FormatFile(ctx, t, fileWriter, fileReader, scratchRef, "versionless.txt", "a file without versions, by the newer EVS\n", sidecar.EvsVersioningOff)
		if versionless.refId == kept.refId || versionless.ack.result.Version != 1 {
			t.Fatal("the versionless write did not commit the new named ref's first revision")
		}
		verifyLife6FormatRepo(ctx, t, fileReader, sidecar.EvsRepoFormat2)
		verifyLife6FormatFile(ctx, t, fileReader, writer, versionless, versionless.ack.result.Version)
		t.Log("The owner committed a versionless file through the newer EVS.")
		qualification.verifyRead(ctx, t, world, life6AfterNewerWrite, newer, fileReader, writer, versionless)

		start(older)
		verifyLife6FormatRepo(ctx, t, fileReader, sidecar.EvsRepoFormat2)
		verifyLife6FormatFile(ctx, t, fileReader, writer, kept, kept.ack.result.Version)
		verifyLife6FormatFile(ctx, t, fileReader, writer, versionless, versionless.ack.result.Version)
		next := writeLife6FormatFile(ctx, t, fileWriter, fileReader, scratchRef, "next.txt", "a file without versions, after the rollback\n", sidecar.EvsVersioningOff)
		if next.ack.result.Version != versionless.ack.result.Version+1 || next.ack.result.PushId == versionless.ack.result.PushId {
			t.Fatal("the rolled-back EVS did not acknowledge the next ref version")
		}
		verifyLife6FormatFile(ctx, t, fileReader, writer, versionless, next.ack.result.Version)
		verifyLife6FormatFile(ctx, t, fileReader, writer, next, next.ack.result.Version)
		t.Log("The rolled-back EVS served both kinds of file and took the next versionless one.")
		qualification.verifyRead(ctx, t, world, life6AfterRollback, older, fileReader, writer, kept)

		// The files of the named ref are verified above; the close reads the default refs.
		once := func(repo *sidecar.EvsRepo, path string, bodies ...string) *caseRepoFile {
			file := &caseRepoFile{repo: repo, path: path}
			for index, body := range bodies {
				file.versions = append(file.versions, &caseFileWrite{deviceName: "writer", byteCount: len(body)})
				lifePlant(world, "reader", fmt.Sprintf("%s v%d", path, index+1), body)
			}
			return file
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: writerDevice.Follower().Client(),
			deviceNames: map[sidecar.Id]string{writer.SidecarId: "writer", reader.SidecarId: "reader"},
			files:       []*caseRepoFile{once(fileWriter, kept.ack.path, kept.ack.content)},
			statements:  []string{"sidecar_admit by writer", "repo_create by writer", "repo_grant by writer"},
			uncounted:   life6EvsUncounted,
		})
		closing.finish(ctx, t)
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("drain and reap the rolled-back EVS: %v", err)
		}
	})
}

// The enrolled reader follows the same signed file before and after an additional
// outage of whichever pinned EVS revision is running at this point in the rollout.
func (self *life6Qualification) verifyRead(ctx context.Context, t testing.TB, world *World, checkpoint string,
	artifact life6EvsArtifact, reader *sidecar.EvsRepo, writer *sidecar.SidecarIdentity, file life6FormatFile,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	if self.verified {
		t.Fatal("LIFE-6 verified the selected stock EVS checkpoint twice")
	}
	verifyLife6FormatFile(ctx, t, reader, writer, file, file.ack.result.Version)
	pins := reader.Client().Pins()
	before, pinned, err := pins.Pin(reader.RepoId(), file.refId)
	if err != nil || !pinned || before == nil || before.Version != file.ack.result.Version || before.Chain == ([sha256.Size]byte{}) {
		t.Fatalf("LIFE-6 %s could not pin the original signed ref head: %v", checkpoint, err)
	}
	version, chain := before.Version, before.Chain
	t.Logf("LIFE-6 %s independent reader verified the signed file at ref version %d on stock EVS %.12s", checkpoint, version, artifact.revision)
	if !self.chaos {
		self.verified = true
		return
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	evsRuns, gkmRuns := evs.RunCount(), gkm.RunCount()
	if _, ready := evs.Status(); !ready || gkmRuns != 1 {
		t.Fatal("LIFE-6 requires the running stock EVS revision and the original GKM run")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("LIFE-6 %s did not stop and reap its stock EVS: %v", checkpoint, err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	var body bytes.Buffer
	head, err := reader.ReadHead(readCtx, &sidecar.EvsReadArgs{RefName: file.refName, Path: file.ack.path,
		Fresh: true, MaxByteCount: 1024}, &body)
	cancel()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if head != nil || body.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("LIFE-6 %s expected a retryable EVS 503 with no file or bytes: %v", checkpoint, err)
	}
	if _, ready := evs.Status(); ready || evs.RunCount() != evsRuns {
		t.Fatalf("LIFE-6 %s observed the read while stock EVS should be stopped", checkpoint)
	}
	if _, ready := gkm.Status(); !ready || gkm.RunCount() != gkmRuns {
		t.Fatalf("LIFE-6 %s did not keep the original GKM run available", checkpoint)
	}
	t.Logf("LIFE-6 %s witnessed one retryable stock EVS 503 with no file or bytes", checkpoint)
	// The block still uses the same stock artifact, configuration and stores.
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("LIFE-6 %s did not restart stock EVS %.12s: %v", checkpoint, artifact.revision, err)
	}
	if evs.RunCount() != evsRuns+1 || gkm.RunCount() != gkmRuns {
		t.Fatalf("LIFE-6 %s did not replace exactly the interrupted stock EVS run", checkpoint)
	}
	verifyLife6FormatFile(ctx, t, reader, writer, file, version)
	recovered, pinned, err := pins.Pin(reader.RepoId(), file.refId)
	if err != nil || !pinned || recovered == nil || recovered.Version != version || recovered.Chain != chain {
		t.Fatalf("LIFE-6 %s did not recover the same signed ref head: %v", checkpoint, err)
	}
	self.faults++
	self.verified = true
	t.Logf("LIFE-6 %s recovered the same signed ref, history and file from stock EVS %.12s", checkpoint, artifact.revision)
}

// Binds the acknowledged file to the independently derived ref, its expected format and its content.
type life6FormatFile struct {
	ack        life6EvsAck
	refName    []byte
	refId      sidecar.Id
	versioning uint32
}

// Uses the normal enrolled writer, then derives the ref separately from the reader's verified key.
func writeLife6FormatFile(ctx context.Context, t testing.TB, writer, reader *sidecar.EvsRepo, refName []byte, path, text, versioning string) life6FormatFile {
	t.Helper()
	result, err := writer.Write(ctx, &sidecar.EvsWriteArgs{
		RefName: refName, Path: path, Content: strings.NewReader(text), Size: int64(len(text)), Versioning: versioning,
	})
	if err != nil || result == nil || result.PushId == (sidecar.Id{}) || result.PathVersion == 0 || result.Version == 0 {
		t.Fatalf("ordinary EVS write of %s: %v", path, err)
	}
	refId, err := reader.RefIdOf(ctx, refName)
	if err != nil || refId == (sidecar.Id{}) {
		t.Fatalf("derive the file's ref from the reader's key: %v", err)
	}
	wantVersioning := protocol.EvsVersioning_EVS_VERSIONING_KEPT
	if versioning == sidecar.EvsVersioningOff {
		wantVersioning = protocol.EvsVersioning_EVS_VERSIONING_VERSIONLESS
	}
	return life6FormatFile{
		ack:     life6EvsAck{path: path, content: text, result: *result},
		refName: refName, refId: refId, versioning: uint32(wantVersioning),
	}
}

// Reads the durable repo format on the public EVS route.
func verifyLife6FormatRepo(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, format uint32) {
	t.Helper()
	refs, err := reader.ListRefs(ctx, nil)
	if err != nil || refs == nil || refs.Format != format {
		t.Fatalf("the repository did not report format %d: %v", format, err)
	}
}

// Checks the acknowledged signed version and complete single-version path history against exact plaintext.
func verifyLife6FormatFile(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, writer *sidecar.SidecarIdentity, file life6FormatFile, headVersion uint64) {
	t.Helper()
	during, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	args := &sidecar.EvsReadArgs{RefName: file.refName, Path: file.ack.path, Fresh: true, MaxByteCount: 1024}
	var body bytes.Buffer
	head, err := reader.ReadHead(during, args, &body)
	ack := file.ack.result
	if err != nil || head == nil || head.RefId != file.refId || head.HeadVersion != headVersion || head.Version != ack.PathVersion ||
		head.CommitVersion != ack.Version || head.PushId != ack.PushId || head.SignerSidecarId != writer.SidecarId ||
		head.ClientId != writer.ClientId || head.Versioning != file.versioning || body.String() != file.ack.content {
		t.Fatalf("the reader did not verify the acknowledged signed %s bytes: %v", file.ack.path, err)
	}
	history, err := reader.History(during, args)
	if err != nil || history == nil || history.RefId != file.refId || history.HeadVersion != headVersion ||
		!history.Whole || history.BelowUnknown || len(history.Versions) != 1 {
		t.Fatalf("the reader did not verify the complete history of %s: %v", file.ack.path, err)
	}
	version := history.Versions[0]
	if version == nil || version.Removed || version.Ignored || version.Version != ack.PathVersion ||
		version.CommitVersion != ack.Version || version.PushId != ack.PushId || version.SignerSidecarId != writer.SidecarId ||
		version.ClientId != writer.ClientId || version.Versioning != file.versioning {
		t.Fatalf("the signed %s history did not match the acknowledged version", file.ack.path)
	}
}
