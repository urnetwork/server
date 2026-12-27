//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4 verifies personal export continuity after account cleanup and Team
// file continuity through a separately admitted Owner device.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Sam closes the hosted account after making a signed export. The export and
// the retained Team history still verify through separate readers. On Community
// his store is on his NAS (runUserLife4Store).
func TestE2eUserLife4(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserLife4Store(t, newUserVariantRun(t, "LIFE-4", userVariantStore))
		return
	}
	qualification := readUserLife4Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserLife4HostedDeauthorization(t, qualification)
}

const (
	life4BeforeTeamDeparture = "before-team-departure"
	life4AfterTeamDeparture  = "after-team-departure"
	life4AfterAccountCleanup = "after-account-cleanup"
)

type userLife4Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
}

func readUserLife4Qualification(t *testing.T) *userLife4Qualification {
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
		t.Fatal("LIFE-4 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{life4BeforeTeamDeparture, life4AfterTeamDeparture, life4AfterAccountCleanup}
	return &userLife4Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The independent Team reader witnesses the additional availability failure through its own
// hosted EVS path. The later, prescribed stop for the offline personal restore is separate.
func (qualification *userLife4Qualification) read(ctx context.Context, t testing.TB, world *World, checkpoint string,
	repo *sidecar.EvsRepo, before *sidecar.EvsFileInfo, content string,
) {
	t.Helper()
	if qualification == nil || qualification.checkpoint != checkpoint {
		return
	}
	if qualification.verified || before == nil {
		t.Fatalf("LIFE-4 %s has a repeated or missing independent Team read", checkpoint)
	}
	pins := repo.Client().Pins()
	original, pinned, err := pins.Pin(repo.RepoId(), before.RefId)
	if err != nil || !pinned || original == nil || original.Version != before.HeadVersion || original.Chain == ([sha256.Size]byte{}) {
		t.Fatalf("LIFE-4 %s did not pin the independent Team reader's original signed head: %v", checkpoint, err)
	}
	t.Logf("LIFE-4 %s independent Team reader verified signed revision %d at ref version %d", checkpoint, before.Version, before.HeadVersion)
	if !qualification.chaos {
		qualification.verified = true
		return
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if evs == nil || gkm == nil || evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("LIFE-4 requires the original private EVS and GKM runs before its added availability interruption")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS for %s: %v", checkpoint, err)
	}
	args := &sidecar.EvsReadArgs{Path: before.Path, RefId: &before.RefId, Version: before.Version, Fresh: true, MaxByteCount: int64(len(content))}
	var received bytes.Buffer
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	file, err := repo.ReadVersion(readCtx, args, &received)
	cancel()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if file != nil || received.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("LIFE-4 %s expected a retryable EVS 503 with zero file bytes, received %d bytes: %v", checkpoint, received.Len(), err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatalf("LIFE-4 private EVS was not still stopped when the reader checked %s", checkpoint)
	}
	if _, available := gkm.Status(); !available || gkm.RunCount() != 1 {
		t.Fatalf("LIFE-4 private GKM did not stay available during the EVS interruption at %s", checkpoint)
	}
	t.Logf("LIFE-4 %s witnessed one retryable private EVS 503 with zero file bytes", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS on its existing stores after %s: %v", checkpoint, err)
	}
	if evs.RunCount() != 2 || gkm.RunCount() != 1 {
		t.Fatal("LIFE-4 expected exactly one extra EVS run and the original GKM run")
	}
	readCtx, cancel = context.WithTimeout(ctx, 20*time.Second)
	after, err := repo.ReadVersion(readCtx, args, &received)
	cancel()
	// Once Sam is gone, one of Ana's devices turns the Team's names, at once or as soon as evs is back: a push that moves
	// the ref's head and is no revision of the file (requireUserLife4NamesTurned).
	if err != nil || after == nil || after.RefId != before.RefId || after.Version != before.Version ||
		after.CommitVersion != before.CommitVersion || after.PushId != before.PushId || after.SignerSidecarId != before.SignerSidecarId ||
		after.ClientId != before.ClientId || after.HeadVersion < before.HeadVersion || after.GitOid != before.GitOid || received.String() != content {
		t.Fatalf("LIFE-4 %s did not recover the same signed Team revision: %+v, not %+v: %v", checkpoint, after, before, err)
	}
	received.Reset()
	readCtx, cancel = context.WithTimeout(ctx, 20*time.Second)
	newest, err := repo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: before.Path, RefId: &before.RefId, Fresh: true, MaxByteCount: int64(len(content))}, &received)
	cancel()
	if err != nil || newest == nil || newest.Version != before.Version || newest.PushId != before.PushId || received.String() != content {
		t.Fatalf("LIFE-4 %s the file's newest revision is %+v, not the one before the outage: %v", checkpoint, newest, err)
	}
	recovered, pinned, err := pins.Pin(repo.RepoId(), after.RefId)
	// the reader's pin only rose, by pushes it verified one by one
	if err != nil || !pinned || recovered == nil || recovered.Version < after.HeadVersion || recovered.Loss != nil ||
		!recovered.VerifiedSince.Equal(original.VerifiedSince) {
		t.Fatalf("LIFE-4 %s did not recover the original signed Team head: %v", checkpoint, err)
	}
	requireUserLife4NamesTurned(ctx, t, world, checkpoint, repo.RepoId(), after.RefId, original, recovered)
	qualification.faults++
	qualification.verified = true
	t.Logf("LIFE-4 %s recovered the same signed Team revision %d at ref version %d", checkpoint, after.Version, after.HeadVersion)
}

// The Team's ref went from the head before the outage to the one after it by nothing but the one push that turns its names
// once Sam has left, and by nothing at all while he is there: the store lost, repeated and made up no push of it.
func requireUserLife4NamesTurned(ctx context.Context, t testing.TB, world *World, checkpoint string, repoId, refId sidecar.Id,
	before, after *sidecar.EvsPin,
) {
	t.Helper()
	pushes, err := readEvsRefPushes(ctx, world, repoId, refId)
	if err != nil {
		t.Fatalf("LIFE-4 %s read the Team ref's pushes from the store: %v", checkpoint, err)
	}
	if uint64(len(pushes)) < after.Version || pushes[before.Version-1].chain != before.Chain || pushes[after.Version-1].chain != after.Chain {
		t.Fatalf("LIFE-4 %s the store's %d pushes are not the ones the reader verified through %d and %d", checkpoint, len(pushes), before.Version, after.Version)
	}
	most := 1
	if checkpoint == life4BeforeTeamDeparture {
		most = 0
	}
	added := pushes[before.Version:]
	if most < len(added) || slices.ContainsFunc(added, func(push *evsRefPush) bool { return !push.turnsNames }) {
		t.Fatalf("LIFE-4 %s the outage added %d pushes to the Team's ref, want at most %d, each one that turns its names", checkpoint, len(added), most)
	}
}

func (qualification *userLife4Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.verified || qualification.faults != wantFaults {
		t.Fatalf("LIFE-4 verified=%t with %d additional EVS outages, want %d", qualification.verified, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		qualification.seed, qualification.chaos, qualification.faults)
}

// Keeps only the media path, separate words and the original signed file
// receipts needed to compare a new offline reader's results.
type userLife4SignedExport struct {
	media     string
	words     []string
	networkId sidecar.Id
	memberId  sidecar.Id
	repoId    sidecar.Id
	refId     sidecar.Id
	chain     [sha256.Size]byte
	signerId  sidecar.Id
	pushIds   [2]sidecar.Id
	contents  [2]string
}

// The original device authors both versions. Sam's other device reads and
// mirrors them through stock EVS before the sealed copy leaves the account.
func exportUserLife4SignedHistory(ctx context.Context, t testing.TB, network *sidecart3.T3Network,
	owner, exportingDevice *sidecart3.T3Device, repoId sidecar.Id,
) *userLife4SignedExport {
	t.Helper()
	if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("prepare the private personal EVS authoring allowance: %v", err)
	}
	saved := &userLife4SignedExport{
		media: t.TempDir(), networkId: sidecar.Id(network.NetworkId), memberId: network.MemberId(), repoId: repoId,
		signerId: owner.Sidecar().Identity().SidecarId,
		contents: [2]string{
			strings.Repeat("Sam's original field notebook saved before leaving the hosted account.\n", 950),
			strings.Repeat("Sam's final filed notes belong with the notebook he took with him.\n", 980),
		},
	}
	if exportingDevice.Sidecar().Identity().SidecarId == saved.signerId {
		t.Fatal("the personal export requires a separate admitted reader")
	}
	writerKey, err := worldKeysAwaitGeneration(ctx, owner, repoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatalf("wait for the personal writer's repo key: %v", err)
	}
	material := &userHomeStoreMaterial{repoId: repoId, laptopKey: writerKey}
	ref, repoKey, objects := exportUserHomeBackupSignedRef(ctx, t, owner, exportingDevice, material, saved.contents[:])
	if ref == nil || len(ref.Records) != len(saved.contents) || len(objects) != len(saved.contents) {
		t.Fatal("the independently mirrored export did not contain exactly both personal revisions")
	}
	saved.refId, saved.chain = ref.RefId, ref.Chain
	for index, encoded := range ref.Records {
		record, _, err := sidecar.ParseEvsBatchRecordFormat2(encoded)
		if err != nil || record == nil || record.SignerSidecarId != saved.signerId {
			t.Fatalf("pin the original personal push and signer for revision %d: %v", index+1, err)
		}
		saved.pushIds[index] = record.PushId
	}

	client := owner.Follower().Client()
	configRepoId, err := sidecar.IdFromBytes(client.State().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	configKey, err := worldKeysAwaitGeneration(ctx, owner, configRepoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatalf("wait for the signed personal config generation: %v", err)
	}
	recovery, err := owner.Sidecar().RotateRecovery(ctx, false, sidecar.SidecarActConfirmed, nil)
	if err != nil || recovery == nil || recovery.Entry == nil || len(recovery.Words) != 12 {
		t.Fatalf("bind the export to Sam's actual recovery words: %v", err)
	}
	bound, err := client.WaitFor(ctx, recovery.Entry.GetVersion())
	if err != nil || bound == nil || !bound.OnChain(recovery.Entry) {
		t.Fatalf("verify the original signed personal recovery binding: %v", err)
	}
	saved.words = recovery.Words
	gkmArgs, err := owner.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(gkmArgs)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepoId, Role: sidecar.GkmScopeRoleRead}, {RepoId: repoId, Role: sidecar.GkmScopeRoleRead}})
	wraps := awaitUserLife4RecoveryWraps(ctx, t, gkm, saved.memberId, recovery.KeySha256)
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sequencer.Read(ctx, network.NetworkId, 0)
	if err != nil || snapshot.More || snapshot.Tip == nil || len(snapshot.SignedGenesis) == 0 {
		t.Fatalf("save the original signed personal config log: %v", err)
	}
	state, err := client.WaitFor(ctx, snapshot.Tip.GetVersion())
	if err != nil || state == nil || !state.OnChain(snapshot.Tip) || !state.OnChain(recovery.Entry) || !state.OnChain(repoKey.Auth()) {
		t.Fatalf("the original device did not verify the archived config, recovery binding and key: %v", err)
	}
	catalog := userHomeBackupCatalog{
		NetworkId: saved.networkId, MemberId: saved.memberId, RepoId: saved.repoId,
		Genesis: snapshot.SignedGenesis, Entries: snapshot.Entries, Rows: snapshot.Rows, Tip: snapshot.Tip,
		ConfigKey: exportUserHomeBackupWrap(ctx, t, gkm, wraps, configKey, recovery.KeySha256),
		RepoKey:   exportUserHomeBackupWrap(ctx, t, gkm, wraps, repoKey, recovery.KeySha256),
		SignedRef: ref,
	}
	store := server.NewLocalBlobStore(saved.media, userHomeStoreObjectPrefix)
	staging := t.TempDir()
	for _, object := range objects {
		entry := userHomeBackupObject{Digest: object.id, FileId: object.fileId, RecordId: object.recordId, Place: object.place, Size: int64(len(object.sealed))}
		if err := installUserHomeBackupObject(ctx, store, staging, entry, object.sealed); err != nil {
			t.Fatalf("save the personal signed checkpoint onto the export media: %v", err)
		}
		catalog.Objects = append(catalog.Objects, entry)
	}
	if err := sealUserHomeBackupCatalog(saved.media, &catalog, repoKey); err != nil {
		t.Fatalf("publish the authenticated fixture export inventory: %v", err)
	}
	requireUserHomeStoreDisk(ctx, t, store, objects...)
	words := []byte(strings.Join(saved.words, " "))
	defer clear(words)
	for _, data := range snapshotUserHomeBackupMedia(t, saved.media) {
		if bytes.Contains(data, words) ||
			bytes.Contains(data, []byte(saved.contents[0][:64])) || bytes.Contains(data, []byte(saved.contents[1][:64])) {
			t.Fatal("the sealed export exposed the words or a personal file plaintext marker")
		}
	}
	t.Log("Sam's second device verified both acknowledged personal revisions before the snapshot saved their ciphertext and signed recovery evidence")
	return saved
}

// Waits for production GKM to publish this binding's own recovery wraps.
func awaitUserLife4RecoveryWraps(ctx context.Context, t testing.TB, gkm *sidecar.GkmApi, memberId sidecar.Id, binding []byte) *protocol.GkmRecoveryWrapsReply {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	for {
		err := gkm.CheckRecoveryCoverage(wait, memberId, binding)
		if err == nil {
			var wraps *protocol.GkmRecoveryWrapsReply
			wraps, err = gkm.RecoveryWraps(wait, memberId, false)
			if err == nil {
				return wraps
			}
		}
		select {
		case <-wait.Done():
			t.Fatalf("wait for the personal export's real recovery wraps: %v", errors.Join(wait.Err(), err))
		case <-poll.C:
		}
	}
}

// Imports to a new disk after account cleanup. The new reader needs only
// that disk and the code's actual words after the source medium disconnects.
func (self *userLife4SignedExport) restore(ctx context.Context, t testing.TB) {
	t.Helper()
	if catalog, key, err := openUserHomeBackup(self.media, self.networkId, nil); !errors.Is(err, sidecar.ErrRecoveryCodeWords) || catalog != nil || key != nil {
		t.Fatal("the closed account's sealed export opened without its recovery words")
	}
	savedFiles := snapshotUserHomeBackupMedia(t, self.media)
	restored := t.TempDir()
	if err := importUserHomeBackup(ctx, self.media, restored, self.networkId, self.words); err != nil {
		t.Fatalf("restore the closed account's saved history to an empty disk: %v", err)
	}
	if !maps.EqualFunc(savedFiles, snapshotUserHomeBackupMedia(t, self.media), bytes.Equal) {
		t.Fatal("restoring to an empty disk changed the original signed export")
	}
	disconnected := filepath.Join(t.TempDir(), "disconnected-export")
	if err := os.Rename(self.media, disconnected); err != nil {
		t.Fatalf("disconnect the source medium before independent readback: %v", err)
	}
	catalog, key, err := openUserHomeBackup(restored, self.networkId, self.words)
	if err != nil || catalog == nil || key == nil || catalog.MemberId != self.memberId || catalog.RepoId != self.repoId ||
		catalog.SignedRef == nil || catalog.SignedRef.RefId != self.refId || catalog.SignedRef.Chain != self.chain ||
		len(catalog.signedCheckpoints) != len(self.contents) {
		t.Fatalf("the recovery disk did not authenticate the original personal repo and signed head: %v", err)
	}
	store := server.NewLocalBlobStore(restored, userHomeStoreObjectPrefix)
	for index, checkpoint := range catalog.signedCheckpoints {
		record, _, err := sidecar.ParseEvsBatchRecordFormat2(catalog.SignedRef.Records[index])
		if err != nil || record == nil || record.SignerSidecarId != self.signerId || record.PushId != self.pushIds[index] {
			t.Fatalf("the restored revision %d did not preserve the original signing device and push: %v", index+1, err)
		}
		object := catalog.Objects[index]
		data, err := readUserHomeBackupObject(ctx, store, object)
		if err != nil {
			t.Fatalf("read sealed revision %d from the independent restore disk: %v", index+1, err)
		}
		header, body, err := checkpoint.open(data)
		if err != nil || header.RecordId != object.RecordId || string(body) != self.contents[index] {
			t.Fatalf("recover signed personal revision %d after account cleanup: %v", index+1, err)
		}
	}
	t.Log("with the source export disconnected and hosted EVS stopped, both original signed personal versions opened from the independent recovery disk")
}

// The Team writer's original receipt and bytes for the independent reader.
type userLife4TeamRevision struct {
	ack  *sidecar.EvsWriteResult
	body string
}

// Verifies Team history from Ana's separately enrolled Owner device under its
// signed reader grant and, after departure, the member removal pin.
func readUserLife4TeamVersions(ctx context.Context, t testing.TB, api *sidecart3.T3Api, team *WorldTeam,
	repoId sidecar.Id, path string, grant, removed *bridge.AuthPin, versions []userLife4TeamRevision,
) (*sidecar.EvsRepo, *sidecar.EvsFileInfo) {
	t.Helper()
	devices := team.Owner.Devices()
	writer, reader := devices[0], devices[1]
	writtenBy, readingAs := writer.Sidecar().Identity(), reader.Sidecar().Identity()
	configVersion := grant.GetVersion()
	if removed != nil {
		configVersion = removed.GetVersion()
	}
	state, err := reader.Follower().Client().WaitFor(ctx, configVersion)
	if err != nil || state == nil || !state.OnChain(grant) || (removed != nil && !state.OnChain(removed)) {
		t.Fatalf("the independent Team reader did not verify its grant through signed config version %d: %v", configVersion, err)
	}
	if writtenBy.SidecarId == readingAs.SidecarId || writtenBy.ClientId == readingAs.ClientId ||
		state.Member(team.Owner.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatal("Ana's independent device did not retain its signed Owner standing")
	}
	row := state.SidecarRow(readingAs.SidecarId)
	if !bytes.Equal(row.GetMemberId(), team.Owner.MemberId.Bytes()) || row.GetRevokedAt() != 0 ||
		!bytes.Equal(state.IdentityKey(readingAs.SidecarId), readingAs.IdentityPublicKey) {
		t.Fatal("the independently verified Owner role did not belong to the reading device")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatalf("open the independent Team reader's verified policy: %v", err)
	}
	subject := sidecar.AclSidecarSubject(readingAs.SidecarId)
	now := server.NowUtc()
	evs := acl.EvsAccess(subject, repoId, sidecar.AclTokenAudienceEvs, now)
	gkm := acl.EvsAccess(subject, repoId, sidecar.AclTokenAudienceGkm, now)
	if evs.Rights != sidecar.AclEvsRead || gkm.Rights != sidecar.AclEvsRead {
		t.Fatalf("the signed grant did not give the independent device reader rights at both services: EVS %v, GKM %v", evs.Rights, gkm.Rights)
	}
	requireUserLife4Identity(ctx, t, api, readingAs.SidecarId, reader.Bearer(), true)
	key, err := writer.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || key == nil {
		t.Fatalf("read the writer's active Team key generation: %v", err)
	}
	keyWait := defaultWorldKeysSettings()
	keyWait.GenerationTimeout = 30 * time.Second
	readerKey, err := worldKeysAwaitGeneration(ctx, reader, repoId, key.Generation(), keyWait)
	if err != nil || readerKey == nil || readerKey.Generation() != key.Generation() || !bytes.Equal(readerKey.Commitment(), key.Commitment()) {
		t.Fatalf("the independent Team reader did not verify the current key commitment at generation %d: %v", key.Generation(), err)
	}
	client, err := reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := client.Repo(repoId)
	var last *sidecar.EvsFileInfo
	for index, version := range versions {
		var body bytes.Buffer
		ack := version.ack
		if ack.PushId == (sidecar.Id{}) || ack.PathVersion != uint64(index+1) {
			t.Fatalf("the Team writer did not acknowledge retained path version %d", index+1)
		}
		read, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: ack.PathVersion, Fresh: true}, &body)
		if err != nil || read == nil || read.RefId == (sidecar.Id{}) || (last != nil && read.RefId != last.RefId) ||
			read.SignerSidecarId != writtenBy.SidecarId || read.ClientId != writtenBy.ClientId ||
			read.PushId != ack.PushId || read.CommitVersion != ack.Version || read.Version != ack.PathVersion || body.String() != version.body {
			t.Fatalf("the independent Team Owner device did not verify the original signed revision %d: %v", index+1, err)
		}
		last = read
	}
	return repo, last
}
