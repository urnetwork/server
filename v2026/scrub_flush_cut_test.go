package server

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A line longer than the scrubber's bound is forwarded in parts, and the cut
// between two parts never splits an address: wherever the forced flush falls,
// the address is scrubbed whole, with its port and brackets, exactly as when
// the line is scrubbed at once. The cut used to be moved only off
// identifiers, so an address it fell inside went out as two fragments that do
// not parse (17 of 120 placements in the 2026-12-09 review). The sweep moves
// each address byte by byte across the first forced flush's cut.
func TestScrubLoopForcedFlushNeverSplitsAnAddress(t *testing.T) {
	settings := DefaultLogScrubSettings()
	// The first forced flush's cut before any move: the reads that reach
	// MaxLineSize keep their last connect.LogIdMaxTokenLength bytes.
	cut := settings.MaxLineSize - connect.LogIdMaxTokenLength
	for _, address := range []string{"192.0.2.23", "198.51.100.7:443", "2001:db8::7", "[2001:db8::7]:443", "[2001:db8:0:0:0:0:0:7]:8443"} {
		for _, separator := range []string{" ", "=", "("} {
			for start := cut - 96; start < cut+16; start += 1 {
				raw := strings.Repeat("x", start-len(separator)) + separator + address + " synthetic tail " + strings.Repeat("x", 1024) + "\n"
				var captured bytes.Buffer
				newLogScrubber(settings).forward(strings.NewReader(raw), &captured)
				if strings.Contains(captured.String(), strings.Trim(address, "[]")) || strings.Contains(captured.String(), "192.0.2") || strings.Contains(captured.String(), "2001:db8") {
					t.Fatalf("address %q at byte %d: part of it reached the output", address, start)
				}
				if want := string(scrubAddrs([]byte(raw))); captured.String() != want {
					t.Fatalf("address %q at byte %d: the output differs from the line scrubbed at once (captured %d bytes, want %d)", address, start, captured.Len(), len(want))
				}
			}
		}
	}
}

// An address whose run starts inside an identifier, or an identifier that
// starts inside an address's run, is never split either: the cut moves back
// to the start of whichever holds it, as often as one move uncovers the
// other.
func TestScrubLoopForcedFlushNeverSplitsAnAddressBesideAnIdentifier(t *testing.T) {
	settings := DefaultLogScrubSettings()
	cut := settings.MaxLineSize - connect.LogIdMaxTokenLength
	id := connect.NewId().String()
	for _, joined := range []string{
		"192.0.2.23." + id,
		id + ":443 via 192.0.2.23",
		"[2001:db8::7]:443/" + id,
		"198.51.100.7:deadbeef.person@example.com",
	} {
		for start := cut - 96; start < cut+16; start += 1 {
			raw := strings.Repeat("x", start-1) + " " + joined + " synthetic tail " + strings.Repeat("x", 1024) + "\n"
			var captured bytes.Buffer
			scrubber := newLogScrubber(settings)
			scrubber.forward(strings.NewReader(raw), &captured)
			want := string(scrubAddrs(scrubber.idHasher.Scrub([]byte(raw), time.Now())))
			for _, part := range []string{"192.0.2", "198.51.100", "2001:db8", id[:8], id[24:], "deadbeef.person"} {
				if strings.Contains(captured.String(), part) {
					t.Fatalf("%q at byte %d: %q reached the output", joined, start, part)
				}
			}
			if captured.String() != want {
				t.Fatalf("%q at byte %d: the output differs from the line scrubbed at once (captured %d bytes, want %d)", joined, start, captured.Len(), len(want))
			}
		}
	}
}

// An address glued deep into a long run of address bytes, which the scan finds
// only by reading the run from its start (scrub_addrs.go), is never split by a
// forced flush either: the cut moves to the run's start however far back that
// is (addrSafeCut). A cut that moved back at most scrubMaxAddrTextLength bytes
// sent the start of such an address out raw, as in `...:1[scrubbed]:443`.
func TestScrubLoopForcedFlushNeverSplitsAnAddressGluedIntoALongRun(t *testing.T) {
	settings := DefaultLogScrubSettings()
	cut := settings.MaxLineSize - connect.LogIdMaxTokenLength
	for _, glued := range []string{
		strings.Repeat("de", 40) + ":192.0.2.1:443",
		strings.Repeat("ab", 30) + "192.0.2.1.198.51.100.7",
		strings.Repeat("c", 50) + "beef:2001:db8::7",
	} {
		for start := cut - len(glued) - 16; start < cut+16; start += 1 {
			raw := strings.Repeat("x", start-1) + " " + glued + " synthetic tail " + strings.Repeat("x", 1024) + "\n"
			var captured bytes.Buffer
			scrubber := newLogScrubber(settings)
			scrubber.forward(strings.NewReader(raw), &captured)
			want := string(scrubAddrs(scrubber.idHasher.Scrub([]byte(raw), time.Now())))
			if captured.String() != want {
				at := strings.Index(captured.String(), glued[:16])
				t.Fatalf("%.24q... at byte %d: the output differs from the line scrubbed at once: %q", glued, start, captured.String()[max(0, at):min(captured.Len(), max(0, at)+len(glued)+32)])
			}
		}
	}
}

// An id glued to an address, hashed only once the address is gone
// (ScrubLogLine), is never split by a forced flush either: wherever the cut
// falls in the id or the address, the output is the line scrubbed at once, and
// no part of the id goes out.
func TestScrubLoopForcedFlushNeverSplitsAnIdGluedToAnAddress(t *testing.T) {
	settings := DefaultLogScrubSettings()
	settings.IdHash.Key = testingLogIdKey
	cut := settings.MaxLineSize - connect.LogIdMaxTokenLength
	for _, test := range testingIdsGluedToAddresses {
		for start := cut - len(test.glued) - 16; start < cut+16; start += 1 {
			raw := strings.Repeat("x", start-1) + " " + test.glued + " synthetic tail " + strings.Repeat("x", 1024) + "\n"
			var captured bytes.Buffer
			scrubber := newLogScrubber(settings)
			scrubber.forward(strings.NewReader(raw), &captured)
			for _, part := range append(testingGluedParts(test.id), "89ab-cdef") {
				if strings.Contains(captured.String(), part) {
					t.Fatalf("%q at byte %d: %q reached the output", test.glued, start, part)
				}
			}
			if want := string(ScrubLogLine(scrubber.idHasher, []byte(raw), time.Now())); captured.String() != want {
				t.Fatalf("%q at byte %d: the output differs from the line scrubbed at once", test.glued, start)
			}
		}
	}
}

// Text built so that every cut lands in an address whose run starts inside an
// identifier, whose start lies in another address's run, and so on, gives the
// forced flush no safe cut within its bound. Holding the line would grow
// without limit and cutting it could leak, so the rest of the line is dropped
// for a marker, and the next line is scrubbed as usual.
func TestScrubLoopForcedFlushDropsALineWithNoSafeCut(t *testing.T) {
	settings := DefaultLogScrubSettings()
	var chain strings.Builder
	for chain.Len() < 2*settings.MaxLineSize {
		chain.WriteString(connect.NewId().String() + ".192.0.2.1.")
	}
	raw := "synthetic head " + chain.String() + " synthetic tail\nnext line 192.0.2.99\n"
	var captured bytes.Buffer
	newLogScrubber(settings).forward(strings.NewReader(raw), &captured)
	if want := scrubbedRestOfLine + "\nnext line [scrubbed]\n"; captured.String() != want {
		t.Fatalf("captured %d bytes starting %.120q, want %q", captured.Len(), captured.String(), want)
	}
}
