package controller

// The Coinbase coins' address checks, compared with vetted implementations on
// the same inputs (owner rule, 2026-12-18: every crypto implementation has a
// full parity test with a vetted one), and with the sanctions table's
// Normalize, since a refund and its screening must agree on what an address is.
//
// The references, none of which crypto_pay_addresses.go uses for that coin:
//   - btc: btcutil's bech32, and go-subkey's base58 (decred's) with a double
//     SHA-256. btcutil has no bech32m, which is bech32 with another constant
//     XORed into the checksum, so a bech32m string is checked as the bech32
//     string whose last six symbols differ by that constant;
//     TestCryptoSegwitParityPublishedVectors checks that against BIP 350.
//   - eth: EIP-55 written over golang.org/x/crypto's Keccak.
//   - sol: solana-go's PublicKey.
//   - tao: go-subkey's SS58Decode.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcutil/bech32"
	"github.com/mr-tron/base58"
	"github.com/solana-foundation/solana-go/v2"
	"github.com/vedhavyas/go-subkey/v2"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/sha3"

	"github.com/urnetwork/server/v2026/internal/cryptosanctionslist"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newCryptoParityRand(t testing.TB) *rand.Rand {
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

func cryptoParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

const cryptoParityBech32Symbols = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// Exchanges bech32 and bech32m: the same string with its last six symbols
// XORed with the difference of the two constants (BIP 350).
func cryptoParityFlipBech32Constant(s string) string {
	difference := 1 ^ 0x2bc830a3
	out := []byte(s)
	for i := range 6 {
		at := len(out) - 6 + i
		symbol := strings.IndexByte(cryptoParityBech32Symbols, out[at])
		out[at] = cryptoParityBech32Symbols[symbol^(difference>>(5*(5-i))&31)]
	}
	return string(out)
}

func cryptoParityBech32Encode(t testing.TB, hrp string, data []byte, bech32m bool) string {
	t.Helper()
	s, err := bech32.Encode(hrp, data)
	if err != nil {
		t.Fatal(err)
	}
	if bech32m {
		return cryptoParityFlipBech32Constant(s)
	}
	return s
}

// The segwit address of version and program, valid or not.
func cryptoParitySegwitAddress(t testing.TB, hrp string, version byte, program []byte, bech32m bool) string {
	t.Helper()
	groups, err := bech32.ConvertBits(program, 8, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	return cryptoParityBech32Encode(t, hrp, append([]byte{version}, groups...), bech32m)
}

// btcutil's reading of a segwit address under hrp: the version, the program,
// and the checksum its version calls for (BIP 173, BIP 350). A version 0
// program may be of any valid size here, as for cryptoSegwitDecode.
func cryptoParitySegwitDecode(hrp string, address string) (version int, program []byte, ok bool) {
	decodedHrp, data, err := bech32.Decode(address)
	bech32m := false
	var checksumErr bech32.ErrInvalidChecksum
	if errors.As(err, &checksumErr) {
		// well formed but for a bech32 checksum
		decodedHrp, data, err = bech32.Decode(cryptoParityFlipBech32Constant(strings.ToLower(address)))
		bech32m = true
	}
	if err != nil || decodedHrp != hrp || len(data) == 0 || 16 < data[0] || (data[0] == 0) == bech32m {
		return 0, nil, false
	}
	program, err = bech32.ConvertBits(data[1:], 5, 8, false)
	if err != nil || len(program) < 2 || 40 < len(program) {
		return 0, nil, false
	}
	return int(data[0]), program, true
}

func cryptoParityBase58Check(address string) ([]byte, bool) {
	raw, err := base58.Decode(address)
	if err != nil || len(raw) < 4 {
		return nil, false
	}
	payload := raw[:len(raw)-4]
	sum := sha256.Sum256(payload)
	sum = sha256.Sum256(sum[:])
	return payload, bytes.Equal(sum[:4], raw[len(raw)-4:])
}

func cryptoParityBase58CheckEncode(payload []byte) string {
	sum := sha256.Sum256(payload)
	sum = sha256.Sum256(sum[:])
	return base58.Encode(append(slices.Clone(payload), sum[:4]...))
}

// EIP-55's case of 40 hex digits.
func cryptoParityEip55(digits string) string {
	digits = strings.ToLower(digits)
	hash := sha3.NewLegacyKeccak256()
	hash.Write([]byte(digits))
	nibbles := hex.EncodeToString(hash.Sum(nil))
	out := []byte(digits)
	for i := range out {
		if 'a' <= out[i] && '8' <= nibbles[i] {
			out[i] -= 'a' - 'A'
		}
	}
	return "0x" + string(out)
}

// What the references make of address, and whether they take it, per coin.
var cryptoParityReferences = map[string]func(address string) (string, bool){
	cryptosanctionslist.AssetBtc: func(address string) (string, bool) {
		if version, program, ok := cryptoParitySegwitDecode("bc", address); ok {
			return strings.ToLower(address), 0 < version || len(program) == 20 || len(program) == 32
		}
		payload, ok := cryptoParityBase58Check(address)
		return address, ok && len(payload) == 21 && (payload[0] == 0 || payload[0] == 5)
	},
	cryptosanctionslist.AssetEth: func(address string) (string, bool) {
		digits, prefixed := strings.CutPrefix(address, "0x")
		raw, err := hex.DecodeString(digits)
		if !prefixed || err != nil || len(raw) != 20 {
			return "", false
		}
		checksummed := cryptoParityEip55(digits)
		oneCase := digits == strings.ToLower(digits) || digits == strings.ToUpper(digits)
		return checksummed, oneCase || address == checksummed
	},
	cryptosanctionslist.AssetSol: func(address string) (string, bool) {
		publicKey, err := solana.PublicKeyFromBase58(address)
		return publicKey.String(), err == nil
	},
	cryptosanctionslist.AssetTao: func(address string) (string, bool) {
		_, account, err := subkey.SS58Decode(address)
		ok := err == nil && len(account) == 32
		if raw, rawErr := base58.Decode(address); rawErr == nil && len(raw) == 36 && raw[0] == 127 {
			// go-subkey refuses the lead byte 127, which Substrate takes (64..=127)
			sum := blake2b.Sum512(append([]byte("SS58PRE"), raw[:34]...))
			account, ok = raw[2:34], bytes.Equal(sum[:2], raw[34:])
		}
		if !ok {
			return "", false
		}
		return subkey.SS58Encode(account, 42), true
	},
}

var cryptoParityCanonicals = map[string]func(address string) (string, error){
	cryptosanctionslist.AssetBtc: cryptoBitcoinAddressCanonical,
	cryptosanctionslist.AssetEth: cryptoEthereumAddressCanonical,
	cryptosanctionslist.AssetSol: cryptoSolanaAddressCanonical,
	cryptosanctionslist.AssetTao: cryptoTaoAddressCanonical,
}

// Whether a tao address is 36 bytes whose first two are not how SS58 writes a
// prefix of 64 or more. sn/ss58 is fixed in its own module to refuse a lead
// byte outside 64 to 127, as Substrate does (2026-12-19), and a small prefix in
// two bytes, which Substrate takes, is that module's choice, so neither answer
// is checked here.
func cryptoParityUnsettledSs58Prefix(asset string, address string) bool {
	if asset != cryptosanctionslist.AssetTao {
		return false
	}
	raw, err := base58.Decode(strings.TrimSpace(address))
	return err == nil && len(raw) == 36 && (raw[0] < 64 || 127 < raw[0] || (raw[0] < 80 && raw[1]&0x3f == 0))
}

// Compares each coin's canonical form of address with its reference's, and
// with the form the sanctions table compares. Returns the number of coins that
// take it.
func checkCryptoAddressParity(t testing.TB, address string) int {
	t.Helper()
	taken := 0
	for asset, canonicalOf := range cryptoParityCanonicals {
		if cryptoParityUnsettledSs58Prefix(asset, address) {
			continue
		}
		canonical, err := canonicalOf(address)
		want, ok := cryptoParityReferences[asset](strings.TrimSpace(address))
		if (err == nil) != ok {
			t.Errorf("%s %q = %q, %v; the reference takes it: %t", asset, address, canonical, err, ok)
			continue
		}

		// the table's reading of the same string
		screened, screenErr := cryptosanctionslist.Normalize(asset, address)
		if err == nil {
			taken += 1
			if canonical != want {
				t.Errorf("%s %q = %q, the reference gives %q", asset, address, canonical, want)
			}
			if again, err := canonicalOf(canonical); err != nil || again != canonical {
				t.Errorf("%s %q = %q, %v; not idempotent", asset, canonical, again, err)
			}
			// an ETH address is compared without its checksum's case
			wantScreened := canonical
			if asset == cryptosanctionslist.AssetEth {
				wantScreened = strings.ToLower(canonical)
			}
			if screenErr != nil || screened != wantScreened {
				t.Errorf("%s %q is paid as %q and screened as %q, %v", asset, address, canonical, screened, screenErr)
			}
			continue
		}
		// the table takes more than the coins do, in these forms only
		if screenErr == nil && !cryptoParityScreenedOnly(asset, strings.TrimSpace(address), screened) {
			t.Errorf("%s %q is refused (%v) and screened as %q", asset, address, err, screened)
		}
	}
	return taken
}

// Whether the sanctions table takes a form of address that the coin's check
// refuses by design: a Bitcoin test network's, an ETH address with no 0x
// prefix or with a checksum that does not match, and a TAO account in hex.
func cryptoParityScreenedOnly(asset string, address string, screened string) bool {
	switch asset {
	case cryptosanctionslist.AssetBtc:
		payload, ok := cryptoParityBase58Check(address)
		return strings.HasPrefix(screened, "tb1") || strings.HasPrefix(screened, "bcrt1") ||
			ok && (payload[0] == 111 || payload[0] == 196)
	case cryptosanctionslist.AssetEth:
		return !strings.HasPrefix(address, "0x") || address != cryptoParityEip55(address[2:])
	case cryptosanctionslist.AssetTao:
		return strings.HasPrefix(strings.ToLower(address), "0x")
	}
	return false
}

// A valid address of a random coin and form; the sanctions table's extra forms
// are among them.
func cryptoParityAddress(t testing.TB, rng *rand.Rand) string {
	t.Helper()
	switch rng.IntN(6) {
	case 0:
		version := []byte{0, 5, 111, 196}[rng.IntN(4)]
		return cryptoParityBase58CheckEncode(append([]byte{version}, cryptoParityBytes(rng, 20)...))
	case 1:
		hrp := []string{"bc", "bc", "bc", "tb", "bcrt"}[rng.IntN(5)]
		return cryptoParitySegwitAddress(t, hrp, 0, cryptoParityBytes(rng, 20+12*rng.IntN(2)), false)
	case 2:
		hrp := []string{"bc", "bc", "bc", "tb", "bcrt"}[rng.IntN(5)]
		return cryptoParitySegwitAddress(t, hrp, byte(1+rng.IntN(16)), cryptoParityBytes(rng, 2+rng.IntN(39)), true)
	case 3:
		digits := hex.EncodeToString(cryptoParityBytes(rng, 20))
		return []string{cryptoParityEip55(digits), "0x" + digits, "0x" + strings.ToUpper(digits), "0X" + digits, digits}[rng.IntN(5)]
	case 4:
		raw := cryptoParityBytes(rng, 32)
		// leading zero bytes are leading '1's
		clear(raw[:rng.IntN(4)])
		return solana.PublicKeyFromBytes(raw).String()
	default:
		account := cryptoParityBytes(rng, 32)
		return []string{
			subkey.SS58Encode(account, 42),
			subkey.SS58Encode(account, uint16(rng.IntN(64))),
			subkey.SS58Encode(account, uint16(64+rng.IntN(16384-64))),
			"0x" + hex.EncodeToString(account),
		}[rng.IntN(4)]
	}
}

// One change to address, which mostly makes it invalid.
func cryptoParityMutate(rng *rand.Rand, address string) string {
	at := rng.IntN(len(address))
	symbol := func() string {
		return string(address[rng.IntN(len(address))])
	}
	switch rng.IntN(13) {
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
		others := []string{"\u212a", "\u017f", "\u0430", "\u00e9", "\xff", "\x00"}
		return address[:at] + others[rng.IntN(len(others))] + address[at+1:]
	default:
		return " \t" + address + "\r\n\u00a0"
	}
}

// Random addresses of every form, whole and with one to three changes.
func TestCryptoAddressParityRandom(t *testing.T) {
	rng := newCryptoParityRand(t)
	taken := 0
	for range 4000 {
		address := cryptoParityAddress(t, rng)
		taken += checkCryptoAddressParity(t, address)
		checkCryptoAddressParity(t, strings.ToUpper(address))
		for range 5 {
			mutated := address
			for range 1 + rng.IntN(3) {
				if mutated != "" {
					mutated = cryptoParityMutate(rng, mutated)
				}
			}
			checkCryptoAddressParity(t, mutated)
		}
		if t.Failed() {
			return
		}
	}
	// each form but the table's own
	if taken < 1500 {
		t.Errorf("%d of 4000 valid addresses were taken", taken)
	}
}

// Well-formed encodings of every wrong size, version, prefix and checksum:
// what random changes almost never make, since they break the checksum.
func TestCryptoAddressParityBoundaries(t *testing.T) {
	rng := newCryptoParityRand(t)
	check := func(address string) {
		t.Helper()
		checkCryptoAddressParity(t, address)
	}
	for _, address := range []string{"", " ", "1", "11111", "0x", "0X", "bc1", "BC1", "bc1q", strings.Repeat("1", 32), strings.Repeat("z", 44), strings.Repeat("1", 4096)} {
		check(address)
	}
	for version := range 256 {
		check(cryptoParityBase58CheckEncode(append([]byte{byte(version)}, cryptoParityBytes(rng, 20)...)))
	}
	for size := range 40 {
		for _, version := range []byte{0, 5, 111, 196} {
			check(cryptoParityBase58CheckEncode(append([]byte{version}, cryptoParityBytes(rng, size)...)))
			check(cryptoParityBase58CheckEncode(append([]byte{version}, make([]byte, size)...)))
		}
		// raw keys with no checksum, and hex of every size
		check(base58.Encode(cryptoParityBytes(rng, size)))
		check(base58.Encode(make([]byte, size)))
		digits := hex.EncodeToString(cryptoParityBytes(rng, size))
		for _, address := range []string{"0x" + digits, "0x" + strings.ToUpper(digits), digits, "0x" + digits + "0", "0xg" + digits[min(1, len(digits)):]} {
			check(address)
		}
	}
	for _, hrp := range []string{"bc", "tb", "bcrt", "tc", "ltc", "b", "bc1"} {
		for version := range 32 {
			for _, size := range []int{0, 1, 2, 3, 19, 20, 21, 31, 32, 33, 39, 40, 41, 42} {
				for _, bech32m := range []bool{false, true} {
					address := cryptoParitySegwitAddress(t, hrp, byte(version), cryptoParityBytes(rng, size), bech32m)
					check(address)
					check(strings.ToUpper(address))
				}
			}
		}
	}
	// padding: each value of the last group, one more group, and two
	for version, size := range map[byte]int{0: 20, 1: 32, 2: 33} {
		groups, err := bech32.ConvertBits(cryptoParityBytes(rng, size), 8, 5, true)
		if err != nil {
			t.Fatal(err)
		}
		groups = append([]byte{version}, groups...)
		for last := range 32 {
			changed := append(slices.Clone(groups[:len(groups)-1]), byte(last))
			check(cryptoParityBech32Encode(t, "bc", changed, 0 < version))
			check(cryptoParityBech32Encode(t, "bc", append(slices.Clone(groups), byte(last)), 0 < version))
		}
		check(cryptoParityBech32Encode(t, "bc", append(slices.Clone(groups), 0, 0), 0 < version))
	}

	account := cryptoParityBytes(rng, 32)
	for prefix := 0; prefix < 16384; prefix += 1 + prefix/64*13 {
		check(subkey.SS58Encode(account, uint16(prefix)))
	}
	for lead := range 256 {
		for _, size := range []int{31, 32, 33} {
			check(cryptoParityRawSs58([]byte{byte(lead)}, cryptoParityBytes(rng, size)))
			check(cryptoParityRawSs58([]byte{byte(lead), byte(rng.Uint32())}, cryptoParityBytes(rng, size)))
		}
	}
}

// The SS58 string of raw prefix bytes, valid or not.
func cryptoParityRawSs58(prefix []byte, account []byte) string {
	payload := append(slices.Clone(prefix), account...)
	sum := blake2b.Sum512(append([]byte("SS58PRE"), payload...))
	return base58.Encode(append(payload, sum[:2]...))
}

// Compares cryptoSegwitDecode, which takes lowercase, with btcutil.
func checkCryptoSegwitParity(t testing.TB, hrp string, address string) bool {
	t.Helper()
	address = strings.ToLower(address)
	version, program, err := cryptoSegwitDecode(hrp, address)
	wantVersion, wantProgram, ok := cryptoParitySegwitDecode(hrp, address)
	if (err == nil) != ok || version != wantVersion || !bytes.Equal(program, wantProgram) {
		t.Errorf("cryptoSegwitDecode(%q, %q) = %d, %x, %v; the reference gives %d, %x, %t", hrp, address, version, program, err, wantVersion, wantProgram, ok)
	}
	return ok
}

// The witness version and program of random addresses, whole and changed, and
// of a human-readable part that is not the one asked for.
func TestCryptoSegwitDecodeParity(t *testing.T) {
	rng := newCryptoParityRand(t)
	for range 4000 {
		hrp := []string{"bc", "tb", "bcrt", "a", "x1y"}[rng.IntN(5)]
		version := byte(rng.IntN(17))
		address := cryptoParitySegwitAddress(t, hrp, version, cryptoParityBytes(rng, 2+rng.IntN(39)), 0 < version)
		if !checkCryptoSegwitParity(t, hrp, address) {
			t.Errorf("%q does not decode", address)
		}
		checkCryptoSegwitParity(t, "bc", address)
		checkCryptoSegwitParity(t, hrp, cryptoParityMutate(rng, address))
	}
}

// The addresses BIP 350 publishes, with the witness programs of their scripts.
// They also show that the reference's bech32m, which is btcutil's bech32 with
// the constant exchanged, is BIP 350's.
func TestCryptoSegwitParityPublishedVectors(t *testing.T) {
	for _, c := range []struct {
		address string
		version int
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
		hrp := strings.ToLower(c.address[:2])
		if version, program, ok := cryptoParitySegwitDecode(hrp, c.address); !ok || version != c.version || hex.EncodeToString(program) != c.program {
			t.Errorf("the reference decodes %q to %d, %x, %t", c.address, version, program, ok)
		}
		checkCryptoSegwitParity(t, hrp, c.address)
		if taken := checkCryptoAddressParity(t, c.address); taken != map[string]int{"bc": 1, "tb": 0}[hrp] {
			t.Errorf("%q is taken by %d coins", c.address, taken)
		}
	}
	for _, address := range []string{
		"tc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq5zuyut",
		"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqh2y7hd",
		"tb1z0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqglt7rf",
		"BC1S0XLXVLHEMJA6C4DQV22UAPCTQUPFHLXM9H8Z3K2E72Q4K9HCZ7VQ54WELL",
		"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kemeawh",
		"tb1q0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq24jc47",
		"bc1p38j9r5y49hruaue7wxjce0updqjuyyx0kh56v8s25huc6995vvpql3jow4",
		"BC130XLXVLHEMJA6C4DQV22UAPCTQUPFHLXM9H8Z3K2E72Q4K9HCZ7VQ7ZWS8R",
		"bc1pw5dgrnzv",
		"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7v8n0nx0muaewav253zgeav",
		"BC1QR508D6QEJXTDG4Y5R3ZARVARYV98GJ9P",
		"tb1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq47Zagq",
		"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7v07qwwzcrf",
		"tb1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vpggkg4j",
		"bc1gmk9yu",
	} {
		if checkCryptoAddressParity(t, address) != 0 {
			t.Errorf("%q is taken", address)
		}
		checkCryptoSegwitParity(t, "bc", address)
		checkCryptoSegwitParity(t, "tb", address)
	}
	// Bitcoin Core's key_io_valid.json, and EIP-55's examples
	for _, address := range []string{
		"1AGNa15ZQXAZUgFiqJ2i7Z2DPU2J6hW62i",
		"3CMNFxN1oHBc4R1EpboAL5yzHGgE611Xou",
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		"0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
		"0xdbF03B407c01E7cD3CBea99509d93f8DDDC8C6FB",
		"0xD1220A0cf47c7B9Be7A2E6BA89F429762e7b9aDb",
		"0x52908400098527886E0F7030069857D2E4169EE7",
		"0x8617E340B3D01FA5F11F306F4090FD50E238070D",
		"0xde709f2102306220921060314715629080e2fb77",
		"0x27b1fdb04752bbc536007a920d24acb045561c26",
	} {
		if checkCryptoAddressParity(t, address) != 1 {
			t.Errorf("%q is not taken by one coin", address)
		}
		if strings.HasPrefix(address, "0x") && cryptoParityEip55(address[2:]) != address {
			t.Errorf("the reference writes %q as %q", address, cryptoParityEip55(address[2:]))
		}
	}
	// every case of one digit of an EIP-55 address
	const address = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	for i := 2; i < len(address); i += 1 {
		for _, digit := range fmt.Sprintf("%s%s", strings.ToLower(address[i:i+1]), strings.ToUpper(address[i:i+1])) {
			checkCryptoAddressParity(t, address[:i]+string(digit)+address[i+1:])
		}
	}
}
