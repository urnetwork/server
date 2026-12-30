package server

// The address scrubber the lb runs over nginx's logs (warp
// nginx_log_scrub.go), as its own copy. The root `warp` package is the lb's
// process runtime, which a service must not depend on, so the algorithm is
// carried here, and the tests carry the lb's cases: scrub_addrs_test.go its
// corpus of nginx entries, and scrub_addrs_glued_test.go its tables of
// addresses glued into a run and its two seeded properties, so the two copies
// cannot drift apart without a test saying so. Two things are this copy's
// own: the byte lists fmt prints (addrByteList), which the services' Go code
// writes and nginx does not, and the place scrub.go's stream may cut a line
// (addrSafeCut).

import (
	"bytes"

	"github.com/urnetwork/connect/v2026"
)

const scrubbedAddr = "[scrubbed]"

// What a line's forwarded text ends with when the rest of the line could not
// be cut safely and was dropped (scrub.go forward).
const scrubbedRestOfLine = "[scrubbed: rest of line]"

// The longest text an address is written with: an ipv6 address that ends in a
// dotted quad, "ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255" (45 bytes). An
// ipv4 address with its port is at most 21. A fact of the formats, not a
// tunable.
const scrubMaxAddrTextLength = 45

// The longest byte list an address is written as (addrByteList): sixteen
// bytes of three digits, spaced, between brackets. A fact of the format, not
// a tunable.
const scrubMaxAddrByteListLength = 1 + 16*3 + 15 + 1

// an address is written with these and nothing else, so a maximal run of them
// is the only place one can be hiding. Scanning the runs is what makes both
// families work: an ipv4 literal and every ipv6 form (full, compressed, ipv4
// mapped) fall out of the same scan, and text that merely looks address
// shaped -- the `15:42:35` of a timestamp, the `0/0` of a byte count -- holds
// no address and is left alone.
func isAddrByte(b byte) bool {
	switch {
	case '0' <= b && b <= '9':
		return true
	case 'a' <= b && b <= 'f', 'A' <= b && b <= 'F':
		return true
	case b == ':', b == '.', b == '%':
		return true
	}
	return false
}

func isAddrDigit(b byte) bool {
	return '0' <= b && b <= '9'
}

func isAddrHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// ScrubAddrsText applies the descriptor scrubber to text that leaves the
// process another way, such as a monitor alert posted to Slack.
func ScrubAddrsText(text string) string {
	return string(scrubAddrs([]byte(text)))
}

// scrubAddrs replaces every IPv4 and IPv6 literal in b with `[scrubbed]`, as
// the lb's copy does, in new storage.
//
// The input is arbitrary text: the scan finds maximal runs of address bytes
// and looks for addresses inside each, so surrounding words, timestamps, byte
// counts and ports survive. An address goes wherever it starts in its run:
// after a colon or a dot (`host:192.0.2.1`, the `{IP:192.0.2.1}` of a `%+v`),
// after hex letters (`ab192.0.2.1`, and `cafe2001:db8::1`, whose address
// starts at the last four hex digits before its first colon), or right after
// another address or an identifier's token (`h:2030f77faf03192.0.2.1`).
// Addresses that touch or overlap go as one marker
// (`192.0.2.1.198.51.100.7`, `1.25.3.192.0.2.1`), so no octet of one is left.
// An ipv4 literal glued after a digit reads as part of a longer number and
// stays. A byte list, fmt's [192 0 2 9], goes whole.
func scrubAddrs(b []byte) []byte {
	scrubbed := make([]byte, 0, len(b))
	copied := 0
	i := 0
	for i < len(b) {
		if b[i] == '[' {
			if end, _ := addrByteList(b[i:]); 0 < end {
				scrubbed = append(scrubbed, b[copied:i]...)
				scrubbed = append(scrubbed, scrubbedAddr...)
				i += end
				copied = i
				continue
			}
		}
		if !isAddrByte(b[i]) {
			i += 1
			continue
		}
		j := i
		for j < len(b) && isAddrByte(b[j]) {
			j += 1
		}
		run := b[i:j]
		// a run that cannot hold an address is passed without a scan: words
		// with hex letters in them, a timestamp, a byte count
		if !couldHoldAddr(run) {
			i = j
			continue
		}

		textStart := idTokenLength(b, i)
		start, end := nextAddr(run, 0, textStart)
		for 0 <= start {
			// addresses that touch are one marker
			nextStart, nextEnd := nextAddr(run, end, textStart)
			for nextStart == end {
				end = nextEnd
				nextStart, nextEnd = nextAddr(run, end, textStart)
			}
			lo, hi := i+start, i+end
			// ipv6 with a port is written `[addr]:port`, and the brackets
			// belong to the address that is going away
			if start == 0 && end == len(run) && copied < lo && b[lo-1] == '[' && hi < len(b) && b[hi] == ']' {
				lo -= 1
				hi += 1
			}
			scrubbed = append(scrubbed, b[copied:lo]...)
			scrubbed = append(scrubbed, scrubbedAddr...)
			copied = hi
			start, end = nextStart, nextEnd
		}
		i = j
	}
	return append(scrubbed, b[copied:]...)
}

// The length of the id token a run of address bytes starts with, or 0: the
// token connect's LogIdHasher writes for an identifier, "h:" and 12 lowercase
// hex digits (log_id_scrub.go), whose 'h' is the byte before the run. An
// identifier glued to an address is hashed before the address goes, so the
// address follows its token directly, and after a token that ends in a
// decimal digit an ipv4 address would read as part of a longer number: the
// scan starts one right after a token too (nextAddr).
func idTokenLength(text []byte, runStart int) int {
	// the colon and the hex digits; the 'h' is not an address byte
	const length = 1 + 12
	if runStart < 1 || text[runStart-1] != 'h' || len(text) < runStart+length || text[runStart] != ':' {
		return 0
	}
	for _, b := range text[runStart+1 : runStart+length] {
		if !('0' <= b && b <= '9' || 'a' <= b && b <= 'f') {
			return 0
		}
	}
	return length
}

// an ipv4 address has three dots, and an ipv6 one "::" or at least six colons,
// so text with neither cannot hold an address
func couldHoldAddr(text []byte) bool {
	return 3 <= bytes.Count(text, []byte(".")) ||
		6 <= bytes.Count(text, []byte(":")) ||
		bytes.Contains(text, []byte("::"))
}

// nextAddr finds the first address in run that starts at or after from, the
// longest that starts there, and grows it while another address starts inside
// it and ends past it, so no octet is left behind: `1.25.3.192.0.2.1` holds
// `1.25.3.192` and `192.0.2.1`, and goes whole. It returns [start, end), or
// -1, -1 when there is none. Only where an address can start is matched, each
// place once, and a match reads at most scrubMaxAddrTextLength bytes, so the scan
// is linear in the run:
//   - an ipv4 address starts at a digit that does not follow a digit (from
//     counts as a start of text, so an address can follow another directly,
//     and so does textStart, where an id token the run starts with ends, so an
//     address can follow an identifier's token directly: idTokenLength)
//   - an ipv6 address starts at a run of hex digits, at its last four when it
//     is longer (a group has at most four, and starting later in the run gives
//     the same groups after it). When a match fails, every start before where
//     it stopped fails too, as it reads fewer of the same groups, so those are
//     skipped. A run of more than four is not: its last four are a group the
//     failed match did not read.
//   - or with its "::", the last two of a run of colons, as ":::" is in no
//     address. The first colon of a longer run is the text's (`IP:::1` is
//     `IP:` and `::1`), and any between go with the address, as two of them
//     would read as "::" themselves.
func nextAddr(run []byte, from int, textStart int) (int, int) {
	start, end := -1, -1
	hexStart, hexEnd := from, from
	ipv6FailsUntil := from
	for p := from; p < len(run) && (start < 0 || p < end); p += 1 {
		c := run[p]
		if !isAddrHexDigit(c) {
			if c == ':' && (p == from || run[p-1] != ':') {
				colonsEnd := p + 1
				for colonsEnd < len(run) && run[colonsEnd] == ':' {
					colonsEnd += 1
				}
				if 2 <= colonsEnd-p {
					ellipsis := colonsEnd - 2
					if n, _ := matchIPv6(run[ellipsis:min(len(run), ellipsis+scrubMaxAddrTextLength)]); 0 < n {
						if start < 0 {
							start = min(p+1, ellipsis)
						}
						end = max(end, ellipsis+n)
					}
				}
			}
			continue
		}
		if p == from || !isAddrHexDigit(run[p-1]) {
			hexStart, hexEnd = p, p+1
			for hexEnd < len(run) && isAddrHexDigit(run[hexEnd]) {
				hexEnd += 1
			}
		}
		window := run[p:min(len(run), p+scrubMaxAddrTextLength)]
		n := 0
		// an ipv4 address's first field is at most three digits and a dot
		if isAddrDigit(c) && (p == from || p == textStart || !isAddrDigit(run[p-1])) {
			fieldEnd := p + 1
			for fieldEnd < len(run) && fieldEnd-p < 4 && isAddrDigit(run[fieldEnd]) {
				fieldEnd += 1
			}
			if fieldEnd < len(run) && run[fieldEnd] == '.' {
				n = matchIPv4(window)
			}
		}
		// and an ipv6 address's first group is followed by a colon
		if n == 0 && p == max(hexStart, hexEnd-4) && hexEnd < len(run) && run[hexEnd] == ':' && (ipv6FailsUntil <= p || 4 < hexEnd-hexStart) {
			var read int
			n, read = matchIPv6(window)
			if n == 0 {
				ipv6FailsUntil = p + read
			}
		}
		if 0 < n {
			if start < 0 {
				start = p
			}
			end = max(end, p+n)
		}
	}
	return start, end
}

// matchIPv4 is the length of the longest prefix of text that netip.ParseAddr
// reads as an ipv4 address, or 0: four fields of digits split by dots, each
// under 256 and without a leading zero
func matchIPv4(text []byte) int {
	i := 0
	for field := 0; ; field += 1 {
		fieldStart := i
		value := 0
		for i < len(text) && isAddrDigit(text[i]) {
			// "0" is a field and "01" is not
			if fieldStart < i && value == 0 {
				break
			}
			value = value*10 + int(text[i]-'0')
			if 255 < value {
				break
			}
			i += 1
		}
		if i == fieldStart {
			return 0
		}
		if field == 3 {
			// the last field ends where it stops being one: `1.2.3.45` of
			// `1.2.3.456`
			return i
		}
		if len(text) <= i || text[i] != '.' {
			return 0
		}
		i += 1
	}
}

// matchIPv6 is the length of the longest prefix of text that netip.ParseAddr
// reads as an ipv6 address without a zone, or 0, and how far it read. Its
// rules, as netip has them: groups of one to four hex digits split by colons,
// eight of them, or fewer with the one "::" standing for at least one zero
// group; an embedded ipv4 address may replace the last two groups and ends the
// address.
func matchIPv6(text []byte) (int, int) {
	best := 0
	groups := 0
	ellipsis := false
	i := 0
	if 2 <= len(text) && text[0] == ':' && text[1] == ':' {
		ellipsis = true
		i = 2
		best = 2
	}
	for groups < 8 {
		groupStart := i
		for i < len(text) && i-groupStart < 4 && isAddrHexDigit(text[i]) {
			i += 1
		}
		if i == groupStart {
			break
		}
		if i < len(text) && text[i] == '.' && (ellipsis && groups <= 5 || !ellipsis && groups == 6) {
			if n := matchIPv4(text[groupStart:]); 0 < n {
				return groupStart + n, groupStart + n
			}
		}
		groups += 1
		if ellipsis && groups < 8 || !ellipsis && groups == 8 {
			best = i
		}
		if len(text) <= i || text[i] != ':' {
			break
		}
		if i+1 < len(text) && text[i+1] == ':' {
			if ellipsis {
				break
			}
			ellipsis = true
			i += 2
			if groups < 8 {
				best = i
			}
			continue
		}
		i += 1
	}
	return best, i
}

// The length of the byte list that starts text, or 0 when it starts none: how
// fmt prints an address it reaches without a String method, a [4]byte, a
// [16]byte or a net.IP in an unexported field, as four or sixteen decimal
// bytes, spaced, between brackets, as in [192 0 2 9]. fmt writes a byte
// without leading zeros. And whether text ends in what can still become one,
// as the text a stream holds can (addrSafeCut).
func addrByteList(text []byte) (int, bool) {
	if len(text) == 0 || text[0] != '[' {
		return 0, false
	}
	k := 1
	for count := 1; ; count += 1 {
		start := k
		value := 0
		for k < len(text) && k-start < 3 && isAddrDigit(text[k]) {
			value = value*10 + int(text[k]-'0')
			k += 1
		}
		if 255 < value || 1 < k-start && text[start] == '0' {
			return 0, false
		}
		if len(text) <= k {
			return 0, true
		}
		if k == start {
			return 0, false
		}
		if text[k] == ']' {
			if count == 4 || count == 16 {
				return k + 1, false
			}
			return 0, false
		}
		if count == 16 || text[k] != ' ' {
			return 0, false
		}
		k += 1
	}
}

// Where a stream that has to forward part of a line (scrub.go) can cut text
// so that scrubAddrs finds in text[:cut] and text[cut:] what it finds in
// text: cut, or an earlier place to move the cut to. The scan reads a whole
// run of address bytes, as an address can start anywhere in one and its start
// can depend on the bytes before it, so a cut in a run, between a run and its
// brackets, or at a run's start after its '[', moves to the run's start and
// before its '[', however far back that is. A cut in a byte list, or in what
// can still become one where text ends, moves to its '['. A cut in a word,
// before a run of it that holds an address, moves back as far as an
// identifier glued to the address can start (connect.LogIdMaxTokenLength
// before the run), or to the word's start: such an identifier, as in
// `<uuid>192.0.2.1`, is hashed only once the address is gone (scrub.go
// ScrubLogLine), so the two are scrubbed together. A stream repeats the move
// until the cut stays, since the place it moves to can be in an identifier.
func addrSafeCut(text []byte, cut int) int {
	if cut <= 0 || len(text) < cut {
		return cut
	}
	for start := max(0, cut-scrubMaxAddrByteListLength+1); start < cut; start += 1 {
		if text[start] != '[' {
			continue
		}
		if end, open := addrByteList(text[start:]); open || cut < start+end {
			return start
		}
	}
	if cut == len(text) {
		return cut
	}
	before, at := text[cut-1], text[cut]
	if isAddrByte(before) && (isAddrByte(at) || at == ']') || before == '[' && isAddrByte(at) {
		runStart := cut
		for 0 < runStart && isAddrByte(text[runStart-1]) {
			runStart -= 1
		}
		if 0 < runStart && text[runStart-1] == '[' {
			return runStart - 1
		}
		cut = runStart
	}
	if cut == 0 || !isAddrWordByte(text[cut-1]) || !isAddrWordByte(text[cut]) {
		return cut
	}
	// the word's first run after the cut that holds an address, near enough
	// that an identifier across the cut can end where the address starts
	for i := cut; i < len(text) && i-cut <= connect.LogIdMaxTokenLength && isAddrWordByte(text[i]); {
		if !isAddrByte(text[i]) {
			i += 1
			continue
		}
		j := i
		for j < len(text) && isAddrByte(text[j]) {
			j += 1
		}
		if couldHoldAddr(text[i:j]) {
			if start, _ := nextAddr(text[i:j], 0, idTokenLength(text, i)); 0 <= start {
				for 0 < cut && isAddrWordByte(text[cut-1]) && i-cut < connect.LogIdMaxTokenLength {
					cut -= 1
				}
				return cut
			}
		}
		i = j
	}
	return cut
}

// A byte a word that holds an identifier or an address can hold (addrSafeCut):
// an address byte, a letter, or a byte of an id's or an email's text.
func isAddrWordByte(b byte) bool {
	switch {
	case isAddrByte(b):
		return true
	case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z':
		return true
	case b == '-', b == '_', b == '@', b == '+':
		return true
	}
	return false
}
