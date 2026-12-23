package server

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// scrubThrough runs input through the line scrubber and returns what it wrote.
func scrubThrough(t *testing.T, input string) string {
	t.Helper()
	var out bytes.Buffer
	newLogScrubber(DefaultLogScrubSettings()).forward(strings.NewReader(input), &out)
	return out.String()
}

func TestScrubLoopRemovesAddresses(t *testing.T) {
	cases := map[string]struct {
		in   string
		want string
	}{
		"the tls handshake line the gap was about": {
			in:   "http: TLS handshake error from 203.0.113.9:51423: EOF\n",
			want: "http: TLS handshake error from [scrubbed]:51423: EOF\n",
		},
		"ipv4 alone": {
			in:   "dialed 198.51.100.7 ok\n",
			want: "dialed [scrubbed] ok\n",
		},
		"ipv6": {
			in:   "peer 2606:4700:4700::1111 connected\n",
			want: "peer [scrubbed] connected\n",
		},
		"ipv6 with port in brackets": {
			in:   "peer [2606:4700:4700::1111]:443 connected\n",
			want: "peer [scrubbed]:443 connected\n",
		},
		"several on one line": {
			in:   "from 203.0.113.9 to 198.51.100.7\n",
			want: "from [scrubbed] to [scrubbed]\n",
		},
	}
	for name, test := range cases {
		if got := scrubThrough(t, test.in); got != test.want {
			t.Errorf("%s\n got %q\nwant %q", name, got, test.want)
		}
	}
}

// Text that merely looks address-shaped must survive, or the logs stop being
// readable.
func TestScrubLoopKeepsNonAddressText(t *testing.T) {
	for _, line := range []string{
		"started in 1.234s\n",
		"served 0/0 requests\n",
		"at 15:42:35 the worker woke\n",
	} {
		if got := scrubThrough(t, line); got != line {
			t.Errorf("rewrote non-address text\n got %q\nwant %q", got, line)
		}
	}
}

// Lines are only forwarded once complete, so an address split across two writes
// is still matched whole.
func TestScrubLoopHoldsPartialLines(t *testing.T) {
	reader, writer := io.Pipe()
	var out bytes.Buffer
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		newLogScrubber(DefaultLogScrubSettings()).forward(reader, writerFunc(func(b []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return out.Write(b)
		}))
	}()

	writer.Write([]byte("peer 203.0."))
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	partial := out.String()
	mu.Unlock()
	if partial != "" {
		t.Fatalf("forwarded an incomplete line: %q", partial)
	}

	writer.Write([]byte("113.9 done\n"))
	writer.Close()
	<-done

	if got := out.String(); got != "peer [scrubbed] done\n" {
		t.Fatalf("got %q", got)
	}
}

// A writer that never emits a newline must not grow the buffer without bound.
func TestScrubLoopBoundsAnUnterminatedLine(t *testing.T) {
	var out bytes.Buffer
	newLogScrubber(DefaultLogScrubSettings()).forward(strings.NewReader(strings.Repeat("x", DefaultLogScrubSettings().MaxLineSize+16)), &out)
	if out.Len() < DefaultLogScrubSettings().MaxLineSize {
		t.Fatalf("held %d bytes without flushing, bound is %d", out.Len(), DefaultLogScrubSettings().MaxLineSize)
	}
}

// Every line of a crash is scrubbed, the lines before it, its message and its
// frames alike, and the frames' hex comes through as written.
func TestScrubLoopScrubsEveryLineOfACrash(t *testing.T) {
	got := scrubThrough(t,
		"serving 203.0.113.9\n"+
			"panic: boom\n"+
			"goroutine 1 [running]:\n"+
			"main.f(0xc000123456, 198.51.100.7)\n")

	if strings.Contains(got, "203.0.113.9") {
		t.Error("a line before the crash was not scrubbed")
	}
	if strings.Contains(got, "198.51.100.7") {
		t.Error("a line inside the crash was not scrubbed")
	}
	if !strings.Contains(got, "main.f(0xc000123456, [scrubbed])\n") || strings.Contains(got, "[scrub]") {
		t.Errorf("the crash's frame changed or a notice was added: %q", got)
	}
}

// The end-to-end property: after ScrubProcessLogs, a write to the real stderr
// descriptor comes out scrubbed.
func TestScrubProcessLogsRedirectsTheDescriptor(t *testing.T) {
	captureRead, captureWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %s", err)
	}
	defer captureRead.Close()
	defer captureWrite.Close()

	// stand in for the terminal: point stderr at something we can read
	realStderr := os.Stderr
	savedFd, err := dupFd(2)
	if err != nil {
		t.Fatalf("dup: %s", err)
	}
	if err := dup2(int(captureWrite.Fd()), 2); err != nil {
		t.Fatalf("redirect: %s", err)
	}
	defer func() {
		dup2(savedFd, 2)
		closeFd(savedFd)
		os.Stderr = realStderr
	}()

	restore, err := ScrubProcessLogs()
	if err != nil {
		t.Fatalf("ScrubProcessLogs: %s", err)
	}
	restore = sync.OnceFunc(restore)
	defer restore()

	// JSON test mode aliases os.Stderr to stdout; this test owns raw fd 2.
	if _, err := syscall.Write(2, []byte("http: TLS handshake error from 203.0.113.9:51423: EOF\n")); err != nil {
		t.Fatal(err)
	}
	restore()
	if err := dup2(savedFd, 2); err != nil {
		t.Fatal(err)
	}
	captureWrite.Close()

	got, err := io.ReadAll(captureRead)
	if err != nil {
		t.Fatal(err)
	}
	line := string(got)
	if strings.Contains(line, "203.0.113.9") {
		t.Fatalf("the address reached the descriptor: %q", line)
	}
	if !strings.Contains(line, "[scrubbed]:51423") {
		t.Fatalf("expected a scrubbed address, got %q", line)
	}
}

// A command's Flush forwards everything written before it, scrubbed, by the
// time it returns, with no wait for the scrubber's goroutine: what a command
// writes as it fails reaches the descriptor before its exit, which used to
// end the process with the line still in the scrubber's pipe. Afterwards the
// descriptor is the original again, and a second Flush is a no-op.
func TestCommandLogsFlushForwardsWhatWasWritten(t *testing.T) {
	captureRead, captureWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %s", err)
	}
	defer captureRead.Close()
	defer captureWrite.Close()

	realStderr := os.Stderr
	savedFd, err := dupFd(2)
	if err != nil {
		t.Fatalf("dup: %s", err)
	}
	if err := dup2(int(captureWrite.Fd()), 2); err != nil {
		t.Fatalf("redirect: %s", err)
	}
	defer func() {
		dup2(savedFd, 2)
		closeFd(savedFd)
		os.Stderr = realStderr
	}()

	// a key, so the process has no notice of a missing one to write
	t.Cleanup(Vault.PushSimpleResource(LogVaultResourceName, []byte(testingLogVaultYaml())))
	logs := ScrubCommandLogs()
	defer logs.Flush()
	if _, err := syscall.Write(2, []byte("all: dial 203.0.113.9:5432: connection refused\n")); err != nil {
		t.Fatal(err)
	}
	logs.Flush()
	logs.Flush()
	// after the flush the descriptor is the original: this goes straight there
	if _, err := syscall.Write(2, []byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if err := dup2(savedFd, 2); err != nil {
		t.Fatal(err)
	}
	captureWrite.Close()

	got, err := io.ReadAll(captureRead)
	if err != nil {
		t.Fatalf("read: %s", err)
	}
	if string(got) != "all: dial [scrubbed]:5432: connection refused\nafter\n" {
		t.Fatalf("the descriptor got %q", got)
	}
}

type writerFunc func([]byte) (int, error)

func (self writerFunc) Write(b []byte) (int, error) { return self(b) }
