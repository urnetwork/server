package model

// Wallet sign-in's signature verifiers, compared with vetted implementations
// on the same inputs (owner rule, 2026-12-18: every crypto implementation has
// a full parity test with a vetted one). Every key is made here.
//
// The references, none of which the verifiers use:
//   - Ethereum: decred's secp256k1 public key recovery, over an EIP-191 hash by
//     golang.org/x/crypto's Keccak. The verifier recovers with go-ethereum.
//   - Bittensor: go-subkey's SS58, curve25519-voi's sr25519 and ed25519. The
//     verifier uses go-schnorrkel and crypto/ed25519.
//   - Solana: curve25519-voi's ed25519 and go-subkey's base58 (decred's).

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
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

	"github.com/ChainSafe/go-schnorrkel"
	decredbase58 "github.com/decred/base58"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/ethereum/go-ethereum/crypto"
	voied25519 "github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
	"github.com/oasisprotocol/curve25519-voi/primitives/sr25519"
	"github.com/vedhavyas/go-subkey/v2"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/sha3"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newWalletParityRand(t testing.TB) *rand.Rand {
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

func walletParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func walletParityUnhex(t testing.TB, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Messages at the edges: empty, not UTF-8, with the wrapper's own text, around
// the sizes whose decimal length gains a digit, and random.
func walletParityMessages(rng *rand.Rand) []string {
	messages := []string{
		"",
		"\x00",
		"\xff\xfe",
		"<Bytes></Bytes>",
		"<Bytes>wrapped already</Bytes>",
		FormatWalletAuthChallengeMessage("synthetic-challenge", 1_800_000_000),
		"caf\u00e9 \u4e16\u754c",
	}
	for _, size := range []int{1, 9, 10, 11, 99, 100, 101, 135, 136, 137, 999, 1000, 5000} {
		messages = append(messages, string(walletParityBytes(rng, size)))
	}
	return messages
}

func walletParityKeccak(data []byte) []byte {
	hash := sha3.NewLegacyKeccak256()
	hash.Write(data)
	return hash.Sum(nil)
}

// The EIP-191 (version 0x45) hash of message.
func walletParityEthereumHash(message string) []byte {
	return walletParityKeccak([]byte("\x19Ethereum Signed Message:\n" + strconv.Itoa(len(message)) + message))
}

func walletParityEthereumAddress(publicKey *secp256k1.PublicKey) string {
	return "0x" + hex.EncodeToString(walletParityKeccak(publicKey.SerializeUncompressed()[1:])[12:])
}

// The address decred recovers from a 65-byte r, s, v over message, v being a
// recovery code of 0 to 3 or that plus 27.
func walletParityEthereumRecover(message string, signature []byte) (string, bool) {
	code := signature[64]
	if 27 <= code {
		code -= 27
	}
	if 3 < code {
		return "", false
	}
	// decred's compact form leads with the code plus 27
	compact := append([]byte{27 + code}, signature[:64]...)
	publicKey, _, err := ecdsa.RecoverCompact(compact, walletParityEthereumHash(message))
	if err != nil {
		return "", false
	}
	return walletParityEthereumAddress(publicKey), true
}

// Compares VerifyEthereumSignature with decred for signature over message:
// with the address decred recovers, with another, and with the encodings a
// client may send. Returns the recovered address.
func checkEthereumParity(t testing.TB, message string, signature []byte) (string, bool) {
	t.Helper()
	address, recovered := walletParityEthereumRecover(message, signature)
	other := "0x" + strings.Repeat("00", 19) + "01"
	if !recovered {
		// nothing recovers, so no address verifies and each attempt is an error
		address = other
	}
	encoded := hex.EncodeToString(signature)
	for _, signatureText := range []string{encoded, "0x" + strings.ToUpper(encoded), base64.StdEncoding.EncodeToString(signature), base64.RawURLEncoding.EncodeToString(signature)} {
		for _, candidate := range []string{address, "0x" + strings.ToUpper(address[2:])} {
			valid, err := VerifyEthereumSignature(candidate, message, signatureText)
			if valid != recovered || (err == nil) != recovered {
				t.Errorf("VerifyEthereumSignature(%q, %q, %q) = %t, %v; the reference recovers %q, %t", candidate, message, signatureText, valid, err, address, recovered)
			}
		}
	}
	for _, candidate := range []string{other, "", address[2:], address + "0", address[:41]} {
		if candidate == address {
			continue
		}
		if valid, err := VerifyEthereumSignature(candidate, message, encoded); valid || (err == nil) != recovered {
			t.Errorf("VerifyEthereumSignature(%q, %q, %s) = %t, %v; the reference recovers %q, %t", candidate, message, encoded, valid, err, address, recovered)
		}
	}
	return address, recovered
}

// Signatures by both libraries over every message verify for their signer, and
// each changed one gives the address decred recovers, or none.
func TestEthereumSignatureParityRandom(t *testing.T) {
	rng := newWalletParityRand(t)
	for _, message := range walletParityMessages(rng) {
		for round := range 6 {
			privateKeyBytes := walletParityBytes(rng, 32)
			privateKey := secp256k1.PrivKeyFromBytes(privateKeyBytes)
			signer := walletParityEthereumAddress(privateKey.PubKey())
			compact := ecdsa.SignCompact(privateKey, walletParityEthereumHash(message), false)
			signature := append(slices.Clone(compact[1:]), compact[0]-27*byte(round%2))
			if round%3 == 0 {
				gethKey, err := crypto.ToECDSA(privateKeyBytes)
				if err != nil {
					t.Fatal(err)
				}
				if signature, err = crypto.Sign(walletParityEthereumHash(message), gethKey); err != nil {
					t.Fatal(err)
				}
			}
			if address, recovered := checkEthereumParity(t, message, signature); !recovered || address != signer {
				t.Fatalf("the reference recovers %q, %t, want the signer %q", address, recovered, signer)
			}
			if valid, _ := VerifyEthereumSignature(signer, message+"\x00", hex.EncodeToString(signature)); valid {
				t.Errorf("a signature over %q verifies over a longer message", message)
			}
			for range 12 {
				changed := slices.Clone(signature)
				changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
				checkEthereumParity(t, message, changed)
			}
			checkEthereumParity(t, message, walletParityBytes(rng, 65))
		}
	}
}

// Every recovery code, and r and s at the edges of the group order and the
// field: 0, 1, the order and its neighbors, r above the order's distance from
// the field's prime, whose recovery codes 2 and 3 name no point, and the high
// s that mirrors a low one.
func TestEthereumSignatureParityBoundaries(t *testing.T) {
	rng := newWalletParityRand(t)
	order := secp256k1.S256().N
	prime := secp256k1.S256().P
	message := "recovery boundary"
	privateKey := secp256k1.PrivKeyFromBytes(walletParityBytes(rng, 32))
	compact := ecdsa.SignCompact(privateKey, walletParityEthereumHash(message), false)
	r, s, code := compact[1:33], compact[33:65], compact[0]-27

	for v := range 256 {
		checkEthereumParity(t, message, append(slices.Concat(r, s), byte(v)))
	}
	one := big.NewInt(1)
	add := func(a *big.Int, b *big.Int) *big.Int { return new(big.Int).Add(a, b) }
	sub := func(a *big.Int, b *big.Int) *big.Int { return new(big.Int).Sub(a, b) }
	half := new(big.Int).Rsh(order, 1)
	gap := sub(prime, order)
	largest := sub(new(big.Int).Lsh(one, 256), one)
	edges := []*big.Int{new(big.Int), one, big.NewInt(2), half, add(half, one), sub(order, one), order, add(order, one), sub(prime, one), prime, largest, sub(gap, one), gap, add(gap, one)}
	// small r, for which r plus the order is often a point's x
	for small := range 24 {
		edges = append(edges, big.NewInt(int64(3+small)), sub(gap, big.NewInt(int64(2+small))))
	}
	recovered := map[byte]int{}
	for _, edge := range edges {
		edgeBytes := edge.FillBytes(make([]byte, 32))
		for v := range byte(5) {
			if _, ok := checkEthereumParity(t, message, append(slices.Concat(edgeBytes, s), v)); ok {
				recovered[v] += 1
			}
			checkEthereumParity(t, message, append(slices.Concat(r, edgeBytes), v))
			checkEthereumParity(t, message, append(slices.Concat(edgeBytes, edgeBytes), v))
		}
	}
	for v := range byte(4) {
		if recovered[v] == 0 {
			t.Errorf("no edge recovers under code %d", v)
		}
	}

	// the mirrored signature recovers the same signer: Ethereum's own recovery
	// takes a high s, and a challenge is used once
	mirrored := sub(order, new(big.Int).SetBytes(s)).FillBytes(make([]byte, 32))
	signer := walletParityEthereumAddress(privateKey.PubKey())
	if address, ok := checkEthereumParity(t, message, append(slices.Concat(r, mirrored), code^1)); !ok || address != signer {
		t.Errorf("the mirrored signature recovers %q, %t, want %q", address, ok, signer)
	}

	// signature encodings of every size but 65 bytes
	for size := range 70 {
		if size == 65 {
			continue
		}
		for _, encoded := range []string{hex.EncodeToString(walletParityBytes(rng, size)), base64.StdEncoding.EncodeToString(walletParityBytes(rng, size)), base64.RawURLEncoding.EncodeToString(walletParityBytes(rng, size))} {
			if valid, err := VerifyEthereumSignature(signer, message, encoded); valid || err == nil {
				t.Errorf("a %d-byte signature %q gives %t, %v", size, encoded, valid, err)
			}
		}
	}
}

// web3.js's documented example of eth.accounts.sign: a key, a message, and the
// signature and address they give.
func TestEthereumSignatureParityPublishedVector(t *testing.T) {
	const message = "Some data"
	privateKey := secp256k1.PrivKeyFromBytes(walletParityUnhex(t, "4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"))
	signature := walletParityUnhex(t, "b91467e570a6466aa9e9876cbcd013baba02900b8979d43fe208a4a4f339f5fd6007e74cd82e037b800186422fc2da167c747ef045e5d18a5f5d4300f8e1a0291c")
	if hash := hex.EncodeToString(walletParityEthereumHash(message)); hash != "1da44b586eb0729ff70a73c326926f6ed5a25f5b056e7f47fbc6e58d86871655" {
		t.Errorf("the reference hashes the message to %s", hash)
	}
	address, recovered := checkEthereumParity(t, message, signature)
	if !recovered || address != walletParityEthereumAddress(privateKey.PubKey()) || address != "0x2c7536e3605d9c16a7a3d7b1898e529396a65c23" {
		t.Errorf("the published signature recovers %q, %t", address, recovered)
	}
}

// curve25519-voi's ed25519 with the verifiers' rules: crypto/ed25519's
// cofactorless equation and canonical R, and neither a small-order nor a
// non-canonical key (connect/protocol/ed25519_public_key.go).
func walletParityEd25519Verify(publicKey []byte, message []byte, signature []byte) bool {
	return voied25519.VerifyWithOptions(publicKey, message, signature, &voied25519.Options{
		Verify: &voied25519.VerifyOptions{
			AllowSmallOrderR:   true,
			CofactorlessVerify: true,
		},
	})
}

// curve25519-voi's sr25519 in the substrate context. It takes the identity as
// a key, under which anyone can sign; go-schnorrkel refuses that key, and so
// must sign-in.
func walletParitySr25519Verify(publicKey []byte, message []byte, signature []byte) bool {
	key, err := sr25519.NewPublicKeyFromBytes(publicKey)
	if err != nil || bytes.Equal(publicKey, make([]byte, 32)) {
		return false
	}
	parsed, err := sr25519.NewSignatureFromBytes(signature)
	if err != nil {
		return false
	}
	return key.Verify(sr25519.NewSigningContext([]byte("substrate")).NewTranscriptBytes(message), parsed)
}

// What the references make of a Bittensor sign-in: the address is the one
// spelling of a 32-byte key under prefix 42, and the signature covers the
// message wrapped in <Bytes> or bare, by the scheme its last byte's marker
// names.
func walletParityBittensorVerify(address string, message string, signature []byte) bool {
	format, publicKey, err := subkey.SS58Decode(address)
	if err != nil || format != 42 || len(publicKey) != 32 || subkey.SS58Encode(publicKey, 42) != address || len(signature) != 64 {
		return false
	}
	verify := walletParityEd25519Verify
	if signature[63]&0x80 != 0 {
		verify = walletParitySr25519Verify
	}
	return verify(publicKey, []byte("<Bytes>"+message+"</Bytes>"), signature) || verify(publicKey, []byte(message), signature)
}

// Compares VerifyBittensorSignature with the references. Returns the verdict.
func checkBittensorParity(t testing.TB, address string, message string, signature []byte) bool {
	t.Helper()
	want := walletParityBittensorVerify(address, message, signature)
	encoded := hex.EncodeToString(signature)
	for _, signatureText := range []string{encoded, "0x" + strings.ToUpper(encoded)} {
		valid, err := VerifyBittensorSignature(address, message, signatureText)
		if valid != want || (valid && err != nil) {
			t.Errorf("VerifyBittensorSignature(%q, %q, %q) = %t, %v; the reference: %t", address, message, signatureText, valid, err, want)
		}
	}
	return want
}

// The public key and signer of one sr25519 or ed25519 account, by the named
// library.
func walletParityAccount(t testing.TB, rng *rand.Rand, scheme string) (publicKey []byte, sign func(message []byte) []byte) {
	t.Helper()
	fail := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	seed := [32]byte(walletParityBytes(rng, 32))
	switch scheme {
	case "go-schnorrkel":
		miniSecret, err := schnorrkel.NewMiniSecretKeyFromRaw(seed)
		fail(err)
		encoded := miniSecret.Public().Encode()
		return encoded[:], func(message []byte) []byte {
			signature, err := miniSecret.ExpandEd25519().Sign(schnorrkel.NewSigningContext([]byte("substrate"), message))
			fail(err)
			encoded := signature.Encode()
			return encoded[:]
		}
	case "voi sr25519":
		miniSecret, err := sr25519.NewMiniSecretKeyFromBytes(seed[:])
		fail(err)
		keyPair := miniSecret.ExpandEd25519().KeyPair()
		encoded, err := keyPair.PublicKey().MarshalBinary()
		fail(err)
		return encoded, func(message []byte) []byte {
			signature, err := keyPair.Sign(nil, sr25519.NewSigningContext([]byte("substrate")).NewTranscriptBytes(message))
			fail(err)
			encoded, err := signature.MarshalBinary()
			fail(err)
			return encoded
		}
	case "voi ed25519":
		privateKey := voied25519.NewKeyFromSeed(seed[:])
		return privateKey.Public().(voied25519.PublicKey), func(message []byte) []byte {
			return voied25519.Sign(privateKey, message)
		}
	default:
		privateKey := ed25519.NewKeyFromSeed(seed[:])
		return privateKey.Public().(ed25519.PublicKey), func(message []byte) []byte {
			return ed25519.Sign(privateKey, message)
		}
	}
}

// Both schemes, signed by two libraries each, over every message, wrapped and
// bare, whole and changed.
func TestBittensorSignatureParityRandom(t *testing.T) {
	rng := newWalletParityRand(t)
	for _, scheme := range []string{"go-schnorrkel", "voi sr25519", "voi ed25519", "crypto/ed25519"} {
		for i, message := range walletParityMessages(rng) {
			publicKey, sign := walletParityAccount(t, rng, scheme)
			address := subkey.SS58Encode(publicKey, 42)
			otherPublicKey, _ := walletParityAccount(t, rng, scheme)
			for _, signed := range []string{message, "<Bytes>" + message + "</Bytes>"} {
				signature := sign([]byte(signed))
				if !checkBittensorParity(t, address, message, signature) {
					t.Fatalf("%s: a signature over %q does not verify", scheme, signed)
				}
				if checkBittensorParity(t, subkey.SS58Encode(otherPublicKey, 42), message, signature) {
					t.Errorf("%s: a signature verifies for another key", scheme)
				}
				// one byte added to the message, and another prefix
				checkBittensorParity(t, address, message+"\x00", signature)
				checkBittensorParity(t, subkey.SS58Encode(publicKey, 0), message, signature)
				for range 8 {
					changed := slices.Clone(signature)
					changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
					if checkBittensorParity(t, address, message, changed) {
						t.Errorf("%s: a changed signature verifies", scheme)
					}
				}
				// the other scheme's marker
				crossed := slices.Clone(signature)
				crossed[63] ^= 0x80
				checkBittensorParity(t, address, message, crossed)
			}
			// another signing context
			if i == 0 {
				miniSecret, err := schnorrkel.GenerateMiniSecretKey()
				if err != nil {
					t.Fatal(err)
				}
				signature, err := miniSecret.ExpandEd25519().Sign(schnorrkel.NewSigningContext([]byte("other"), []byte(message)))
				if err != nil {
					t.Fatal(err)
				}
				encodedKey, encoded := miniSecret.Public().Encode(), signature.Encode()
				if checkBittensorParity(t, subkey.SS58Encode(encodedKey[:], 42), message, encoded[:]) {
					t.Error("a signature in another context verifies")
				}
			}
		}
	}
}

// The order of the prime-order group of ed25519 and ristretto255.
func walletParityGroupOrder(t testing.TB) *big.Int {
	t.Helper()
	order, ok := new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)
	if !ok {
		t.Fatal("not a number")
	}
	return order
}

func walletParityLittleEndian(value *big.Int) []byte {
	out := value.FillBytes(make([]byte, 32))
	slices.Reverse(out)
	return out
}

// Encodings at the edges of both schemes: scalars at 0 and around the group
// order, the same scalar plus the order, points that are the identity, of
// small order, not reduced, negative or not on the curve, as the key and as R,
// each over the marker set and clear.
func TestBittensorSignatureParityBoundaries(t *testing.T) {
	rng := newWalletParityRand(t)
	message := "scheme boundary"
	order := walletParityGroupOrder(t)
	prime := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	scalars := [][]byte{}
	for _, base := range []*big.Int{new(big.Int), order, new(big.Int).Lsh(order, 1), new(big.Int).Lsh(order, 2), new(big.Int).Lsh(big.NewInt(1), 252), new(big.Int).Lsh(big.NewInt(1), 255)} {
		for offset := int64(-2); offset <= 2; offset += 1 {
			if value := new(big.Int).Add(base, big.NewInt(offset)); 0 <= value.Sign() {
				scalars = append(scalars, walletParityLittleEndian(value))
			}
		}
	}
	points := [][]byte{bytes.Repeat([]byte{0xff}, 32), append(bytes.Repeat([]byte{0xff}, 31), 0x7f)}
	for _, base := range []*big.Int{new(big.Int), prime} {
		for offset := int64(-3); offset <= 18; offset += 1 {
			value := new(big.Int).Add(base, big.NewInt(offset))
			if 0 <= value.Sign() {
				point := walletParityLittleEndian(value)
				points = append(points, point)
				signed := slices.Clone(point)
				signed[31] |= 0x80
				points = append(points, signed)
			}
		}
	}
	for _, text := range []string{
		// order 8, both signs, and not reduced
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc85",
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa",
		// RFC 9496's ristretto255 base point, and one of its bad encodings of
		// each kind: negative field element, non-square, negative xy, s = -1
		"e2f2ae0a6abc4e71a884a961c500515f58e30b6aa582dd8db6a65945e08d2d76",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"ed57ffd8c914fb201471d1c3d245ce3c746fcbe63a3679d51b6a516ebebe0e20",
		"26948d35ca62e643e26a83177332e6b6afeb9d08e4268b650f1f5bbd8d81d371",
		"3eb858e78f5a7254d8c9731174a94f76755fd3941c0ac93735c07ba14579630e",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
	} {
		points = append(points, walletParityUnhex(t, text))
	}

	for _, scheme := range []string{"voi sr25519", "crypto/ed25519"} {
		publicKey, sign := walletParityAccount(t, rng, scheme)
		address := subkey.SS58Encode(publicKey, 42)
		signature := sign([]byte(message))
		marker := signature[63] & 0x80

		// the same scalar plus multiples of the order, which would be a second
		// signature if it were taken
		scalar := slices.Clone(signature[32:])
		scalar[31] &= 0x7f
		slices.Reverse(scalar)
		for multiple := range int64(8) {
			value := new(big.Int).Add(new(big.Int).SetBytes(scalar), new(big.Int).Mul(order, big.NewInt(multiple)))
			if 255 < value.BitLen() {
				break
			}
			changed := append(slices.Clone(signature[:32]), walletParityLittleEndian(value)...)
			changed[63] |= marker
			if verified := checkBittensorParity(t, address, message, changed); verified != (multiple == 0) {
				t.Errorf("%s: the scalar plus %d times the order gives %t", scheme, multiple, verified)
			}
		}
		for _, high := range []byte{0, 0x80} {
			for _, scalarBytes := range scalars {
				changed := append(slices.Clone(signature[:32]), scalarBytes...)
				changed[63] = changed[63]&0x7f | high
				checkBittensorParity(t, address, message, changed)
				for _, point := range points {
					pointed := append(slices.Clone(point), changed[32:]...)
					checkBittensorParity(t, address, message, pointed)
				}
			}
			for _, point := range points {
				changed := append(slices.Clone(point), signature[32:]...)
				changed[63] = changed[63]&0x7f | high
				checkBittensorParity(t, address, message, changed)
				// as the key, under a real signature and under R = point, S = 0
				pointAddress := subkey.SS58Encode(point, 42)
				checkBittensorParity(t, pointAddress, message, changed)
				zero := append(slices.Clone(point), make([]byte, 32)...)
				zero[63] = high
				checkBittensorParity(t, pointAddress, message, zero)
				identity := make([]byte, 64)
				identity[0] = 1
				identity[63] = high
				checkBittensorParity(t, pointAddress, message, identity)
				identity[0] = 0
				checkBittensorParity(t, pointAddress, message, identity)
			}
		}
		// signatures of every size but 64 bytes
		for size := range 70 {
			if size != 64 {
				if checkBittensorParity(t, address, message, append(slices.Clone(signature), make([]byte, 6)...)[:size]) {
					t.Errorf("a %d-byte signature verifies", size)
				}
			}
		}
	}

	// the reference takes the identity as an sr25519 key, under which R = [s]B
	// verifies over any message; sign-in must not
	identityAddress := subkey.SS58Encode(make([]byte, 32), 42)
	zeroSignature := make([]byte, 64)
	zeroSignature[63] = 0x80
	identityKey, err := sr25519.NewPublicKeyFromBytes(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := sr25519.NewSignatureFromBytes(zeroSignature)
	if err != nil {
		t.Fatal(err)
	}
	if !identityKey.Verify(sr25519.NewSigningContext([]byte("substrate")).NewTranscriptBytes([]byte(message)), parsed) {
		t.Error("the identity key no longer verifies the zero signature in the reference")
	}
	if checkBittensorParity(t, identityAddress, message, zeroSignature) {
		t.Error("the identity key signs in")
	}
}

// The addresses sign-in takes: the one spelling of each key under prefix 42.
func TestBittensorAddressParity(t *testing.T) {
	rng := newWalletParityRand(t)
	check := func(address string) {
		t.Helper()
		publicKey, err := DecodeBittensorAddress(address)
		format, want, wantErr := subkey.SS58Decode(address)
		ok := wantErr == nil && format == 42 && len(want) == 32 && subkey.SS58Encode(want, 42) == address
		if (err == nil) != ok || (ok && !bytes.Equal(publicKey[:], want)) {
			t.Errorf("DecodeBittensorAddress(%q) = %x, %v; the reference gives %d, %x, %v", address, publicKey, err, format, want, wantErr)
		}
	}
	for range 500 {
		publicKey := walletParityBytes(rng, 32)
		address := subkey.SS58Encode(publicKey, 42)
		check(address)
		check(subkey.SS58Encode(publicKey, uint16(rng.IntN(16384))))
		at := rng.IntN(len(address))
		symbol := string(address[rng.IntN(len(address))])
		for _, changed := range []string{
			address[:at] + symbol + address[at+1:],
			address[:at] + symbol + address[at:],
			address[:at] + address[at+1:],
			address[:at],
			"1" + address,
			" " + address,
			address + "\n",
			strings.ToLower(address),
			address[:at] + "\u212a" + address[at+1:],
		} {
			check(changed)
		}
	}
	for size := range 70 {
		check(subkey.SS58Encode(walletParityBytes(rng, size), 42))
		check(decredbase58.Encode(walletParityBytes(rng, size)))
	}
	// the two-byte spelling of prefix 42, which the reference decodes and
	// spells otherwise, so one key would have two addresses
	payload := append([]byte{0x4a, 0x80}, walletParityBytes(rng, 32)...)
	sum := blake2b.Sum512(append([]byte("SS58PRE"), payload...))
	twoBytes := decredbase58.Encode(append(payload, sum[:2]...))
	if format, _, err := subkey.SS58Decode(twoBytes); err != nil || format != 42 {
		t.Errorf("the reference decodes %q to format %d, %v", twoBytes, format, err)
	}
	for _, address := range []string{"", "1", strings.Repeat("1", 35), twoBytes} {
		check(address)
	}
}

// Compares VerifySolanaSignature with the references. Returns the verdict.
func checkSolanaParity(t testing.TB, publicKey []byte, message string, signature []byte) bool {
	t.Helper()
	want := len(publicKey) == 32 && len(signature) == 64 && walletParityEd25519Verify(publicKey, []byte(message), signature)
	address := decredbase58.Encode(publicKey)
	valid, err := VerifySolanaSignature(address, message, base64.StdEncoding.EncodeToString(signature))
	if valid != want || (valid && err != nil) {
		t.Errorf("VerifySolanaSignature(%q, %q, %x) = %t, %v; the reference: %t", address, message, signature, valid, err, want)
	}
	if len(signature) != 64 && !errors.Is(err, ErrWalletSignatureEncoding) && len(publicKey) == 32 {
		t.Errorf("a %d-byte signature gives %v", len(signature), err)
	}
	return want
}

// RFC 8032's ed25519 vectors, and the twelve cases of "Taming the many EdDSAs"
// (Chalkias, Garillot and Nikolaenko, 2020), whose verdicts differ between
// implementations, over every ed25519 sign-in; and the published sr25519
// signatures in the substrate context.
func TestWalletSignatureParityPublishedVectors(t *testing.T) {
	for _, c := range []struct {
		name      string
		publicKey string
		message   string
		signature string
		verifies  bool
	}{
		{"RFC 8032 1", "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a", "", "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b", true},
		{"RFC 8032 2", "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c", "72", "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00", true},
		{"RFC 8032 3", "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025", "af82", "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a", true},
		{"RFC 8032 SHA(abc)", "ec172b93ad5e563bf4932c70e1245034c35467ef2efd4d64ebf819683467e2bf", "ddaf35a193617abacc417349ae20413112e6fa4e89a97ea20a9eeee64b55d39a2192992a274fc1a836ba3c23a3feebbd454d4423643ce80e2a9ac94fa54ca49f", "dc2a4459e7369633a52b1bf277839a00201009a3efbf3ecb69bea2186c26b58909351fc9ac90b3ecfdfbc7c66431e0303dca179c138ac17ad9bef1177331a704", true},
		{"small-order A and R", "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa", "8c93255d71dcab10e8f379c26200f3c7bd5f09d9bc3068d3ef4edeb4853022b6", "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a0000000000000000000000000000000000000000000000000000000000000000", false},
		{"small-order A, mixed-order R", "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa", "9bd9f44f4dcc75bd531b56b2cd280b0bb38fc1cd6d1230e14861d861de092e79", "f7badec5b8abeaf699583992219b7b223f1df3fbbea919844e3f7c554a43dd43a5bb704786be79fc476f91d3f3f89b03984d8068dcf1bb7dfc6637b45450ac04", false},
		{"mixed-order A, small-order R", "f7badec5b8abeaf699583992219b7b223f1df3fbbea919844e3f7c554a43dd43", "aebf3f2601a0c8c5d39cc7d8911642f740b78168218da8471772b35f9d35b9ab", "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa8c4bd45aecaca5b24fb97bc10ac27ac8751a7dfe1baff8b953ec9f5833ca260e", true},
		{"mixed-order A and R", "cdb267ce40c5cd45306fa5d2f29731459387dbf9eb933b7bd5aed9a765b88d4d", "9bd9f44f4dcc75bd531b56b2cd280b0bb38fc1cd6d1230e14861d861de092e79", "9046a64750444938de19f227bb80485e92b83fdb4b6506c160484c016cc1852f87909e14428a7a1d62e9f22f3d3ad7802db02eb2e688b6c52fcd6648a98bd009", true},
		{"cofactored only", "cdb267ce40c5cd45306fa5d2f29731459387dbf9eb933b7bd5aed9a765b88d4d", "e47d62c63f830dc7a6851a0b1f33ae4bb2f507fb6cffec4011eaccd55b53f56c", "160a1cb0dc9c0258cd0a7d23e94d8fa878bcb1925f2c64246b2dee1796bed5125ec6bc982a269b723e0668e540911a9a6a58921d6925e434ab10aa7940551a09", false},
		{"cofactored only, 8(hA)", "cdb267ce40c5cd45306fa5d2f29731459387dbf9eb933b7bd5aed9a765b88d4d", "e47d62c63f830dc7a6851a0b1f33ae4bb2f507fb6cffec4011eaccd55b53f56c", "21122a84e0b5fca4052f5b1235c80a537878b38f3142356b2c2384ebad4668b7e40bc836dac0f71076f9abe3a53f9c03c1ceeeddb658d0030494ace586687405", false},
		{"S above the order", "442aad9f089ad9e14647b1ef9099a1ff4798d78589e66f28eca69c11f582a623", "85e241a07d148b41e47d62c63f830dc7a6851a0b1f33ae4bb2f507fb6cffec40", "e96f66be976d82e60150baecff9906684aebb1ef181f67a7189ac78ea23b6c0e547f7690a0e2ddcd04d87dbc3490dc19b3b3052f7ff0538cb68afb369ba3a514", false},
		{"S far above the order", "442aad9f089ad9e14647b1ef9099a1ff4798d78589e66f28eca69c11f582a623", "85e241a07d148b41e47d62c63f830dc7a6851a0b1f33ae4bb2f507fb6cffec40", "8ce5b96c8f26d0ab6c47958c9e68b937104cd36e13c33566acd2fe8d38aa19427e71f98a473474f2f13f06f97c20d58cc3f54b8bd0d272f42b695dd7e89a8c22", false},
		{"non-canonical R, reduced", "f7badec5b8abeaf699583992219b7b223f1df3fbbea919844e3f7c554a43dd43", "9bedc267423725d473888631ebf45988bad3db83851ee85c85e241a07d148b41", "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff03be9678ac102edcd92b0210bb34d7428d12ffc5df5f37e359941266a4e35f0f", false},
		{"non-canonical R, as given", "f7badec5b8abeaf699583992219b7b223f1df3fbbea919844e3f7c554a43dd43", "9bedc267423725d473888631ebf45988bad3db83851ee85c85e241a07d148b41", "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffca8c5b64cd208982aa38d4936621a4775aa233aa0505711d8fdcfdaa943d4908", false},
		{"non-canonical A, reduced", "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "e96b7021eb39c1a163b6da4e3093dcd3f21387da4cc4572be588fafae23c155b", "a9d55260f765261eb9b84e106f665e00b867287a761990d7135963ee0a7d59dca5bb704786be79fc476f91d3f3f89b03984d8068dcf1bb7dfc6637b45450ac04", false},
		{"non-canonical A, as given", "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "39a591f5321bbe07fd5a23dc2f39d025d74526615746727ceefd6e82ae65c06f", "a9d55260f765261eb9b84e106f665e00b867287a761990d7135963ee0a7d59dca5bb704786be79fc476f91d3f3f89b03984d8068dcf1bb7dfc6637b45450ac04", false},
	} {
		publicKey, signature := walletParityUnhex(t, c.publicKey), walletParityUnhex(t, c.signature)
		message := string(walletParityUnhex(t, c.message))
		if verified := checkSolanaParity(t, publicKey, message, signature); verified != c.verifies {
			t.Errorf("%s: solana gives %t", c.name, verified)
		}
		// an ed25519 signature's last byte has no marker, so the two S above
		// the order still reach ed25519
		if verified := checkBittensorParity(t, subkey.SS58Encode(publicKey, 42), message, signature); verified != c.verifies {
			t.Errorf("%s: bittensor gives %t", c.name, verified)
		}
	}

	// go-schnorrkel's vector from sr25519-crust, which curve25519-voi also pins
	publicKey := walletParityUnhex(t, "46ebddef8cd9bb167dc30878d7113b7e168e6f0646beffd77d69d39bad76b47a")
	signature := walletParityUnhex(t, "4e172314444b8f820bb54c22e95076f220ed25373e5c178234aa6c211d29271244b947e3ff3418ff6b45fd1df1140c8cbff69fc58ee6dc96df70936a2bb74b82")
	if !checkBittensorParity(t, subkey.SS58Encode(publicKey, 42), "this is a message", signature) {
		t.Error("the published sr25519 signature does not verify")
	}
	if checkBittensorParity(t, subkey.SS58Encode(publicKey, 42), "wrong message", signature) {
		t.Error("the published sr25519 signature verifies over another message")
	}
}

// Solana sign-in over random keys and messages, whole and changed, and keys
// and signatures of other sizes.
func TestSolanaSignatureParityRandom(t *testing.T) {
	rng := newWalletParityRand(t)
	for _, message := range walletParityMessages(rng) {
		for _, scheme := range []string{"voi ed25519", "crypto/ed25519"} {
			publicKey, sign := walletParityAccount(t, rng, scheme)
			signature := sign([]byte(message))
			if !checkSolanaParity(t, publicKey, message, signature) {
				t.Fatalf("%s: a signature over %q does not verify", scheme, message)
			}
			checkSolanaParity(t, publicKey, message+" ", signature)
			for range 10 {
				changed := slices.Clone(signature)
				changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
				if checkSolanaParity(t, publicKey, message, changed) {
					t.Errorf("%s: a changed signature verifies", scheme)
				}
				changedKey := slices.Clone(publicKey)
				changedKey[rng.IntN(len(changedKey))] ^= 1 << rng.IntN(8)
				checkSolanaParity(t, changedKey, message, signature)
			}
			for _, size := range []int{0, 1, 63, 65, 128} {
				checkSolanaParity(t, publicKey, message, append(slices.Clone(signature), signature...)[:size])
			}
			for _, size := range []int{1, 31, 33} {
				checkSolanaParity(t, append(slices.Clone(publicKey), 1)[:size], message, signature)
			}
		}
	}
	for _, encoded := range []string{"", "!", "===="} {
		if valid, err := VerifySolanaSignature(fmt.Sprintf("%s0", strings.Repeat("1", 31)), "m", encoded); valid || err == nil {
			t.Errorf("signature %q: %t, %v", encoded, valid, err)
		}
	}
}
