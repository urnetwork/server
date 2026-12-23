//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One stock EVS block changes its file storage format while two enrolled devices keep their signed repository state.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/evshost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life6AfterLegacyWrite      = "after-legacy-write"
	life6AfterFormatActivation = "after-format-activation"
	life6AfterFormatRollback   = "after-format-rollback"
)

// Exercises the operator's format gate, an ordinary file write that raises one repo, and safe rollback and recovery.
func TestE2eUserLife6HostedEvsFormatTransition(t *testing.T) {
	runLife6EvsFormatTransition(t, nil)
}

func runLife6EvsFormatTransition(t *testing.T, qualification *life6Qualification) {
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
		var clusters []*server.FileClusterConfig
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockGkm}
		settings.EvsInstanceFormat = sidecar.EvsRepoFormat1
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
		start := func(artifact life6EvsArtifact, format uint32, config string) {
			t.Helper()
			phase := block.RunCount() + 1
			if phase > 1 {
				if err := world.Stop(WorldBlockEvs); err != nil {
					t.Fatalf("drain and reap EVS before phase %d: %v", phase, err)
				}
			}
			configHome := filepath.Join(process.home, "config")
			if err := os.WriteFile(filepath.Join(configHome, evshost.BlockConfigFileName), []byte(fmt.Sprintf("instance_format: %d\n", format)), 0o600); err != nil {
				t.Fatalf("set the private EVS block's format: %v", err)
			}
			if err := os.WriteFile(filepath.Join(configHome, "sidecar.yml"), []byte(config), 0o600); err != nil {
				t.Fatalf("set the private EVS block's format gate: %v", err)
			}
			startup := &life6EvsStartupLog{}
			block.run = func(ctx context.Context, listeners *worldBlockListeners) error {
				return process.run(ctx, artifact, listeners, startup)
			}
			if err := world.Start(WorldBlockEvs); err != nil {
				t.Logf("Stock EVS phase %d observed startup stages %v and quota over-limit responses %s.",
					phase, startup.stages(), process.quotaStartup.summary())
				t.Fatalf("start EVS revision %.12s in format %d: %v", artifact.revision, format, err)
			}
			if block.RunCount() != phase || world.Block(WorldBlockGkm).RunCount() != 1 {
				t.Fatalf("phase %d did not replace exactly one EVS process", phase)
			}
		}
		configFor := func(formatGate string, previewNetworkIds []string) string {
			lines := append(append([]string(nil), settings.SidecarYamlLines...), formatGate)
			return worldSidecarYaml(world.urnetworkEdge, settings.Push, settings.AclContractGate, lines)(previewNetworkIds)
		}
		const closedGate = "  format2: {enabled: false, purge: observe, drop: observe}"
		start(older, sidecar.EvsRepoFormat1, configFor(closedGate, nil))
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
		awaitGate := func(open bool) {
			t.Helper()
			for _, client := range []*sidecar.EvsClient{writerEvs, readerEvs} {
				awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the native core's format gate to equal %t", open), func(context.Context) (bool, error) {
					admitted, known := client.Format2Gate()
					return known && admitted == open, nil
				})
			}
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
		targetWriter, targetReader := openRepo()
		controlWriter, controlReader := openRepo()
		if targetWriter.RepoId() == controlWriter.RepoId() {
			t.Fatal("the compatible control must be a separate repository")
		}
		awaitGate(false)
		legacy := writeLife6FormatFile(ctx, t, targetWriter, targetReader, nil, "retained.txt", "retained signed format-one file\n", sidecar.EvsVersioningOn)
		control := writeLife6FormatFile(ctx, t, controlWriter, controlReader, nil, "control.txt", "compatible before activation\n", sidecar.EvsVersioningOn)
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat1)
		verifyLife6FormatFile(ctx, t, targetReader, writer, legacy, legacy.ack.result.Version)
		readLife6EvsAcks(ctx, t, controlReader, writer, []life6EvsAck{control.ack})
		qualification.verifyRead(ctx, t, world, life6AfterLegacyWrite, older, targetReader, writer, legacy)

		// The short ordinary file stages its versionless segment in its format-2 record.
		formatRef := []byte("format-rollout")
		const formatPath, formatText = "versionless.txt", "acknowledged signed format-two file\n"
		res, err := targetWriter.Write(ctx, &sidecar.EvsWriteArgs{
			RefName: formatRef, Path: formatPath, Content: strings.NewReader(formatText), Size: int64(len(formatText)), Versioning: sidecar.EvsVersioningOff,
		})
		if res != nil || !errors.Is(err, sidecar.ErrEvsFormatUnsupported) {
			t.Fatalf("the closed gate did not refuse the versionless write: %v", err)
		}
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat1)
		verifyLife6FormatFile(ctx, t, targetReader, writer, legacy, legacy.ack.result.Version)

		previewNetworkIds := []string{strconv.Quote(network.NetworkId.String())}
		openGate := fmt.Sprintf("  format2: {enabled: true, networks: [%s], purge: observe, drop: observe}", previewNetworkIds[0])
		openConfig := configFor(openGate, previewNetworkIds)
		start(newer, sidecar.EvsRepoFormat2, openConfig)
		closeGate := server.Testing_PushSidecarConfig(openConfig)
		defer func() {
			if closeGate != nil {
				closeGate()
			}
		}()
		awaitGate(true)
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat1)
		activated := writeLife6FormatFile(ctx, t, targetWriter, targetReader, formatRef, formatPath, formatText, sidecar.EvsVersioningOff)
		if activated.refId == legacy.refId || activated.ack.result.Version != 1 {
			t.Fatal("the versionless write did not commit the new named ref's first revision")
		}
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat2)
		verifyLife6FormatFile(ctx, t, targetWriter, writer, activated, activated.ack.result.Version)
		readLife6EvsAcks(ctx, t, controlReader, writer, []life6EvsAck{control.ack})
		t.Log("The operator opened format 2 and the owner committed a versionless file through native EVS.")
		qualification.verifyRead(ctx, t, world, life6AfterFormatActivation, newer, targetReader, writer, activated)

		closeGate()
		closeGate = nil
		awaitGate(false)
		start(older, sidecar.EvsRepoFormat1, configFor(closedGate, previewNetworkIds))
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat2)
		verifyLife6FormatFile(ctx, t, targetReader, writer, legacy, legacy.ack.result.Version)
		var unavailable bytes.Buffer
		file, err := targetReader.ReadHead(ctx, &sidecar.EvsReadArgs{
			RefName: formatRef, Path: formatPath, Fresh: true, MaxByteCount: 1024,
		}, &unavailable)
		refusal, ok := sidecar.EvsErrorOf(err)
		if file != nil || unavailable.Len() != 0 || !ok || refusal.Status != http.StatusConflict ||
			refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_FORMAT_UNSUPPORTED || refusal.NeedsFormat != sidecar.EvsRepoFormat2 {
			t.Fatalf("the old EVS did not report that the staged file needs format 2: %v", err)
		}
		const refusedText = "ordinary edit requested during rollback\n"
		res, err = targetWriter.Write(ctx, &sidecar.EvsWriteArgs{
			Path: legacy.ack.path, Content: strings.NewReader(refusedText), Size: int64(len(refusedText)), Versioning: sidecar.EvsVersioningOn,
		})
		refusal, ok = sidecar.EvsErrorOf(err)
		if res != nil || !ok || refusal.Status != http.StatusServiceUnavailable || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE ||
			refusal.RetryAfter <= 0 || refusal.PushId == nil || *refusal.PushId == (sidecar.Id{}) || refusal.Recorded || refusal.OutcomeUnknown {
			t.Fatalf("the old EVS did not return a certain, unrecorded refusal for the migrated repo's ordinary push: %v", err)
		}
		verifyLife6FormatFile(ctx, t, targetReader, writer, legacy, legacy.ack.result.Version)
		controlNext := writeLife6FormatFile(ctx, t, controlWriter, controlReader, nil, control.ack.path, "compatible during rollback\n", sidecar.EvsVersioningOn)
		if controlNext.ack.result.Version != control.ack.result.Version+1 || controlNext.ack.result.PushId == control.ack.result.PushId {
			t.Fatal("the old EVS did not acknowledge the next signed control revision")
		}
		readLife6EvsAcks(ctx, t, controlReader, writer, []life6EvsAck{control.ack, controlNext.ack})
		t.Log("The old EVS preserved readable data, refused the migrated repo's push, and advanced the separate format-1 repo.")
		qualification.verifyRead(ctx, t, world, life6AfterFormatRollback, older, targetReader, writer, legacy)

		start(newer, sidecar.EvsRepoFormat2, openConfig)
		closeGate = server.Testing_PushSidecarConfig(openConfig)
		awaitGate(true)
		verifyLife6FormatRepo(ctx, t, targetReader, sidecar.EvsRepoFormat2)
		verifyLife6FormatFile(ctx, t, targetReader, writer, legacy, legacy.ack.result.Version)
		verifyLife6FormatFile(ctx, t, targetReader, writer, activated, activated.ack.result.Version)
		next := writeLife6FormatFile(ctx, t, targetWriter, targetReader, formatRef, "recovered.txt", "next signed file after format recovery\n", sidecar.EvsVersioningOff)
		if next.ack.result.Version != activated.ack.result.Version+1 || next.ack.result.PushId == activated.ack.result.PushId {
			t.Fatal("the restored EVS did not acknowledge the next format-2 ref version")
		}
		verifyLife6FormatFile(ctx, t, targetReader, writer, activated, next.ack.result.Version)
		verifyLife6FormatFile(ctx, t, targetReader, writer, next, next.ack.result.Version)
		readLife6EvsAcks(ctx, t, controlReader, writer, []life6EvsAck{control.ack, controlNext.ack})
		// The files of the target's named format-2 ref are verified above; the close reads the default refs.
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
			files: []*caseRepoFile{
				once(targetWriter, legacy.ack.path, legacy.ack.content), once(controlWriter, control.ack.path, control.ack.content, controlNext.ack.content),
			},
			statements: []string{
				"sidecar_admit by writer", "repo_create by writer", "repo_grant by writer", "repo_create by writer", "repo_grant by writer",
			},
			uncounted: life6EvsUncounted,
		})
		closing.finish(ctx, t)
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("drain and reap the restored EVS: %v", err)
		}
		t.Log("The independent reader recovered the exact signed format-2 file and verified the next acknowledged ref version.")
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
