//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-3's private storage slice. The actual signed socket policy and tickets
// identify the holder and peers. A test-scoped immutable object handler moves
// real EVS-sealed segments while the authoritative store protocol is pending.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/socketsservice"
)

// The fixture holder's own socket, one of the application's, so a policy may say who listens on it and who dials it. It
// is not the product's store: that is `evs/store`, a namespace that no policy names (DESIGN 9.4, owner decision 816).
const userHomeStoreSocket = "nas/segments"
const userHomeStoreObjectPrefix = "segments/"

// Resolve the NAS key on each client. SigningKeyHash also hashes empty
// inputs, so require a complete identity key before computing the number.
func userHomeHolderSafetyNumber(genesisSha256, identityKey []byte) (string, error) {
	if len(identityKey) != bridge.SigningPublicKeySize {
		return "", sidecar.ErrSidecarSafetyNumber
	}
	return sidecar.SafetyNumber(genesisSha256, bridge.SigningKeyHash(identityKey))
}

// Sam's laptop and phone independently verify the NAS's signed identity.
// The phone keeps one sealed object while the fixture holder is offline and
// can read the other only once the same on-disk store reopens.
func TestE2eUserHome3PrivateSocketDiskHolder(t *testing.T) {
	requireLoopbackOnly(t, "the private socket fixture")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-home", 3, nil)
		if err != nil {
			world.FailProgress(t, "admit Sam's laptop, phone and NAS", err, nil)
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		uploader := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
		defer uploader.CloseIdleConnections()
		reader := newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
		defer reader.CloseIdleConnections()
		ticketKeys := userHomeStoreTicketKeys(ctx, t, world)

		root := t.TempDir()
		holder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, root)
		defer holder.close(t)
		const warmBody = "Sam's private first segment canary\n"
		const coldBody = "Sam's private uncached segment canary\n"
		warmText := strings.Repeat(warmBody, 2500)
		coldText := strings.Repeat(coldBody, 2200)
		warm := sealUserHomeStoreObject(t, material.laptopKey, warmText)
		cold := sealUserHomeStoreObject(t, material.laptopKey, coldText)
		requireUserHomeStorePut(ctx, t, uploader, warm, http.StatusCreated)
		requireUserHomeStorePut(ctx, t, uploader, cold, http.StatusCreated)
		cached := requireUserHomeStoreGet(ctx, t, reader, warm)
		requireUserHomeStoreContent(t, material.phoneKey, warm, cached, warmText)
		requireUserHomeStoreDisk(ctx, t, holder.store, warm, cold)
		t.Log("signed socket tickets carried two sealed EVS segments to the NAS, and the independent phone opened the first")

		holder.close(t)
		requireUserHomeStoreOffline(ctx, t, reader, cold)
		requireUserHomeStoreContent(t, material.phoneKey, warm, cached, warmText)
		t.Log("while the NAS listener was closed, the phone verified its fetched ciphertext and could not reach the uncached object")

		reopened := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, root)
		defer reopened.close(t)
		requireUserHomeStoreContent(t, material.phoneKey, cold, requireUserHomeStoreGet(ctx, t, reader, cold), coldText)
		// Repeating the same acknowledged upload must leave the same
		// immutable object and byte count when the backing store reopens.
		requireUserHomeStorePut(ctx, t, uploader, warm, http.StatusOK)
		requireUserHomeStorePut(ctx, t, uploader, cold, http.StatusOK)
		requireUserHomeStoreDisk(ctx, t, reopened.store, warm, cold)
		t.Log("a fresh NAS holder reopened the same disk, served the previously uncached segment, and retained two objects after duplicate uploads")
	})
}

// The repo's independently delivered GKM key on each authorized data device.
type userHomeStoreMaterial struct {
	repoId    sidecar.Id
	laptopKey *sidecar.EvsRepoKey
	phoneKey  *sidecar.EvsRepoKey
}

// Commits the normal signed socket grants and the data repo's separate rights.
// Both data devices compare the NAS's safety number from their verified config.
func configureUserHomeStore(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, laptop *sidecart3.T3Device, phone *sidecart3.T3Device, nas *sidecart3.T3Device) *userHomeStoreMaterial {
	t.Helper()
	repo, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	repoId := repo.RepoId()
	laptopId := laptop.Sidecar().Identity().SidecarId
	phoneId := phone.Sidecar().Identity().SidecarId
	nasId := nas.Sidecar().Identity().SidecarId
	for _, memberDeviceId := range []sidecar.Id{laptopId, phoneId} {
		if _, err := network.Grant(ctx, laptop, repoId, memberDeviceId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	writer := laptop.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the owner has no confirmed config writer")
	}
	keyPin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := network.Sync(ctx, keyPin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf(`{"grants":[
		{"src":["sidecar:%s"],"dst":["sock:%s"],"allow":["listen"]},
		{"src":["sidecar:%s","sidecar:%s"],"dst":["sock:%s"],"allow":["dial"]}
	]}`, nasId, userHomeStoreSocket, laptopId, phoneId, userHomeStoreSocket)
	pin, err := world.SaveAclPolicy(ctx, network, laptop, policy)
	if err != nil {
		t.Fatalf("sign the NAS listener and separate client policy: %v", err)
	}
	nasNumber, err := nas.Sidecar().SafetyNumber()
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []*sidecart3.T3Device{laptop, phone} {
		state := device.Follower().VerifiedState()
		if state == nil || !state.OnChain(pin) {
			t.Fatal("a data device did not verify the signed socket policy")
		}
		anchor, err := device.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		number, err := userHomeHolderSafetyNumber(anchor.GenesisSha256, state.IdentityKey(nasId))
		if err != nil || number != nasNumber {
			t.Fatalf("the device did not verify the NAS's safety number: %v", err)
		}
	}
	acl, err := laptop.Follower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	if acl.EvsAccess(sidecar.AclSidecarSubject(nasId), repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsRead) {
		t.Fatal("the NAS's listener grant also gave it read access to the segments' repo")
	}
	laptopKey, err := worldKeysAwaitGeneration(ctx, laptop, repoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatal(err)
	}
	phoneKey, err := worldKeysAwaitGeneration(ctx, phone, repoId, laptopKey.Generation(), defaultWorldKeysSettings())
	if err != nil || !bytes.Equal(laptopKey.Commitment(), phoneKey.Commitment()) {
		t.Fatalf("the phone did not independently open the repo generation: %v", err)
	}
	for _, device := range []*sidecart3.T3Device{laptop, phone, nas} {
		if err := world.StartSockets(ctx, device); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, device, nil); err != nil {
			t.Fatal(err)
		}
	}
	if other, err := world.Listen(ctx, phone, userHomeStoreSocket, nil, nil); !errors.Is(err, sidecar.ErrSocketDenied) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("the phone's signed dial grant unexpectedly let it claim the NAS's name: %v", err)
	}
	return &userHomeStoreMaterial{repoId: repoId, laptopKey: laptopKey, phoneKey: phoneKey}
}

// An actual EVS segment with the private locator held by the fixture clients.
type userHomeStoreObject struct {
	id       [sha256.Size]byte
	fileId   sidecar.Id
	recordId sidecar.Id
	place    sidecar.EvsRecordPlace
	sealed   []byte
}

// Creates a normal segment with a checkpoint sealed to the live GKM generation.
func sealUserHomeStoreObject(t testing.TB, repoKey *sidecar.EvsRepoKey, content string) *userHomeStoreObject {
	t.Helper()
	manifest, err := sidecar.NewEvsManifestKey(repoKey)
	if err != nil {
		t.Fatal(err)
	}
	fek, err := sidecar.NewEvsFekKey(repoKey)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	builder, err := sidecar.NewEvsSegmentBuilder(&out, manifest, fek)
	if err != nil {
		t.Fatal(err)
	}
	fileId := sidecar.NewId()
	header := &sidecar.EvsRecordHeader{
		RecordId: sidecar.NewId(), BodyLength: uint64(len(content)),
		Kind: protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT, OidKind: protocol.EvsOidKind_EVS_OID_SHA1,
	}
	oid, err := sidecar.EvsGitBlobOid(strings.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	copy(header.Oid[:], oid[:])
	record, err := builder.BeginRecord(fileId, header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(record, content); err != nil {
		t.Fatal(err)
	}
	if err := record.Close(); err != nil {
		t.Fatal(err)
	}
	finished, err := builder.Finish()
	if err != nil || len(finished.Places) != 1 || finished.Id != sha256.Sum256(out.Bytes()) {
		t.Fatalf("seal the EVS segment: %v", err)
	}
	return &userHomeStoreObject{id: finished.Id, fileId: fileId, recordId: header.RecordId, place: finished.Places[0], sealed: out.Bytes()}
}

// Opens and authenticates the fetched bytes with the independent reader's keys.
func requireUserHomeStoreContent(t testing.TB, repoKey *sidecar.EvsRepoKey, object *userHomeStoreObject, sealed []byte, content string) {
	t.Helper()
	if bytes.Contains(sealed, []byte(content[:64])) || sha256.Sum256(sealed) != object.id {
		t.Fatal("the transfer did not contain the exact sealed object")
	}
	manifest, err := sidecar.NewEvsManifestKey(repoKey)
	if err != nil {
		t.Fatal(err)
	}
	fek, err := sidecar.NewEvsFekKey(repoKey)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		t.Fatal(err)
	}
	header, body, err := reader.OpenRecord(manifest, object.place, object.fileId, nil)
	if err != nil || header.RecordId != object.recordId || header.Generation != repoKey.Generation() {
		t.Fatalf("open the independent reader's EVS checkpoint: %v", err)
	}
	data, err := io.ReadAll(body)
	if err != nil || string(data) != content {
		t.Fatalf("verify independent plaintext recovery: %v", err)
	}
}

// A launched holder with its real socket listener and local immutable store.
type userHomeStoreHolder struct {
	server   *http.Server
	store    server.BlobStore
	done     chan struct{}
	serveErr error
}

// Carries the verified socket ticket into the small object handler.
type userHomeStoreTicketKey struct{}

// Gives the fixture holder only the service's public verification keys.
func userHomeStoreTicketKeys(ctx context.Context, t testing.TB, world *World) []*sidecar.SocketTicketKey {
	t.Helper()
	keySet, err := socketsservice.NewSocketTicketKeySet(ctx, func() ([]byte, error) {
		return world.credentials.ticketKeyFile, nil
	}, sidecar.RealClock{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return keySet.VerifyKeys()
}

// The request's only authorization is its actual, verified socket ticket.
func startUserHomeStoreHolder(ctx context.Context, t testing.TB, world *World, nas *sidecart3.T3Device, laptop *sidecart3.T3Device, phone *sidecart3.T3Device, ticketKeys []*sidecar.SocketTicketKey, repoId sidecar.Id, root string) *userHomeStoreHolder {
	return startUserHomeStoreCappedHolder(ctx, t, world, nas, laptop, phone, ticketKeys, repoId, root, 4<<20)
}

// A holder with a physical disk cap can be reopened at another capacity.
func startUserHomeStoreCappedHolder(ctx context.Context, t testing.TB, world *World, nas *sidecart3.T3Device, laptop *sidecart3.T3Device, phone *sidecart3.T3Device, ticketKeys []*sidecar.SocketTicketKey, repoId sidecar.Id, root string, capacity int64) *userHomeStoreHolder {
	t.Helper()
	listener, err := world.Listen(ctx, nas, userHomeStoreSocket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nasIdentity := nas.Sidecar().Identity()
	sidecarIdByClientId := map[sidecar.Id]sidecar.Id{}
	for _, peer := range []*sidecart3.T3Device{laptop, phone} {
		identity := peer.Sidecar().Identity()
		sidecarIdByClientId[identity.ClientId] = identity.SidecarId
	}
	holder := &userHomeStoreHolder{
		store: server.NewLocalBlobStoreWithMaxBytes(root, userHomeStoreObjectPrefix, capacity),
		done:  make(chan struct{}),
	}
	staging := t.TempDir()
	holder.server = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		ConnContext: func(ctx context.Context, connection net.Conn) context.Context {
			socket, ok := connection.(*sidecar.SocketConn)
			if !ok {
				return ctx
			}
			ticket, err := sidecar.VerifySocketTicket(socket.SignedTicket(), ticketKeys, uint64(time.Now().UnixMilli()))
			if err != nil || ticket == nil || !bytes.Equal(ticket.GetNetworkId(), nasIdentity.NetworkId.Bytes()) ||
				!bytes.Equal(ticket.GetListenerClientId(), nasIdentity.ClientId.Bytes()) {
				return ctx
			}
			clientId, err := sidecar.IdFromBytes(ticket.GetDialerClientId())
			peerId, known := sidecarIdByClientId[clientId]
			// A blinded application name omits the dialer's Sidecar ID.
			// Its signed client ID still names the admitted device.
			if err != nil || !known || len(ticket.GetDialerSidecarId()) != 0 && !bytes.Equal(ticket.GetDialerSidecarId(), peerId.Bytes()) {
				return ctx
			}
			return context.WithValue(ctx, userHomeStoreTicketKey{}, ticket)
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := r.Context().Value(userHomeStoreTicketKey{}).(*protocol.SocketTicket); !ok {
				http.Error(w, "private holder requires the signed socket ticket", http.StatusForbidden)
				return
			}
			holder.serveObject(w, r, repoId, staging)
		}),
	}
	go func() {
		holder.serveErr = holder.server.Serve(listener)
		close(holder.done)
	}()
	return holder
}

// Stops the holder before the next phase opens the same disk.
func (self *userHomeStoreHolder) close(t testing.TB) {
	t.Helper()
	if err := self.server.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close the private NAS holder: %v", err)
	}
	<-self.done
	if self.serveErr != nil && !errors.Is(self.serveErr, http.ErrServerClosed) {
		t.Errorf("serve the private NAS holder: %v", self.serveErr)
	}
}

// Implements only immutable objects. The NAS handler has no GKM key or file
// plaintext and accepts only sealed bytes matching the content-addressed URL.
func (self *userHomeStoreHolder) serveObject(w http.ResponseWriter, r *http.Request, repoId sidecar.Id, staging string) {
	text, valid := strings.CutPrefix(r.URL.Path, "/objects/")
	digest, err := hex.DecodeString(text)
	if !valid || err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != text {
		http.NotFound(w, r)
		return
	}
	key := userHomeStoreObjectPrefix + text
	switch r.Method {
	case http.MethodPut:
		content, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
		if err != nil || sha256.Sum256(content) != [sha256.Size]byte(digest) {
			http.Error(w, "invalid segment digest or size", http.StatusBadRequest)
			return
		}
		if _, err := sidecar.EvsCheckSegmentUpload(content, uint64(len(content)), repoId); err != nil {
			http.Error(w, "invalid EVS segment", http.StatusBadRequest)
			return
		}
		staged, err := os.CreateTemp(staging, "holder-segment-")
		if err != nil {
			http.Error(w, "stage the sealed segment", http.StatusInternalServerError)
			return
		}
		defer os.Remove(staged.Name())
		_, writeErr := staged.Write(content)
		closeErr := staged.Close()
		if writeErr != nil || closeErr != nil {
			http.Error(w, "stage the sealed segment", http.StatusInternalServerError)
			return
		}
		created, err := self.store.PutIfAbsent(r.Context(), key, staged.Name(), "application/octet-stream")
		if err != nil {
			http.Error(w, "persist the sealed segment", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("ETag", text)
		if created {
			w.WriteHeader(http.StatusCreated)
		}
	case http.MethodGet:
		file, err := self.store.Get(r.Context(), key)
		if err != nil {
			if server.IsBlobNotFound(err) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "open the sealed segment", http.StatusInternalServerError)
			}
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		io.Copy(w, file)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// Uses the production socket dial and the expected authenticated NAS identity
// for all requests. The fixture hostname is never resolved on the internet.
func newUserHomeStoreClient(client *sidecar.Sidecar, nas *sidecar.SidecarIdentity) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := client.Dial(ctx, userHomeStoreSocket, nil)
			if err != nil {
				return nil, err
			}
			ticket := conn.Ticket()
			if ticket == nil || !bytes.Equal(ticket.GetListenerClientId(), nas.ClientId.Bytes()) ||
				!bytes.Equal(ticket.GetNetworkId(), nas.NetworkId.Bytes()) {
				conn.Close()
				return nil, errors.New("the socket ticket names a different NAS")
			}
			return conn, nil
		},
	}}
}

// Writes the exact sealed object and checks its immutable acknowledgement.
func requireUserHomeStorePut(ctx context.Context, t testing.TB, client *http.Client, object *userHomeStoreObject, status int) {
	t.Helper()
	id := hex.EncodeToString(object.id[:])
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://nas.invalid/objects/"+id, bytes.NewReader(object.sealed))
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != status || response.Header.Get("ETag") != id {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		t.Fatalf("the NAS did not acknowledge the sealed write: %s (%s)", response.Status, bytes.TrimSpace(body))
	}
}

// Takes ciphertext over a new socket connection and checks its byte length.
func requireUserHomeStoreGet(ctx context.Context, t testing.TB, client *http.Client, object *userHomeStoreObject) []byte {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nas.invalid/objects/"+hex.EncodeToString(object.id[:]), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(len(object.sealed))+1))
	if err != nil || response.StatusCode != http.StatusOK || len(data) != len(object.sealed) {
		t.Fatalf("read the sealed segment: %s (%v)", response.Status, err)
	}
	return data
}

// The cold read reaches no listener during the scheduled socket withdrawal.
func requireUserHomeStoreOffline(ctx context.Context, t testing.TB, client *http.Client, cold *userHomeStoreObject) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nas.invalid/objects/"+hex.EncodeToString(cold.id[:]), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err == nil {
			response.Body.Close()
			t.Fatalf("an uncached read reached the withdrawn holder: %s", response.Status)
		}
		if errors.Is(err, sidecar.ErrSocketNoListener) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for sockets to report no holder: %v (%v)", ctx.Err(), err)
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// The real disk has only the two content-addressed ciphertext files.
func requireUserHomeStoreDisk(ctx context.Context, t testing.TB, store server.BlobStore, objects ...*userHomeStoreObject) {
	t.Helper()
	list, err := store.List(ctx, userHomeStoreObjectPrefix)
	if err != nil || len(list) != len(objects) {
		t.Fatalf("the immutable holder has %d files, want %d: %v", len(list), len(objects), err)
	}
	for _, object := range objects {
		file, err := store.Get(ctx, userHomeStoreObjectPrefix+hex.EncodeToString(object.id[:]))
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil || !bytes.Equal(data, object.sealed) {
			t.Fatalf("the local disk did not retain the exact EVS-sealed bytes: %v", err)
		}
	}
}
