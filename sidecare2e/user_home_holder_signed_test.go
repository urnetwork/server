//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-3 places an ordinary signed file history on a private disk holder.
// The immutable holder and the encrypted catalog's locator are fixtures.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// Sam moves two retained revisions to the NAS, returns after a listener
// outage, and admits a tablet that verifies the same history on the same disk.
func TestE2eUserHome3SignedDiskHolder(t *testing.T) {
	requireLoopbackOnly(t, "the private holder scenario")
	const (
		afterPhoneCache      = "after the phone caches revision one"
		afterPlacementReplay = "after the laptop retries placement"
		afterTabletRead      = "after the tablet verifies both revisions with EVS stopped"
	)
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	scheduled := legSet || variantSet || chaosSet
	var faultCheckpoint string
	var verifiedCuts int
	var storeFaults atomic.Int64
	var completed bool
	if scheduled {
		seedText := os.Getenv(worldBurstSeedEnv)
		seed, err := strconv.ParseUint(seedText, 10, 64)
		if leg != "stack" || variant != "store" || (chaosMode != "0" && chaosMode != "1") ||
			err != nil || strconv.FormatUint(seed, 10) != seedText {
			t.Fatal("the HOME-3 schedule requires the store stack variant, an explicit chaos mode and a canonical decimal seed")
		}
		chaos := chaosMode == "1"
		wantCuts := 0
		if chaos {
			checkpoints := [...]string{afterPhoneCache, afterPlacementReplay, afterTabletRead}
			faultCheckpoint = checkpoints[seed%uint64(len(checkpoints))]
			wantCuts = 1
		}
		// Report after the test environment and world have finished their own cleanup.
		t.Cleanup(func() {
			if t.Failed() || t.Skipped() {
				return
			}
			unexpected := storeFaults.Load()
			if !completed || verifiedCuts != wantCuts || unexpected != 0 {
				t.Fatalf("HOME-3 finished=%t, verified %d extra NAS cuts (want %d), and observed %d store fault plans",
					completed, verifiedCuts, wantCuts, unexpected)
			}
			t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HOME-3","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
				leg, variant, seedText, chaos, verifiedCuts)
		})
	}
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		closing.join(settings)
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		world := NewWorld(t, settings)
		defer world.Close()
		if scheduled {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-home-signed-holder", 3, nil)
		if err != nil {
			world.FailProgress(t, "admit Sam's laptop, phone and NAS", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare the private EVS authoring fixture: %v", err)
		}
		// The history is authored in the hosted store, which since entry 23 only a plan keeps, and the NAS holds a copy of
		// it. TestE2eUserHome3 walks the case on Community, where the NAS holds the one store.
		if plan := model.GetNetworkStoragePlan(ctx, network.NetworkId); !plan.Hosted {
			t.Fatalf("Sam's laptop needs the hosted store to write its history, got %+v", plan)
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		history := authorUserHome3History(ctx, t, laptop, material)
		history.awaitKeys(ctx, t, phone)
		nasIdentity := nas.Sidecar().Identity()
		root := t.TempDir()
		var holder *userHomeStoreHolder
		var visits <-chan *protocol.SocketTicket
		openHolder := func() {
			nextVisits := make(chan *protocol.SocketTicket, 2)
			holder = startUserHome3LiveDiscoveryHolder(ctx, t, world, nas, laptop.Sidecar().Identity().ClientId, material.repoId, root, nextVisits)
			visits = nextVisits
		}
		openHolder()
		defer func() {
			holder.close(t)
		}()

		// The scheduled fault adds a separate withdrawal to the ordinary journey.
		// Fresh reads and matching tickets on both sides witness the same signed
		// bytes before and after reopening the disk under a new listen ID.
		interruptHolderAt := func(checkpoint string, device *sidecart3.T3Device, reader *userHome3PlacementClient,
			minimumPolicy uint64, listenId []byte,
		) []byte {
			if faultCheckpoint != checkpoint {
				return listenId
			}
			readSignedRevision := func(reader *userHome3PlacementClient, expectedListenId []byte) ([sha256.Size]byte, []byte) {
				points := history.readCatalog(ctx, t, device, reader.Client)
				observedListenId := reader.requireVisit(ctx, t, visits, expectedListenId)
				point := points[0]
				sealed := readUserHome3Segment(ctx, t, reader.Client, point.digest, int64(point.size))
				reader.requireVisit(ctx, t, visits, observedListenId)
				requireUserHome3Revision(t, point, sealed, history.contents[0])
				return point.digest, observedListenId
			}
			before, previousListenId := readSignedRevision(reader, listenId)
			holder.close(t)
			requireUserHomeStoreOffline(ctx, t, reader.Client, &userHomeStoreObject{id: before})
			t.Logf("HOME-3 extra NAS withdrawal %s returned the typed no-listener error to %s", checkpoint, device.Name)

			openHolder()
			requireUserHomeStoreDisk(ctx, t, holder.store, history.objects...)
			name, token := discoverUserHome3StoreName(ctx, t, world, device)
			recovered := newUserHome3PlacementClient(device, nasIdentity, name, token, minimumPolicy)
			defer recovered.CloseIdleConnections()
			after, recoveredListenId := readSignedRevision(recovered, nil)
			if after != before || bytes.Equal(previousListenId, recoveredListenId) {
				t.Fatal("the extra NAS recovery did not serve the same sealed revision from a fresh listener")
			}
			verifiedCuts++
			t.Logf("HOME-3 extra NAS recovery %s delivered the original signed revision to %s on a fresh listener", checkpoint, device.Name)
			return recoveredListenId
		}

		laptopName, laptopToken := discoverUserHome3StoreName(ctx, t, world, laptop)
		phoneName, phoneToken := discoverUserHome3StoreName(ctx, t, world, phone)
		writer := newUserHome3PlacementClient(laptop, nasIdentity, laptopName, laptopToken, 0)
		defer writer.CloseIdleConnections()
		reader := newUserHome3PlacementClient(phone, nasIdentity, phoneName, phoneToken, 0)
		defer reader.CloseIdleConnections()
		var firstListenId []byte
		for _, object := range history.objects {
			requireUserHomeStorePut(ctx, t, writer.Client, object, http.StatusCreated)
			firstListenId = writer.requireVisit(ctx, t, visits, firstListenId)
		}
		requireUserHomeStoreDisk(ctx, t, holder.store, history.objects...)
		phoneCheckpoints := history.readCatalog(ctx, t, phone, reader.Client)
		reader.requireVisit(ctx, t, visits, firstListenId)
		warm, cold := phoneCheckpoints[0], phoneCheckpoints[1]
		cached := readUserHome3Segment(ctx, t, reader.Client, warm.digest, int64(warm.size))
		reader.requireVisit(ctx, t, visits, firstListenId)
		requireUserHome3Revision(t, warm, cached, history.contents[0])
		t.Log("the phone verified the laptop's signed notebook history from the authorized NAS and cached just the first revision")
		firstListenId = interruptHolderAt(afterPhoneCache, phone, reader, 0, firstListenId)

		holder.close(t)
		requireUserHomeStoreOffline(ctx, t, reader.Client, &userHomeStoreObject{id: cold.digest})
		requireUserHome3Revision(t, warm, cached, history.contents[0])
		t.Log("while the NAS was withdrawn, the signed cached revision opened and the uncached revision had no listener")

		openHolder()
		requireUserHomeStoreDisk(ctx, t, holder.store, history.objects...)
		returnedName, returnedToken := discoverUserHome3StoreName(ctx, t, world, phone)
		returnedReader := newUserHome3PlacementClient(phone, nasIdentity, returnedName, returnedToken, 0)
		defer returnedReader.CloseIdleConnections()
		reopenedCheckpoints := history.readCatalog(ctx, t, phone, returnedReader.Client)
		reopenedListenId := returnedReader.requireVisit(ctx, t, visits, nil)
		if bytes.Equal(reopenedListenId, firstListenId) {
			t.Fatal("the restarted NAS did not register a fresh listener on its original disk")
		}
		cold = reopenedCheckpoints[1]
		recovered := readUserHome3Segment(ctx, t, returnedReader.Client, cold.digest, int64(cold.size))
		returnedReader.requireVisit(ctx, t, visits, reopenedListenId)
		requireUserHome3Revision(t, cold, recovered, history.contents[1])
		for _, object := range history.objects {
			requireUserHomeStorePut(ctx, t, writer.Client, object, http.StatusOK)
			writer.requireVisit(ctx, t, visits, reopenedListenId)
		}
		requireUserHomeStoreDisk(ctx, t, holder.store, history.objects...)
		t.Log("the phone verified the uncached signed revision after restart. Retrying the laptop's placement left the same three immutable NAS objects")
		reopenedListenId = interruptHolderAt(afterPlacementReplay, phone, returnedReader, 0, reopenedListenId)

		tablet, tabletName, tabletToken, grantVersion := admitUserHome3Tablet(ctx, t, world, network, laptop, phone, nas, material.repoId)
		history.awaitKeys(ctx, t, tablet)
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("disconnect the private authoring service before tablet readback: %v", err)
		}
		if _, available := world.Block(WorldBlockEvs).Status(); available {
			t.Fatal("the authoring service was still available for the tablet")
		}
		tabletReader := newUserHome3PlacementClient(tablet, nasIdentity, tabletName, tabletToken, grantVersion)
		defer tabletReader.CloseIdleConnections()
		tabletCheckpoints := history.readCatalog(ctx, t, tablet, tabletReader.Client)
		tabletReader.requireVisit(ctx, t, visits, reopenedListenId)
		for index, checkpoint := range tabletCheckpoints {
			sealed := readUserHome3Segment(ctx, t, tabletReader.Client, checkpoint.digest, int64(checkpoint.size))
			tabletReader.requireVisit(ctx, t, visits, reopenedListenId)
			requireUserHome3Revision(t, checkpoint, sealed, history.contents[index])
		}
		requireUserHomeStoreDisk(ctx, t, holder.store, history.objects...)
		t.Log("with authoring EVS stopped, the new tablet independently verified both original signed revisions over the same restarted NAS registration")
		interruptHolderAt(afterTabletRead, tablet, tabletReader, grantVersion, reopenedListenId)
		if _, available := world.Block(WorldBlockEvs).Status(); available {
			t.Fatal("the authoring service became available during the tablet's private NAS readback")
		}
		// the hosted service comes back, and the shared close reads the history there
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("start the authoring service again: %v", err)
		}
		closeUserHomeFixture(ctx, t, closing, world, network, tablet, material.repoId, history.contents[:],
			"sidecar_admit by laptop", "repo_grant by laptop")
		completed = true
	})
}

// The laptop's expected acknowledgements and three sealed objects. Readers
// start with only the encrypted catalog locator and their own key delivery.
type userHome3History struct {
	repoId     sidecar.Id
	writerId   sidecar.Id
	refId      sidecar.Id
	chain      [sha256.Size]byte
	pushIds    [2]sidecar.Id
	contents   [2]string
	generation uint64
	catalog    userHomeBackupObject
	objects    []*userHomeStoreObject
}

// Authors a retained file normally and archives the original mirrored pushes
// and encrypted checkpoints. The private authoring service stays separate.
func authorUserHome3History(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, material *userHomeStoreMaterial) *userHome3History {
	t.Helper()
	client, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !client.Format2Admitted() {
		select {
		case <-tick.C:
		case <-ready.Done():
			t.Fatalf("wait for the laptop's Format 2 authoring scope: %v", ready.Err())
		}
	}
	repoId := material.repoId
	shrinkAt := laptop.Follower().VerifiedState().Repo(repoId).GetHoldersShrunkAt()
	if material.laptopKey.Auth().GetVersion() < shrinkAt {
		key, err := worldKeysAwaitGeneration(ctx, laptop, repoId, material.laptopKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || key == nil || key.Auth().GetVersion() < shrinkAt {
			t.Fatalf("wait for the writer generation covering the signed holder policy: %v", err)
		}
	}
	history := &userHome3History{
		repoId: repoId, writerId: laptop.Sidecar().Identity().SidecarId,
		contents: [2]string{
			strings.Repeat("Sam's first signed workshop notebook was put on the always-on NAS.\n", 1200),
			strings.Repeat("Sam's revised signed workshop notebook was kept as its own revision.\n", 1250),
		},
	}
	repo := client.Repo(repoId)
	for index, content := range history.contents {
		expected := uint64(index + 1)
		ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: userHomeBackupSignedPath, Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
			Content: strings.NewReader(content), Size: int64(len(content)),
		})
		if err != nil || ack == nil || ack.Version != expected || ack.PathVersion != expected || ack.PushId == (sidecar.Id{}) {
			t.Fatalf("write signed workshop revision %d: %v", expected, err)
		}
		history.pushIds[index] = ack.PushId
	}
	mirror, err := sidecar.NewEvsMirror(client, repoId, nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, err := mirror.Sync(ctx)
	if err != nil || synced == nil || synced.MissingCount != 0 || synced.VersionCount != len(history.pushIds) {
		t.Fatalf("mirror both accepted workshop revisions: %v", err)
	}
	store := mirror.Store()
	refs, err := store.Refs()
	if err != nil || len(refs) != 1 || refs[0].Version != uint64(len(history.pushIds)) {
		t.Fatalf("the laptop's mirror lacked the acknowledged main ref: %v", err)
	}
	history.refId, history.chain = refs[0].RefId, refs[0].Chain
	ref := &userHomeBackupSignedRef{RefId: history.refId, Chain: history.chain}
	for _, pushId := range history.pushIds {
		key := sidecar.EvsMirrorRecordKey(pushId, 0)
		ref.Records = append(ref.Records, readUserHomeBackupMirror(t, store, key, sidecar.EvsSegmentMaxByteCount))
	}
	checkpoints := history.verify(ctx, t, laptop, ref)
	for index, checkpoint := range checkpoints {
		sealed := readUserHomeBackupMirror(t, store, sidecar.EvsMirrorSegmentKey(checkpoint.digest[:]), int64(checkpoint.size))
		header, body, err := checkpoint.open(sealed)
		if err != nil || string(body) != history.contents[index] {
			t.Fatalf("the laptop's mirror lacked the original signed workshop revision %d: %v", index+1, err)
		}
		history.objects = append(history.objects, &userHomeStoreObject{
			id: checkpoint.digest, fileId: checkpoint.fileId, recordId: header.RecordId, place: checkpoint.place, sealed: sealed,
		})
		history.generation = max(history.generation, checkpoint.key.Generation(), checkpoint.pathEpoch)
	}
	proof, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	key, err := laptop.Gkm.RepoKey(ctx, repoId, history.generation)
	if err != nil || key == nil {
		t.Fatalf("open the laptop's generation for its sealed catalog: %v", err)
	}
	catalog := sealUserHomeStoreObject(t, key, string(proof))
	history.catalog = userHomeBackupObject{Digest: catalog.id, FileId: catalog.fileId, RecordId: catalog.recordId, Place: catalog.place, Size: int64(len(catalog.sealed))}
	history.objects = append(history.objects, catalog)
	return history
}

// Waits for the reader's own generation delivery, including the latest key
// needed to open the encrypted catalog.
func (self *userHome3History) awaitKeys(ctx context.Context, t testing.TB, device *sidecart3.T3Device) {
	t.Helper()
	if _, err := worldKeysAwaitGeneration(ctx, device, self.repoId, self.generation, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("wait for the reader's own workshop keys: %v", err)
	}
}

// Authenticates the original push receipts and computes the file path and main
// ref chain from this device's own config and separately held generations.
func (self *userHome3History) verify(ctx context.Context, t testing.TB, device *sidecart3.T3Device,
	ref *userHomeBackupSignedRef,
) []userHomeBackupSignedCheckpoint {
	t.Helper()
	if ref.RefId != self.refId || ref.Chain != self.chain || len(ref.Records) != len(self.pushIds) {
		t.Fatal("the reader's catalog did not name the original acknowledged history")
	}
	for index, encoded := range ref.Records {
		record, _, err := sidecar.ParseEvsBatchRecordFormat2(encoded)
		if err != nil || record == nil || record.PushId != self.pushIds[index] || record.SignerSidecarId != self.writerId {
			t.Fatalf("the catalog did not preserve the original push and signer for revision %d: %v", index+1, err)
		}
	}
	keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
		return device.Gkm.RepoKey(ctx, self.repoId, generation)
	}
	points, err := ref.checkpoints(device.Follower().VerifiedState(), self.repoId, keyOf)
	if err != nil {
		t.Fatalf("the reader could not verify the original signatures, workshop path and ref chain: %v", err)
	}
	return points
}

// Reads and opens the encrypted proof only from the NAS socket. The recipient
// obtains each signed file segment's locator by validating this catalog.
func (self *userHome3History) readCatalog(ctx context.Context, t testing.TB, device *sidecart3.T3Device,
	client *http.Client,
) []userHomeBackupSignedCheckpoint {
	t.Helper()
	catalog := self.catalog
	sealed := readUserHome3Segment(ctx, t, client, catalog.Digest, catalog.Size)
	key, err := device.Gkm.RepoKey(ctx, self.repoId, self.generation)
	if err != nil || key == nil {
		t.Fatalf("open the reader's own catalog generation: %v", err)
	}
	manifest, err := sidecar.NewEvsManifestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	fek, err := sidecar.NewEvsFekKey(key)
	if err != nil {
		t.Fatal(err)
	}
	segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		t.Fatal(err)
	}
	header, body, err := segment.OpenRecord(manifest, catalog.Place, catalog.FileId, nil)
	if err != nil || header.RecordId != catalog.RecordId || header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT ||
		header.Generation != self.generation {
		t.Fatalf("authenticate the catalog's exact sealed record: %v", err)
	}
	var ref userHomeBackupSignedRef
	if err := json.NewDecoder(body).Decode(&ref); err != nil {
		t.Fatalf("read the decrypted NAS proof: %v", err)
	}
	return self.verify(ctx, t, device, &ref)
}

// Fetches a segment by the reader's verified content locator.
func readUserHome3Segment(ctx context.Context, t testing.TB, client *http.Client, digest [sha256.Size]byte, size int64) []byte {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nas.invalid/objects/"+hex.EncodeToString(digest[:]), nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	sealed, err := io.ReadAll(io.LimitReader(reply.Body, size+1))
	if err != nil || reply.StatusCode != http.StatusOK || int64(len(sealed)) != size || sha256.Sum256(sealed) != digest {
		t.Fatalf("read the exact NAS ciphertext: %s, %v", reply.Status, err)
	}
	return sealed
}

// The exact version's signed path carries the checkpoint kind, length and Git
// object ID. Opening it with the reader's keys recovers the exact original bytes.
func requireUserHome3Revision(t testing.TB, checkpoint userHomeBackupSignedCheckpoint, sealed []byte, content string) {
	t.Helper()
	if bytes.Contains(sealed, []byte(content[:64])) {
		t.Fatal("the NAS served workshop plaintext in its sealed response")
	}
	_, data, err := checkpoint.open(sealed)
	if err != nil || string(data) != content {
		t.Fatalf("the device could not independently open the signed workshop revision: %v", err)
	}
}

// Captures the authenticated ticket from the caller's actual socket before
// the NAS independently verifies it. Each HTTP call opens a new connection.
type userHome3PlacementClient struct {
	*http.Client
	clientId sidecar.Id
	tickets  <-chan *protocol.SocketTicket
}

// Pins the listed blinded name, NAS identity and signed grant's policy floor.
func newUserHome3PlacementClient(device *sidecart3.T3Device, nas *sidecar.SidecarIdentity, name string,
	nameToken []byte, minimumPolicy uint64,
) *userHome3PlacementClient {
	tickets := make(chan *protocol.SocketTicket, 1)
	identity := device.Sidecar().Identity()
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialUserHome3ListedStore(ctx, device.Sidecar(), name)
			if err != nil {
				return nil, err
			}
			ticket := conn.Ticket()
			if ticket == nil || !bytes.Equal(ticket.GetNetworkId(), nas.NetworkId.Bytes()) ||
				!bytes.Equal(ticket.GetListenerClientId(), nas.ClientId.Bytes()) ||
				!bytes.Equal(ticket.GetDialerClientId(), identity.ClientId.Bytes()) ||
				!bytes.Equal(ticket.GetNameToken(), nameToken) || ticket.GetPolicyVersion() < minimumPolicy {
				conn.Close()
				return nil, errors.New("the verified ticket did not match the listed NAS and the signed device policy")
			}
			select {
			case tickets <- ticket:
				return conn, nil
			default:
				conn.Close()
				return nil, errors.New("the request opened more than one unobserved store connection")
			}
		},
	}}
	return &userHome3PlacementClient{Client: client, clientId: identity.ClientId, tickets: tickets}
}

// The NAS and the caller must independently identify the same actual ticket.
// The first request establishes the current registration for subsequent calls.
func (self *userHome3PlacementClient) requireVisit(ctx context.Context, t testing.TB,
	visits <-chan *protocol.SocketTicket, listenId []byte,
) []byte {
	t.Helper()
	witness := requireUserHome3StoreVisit(ctx, t, visits, self.clientId)
	select {
	case ticket := <-self.tickets:
		if !proto.Equal(ticket, witness) || listenId != nil && !bytes.Equal(listenId, witness.GetListenId()) {
			t.Fatal("the caller and the NAS did not verify the same ticket on the expected registration")
		}
	default:
		t.Fatal("the NAS response lacked a matching verified caller ticket")
	}
	return witness.GetListenId()
}
