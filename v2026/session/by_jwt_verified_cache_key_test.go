package session

// The verified claims cache's key (by_jwt_verified_cache.go
// newByJwtVerifiedCacheKey): SHA-256 of the whole token, hashed from a chunk
// on the stack instead of a heap copy of the token. The key binds every byte
// of the token, as before: it is crypto/sha256's digest of the token, and two
// tokens that differ in one byte never share an entry.

import (
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// The base64url alphabet a compact token is written in.
const byJwtKeyTestAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// A synthetic compact token of about 1 KiB, the size of a client token: a
// header, claims and a signature in the base64url alphabet. It is never
// verified; the cache keys any string.
func byJwtKeyTestToken(random *rand.Rand) string {
	part := func(length int) string {
		var b strings.Builder
		for range length {
			b.WriteByte(byJwtKeyTestAlphabet[random.IntN(len(byJwtKeyTestAlphabet))])
		}
		return b.String()
	}
	return part(36) + "." + part(900) + "." + part(86)
}

// A cache on clock's time and claims for it that expire after the test.
func newByJwtKeyTestCache(t *testing.T) (*byJwtVerifiedCache, *byJwtTestClock) {
	t.Helper()
	clock := newByJwtTestClock()
	settings := defaultByJwtKeyringSettings()
	settings.now = clock.now
	cache := newByJwtVerifiedCache(settings)
	if cache == nil {
		t.Fatal("the default settings remember nothing")
	}
	return cache, clock
}

func newByJwtKeyTestClaims(clock *byJwtTestClock) *ByJwt {
	claims := newByJwtTestClaims()
	claims.ExpiresAt = gojwt.NewNumericDate(clock.time.Add(5 * time.Minute))
	return claims
}

// A key is hashed without copying the token to the heap: a lookup allocates
// nothing for a token of any length. Before, each key copied the whole token,
// about 1 KiB for every authenticated request.
func TestByJwtVerifiedCacheKeyDoesNotCopyTheToken(t *testing.T) {
	// a fixed seed: the test's tokens are data, not a secret
	random := rand.New(rand.NewPCG(1, 2))
	token := byJwtKeyTestToken(random)
	var key byJwtVerifiedCacheKey
	if allocations := testing.AllocsPerRun(100, func() {
		key = newByJwtVerifiedCacheKey(token)
	}); allocations != 0 {
		t.Fatalf("a key of a %d byte token allocated %v times, want 0", len(token), allocations)
	}
	if key != sha256.Sum256([]byte(token)) {
		t.Fatal("the key is not the token's SHA-256")
	}

	cache, clock := newByJwtKeyTestCache(t)
	cache.store(token, newByJwtKeyTestClaims(clock), 0)
	other := byJwtKeyTestToken(random)
	if allocations := testing.AllocsPerRun(100, func() {
		if cache.lookup(token, 0) == nil || cache.lookup(other, 0) != nil {
			t.Fatal("the lookups answered wrong")
		}
	}); allocations != 0 {
		t.Fatalf("a hit and a miss allocated %v times, want 0", allocations)
	}
}

// The key is crypto/sha256's digest of the token: over the published vectors,
// every length to three chunks and one byte past them (each length where the
// copy ends a chunk or a block), and random tokens of random lengths.
func TestByJwtVerifiedCacheKeyIsTheTokensSha256(t *testing.T) {
	for _, c := range []struct {
		input  string
		digest string
	}{
		// FIPS 180-2 appendix B
		{input: "", digest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{input: "abc", digest: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
		{input: "abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq", digest: "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1"},
		{input: strings.Repeat("a", 1_000_000), digest: "cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0"},
	} {
		key := newByJwtVerifiedCacheKey(c.input)
		if hex.EncodeToString(key[:]) != c.digest {
			t.Errorf("the key of a %d byte vector is %x, want %s", len(c.input), key, c.digest)
		}
	}

	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	// seeded from the logged value, so a failure can be replayed
	random := rand.New(rand.NewPCG(seed, seed))
	input := make([]byte, 3*byJwtVerifiedCacheKeyChunkSize+1)
	for i := range input {
		input[i] = byte(random.UintN(256))
	}
	for length := range len(input) + 1 {
		if newByJwtVerifiedCacheKey(string(input[:length])) != sha256.Sum256(input[:length]) {
			t.Fatalf("the key of %d bytes is not their SHA-256", length)
		}
	}
	for range 200 {
		token := make([]byte, random.IntN(8*1024))
		for i := range token {
			token[i] = byte(random.UintN(256))
		}
		if newByJwtVerifiedCacheKey(string(token)) != sha256.Sum256(token) {
			t.Fatalf("the key of a random %d byte token is not its SHA-256", len(token))
		}
	}
}

// Two tokens that differ in one byte never share an entry: for every byte of
// a remembered token, the token with that byte replaced has another key and
// misses, and once it is remembered too, each token answers its own claims.
// So do the token one byte shorter and one byte longer.
func TestByJwtVerifiedCacheTokensDifferingInOneByteNeverShareAnEntry(t *testing.T) {
	// a fixed seed: the same token, and every byte of it varied, on every run
	random := rand.New(rand.NewPCG(3, 4))
	token := byJwtKeyTestToken(random)
	variants := []string{token[:len(token)-1], token + "A", "A" + token}
	for i := range len(token) {
		for _, replacement := range []byte{
			// the next character of the alphabet, as a tampered token would
			// have it, and a byte no token has
			byJwtKeyTestAlphabet[(strings.IndexByte(byJwtKeyTestAlphabet+".", token[i])+1)%len(byJwtKeyTestAlphabet)],
			token[i] ^ 0x80,
		} {
			if replacement == token[i] {
				continue
			}
			variant := []byte(token)
			variant[i] = replacement
			variants = append(variants, string(variant))
		}
	}

	key := newByJwtVerifiedCacheKey(token)
	for _, variant := range variants {
		cache, clock := newByJwtKeyTestCache(t)
		claims := newByJwtKeyTestClaims(clock)
		cache.store(token, claims, 0)
		if newByJwtVerifiedCacheKey(variant) == key {
			t.Fatalf("a token differing by one byte has the same key: %q", variant)
		}
		if cache.lookup(variant, 0) != nil || cache.peek(variant, 0) != nil {
			t.Fatalf("a token differing by one byte was answered from the remembered one: %q", variant)
		}
		variantClaims := newByJwtKeyTestClaims(clock)
		cache.store(variant, variantClaims, 0)
		if cache.entryCount() != 2 {
			t.Fatalf("the two tokens are %d entries, want 2", cache.entryCount())
		}
		if answer := cache.lookup(token, 0); answer == nil || answer.NetworkId != claims.NetworkId {
			t.Fatalf("the remembered token answers %+v after a token differing by one byte was remembered", answer)
		}
		if answer := cache.lookup(variant, 0); answer == nil || answer.NetworkId != variantClaims.NetworkId {
			t.Fatalf("a token differing by one byte answers %+v, want its own claims", answer)
		}
	}
}

// A lookup's key of a client token, hit or miss.
func BenchmarkByJwtVerifiedCacheKey(b *testing.B) {
	// a fixed seed: the same token for every run of the benchmark
	token := byJwtKeyTestToken(rand.New(rand.NewPCG(5, 6)))
	b.ReportAllocs()
	b.SetBytes(int64(len(token)))
	for b.Loop() {
		newByJwtVerifiedCacheKey(token)
	}
}
