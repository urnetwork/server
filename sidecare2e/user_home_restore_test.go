//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-6 uses a fixture inventory on disposable media. The holder sockets, EVS
// objects, signed config and exported GKM wraps are the real implementation.
// The storage export and import command and manifest format are pending.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const userHomeBackupCatalogFile = "fixture-inventory.json"

var errUserHomeBackupInventory = errors.New("export inventory mismatch")
var errUserHomeBackupNetwork = errors.New("export belongs to another network")
var errUserHomeBackupCode = errors.New("the words do not match the signed recovery binding")

// Sam exports through the NAS socket, then restores after the NAS disk and all
// original device sessions are gone. The restore has no running world or keys
// from an old device. It opens the signed data with the words and disk alone.
func TestE2eUserHome6PrivateExportRestore(t *testing.T) {
	runUserHomeBackup(t, false, nil)
}

// Restores the user's actual signed EVS file history on a fresh offline disk.
func TestE2eUserHome6(t *testing.T) {
	runUserHomeBackup(t, true, newUserHome6Qualification(t))
}

// Shares the private holder, removable media and recovery controls.
func runUserHomeBackup(t *testing.T, signedHistory bool, qualification *userHome6Qualification) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private export fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		media, destination := t.TempDir(), t.TempDir()
		contents := []string{
			strings.Repeat("Sam packed the cabin notebook on the export disk.\n", 1800),
			strings.Repeat("Sam packed the next year's receipt on the export disk.\n", 1700),
		}
		networkId, words := exportUserHomeBackup(t, media, contents, signedHistory, qualification)
		defer clear(words)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		original := snapshotUserHomeBackupMedia(t, media)
		for _, data := range original {
			if bytes.Contains(data, []byte(strings.Join(words, " "))) {
				t.Fatal("the export copied the recovery words")
			}
			for _, value := range contents {
				if bytes.Contains(data, []byte(value[:64])) {
					t.Fatal("the export exposed the fixture's plaintext")
				}
			}
		}
		code, err := sidecar.NewRecoveryCode(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		wrongWords, err := code.Words()
		code.Erase()
		if err != nil {
			t.Fatal(err)
		}
		defer clear(wrongWords)
		segmentName := ""
		for name := range original {
			if strings.HasPrefix(name, userHomeStoreObjectPrefix) {
				segmentName = name
				break
			}
		}
		if segmentName == "" {
			t.Fatal("the export contains no sealed segment")
		}
		type mediaControl struct {
			name      string
			networkId sidecar.Id
			words     []string
			want      error
			change    func(map[string][]byte)
		}
		controls := []mediaControl{
			{name: "missing words", networkId: networkId, want: sidecar.ErrRecoveryCodeWords},
			{name: "unrelated valid words", networkId: networkId, words: wrongWords, want: errUserHomeBackupCode},
			{name: "another network", networkId: sidecar.NewId(), words: words, want: errUserHomeBackupNetwork},
			{name: "missing segment", networkId: networkId, words: words, want: errUserHomeBackupInventory, change: func(files map[string][]byte) {
				delete(files, segmentName)
			}},
			{name: "changed segment", networkId: networkId, words: words, want: errUserHomeBackupInventory, change: func(files map[string][]byte) {
				files[segmentName][len(files[segmentName])/2] ^= 1
			}},
			{name: "added segment", networkId: networkId, words: words, want: errUserHomeBackupInventory, change: func(files map[string][]byte) {
				files[userHomeStoreObjectPrefix+"extra"] = []byte("synthetic extra object")
			}},
			{name: "altered catalog authentication", networkId: networkId, words: words, want: errUserHomeBackupInventory, change: func(files map[string][]byte) {
				var envelope userHomeBackupEnvelope
				if err := json.Unmarshal(files[userHomeBackupCatalogFile], &envelope); err != nil || len(envelope.Mac) != sha256.Size {
					t.Fatalf("read the valid fixture catalog authentication: %v", err)
				}
				envelope.Mac[0] ^= 1
				data, err := json.Marshal(&envelope)
				if err != nil {
					t.Fatal(err)
				}
				files[userHomeBackupCatalogFile] = data
			}},
		}
		if signedHistory {
			controls = append(controls, mediaControl{name: "an extra file at the export root", networkId: networkId, words: words, want: errUserHomeBackupInventory, change: func(files map[string][]byte) {
				files["extra.txt"] = []byte("unrelated text placed on the export medium")
			}})
		}
		for _, control := range controls {
			input := media
			if control.change != nil {
				files := snapshotUserHomeBackupMedia(t, media)
				control.change(files)
				input = t.TempDir()
				for name, data := range files {
					path := filepath.Join(input, filepath.FromSlash(name))
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := importUserHomeBackup(ctx, input, destination, control.networkId, control.words); !errors.Is(err, control.want) {
				t.Fatalf("restore with %s: %v", control.name, err)
			}
			if files, err := os.ReadDir(destination); err != nil || len(files) != 0 {
				t.Fatalf("restore with %s touched the fresh destination: %v", control.name, err)
			}
		}
		t.Log("foreign media, absent or unrelated words, and an altered catalog or inventory were refused before writing the replacement disk")
		if err := importUserHomeBackup(ctx, media, destination, networkId, words); err != nil {
			t.Fatalf("restore to the replacement's empty disk: %v", err)
		}
		catalogDirectory := media
		if signedHistory {
			disconnected := filepath.Join(t.TempDir(), "disconnected-export")
			if err := os.Rename(media, disconnected); err != nil {
				t.Fatalf("disconnect the selected export from the replacement: %v", err)
			}
			media, catalogDirectory = disconnected, destination
		}
		catalog, key, err := openUserHomeBackup(catalogDirectory, networkId, words)
		if err != nil {
			t.Fatalf("derive the replacement reader's key independently: %v", err)
		}
		if signedHistory && len(catalog.signedCheckpoints) != len(contents) {
			t.Fatal("the replacement did not authenticate the original signed file history")
		}
		reopened := server.NewLocalBlobStore(destination, userHomeStoreObjectPrefix)
		if objects, err := reopened.List(ctx, userHomeStoreObjectPrefix); err != nil || len(objects) != len(contents) {
			t.Fatalf("the replacement's disk does not hold every exported object: %v", err)
		}
		for index, object := range catalog.Objects {
			sealed, err := readUserHomeBackupObject(ctx, reopened, object)
			if err != nil {
				t.Fatal(err)
			}
			if signedHistory {
				checkpoint := catalog.signedCheckpoints[index]
				_, body, err := checkpoint.open(sealed)
				if err != nil || string(body) != contents[index] {
					t.Fatalf("reopen the signed revision %d from the replacement's disk: %v", index+1, err)
				}
				continue
			}
			reference := &userHomeStoreObject{id: object.Digest, fileId: object.FileId, recordId: object.RecordId, place: object.Place}
			requireUserHomeStoreContent(t, key, reference, sealed, contents[index])
		}
		after := snapshotUserHomeBackupMedia(t, media)
		if len(after) != len(original) {
			t.Fatal("restore changed the export's inventory")
		}
		for name, data := range original {
			if !bytes.Equal(data, after[name]) {
				t.Fatalf("restore changed the export's file %s", name)
			}
		}
		if signedHistory {
			t.Logf("after disconnecting the export, the offline replacement verified the original ref chain, file name, signer and both retained revisions of %s", userHomeBackupSignedPath)
		}
		t.Log("with the original devices and NAS gone, a fresh reader recovered both byte-exact sealed objects using only the saved words and export")
		if qualification != nil {
			qualification.completed = true
		}
	})
}

const (
	userHome6AfterMirror      = "after-signed-mirror"
	userHome6AfterRecovery    = "after-recovery-snapshot"
	userHome6AfterMediaExport = "after-sealed-media-export"
)

// The stock seed identifies the hosted staging read to interrupt during export.
type userHome6Qualification struct {
	checkpoint   string
	verifiedCuts int
	storeFaults  atomic.Int64
	completed    bool
}

// Reads the scheduled store variant and reports only after offline restore completes.
func newUserHome6Qualification(t *testing.T) *userHome6Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "store" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("HOME-6 scheduling requires the store stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	qualification := &userHome6Qualification{}
	wantCuts := 0
	if chaos == "1" {
		checkpoints := [...]string{userHome6AfterMirror, userHome6AfterRecovery, userHome6AfterMediaExport}
		qualification.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if storeFaults := qualification.storeFaults.Load(); !qualification.completed ||
			qualification.verifiedCuts != wantCuts || storeFaults != 0 {
			t.Fatalf("HOME-6 restored=%t, verified %d additional EVS stops (want %d), and observed %d injected store faults",
				qualification.completed, qualification.verifiedCuts, wantCuts, storeFaults)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HOME-6","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, chaos == "1", qualification.verifiedCuts)
	})
	return qualification
}

// The admitted phone witnesses one hosted staging outage and verifies the same signed revision after restart.
func (self *userHome6Qualification) checkEvs(ctx context.Context, t testing.TB, world *World, checkpoint string,
	laptop, phone *sidecart3.T3Device, repoId sidecar.Id, signedRef *userHomeBackupSignedRef, version uint64, want string,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	writerIdentity, readerIdentity := laptop.Sidecar().Identity(), phone.Sidecar().Identity()
	if writerIdentity == nil || readerIdentity == nil || writerIdentity.SidecarId == readerIdentity.SidecarId ||
		writerIdentity.ClientId == readerIdentity.ClientId || !phone.Sidecar().Admitted() {
		t.Fatal("the phone needs its own signed admission to verify recovery")
	}
	if signedRef == nil || version == 0 || uint64(len(signedRef.Records)) < version {
		t.Fatalf("the export has no verified signed record for revision %d", version)
	}
	record, tail, err := sidecar.ParseEvsBatchRecordFormat2(signedRef.Records[version-1])
	if err != nil || record == nil || !tail.Empty() || record.RefId != signedRef.RefId || record.RepoId != repoId ||
		record.PushId == (sidecar.Id{}) || record.SignerSidecarId != writerIdentity.SidecarId {
		t.Fatalf("read the previously verified signed export record for revision %d: %v", version, err)
	}
	client, err := phone.EvsClient()
	if err != nil {
		t.Fatalf("open the phone's hosted staging reader: %v", err)
	}
	repo := client.Repo(repoId)
	args := &sidecar.EvsReadArgs{
		RefId: &signedRef.RefId, Path: userHomeBackupSignedPath, Version: version,
		Fresh: true, MaxByteCount: int64(len(want)),
	}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body strings.Builder
		info, err := repo.ReadVersion(window, args, &body)
		return info, body.String(), err
	}
	verify := func(info *sidecar.EvsFileInfo, body string, err error) {
		t.Helper()
		if err != nil || info == nil || info.RefId != signedRef.RefId || info.Path != args.Path || info.Version != version ||
			info.CommitVersion != version || info.PushId != record.PushId || info.SignerSidecarId != writerIdentity.SidecarId ||
			info.ClientId != writerIdentity.ClientId || body != want {
			t.Fatalf("the phone did not read the original signed revision %d at %s: %v", version, checkpoint, err)
		}
	}
	verify(read())
	evs := world.Block(WorldBlockEvs)
	if evs.RunCount() != 1 || self.verifiedCuts != 0 {
		t.Fatal("HOME-6 needs the original hosted staging EVS run at its selected checkpoint")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned staging EVS at %s: %v", checkpoint, err)
	}
	info, body, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || body != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with no file bytes at %s: %v", checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatalf("the staging EVS did not remain stopped until the phone witnessed the outage at %s", checkpoint)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart staging EVS on the same stores at %s: %v", checkpoint, err)
	}
	if evs.RunCount() != 2 {
		t.Fatal("HOME-6 did not start exactly one replacement staging EVS run")
	}
	verify(read())
	self.verifiedCuts++
	t.Logf("HOME-6 phone witnessed a retryable EVS 503 and recovered original signed revision %d at %s", version, checkpoint)
}

// The fixture inventory carries the signed log and the two groups' real GKM
// records. It carries locators and object digests, never a repo key or words.
type userHomeBackupCatalog struct {
	NetworkId sidecar.Id
	MemberId  sidecar.Id
	RepoId    sidecar.Id
	Genesis   []byte
	Entries   [][]byte
	Rows      [][]byte
	Tip       *bridge.AuthPin
	ConfigKey userHomeBackupWrap
	RepoKey   userHomeBackupWrap
	Objects   []userHomeBackupObject
	SignedRef *userHomeBackupSignedRef `json:",omitempty"`

	signedCheckpoints []userHomeBackupSignedCheckpoint
	encodedEnvelope   []byte
}

// The real signed generations and newest member recovery wrap served by GKM.
type userHomeBackupWrap struct {
	Generations    [][]byte
	Wrap           []byte
	OpenGeneration uint64
}

// Names only the bytes and the EVS record needed by the independent reader.
type userHomeBackupObject struct {
	Digest   [sha256.Size]byte
	FileId   sidecar.Id
	RecordId sidecar.Id
	Place    sidecar.EvsRecordPlace
	Size     int64
}

// A fixture-only authenticated catalog, kept separate from the ciphertext.
type userHomeBackupEnvelope struct {
	Catalog []byte
	Mac     []byte
}

// Runs the exporting devices and NAS until completion, then stops the entire
// world and removes this fixture's physical holder directory before returning.
func exportUserHomeBackup(t testing.TB, media string, contents []string, signedHistory bool, qualification *userHome6Qualification) (sidecar.Id, []string) {
	t.Helper()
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
	if qualification != nil {
		world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { qualification.storeFaults.Add(1) })
	}
	ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
	defer cancel()
	network, err := world.AddNetwork(ctx, "sam-export", 3, nil)
	if err != nil {
		world.FailProgress(t, "admit Sam's NAS and exporting devices", err, nil)
	}
	if signedHistory {
		if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare the private EVS staging service: %v", err)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("Sam's network changed tier while preparing its local export: %s", tier)
		}
	}
	laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
	material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
	repoKey := material.laptopKey
	var signedRef *userHomeBackupSignedRef
	var objects []*userHomeStoreObject
	if signedHistory {
		signedRef, repoKey, objects = exportUserHomeBackupSignedRef(ctx, t, laptop, phone, material, contents)
	}
	qualification.checkEvs(ctx, t, world, userHome6AfterMirror, laptop, phone, material.repoId, signedRef, 1, contents[0])
	client := laptop.Follower().Client()
	configRepoId, err := sidecar.IdFromBytes(client.State().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	configKey, err := worldKeysAwaitGeneration(ctx, laptop, configRepoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := laptop.Sidecar().RotateRecovery(ctx, false, sidecar.SidecarActConfirmed, nil)
	if err != nil || recovery == nil || recovery.Entry == nil || len(recovery.Words) != 12 {
		t.Fatalf("bind Sam's twelve words with the real config writer: %v", err)
	}
	state, err := client.WaitFor(ctx, recovery.Entry.GetVersion())
	if err != nil || !state.OnChain(recovery.Entry) {
		t.Fatalf("the exporter did not verify Sam's recovery binding: %v", err)
	}
	args, err := laptop.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepoId, Role: sidecar.GkmScopeRoleRead}, {RepoId: material.repoId, Role: sidecar.GkmScopeRoleRead}})
	memberId := network.MemberId()
	waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
	defer waitCancel()
	var wraps *protocol.GkmRecoveryWrapsReply
	for {
		coverageErr := gkm.CheckRecoveryCoverage(waitCtx, memberId, recovery.KeySha256)
		if coverageErr == nil {
			wraps, err = gkm.RecoveryWraps(waitCtx, memberId, false)
			if err == nil {
				break
			}
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("wait for the actual GKM recovery wraps: %v", errors.Join(waitCtx.Err(), coverageErr, err))
		case <-time.After(150 * time.Millisecond):
		}
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sequencer.Read(ctx, network.NetworkId, 0)
	if err != nil || snapshot.More || snapshot.Tip == nil || len(snapshot.SignedGenesis) == 0 {
		t.Fatalf("read the real signed config snapshot for the export: %v", err)
	}
	verified, err := client.WaitFor(ctx, snapshot.Tip.GetVersion())
	if err != nil || !verified.OnChain(snapshot.Tip) || !verified.OnChain(recovery.Entry) {
		t.Fatalf("verify the exported snapshot on the device: %v", err)
	}
	catalog := userHomeBackupCatalog{
		NetworkId: sidecar.Id(network.NetworkId), MemberId: memberId, RepoId: material.repoId,
		Genesis: snapshot.SignedGenesis, Entries: snapshot.Entries, Rows: snapshot.Rows, Tip: snapshot.Tip,
		ConfigKey: exportUserHomeBackupWrap(ctx, t, gkm, wraps, configKey, recovery.KeySha256),
		RepoKey:   exportUserHomeBackupWrap(ctx, t, gkm, wraps, repoKey, recovery.KeySha256),
		SignedRef: signedRef,
	}
	qualification.checkEvs(ctx, t, world, userHome6AfterRecovery, laptop, phone, material.repoId, signedRef, 2, contents[1])
	ticketKeys := userHomeStoreTicketKeys(ctx, t, world)
	nasIdentity := nas.Sidecar().Identity()
	laptopClient := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
	defer laptopClient.CloseIdleConnections()
	phoneClient := newUserHomeStoreClient(phone.Sidecar(), nasIdentity)
	defer phoneClient.CloseIdleConnections()
	holderRoot, staging := t.TempDir(), t.TempDir()
	holder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, holderRoot)
	defer holder.close(t)
	if !signedHistory {
		for _, content := range contents {
			objects = append(objects, sealUserHomeStoreObject(t, repoKey, content))
		}
	}
	for _, object := range objects {
		catalog.Objects = append(catalog.Objects, userHomeBackupObject{
			Digest: object.id, FileId: object.fileId, RecordId: object.recordId, Place: object.place, Size: int64(len(object.sealed)),
		})
		requireUserHomeStorePut(ctx, t, laptopClient, object, http.StatusCreated)
	}
	capped := server.NewLocalBlobStoreWithMaxBytes(media, userHomeStoreObjectPrefix, catalog.Objects[0].Size)
	if _, err := copyUserHomeBackup(ctx, phoneClient, capped, staging, catalog.Objects); !errors.Is(err, server.ErrBlobCapacityExceeded) {
		t.Fatalf("the phone's first export did not stop at the disk cap: %v", err)
	}
	requireUserHomeStoreDisk(ctx, t, capped, objects[0])
	requireUserHomeStoreDisk(ctx, t, holder.store, objects...)

	holder.close(t)
	requireUserHomeStoreOffline(ctx, t, laptopClient, objects[1])
	expanded := server.NewLocalBlobStore(media, userHomeStoreObjectPrefix)
	if _, err := copyUserHomeBackup(ctx, laptopClient, expanded, staging, catalog.Objects); !errors.Is(err, sidecar.ErrSocketNoListener) {
		t.Fatalf("the resumed laptop export did not wait for the actual holder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(media, userHomeBackupCatalogFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the interrupted export offered a complete inventory: %v", err)
	}
	requireUserHomeStoreDisk(ctx, t, expanded, objects[0])
	reopened := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, holderRoot)
	defer reopened.close(t)
	if fetched, err := copyUserHomeBackup(ctx, laptopClient, expanded, staging, catalog.Objects); err != nil || fetched != 1 {
		t.Fatalf("the resumed export did not reuse its verified media object: fetched %d, %v", fetched, err)
	}
	if err := sealUserHomeBackupCatalog(media, &catalog, repoKey); err != nil {
		t.Fatal(err)
	}
	requireUserHomeStoreDisk(ctx, t, expanded, objects...)
	t.Log("the phone exported through the signed NAS socket, and the laptop reused the first disk object after the cap and holder outage")
	qualification.checkEvs(ctx, t, world, userHome6AfterMediaExport, laptop, phone, material.repoId, signedRef, 2, contents[1])
	if qualification != nil && (world.Block(WorldBlockEvs).RunCount() != 1+qualification.verifiedCuts ||
		world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(WorldBlockSockets).RunCount() != 1) {
		t.Fatal("HOME-6 did not retain the expected hosted block runs")
	}
	reopened.close(t)
	world.Close()
	if err := os.RemoveAll(holderRoot); err != nil {
		t.Fatalf("lose the fixture's original NAS disk: %v", err)
	}
	if _, err := os.Stat(holderRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the original NAS disk is still available: %v", err)
	}
	return catalog.NetworkId, recovery.Words
}

// Takes the newest real wrap and all signed generations needed to reach the
// version held before binding completion rotated the group.
func exportUserHomeBackupWrap(ctx context.Context, t testing.TB, api *sidecar.GkmApi, wraps *protocol.GkmRecoveryWrapsReply, key *sidecar.EvsRepoKey, binding []byte) userHomeBackupWrap {
	t.Helper()
	groupId, generation := key.GroupId(), key.Generation()
	var newest *protocol.GkmRecoveryWrap
	for _, wrap := range wraps.GetWraps() {
		if bytes.Equal(wrap.GetGroupId(), groupId.Bytes()) && wrap.GetGeneration() >= generation &&
			bytes.Equal(wrap.GetBindingPrefix(), binding[:8]) && wrap.GetGeneration() > newest.GetGeneration() {
			newest = wrap
		}
	}
	if newest == nil {
		t.Fatalf("the exported binding has no current wrap for group %s at or beyond generation %d", groupId, generation)
	}
	reply, err := api.Generations(ctx, key.RepoId(), groupId, 0)
	if err != nil || uint64(len(reply.GetGenerations())) < newest.GetGeneration() {
		t.Fatalf("export the signed GKM ladder through generation %d: %v", newest.GetGeneration(), err)
	}
	options := proto.MarshalOptions{Deterministic: true}
	proof := userHomeBackupWrap{OpenGeneration: generation}
	for _, rotate := range reply.GetGenerations()[:newest.GetGeneration()] {
		data, err := options.Marshal(rotate)
		if err != nil {
			t.Fatal(err)
		}
		proof.Generations = append(proof.Generations, data)
	}
	proof.Wrap, err = options.Marshal(newest)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

// Only media objects whose complete size and digest already match can be
// skipped on resume. Every other object is fetched on a fresh signed socket.
func copyUserHomeBackup(ctx context.Context, source *http.Client, media server.BlobStore, staging string, objects []userHomeBackupObject) (int, error) {
	fetched := 0
	for _, object := range objects {
		_, err := readUserHomeBackupObject(ctx, media, object)
		if err == nil {
			continue
		}
		if !server.IsBlobNotFound(err) {
			return fetched, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nas.invalid/objects/"+hex.EncodeToString(object.Digest[:]), nil)
		if err != nil {
			return fetched, err
		}
		response, err := source.Do(request)
		if err != nil {
			return fetched, err
		}
		data, readErr := io.ReadAll(io.LimitReader(response.Body, object.Size+1))
		response.Body.Close()
		if readErr != nil || response.StatusCode != http.StatusOK || !object.matches(data) {
			return fetched, fmt.Errorf("export read from holder: %s, %w", response.Status, errors.Join(readErr, errUserHomeBackupInventory))
		}
		fetched++
		if err := installUserHomeBackupObject(ctx, media, staging, object, data); err != nil {
			return fetched, err
		}
	}
	return fetched, nil
}

// Matches the actual stored ciphertext, including its sealed record and padding.
func (self userHomeBackupObject) matches(data []byte) bool {
	return self.Size == int64(len(data)) && self.Digest == sha256.Sum256(data)
}

// The immutable object key known to the holder and both removable disks.
func (self userHomeBackupObject) key() string {
	return userHomeStoreObjectPrefix + hex.EncodeToString(self.Digest[:])
}

// Reads a bounded and fully checked sealed object from either local backend.
func readUserHomeBackupObject(ctx context.Context, store server.BlobStore, object userHomeBackupObject) ([]byte, error) {
	file, err := store.Get(ctx, object.key())
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, object.Size+1))
	if err != nil {
		return nil, err
	}
	if !object.matches(data) {
		return nil, errUserHomeBackupInventory
	}
	return data, nil
}

// Staging is off the capped volume. Only the real backend accounts the copy.
func installUserHomeBackupObject(ctx context.Context, store server.BlobStore, staging string, object userHomeBackupObject, data []byte) error {
	file, err := os.CreateTemp(staging, "sealed-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	created, err := store.PutIfAbsent(ctx, object.key(), file.Name(), "application/octet-stream")
	if err == nil && !created {
		return errors.New("fixture object already appeared at the destination")
	}
	return err
}

// This test-only tag binds the exact inventory to the recovered data key.
func userHomeBackupMac(repoKey *sidecar.EvsRepoKey, catalog []byte) ([]byte, error) {
	secret, err := repoKey.DeriveKey(sidecar.EvsKeyPurposeManifest, nil)
	if err != nil {
		return nil, err
	}
	defer clear(secret)
	manifestKey, err := hkdf.Key(sha256.New, secret, nil, "sidecare2e HOME-6 fixture inventory", sha256.Size)
	if err != nil {
		return nil, err
	}
	defer clear(manifestKey)
	mac := hmac.New(sha256.New, manifestKey)
	mac.Write(catalog)
	return mac.Sum(nil), nil
}

// Writes the completion marker after the last object is present on media.
func sealUserHomeBackupCatalog(media string, catalog *userHomeBackupCatalog, repoKey *sidecar.EvsRepoKey) error {
	body, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	mac, err := userHomeBackupMac(repoKey, body)
	if err != nil {
		return err
	}
	envelope, err := json.Marshal(&userHomeBackupEnvelope{Catalog: body, Mac: mac})
	if err != nil {
		return err
	}
	return writeUserHomeBackupCatalog(media, envelope)
}

// Records the completed inventory only after its sealed objects are present.
func writeUserHomeBackupCatalog(media string, envelope []byte) error {
	file, err := os.CreateTemp(media, "inventory-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(envelope)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(media, userHomeBackupCatalogFile))
}

// Replays the signed config off media. The two recovered generations require
// signatures and the code's bound X-Wing key. The recovered config key opens
// the exact signed RecoveryBind and checks its signed Genesis anchor.
func openUserHomeBackup(media string, networkId sidecar.Id, words []string) (*userHomeBackupCatalog, *sidecar.EvsRepoKey, error) {
	body, err := os.ReadFile(filepath.Join(media, userHomeBackupCatalogFile))
	if err != nil {
		return nil, nil, err
	}
	var envelope userHomeBackupEnvelope
	var catalog userHomeBackupCatalog
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(envelope.Catalog, &catalog); err != nil {
		return nil, nil, err
	}
	if catalog.NetworkId != networkId {
		return nil, nil, errUserHomeBackupNetwork
	}
	code, err := sidecar.ParseRecoveryCode(strings.Join(words, " "))
	if err != nil {
		return nil, nil, err
	}
	keys, err := code.Keys()
	if err != nil {
		return nil, nil, err
	}
	defer keys.Erase()
	retained := &sidecar.ConfigRetained{SignedGenesis: catalog.Genesis, Entries: catalog.Entries, Rows: map[[sha256.Size]byte][]byte{}}
	for _, rows := range catalog.Rows {
		retained.Rows[sha256.Sum256(rows)] = rows
	}
	log, err := sidecar.RestoreConfigLogRowsOnly(nil, retained, nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("verify the export's signed config log: %w", err)
	}
	state := log.State()
	if state.NetworkId() != networkId || !bytes.Equal(state.Genesis().GetOwnerMemberId(), catalog.MemberId.Bytes()) ||
		!proto.Equal(log.Pin(), catalog.Tip) || state.Repo(catalog.RepoId) == nil {
		return nil, nil, errors.New("the export's signed config does not name this network, owner and repo")
	}
	binding := state.CurrentBinding(catalog.MemberId)
	if binding == nil || !bytes.Equal(binding.GetKeySha256(), keys.KeySha256()) {
		return nil, nil, errUserHomeBackupCode
	}
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		return nil, nil, err
	}
	configKey, err := catalog.ConfigKey.open(state, catalog.MemberId, configRepoId, keys)
	if err != nil {
		return nil, nil, fmt.Errorf("open the exported config key: %w", err)
	}
	if err := verifyUserHomeBackupBinding(&catalog, state, binding, configKey, keys); err != nil {
		return nil, nil, err
	}
	repoKeys, err := catalog.RepoKey.openLadder(state, catalog.MemberId, catalog.RepoId, keys)
	if err != nil {
		return nil, nil, fmt.Errorf("open the exported data key: %w", err)
	}
	repoKey := repoKeys[catalog.RepoKey.OpenGeneration-1]
	mac, err := userHomeBackupMac(repoKey, envelope.Catalog)
	if err != nil {
		return nil, nil, err
	}
	if !hmac.Equal(envelope.Mac, mac) {
		return nil, nil, errUserHomeBackupInventory
	}
	if catalog.SignedRef != nil {
		keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
			if generation == 0 || generation > uint64(len(repoKeys)) {
				return nil, sidecar.ErrGkmKeyMissing
			}
			return repoKeys[generation-1], nil
		}
		if err := catalog.verifySignedHistory(state, keyOf); err != nil {
			return nil, nil, fmt.Errorf("verify the export's signed file history: %w", err)
		}
		catalog.encodedEnvelope = body
	}
	return &catalog, repoKey, nil
}

// Verifies every signed generation before opening the genuine recovery wrap
// and walking the real GKM ladder back to the required record generation.
func (self userHomeBackupWrap) open(state *sidecar.ConfigState, memberId sidecar.Id, repoId sidecar.Id, keys *sidecar.RecoveryKeys) (*sidecar.EvsRepoKey, error) {
	ladder, err := self.openLadder(state, memberId, repoId, keys)
	if err != nil {
		return nil, err
	}
	return ladder[self.OpenGeneration-1], nil
}

// Opens each authenticated generation so file content and path epochs can use
// the separate keys named by the original signed record.
func (self userHomeBackupWrap) openLadder(state *sidecar.ConfigState, memberId sidecar.Id, repoId sidecar.Id, keys *sidecar.RecoveryKeys) ([]*sidecar.EvsRepoKey, error) {
	wrap := &protocol.GkmRecoveryWrap{}
	if err := proto.Unmarshal(self.Wrap, wrap); err != nil {
		return nil, err
	}
	groupId, err := sidecar.IdFromBytes(wrap.GetGroupId())
	if err != nil {
		return nil, err
	}
	if self.OpenGeneration == 0 || self.OpenGeneration > wrap.GetGeneration() || uint64(len(self.Generations)) != wrap.GetGeneration() {
		return nil, errors.New("the export lacks the complete GKM ladder")
	}
	generations := make([]*sidecar.GkmGeneration, 0, len(self.Generations))
	for index, signed := range self.Generations {
		generation, err := sidecar.ParseGenRotate(signed, groupId, uint64(index+1), func(signerId sidecar.Id) ([]byte, error) {
			return state.IdentityKey(signerId), nil
		})
		if err != nil {
			return nil, err
		}
		if !state.OnChain(generation.Rotate.GetAuth()) || !bytes.Equal(generation.Rotate.GetRepoId(), repoId.Bytes()) {
			return nil, errors.New("the signed GKM generation names another repo or config chain")
		}
		generations = append(generations, generation)
	}
	newest := generations[len(generations)-1]
	binding := keys.KeySha256()
	if !bytes.Equal(wrap.GetBindingPrefix(), binding[:8]) || !bytes.Equal(wrap.GetCommitmentPrefix(), newest.Rotate.GetCommitment()[:8]) {
		return nil, errors.New("the exported GKM wrap names another binding or commitment")
	}
	privateKey, err := keys.XwingPrivateKey()
	if err != nil {
		return nil, err
	}
	top, err := sidecar.OpenGkmRecoveryWrap(wrap.GetCiphertext(), newest, &sidecar.GkmRecoveryArgs{
		MemberId: memberId, GroupId: groupId, BindingKeySha256: binding,
	}, privateKey)
	if err != nil {
		return nil, err
	}
	return sidecar.OpenGkmLadder(top, generations[:len(generations)-1])
}

// Binds the recovered config generation and both code keys to the signed
// genesis through the real RecoveryBind carried in the saved log.
func verifyUserHomeBackupBinding(catalog *userHomeBackupCatalog, state *sidecar.ConfigState, row *bridge.RecoveryBindingRow, configKey *sidecar.EvsRepoKey, keys *sidecar.RecoveryKeys) error {
	for _, data := range catalog.Entries {
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(data, entry); err != nil {
			return err
		}
		if entry.GetN() != row.GetAt() || entry.GetKind() != bridge.AuthEntryKindStatement {
			continue
		}
		signed := &bridge.Signed{}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			return err
		}
		signerId, err := sidecar.IdFromBytes(row.GetSigner())
		if err != nil || !bytes.Equal(signed.GetSignerId(), signerId.Bytes()) {
			return errors.New("the exported binding names a different signer")
		}
		const signedType = bridge.SignedType_SIGNED_RECOVERY_BIND
		if err := bridge.VerifySigned(signed, bridge.SignedPurposeAuthority, signedType, bridge.SignedKeyAlgEd25519, state.IdentityKey(signerId)); err != nil {
			return err
		}
		bind := &protocol.RecoveryBind{}
		if err := proto.Unmarshal(signed.GetBody(), bind); err != nil {
			return err
		}
		if !bytes.Equal(bind.GetMemberId(), catalog.MemberId.Bytes()) || !bytes.Equal(bind.GetEd25519PublicKeySha256(), keys.KeySha256()) {
			return errUserHomeBackupCode
		}
		body := &protocol.RecoveryBindBody{}
		if _, err := sidecar.OpenConfigBody(bind.GetSealedBody(), sidecar.NewConfigSealContext(signedType, bind.GetHeader()), func(generation uint64) *sidecar.EvsRepoKey {
			if generation == configKey.Generation() {
				return configKey
			}
			return nil
		}, body); err != nil {
			return err
		}
		if !bytes.Equal(body.GetEd25519PublicKey(), keys.Ed25519PublicKey()) || !bytes.Equal(body.GetXwingPublicKey(), keys.XwingPublicKey()) {
			return errUserHomeBackupCode
		}
		genesisSha256 := sha256.Sum256(catalog.Genesis)
		return sidecar.VerifyRecoveryGenesisSig(body.GetEd25519PublicKey(), catalog.NetworkId, genesisSha256[:], body.GetGenesisSig())
	}
	return errors.New("the export lacks the signed recovery binding")
}

// Completes all inventory validation before taking the first destination write.
func importUserHomeBackup(ctx context.Context, media string, destination string, networkId sidecar.Id, words []string) error {
	catalog, _, err := openUserHomeBackup(media, networkId, words)
	if err != nil {
		return err
	}
	if catalog.SignedRef != nil {
		if err := checkUserHomeBackupMediaRoot(media); err != nil {
			return err
		}
	}
	source := server.NewLocalBlobStore(media, userHomeStoreObjectPrefix)
	files, err := os.ReadDir(filepath.Join(media, userHomeStoreObjectPrefix))
	if err != nil || len(files) != len(catalog.Objects) {
		return errUserHomeBackupInventory
	}
	data := make([][]byte, 0, len(catalog.Objects))
	for index, object := range catalog.Objects {
		sealed, err := readUserHomeBackupObject(ctx, source, object)
		if err != nil {
			return fmt.Errorf("verify the selected object: %w", errors.Join(err, errUserHomeBackupInventory))
		}
		if catalog.SignedRef != nil {
			header, _, err := catalog.signedCheckpoints[index].open(sealed)
			if err != nil || header.RecordId != object.RecordId {
				return fmt.Errorf("verify the signed checkpoint before restore: %w", errors.Join(err, errUserHomeBackupInventory))
			}
		}
		data = append(data, sealed)
	}
	staging, err := os.MkdirTemp("", "home6-restore-objects-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	store := server.NewLocalBlobStore(destination, userHomeStoreObjectPrefix)
	for index, object := range catalog.Objects {
		if err := installUserHomeBackupObject(ctx, store, staging, object, data[index]); err != nil {
			return err
		}
	}
	if catalog.SignedRef != nil {
		return writeUserHomeBackupCatalog(destination, catalog.encodedEnvelope)
	}
	return nil
}

// Reads all media bytes to check that import made no changes to the export.
func snapshotUserHomeBackupMedia(t testing.TB, media string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(media, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(media, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		files[filepath.ToSlash(name)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
