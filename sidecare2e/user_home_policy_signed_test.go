//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-10 continues work on the same private holder after the signed policy
// changes. A new generation separates later data from the tablet's earlier
// access.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A separate read-only phone verifies signed checkpoints through the NAS
// after the original guest narrowing and actual tablet removal.
func TestE2eUserHome10PrivateHolderSigned(t *testing.T) {
	runUserHome10PrivateHolderPolicy(t, true, newUserHome10StockRun(t))
}

// The version the stock full run reads through the admitted laptop. Zero is the current head.
type userHome10StockRead struct {
	label   string
	version uint64
}

// Counts the extra EVS interruption separately from the scenario's final authoring stop.
type userHome10StockRun struct {
	read        *userHome10StockRead
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

// Selects the ordinary or full stock phase without changing a direct replay of the exact test.
func newUserHome10StockRun(t *testing.T) *userHome10StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "store" || (chaosMode != "0" && chaosMode != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("HOME-10 scheduling requires the store stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	run := &userHome10StockRun{}
	chaos := chaosMode == "1"
	wantCuts := 0
	if chaos {
		reads := [...]userHome10StockRead{
			{label: "first workshop revision", version: 1},
			{label: "second workshop revision", version: 2},
			{label: "current workshop head"},
		}
		run.read = &reads[seed%uint64(len(reads))]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if extra := run.storeFaults.Load(); !run.completed || run.cuts != wantCuts || extra != 0 {
			t.Fatalf("HOME-10 completed=%t, verified EVS outages=%d (want %d), store faults=%d", run.completed, run.cuts, wantCuts, extra)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HOME-10","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`, leg, variant, seedText, chaos, run.cuts)
	})
	return run
}

// Exercises one additional outage through the writer's regular authorized EVS read of its acknowledged history.
func (self *userHome10StockRun) checkEvs(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device, history *userHome3History) {
	t.Helper()
	if self == nil || self.read == nil {
		return
	}
	if self.cuts != 0 || !laptop.Sidecar().Admitted() || laptop.Sidecar().Identity().SidecarId != history.writerId {
		t.Fatal("the scheduled outage requires the retained, admitted laptop that signed the history")
	}
	client, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := client.Repo(history.repoId)
	args := &sidecar.EvsReadArgs{Path: userHomeBackupSignedPath, Version: self.read.version, Fresh: true}
	version := self.read.version
	if version == 0 {
		version = uint64(len(history.pushIds))
	}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		file, err := repo.ReadHead(readCtx, args, &content)
		return file, content.String(), err
	}
	verify := func() *sidecar.EvsFileInfo {
		t.Helper()
		file, content, err := read()
		if err != nil || file == nil || content != history.contents[version-1] || file.Path != args.Path ||
			file.RefId != history.refId || file.RefId == (sidecar.Id{}) || file.Version != version || file.CommitVersion != version ||
			file.PushId != history.pushIds[version-1] || file.SignerSidecarId != history.writerId {
			t.Fatalf("the retained laptop could not verify the acknowledged %s: %v", self.read.label, err)
		}
		return file
	}
	before := verify()
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS for the authorized %s read: %v", self.read.label, err)
	}
	file, content, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if file != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the retained laptop did not observe a retryable EVS HTTP 503 with no file or bytes for the %s: %v", self.read.label, err)
	}
	if _, serving := evs.Status(); serving || evs.RunCount() != runs {
		t.Fatal("private EVS did not stay stopped until the laptop observed the outage")
	}
	t.Logf("HOME-10 retained laptop observed a retryable EVS HTTP 503 with no file or bytes for the %s", self.read.label)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS for the authorized %s read: %v", self.read.label, err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("private EVS did not start exactly one replacement run")
	}
	after := verify()
	if after.HeadVersion != before.HeadVersion {
		t.Fatal("the retained laptop verified a different ref head after EVS restarted")
	}
	self.cuts++
	t.Logf("HOME-10 retained laptop recovered the exact signed %s at version %d, commit %d, ref %s, push %s and signer %s",
		self.read.label, after.Version, after.CommitVersion, after.RefId, after.PushId, after.SignerSidecarId)
}

// Demonstrates both continued owner placement and independent authorized
// readback at the original NAS with the authoring EVS service disconnected.
func requireUserHome10SignedContinuation(ctx context.Context, t testing.TB, world *World, laptop, nas, survivor *sidecart3.T3Device,
	holder *userHomeStoreHolder, original *userHomeStoreObject, originalContent string, priorKey, tabletKey *sidecar.EvsRepoKey, revoked *bridge.AuthPin,
	stock *userHome10StockRun,
) {
	t.Helper()
	repoId, networkId := priorKey.RepoId(), laptop.Network.NetworkId
	ownerId, survivorId, nasId := laptop.Sidecar().Identity().SidecarId, survivor.Sidecar().Identity().SidecarId, nas.Sidecar().Identity().SidecarId
	awaitUserHome10Policy(ctx, t, nas, revoked, nasId, ownerId, repoId, userHome10Rights{dial: true, read: true, write: true})
	for _, observer := range []*sidecart3.T3Device{nas, survivor} {
		awaitUserHome10Policy(ctx, t, observer, revoked, nasId, survivorId, repoId, userHome10Rights{dial: true, read: true})
	}
	requireUserLife4Identity(ctx, t, world.T3().Api(), survivorId, survivor.Bearer(), true)
	if err := worldVerifyNetwork(ctx, networkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("prepare the private EVS authoring allowance: %v", err)
	}
	if tier := model.NetworkTierOfFresh(ctx, networkId); tier != model.NetworkTierFree {
		t.Fatalf("the signed authoring allowance changed the private store's tier to %s", tier)
	}
	writeKey := requireUserHome10RemoveKey(ctx, t, laptop, repoId, tabletKey, revoked)
	history := authorUserHome3History(ctx, t, laptop, &userHomeStoreMaterial{repoId: repoId, laptopKey: writeKey})
	history.awaitKeys(ctx, t, survivor)
	originalKey, err := survivor.Gkm.RepoKey(ctx, repoId, priorKey.Generation())
	if err != nil || originalKey == nil || !bytes.Equal(originalKey.Commitment(), priorKey.Commitment()) {
		t.Fatalf("the surviving reader did not receive its own key for the unchanged checklist: %v", err)
	}
	t.Log("the authorized laptop committed two original signed revisions with a REMOVE generation covering the tablet's signed retirement")
	stock.checkEvs(ctx, t, world, laptop, history)

	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("disconnect the private EVS author after its signed writes: %v", err)
	}
	if _, available := world.Block(WorldBlockEvs).Status(); available {
		t.Fatal("the private authoring service remained available")
	}
	nasIdentity := nas.Sidecar().Identity()
	uploader := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
	defer uploader.CloseIdleConnections()
	for _, object := range history.objects {
		requireUserHomeStorePut(ctx, t, uploader, object, http.StatusCreated)
	}
	reader := newUserHomeStoreClient(survivor.Sidecar(), nasIdentity)
	defer reader.CloseIdleConnections()
	requireUserHomeStoreContent(t, originalKey, original, requireUserHomeStoreGet(ctx, t, reader, original), originalContent)
	checkpoints := history.readCatalog(ctx, t, survivor, reader)
	for index, checkpoint := range checkpoints {
		if checkpoint.key.Generation() != writeKey.Generation() || !bytes.Equal(checkpoint.key.Commitment(), writeKey.Commitment()) ||
			checkpoint.key.Cause() != sidecar.GkmCauseRemove || checkpoint.key.Auth().GetVersion() < revoked.GetVersion() {
			t.Fatalf("signed revision %d did not use the independently received key covering removal", index+1)
		}
		sealed := readUserHome3Segment(ctx, t, reader, checkpoint.digest, int64(checkpoint.size))
		requireUserHome3Revision(t, checkpoint, sealed, history.contents[index])
		stale := checkpoint
		stale.key = tabletKey
		if _, _, err := stale.open(sealed); !errors.Is(err, sidecar.ErrEvsKeyMissing) {
			t.Fatalf("the tablet's previous generation did not reject the new signed checkpoint %d: %v", index+1, err)
		}
	}
	expected := append([]*userHomeStoreObject{original}, history.objects...)
	requireUserHomeStoreDisk(ctx, t, holder.store, expected...)
	t.Log("with authoring EVS stopped, the owner placed both signed revisions through the original NAS. The still-authorized phone independently opened both revisions and the unchanged checklist")
	if stock != nil {
		evs := world.Block(WorldBlockEvs)
		if _, serving := evs.Status(); serving || evs.RunCount() != 1+stock.cuts ||
			world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(WorldBlockSockets).RunCount() != 1 {
			t.Fatal("the private block runs did not match the verified EVS outage and the prescribed authoring stop")
		}
		stock.completed = true
	}
}

// Uses the stock writer's normal REMOVE preflight on the latest verified ACL.
// A stale generation cannot satisfy either the prior-holder or pin check.
func requireUserHome10RemoveKey(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, repoId sidecar.Id,
	tabletKey *sidecar.EvsRepoKey, revoked *bridge.AuthPin,
) *sidecar.EvsRepoKey {
	t.Helper()
	state := laptop.Follower().VerifiedState()
	if state == nil || !state.OnChain(revoked) || state.Repo(repoId).GetHoldersShrunkAt() < revoked.GetVersion() {
		t.Fatal("the laptop's verified repo did not record the tablet's holder retirement")
	}
	ready, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	for {
		key, err := laptop.Gkm.EnsureWritable(ready, repoId)
		if err == nil {
			if key == nil || key.RepoId() != repoId || key.GroupId() != tabletKey.GroupId() ||
				key.Generation() <= tabletKey.Generation() || bytes.Equal(key.Commitment(), tabletKey.Commitment()) ||
				key.Cause() != sidecar.GkmCauseRemove || key.Auth().GetVersion() < revoked.GetVersion() {
				t.Fatal("the authorized writer did not obtain a fresh REMOVE generation covering the signed tablet revocation")
			}
			return key
		}
		if !errors.Is(err, sidecar.ErrGkmWait) && !errors.Is(err, sidecar.ErrGkmResyncNeeded) && !errors.Is(err, sidecar.ErrGkmKeyMissing) &&
			!errors.Is(err, sidecar.ErrGkmAuthAhead) {
			t.Fatalf("start the authorized writer after the signed retirement: %v", err)
		}
		select {
		case <-ready.Done():
			t.Fatalf("wait for the controlled REMOVE generation: %v (%v)", ready.Err(), err)
		case <-poll.C:
		}
	}
}
