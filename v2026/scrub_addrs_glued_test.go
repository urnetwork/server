package server

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"testing"
)

// An address glued onto the text before it is scrubbed: after a colon or a
// dot, after hex letters, in the forms %+v prints, as a second address in one
// run of address bytes, and as the byte list fmt prints for an address it
// reaches without a String method, as connect's Ip4Path at V(2) does. The scan
// parsed a run of address bytes only from its start and knew no byte list, so
// each went out as written (2026-12-09 review).
func TestScrubAddrsMasksGluedAddresses(t *testing.T) {
	type endpoint struct {
		Ip   netip.Addr
		Port int
	}
	udp4 := net.UDPAddr{IP: net.ParseIP("192.0.2.7"), Port: 443}
	udp6 := net.UDPAddr{IP: net.ParseIP("2001:db8::7"), Port: 443}
	for _, test := range []struct {
		in   string
		want string
	}{
		// after a colon or a dot
		{in: "host:192.0.2.1", want: "host:[scrubbed]"},
		{in: "addr.192.0.2.1", want: "addr.[scrubbed]"},
		{in: "edge-1:192.0.2.1", want: "edge-1:[scrubbed]"},
		{in: "a:b:192.0.2.5", want: "a:b:[scrubbed]"},
		{in: "x=0xdeadbeef:192.0.2.6", want: "x=0xdeadbeef:[scrubbed]"},
		{in: "Addr:192.0.2.1:443 up", want: "Addr:[scrubbed]:443 up"},
		{in: "addr:2001:db8::1", want: "addr:[scrubbed]"},
		{in: "IP:::ffff:192.0.2.9", want: "IP:[scrubbed]"},
		{in: "host:[2001:db8::1]:443", want: "host:[scrubbed]:443"},
		// after hex letters
		{in: "abc192.0.2.1", want: "abc[scrubbed]"},
		{in: "deadbeef2001:db8::3", want: "deadbeef[scrubbed]"},
		{in: "deadbeefcafe:db8::4", want: "deadbeef[scrubbed]"},
		// what %+v prints
		{in: fmt.Sprintf("%+v", endpoint{Ip: netip.MustParseAddr("192.0.2.2"), Port: 443}), want: "{Ip:[scrubbed] Port:443}"},
		{in: fmt.Sprintf("%+v", endpoint{Ip: netip.MustParseAddr("2001:db8::2"), Port: 443}), want: "{Ip:[scrubbed] Port:443}"},
		{in: fmt.Sprintf("%+v", struct{ A net.UDPAddr }{A: udp4}), want: "{A:{IP:[scrubbed] Port:443 Zone:}}"},
		{in: fmt.Sprintf("%+v", udp6), want: "{IP:[scrubbed] Port:443 Zone:}"},
		// a second address in one run
		{in: "peers 192.0.2.1.198.51.100.7", want: "peers [scrubbed]"},
		{in: "peer 192.0.2.1:443:198.51.100.7", want: "peer [scrubbed]:443:[scrubbed]"},
		{in: "peers 192.0.2.1.198.51.100.7", want: "peers [scrubbed]"},
		{in: "peers 2001:db8::1%eth0,fe80::2", want: "peers [scrubbed]%eth0,[scrubbed]"},
		// the byte lists fmt prints
		{in: "[multi]max source count 4 = {tcp [0 0 0 0] 0 [192 0 2 34] 443 }", want: "[multi]max source count 4 = {tcp [scrubbed] 0 [scrubbed] 443 }"},
		{in: fmt.Sprintf("%v", struct{ ip [16]byte }{ip: netip.MustParseAddr("2001:db8::1").As16()}), want: "{[scrubbed]}"},
		{in: fmt.Sprintf("%v", struct{ ip net.IP }{ip: net.ParseIP("192.0.2.9")}), want: "{[scrubbed]}"},
	} {
		if got := string(scrubAddrs([]byte(test.in))); got != test.want {
			t.Errorf("scrubAddrs(%q)\n got %q\nwant %q", test.in, got, test.want)
		}
	}
}

// Text glued like an address that holds none is left as written: times, a
// %+v's port and zone, an id's token, a digest, a MAC address, hex words and
// versions, values past a byte's range, and lists of other lengths than an
// address's.
func TestScrubAddrsKeepsGluedLookalikes(t *testing.T) {
	for _, line := range []string{
		"12:34:56 15:42:35.123456 at 2026-12-09T11:26:31Z",
		"{Port:443 Zone:} client:0/0 Port:65536",
		"client h:c0ace005ca49 and network_h:7e2028629a55",
		"digest sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"mac aa:bb:cc:dd:ee:ff and deadbeef:cafebabe",
		"go1.27.5 v1.27 0xc000123456 +0x1d",
		"abc999.0.2.1 :256.0.2.1 x.300.1.2.3 1192.0.2.1",
		"[10] [1 2 3] [256 0 0 1] [01 2 3 4] [1 2 3 4 5]",
	} {
		if got := string(scrubAddrs([]byte(line))); got != line {
			t.Errorf("rewrote a lookalike\n got %q\nwant %q", got, line)
		}
	}
}

// The lb's table (warp nginx_test.go): a run of address bytes can hold more
// than one address, as a client can write them: `192.0.2.1.198.51.100.7` is
// two, and `0.2.1.198` between them a third. Each goes, and what holds no
// address stays as it was.
func TestScrubAddrsScrubsEachAddressInARun(t *testing.T) {
	for _, test := range []struct {
		text string
		want string
	}{
		{"192.0.2.1.198.51.100.7", "[scrubbed]"},
		{"GET /peer/192.0.2.1.198.51.100.7/status", "GET /peer/[scrubbed]/status"},
		{"self 2001:db8::1.2001:db8::2", "self [scrubbed].[scrubbed]"},
		// an address that reads as a port (198)
		{"peers 192.0.2.1:198.51.100.7", "peers [scrubbed]:[scrubbed]"},
		// what holds no address stays
		{"peer 203.0.113.9:51234.", "peer [scrubbed]:51234."},
		{"peer fe80::1%eth0", "peer [scrubbed]%eth0"},
		{"peer 203.0.113.9...", "peer [scrubbed]..."},
	} {
		if got := string(scrubAddrs([]byte(test.text))); got != test.want {
			t.Errorf("scrubbing %q gave %q, want %q", test.text, got, test.want)
		}
	}
}

// The lb's table (warp nginx_test.go): addresses can overlap: in
// `1.25.3.192.0.2.1` the longest address at the start is `1.25.3.192`, and
// `192.0.2.1` starts inside it. Every address goes whole, so no octet of one is
// left behind.
func TestScrubAddrsScrubsOverlappingAddresses(t *testing.T) {
	for _, test := range []struct {
		text string
		want string
	}{
		{"nginx/1.25.3.192.0.2.1", "nginx/[scrubbed]"},
		{"version 1.2.3.4.5", "version [scrubbed]"},
		{"peers 1.2.3.4.5.6.7", "peers [scrubbed]"},
		{"peers 10.0.0.4:80.10.0.0.5", "peers [scrubbed]:[scrubbed]"},
		{"peers 1:2:3:4:5:6:7:8:9", "peers [scrubbed]"},
		{"peers 1:2:3:4:5:6:7:8.1.2.3", "peers [scrubbed]"},
	} {
		if got := string(scrubAddrs([]byte(test.text))); got != test.want {
			t.Errorf("scrubbing %q gave %q, want %q", test.text, got, test.want)
		}
	}
}

// The lb's table (warp nginx_test.go): an address can be glued to the text
// before it in its run of address bytes: after a colon or a dot, as
// `host:192.0.2.1` and a `%+v` of a struct write it, after hex letters, or
// after an address. Each goes, and the text around it stays.
func TestScrubAddrsFindsGluedAddresses(t *testing.T) {
	for _, test := range []struct {
		text string
		want string
	}{
		{"host:192.0.2.1", "host:[scrubbed]"},
		{"addr.192.0.2.1", "addr.[scrubbed]"},
		{"Src:192.0.2.1", "Src:[scrubbed]"},
		{"peer=ab192.0.2.1", "peer=ab[scrubbed]"},
		{"peer=deadbeef192.0.2.1", "peer=deadbeef[scrubbed]"},
		{"&{IP:192.0.2.1 Port:443 Zone:}", "&{IP:[scrubbed] Port:443 Zone:}"},
		{"{Addr:192.0.2.1:443}", "{Addr:[scrubbed]:443}"},
		{"host:2001:db8::1", "host:[scrubbed]"},
		{"addr.2001:db8::1", "addr.[scrubbed]"},
		{"id=cafe2001:db8::1", "id=cafe[scrubbed]"},
		{"&{IP:2001:db8::5 Port:443 Zone:eth0}", "&{IP:[scrubbed] Port:443 Zone:eth0}"},
		{"&{IP:::1 Port:443}", "&{IP:[scrubbed] Port:443}"},
		{"&{IP:::ffff:192.0.2.1 Port:443}", "&{IP:[scrubbed] Port:443}"},
		{"&{IP:::2001:db8:1:2 Port:443}", "&{IP:[scrubbed] Port:443}"},
		{"{Addr:[2001:db8::1]:443}", "{Addr:[scrubbed]:443}"},
		// an address right after another, without a separator: `1.2.3.45` is
		// the longest address at the start, and `67.8.9.10` follows it
		{"peer 1.2.3.4567.8.9.10", "peer [scrubbed]"},
		{"peer ::12345.6.7.8", "peer [scrubbed]"},
		// right after an id's token, connect's "h:" and 12 lowercase hex
		// digits, also when the token ends in a decimal digit
		{"/x/h:5ca1ab1e0007192.0.2.1", "/x/h:5ca1ab1e0007[scrubbed]"},
		{"/x/h:5ca1ab1e0007192.0.2.1:443", "/x/h:5ca1ab1e0007[scrubbed]:443"},
		{"peer=h:5ca1ab1e00072001:db8::1", "peer=h:5ca1ab1e0007[scrubbed]"},
		// what is not an address stays, glued or not: a quad glued after a
		// digit that ends no token reads as part of a longer number
		{"/x/g:5ca1ab1e0007192.0.2.1", "/x/g:5ca1ab1e0007192.0.2.1"},
		{"at 2026/08/12 15:42:35.123 (104: reset)", "at 2026/08/12 15:42:35.123 (104: reset)"},
		{"mac aa:bb:cc:dd:ee:ff, hash sha256:0123456789abcdef", "mac aa:bb:cc:dd:ee:ff, hash sha256:0123456789abcdef"},
		{"key h:c0ace005ca49/h:bbbc348b6925", "key h:c0ace005ca49/h:bbbc348b6925"},
	} {
		if got := string(scrubAddrs([]byte(test.text))); got != test.want {
			t.Errorf("scrubbing %q gave %q, want %q", test.text, got, test.want)
		}
	}
}

// The lb's property (warp nginx_test.go): the address matchers read text as
// netip.ParseAddr does: at the start of any text, the longest prefix they
// match is the longest one netip parses. Texts are made from addresses of
// every form, cut, joined and mutated with address bytes, from a fixed seed.
func TestAddrMatchersAgreeWithNetip(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 50000 {
		text := randomAddrText(random)
		// a zone is text that stays, so netip reads up to it
		zoneStart := len(text)
		if i := bytes.IndexByte(text, '%'); 0 <= i {
			zoneStart = i
		}
		want := 0
		for end := min(zoneStart, scrubMaxAddrTextLength); 0 < end; end -= 1 {
			if _, err := netip.ParseAddr(string(text[:end])); err == nil {
				want = end
				break
			}
		}
		got := 0
		if isAddrDigit(text[0]) {
			got = matchIPv4(text[:min(len(text), scrubMaxAddrTextLength)])
		}
		if got == 0 {
			got, _ = matchIPv6(text[:min(len(text), scrubMaxAddrTextLength)])
		}
		if got != want {
			t.Fatalf("in %q the matchers read an address of %d bytes, netip one of %d", text, got, want)
		}
	}
}

// The lb's property (warp nginx_test.go): whatever addresses are glued into
// text, none is left after a scrub: every address in the text is inside what
// the scan replaces, and no span of what comes out parses as an address, except
// an ipv4 address glued after a digit, which reads as part of a longer number.
// A second scrub changes nothing.
func TestScrubAddrsLeavesNoAddress(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	glue := []string{"", ":", ".", "::", ":::", "%", "ab", "cafe", "f", "0", "x", " ", "[", "]", "/", "{IP:", " Port:443}"}
	for range 3000 {
		var text []byte
		for range 1 + random.IntN(5) {
			text = append(text, glue[random.IntN(len(glue))]...)
			text = append(text, randomAddrText(random)...)
		}
		// what the scan replaces, as scrubAddrs finds it, against every address
		// that starts anywhere in the text
		covered := make([]bool, len(text))
		for i := 0; i < len(text); {
			if !isAddrByte(text[i]) {
				i += 1
				continue
			}
			j := i
			for j < len(text) && isAddrByte(text[j]) {
				j += 1
			}
			for start, end := nextAddr(text[i:j], 0, idTokenLength(text, i)); 0 <= start; start, end = nextAddr(text[i:j], end, idTokenLength(text, i)) {
				for k := i + start; k < i+end; k += 1 {
					covered[k] = true
				}
			}
			i = j
		}
		for start := range text {
			for end := min(len(text), start+scrubMaxAddrTextLength); start < end; end -= 1 {
				addr, err := netip.ParseAddr(string(text[start:end]))
				if err != nil || bytes.IndexByte(text[start:end], '%') != -1 {
					continue
				}
				if addr.Is4() && 0 < start && isAddrDigit(text[start-1]) || strings.Trim(string(text[start:end]), ":") == "" {
					break
				}
				for k := start; k < end; k += 1 {
					if !covered[k] {
						t.Fatalf("in %q the address %q at %d is not all replaced", text, text[start:end], start)
					}
				}
				break
			}
		}

		scrubbed := scrubAddrs(text)
		for start := range scrubbed {
			for end := start + 1; end <= min(len(scrubbed), start+scrubMaxAddrTextLength); end += 1 {
				addr, err := netip.ParseAddr(string(scrubbed[start:end]))
				if err != nil || bytes.IndexByte(scrubbed[start:end], '%') != -1 {
					continue
				}
				if addr.Is4() && 0 < start && isAddrDigit(scrubbed[start-1]) {
					continue
				}
				t.Fatalf("scrubbing %q left the address %q: %q", text, scrubbed[start:end], scrubbed)
			}
		}
		if again := scrubAddrs(scrubbed); !bytes.Equal(again, scrubbed) {
			t.Fatalf("scrubbing %q twice gave %q, then %q", text, scrubbed, again)
		}
	}
}

// Text for the address tests, as the lb's tests make it (warp nginx_test.go):
// an address of any form, often cut short, joined to more address bytes or
// mutated with them.
func randomAddrText(random *rand.Rand) []byte {
	var addr netip.Addr
	switch random.IntN(4) {
	case 0:
		addr = netip.AddrFrom4([4]byte{byte(random.IntN(256)), byte(random.IntN(256)), byte(random.IntN(4)), byte(random.IntN(256))})
	case 1:
		var a [16]byte
		for i := range a {
			// zero groups make "::" forms
			if random.IntN(3) != 0 {
				a[i] = byte(random.IntN(256))
			}
		}
		addr = netip.AddrFrom16(a)
	case 2:
		addr = netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff, 12: byte(random.IntN(256)), 13: 1, 14: 2, 15: byte(random.IntN(256))})
	default:
		addr = netip.IPv6Loopback()
	}
	var text []byte
	switch random.IntN(3) {
	case 0:
		text = []byte(addr.String())
	case 1:
		text = []byte(addr.StringExpanded())
	default:
		if addr.Is4() {
			text = []byte(addr.String())
		} else {
			// an embedded ipv4 address in place of the last two groups
			a := addr.As16()
			text = fmt.Appendf(nil, "%s%d.%d.%d.%d", strings.TrimSuffix(netip.AddrFrom16(a).StringExpanded(), netip.AddrFrom16(a).StringExpanded()[30:]), a[12], a[13], a[14], a[15])
		}
	}
	const addrBytes = "0123456789abcdefABCDEF:.%"
	for range random.IntN(4) {
		i := random.IntN(len(text) + 1)
		switch random.IntN(3) {
		case 0:
			text = append(text[:i:i], append([]byte{addrBytes[random.IntN(len(addrBytes))]}, text[i:]...)...)
		case 1:
			if i < len(text) {
				text = append(text[:i:i], text[i+1:]...)
			}
		default:
			text = text[:i]
		}
	}
	if len(text) == 0 {
		text = []byte{addrBytes[random.IntN(len(addrBytes))]}
	}
	return text
}

// A stream cut at addrSafeCut, moved until it stays as scrub.go's forward
// moves a cut, never splits an address or a byte list: scrubbing the forwarded
// part and the rest of the line apart gives what scrubbing the whole line
// gives. That holds for a cut anywhere in a whole line, and for a cut in the
// part of a line a stream holds, short of the run of address bytes the part
// ends in, which the stream carries: an address glued on deep inside a long
// run, addresses that touch, and a byte list the part ends inside are kept
// whole.
func TestAddrSafeCutNeverSplitsAnAddress(t *testing.T) {
	for _, text := range []string{
		"peer " + strings.Repeat("de", 40) + ":192.0.2.1:443 and [2001:db8::1]:443 tail",
		"{tcp [0 0 0 0] 0 [192 0 2 34] 443 } then " + strings.Repeat("f", 60) + "beef:2001:db8::7 end",
		"x " + strings.Repeat("0", 50) + ".198.51.100.7 and abc192.0.2.1 IP:::ffff:192.0.2.9",
		"run " + strings.Repeat("ab", 30) + "192.0.2.1.198.51.100.7:" + strings.Repeat("9", 50) + " end",
		"{[32 1 13 184 0 0 0 0 0 0 0 0 0 0 0 1]} " + strings.Repeat("ab", 30) + "991.2.3.4 " + strings.Repeat("c", 50) + "fe80::1%eth0 end",
		"peer 1.2.3.4567.8.9.10 and " + strings.Repeat(":", 50) + "1 and 1192.0.2.1",
		"/x/h:5ca1ab1e0007192.0.2.1:443 and peer_h:5ca1ab1e00072001:db8::1 end",
	} {
		want := string(scrubAddrs([]byte(text)))
		for held := 1; held <= len(text); held += 1 {
			buffered := []byte(text[:held])
			carryStart := held
			if held < len(text) {
				for 0 < carryStart && isAddrByte(buffered[carryStart-1]) {
					carryStart -= 1
				}
				// and its '[', or the 'h' of an id token it can start with,
				// which the stream holds back with an identifier's bytes
				// (connect.LogIdCarryStart)
				if 0 < carryStart && (buffered[carryStart-1] == '[' || buffered[carryStart-1] == 'h') {
					carryStart -= 1
				}
			}
			for cut := 0; cut <= carryStart; cut += 1 {
				safe := cut
				for moves := 0; moves < 64; moves += 1 {
					next := addrSafeCut(buffered, safe)
					if next == safe {
						break
					}
					safe = next
				}
				joined := string(scrubAddrs([]byte(text[:safe]))) + string(scrubAddrs([]byte(text[safe:])))
				if joined != want {
					t.Fatalf("holding %d bytes, a cut at %d, moved to %d, split an address in %.40q...\n got %q\nwant %q", held, cut, safe, text, joined, want)
				}
			}
		}
	}
}
