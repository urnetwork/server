package server

import (
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// A crash is scrubbed like any other output, addresses included: the panicked
// value, a fatal error and a fatal signal, every line of the message, and the
// stack frames after it. Nothing is announced, because nothing changes. The
// frames used to switch address scrubbing off for the rest of the process, so
// an address a frame printed, or any line after an ordinary line that happened
// to begin "goroutine ", reached the log as written (2026-12-09 review).
func TestScrubLoopScrubsACrashsMessageInFull(t *testing.T) {
	for name, test := range map[string]struct {
		dump      string
		addresses []string
		frames    []string
	}{
		"panic": {
			dump: "panic: dial 203.0.113.9:443: connection refused\n" +
				"\n" +
				"goroutine 1 [running]:\n" +
				"main.handle(0xc000123456, 198.51.100.7)\n",
			addresses: []string{"203.0.113.9", "198.51.100.7"},
			frames:    []string{"goroutine 1 [running]:\n", "main.handle(0xc000123456, [scrubbed])\n"},
		},
		"a panic whose value spans lines, and a panic while panicking": {
			dump: "panic: lookup failed\n" +
				"\tthe last peer was 203.0.113.10 [recovered]\n" +
				"\tpanic: retry from 2001:db8::5 failed\n" +
				"\n" +
				"goroutine 7 [running]:\n" +
				"main.retry(198.51.100.8)\n",
			addresses: []string{"203.0.113.10", "2001:db8::5", "198.51.100.8"},
			frames:    []string{"goroutine 7 [running]:\n", "main.retry([scrubbed])\n"},
		},
		"fatal error": {
			dump: "fatal error: unexpected reply from 203.0.113.11\n" +
				"\n" +
				"runtime stack:\n" +
				"runtime.throw(198.51.100.9)\n" +
				"\n" +
				"goroutine 3 [running]:\n" +
				"main.f(198.51.100.10)\n",
			addresses: []string{"203.0.113.11", "198.51.100.9", "198.51.100.10"},
			frames:    []string{"runtime stack:\n", "goroutine 3 [running]:\n"},
		},
		"fatal signal": {
			dump: "signal SIGSEGV: segmentation violation while reading from 203.0.113.12\n" +
				"\n" +
				"goroutine 9 [running]:\n" +
				"main.g(198.51.100.11)\n",
			addresses: []string{"203.0.113.12", "198.51.100.11"},
			frames:    []string{"goroutine 9 [running]:\n"},
		},
		"an ordinary line that begins as a frame does": {
			dump: "goroutine sample for peer teardown\n" +
				"serving 203.0.113.13\n",
			addresses: []string{"203.0.113.13"},
			frames:    []string{"goroutine sample for peer teardown\n"},
		},
	} {
		got := scrubThrough(t, test.dump)
		for _, address := range test.addresses {
			if strings.Contains(got, address) {
				t.Errorf("%s: the crash kept %s: %q", name, address, got)
			}
		}
		for _, text := range test.frames {
			if !strings.Contains(got, text) {
				t.Errorf("%s: the stack frames lost %q: %q", name, text, got)
			}
		}
		if got != string(scrubAddrs([]byte(test.dump))) {
			t.Errorf("%s: the crash was not scrubbed line by line as any output is: %q", name, got)
		}
	}
}

// Scrubbing every line costs a crash nothing: a traceback prints pointers,
// argument words, offsets and registers as 0x hex, which the address scrubber
// leaves whole, so a real stack comes through as written. The stacks are this
// test's own and every goroutine's, as the runtime prints them; identifiers
// are hashed as always, so the stack is compared with its identifier-scrubbed
// self.
func TestScrubLoopKeepsARealStacksFrames(t *testing.T) {
	all := make([]byte, 1024*1024)
	all = all[:runtime.Stack(all, true)]
	for name, stack := range map[string][]byte{
		"debug.Stack":         debug.Stack(),
		"runtime.Stack (all)": all,
	} {
		if !strings.Contains(string(stack), "TestScrubLoopKeepsARealStacksFrames") || !strings.Contains(string(stack), " +0x") {
			t.Fatalf("%s: not a traceback: %q", name, stack)
		}
		scrubber := newLogScrubber(DefaultLogScrubSettings())
		// the traceback a crash prints, as Flush prints a main's panic
		dump := append([]byte("panic: synthetic\n\n"), stack...)
		got := scrubThrough(t, string(dump))
		want := string(scrubber.idHasher.Scrub(dump, time.Now()))
		if got != want {
			gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
			for i := 0; i < min(len(gotLines), len(wantLines)); i += 1 {
				if gotLines[i] != wantLines[i] {
					t.Fatalf("%s: frame line %d changed:\n got %q\nwant %q", name, i, gotLines[i], wantLines[i])
				}
			}
			t.Fatalf("%s: the stack changed: %d lines, want %d", name, len(gotLines), len(wantLines))
		}
	}
}
