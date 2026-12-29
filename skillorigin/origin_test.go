package skillorigin

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/skillpack"
)

// apt.ur.io's folder, with what the release tool put there.
type publishedFolder struct {
	t       *testing.T
	classic ed25519.PrivateKey
	quantum *mldsa.PrivateKey

	stateLock    sync.Mutex
	nameContents map[string][]byte
	asked        []string
}

func (self *publishedFolder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/")
	self.asked = append(self.asked, name)
	content, ok := self.nameContents[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(content)
}

func (self *publishedFolder) put(name string, content []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.nameContents[name] = content
}

func (self *publishedFolder) askedCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.asked)
}

// Publishes a pack whose one file is content, and answers the file's digest.
func (self *publishedFolder) publish(counter uint64, content string) string {
	self.t.Helper()
	settings := DefaultSettings()
	index, err := sidecar.InferModelIndexBuild(strings.NewReader(content), 1024*1024, settings.Infer)
	if err != nil {
		self.t.Fatal(err)
	}
	statement, err := (&skillpack.Statement{Format: skillpack.StatementFormat, Counter: counter, MadeMillis: 1800000000000, Files: []*skillpack.StatementFile{
		{Kind: skillpack.KindFull, ByteCount: index.ByteCount(), Sha256: index.FileSha256(), IndexSha256: index.IndexSha256()},
	}}).Encode(settings.Pack)
	if err != nil {
		self.t.Fatal(err)
	}
	signature, err := self.quantum.Sign(nil, statement, &mldsa.Options{Context: releasesig.ReleaseContext})
	if err != nil {
		self.t.Fatal(err)
	}
	public := self.classic.Public().(ed25519.PublicKey)
	document, err := skillpack.Publish(statement, releasesig.RenderSigs([]releasesig.SigLine{
		{Name: releasesig.Ed25519Name, KeyId: releasesig.KeyId(releasesig.Ed25519Name, public), Signature: ed25519.Sign(self.classic, statement)},
		{Name: releasesig.MlDsa87Name, KeyId: releasesig.KeyId(releasesig.MlDsa87Name, self.quantum.PublicKey().Bytes()), Signature: signature},
	}))
	if err != nil {
		self.t.Fatal(err)
	}
	self.put(index.FileSha256(), []byte(content))
	self.put(index.FileSha256()+".index", index.Bytes())
	self.put(latestName, document)
	return index.FileSha256()
}

type testClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *testClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *testClock) advance(by time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(by)
}

func newTestOrigin(t *testing.T) (*Origin, *publishedFolder, *testClock) {
	t.Helper()
	public, classic, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	quantum, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	folder := &publishedFolder{t: t, classic: classic, quantum: quantum, nameContents: map[string][]byte{}}
	server := httptest.NewServer(folder)
	t.Cleanup(server.Close)
	settings, clock := DefaultSettings(), &testClock{now: time.UnixMilli(1800000000000)}
	settings.SourceUrl = server.URL + "/"
	keys := releasesig.Keys{Ed25519: []ed25519.PublicKey{public}, MlDsa87: []*mldsa.PublicKey{quantum.PublicKey()}}
	return NewOrigin(keys, clock.Now, server.Client(), settings), folder, clock
}

func (self *Origin) testLook() { <-self.Read(0) }

func ask(origin *Origin, ifNoneMatch string) (*httptest.ResponseRecorder, string) {
	r, w := httptest.NewRequest(http.MethodGet, "/skills/pack", nil), httptest.NewRecorder()
	if ifNoneMatch != "" {
		r.Header.Set("If-None-Match", ifNoneMatch)
	}
	return w, origin.ServeStatement(w, r)
}

func counterOf(t *testing.T, w *httptest.ResponseRecorder) uint64 {
	t.Helper()
	document := map[string]string{}
	if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil {
		t.Fatalf("%d %q: %v", w.Code, w.Body, err)
	}
	statement, encoded := skillpack.Statement{}, document["statement"]
	if err := json.Unmarshal([]byte(encoded[strings.Index(encoded, "\n"):]), &statement); err != nil {
		t.Fatal(err)
	}
	return statement.Counter
}

func readChunk(t *testing.T, origin *Origin, sha256 string, n int) (string, error) {
	t.Helper()
	reader, err := origin.OpenChunk(t.Context(), sha256, n)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	return string(content), err
}

// Everyone gets the newest statement as it was published, one look serves all requests of a quarter hour, and the pack
// before is served beside it until the next.
func TestOriginServesTheNewestPack(t *testing.T) {
	origin, folder, clock := newTestOrigin(t)
	large := strings.Repeat("wick and oil. ", 100000)
	one := folder.publish(1, large)
	if w, outcome := ask(origin, ""); w.Code != http.StatusServiceUnavailable || outcome != OutcomeNotReady || w.Header().Get("Retry-After") == "" {
		t.Errorf("before the first look ended: %d, %s", w.Code, outcome)
	}
	origin.testLook()
	w, outcome := ask(origin, "")
	if outcome != OutcomeServed || w.Code != http.StatusOK || counterOf(t, w) != 1 || !bytes.Equal(w.Body.Bytes(), folder.nameContents[latestName]) {
		t.Fatalf("the first: %d, %s", w.Code, outcome)
	}
	etag := w.Header().Get("ETag")
	if w, outcome := ask(origin, etag); w.Code != http.StatusNotModified || outcome != OutcomeNotModified || w.Body.Len() != 0 {
		t.Errorf("the same again: %d, %s", w.Code, outcome)
	}
	asked := folder.askedCount()
	for range 20 {
		ask(origin, "")
	}
	if folder.askedCount() != asked {
		t.Error("requests within the interval look again")
	}
	parts := ""
	for n := range 2 {
		part, err := readChunk(t, origin, one, n)
		if err != nil {
			t.Fatal(err)
		}
		parts += part
	}
	if _, err := readChunk(t, origin, one, 2); parts != large || !errors.Is(err, handler.ErrComputeModelObjectAbsent) {
		t.Errorf("the file came as %d of %d bytes, and past its end: %v", len(parts), len(large), err)
	}
	two := folder.publish(2, "the second")
	clock.advance(16 * time.Minute)
	ask(origin, "")
	<-origin.Read(time.Hour)
	if w, _ := ask(origin, etag); counterOf(t, w) != 2 {
		t.Error("the second isn't served")
	}
	three := folder.publish(3, "the third")
	origin.testLook()
	for sha256, served := range map[string]bool{one: false, two: true, three: true} {
		if _, err := origin.IndexSha256(t.Context(), sha256); (err == nil) != served {
			t.Errorf("%s is served: %t, %v", sha256[:8], served, err)
		}
	}
}

// What isn't signed, isn't newer or isn't what was signed leaves the pack that is served.
func TestOriginKeepsItsPack(t *testing.T) {
	origin, folder, _ := newTestOrigin(t)
	origin.testLook()
	if w, outcome := ask(origin, ""); w.Code != http.StatusNotFound || outcome != OutcomeAbsent {
		t.Errorf("nothing published: %d, %s", w.Code, outcome)
	}
	five := folder.publish(5, "the fifth")
	origin.testLook()
	stands := func(when string) {
		t.Helper()
		origin.testLook()
		if w, _ := ask(origin, ""); counterOf(t, w) != 5 {
			t.Errorf("%s: another pack is served", when)
		}
		if content, err := readChunk(t, origin, five, 0); err != nil || content != "the fifth" {
			t.Errorf("%s: %q, %v", when, content, err)
		}
	}
	folder.publish(4, "an older one")
	stands("an older one")
	signer := folder.classic
	_, folder.classic, _ = ed25519.GenerateKey(rand.Reader)
	folder.publish(6, "signed by another")
	stands("signed by another")
	folder.classic = signer
	six := folder.publish(6, "the sixth")
	folder.put(six, []byte("the s1xth"))
	stands("a changed file")
	folder.put(six, []byte("the sixth, and more of it"))
	stands("a longer file")
	folder.put(six+".index", []byte("{}"))
	stands("another index")
	folder.put(latestName, bytes.Repeat([]byte("x"), 100*1024))
	stands("a large statement")
	delete(folder.nameContents, latestName)
	stands("nothing there")
}

// A file that this process doesn't have makes it look, at most once a minute however often it is asked.
func TestOriginLooksForAFileItLacks(t *testing.T) {
	origin, folder, clock := newTestOrigin(t)
	folder.publish(1, "the first")
	origin.testLook()
	two := folder.publish(2, "the second")
	asked := folder.askedCount()
	for range 10 {
		if _, err := origin.IndexSha256(t.Context(), two); !errors.Is(err, handler.ErrComputeModelObjectAbsent) {
			t.Fatal(err)
		}
	}
	if folder.askedCount() != asked {
		t.Error("it looked again within a minute")
	}
	clock.advance(2 * time.Minute)
	if _, err := origin.IndexSha256(t.Context(), two); err == nil {
		t.Fatal("it has a file it never took")
	}
	<-origin.Read(time.Hour)
	if _, err := origin.IndexSha256(t.Context(), two); err != nil {
		t.Errorf("after it looked: %v", err)
	}
}
