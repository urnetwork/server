// Package skillorigin is the api's copy of the skill library (sidecar DESIGN-COMPUTE.md §60.4; sidecar's package
// skillpack): the pack of public skills that every device downloads whole and searches by itself.
//
// The release tool signs a pack and puts it on apt.ur.io, under skills/pack/v1/, which neither apt nor an updater reads:
//
//	latest.json        the statement with its signatures: which files make up the newest pack
//	<sha256>           each of its files
//	<sha256>.index     the file's chunk index
//
// Each api process looks there at its start and then at most once every ReadInterval, and takes a pack only when both
// release keys signed it and it is newer than its own. It answers with the statement's document as it was published, the
// same to everyone, and serves the files by the model routes (GET /compute/models/{sha256}/...), as their
// handler.ComputeModelStore, checked against the statement first. The pack before stays, so that a download that is
// under way ends well.
//
// The files lie in one folder of the process's own, unlinked once they are open, so nothing is left behind. A download is
// the process's and never a request's: no caller waits for one or can end one.
package skillorigin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/skillpack"
)

// The published statement's name under the source.
const latestName = "latest.json"

type Settings struct {
	// Where the release tool publishes packs, with a slash at its end.
	SourceUrl string
	// How long a process goes by what it has before it looks again.
	ReadInterval time.Duration
	// The same after a request for a file that it doesn't have, which another process may have told the caller of.
	MissInterval time.Duration
	// The bounds of the statement's download and of one file's.
	StatementTimeout time.Duration
	FileTimeout      time.Duration
	// The largest statement taken, in bytes.
	StatementMaxByteCount int64
	// How long a caller or a cache may keep the statement.
	CacheMaxAge time.Duration
	// How many packs are served, the newest among them.
	PackCount int
	Pack      *skillpack.Settings
	Infer     *sidecar.InferSettings
}

func DefaultSettings() *Settings {
	return &Settings{
		SourceUrl:             "https://apt.ur.io/skills/pack/v1/",
		ReadInterval:          15 * time.Minute,
		MissInterval:          time.Minute,
		StatementTimeout:      30 * time.Second,
		FileTimeout:           10 * time.Minute,
		StatementMaxByteCount: 64 * 1024,
		CacheMaxAge:           5 * time.Minute,
		PackCount:             2,
		Pack:                  skillpack.DefaultSettings(),
		Infer:                 sidecar.DefaultInferSettings(),
	}
}

// Nothing is published there.
var errAbsent = errors.New("nothing is published")

// The answers, for the caller's counter.
const (
	OutcomeServed      = "served"
	OutcomeNotModified = "not_modified"
	OutcomeAbsent      = "absent"
	OutcomeNotReady    = "not_ready"
)

type file struct {
	index *sidecar.InferModelIndex
	// open and unlinked
	content *os.File
}

type pack struct {
	document    []byte
	etag        string
	counter     uint64
	sha256Files map[string]*file
}

// Safe for concurrent use.
type Origin struct {
	settings *Settings
	keys     releasesig.Keys
	now      func() time.Time
	client   *http.Client

	stateLock sync.Mutex
	// the newest first
	packs []*pack
	// when the last look began, and whether it is still going on
	readTime time.Time
	reading  bool
	// whether a look has ended, however it did
	looked bool
	// closed as the look that is going on ends
	done chan struct{}
}

func NewOrigin(keys releasesig.Keys, now func() time.Time, client *http.Client, settings *Settings) *Origin {
	return &Origin{settings: settings, keys: keys, now: now, client: client}
}

// Begins to look for a newer pack, unless one is going on or the last began less than interval ago. done closes as the
// look that is going on ends, and is closed for none.
func (self *Origin) Read(interval time.Duration) (done <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := self.now()
	if self.reading {
		return self.done
	}
	if !self.readTime.IsZero() && now.Sub(self.readTime) < interval {
		return closed
	}
	self.reading, self.readTime, self.done = true, now, make(chan struct{})
	go self.read(self.done)
	return self.done
}

var closed = func() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}()

func (self *Origin) read(done chan struct{}) {
	defer close(done)
	taken, err := self.take()
	if err != nil && !errors.Is(err, errAbsent) && !errors.Is(err, skillpack.ErrNotNewer) {
		glog.Infof("[skills]the published library wasn't taken: %s\n", err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reading, self.looked = false, true
	if taken == nil {
		return
	}
	self.packs = append([]*pack{taken}, self.packs...)
	for self.settings.PackCount < len(self.packs) {
		// what still reads one of its files reads on: the file closes itself once nobody holds it
		self.packs = self.packs[:len(self.packs)-1]
	}
	glog.Infof("[skills]serving library %d\n", taken.counter)
}

func (self *Origin) take() (*pack, error) {
	document, err := self.get(latestName, self.settings.StatementTimeout, self.settings.StatementMaxByteCount)
	if err != nil {
		return nil, err
	}
	counter := uint64(0)
	if newest := self.newest(); newest != nil {
		counter = newest.counter
	}
	statement, err := skillpack.Verify(document, self.keys, counter, self.now(), self.settings.Pack)
	if err != nil {
		return nil, err
	}
	taken := &pack{document: document, etag: etagOf(document), counter: statement.Counter, sha256Files: map[string]*file{}}
	for _, described := range statement.Files {
		if taken.sha256Files[described.Sha256], err = self.takeFile(described); err != nil {
			return nil, fmt.Errorf("its %s file: %w", described.Kind, err)
		}
	}
	return taken, nil
}

func (self *Origin) takeFile(described *skillpack.StatementFile) (*file, error) {
	encoded, err := self.get(described.Sha256+".index", self.settings.StatementTimeout, int64(self.settings.Infer.ModelIndexMaxByteCount))
	if err != nil {
		return nil, err
	}
	index, err := sidecar.ParseInferModelIndex(encoded, &sidecar.InferManifestModelFile{
		InferManifestFile: sidecar.InferManifestFile{Sha256: described.Sha256, ByteCount: described.ByteCount}, IndexSha256: described.IndexSha256,
	}, self.settings.Infer)
	if err != nil {
		return nil, err
	}
	content, err := os.CreateTemp("", "skills-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(content.Name()); err != nil {
		return nil, errors.Join(err, content.Close())
	}
	sum := sha256.New()
	byteCount, err := self.copy(io.MultiWriter(content, sum), described.Sha256, self.settings.FileTimeout, described.ByteCount)
	if err == nil && (byteCount != described.ByteCount || hex.EncodeToString(sum.Sum(nil)) != described.Sha256) {
		err = errors.New("it isn't what was signed")
	}
	if err != nil {
		return nil, errors.Join(err, content.Close())
	}
	return &file{index: index, content: content}, nil
}

func (self *Origin) get(name string, timeout time.Duration, most int64) ([]byte, error) {
	content := &bytes.Buffer{}
	_, err := self.copy(content, name, timeout, most)
	return content.Bytes(), err
}

// Downloads a published object, and reads no more than most of it and one byte.
func (self *Origin) copy(out io.Writer, name string, timeout time.Duration, most int64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.settings.SourceUrl+name, nil)
	if err != nil {
		return 0, err
	}
	response, err := self.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound:
		return 0, fmt.Errorf("%s: %w", name, errAbsent)
	case response.StatusCode != http.StatusOK:
		return 0, fmt.Errorf("%s: %s", name, response.Status)
	}
	byteCount, err := io.Copy(out, io.LimitReader(response.Body, most+1))
	if err == nil && most < byteCount {
		err = fmt.Errorf("%s is over %d bytes", name, most)
	}
	return byteCount, err
}

func (self *Origin) newest() *pack {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.packs) == 0 {
		return nil
	}
	return self.packs[0]
}

func etagOf(document []byte) string {
	sum := sha256.Sum256(document)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// Answers GET /skills/pack: the newest statement with its signatures, 304 to a caller that names it, 503 until the
// process has looked once, and 404 where nothing is published. A caller says neither what it has nor who it is.
func (self *Origin) ServeStatement(w http.ResponseWriter, r *http.Request) (outcome string) {
	self.Read(self.settings.ReadInterval)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	newest := self.newest()
	if newest == nil {
		w.Header().Set("Cache-Control", "no-store")
		if !self.hasLooked() {
			w.Header().Set("Retry-After", strconv.Itoa(int(self.settings.MissInterval/time.Second)))
			http.Error(w, "The skill library is on its way. Retry after Retry-After.", http.StatusServiceUnavailable)
			return OutcomeNotReady
		}
		http.NotFound(w, r)
		return OutcomeAbsent
	}
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(self.settings.CacheMaxAge/time.Second)))
	w.Header().Set("ETag", newest.etag)
	if r.Header.Get("If-None-Match") == newest.etag {
		w.WriteHeader(http.StatusNotModified)
		return OutcomeNotModified
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(newest.document)))
	w.WriteHeader(http.StatusOK)
	// a write that fails is a client gone
	_, _ = w.Write(newest.document)
	return OutcomeServed
}

func (self *Origin) hasLooked() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.looked
}

func (self *Origin) file(sha256 string) *file {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, one := range self.packs {
		if held := one.sha256Files[sha256]; held != nil {
			return held
		}
	}
	return nil
}

// handler.ComputeModelStore's three, over the files of the packs that are served.

func (self *Origin) IndexSha256(ctx context.Context, sha256 string) (string, error) {
	held := self.file(sha256)
	if held == nil {
		// another process may have a newer pack than this one
		self.Read(self.settings.MissInterval)
		return "", handler.ErrComputeModelObjectAbsent
	}
	return held.index.IndexSha256(), nil
}

func (self *Origin) OpenIndex(ctx context.Context, sha256 string) (io.ReadCloser, error) {
	held := self.file(sha256)
	if held == nil {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	return io.NopCloser(bytes.NewReader(held.index.Bytes())), nil
}

func (self *Origin) OpenChunk(ctx context.Context, sha256 string, n int) (io.ReadCloser, error) {
	held := self.file(sha256)
	if held == nil {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	chunk, ok := held.index.Chunk(n)
	if !ok {
		return nil, handler.ErrComputeModelObjectAbsent
	}
	// the reader holds the file, which stays open for it though its pack is no longer served
	return io.NopCloser(io.NewSectionReader(held.content, chunk.Offset, chunk.ByteCount)), nil
}
