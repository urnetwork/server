package server

// The keyed hash of client addresses, compared with SHA-256 over an address
// masked here bit by bit (owner rule, 2026-12-18: every crypto implementation
// has a full parity test with a vetted one). The pepper is made here.

import (
	"bytes"
	"crypto/sha256"
	"net/netip"
	"testing"
)

// address with every bit past prefix cleared.
func ipHashParityMask(address []byte, prefix int) []byte {
	out := bytes.Clone(address)
	for bit := prefix; bit < 8*len(out); bit += 1 {
		out[bit/8] &^= 0x80 >> (bit % 8)
	}
	return out
}

func TestClientIpHashParity(t *testing.T) {
	rng := newWgHandoffParityRand(t)
	previous := clientIpHashPepper
	defer func() { clientIpHashPepper = previous }()
	for _, pepper := range [][]byte{{}, []byte("synthetic-address-pepper"), wgHandoffParityBytes(rng, 100)} {
		clientIpHashPepper = func() []byte { return pepper }
		hash := func(address []byte, prefix int) [32]byte {
			return sha256.Sum256(append(ipHashParityMask(address, prefix), pepper...))
		}
		for range 200 {
			v4, v6 := [4]byte(wgHandoffParityBytes(rng, 4)), [16]byte(wgHandoffParityBytes(rng, 16))
			if got, want := ClientIpHashForAddr(netip.AddrFrom4(v4)), hash(v4[:], 29); got != want {
				t.Errorf("%v hashes to %x, the reference gives %x", v4, got, want)
			}
			if got, want := ClientIpHashForAddr(netip.AddrFrom16(v6)), hash(v6[:], 56); got != want {
				t.Errorf("%x hashes to %x, the reference gives %x", v6, got, want)
			}
			text := netip.AddrFrom16(v6).String()
			if got, err := ClientIpHash(text); err != nil || got != hash(v6[:], 56) {
				t.Errorf("%s hashes to %x, %v", text, got, err)
			}
			v4Prefix, v6Prefix := rng.IntN(33), rng.IntN(129)
			mapped := netip.AddrFrom16(netip.AddrFrom4(v4).As16())
			for _, addr := range []netip.Addr{netip.AddrFrom4(v4), mapped} {
				if got, want := ClientIpHashForAddrPrefix(addr, v4Prefix, v6Prefix), hash(v4[:], v4Prefix); got != want {
					t.Errorf("%s/%d hashes to %x, the reference gives %x", addr, v4Prefix, got, want)
				}
			}
			if got, want := ClientIpHashForAddrPrefix(netip.AddrFrom16(v6), v4Prefix, v6Prefix), hash(v6[:], v6Prefix); got != want {
				t.Errorf("%x/%d hashes to %x, the reference gives %x", v6, v6Prefix, got, want)
			}
		}
	}
	for _, address := range []string{"", "192.0.2", "192.0.2.1:80", "host.example"} {
		if hash, err := ClientIpHash(address); err == nil {
			t.Errorf("%q hashes to %x", address, hash)
		}
	}
}
