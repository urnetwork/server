//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-5's shipped storage boundaries: the filesystem blob cap and hosted EVS
// commit durability when its backing store refuses a head write for space.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/localstack"
)

// Reopens an actual capped filesystem store, checks committed bytes at and below the cap,
// and writes again after the fixture frees space on that filesystem.
func TestLocalBlobStoreCapKeepsCommittedFiles(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "object")
	const (
		prefix       = "nas/"
		keptKey      = prefix + "acknowledged"
		removableKey = prefix + "removable"
		laterKey     = prefix + "later"
		kept         = "keep this write"
		removable    = "free this space"
		later        = "next"
		capacity     = int64(len(kept) + len(removable))
	)
	put := func(store server.BlobStore, key, body string) (bool, error) {
		t.Helper()
		if err := os.WriteFile(source, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return store.PutIfAbsent(ctx, key, source, "application/octet-stream")
	}
	read := func(store server.BlobStore, key, wanted string) {
		t.Helper()
		file, err := store.Get(ctx, key)
		if err != nil {
			t.Fatalf("open the acknowledged object: %v", err)
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil || string(body) != wanted {
			t.Fatalf("read the acknowledged object: %v", err)
		}
	}
	store := server.NewLocalBlobStoreWithMaxBytes(root, prefix, capacity)
	for _, object := range []struct{ key, body string }{{keptKey, kept}, {removableKey, removable}} {
		if created, err := put(store, object.key, object.body); err != nil || !created {
			t.Fatalf("write %s at the local cap: %t, %v", object.key, created, err)
		}
	}
	if created, err := put(store, laterKey, later); created || !errors.Is(err, server.ErrBlobCapacityExceeded) {
		t.Fatalf("an additional file crossed the local cap: %t, %v", created, err)
	}
	read(store, keptKey, kept)

	// Reopen with a cap below the committed size. Both files and their bytes survive.
	capacityAfter := capacity - 1
	reopened := server.NewLocalBlobStoreWithMaxBytes(root, prefix, capacityAfter)
	if created, err := put(reopened, laterKey, later); created || !errors.Is(err, server.ErrBlobCapacityExceeded) {
		t.Fatalf("an additional file crossed the lowered cap: %t, %v", created, err)
	}
	usage, err := server.MeasureBlobUsage(ctx, reopened, capacityAfter)
	if err != nil || usage.UsedBytes != capacity || usage.ObjectCount != 2 || usage.FreeBytes != 0 {
		t.Fatalf("the capped store did not retain its two acknowledged files: %+v, %v", usage, err)
	}
	read(reopened, keptKey, kept)
	read(reopened, removableKey, removable)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(removableKey))); err != nil {
		t.Fatalf("free the fixture's removable file: %v", err)
	}
	if created, err := put(reopened, laterKey, later); err != nil || !created {
		t.Fatalf("write after freeing local space: %t, %v", created, err)
	}
	fresh := server.NewLocalBlobStoreWithMaxBytes(root, prefix, capacityAfter)
	read(fresh, keptKey, kept)
	read(fresh, laterKey, later)
}

// A second EVS client verifies the last acknowledged bytes during simulated disk exhaustion and
// after the service restarts. Recovery publishes one new ref version and keeps the old file version.
func TestE2eEvsDiskFullKeepsAcknowledgedWrites(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.KeyResyncInterval = time.Second
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		fault, endpoint := newHomeStorageFullFault(t, settings.T3.Net.MinioEndpoint)
		settings.T3.Net.MinioEndpoint = endpoint
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "nas-space", 2, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Evs.PushRetryCount = 1
		})
		if err != nil {
			world.FailProgress(t, "open Sam's two devices", err, nil)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create the shared repo: %v", err)
		}
		readerDevice := network.Clients[1]
		if _, err := worldKeysAwaitGeneration(ctx, readerDevice, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("load the independent reader's repo key: %v", err)
		}
		writer, err := network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		reader, err := readerDevice.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		writerRepo, readerRepo := writer.Repo(repoId), reader.Repo(repoId)
		ownerId := network.Owner().Sidecar().Identity().SidecarId
		const path = "notes/acknowledged.txt"
		const original = "Sam's acknowledged notes"
		replacement := strings.Repeat("More notes after space becomes available.\n", 128)

		write := func(ctx context.Context, body string) (*sidecar.EvsWriteResult, error) {
			return writerRepo.Write(ctx, &sidecar.EvsWriteArgs{
				Path: path, Content: strings.NewReader(body), Size: int64(len(body)), Versioning: sidecar.EvsVersioningOn,
			})
		}
		read := func(version uint64, wanted string, ack *sidecar.EvsWriteResult) *sidecar.EvsFileInfo {
			t.Helper()
			var body bytes.Buffer
			info, err := readerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Version: version, Fresh: true}, &body)
			if err != nil || info == nil || body.String() != wanted || info.PushId != ack.PushId ||
				info.CommitVersion != ack.Version || info.Version != ack.PathVersion || info.SignerSidecarId != ownerId {
				t.Fatalf("the independent reader did not verify the acknowledged file: %v", err)
			}
			return info
		}

		first, err := write(ctx, original)
		if err != nil || first == nil {
			t.Fatalf("save the original notes: %v", err)
		}
		refId := read(0, original, first).RefId
		headKey := evsservice.HeadKey(repoId, refId)
		cluster, err := world.T3().Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		checkHead := func(ack *sidecar.EvsWriteResult) {
			t.Helper()
			object, err := cluster.Get(ctx, headKey)
			if err != nil {
				t.Fatalf("read the durable ref head: %v", err)
			}
			defer object.Body.Close()
			body, err := io.ReadAll(object.Body)
			if err != nil {
				t.Fatalf("read the stored ref head bytes: %v", err)
			}
			head, err := evsservice.ParseEvsHead(body)
			if err != nil || head.GetVersion() != ack.Version || !bytes.Equal(head.GetPushId(), ack.PushId.Bytes()) {
				t.Fatalf("the durable ref head does not identify the acknowledged commit: %v", err)
			}
		}
		checkHead(first)

		fault.target.Store(&homeStorageHeadFault{key: headKey, version: first.Version + 1})
		defer fault.target.Store(nil)
		writeCtx, cancelWrite := context.WithTimeout(ctx, 30*time.Second)
		unacknowledged, err := write(writeCtx, replacement)
		cancelWrite()
		if err == nil || unacknowledged != nil || fault.refusals.Load() == 0 {
			t.Fatalf("the space-adding write did not fail at its head CAS: %v, %d storage refusals", err, fault.refusals.Load())
		}
		checkHead(first)
		read(0, original, first)

		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatalf("reopen EVS on the same backing store: %v", err)
		}
		checkHead(first)
		read(0, original, first)
		fault.target.Store(nil)

		next, err := write(ctx, replacement)
		if err != nil || next == nil || next.Version != first.Version+1 || next.PathVersion != first.PathVersion+1 {
			t.Fatalf("the retry did not publish exactly one new version: %v", err)
		}
		checkHead(next)
		read(0, replacement, next)
		read(first.PathVersion, original, first)
	})
}

// The target is one repo ref's conditional write of a particular next version.
type homeStorageHeadFault struct {
	key     string
	version uint64
}

// An S3 wire boundary that forwards real storage traffic except for the armed head CAS.
type homeStorageFullFault struct {
	target   atomic.Pointer[homeStorageHeadFault]
	refusals atomic.Int32
}

// Simulates MinIO's disk-full status and code for the named head CAS before any bytes reach the store.
func newHomeStorageFullFault(t testing.TB, upstream string) (*homeStorageFullFault, string) {
	t.Helper()
	target, err := url.Parse("http://" + upstream)
	if err != nil || target.Host == "" {
		t.Fatalf("invalid private store address: %v", err)
	}
	reverse := httputil.NewSingleHostReverseProxy(target)
	transport := &http.Transport{DisableCompression: true}
	reverse.Transport = transport
	t.Cleanup(transport.CloseIdleConnections)
	fault := &homeStorageFullFault{}
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		armed := fault.target.Load()
		if armed != nil && request.Method == http.MethodPut && request.Header.Get("If-Match") != "" &&
			request.ContentLength > 0 && request.ContentLength <= evsservice.EvsHeadMaxByteCount &&
			strings.HasSuffix(request.URL.Path, "/"+armed.key) {
			original := request.Body
			body, err := io.ReadAll(io.LimitReader(original, evsservice.EvsHeadMaxByteCount+1))
			original.Close()
			if err != nil {
				http.Error(w, "read fixture head", http.StatusBadRequest)
				return
			}
			head, err := evsservice.ParseEvsHead(body)
			if err == nil && head.GetVersion() == armed.version {
				fault.refusals.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusInsufficientStorage)
				io.WriteString(w, "<Error><Code>XMinioStorageFull</Code><Message>fixture store has no space</Message></Error>")
				return
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		reverse.ServeHTTP(w, request)
	}))
	proxy.Listener.Close()
	// The kernel's ephemeral range can end below the T3 stack's port floor.
	for port := 59001; port <= 59100; port++ {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		if err := localstack.CheckStackAddress(address); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("tcp", address)
		if err != nil {
			continue
		}
		proxy.Listener = listener
		proxy.Start()
		t.Cleanup(proxy.Close)
		return fault, listener.Addr().String()
	}
	t.Fatal("no loopback port in the private stack range")
	return nil, ""
}
