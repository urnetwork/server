package server

// The model files the api serves (DESIGN-COMPUTE §6.5, §14.3; CO-49; owner, 1278): every version of them config holds,
//
//	models/<version>/manifest.json      the version's files, each one's name, size, SHA-256 and index pin
//	models/<version>/<name>             a model file, which config keeps with git lfs
//	models/<version>/<name>.index.json  its chunk index's bytes (compute-plan-model-index-format, QD-1408)
//
// A file is found by its SHA-256 alone, in whichever version holds it, so an app of an older release goes on taking its
// file while a newer version stands beside it. sidecar/handler's model routes read the files through
// ComputeModelConfigStore, their handler.ComputeModelStore.
//
// Each file is checked once in a process's life, at its start (Check): its size, its index against its pin, and every
// chunk against the index, 16 MiB at a time, so a file is never held whole in memory. Until its check ends a file
// answers as one that is not ready, and one that fails it, such as git lfs's pointer in place of the file, is logged and
// never served; a version that fails leaves the same file's older one. A served file stays open, and its chunks are read
// from the open file, so a config version taken off the host does not end a download from this process.
//
// Config's files are only ever read here: warp may keep one file as hard links under several config versions. What is
// logged names a file's SHA-256, its name and its version, which are public.
//
// Safe for concurrent use.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
)

// The files' names in config.
const (
	computeModelConfigManifest    = "models/manifest.json"
	computeModelConfigIndexSuffix = ".index.json"
)

// A file whose check has not ended, which the routes answer 503.
var ErrComputeModelChecking = errors.New("compute models: the file is being checked")

// Tunables of the store.
type ComputeModelConfigStoreSettings struct {
	// The largest manifest read, in bytes: 64 KiB, room for more than a hundred files. A larger one is refused.
	ManifestMaxByteCount int64
	// The index format's bounds, as the devices read them.
	Infer *sidecar.InferSettings
}

func DefaultComputeModelConfigStoreSettings() *ComputeModelConfigStoreSettings {
	return &ComputeModelConfigStoreSettings{
		ManifestMaxByteCount: 64 * 1024,
		Infer:                sidecar.DefaultInferSettings(),
	}
}

// One version's manifest.json. Its other members, a file's source and its license, are for people.
type computeModelConfigVersion struct {
	Files []*computeModelConfigEntry `json:"files"`
}

type computeModelConfigEntry struct {
	Name        string `json:"name"`
	ByteCount   int64  `json:"bytes"`
	Sha256      string `json:"sha256"`
	IndexSha256 string `json:"index_sha256"`
}

// One file, by its SHA-256.
type computeModelConfigFile struct {
	sha256 string
	// where config holds it, the newest version first
	copies []*computeModelConfigCopy

	// closed once the file is checked; the fields below are set before it closes, then only read
	checked chan struct{}
	// the copy served, nil for none
	served *computeModelConfigCopy
	index  *sidecar.InferModelIndex
	file   *os.File
	// why no copy is served
	err error
}

type computeModelConfigCopy struct {
	directory string
	entry     *computeModelConfigEntry
}

// A file as an operator sees it.
type ComputeModelConfigFile struct {
	Name      string
	Sha256    string
	ByteCount int64
	// The version served, or the newest that failed where none is.
	Version string
	// Why it is not served, nil for a served file.
	Err error
}

type ComputeModelConfigStore struct {
	resourcePaths func(relPath string) ([]string, error)
	settings      *ComputeModelConfigStoreSettings

	startOnce sync.Once
	// closed once the versions' manifests are read; the fields below are set before it closes, then only read
	listed      chan struct{}
	listErr     error
	sha256Files map[string]*computeModelConfigFile
	// the same files, in the versions' order
	files []*computeModelConfigFile
	// closed once every file's check ended
	checked chan struct{}
}

// The store over the config files resourcePaths finds, every version's the newest first, as Config.ResourcePaths. A nil
// settings takes the defaults. It reads nothing before Check or a first request.
func NewComputeModelConfigStore(resourcePaths func(relPath string) ([]string, error), settings *ComputeModelConfigStoreSettings) *ComputeModelConfigStore {
	if settings == nil {
		settings = DefaultComputeModelConfigStoreSettings()
	}
	return &ComputeModelConfigStore{
		resourcePaths: resourcePaths,
		settings:      settings,
		listed:        make(chan struct{}),
		sha256Files:   map[string]*computeModelConfigFile{},
		checked:       make(chan struct{}),
	}
}

var configComputeModelStore = sync.OnceValue(func() *ComputeModelConfigStore {
	return NewComputeModelConfigStore(Config.ResourcePaths, nil)
})

// A test's store in place of this process's, nil for none.
var computeModelConfigStoreForTest atomic.Pointer[ComputeModelConfigStore]

// This process's store over its config.
func ConfigComputeModelStore() *ComputeModelConfigStore {
	if store := computeModelConfigStoreForTest.Load(); store != nil {
		return store
	}
	return configComputeModelStore()
}

// Serves store in place of this process's for the rest of the test. Tests that use it cannot run in parallel.
func UseComputeModelConfigStoreForTest(t testing.TB, store *ComputeModelConfigStore) {
	t.Helper()
	if !testing.Testing() {
		panic("UseComputeModelConfigStoreForTest runs only in a test binary")
	}
	previous := computeModelConfigStoreForTest.Swap(store)
	t.Cleanup(func() {
		computeModelConfigStoreForTest.Store(previous)
	})
}

// Starts the check of every file, once, and answers a channel that closes when the last one ended.
func (self *ComputeModelConfigStore) Check() <-chan struct{} {
	self.startOnce.Do(func() {
		go HandleError(func() {
			self.run()
		})
	})
	return self.checked
}

func (self *ComputeModelConfigStore) run() {
	defer close(self.checked)
	func() {
		defer close(self.listed)
		self.listErr = self.list()
	}()
	if self.listErr != nil {
		glog.Errorf("[compute-models]config's models do not read: %s\n", self.listErr)
		return
	}
	self.logMissing()
	for _, file := range self.files {
		self.check(file)
	}
}

// Reads every version's manifest. A config with no models lists none.
func (self *ComputeModelConfigStore) list() error {
	paths, err := self.resourcePaths(computeModelConfigManifest)
	if errors.Is(err, ErrResourceNotFound) && !errors.Is(err, ErrResourceUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, path := range paths {
		directory := filepath.Dir(path)
		version, err := self.readVersion(path)
		if err != nil {
			// one version that does not read keeps no other from being served
			glog.Errorf("[compute-models]version %s: %s\n", filepath.Base(directory), err)
			continue
		}
		for _, entry := range version.Files {
			file := self.sha256Files[entry.Sha256]
			if file == nil {
				file = &computeModelConfigFile{sha256: entry.Sha256, checked: make(chan struct{})}
				self.sha256Files[entry.Sha256] = file
				self.files = append(self.files, file)
			}
			file.copies = append(file.copies, &computeModelConfigCopy{directory: directory, entry: entry})
		}
	}
	return nil
}

// The manifest at path, refused unless every entry is whole and names a file of its own directory.
func (self *ComputeModelConfigStore) readVersion(path string) (*computeModelConfigVersion, error) {
	data, err := readComputeModelConfigFile(path, self.settings.ManifestMaxByteCount)
	if err != nil {
		return nil, err
	}
	version := &computeModelConfigVersion{}
	if err := json.Unmarshal(data, version); err != nil {
		return nil, fmt.Errorf("its manifest does not parse: %w", err)
	}
	for i, entry := range version.Files {
		if entry == nil || entry.ByteCount < 0 || !computeModelSha256Valid(entry.Sha256) || !computeModelSha256Valid(entry.IndexSha256) ||
			entry.Name == "" || strings.HasPrefix(entry.Name, ".") || strings.ContainsAny(entry.Name, `/\`) {
			return nil, fmt.Errorf("its manifest's file %d is not whole", i)
		}
	}
	return version, nil
}

// The bytes of the file at path, refused past maxByteCount.
func readComputeModelConfigFile(path string, maxByteCount int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxByteCount+1))
	if err != nil {
		return nil, err
	}
	if maxByteCount < int64(len(data)) {
		return nil, fmt.Errorf("%s is past %d bytes", filepath.Base(path), maxByteCount)
	}
	return data, nil
}

// Logs the files a release pinned that config does not hold: apps in use ask for them.
func (self *ComputeModelConfigStore) logMissing() {
	missing, err := self.missing()
	if err != nil {
		glog.Errorf("[compute-models]the released files do not read: %s\n", err)
		return
	}
	for _, released := range missing {
		glog.Errorf("[compute-models]config does not hold %s (%s), which a release asks for\n", released.Sha256, released.Name)
	}
}

func (self *ComputeModelConfigStore) missing() ([]*sidecar.InferReleasedModelFile, error) {
	released, err := sidecar.InferReleasedModelFiles()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(released, func(file *sidecar.InferReleasedModelFile) bool {
		return self.sha256Files[file.Sha256] != nil
	}), nil
}

// Serves the newest of file's copies that is what its manifest says.
func (self *ComputeModelConfigStore) check(file *computeModelConfigFile) {
	defer close(file.checked)
	for _, fileCopy := range file.copies {
		version := filepath.Base(fileCopy.directory)
		index, opened, err := self.openCopy(fileCopy)
		if err != nil {
			glog.Errorf("[compute-models]%s (%s) of version %s is not served: %s\n", file.sha256, fileCopy.entry.Name, version, err)
			if file.err == nil {
				file.err = err
			}
			continue
		}
		file.served, file.index, file.file, file.err = fileCopy, index, opened, nil
		glog.Infof("[compute-models]%s (%s) of version %s is served, %d chunks\n", file.sha256, fileCopy.entry.Name, version, index.ChunkCount())
		return
	}
}

// The copy's index and its file, open to read, once its size, its index and every chunk are what its manifest pins.
func (self *ComputeModelConfigStore) openCopy(fileCopy *computeModelConfigCopy) (index *sidecar.InferModelIndex, file *os.File, err error) {
	entry := fileCopy.entry
	path := filepath.Join(fileCopy.directory, entry.Name)
	indexData, err := readComputeModelConfigFile(path+computeModelConfigIndexSuffix, int64(self.settings.Infer.ModelIndexMaxByteCount))
	if err != nil {
		return nil, nil, fmt.Errorf("its index: %w", err)
	}
	index, err = sidecar.ParseInferModelIndex(indexData, &sidecar.InferManifestModelFile{
		InferManifestFile: sidecar.InferManifestFile{Name: entry.Name, ByteCount: entry.ByteCount, Sha256: entry.Sha256},
		IndexSha256:       entry.IndexSha256,
	}, self.settings.Infer)
	if err != nil {
		return nil, nil, fmt.Errorf("its index: %w", err)
	}
	file, err = os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			file.Close()
			index, file = nil, nil
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return index, file, err
	}
	if !info.Mode().IsRegular() || info.Size() != entry.ByteCount {
		return index, file, fmt.Errorf("it holds %d bytes, not %d (is it git lfs's pointer?)", info.Size(), entry.ByteCount)
	}
	buffer := make([]byte, min(index.ChunkByteCount(), entry.ByteCount))
	for n := range index.ChunkCount() {
		chunk, _ := index.Chunk(n)
		data := buffer[:chunk.ByteCount]
		if _, err := file.ReadAt(data, chunk.Offset); err != nil {
			return index, file, fmt.Errorf("its chunk %d: %w", n, err)
		}
		if !chunk.Matches(data) {
			return index, file, fmt.Errorf("its chunk %d is not its index's", n)
		}
	}
	return index, file, nil
}

// The served file of sha256Text, or handler.ErrComputeModelObjectAbsent for one config lacks or that failed its check,
// ErrComputeModelChecking for one whose check runs, and any other error for a config that did not read.
func (self *ComputeModelConfigStore) servedFile(ctx context.Context, sha256Text string) (*computeModelConfigFile, error) {
	self.Check()
	select {
	case <-self.listed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if self.listErr != nil {
		return nil, self.listErr
	}
	file := self.sha256Files[sha256Text]
	if file == nil {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	select {
	case <-file.checked:
	default:
		return nil, ErrComputeModelChecking
	}
	if file.served == nil {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	return file, nil
}

func (self *ComputeModelConfigStore) IndexSha256(ctx context.Context, sha256Text string) (string, error) {
	file, err := self.servedFile(ctx, sha256Text)
	if err != nil {
		return "", err
	}
	return file.index.IndexSha256(), nil
}

func (self *ComputeModelConfigStore) OpenIndex(ctx context.Context, sha256Text string) (io.ReadCloser, error) {
	file, err := self.servedFile(ctx, sha256Text)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(file.index.Bytes())), nil
}

// Chunk n, read from the open file as its reader is.
func (self *ComputeModelConfigStore) OpenChunk(ctx context.Context, sha256Text string, n int) (io.ReadCloser, error) {
	file, err := self.servedFile(ctx, sha256Text)
	if err != nil {
		return nil, err
	}
	chunk, ok := file.index.Chunk(n)
	if !ok {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	return io.NopCloser(io.NewSectionReader(file.file, chunk.Offset, chunk.ByteCount)), nil
}

// Every file config holds once each is checked, and the files a release asks for that config lacks.
func (self *ComputeModelConfigStore) Files(ctx context.Context) ([]*ComputeModelConfigFile, []*sidecar.InferReleasedModelFile, error) {
	select {
	case <-self.Check():
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if self.listErr != nil {
		return nil, nil, self.listErr
	}
	missing, err := self.missing()
	if err != nil {
		return nil, nil, err
	}
	files := []*ComputeModelConfigFile{}
	for _, file := range self.files {
		fileCopy := file.served
		if fileCopy == nil {
			fileCopy = file.copies[0]
		}
		files = append(files, &ComputeModelConfigFile{
			Name:      fileCopy.entry.Name,
			Sha256:    file.sha256,
			ByteCount: fileCopy.entry.ByteCount,
			Version:   filepath.Base(fileCopy.directory),
			Err:       file.err,
		})
	}
	return files, missing, nil
}

// Whether text is a SHA-256 in lowercase hex.
func computeModelSha256Valid(text string) bool {
	if len(text) != hex.EncodedLen(sha256.Size) {
		return false
	}
	return strings.Trim(text, "0123456789abcdef") == ""
}
