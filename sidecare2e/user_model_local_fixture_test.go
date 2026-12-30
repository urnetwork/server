//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The synthetic model file of the api's config, and the app engine, for MODEL-1. The API, chunk reader,
// verifier, host adapter, Harness and Record remain the regular implementations.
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
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userLocalModel              = "local-gemma-4-e2b-off"
	userLocalModelChunkSize     = 16 * 1024 * 1024
	userLocalModelFileSize      = 3*userLocalModelChunkSize + 4096
	userLocalModelPublisherPath = "/user-model-fixture-publisher"
)

// One pull's fixture link, cut after the app reports all available chunks.
type userModelPullLink struct {
	available int
	cut       chan struct{}
	cutOnce   sync.Once
	// Runs once in place of the cut: the link holds, and what fails is on the phone.
	full func()

	stateLock  sync.Mutex
	chunkCalls []int
	cuts       int
	badChunks  int
}

// Closes this attempt's link as the last available chunk is kept.
func (self *userModelPullLink) cutAfterCheckpoint() {
	self.cutOnce.Do(func() { close(self.cut) })
}

// The observed chunk requests and injected faults for this attempt.
func (self *userModelPullLink) observed() ([]int, int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.chunkCalls), self.cuts, self.badChunks
}

// The fixture's model file and the gates at its ingress.
type userModelMirror struct {
	files                  *userModelFiles
	index                  *sidecar.InferModelIndex
	path                   string
	phoneApi               string
	link                   atomic.Pointer[userModelPullLink]
	offline                atomic.Bool
	indexes                atomic.Int32
	credentials            atomic.Int32
	inferenceRequests      atomic.Int32
	offlineStorageRequests atomic.Int32
	publisherRequests      atomic.Int32
}

// Uses the real public model routes over the real store, and puts their one file in a made-up config.
func newUserModelMirror(ctx context.Context, t testing.TB, world *World) *userModelMirror {
	t.Helper()
	files := &userModelFiles{}
	index := files.seed(ctx, t, userLocalModelData())
	mirror := &userModelMirror{
		files:    files,
		index:    index,
		path:     "/compute/models/" + index.FileSha256(),
		phoneApi: world.T3().Api().Settings().ApiOrigin,
	}
	world.T3().Api().SetApiHook(mirror.observe)
	t.Cleanup(func() { world.T3().Api().SetApiHook(nil) })
	sidecar.UseInferReleaseManifestForTest(t, mirror.manifest())
	return mirror
}

// The synthetic model file, the same in every process.
func userLocalModelData() []byte {
	pattern := []byte("Synthetic model bytes for checksum verification.\n")
	return bytes.Repeat(pattern, userLocalModelFileSize/len(pattern)+1)[:userLocalModelFileSize]
}

// The chunk index of a model file.
func userLocalModelIndex(t testing.TB, data []byte) *sidecar.InferModelIndex {
	t.Helper()
	index, err := sidecar.InferModelIndexBuild(bytes.NewReader(data), userLocalModelChunkSize, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	return index
}

// The made-up config's model files, as the manifests the api's model store reads.
type userModelFiles struct {
	manifests []string
}

// Puts one model's file in the config, beside those that are there.
func (self *userModelFiles) seed(ctx context.Context, t testing.TB, data []byte) *sidecar.InferModelIndex {
	t.Helper()
	index := userLocalModelIndex(t, data)
	manifest, err := json.Marshal(map[string]any{"files": []map[string]any{{
		"name": "model.litertlm", "bytes": index.ByteCount(), "sha256": index.FileSha256(), "index_sha256": index.IndexSha256(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	for name, content := range map[string][]byte{"manifest.json": manifest, "model.litertlm": data, "model.litertlm.index.json": index.Bytes()} {
		if err := os.WriteFile(filepath.Join(directory, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	self.manifests = append(self.manifests, filepath.Join(directory, "manifest.json"))
	manifests := slices.Clone(self.manifests)
	store := server.NewComputeModelConfigStore(func(relPath string) ([]string, error) {
		return manifests, nil
	}, nil)
	select {
	case <-store.Check():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	server.UseComputeModelConfigStoreForTest(t, store)
	return index
}

// A valid release entry for the phone's built-in host. Every URL stays on the
// private API ingress, the publisher's among them, which no device asks.
func (self *userModelMirror) manifest() *sidecar.InferManifest {
	return &sidecar.InferManifest{
		Version: 1,
		Engines: []*sidecar.InferManifestEngine{{Platform: "ios/arm64", Version: "v0.19.1"}},
		Models: []*sidecar.InferManifestModel{{
			Model: "gemma-4-e2b", Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, DefaultEffort: sidecar.InferEffortOff,
			ContextWindow: 8192, MaxOutput: 1024, Tools: true, License: "Apache-2.0",
			Modalities:         []sidecar.InferModality{sidecar.InferModalityText},
			MinMemoryByteCount: 6 * 1024 * 1024 * 1024,
			Accelerators:       []sidecar.InferAccelerator{sidecar.InferAcceleratorCpu},
			Files: []*sidecar.InferManifestModelFile{{
				InferManifestFile: sidecar.InferManifestFile{
					Name: "gemma-4-e2b.litertlm", Url: self.phoneApi + userLocalModelPublisherPath,
					ByteCount: self.index.ByteCount(), Sha256: self.index.FileSha256(),
				},
				IndexSha256: self.index.IndexSha256(),
			}},
		}},
	}
}

// Starts a fresh pull attempt, without clearing anything the app has kept.
func (self *userModelMirror) attempt(available int) *userModelPullLink {
	link := &userModelPullLink{available: available, cut: make(chan struct{}), chunkCalls: make([]int, self.index.ChunkCount())}
	self.link.Store(link)
	return link
}

// Delegates a response's close while replacing the bytes the app receives.
type userModelReplyBody struct {
	io.Reader
	io.Closer
}

// The model routes' observed API traffic. A cut keeps Content-Length intact so the
// real HTTP client observes an interrupted body.
func (self *userModelMirror) observe(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	path := request.URL.Path
	if strings.HasPrefix(path, "/v1/infer") || strings.HasPrefix(path, "/compute/authorize") || strings.HasPrefix(path, "/compute/infer") ||
		strings.HasPrefix(path, "/compute/tee") || strings.HasPrefix(path, "/compute/direct") {
		self.inferenceRequests.Add(1)
	}
	if self.offline.Load() {
		// the connection ends with no answer: any answer that isn't the claim's stops a session (owner decision 1142)
		return nil, http.ErrAbortHandler
	}
	if path == userLocalModelPublisherPath {
		self.publisherRequests.Add(1)
		return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}, nil
	}
	if path != self.path+"/index" && !strings.HasPrefix(path, self.path+"/chunks/") {
		return serve()
	}
	if request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
		self.credentials.Add(1)
	}
	if path == self.path+"/index" {
		self.indexes.Add(1)
		return serve()
	}
	part, _ := strings.CutPrefix(path, self.path+"/chunks/")
	n, err := strconv.Atoi(part)
	link := self.link.Load()
	if err != nil || link == nil || n < 0 || n >= self.index.ChunkCount() {
		return serve()
	}
	corrupt := func() bool {
		link.stateLock.Lock()
		defer link.stateLock.Unlock()
		link.chunkCalls[n] += 1
		if link.available == self.index.ChunkCount() && n == 2 && link.badChunks == 0 {
			link.badChunks += 1
			return true
		}
		return false
	}()
	if n >= link.available {
		select {
		case <-link.cut:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		if link.full != nil {
			link.full()
			return serve()
		}
		link.stateLock.Lock()
		link.cuts += 1
		link.stateLock.Unlock()
		response, err := serve()
		if err == nil && response.StatusCode == http.StatusOK {
			response.Body = &userModelReplyBody{Reader: io.LimitReader(response.Body, 17), Closer: response.Body}
		}
		return response, err
	}
	response, err := serve()
	if err != nil || !corrupt || response.StatusCode != http.StatusOK {
		return response, err
	}
	data, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || len(data) == 0 {
		return nil, errors.New("the fixture has no chunk to alter")
	}
	data[0] ^= 1
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

// What a chaos run adds to a pull: api answers the nth request for one of the model's chunks from now with a 503, and the
// phone asks for that chunk again. The mirror behind it never sees the refused request.
func (self *userModelMirror) refusedChunk(nth int) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: self.path + "/chunks/", Status: http.StatusServiceUnavailable, Nth: nth, Count: 1}
}

// Shares the phone's offline switch with both real storage services: while it is on, no request finds a route to them.
// An lb that answers 503 is no outage of the phone's: at an answer its person's sessions stop, and in silence they go on
// (DESIGN-COMPUTE 7.10, owner decision 1142).
func gateUserModelStorage(t testing.TB, world *World, mirror *userModelMirror, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	api := world.T3().Api()
	for _, name := range []string{WorldBlockEvs, WorldBlockGkm} {
		block := world.Block(name)
		if err := api.ServeService(block.service, nil); err != nil {
			t.Fatal(err)
		}
		if err := api.ServeService(block.service, privacy.WrapHandler(block.service, &worldLb{block: block})); err != nil {
			t.Fatal(err)
		}
		cut, err := api.AddFault(sidecart3.T3ApiFault{Service: block.service, Unreachable: true, Match: func(*http.Request) bool {
			if !mirror.offline.Load() {
				return false
			}
			mirror.offlineStorageRequests.Add(1)
			return true
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cut.Stop() })
	}
}

// A bundled engine on a synthetic phone, accepting only the verified model file.
type userLocalModelHost struct {
	index  *sidecar.InferModelIndex
	memory int64
	prompt string
	note   string
	second string
	// what the person asks a chat that begins later, "" where none does
	third string
	loads atomic.Int32
	calls atomic.Int32
}

// Reports the fake phone's memory through the app engine ABI.
func (self *userLocalModelHost) Capabilities() string {
	return fmt.Sprintf(`{"platform":"ios/arm64","class":"phone","memory_byte_count":%d,"unified_memory":true,"accelerators":["cpu"]}`, self.memory)
}

// Independently verifies the entire file the host was asked to open.
func (self *userLocalModelHost) Load(path string, _ string) (int64, error) {
	self.loads.Add(1)
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil || size != self.index.ByteCount() || hex.EncodeToString(hash.Sum(nil)) != self.index.FileSha256() {
		return 0, errors.New("the app offered an incomplete or altered model to the engine")
	}
	return 1, nil
}

// Answers a real local workspace read, then a separate prompt, then the first of another chat.
func (self *userLocalModelHost) Generate(handle int64, request string, listener sdk.SidecarLocalInferenceListener) error {
	if handle != 1 {
		return errors.New("the app gave the fake engine an unknown model handle")
	}
	events := []*sidecar.InferEvent{}
	switch self.calls.Add(1) {
	case 1:
		if !strings.Contains(request, self.prompt) || !strings.Contains(request, `"name":"read"`) {
			return errors.New("the initial local request did not carry the prompt and read tool")
		}
		call := &sidecar.InferToolCall{Id: "workspace-note", Name: "read", Arguments: `{"path":"note.txt"}`}
		events = append(events,
			&sidecar.InferEvent{Kind: sidecar.InferEventToolCallStart, ToolCall: call},
			&sidecar.InferEvent{Kind: sidecar.InferEventToolCallArgs, ToolCall: call},
			&sidecar.InferEvent{Kind: sidecar.InferEventToolCallEnd, ToolCall: call},
		)
	case 2:
		if !strings.Contains(request, self.note) || !strings.Contains(request, self.prompt) {
			return errors.New("the local follow-on request lost its tool result or original prompt")
		}
		events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "I read the workspace note."})
	case 3:
		if !strings.Contains(request, self.second) {
			return errors.New("the second request lost the person's prompt")
		}
		events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "I can still answer."})
	case 4:
		if self.third == "" || !strings.Contains(request, self.third) {
			return errors.New("the new chat's request isn't its own first prompt")
		}
		events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "I began without a network."})
	default:
		return errors.New("the fake engine received an unscripted call")
	}
	events = append(events, &sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 24, OutputTokens: 8}},
		&sidecar.InferEvent{Kind: sidecar.InferEventEnd})
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		listener.OnEvent(string(data))
	}
	return nil
}

// This synchronous fake has no pending engine work to cancel.
func (self *userLocalModelHost) Cancel(int64) {}

// The fake retains no native allocation across calls.
func (self *userLocalModelHost) Unload(int64) {}
