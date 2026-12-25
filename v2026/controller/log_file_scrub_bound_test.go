package controller

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A zip whose text inflates past the scrub bound is not stored at all: a part
// of it could not be stored scrubbed.
func TestScrubFeedbackLogRefusesTextPastTheBound(t *testing.T) {
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	body := testingLogZip(t, map[string]string{"app/urnetwork.host.user.log.INFO.20261208-120000.101": strings.Repeat("synthetic line\n", 100)})
	if err := os.WriteFile(sourcePath, body, 0600); err != nil {
		t.Fatal(err)
	}
	settings := DefaultFeedbackLogScrubSettings()
	settings.MaxTextByteCount = 100
	err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings)
	if err != errFeedbackLogTextTooLarge {
		t.Fatalf("scrubFeedbackLog = %v, want the bound's error", err)
	}
}

// The bound is one upload's, not one entry's: entries that each fit but
// together do not are refused.
func TestScrubFeedbackLogSharesTheBoundAcrossEntries(t *testing.T) {
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	entry := strings.Repeat("synthetic line\n", 50)
	body := testingLogZip(t, map[string]string{
		"app/synthetic.log.1": entry,
		"app/synthetic.log.2": entry,
		"app/synthetic.log.3": entry,
	})
	if err := os.WriteFile(sourcePath, body, 0600); err != nil {
		t.Fatal(err)
	}
	settings := DefaultFeedbackLogScrubSettings()
	settings.MaxTextByteCount = int64(2 * len(entry))
	if err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings); err != errFeedbackLogTextTooLarge {
		t.Fatalf("scrubFeedbackLog = %v, want the bound's error", err)
	}
	settings.MaxTextByteCount = int64(3 * len(entry))
	if err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings); err != nil {
		t.Fatalf("scrubFeedbackLog = %v, want the three entries within the bound", err)
	}
}

// A zip compression method of this test's own, whose entries inflate to one
// line of synthetic text that ends only at testingLongLineByteCount, counting
// what it produces.
const testingLongLineMethod = 0xfffe

const testingLongLineByteCount = 64 * 1024 * 1024

var testingLongLineProducedByteCount atomic.Int64

var registerTestingLongLineMethod = sync.OnceFunc(func() {
	zip.RegisterDecompressor(testingLongLineMethod, func(io.Reader) io.ReadCloser {
		remaining := testingLongLineByteCount
		return io.NopCloser(readerFunc(func(b []byte) (int, error) {
			if remaining == 0 {
				return 0, io.EOF
			}
			n := min(len(b), remaining)
			for i := range n {
				b[i] = 'x'
			}
			remaining -= n
			testingLongLineProducedByteCount.Add(int64(n))
			return n, nil
		}))
	})
})

type readerFunc func(b []byte) (int, error)

func (self readerFunc) Read(b []byte) (int, error) {
	return self(b)
}

// A line too long to scrub is read no further than the bound: the bound is
// checked as each part of the line is read. It was checked only once the line
// ended, so an upload of a few hundred bytes whose one line inflated to
// gigabytes held the api for as long as inflating it took (2026-12-09 review).
func TestScrubFeedbackLogStopsReadingALongLineAtTheBound(t *testing.T) {
	registerTestingLongLineMethod()
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	var buffer bytes.Buffer
	zipWriter := zip.NewWriter(&buffer)
	if _, err := zipWriter.CreateRaw(&zip.FileHeader{
		Name:               "app/synthetic.log",
		Method:             testingLongLineMethod,
		UncompressedSize64: testingLongLineByteCount,
	}); err != nil {
		t.Fatal(err)
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourcePath, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	settings := DefaultFeedbackLogScrubSettings()
	settings.MaxTextByteCount = 1024 * 1024
	testingLongLineProducedByteCount.Store(0)
	err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings)
	if err != errFeedbackLogTextTooLarge {
		t.Fatalf("scrubFeedbackLog = %v, want the bound's error", err)
	}
	if produced := testingLongLineProducedByteCount.Load(); settings.MaxTextByteCount+int64(settings.MaxLineByteCount) < produced {
		t.Fatalf("read %d bytes of a line past a bound of %d", produced, settings.MaxTextByteCount)
	}
}

// One reader, its buffer the longest line, serves every entry of an upload: a
// buffer per entry made an upload of many small entries allocate the line
// bound again for each (2026-12-09 review).
func TestScrubFeedbackLogReusesOneReaderAcrossEntries(t *testing.T) {
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	entries := map[string]string{}
	for i := range 16 {
		entries["app/synthetic.log."+strings.Repeat("1", i+1)] = "synthetic line\n"
	}
	if err := os.WriteFile(sourcePath, testingLogZip(t, entries), 0600); err != nil {
		t.Fatal(err)
	}
	settings := DefaultFeedbackLogScrubSettings()
	settings.MaxLineByteCount = 8 * 1024 * 1024
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// one buffer of the line bound, and much less than one more for all else
	if allocated := after.TotalAlloc - before.TotalAlloc; uint64(3*settings.MaxLineByteCount) < allocated {
		t.Fatalf("16 entries allocated %d bytes, more than one %d byte line buffer allows", allocated, settings.MaxLineByteCount)
	}
}

// A body that zip.OpenReader rejects is never stored: it used to be scrubbed
// as text, which a compressed body passes through whole (2026-12-09 review).
func TestScrubFeedbackLogRefusesABodyThatIsNotAZip(t *testing.T) {
	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(gzipWriter, "I1208 12:00:00.000000 1 net.go:10] [net]dial 203.0.113.5:443\n"); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"text": []byte("I1208 12:00:00.000000 1 net.go:10] [net]dial 203.0.113.5:443\n"),
		"gzip": compressed.Bytes(),
	} {
		directory := t.TempDir()
		sourcePath := directory + "/upload.zip"
		if err := os.WriteFile(sourcePath, body, 0600); err != nil {
			t.Fatal(err)
		}
		err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings())
		if !errors.Is(err, errFeedbackLogNotZip) {
			t.Errorf("%s: scrubFeedbackLog = %v, want the not-a-zip error", name, err)
		}
	}
}

// The scrub ends with the request: an upload whose client has gone is not
// scrubbed to the end for no one.
func TestScrubFeedbackLogStopsWhenTheRequestEnds(t *testing.T) {
	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	if err := os.WriteFile(sourcePath, testingLogZip(t, map[string]string{"app/synthetic.log": "synthetic line\n"}), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := scrubFeedbackLogWithCtx(ctx, sourcePath, directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("scrubFeedbackLogWithCtx = %v, want the request's end", err)
	}
}
