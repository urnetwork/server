//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-4's storage evidence uses real sealed EVS objects and a signed NAS
// socket. A scenario-only journal orchestrates immutable copies and retirement
// because the product move wizard and storage migration API are pending.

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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

var errUserHomeMoveLostAck = errors.New("the move coordinator lost the accepted write acknowledgement")
var errUserHomeMoveSourceChanged = errors.New("the source changed after the move was selected")

// The laptop loses the first write reply. The phone resumes from disk, sees a
// full NAS and a changed source, then applies the updated selection. Retirement
// remains gated on a fresh verified read of every selected destination object.
func TestE2eUserHome4PrivateStorageMoveResume(t *testing.T) {
	runUserHomeMove(t, false, nil)
}

// Reopens original signed file history and finishes retiring the source
// after a durable interrupted removal.
func TestE2eUserHome4(t *testing.T) {
	stock := readUserHome4Schedule(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserHomeMove(t, true, stock)
}

// Shares the private cap, lost reply, selection and holder restart sequence.
func runUserHomeMove(t *testing.T, signedHistory bool, stock *userHome4StockRun) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private move fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		if signedHistory {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		}
		world := NewWorld(t, settings)
		defer world.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-move", 3, nil)
		if err != nil {
			world.FailProgress(t, "admit Sam's two move coordinators and NAS", err, nil)
		}
		if signedHistory {
			if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
				t.Fatalf("prepare the private EVS service for the original signed notebook: %v", err)
			}
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		ticketKeys := userHomeStoreTicketKeys(ctx, t, world)
		nasIdentity := nas.Sidecar().Identity()
		laptopClient := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
		defer laptopClient.CloseIdleConnections()
		phoneClient := newUserHomeStoreClient(phone.Sidecar(), nasIdentity)
		defer phoneClient.CloseIdleConnections()

		sourceRoot, destinationRoot := t.TempDir(), t.TempDir()
		source := server.NewLocalBlobStore(sourceRoot, userHomeStoreObjectPrefix)
		journalPath := filepath.Join(t.TempDir(), "move.json")
		const firstText = "Sam's selected notebook on the phone\n"
		const secondText = "Sam's selected draft on the phone\n"
		const skipText = "Sam chose to leave this notebook on the phone\n"
		const laterText = "Sam edited the source while the move was paused\n"
		firstBody, secondBody, laterBody := strings.Repeat(firstText, 2000), strings.Repeat(secondText, 2100), strings.Repeat(laterText, 2000)
		var signedRef *userHomeBackupSignedRef
		var signedPin sidecar.EvsMirrorRef
		var first, second *userHomeStoreObject
		if signedHistory {
			var objects []*userHomeStoreObject
			signedRef, _, objects = exportUserHomeBackupSignedRef(ctx, t, laptop, phone, material, []string{firstBody, secondBody})
			first, second = objects[0], objects[1]
			signedPin.RefId, signedPin.Chain = signedRef.RefId, signedRef.Chain
		} else {
			first = sealUserHomeStoreObject(t, material.laptopKey, firstBody)
			second = sealUserHomeStoreObject(t, material.laptopKey, secondBody)
		}
		checkEvs := func(phase userHome4Phase, version uint64, content string, verifyNAS func()) {
			t.Helper()
			if stock.at(phase) {
				stock.checkEvs(ctx, t, world, phone, laptop.Sidecar().Identity(),
					material.repoId, signedPin.RefId, version, content, verifyNAS)
			}
		}
		skipped := sealUserHomeStoreObject(t, material.laptopKey, strings.Repeat(skipText, 1800))
		for _, object := range []*userHomeStoreObject{first, second, skipped} {
			putUserHomeMoveSource(ctx, t, source, object)
		}
		selectUserHomeMove(ctx, t, source, journalPath, first, second)
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped)

		tightCapacity := int64(len(first.sealed))
		capped := startUserHomeStoreCappedHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, destinationRoot, tightCapacity)
		defer capped.close(t)
		drop := &userHomeMoveDropAck{base: laptopClient.Transport, path: userHomeMoveObjectPath(first.id)}
		cutClient := *laptopClient
		cutClient.Transport = drop
		laptopMove := &userHomeMove{
			source: source, sourceRoot: sourceRoot, journalPath: journalPath, destination: &cutClient, repoKey: material.laptopKey,
		}
		if signedHistory {
			laptopMove.repoKeyAt = userHomeMoveGeneration(laptop, material.repoId)
		}
		if err := laptopMove.copy(ctx); !errors.Is(err, errUserHomeMoveLostAck) || !drop.dropped {
			t.Fatalf("the laptop did not lose an actual accepted write reply: %v", err)
		}
		checkpoint, err := loadUserHomeMove(journalPath)
		if err != nil || checkpoint.Next != 0 || checkpoint.ReleaseChecked || checkpoint.Complete {
			t.Fatalf("a lost reply changed the durable move position: %v", err)
		}
		requireUserHomeStoreDisk(ctx, t, capped.store, first)
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped)
		checkEvs(userHome4AfterLostReply, 1, firstBody, func() {
			keyOf := userHomeMoveGeneration(phone, material.repoId)
			checkpoints, err := signedRef.checkpoints(phone.Follower().VerifiedState(), material.repoId, func(generation uint64) (*sidecar.EvsRepoKey, error) {
				return keyOf(ctx, generation)
			})
			if err != nil || len(checkpoints) != 2 || checkpoints[0].digest != first.id {
				t.Fatalf("verify the accepted NAS copy against the phone's original signed history: %v", err)
			}
			sealed := requireUserHomeStoreGet(ctx, t, phoneClient, first)
			_, body, err := checkpoints[0].open(sealed)
			if err != nil || string(body) != firstBody {
				t.Fatalf("the phone could not open signed revision one on the capped NAS: %v", err)
			}
		})
		capped.close(t)

		full := startUserHomeStoreCappedHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, destinationRoot, tightCapacity)
		defer full.close(t)
		phoneMove := &userHomeMove{
			source:     server.NewLocalBlobStore(sourceRoot, userHomeStoreObjectPrefix),
			sourceRoot: sourceRoot, journalPath: journalPath, destination: phoneClient, repoKey: material.phoneKey,
		}
		if signedHistory {
			phoneMove.repoKeyAt = userHomeMoveGeneration(phone, material.repoId)
		}
		var rejected *userHomeMoveHttpError
		if err := phoneMove.copy(ctx); !errors.As(err, &rejected) || rejected.Status != http.StatusServiceUnavailable {
			t.Fatalf("the resumed move did not stop at the real NAS cap: %v", err)
		}
		checkpoint, err = loadUserHomeMove(journalPath)
		if err != nil || checkpoint.Next != 1 || checkpoint.ReleaseChecked || checkpoint.Complete {
			t.Fatalf("the cap did not preserve one verified object in the journal: %v", err)
		}
		requireUserHomeStoreDisk(ctx, t, full.store, first)
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped)
		t.Log("the phone resumed the lost acknowledgement, rediscovered the one immutable destination object, and preserved the full source at the disk cap")

		laterKey := material.phoneKey
		if signedHistory {
			laterKey, err = phone.Gkm.CurrentRepoKey(ctx, material.repoId)
			if err != nil || laterKey == nil {
				t.Fatalf("open the phone's current source generation: %v", err)
			}
		}
		later := sealUserHomeStoreObject(t, laterKey, laterBody)
		putUserHomeMoveSource(ctx, t, source, later)
		if err := phoneMove.retire(ctx); !errors.Is(err, errUserHomeMoveSourceChanged) {
			t.Fatalf("the older selection attempted to retire a changed source: %v", err)
		}
		if err := phoneMove.copy(ctx); !errors.Is(err, errUserHomeMoveSourceChanged) {
			t.Fatalf("the phone kept copying a selection after its source changed: %v", err)
		}
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped, later)
		full.close(t)

		selectUserHomeMove(ctx, t, source, journalPath, first, second, later)
		destination := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, destinationRoot)
		defer destination.close(t)
		if err := phoneMove.copy(ctx); err != nil {
			t.Fatalf("copy the updated selection after the NAS cap grows: %v", err)
		}
		if signedHistory {
			if err := saveUserHomeMoveSignedRef(destinationRoot, signedRef); err != nil {
				t.Fatalf("persist the original signed history on the verified destination: %v", err)
			}
			signedRef = nil
		}
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped, later)
		requireUserHomeStoreDisk(ctx, t, destination.store, first, second, later)
		checkEvs(userHome4AfterReselection, 2, secondBody, func() {
			checkUserHomeMoveSignedRef(ctx, t, phone, material.repoId, phoneClient, destinationRoot, signedPin, []string{firstBody, secondBody})
		})
		destination.close(t)
		requireUserHomeStoreOffline(ctx, t, phoneClient, second)
		if err := phoneMove.retire(ctx); !errors.Is(err, sidecar.ErrSocketNoListener) {
			t.Fatalf("retirement did not require fresh destination verification: %v", err)
		}
		requireUserHomeStoreDisk(ctx, t, source, first, second, skipped, later)
		t.Log("the changed source required a new selection, and copied data alone did not permit source retirement while the NAS was away")

		finalHolder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, destinationRoot)
		defer finalHolder.close(t)
		if signedHistory {
			checkUserHomeMoveSignedRef(ctx, t, phone, material.repoId, phoneClient, destinationRoot, signedPin, []string{firstBody, secondBody})
			phoneMove.afterSourceRemoval = func(removed [sha256.Size]byte) error {
				if removed != first.id {
					return errors.New("the first released object differs from the selected notebook revision")
				}
				return errUserHomeMoveReleaseInterrupted
			}
			if err := phoneMove.retire(ctx); !errors.Is(err, errUserHomeMoveReleaseInterrupted) {
				t.Fatalf("stop the phone after the first durable source removal: %v", err)
			}
			checkpoint, err := loadUserHomeMove(journalPath)
			if err != nil || !checkpoint.ReleaseChecked || checkpoint.Complete || checkpoint.Next != len(checkpoint.Selected) {
				t.Fatalf("the interrupted removal did not leave a resumable release marker: %v", err)
			}
			source = server.NewLocalBlobStore(sourceRoot, userHomeStoreObjectPrefix)
			requireUserHomeStoreDisk(ctx, t, source, second, skipped, later)
			finalHolder.close(t)
			resumedClient := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
			defer resumedClient.CloseIdleConnections()
			resumedReads := &userHomeMoveReadWitness{base: resumedClient.Transport, readPathCounts: make(map[string]int)}
			resumedClient.Transport = resumedReads
			resumed := &userHomeMove{
				source: source, sourceRoot: sourceRoot, journalPath: journalPath, destination: resumedClient,
				repoKey: material.laptopKey, repoKeyAt: userHomeMoveGeneration(laptop, material.repoId),
			}
			if err := resumed.retire(ctx); !errors.Is(err, sidecar.ErrSocketNoListener) {
				t.Fatalf("resume must verify the destination again, even after a source removal: %v", err)
			}
			requireUserHomeStoreDisk(ctx, t, source, second, skipped, later)
			finalHolder = startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, destinationRoot)
			defer finalHolder.close(t)
			resumedReader := newUserHomeStoreClient(phone.Sidecar(), nasIdentity)
			defer resumedReader.CloseIdleConnections()
			checkUserHomeMoveSignedRef(ctx, t, phone, material.repoId, resumedReader, destinationRoot, signedPin, []string{firstBody, secondBody})
			var remainingRemovals [][sha256.Size]byte
			resumed.afterSourceRemoval = func(removed [sha256.Size]byte) error {
				if len(remainingRemovals) == 0 && !resumedReads.checkedEvery(first.id, second.id, later.id) {
					return errors.New("the resumed coordinator released more source data before reading all three verified destination objects")
				}
				remainingRemovals = append(remainingRemovals, removed)
				return nil
			}
			if err := resumed.retire(ctx); err != nil {
				t.Fatalf("reconcile the interrupted release from the restarted destination: %v", err)
			}
			if !slices.Equal(remainingRemovals, [][sha256.Size]byte{second.id, later.id}) {
				t.Fatal("the resumed coordinator did not release exactly the two outstanding selected objects")
			}
			checkUserHomeMoveSignedRef(ctx, t, phone, material.repoId, resumedReader, destinationRoot, signedPin, []string{firstBody, secondBody})
			t.Log("the laptop fetched all three selected NAS objects before releasing the last two source objects, and the phone reopened both signed revisions after retirement")
			checkEvs(userHome4AfterRetirement, 2, secondBody, func() {
				checkUserHomeMoveSignedRef(ctx, t, phone, material.repoId, resumedReader, destinationRoot, signedPin, []string{firstBody, secondBody})
			})
		} else if err := phoneMove.retire(ctx); err != nil {
			t.Fatalf("retire the selected source objects after verified destination reads: %v", err)
		}
		checkpoint, err = loadUserHomeMove(journalPath)
		if err != nil || !checkpoint.Complete || !checkpoint.ReleaseChecked || checkpoint.Next != len(checkpoint.Selected) {
			t.Fatalf("the completed move did not survive reopening its journal: %v", err)
		}
		requireUserHomeStoreDisk(ctx, t, source, skipped)
		requireUserHomeStoreDisk(ctx, t, finalHolder.store, first, second, later)
		for _, selected := range []struct {
			object  *userHomeStoreObject
			content string
		}{{first, firstBody}, {second, secondBody}, {later, laterBody}} {
			received := requireUserHomeStoreGet(ctx, t, laptopClient, selected.object)
			key, err := laptopMove.keyForSegment(ctx, received)
			if err != nil {
				t.Fatalf("open the laptop's independent key for the moved object: %v", err)
			}
			requireUserHomeStoreContent(t, key, selected.object, received, selected.content)
		}
		t.Log("the NAS kept one exact copy of every selected segment, the laptop verified each with its own keys, and the skipped source segment remained")
		if stock != nil {
			stock.completed = true
		}
	})
}

type userHome4Phase string

const (
	userHome4AfterLostReply   userHome4Phase = "after-lost-acknowledgement"
	userHome4AfterReselection userHome4Phase = "after-reselection-copy"
	userHome4AfterRetirement  userHome4Phase = "after-source-retirement"
)

type userHome4StockRun struct {
	seed        string
	phase       userHome4Phase
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserHome4Schedule(t testing.TB) *userHome4StockRun {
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
		t.Fatal("HOME-4 scheduling requires the hosted stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	stock := &userHome4StockRun{seed: seedText}
	if chaos == "1" {
		phases := [...]userHome4Phase{userHome4AfterReselection, userHome4AfterRetirement, userHome4AfterLostReply}
		stock.phase = phases[seed%uint64(len(phases))]
	}
	return stock
}

func (stock *userHome4StockRun) at(phase userHome4Phase) bool {
	return stock != nil && stock.phase == phase
}

func (stock *userHome4StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := stock.phase != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("HOME-4 completed=%t, verified %d additional EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HOME-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// Stops the owned hosted EVS block while the separately admitted phone
// checks the moved NAS copy, then verifies the original hosted revision.
func (stock *userHome4StockRun) checkEvs(ctx context.Context, t testing.TB, world *World, phone *sidecart3.T3Device,
	writer *sidecar.SidecarIdentity, repoId, refId sidecar.Id, version uint64, want string, verifyNAS func()) {
	t.Helper()
	client, err := phone.EvsClient()
	if err != nil {
		t.Fatalf("open the phone's independent hosted EVS client: %v", err)
	}
	oid, err := sidecar.EvsGitBlobOid(strings.NewReader(want), int64(len(want)))
	if err != nil {
		t.Fatal(err)
	}
	repo := client.Repo(repoId)
	args := &sidecar.EvsReadArgs{RefId: &refId, Path: userHomeBackupSignedPath, Version: version, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body strings.Builder
		info, err := repo.ReadVersion(window, args, &body)
		return info, body.String(), err
	}
	check := func(info *sidecar.EvsFileInfo, body string, err error) {
		t.Helper()
		if err != nil || info == nil || info.RefId != refId || info.Path != args.Path || info.Version != version ||
			info.CommitVersion != version || info.GitOid != oid || info.PushId == (sidecar.Id{}) ||
			info.SignerSidecarId != writer.SidecarId || info.ClientId != writer.ClientId || body != want {
			t.Fatalf("the phone did not verify the original signed revision %d at %s: %v", version, stock.phase, err)
		}
	}
	before, original, err := read()
	check(before, original, err)
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's hosted EVS at %s: %v", stock.phase, err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || body != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero bytes at %s: %v", stock.phase, err)
	}
	t.Logf("HOME-4 phone observed retryable EVS 503 with zero bytes at %s", stock.phase)
	verifyNAS()
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatalf("the hosted EVS block did not remain stopped through the NAS read at %s", stock.phase)
	}
	t.Logf("HOME-4 phone verified the exact signed NAS copy while hosted EVS was stopped at %s", stock.phase)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart hosted EVS on its original stores at %s: %v", stock.phase, err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatalf("the hosted EVS block did not restart exactly once at %s", stock.phase)
	}
	after, recovered, err := read()
	check(after, recovered, err)
	if after.PushId != before.PushId || recovered != original {
		t.Fatalf("the phone did not verify the same hosted push and contents after restart at %s", stock.phase)
	}
	stock.cuts++
	t.Logf("HOME-4 phone recovered exact hosted revision %d after EVS restart at %s", version, stock.phase)
}

// A checkpoint records the selection and verification position. Locators
// and digests allow the resumed client to verify without retaining a body.
type userHomeMoveCheckpoint struct {
	Inventory      []string
	Selected       []userHomeMoveLocator
	Next           int
	ReleaseChecked bool
	Complete       bool
}

// Identifies the full ciphertext and the checkpoint inside its EVS segment.
type userHomeMoveLocator struct {
	Id         [sha256.Size]byte
	FileId     sidecar.Id
	RecordId   sidecar.Id
	Place      sidecar.EvsRecordPlace
	PaddedSize int64
}

// Each actor reopens the same checkpoint with its own authenticated socket and
// repo key. Only the fixture is authorized to remove its synthetic source.
type userHomeMove struct {
	source             server.BlobStore
	sourceRoot         string
	journalPath        string
	destination        *http.Client
	repoKey            *sidecar.EvsRepoKey
	repoKeyAt          func(context.Context, uint64) (*sidecar.EvsRepoKey, error)
	afterSourceRemoval func([sha256.Size]byte) error
}

// A response from the fixture's actual immutable holder.
type userHomeMoveHttpError struct {
	Status int
}

// Provides a status that the move can distinguish from a lost connection.
func (self *userHomeMoveHttpError) Error() string {
	return fmt.Sprintf("holder returned HTTP %d", self.Status)
}

// Persists a newly confirmed selection on the current source inventory.
func selectUserHomeMove(ctx context.Context, t testing.TB, source server.BlobStore, journalPath string, objects ...*userHomeStoreObject) {
	t.Helper()
	inventory, err := userHomeMoveInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := &userHomeMoveCheckpoint{Inventory: inventory}
	for _, object := range objects {
		checkpoint.Selected = append(checkpoint.Selected, userHomeMoveLocator{
			Id: object.id, FileId: object.fileId, RecordId: object.recordId, Place: object.place, PaddedSize: int64(len(object.sealed)),
		})
	}
	if err := saveUserHomeMove(journalPath, checkpoint); err != nil {
		t.Fatal(err)
	}
}

// Installs an immutable ciphertext object on the source's real local backend.
func putUserHomeMoveSource(ctx context.Context, t testing.TB, source server.BlobStore, object *userHomeStoreObject) {
	t.Helper()
	staged := filepath.Join(t.TempDir(), "sealed")
	if err := os.WriteFile(staged, object.sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := source.PutIfAbsent(ctx, userHomeMoveObjectKey(object.id), staged, "application/octet-stream")
	if err != nil || !created {
		t.Fatalf("create the selected source fixture object: %v", err)
	}
}

// A deterministic snapshot of the source's immutable segment identities.
func userHomeMoveInventory(ctx context.Context, source server.BlobStore) ([]string, error) {
	objects, err := source.List(ctx, userHomeStoreObjectPrefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(objects))
	for _, item := range objects {
		keys = append(keys, item.Key)
	}
	slices.Sort(keys)
	return keys, nil
}

// A content-addressed filename under the fixture's sealed segment directory.
func userHomeMoveObjectKey(id [sha256.Size]byte) string {
	return userHomeStoreObjectPrefix + hex.EncodeToString(id[:])
}

// The separate wire name for the same immutable ciphertext.
func userHomeMoveObjectPath(id [sha256.Size]byte) string {
	return "/objects/" + hex.EncodeToString(id[:])
}

// Reads the current durable position without sharing an earlier actor's state.
func loadUserHomeMove(path string) (*userHomeMoveCheckpoint, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var checkpoint userHomeMoveCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil {
		return nil, err
	}
	if checkpoint.Next < 0 || checkpoint.Next > len(checkpoint.Selected) ||
		checkpoint.ReleaseChecked && checkpoint.Next != len(checkpoint.Selected) || checkpoint.Complete && !checkpoint.ReleaseChecked {
		return nil, errors.New("invalid move journal position")
	}
	return &checkpoint, nil
}

// Writes the next state before acknowledging progress to the coordinator.
func saveUserHomeMove(path string, checkpoint *userHomeMoveCheckpoint) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, "move-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(checkpoint); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncUserHomeMoveDirectory(dir)
}

// Makes a rename or removal durable in this local fixture.
func syncUserHomeMoveDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// Includes only current source objects. Once release was verified, a
// previously removed selected object can be absent after a restart.
func (self *userHomeMove) checkSource(ctx context.Context, checkpoint *userHomeMoveCheckpoint) error {
	current, err := userHomeMoveInventory(ctx, self.source)
	if err != nil || slices.Equal(current, checkpoint.Inventory) {
		return err
	}
	if !checkpoint.ReleaseChecked {
		return errUserHomeMoveSourceChanged
	}
	for _, key := range current {
		if !slices.Contains(checkpoint.Inventory, key) {
			return errUserHomeMoveSourceChanged
		}
	}
	for _, key := range checkpoint.Inventory {
		if slices.Contains(current, key) {
			continue
		}
		if !slices.ContainsFunc(checkpoint.Selected, func(item userHomeMoveLocator) bool { return userHomeMoveObjectKey(item.Id) == key }) {
			return errUserHomeMoveSourceChanged
		}
	}
	return nil
}

// Advances only after the actual destination acknowledged the write and a
// second operation independently verified the object.
func (self *userHomeMove) copy(ctx context.Context) error {
	checkpoint, err := loadUserHomeMove(self.journalPath)
	if err != nil {
		return err
	}
	if err := self.checkSource(ctx, checkpoint); err != nil {
		return err
	}
	for checkpoint.Next < len(checkpoint.Selected) {
		selected := checkpoint.Selected[checkpoint.Next]
		file, err := self.source.Get(ctx, userHomeMoveObjectKey(selected.Id))
		if err != nil {
			return err
		}
		sealed, readErr := io.ReadAll(io.LimitReader(file, selected.PaddedSize+1))
		file.Close()
		if readErr != nil || int64(len(sealed)) != selected.PaddedSize || sha256.Sum256(sealed) != selected.Id {
			return errors.New("the source did not provide the exact selected ciphertext")
		}
		id := hex.EncodeToString(selected.Id[:])
		if _, err := self.request(ctx, http.MethodPut, selected, bytes.NewReader(sealed), id); err != nil {
			return err
		}
		if err := self.verify(ctx, selected); err != nil {
			return err
		}
		checkpoint.Next++
		if err := saveUserHomeMove(self.journalPath, checkpoint); err != nil {
			return err
		}
	}
	return nil
}

// Rechecks the entire destination before permitting removal of any source
// object. A durable release marker permits retry after an interrupted removal.
func (self *userHomeMove) retire(ctx context.Context) error {
	checkpoint, err := loadUserHomeMove(self.journalPath)
	if err != nil {
		return err
	}
	if err := self.checkSource(ctx, checkpoint); err != nil {
		return err
	}
	if checkpoint.Complete {
		return nil
	}
	if checkpoint.Next != len(checkpoint.Selected) {
		return errors.New("the move is still copying")
	}
	for _, selected := range checkpoint.Selected {
		if err := self.verify(ctx, selected); err != nil {
			return err
		}
	}
	if err := self.checkSource(ctx, checkpoint); err != nil {
		return err
	}
	checkpoint.ReleaseChecked = true
	if err := saveUserHomeMove(self.journalPath, checkpoint); err != nil {
		return err
	}
	for _, selected := range checkpoint.Selected {
		path := filepath.Join(self.sourceRoot, filepath.FromSlash(userHomeMoveObjectKey(selected.Id)))
		err := os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && self.afterSourceRemoval != nil {
			if err := syncUserHomeMoveDirectory(filepath.Join(self.sourceRoot, userHomeStoreObjectPrefix)); err != nil {
				return err
			}
			if err := self.afterSourceRemoval(selected.Id); err != nil {
				return err
			}
		}
	}
	if err := syncUserHomeMoveDirectory(filepath.Join(self.sourceRoot, userHomeStoreObjectPrefix)); err != nil {
		return err
	}
	checkpoint.Complete = true
	return saveUserHomeMove(self.journalPath, checkpoint)
}

// Checks the ciphertext digest and authenticates the whole EVS record with
// this coordinator's independently delivered repo key.
func (self *userHomeMove) verify(ctx context.Context, selected userHomeMoveLocator) error {
	sealed, err := self.request(ctx, http.MethodGet, selected, nil, "")
	if err != nil {
		return err
	}
	if int64(len(sealed)) != selected.PaddedSize || sha256.Sum256(sealed) != selected.Id {
		return errors.New("the destination ciphertext does not match the selected segment")
	}
	key, err := self.keyForSegment(ctx, sealed)
	if err != nil {
		return err
	}
	manifest, err := sidecar.NewEvsManifestKey(key)
	if err != nil {
		return err
	}
	fek, err := sidecar.NewEvsFekKey(key)
	if err != nil {
		return err
	}
	segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		return err
	}
	header, contents, err := segment.OpenRecord(manifest, selected.Place, selected.FileId, nil)
	if err != nil {
		return err
	}
	if header.RecordId != selected.RecordId || header.Generation != key.Generation() {
		return errors.New("the destination record does not match the selected locator")
	}
	_, err = io.Copy(io.Discard, contents)
	return err
}

// Transfers one known object through the fixture's actual private socket.
func (self *userHomeMove) request(ctx context.Context, method string, selected userHomeMoveLocator, body io.Reader, acknowledgement string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, "http://nas.invalid"+userHomeMoveObjectPath(selected.Id), body)
	if err != nil {
		return nil, err
	}
	response, err := self.destination.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && (method != http.MethodPut || response.StatusCode != http.StatusCreated) {
		return nil, &userHomeMoveHttpError{Status: response.StatusCode}
	}
	if acknowledgement != "" && response.Header.Get("ETag") != acknowledgement {
		return nil, errors.New("the holder acknowledged another object")
	}
	return io.ReadAll(io.LimitReader(response.Body, selected.PaddedSize+1))
}

// Cuts only the response after a real newly-created object acknowledgement.
type userHomeMoveDropAck struct {
	base    http.RoundTripper
	path    string
	dropped bool
}

// The next actor can safely resend the same digest to the immutable holder.
func (self *userHomeMoveDropAck) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.base.RoundTrip(request)
	if err == nil && !self.dropped && request.Method == http.MethodPut && request.URL.Path == self.path && response.StatusCode == http.StatusCreated {
		self.dropped = true
		response.Body.Close()
		return nil, errUserHomeMoveLostAck
	}
	return response, err
}
