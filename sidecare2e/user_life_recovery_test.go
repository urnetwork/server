//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// After the private repo restore, its returning mirror appends a signed
// revision, and two other devices verify the continued history.
func TestE2eUserLife5(t *testing.T) {
	qualification := readUserLife5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserLife5HostedRepoReseed(t, true, qualification)
}

// The hosted repo control restores from the operator-selected mirror after
// comparing two verified heads in the private fixture.
func TestE2eUserLife5HostedRepoReseed(t *testing.T) {
	runUserLife5HostedRepoReseed(t, false, nil)
}

func runUserLife5HostedRepoReseed(t *testing.T, verifyContinuation bool, qualification *userLife5Qualification) {
	t.Helper()
	closing := newCaseClose(t, "LIFE-5", nil)
	closing.leaveOut("the case stops evs and takes the repo's objects away under its devices, and both sides say so in their logs", sidecartest.CaseCheckSurprises)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.EvsInstanceFormat = sidecar.EvsRepoFormat1
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()

		network, err := world.AddNetwork(ctx, "recovery", 3, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare the hosted plan: %v", err)
		}
		repoID, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		writer := network.Owner()
		writerID := writer.Sidecar().Identity().SidecarId
		primary := evsFileModeEvs(t, writer)
		peer := network.Clients[1]
		otherMirror := evsFileModeEvs(t, peer)
		verifier := evsFileModeEvs(t, network.Clients[2])
		repo := primary.Repo(repoID)

		segment := make([]byte, 192<<10)
		payload := rand.NewChaCha8([32]byte{5, 19, 10})
		if _, err := payload.Read(segment); err != nil {
			t.Fatal(err)
		}
		const journal = "journal.txt"
		const attachment = "attachment.bin"
		const resumed = "after.txt"
		inline := []byte("an earlier signed entry\n")
		inlineAck := writeLifeRecoveryFile(t, ctx, repo, journal, inline)
		segmentAck := writeLifeRecoveryFile(t, ctx, repo, attachment, segment)
		before := readLifeRecoveryFile(t, ctx, repo, attachment, segment, segmentAck, writerID)
		refID := before.RefId
		if inlineAck.Version >= segmentAck.Version {
			t.Fatal("the two writes did not advance the signed ref")
		}

		var trustedHead *sidecar.EvsMirrorRef
		for _, device := range []*sidecar.EvsClient{primary, otherMirror} {
			mirror, err := sidecar.NewEvsMirror(device, repoID, nil)
			if err != nil {
				t.Fatal(err)
			}
			head, _ := syncLifeRecoveryMirror(t, ctx, mirror, refID, segmentAck.Version)
			if trustedHead != nil && trustedHead.Chain != head.Chain {
				t.Fatal("the independent signed mirrors disagree")
			}
			trustedHead = head
		}
		if verifyContinuation {
			pin, pinned, err := otherMirror.Pins().Pin(repoID, refID)
			if err != nil || !pinned || pin == nil || pin.Version != trustedHead.Version || pin.Chain != trustedHead.Chain {
				t.Fatalf("the returning device did not pin the pre-loss signed head: %+v, %v", pin, err)
			}
			// A mirror can verify sealed objects before its device receives the repo key.
			writerKey, err := writer.Gkm.CurrentRepoKey(ctx, repoID)
			if err != nil || writerKey == nil {
				t.Fatalf("check the writer's repo generation: %v", err)
			}
			peerKey, err := worldKeysAwaitGeneration(ctx, peer, repoID, writerKey.Generation(), defaultWorldKeysSettings())
			if err != nil {
				t.Fatalf("the returning device did not receive its authorized repo key: %v", err)
			}
			if peerKey.Generation() != writerKey.Generation() || !bytes.Equal(peerKey.Commitment(), writerKey.Commitment()) {
				t.Fatal("the two mirrors disagree on the pre-loss repo generation")
			}
		}

		if _, pinned, err := verifier.Pins().Pin(repoID, refID); err != nil || pinned {
			t.Fatalf("the independent verifier already holds a repo pin (pinned=%t): %v", pinned, err)
		}
		host := world.T3().Host()
		first, err := host.Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		placement, err := sidecar.ReadEvsRepoPlace(ctx, first, repoID)
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := host.Blobs.Cluster(placement.ClusterId)
		if err != nil {
			t.Fatal(err)
		}
		segments, err := host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		repoKey := sidecar.EvsKeyId(repoID) + "/"
		if removed := clearLifeRecoveryObjects(t, ctx, metadata, evsservice.HeadRepoPrefix(repoID)); removed != 1 {
			t.Fatalf("the loss removed %d heads from the test repo, want one", removed)
		}
		logPages := clearLifeRecoveryObjects(t, ctx, metadata, "log/"+repoKey)
		indexRows := clearLifeRecoveryObjects(t, ctx, metadata, "idx/"+repoKey)
		slots := clearLifeRecoveryObjects(t, ctx, metadata, "slot/"+repoKey)
		t.Logf("the cut removed the signed head, %d log pages, %d index rows and %d key slots", logPages, indexRows, slots)
		lostSegments := clearLifeRecoveryObjects(t, ctx, segments, "seg/"+repoKey)
		if lostSegments == 0 {
			t.Fatal("the loss removed no encrypted segments")
		}
		for _, key := range []string{evsservice.HeadCacheKey(repoID), evsservice.PushSequenceKey(repoID)} {
			if err := host.Redis.Delete(ctx, []string{key}); err != nil {
				t.Fatal(err)
			}
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}

		recovered := verifier.Repo(repoID)
		var absent bytes.Buffer
		info, err := recovered.ReadHead(ctx, &sidecar.EvsReadArgs{Path: attachment, RefId: &refID, Fresh: true}, &absent)
		if !errors.Is(err, sidecar.ErrEvsPathAbsent) || info != nil || absent.Len() != 0 {
			t.Fatalf("the restarted service did not confirm the attachment was absent: %+v, %v", info, err)
		}

		// Restore holds ordinary OAuth exchange scopes. Use the real gate
		// only after normal writes, mirrors, and the cold absent read.
		result, err := func() (*sidecar.EvsReseedResult, error) {
			lines := append(slices.Clone(settings.SidecarYamlLines), "  reseed: true")
			yaml := worldSidecarYaml(world.urnetworkEdge, settings.Push, settings.AclContractGate, lines)
			defer server.Testing_PushSidecarConfig(yaml([]string{strconv.Quote(network.NetworkId.String())}))()
			if err := world.Restart(WorldBlockEvs); err != nil {
				return nil, err
			}
			return repo.Reseed(ctx, &sidecar.EvsReseedArgs{IncidentId: []byte("life5-hosted-evs"), SignReseed: true})
		}()
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if err != nil || result == nil || !result.Whole() || len(result.Refs) != 1 {
			t.Fatalf("reseed from the enrolled device: %+v, %v", result, err)
		}
		returned := result.Refs[0]
		if !returned.Filed || returned.RefId != refID || returned.Version != trustedHead.Version || returned.Chain != trustedHead.Chain {
			t.Fatalf("reseed did not return the agreed signed head: %+v", returned)
		}
		if result.SegmentCount < lostSegments {
			t.Fatalf("reseed returned %d segments after %d encrypted segments were lost", result.SegmentCount, lostSegments)
		}

		// This enrolled verifier had no successful read or mirror before the restore.
		qualification.read(t, ctx, world, life5RestoredJournal, recovered, journal, inline, inlineAck, writerID)
		qualification.read(t, ctx, world, life5RestoredAttachment, recovered, attachment, segment, segmentAck, writerID)
		pin, pinned, err := verifier.Pins().Pin(repoID, refID)
		if err != nil || !pinned || pin.Version != trustedHead.Version || pin.Chain != trustedHead.Chain {
			t.Fatalf("the verifier did not pin the original signed chain: %+v, %v", pin, err)
		}

		extended := []byte("written after the reseed\n")
		extension := writeLifeRecoveryFile(t, ctx, repo, resumed, extended)
		if extension.Version != segmentAck.Version+1 {
			t.Fatalf("the first post-recovery write committed at %d, want %d", extension.Version, segmentAck.Version+1)
		}
		qualification.read(t, ctx, world, life5FirstNewRevision, recovered, resumed, extended, extension, writerID)
		t.Logf("two mirrors agreed at ref version %d; recovered %d encrypted segments and extended the verified ref to %d", trustedHead.Version, lostSegments, extension.Version)
		finish := func(journalVersions ...*caseFileWrite) {
			names := map[sidecar.Id]string{}
			for index, name := range []string{"writer", "returning device", "verifier"} {
				names[network.Clients[index].Sidecar().Identity().SidecarId] = name
			}
			one := func(path string, content []byte) *caseRepoFile {
				return &caseRepoFile{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: "writer", byteCount: len(content)}}}
			}
			entries := one(journal, inline)
			entries.versions = append(entries.versions, journalVersions...)
			closing.expect(&caseNetwork{
				network: network.T3Network, client: writer.Follower().Client(), deviceNames: names,
				files:      []*caseRepoFile{entries, one(attachment, segment), one(resumed, extended)},
				statements: []string{"sidecar_admit by writer", "sidecar_admit by writer", "repo_create by writer", "repo_grant by writer"},
			})
			lifePlant(world, "verifier", "the journal", string(inline))
			lifePlant(world, "verifier", "the write after the re-seed", string(extended))
			closing.finish(ctx, t)
		}
		if !verifyContinuation {
			finish()
			return
		}

		returning := otherMirror.Repo(repoID)
		readLifeRecoveryFile(t, ctx, returning, resumed, extended, extension, writerID)
		peerId := peer.Sidecar().Identity().SidecarId
		verifierId := network.Clients[2].Sidecar().Identity().SidecarId
		if peerId == writerID || verifierId == writerID || verifierId == peerId {
			t.Fatal("the reseed witnesses must be independently enrolled devices")
		}
		revision := []byte("journal continued by the returning device\n")
		peerAck := writeLifeRecoveryFile(t, ctx, returning, journal, revision)
		if peerAck.Version != extension.Version+1 || peerAck.PathVersion <= inlineAck.PathVersion {
			t.Fatalf("the returning device did not extend the recovered journal: %+v", peerAck)
		}

		var continuedHead *sidecar.EvsPin
		for _, device := range []*sidecar.EvsClient{primary, verifier} {
			reader := device.Repo(repoID)
			latest := readLifeRecoveryFile(t, ctx, reader, journal, revision, peerAck, peerId)
			original := readLifeRecoveryFileAt(t, ctx, reader, &sidecar.EvsReadArgs{
				Path: journal, RefId: &refID, Version: inlineAck.PathVersion, Fresh: true,
			}, inline, inlineAck, writerID)
			retained := readLifeRecoveryFile(t, ctx, reader, attachment, segment, segmentAck, writerID)
			for _, file := range []*sidecar.EvsFileInfo{latest, original, retained} {
				if file.RefId != refID || file.HeadVersion != peerAck.Version {
					t.Fatalf("the signed read of %s did not reach ref version %d: %+v", file.Path, peerAck.Version, file)
				}
			}
			pin, pinned, err := device.Pins().Pin(repoID, refID)
			if err != nil || !pinned || pin == nil || pin.Version != peerAck.Version || pin.Loss != nil || pin.Chain == trustedHead.Chain {
				t.Fatalf("the reader did not pin the continued signed history: %+v, %v", pin, err)
			}
			if continuedHead != nil && pin.Chain != continuedHead.Chain {
				t.Fatal("the original writer and independent verifier disagree on the continued signed history")
			}
			continuedHead = pin
		}

		mirror, err := sidecar.NewEvsMirror(verifier, repoID, nil)
		if err != nil {
			t.Fatal(err)
		}
		finalHead, synced := syncLifeRecoveryMirror(t, ctx, mirror, refID, peerAck.Version)
		if finalHead.Chain != continuedHead.Chain || uint64(synced.VersionCount) != peerAck.Version || len(synced.LowerRefIds) != 0 {
			t.Fatalf("the independent verifier did not rebuild the complete continued mirror: %+v, %+v", finalHead, synced)
		}
		t.Logf("the returning device signed ref version %d; two peers verified both journal versions and the attachment, and the independent verifier mirrored all %d versions", peerAck.Version, synced.VersionCount)
		finish(&caseFileWrite{deviceName: "returning device", byteCount: len(revision)})
	})
}

const (
	life5RestoredJournal    = "restored-journal"
	life5RestoredAttachment = "restored-attachment"
	life5FirstNewRevision   = "first-new-revision"
)

type userLife5Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
}

func readUserLife5Qualification(t *testing.T) *userLife5Qualification {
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
		t.Fatal("LIFE-5 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{life5RestoredJournal, life5RestoredAttachment, life5FirstNewRevision}
	return &userLife5Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The independent verifier checks the selected signed file through the hosted
// origin. A full run also observes the origin's response while EVS is stopped.
func (qualification *userLife5Qualification) read(t testing.TB, ctx context.Context, world *World, checkpoint string,
	repo *sidecar.EvsRepo, path string, content []byte, ack *sidecar.EvsWriteResult, signer sidecar.Id,
) {
	t.Helper()
	before := readLifeRecoveryFile(t, ctx, repo, path, content, ack, signer)
	if qualification == nil || qualification.checkpoint != checkpoint {
		return
	}
	if qualification.verified {
		t.Fatalf("LIFE-5 repeated the selected read %s", checkpoint)
	}
	if qualification.chaos {
		evs := world.Block(WorldBlockEvs)
		gkm := world.Block(WorldBlockGkm)
		if evs == nil || gkm == nil || gkm.RunCount() != 1 {
			t.Fatal("LIFE-5 requires the private EVS block and the original GKM run")
		}
		runs := evs.RunCount()
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the private EVS block for %s: %v", checkpoint, err)
		}
		args := &sidecar.EvsReadArgs{Path: path, RefId: &before.RefId, Version: before.Version, Fresh: true, MaxByteCount: int64(len(content))}
		var received bytes.Buffer
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		file, err := repo.ReadHead(readCtx, args, &received)
		cancel()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || received.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("LIFE-5 %s expected a retryable EVS 503 with no file bytes, received %d bytes: %v", checkpoint, received.Len(), err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != runs {
			t.Fatalf("the private EVS block changed while the verifier checked %s", checkpoint)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the private EVS block on its existing stores: %v", err)
		}
		if evs.RunCount() != runs+1 || gkm.RunCount() != 1 {
			t.Fatal("LIFE-5 expected exactly one extra EVS run and the original GKM run")
		}
		after := readLifeRecoveryFileAt(t, ctx, repo, args, content, ack, signer)
		if after.RefId != before.RefId || after.HeadVersion != before.HeadVersion || after.GitOid != before.GitOid {
			t.Fatalf("LIFE-5 %s recovered a different signed file or head", checkpoint)
		}
		qualification.faults++
		t.Logf("LIFE-5 %s saw the private EVS outage and recovered the same signed file at ref version %d", checkpoint, after.HeadVersion)
	} else {
		t.Logf("LIFE-5 %s verified the signed file at ref version %d", checkpoint, before.HeadVersion)
	}
	qualification.verified = true
}

func (qualification *userLife5Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.verified || qualification.faults != wantFaults {
		t.Fatalf("LIFE-5 verified=%t with %d extra EVS outages, want %d", qualification.verified, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-5","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		qualification.seed, qualification.chaos, qualification.faults)
}

func syncLifeRecoveryMirror(t testing.TB, ctx context.Context, mirror *sidecar.EvsMirror, refId sidecar.Id, version uint64) (*sidecar.EvsMirrorRef, *sidecar.EvsMirrorSyncResult) {
	t.Helper()
	result, err := mirror.Sync(ctx)
	if err != nil || result == nil || result.MissingCount != 0 || result.VersionCount == 0 {
		t.Fatalf("sync an independent mirror: %+v, %v", result, err)
	}
	heads, err := mirror.Store().Refs()
	if err != nil || len(heads) != 1 || heads[0].RefId != refId || heads[0].Version != version {
		t.Fatalf("mirror did not pin the acknowledged ref: %+v, %v", heads, err)
	}
	return heads[0], result
}

func writeLifeRecoveryFile(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, path string, content []byte) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(content), Size: int64(len(content))})
	if err != nil || ack == nil || ack.Version == 0 {
		t.Fatalf("write %s: %+v, %v", path, ack, err)
	}
	return ack
}

func readLifeRecoveryFile(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, path string, want []byte, ack *sidecar.EvsWriteResult, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	return readLifeRecoveryFileAt(t, ctx, repo, &sidecar.EvsReadArgs{Path: path, Fresh: true}, want, ack, signer)
}

func readLifeRecoveryFileAt(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, args *sidecar.EvsReadArgs, want []byte, ack *sidecar.EvsWriteResult, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var content bytes.Buffer
	info, err := repo.ReadHead(ctx, args, &content)
	if err != nil || info == nil || info.CommitVersion != ack.Version || info.Version != ack.PathVersion ||
		info.PushId != ack.PushId || info.SignerSidecarId != signer || !bytes.Equal(content.Bytes(), want) {
		t.Fatalf("signed readback of %s at commit %d differed: %+v, %v", args.Path, ack.Version, info, err)
	}
	return info
}

func clearLifeRecoveryObjects(t testing.TB, ctx context.Context, cluster sidecar.BlobCluster, prefix string) int {
	t.Helper()
	objects, more, err := cluster.List(ctx, prefix, "", 1000)
	if err != nil || more {
		t.Fatalf("list this repo's %s objects: %v (more=%t)", prefix, err, more)
	}
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, prefix) {
			t.Fatalf("refusing to remove object %q outside %q", object.Key, prefix)
		}
		if err := cluster.Delete(ctx, object.Key); err != nil {
			t.Fatal(err)
		}
	}
	remaining, more, err := cluster.List(ctx, prefix, "", 1)
	if err != nil || more || len(remaining) != 0 {
		t.Fatalf("objects still present under %s after the cut: %v (more=%t)", prefix, err, more)
	}
	return len(objects)
}
