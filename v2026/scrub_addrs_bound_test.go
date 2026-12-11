package server

import (
	"strings"
	"testing"
)

// The work of scrubbing a run of address bytes does not grow with the run's
// length. The scrubber parsed every prefix of a run, longest first, so a run of
// n bytes cost n parses of up to n bytes each: a 64 KiB run of hex digits,
// which a few hundred bytes of upload carry compressed, took seconds of the
// api's CPU (2026-12-09 review). The scan reads at most scrubMaxAddrTextLength
// bytes from each place an address can start now, and parses nothing: a parse
// allocates its candidate, so a 64 KiB run costing more allocations than a
// 1 KiB run of the same bytes would show a return to parsing. The last three
// runs only look like addresses glued on (scrub_addrs_glued_test.go).
func TestScrubAddrsWorkDoesNotGrowWithARunsLength(t *testing.T) {
	for _, unit := range []string{"f", "f.", "fffff:", ":256.0.2.1", "abc999.0.2.1", "deadbeef:"} {
		short := []byte("synthetic " + strings.Repeat(unit, 1024/len(unit)) + " tail\n")
		long := []byte("synthetic " + strings.Repeat(unit, 64*1024/len(unit)) + " tail\n")
		shortAllocs := testing.AllocsPerRun(3, func() {
			scrubAddrs(short)
		})
		longAllocs := testing.AllocsPerRun(3, func() {
			scrubAddrs(long)
		})
		if shortAllocs < longAllocs {
			t.Errorf("run %q: a 64 KiB run cost %v allocations, a 1 KiB run %v: the work grows with the run", unit, longAllocs, shortAllocs)
		}
		if got := string(scrubAddrs(long)); got != string(long) {
			t.Errorf("run %q: a run that is not an address was changed", unit)
		}
	}
}

// Bounding the scan never loses an address: one at the start of a run of any
// length is still scrubbed, its port kept, including the longest address text
// there is, and one whose port is padded with zeros.
func TestScrubAddrsFindsAnAddressAtTheStartOfALongRun(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{in: "peer 2001:db8::7:" + strings.Repeat("f", 4096) + " tail", want: "peer [scrubbed]" + strings.Repeat("f", 4096-4) + " tail"},
		{in: "peer 192.0.2.23:443." + strings.Repeat("f", 4096) + " tail", want: "peer [scrubbed]:443." + strings.Repeat("f", 4096) + " tail"},
		{in: "peer 0000:0000:0000:0000:0000:ffff:192.0.2.23 tail", want: "peer [scrubbed] tail"},
		{in: "peer 192.0.2.23:" + strings.Repeat("0", 60) + "443 tail", want: "peer [scrubbed]:" + strings.Repeat("0", 60) + "443 tail"},
	} {
		if got := string(scrubAddrs([]byte(test.in))); got != test.want {
			t.Errorf("scrubAddrs(%.60q...)\n got %.80q\nwant %.80q", test.in, got, test.want)
		}
	}
}

// The lb's hostile paths (warp nginx_log_bench_test.go): 8k of address bytes,
// the most nginx admits, in the shapes that make the address scan work
// hardest: runs of addresses, of groups that never make one, of hex digits, of
// colons, and of addresses glued to hex letters.
var hostileAddrPaths = [][]byte{
	[]byte("/" + strings.Repeat("1.1.1.1.", 1000)),
	[]byte("/" + strings.Repeat("ab:", 2700)),
	[]byte("/" + strings.Repeat("0", 8000)),
	[]byte("/" + strings.Repeat("f", 8000) + "::1"),
	[]byte("/" + strings.Repeat(":", 8000) + "1"),
	[]byte("/" + strings.Repeat("1:1:1:1:1:1:1.", 570)),
	[]byte("/" + strings.Repeat("ab1.", 2000)),
}

// Service log lines as the scrubber sees most of them: no address, an id, an
// address with its port. Synthetic.
var plainLogLines = [][]byte{
	[]byte("I1209 12:00:00.123456   42 transfer.go:1234] [t]send window 128 rtt 23ms\n"),
	[]byte("I1209 12:00:00.123456   42 api.go:88] [api]GET /network/provider-locations 200 1532 0.004\n"),
	[]byte("I1209 12:00:00.123456   42 client.go:310] [c]client 01234567-89ab-cdef-0123-456789abcdef ready\n"),
	[]byte("W1209 12:00:00.123456   42 dial.go:77] [d]dial tcp 192.0.2.1:443: connect: connection refused\n"),
}

// As the lb's: the scan parses nothing on a hostile path, so a return to
// parsing shows in the allocations without timing anything.
func TestScrubAddrsBoundsItsWork(t *testing.T) {
	for _, path := range hostileAddrPaths {
		allocs := testing.AllocsPerRun(1, func() {
			scrubAddrs(path)
		})
		if 1000 < allocs {
			t.Errorf("scrubbing an 8k run of %q made %.0f allocations", path[1:4], allocs)
		}
	}
}

// What the address scan costs on each hostile path.
func BenchmarkScrubAddrsHostilePaths(b *testing.B) {
	for _, path := range hostileAddrPaths {
		b.Run(string(path[1:4]), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				scrubAddrs(path)
			}
		})
	}
}

// What the address scan costs on the lines it sees most.
func BenchmarkScrubAddrsPlainLines(b *testing.B) {
	b.ReportAllocs()
	for i := range b.N {
		scrubAddrs(plainLogLines[i%len(plainLogLines)])
	}
}
