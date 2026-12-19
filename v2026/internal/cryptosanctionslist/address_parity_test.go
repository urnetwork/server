package cryptosanctionslist

// Normalize and the decoders under it, compared with vetted implementations on
// the same inputs (owner rule, 2026-12-18: every crypto implementation has a
// full parity test with a vetted one).
//
// The references, none of which Normalize uses:
//   - base58check: btcutil's base58.CheckDecode.
//   - bech32: btcutil's bech32. It has no bech32m, which is bech32 with another
//     constant XORed into the checksum, so a bech32m string is checked as the
//     bech32 string whose last six symbols differ by that constant;
//     TestBech32ParityPublishedVectors checks the conversion against BIP 350.
//   - eth: go-ethereum's common.Address.
//   - sol: solana-go's PublicKey.
//   - xmr: each block by math/big's base-58 parser, go-ethereum's Keccak, and
//     curve25519-voi's points.
//   - tao: go-subkey's SS58Decode.
//
// Neither side checks what a Zcash wallet checks beyond the encoding: that a
// Sapling key is a point, or a unified address's F4Jumble padding and items.

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	btcbase58 "github.com/btcsuite/btcutil/base58"
	"github.com/btcsuite/btcutil/bech32"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/oasisprotocol/curve25519-voi/curve"
	"github.com/solana-foundation/solana-go/v2"
	"github.com/vedhavyas/go-subkey/v2"
	"golang.org/x/crypto/blake2b"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newParityRand(t testing.TB) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	if value := os.Getenv("URNETWORK_TEST_PARITY_SEED"); value != "" {
		var err error
		if seed, err = strconv.ParseUint(value, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("URNETWORK_TEST_PARITY_SEED=%d", seed)
	// seeded so that a failure can be run again
	return rand.New(rand.NewPCG(seed, 0))
}

func parityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func parityUnhex(t testing.TB, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

const parityBech32Symbols = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// Exchanges bech32 and bech32m: the same string with its last six symbols
// XORed with the difference of the two constants (BIP 350).
func parityFlipBech32Constant(s string) string {
	difference := 1 ^ 0x2bc830a3
	out := []byte(s)
	for i := range 6 {
		at := len(out) - 6 + i
		symbol := strings.IndexByte(parityBech32Symbols, out[at])
		out[at] = parityBech32Symbols[symbol^(difference>>(5*(5-i))&31)]
	}
	return string(out)
}

// btcutil's verdict on s as bech32, then as bech32m.
func parityBech32Decode(s string) (hrp string, data []byte, bech32m bool, ok bool) {
	hrp, data, err := bech32.DecodeNoLimit(s)
	if err == nil {
		return hrp, data, false, true
	}
	// btcutil reaches the checksum only for a string that is well formed, so
	// any other error refuses it as bech32m too
	var checksumErr bech32.ErrInvalidChecksum
	if !errors.As(err, &checksumErr) {
		return "", nil, false, false
	}
	hrp, data, err = bech32.DecodeNoLimit(parityFlipBech32Constant(strings.ToLower(s)))
	return hrp, data, true, err == nil
}

func parityBech32Encode(t testing.TB, hrp string, data []byte, bech32m bool) string {
	t.Helper()
	s, err := bech32.Encode(hrp, data)
	if err != nil {
		t.Fatal(err)
	}
	if bech32m {
		return parityFlipBech32Constant(s)
	}
	return s
}

// The 5-bit groups of payload, padded with zero bits.
func parityGroups(t testing.TB, payload []byte) []byte {
	t.Helper()
	groups, err := bech32.ConvertBits(payload, 8, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

// btcutil's base58check payload with its version byte. btcutil indexes its
// table by code point and panics past Latin-1, so it is only asked about ASCII.
func parityBase58Check(address string) ([]byte, bool) {
	for i := 0; i < len(address); i += 1 {
		if 0x7f < address[i] {
			return nil, false
		}
	}
	payload, version, err := btcbase58.CheckDecode(address)
	return append([]byte{version}, payload...), err == nil
}

// Monero's alphabet, and math/big's digits for the same values.
const (
	parityMoneroDigits = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	parityBigDigits    = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
)

// The characters of a block of size bytes: the base-58 digits its largest
// value takes.
func parityMoneroBlockDigits(size int) int {
	if size == 0 {
		return 0
	}
	largest := new(big.Int).Lsh(big.NewInt(1), uint(8*size))
	return len(largest.Sub(largest, big.NewInt(1)).Text(58))
}

func parityMoneroEncode(raw []byte) string {
	out := ""
	for block := range slices.Chunk(raw, 8) {
		digits := new(big.Int).SetBytes(block).Text(58)
		if digits == "0" {
			digits = ""
		}
		digits = strings.Repeat("0", parityMoneroBlockDigits(len(block))-len(digits)) + digits
		for i := range digits {
			out += string(parityMoneroDigits[strings.IndexByte(parityBigDigits, digits[i])])
		}
	}
	return out
}

func parityMoneroDecode(s string) ([]byte, bool) {
	out := []byte{}
	for 0 < len(s) {
		block := s[:min(11, len(s))]
		s = s[len(block):]
		size := 0
		for parityMoneroBlockDigits(size) < len(block) {
			size += 1
		}
		if parityMoneroBlockDigits(size) != len(block) {
			return nil, false
		}
		digits := ""
		for i := range len(block) {
			value := strings.IndexByte(parityMoneroDigits, block[i])
			if value < 0 {
				return nil, false
			}
			digits += string(parityBigDigits[value])
		}
		value, ok := new(big.Int).SetString(digits, 58)
		if !ok || 8*size < value.BitLen() {
			return nil, false
		}
		out = append(out, value.FillBytes(make([]byte, size))...)
	}
	return out, true
}

// Whether key is the one encoding of a curve point: reduced, and with no sign
// on the two points at x = 0.
func parityPoint(key []byte) bool {
	var encoded curve.CompressedEdwardsY
	if _, err := encoded.SetBytes(key); err != nil || !encoded.IsCanonicalVartime() {
		return false
	}
	_, err := curve.NewEdwardsPoint().SetCompressedY(&encoded)
	return err == nil
}

// A random point's encoding.
func parityPointBytes(rng *rand.Rand) []byte {
	for {
		if key := parityBytes(rng, 32); parityPoint(key) {
			return key
		}
	}
}

// The SS58 account of address and the lead byte of its prefix. go-subkey
// refuses the lead byte 127, which Substrate takes (64..=127), so that one is
// checked here.
func paritySs58Account(address string) ([]byte, bool) {
	_, account, err := subkey.SS58Decode(address)
	if err != nil {
		raw, ok := parityRawBase58(address)
		if !ok || len(raw) != 36 || raw[0] != 127 {
			return nil, false
		}
		sum := blake2b.Sum512(append([]byte("SS58PRE"), raw[:34]...))
		return raw[2:34], bytes.Equal(sum[:2], raw[34:])
	}
	return account, len(account) == 32
}

func parityRawBase58(address string) ([]byte, bool) {
	for i := 0; i < len(address); i += 1 {
		if 0x7f < address[i] {
			return nil, false
		}
	}
	raw := btcbase58.Decode(address)
	return raw, 0 < len(raw)
}

// Whether address is 36 bytes whose first two are not how SS58 writes a prefix
// of 64 or more. sn/ss58 is fixed in its own module to refuse a lead byte
// outside 64 to 127, as Substrate does (2026-12-19), and a small prefix in two
// bytes, which Substrate takes, is that module's choice, so neither answer is
// checked here.
func parityUnsettledSs58Prefix(address string) bool {
	raw, ok := parityRawBase58(strings.TrimSpace(address))
	return ok && len(raw) == 36 && (raw[0] < 64 || 127 < raw[0] || (raw[0] < 80 && raw[1]&0x3f == 0))
}

// What the references make of address on asset's chain.
func parityNormalize(asset string, address string) (string, bool) {
	address = strings.TrimSpace(address)
	// the payload of a bech32 (or bech32m) address of one of hrps
	bech32Payload := func(data []byte) ([]byte, bool) {
		payload, err := bech32.ConvertBits(data, 5, 8, false)
		return payload, err == nil
	}
	hrp, data, bech32m, bech32Ok := parityBech32Decode(address)
	short := len(address) <= 90
	switch asset {
	case AssetBtc:
		if bech32Ok && short && slices.Contains([]string{"bc", "tb", "bcrt"}, hrp) && 0 < len(data) && data[0] <= 16 {
			program, ok := bech32Payload(data[1:])
			if !ok {
				return "", false
			}
			if data[0] == 0 {
				return strings.ToLower(address), !bech32m && (len(program) == 20 || len(program) == 32)
			}
			return strings.ToLower(address), bech32m && 2 <= len(program) && len(program) <= 40
		}
		payload, ok := parityBase58Check(address)
		return address, ok && len(payload) == 21 && slices.Contains([]byte{0, 5, 111, 196}, payload[0])
	case AssetEth:
		if !common.IsHexAddress(address) {
			return "", false
		}
		return strings.ToLower(common.HexToAddress(address).Hex()), true
	case AssetSol, AssetUsdcSolana:
		publicKey, err := solana.PublicKeyFromBase58(address)
		return publicKey.String(), err == nil
	case AssetXmr:
		raw, ok := parityMoneroDecode(address)
		if !ok || len(raw) < 5 {
			return "", false
		}
		size, ok := map[byte]int{
			// standard and subaddresses, then integrated addresses
			18: 69, 42: 69, 53: 69, 63: 69, 24: 69, 36: 69,
			19: 77, 54: 77, 25: 77,
		}[raw[0]]
		return address, ok && len(raw) == size && bytes.Equal(crypto.Keccak256(raw[:size-4])[:4], raw[size-4:]) &&
			parityPoint(raw[1:33]) && parityPoint(raw[33:65])
	case AssetZec:
		if bech32Ok {
			payload, ok := bech32Payload(data)
			if !ok {
				return "", false
			}
			switch hrp {
			case "zs", "ztestsapling":
				return strings.ToLower(address), !bech32m && short && len(payload) == 43
			case "u", "utest":
				return strings.ToLower(address), bech32m && len(address) <= unifiedMaxLength && 48 <= len(payload)
			case "tex", "textest":
				return strings.ToLower(address), bech32m && short && len(payload) == 20
			}
		}
		payload, ok := parityBase58Check(address)
		return address, ok && len(payload) == 22 && slices.Contains([]string{"\x1c\xb8", "\x1c\xbd", "\x1d\x25", "\x1c\xba"}, string(payload[:2]))
	case AssetTao:
		account, ok := paritySs58Account(address)
		if digits, isHex := strings.CutPrefix(strings.ToLower(address), "0x"); isHex {
			var err error
			account, err = hex.DecodeString(digits)
			ok = err == nil && len(account) == 32
		}
		if !ok {
			return "", false
		}
		return subkey.SS58Encode(account, 42), true
	}
	return "", false
}

// Compares Normalize with the references for address on every asset's chain.
// Returns the number of chains that take it.
func checkNormalizeParity(t testing.TB, address string) int {
	t.Helper()
	taken := 0
	for _, asset := range Assets() {
		if asset == AssetTao && parityUnsettledSs58Prefix(address) {
			continue
		}
		canonical, err := Normalize(asset, address)
		want, ok := parityNormalize(asset, address)
		if (err == nil) != ok {
			t.Errorf("Normalize(%s, %q) = %q, %v; the reference takes it: %t", asset, address, canonical, err, ok)
			continue
		}
		if err != nil {
			if !errors.Is(err, ErrInvalidAddress) {
				t.Errorf("Normalize(%s, %q): %v is not ErrInvalidAddress", asset, address, err)
			}
			continue
		}
		taken += 1
		if canonical != want {
			t.Errorf("Normalize(%s, %q) = %q, the reference gives %q", asset, address, canonical, want)
		}
		if again, err := Normalize(asset, canonical); err != nil || again != canonical {
			t.Errorf("Normalize(%s, %q) = %q, %v; not idempotent", asset, canonical, again, err)
		}
	}
	return taken
}

// Base58check, as the references' side makes it.
func parityBase58CheckEncode(version []byte, payload []byte) string {
	return btcbase58.CheckEncode(append(slices.Clone(version[1:]), payload...), version[0])
}

func parityMoneroAddress(payload []byte) string {
	return parityMoneroEncode(append(slices.Clone(payload), crypto.Keccak256(payload)[:4]...))
}

// A valid address of a random asset and form.
func parityAddress(t testing.TB, rng *rand.Rand) string {
	t.Helper()
	pick := func(values ...string) string {
		return values[rng.IntN(len(values))]
	}
	var address string
	switch rng.IntN(10) {
	case 0:
		address = parityBase58CheckEncode([]byte(pick("\x00", "\x05", "\x6f", "\xc4")), parityBytes(rng, 20))
	case 1:
		program := parityBytes(rng, 20+12*rng.IntN(2))
		address = parityBech32Encode(t, pick("bc", "tb", "bcrt"), append([]byte{0}, parityGroups(t, program)...), false)
	case 2:
		program := parityBytes(rng, 2+rng.IntN(39))
		address = parityBech32Encode(t, pick("bc", "tb", "bcrt"), append([]byte{byte(1 + rng.IntN(16))}, parityGroups(t, program)...), true)
	case 3:
		address = common.BytesToAddress(parityBytes(rng, 20)).Hex()
		address = pick(address, address[2:], "0X"+address[2:], strings.ToLower(address))
	case 4:
		raw := parityBytes(rng, 32)
		// leading zero bytes are leading '1's
		clear(raw[:rng.IntN(4)])
		address = solana.PublicKeyFromBytes(raw).String()
	case 5:
		if rng.IntN(2) == 0 {
			address = parityMoneroAddress(slices.Concat([]byte(pick("\x12", "\x2a", "\x35", "\x3f", "\x18", "\x24")), parityPointBytes(rng), parityPointBytes(rng)))
		} else {
			address = parityMoneroAddress(slices.Concat([]byte(pick("\x13", "\x36", "\x19")), parityPointBytes(rng), parityPointBytes(rng), parityBytes(rng, 8)))
		}
	case 6:
		address = parityBase58CheckEncode([]byte(pick("\x1c\xb8", "\x1c\xbd", "\x1d\x25", "\x1c\xba")), parityBytes(rng, 20))
	case 7:
		address = parityBech32Encode(t, pick("zs", "ztestsapling"), parityGroups(t, parityBytes(rng, 43)), false)
	case 8:
		if rng.IntN(2) == 0 {
			address = parityBech32Encode(t, pick("u", "utest"), parityGroups(t, parityBytes(rng, 48+rng.IntN(200))), true)
		} else {
			address = parityBech32Encode(t, pick("tex", "textest"), parityGroups(t, parityBytes(rng, 20)), true)
		}
	default:
		account := parityBytes(rng, 32)
		address = pick(
			subkey.SS58Encode(account, uint16(rng.IntN(64))),
			subkey.SS58Encode(account, uint16(64+rng.IntN(16384-64))),
			"0x"+hex.EncodeToString(account),
		)
	}
	return address
}

// One change to address, which mostly makes it invalid.
func parityMutate(rng *rand.Rand, address string) string {
	at := rng.IntN(len(address))
	symbol := func() string {
		return string(address[rng.IntN(len(address))])
	}
	switch rng.IntN(14) {
	case 0:
		return address[:at] + symbol() + address[at+1:]
	case 1:
		return address[:at] + string(rune(rng.IntN(128))) + address[at+1:]
	case 2:
		return address[:at] + symbol() + address[at:]
	case 3:
		return address[:at] + address[at+1:]
	case 4:
		other := rng.IntN(len(address))
		out := []byte(address)
		out[at], out[other] = out[other], out[at]
		return string(out)
	case 5:
		// the other case of one letter
		letter := address[at : at+1]
		if letter == strings.ToLower(letter) {
			letter = strings.ToUpper(letter)
		} else {
			letter = strings.ToLower(letter)
		}
		return address[:at] + letter + address[at+1:]
	case 6:
		return strings.ToUpper(address)
	case 7:
		return strings.ToLower(address)
	case 8:
		return address[:at]
	case 9:
		return address + address[at:]
	case 10:
		return "1" + address
	case 11:
		return address[1:]
	case 12:
		// letters whose lower or upper case is ASCII, letters that look like
		// one, and bytes that are no UTF-8
		others := []string{"\u212a", "\u017f", "\u0430", "\u00e9", "\uff11", "\xff", "\x80", "\x00"}
		return address[:at] + others[rng.IntN(len(others))] + address[at+1:]
	default:
		return " \t" + address + "\r\n\u00a0"
	}
}

// Random addresses of every form, whole and with one to three changes.
func TestNormalizeParityRandom(t *testing.T) {
	rng := newParityRand(t)
	taken := 0
	for range 3000 {
		address := parityAddress(t, rng)
		if checkNormalizeParity(t, address) == 0 {
			t.Errorf("no chain takes the valid address %q", address)
		}
		checkNormalizeParity(t, strings.ToUpper(address))
		for range 6 {
			mutated := address
			for range 1 + rng.IntN(3) {
				if mutated != "" {
					mutated = parityMutate(rng, mutated)
				}
			}
			taken += checkNormalizeParity(t, mutated)
		}
		if t.Failed() {
			return
		}
	}
	if taken == 0 {
		t.Error("no changed address stayed valid")
	}
}

// Well-formed encodings of every wrong size, version, prefix and checksum:
// what random changes almost never make, since they break the checksum.
func TestNormalizeParityBoundaries(t *testing.T) {
	rng := newParityRand(t)
	check := func(address string) {
		t.Helper()
		checkNormalizeParity(t, address)
	}
	for _, address := range []string{"", " ", "1", "11111", "0x", "0X", "bc1", "BC1", "zs1", "u1", "tex1", "bc1q", strings.Repeat("1", 32), strings.Repeat("1", 95), strings.Repeat("z", 95), strings.Repeat("1", 106), strings.Repeat("1", 4096)} {
		check(address)
	}

	// base58check: each version byte, and each payload size around 20
	for version := range 256 {
		check(parityBase58CheckEncode([]byte{byte(version)}, parityBytes(rng, 20)))
		check(parityBase58CheckEncode([]byte{0x1c, byte(version)}, parityBytes(rng, 20)))
		check(parityBase58CheckEncode([]byte{0x1d, byte(version)}, parityBytes(rng, 20)))
	}
	for size := range 40 {
		for _, version := range []string{"\x00", "\x05", "\x6f", "\xc4", "\x1c\xb8", "\x1c\xbd", "\x1d\x25", "\x1c\xba"} {
			check(parityBase58CheckEncode([]byte(version), parityBytes(rng, size)))
			check(parityBase58CheckEncode([]byte(version), make([]byte, size)))
		}
		// a raw base58 key with no checksum
		check(btcbase58.Encode(parityBytes(rng, size)))
		check(btcbase58.Encode(make([]byte, size)))
		check("0x" + hex.EncodeToString(parityBytes(rng, size)))
	}

	// segwit: each version and program size, under both checksums
	for _, hrp := range []string{"bc", "tb", "bcrt", "tc", "ltc", "b", "bc1", "u", "zs", "tex"} {
		for version := range 32 {
			for _, size := range []int{0, 1, 2, 3, 19, 20, 21, 31, 32, 33, 39, 40, 41, 42} {
				groups := append([]byte{byte(version)}, parityGroups(t, parityBytes(rng, size))...)
				for _, bech32m := range []bool{false, true} {
					address := parityBech32Encode(t, hrp, groups, bech32m)
					check(address)
					check(strings.ToUpper(address))
				}
			}
		}
	}
	// payload sizes of the Zcash forms, up to and past the length limits, and
	// human-readable parts that begin like theirs
	for _, hrp := range []string{"zs", "ztestsapling", "u", "utest", "tex", "textest", "zregtestsapling", "bc", "zs1", "zs1other", "ztestsapling1", "u1", "u1other", "utest1", "tex1", "tex1other", "textest1"} {
		sizes := []int{0, 1, 19, 20, 21, 42, 43, 44, 47, 48, 49, 50, 51, 52, 1270, 1273, 1274, 1275, 1276, 1277, 1278}
		for _, size := range sizes {
			for _, bech32m := range []bool{false, true} {
				check(parityBech32Encode(t, hrp, parityGroups(t, parityBytes(rng, size)), bech32m))
			}
		}
	}
	// padding: one more group, and each value of the last group
	for _, form := range []struct {
		hrp     string
		size    int
		bech32m bool
		lead    []byte
	}{
		{hrp: "bc", size: 20, lead: []byte{0}},
		{hrp: "bc", size: 32, lead: []byte{0}},
		{hrp: "bc", size: 32, bech32m: true, lead: []byte{1}},
		{hrp: "bc", size: 33, bech32m: true, lead: []byte{1}},
		{hrp: "zs", size: 43},
		{hrp: "u", size: 48, bech32m: true},
		{hrp: "tex", size: 20, bech32m: true},
	} {
		groups := append(slices.Clone(form.lead), parityGroups(t, parityBytes(rng, form.size))...)
		for last := range 32 {
			changed := slices.Clone(groups)
			changed[len(changed)-1] = byte(last)
			check(parityBech32Encode(t, form.hrp, changed, form.bech32m))
			check(parityBech32Encode(t, form.hrp, append(slices.Clone(groups), byte(last)), form.bech32m))
		}
		check(parityBech32Encode(t, form.hrp, append(slices.Clone(groups), 0, 0), form.bech32m))
	}

	// Monero: each tag at both sizes and around them, and a wrong checksum
	for tag := range 256 {
		for _, size := range []int{63, 64, 65, 71, 72, 73} {
			payload := slices.Concat([]byte{byte(tag)}, parityPointBytes(rng), parityPointBytes(rng), parityBytes(rng, 9))[:1+size]
			check(parityMoneroAddress(payload))
			raw := append(payload, crypto.Keccak256(payload)[:4]...)
			raw[len(raw)-1] ^= 1
			check(parityMoneroEncode(raw))
		}
	}

	// its keys: random bytes, half of which are points, the small-order points
	// and the encodings around the field's prime, with and without the sign
	for range 200 {
		check(parityMoneroAddress(append([]byte{18}, parityBytes(rng, 64)...)))
	}
	prime := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	for _, base := range []*big.Int{new(big.Int), prime} {
		for offset := int64(-4); offset < 19; offset += 1 {
			value := new(big.Int).Add(base, big.NewInt(offset))
			if value.Sign() < 0 {
				continue
			}
			key := value.FillBytes(make([]byte, 32))
			slices.Reverse(key)
			for _, sign := range []byte{0, 0x80} {
				key[31] = key[31]&0x7f | sign
				check(parityMoneroAddress(slices.Concat([]byte{18}, key, parityPointBytes(rng))))
				check(parityMoneroAddress(slices.Concat([]byte{42}, parityPointBytes(rng), key)))
			}
		}
	}

	// SS58: each one-byte prefix, two-byte prefixes over their range, each lead
	// byte, and each account size around 32
	account := parityBytes(rng, 32)
	for prefix := 0; prefix < 16384; prefix += 1 + prefix/64*13 {
		check(subkey.SS58Encode(account, uint16(prefix)))
	}
	for lead := range 256 {
		for _, size := range []int{31, 32, 33} {
			check(parityRawSs58([]byte{byte(lead)}, parityBytes(rng, size)))
			check(parityRawSs58([]byte{byte(lead), byte(rng.Uint32())}, parityBytes(rng, size)))
		}
	}
	for _, account := range [][]byte{make([]byte, 32), bytes.Repeat([]byte{0xff}, 32)} {
		check(subkey.SS58Encode(account, 42))
		check(subkey.SS58Encode(account, 0))
		check("0x" + hex.EncodeToString(account))
	}
}

// The SS58 string of raw prefix bytes, valid or not.
func parityRawSs58(prefix []byte, account []byte) string {
	payload := append(slices.Clone(prefix), account...)
	sum := blake2b.Sum512(append([]byte("SS58PRE"), payload...))
	return btcbase58.Encode(append(payload, sum[:2]...))
}

// Published addresses, with the payload each one names.
func TestNormalizeParityPublishedVectors(t *testing.T) {
	// Bitcoin Core's key_io_valid.json: base58check versions and hashes
	for _, c := range []struct {
		address string
		payload string
	}{
		{"1AGNa15ZQXAZUgFiqJ2i7Z2DPU2J6hW62i", "0065a16059864a2fdbc7c99a4723a8395bc6f188eb"},
		{"3CMNFxN1oHBc4R1EpboAL5yzHGgE611Xou", "0574f209f6ea907e2ea48f74fae05782ae8a665257"},
		{"mo9ncXisMeAoXwqcV5EWuyncbmCcQN4rVs", "6f53c0307d6851aa0ce7825ba883c6bd9ad242b486"},
		{"2N2JD6wb56AfK4tfmM6PwdVmoYk2dCKf4Br", "c46349a418fc4578d10a372b54b45c280cc8c4382f"},
	} {
		if payload, ok := parityBase58Check(c.address); !ok || hex.EncodeToString(payload) != c.payload {
			t.Errorf("the reference decodes %q to %x, %t", c.address, payload, ok)
		}
		if checkNormalizeParity(t, c.address) != 1 {
			t.Errorf("%q is not an address of one chain", c.address)
		}
	}
	// EIP-55's examples: mixed case, all capitals, all lowercase
	for _, address := range []string{
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		"0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
		"0xdbF03B407c01E7cD3CBea99509d93f8DDDC8C6FB",
		"0xD1220A0cf47c7B9Be7A2E6BA89F429762e7b9aDb",
		"0x52908400098527886E0F7030069857D2E4169EE7",
		"0x8617E340B3D01FA5F11F306F4090FD50E238070D",
		"0xde709f2102306220921060314715629080e2fb77",
		"0x27b1fdb04752bbc536007a920d24acb045561c26",
	} {
		if checkNormalizeParity(t, address) != 1 {
			t.Errorf("%q is not an address of one chain", address)
		}
	}
	// every vector the package's own tables hold
	for _, c := range validAddresses {
		if want, ok := parityNormalize(c.asset, c.address); !ok || want != c.canonical {
			t.Errorf("the reference gives %s %q as %q, %t, want %q", c.asset, c.address, want, ok, c.canonical)
		}
		checkNormalizeParity(t, c.address)
	}
	for _, c := range invalidAddresses {
		if _, ok := parityNormalize(c.asset, c.address); ok {
			t.Errorf("the reference takes %s %q", c.asset, c.address)
		}
		checkNormalizeParity(t, c.address)
	}
}

// Compares bech32Decode with btcutil for s.
func checkBech32Parity(t testing.TB, s string, maxLength int) (ok bool) {
	t.Helper()
	decoded, err := bech32Decode(s, maxLength)
	hrp, data, bech32m, ok := parityBech32Decode(s)
	ok = ok && len(s) <= maxLength
	if (err == nil) != ok {
		t.Errorf("bech32Decode(%q, %d) = %+v, %v; the reference takes it: %t", s, maxLength, decoded, err, ok)
		return ok
	}
	if ok && (decoded.hrp != hrp || !bytes.Equal(decoded.data, data) || (decoded.variant == bech32mVariant) != bech32m) {
		t.Errorf("bech32Decode(%q) = %+v, the reference gives %q %x, bech32m %t", s, decoded, hrp, data, bech32m)
	}
	return ok
}

// BIP 173's and BIP 350's strings. They also show that the reference's bech32m,
// which is btcutil's bech32 with the constant exchanged, is BIP 350's.
func TestBech32ParityPublishedVectors(t *testing.T) {
	for _, c := range []struct {
		bech32m bool
		valid   []string
		invalid []string
	}{
		{
			bech32m: false,
			valid: []string{
				"A12UEL5L",
				"a12uel5l",
				"an83characterlonghumanreadablepartthatcontainsthenumber1andtheexcludedcharactersbio1tt5tgs",
				"abcdef1qpzry9x8gf2tvdw0s3jn54khce6mua7lmqqqxw",
				"11qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqc8247j",
				"split1checkupstagehandshakeupstreamerranterredcaperred2y9e3w",
				"?1ezyfcl",
			},
			invalid: []string{
				"\x201nwldj5", "\x7f1axkwrx", "\x801eym55h",
				"an84characterslonghumanreadablepartthatcontainsthenumber1andtheexcludedcharactersbio1569pvx",
				"pzry9x0s0muk", "1pzry9x0s0muk", "x1b4n0q5v", "li1dgmt3", "de1lg7wt\xff", "A1G7SGD8", "10a06t8", "1qzzfhee",
			},
		},
		{
			bech32m: true,
			valid: []string{
				"A1LQFN3A",
				"a1lqfn3a",
				"an83characterlonghumanreadablepartthatcontainsthetheexcludedcharactersbioandnumber11sg7hg6",
				"abcdef1l7aum6echk45nj3s0wdvt2fg8x9yrzpqzd3ryx",
				"11llllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllllludsr8",
				"split1checkupstagehandshakeupstreamerranterredcaperredlc445v",
				"?1v759aa",
			},
			invalid: []string{
				"\x201xj0phk", "\x7f1g6xzxy", "\x801vctc34",
				"an84characterslonghumanreadablepartthatcontainsthetheexcludedcharactersbioandnumber11d6pts4",
				"qyrz8wqd2c9m", "1qyrz8wqd2c9m", "y1b0jsk6g", "lt1igcx5c0", "in1muywd", "mm1crxm3i", "au1s5cgom", "M1VUXWEZ", "16plkw9", "1p2gdwpf",
			},
		},
	} {
		for _, s := range c.valid {
			if hrp, _, bech32m, ok := parityBech32Decode(s); !ok || bech32m != c.bech32m {
				t.Errorf("the reference decodes %q as %q, bech32m %t, %t", s, hrp, bech32m, ok)
			}
			if !checkBech32Parity(t, s, bech32MaxLength) {
				t.Errorf("%q does not decode", s)
			}
		}
		for _, s := range c.invalid {
			if checkBech32Parity(t, s, bech32MaxLength) {
				t.Errorf("%q decodes", s)
			}
		}
	}
	// BIP 350's segwit addresses, with the witness programs of their scripts
	for _, c := range []struct {
		address string
		version byte
		program string
	}{
		{"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4", 0, "751e76e8199196d454941c45d1b3a323f1433bd6"},
		{"tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7", 0, "1863143c14c5166804bd19203356da136c985678cd4d27a1b8c6329604903262"},
		{"bc1pw508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7kt5nd6y", 1, "751e76e8199196d454941c45d1b3a323f1433bd6751e76e8199196d454941c45d1b3a323f1433bd6"},
		{"BC1SW50QGDZ25J", 16, "751e"},
		{"bc1zw508d6qejxtdg4y5r3zarvaryvaxxpcs", 2, "751e76e8199196d454941c45d1b3a323"},
		{"tb1qqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesrxh6hy", 0, "000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433"},
		{"tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c", 1, "000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433"},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0", 1, "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"},
	} {
		decoded, err := bech32Decode(c.address, bech32MaxLength)
		if err != nil || len(decoded.data) == 0 {
			t.Errorf("%q does not decode: %v", c.address, err)
			continue
		}
		program, err := convertBits(decoded.data[1:], 5, 8, false)
		if err != nil || decoded.data[0] != c.version || hex.EncodeToString(program) != c.program {
			t.Errorf("%q is version %d program %x, %v", c.address, decoded.data[0], program, err)
		}
		if checkNormalizeParity(t, c.address) != 1 {
			t.Errorf("%q is not an address of one chain", c.address)
		}
	}
}

// Random bech32 strings of any human-readable part, at each length around the
// limit, whole and changed.
func TestBech32ParityRandom(t *testing.T) {
	rng := newParityRand(t)
	for i := range 4000 {
		// any of 33 to 126 without the capitals, and with the separator
		hrp := ""
		for range 1 + rng.IntN(83) {
			hrp += strings.ToLower(string(rune(33 + rng.IntN(94))))
		}
		size := rng.IntN(100)
		if i%2 == 0 {
			// 89, 90 and 91 characters
			size = max(0, 89+rng.IntN(3)-len(hrp)-7)
		}
		groups := parityBytes(rng, size)
		for j := range groups {
			groups[j] &= 31
		}
		s := parityBech32Encode(t, hrp, groups, rng.IntN(2) == 0)
		for _, maxLength := range []int{bech32MaxLength, unifiedMaxLength} {
			if !checkBech32Parity(t, s, maxLength) && len(s) <= maxLength {
				t.Errorf("%q does not decode", s)
			}
			checkBech32Parity(t, strings.ToUpper(s), maxLength)
			checkBech32Parity(t, parityMutate(rng, s), maxLength)
		}
	}
}

// Both directions of the regrouping, at every size, padded and not, on groups
// in range; a group out of range, which btcutil truncates, is refused here.
func TestConvertBitsParity(t *testing.T) {
	rng := newParityRand(t)
	for size := range 140 {
		for _, c := range []struct {
			from uint
			to   uint
		}{{from: 8, to: 5}, {from: 5, to: 8}} {
			for _, pad := range []bool{false, true} {
				for fill := range 6 {
					data := make([]byte, size)
					if 0 < fill {
						data = parityBytes(rng, size)
					}
					for i := range data {
						data[i] &= 1<<c.from - 1
					}
					if 0 < size && fill == 2 {
						// often valid padding
						data[size-1] = 0
					}
					got, err := convertBits(data, c.from, c.to, pad)
					want, wantErr := bech32.ConvertBits(data, uint8(c.from), uint8(c.to), pad)
					if (err == nil) != (wantErr == nil) || !bytes.Equal(got, want) {
						t.Fatalf("convertBits(%x, %d, %d, %t) = %x, %v; the reference gives %x, %v", data, c.from, c.to, pad, got, err, want, wantErr)
					}
				}
			}
		}
	}
	if _, err := convertBits([]byte{32}, 5, 8, true); err == nil {
		t.Error("a 5-bit group of 32 was taken")
	}
}

// Monero's block base58 at every length, its published blocks, and the first
// value past each block size.
func TestMoneroBase58Parity(t *testing.T) {
	check := func(s string) bool {
		t.Helper()
		got, err := moneroBase58Decode(s)
		want, ok := parityMoneroDecode(s)
		if (err == nil) != ok || (ok && !bytes.Equal(got, want)) {
			t.Fatalf("moneroBase58Decode(%q) = %x, %v; the reference gives %x, %t", s, got, err, want, ok)
		}
		return ok
	}
	// monero's tests/unit_tests/base58.cpp, TEST_encode_block
	for _, c := range []struct {
		raw     string
		encoded string
	}{
		{"00", "11"}, {"39", "1z"}, {"ff", "5Q"},
		{"0000", "111"}, {"0039", "11z"}, {"0100", "15R"}, {"ffff", "LUv"},
		{"000000", "11111"}, {"000039", "1111z"}, {"010000", "11LUw"}, {"ffffff", "2UzHL"},
		{"00000039", "11111z"}, {"ffffffff", "7YXq9G"},
		{"0000000039", "111111z"}, {"ffffffffff", "VtB5VXc"},
		{"000000000039", "11111111z"}, {"ffffffffffff", "3CUsUpv9t"},
		{"00000000000039", "111111111z"}, {"ffffffffffffff", "Ahg1opVcGW"},
		{"0000000000000039", "1111111111z"}, {"ffffffffffffffff", "jpXCZedGfVQ"},
		{"0000000000000000", "11111111111"}, {"0000000000000001", "11111111112"}, {"0000000000000008", "11111111119"},
		{"0000000000000009", "1111111111A"}, {"000000000000003a", "11111111121"}, {"00ffffffffffffff", "1Ahg1opVcGW"},
		{"06156013762879f7", "22222222222"}, {"05e022ba374b2a00", "1z111111111"},
	} {
		raw := parityUnhex(t, c.raw)
		if encoded := parityMoneroEncode(raw); encoded != c.encoded {
			t.Errorf("the reference encodes %s as %q, want %q", c.raw, encoded, c.encoded)
		}
		if got, err := moneroBase58Decode(c.encoded); err != nil || !bytes.Equal(got, raw) {
			t.Errorf("moneroBase58Decode(%q) = %x, %v, want %s", c.encoded, got, err, c.raw)
		}
		check(c.encoded)
	}
	// its TEST_decode_block_neg: sizes no block has, the value past each size,
	// and characters outside the alphabet
	for _, s := range []string{"1", "z", "5R", "zz", "LUw", "zzz", "1111", "zzzz", "2UzHM", "zzzzz", "7YXq9H", "zzzzzz", "VtB5VXd", "zzzzzzz", "11111111", "3CUsUpv9u", "zzzzzzzzz", "Ahg1opVcGX", "zzzzzzzzzz", "jpXCZedGfVR", "zzzzzzzzzzz", "01111111111", "11111111110", "11111011111", "I1111111111", "O1111111111", "l1111111111", "_1111111111"} {
		if check(s) {
			t.Errorf("%q decodes", s)
		}
	}
	rng := newParityRand(t)
	for length := range 120 {
		for range 40 {
			s := make([]byte, length)
			for i := range s {
				s[i] = parityMoneroDigits[rng.IntN(58)]
			}
			check(string(s))
			if 0 < length {
				check(parityMutate(rng, string(s)))
			}
		}
	}
	for size := range 90 {
		raw := parityBytes(rng, size)
		encoded := parityMoneroEncode(raw)
		if got, err := moneroBase58Decode(encoded); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("moneroBase58Decode(%q) = %x, %v, want %x", encoded, got, err, raw)
		}
	}
	// a published Monero address, from the same file
	const address = "4AzKEX4gXdJdNeM6dfiBFL7kqund3HYGvMBF3ttsNd9SfzgYB6L7ep1Yg1osYJzLdaKAYSLVh6e6jKnAuzj3bw1oGy9kXCb"
	if checkNormalizeParity(t, address) != 1 {
		t.Errorf("%q is not an address of one chain", address)
	}
	for i := range len(address) {
		changed := address[:i] + fmt.Sprint((i+1)%9+1) + address[i+1:]
		if changed != address && checkNormalizeParity(t, changed) != 0 {
			t.Errorf("%q is an address", changed)
		}
	}
}
