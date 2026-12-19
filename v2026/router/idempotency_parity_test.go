package router

// The secrets, record keys, fingerprints, provider keys and seals of the
// idempotency records, compared with a composition here from
// golang.org/x/crypto/hkdf, crypto/hmac, crypto/aes and crypto/cipher (owner
// rule, 2026-12-18: every crypto implementation has a full parity test with a
// vetted one). Every pepper and key is made here.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/hkdf"

	"github.com/urnetwork/server/v2026"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newIdempotencyParityRand(t testing.TB) *rand.Rand {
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

func idempotencyParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func idempotencyParityRead(t testing.TB, reader io.Reader) [32]byte {
	t.Helper()
	var out [32]byte
	if _, err := io.ReadFull(reader, out[:]); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each part after its length as a big-endian u64.
func idempotencyParityFields(parts ...string) []byte {
	out := []byte{}
	for _, part := range parts {
		out = binary.BigEndian.AppendUint64(out, uint64(len(part)))
		out = append(out, part...)
	}
	return out
}

func idempotencyParityMac(key [32]byte, data ...[]byte) [32]byte {
	mac := hmac.New(sha256.New, key[:])
	for _, part := range data {
		mac.Write(part)
	}
	return [32]byte(mac.Sum(nil))
}

// The subkey of one use.
func idempotencyParitySubkey(t testing.TB, pepper []byte, scope string, method string, routeId string, key string, label string) [32]byte {
	t.Helper()
	// HKDF's salt is the HMAC key of its extraction
	prk := hmac.New(sha256.New, pepper)
	prk.Write(idempotencyParityFields("urnetwork http idempotency key v2", scope, method, routeId, key))
	return idempotencyParityRead(t, hkdf.Expand(sha256.New, prk.Sum(nil), []byte(label)))
}

func idempotencyParityAead(t testing.TB, key [32]byte) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

func idempotencyParityOpen(t testing.TB, key [32]byte, sealed []byte, data []byte) ([]byte, bool) {
	t.Helper()
	if len(sealed) < 12 {
		return nil, false
	}
	plain, err := idempotencyParityAead(t, key).Open(nil, sealed[:12], sealed[12:], data)
	return plain, err == nil
}

// Every derivation from a pepper, a scope, a method, a route and a key,
// including empty parts, parts whose boundary moves, and a pepper longer than
// a hash block.
func TestIdempotencySecretsParity(t *testing.T) {
	rng := newIdempotencyParityRand(t)
	type named struct {
		scope   string
		method  string
		routeId string
		key     string
	}
	names := []named{
		{},
		{scope: "network:a", method: "POST", routeId: "POST ^/test$", key: "synthetic-key-0000000001"},
		{scope: "network:aP", method: "OST", routeId: "POST ^/test$", key: "synthetic-key-0000000001"},
		{scope: "network:a", method: "POST", routeId: "POST ^/test$s", key: "ynthetic-key-0000000001"},
		{scope: "\x00", method: "\x00\x00", routeId: "\xff", key: strings.Repeat("k", 300)},
	}
	for range 40 {
		names = append(names, named{
			scope:   string(idempotencyParityBytes(rng, rng.IntN(80))),
			method:  string(idempotencyParityBytes(rng, rng.IntN(8))),
			routeId: string(idempotencyParityBytes(rng, rng.IntN(80))),
			key:     string(idempotencyParityBytes(rng, rng.IntN(80))),
		})
	}
	seen := map[[32]byte]string{}
	for _, pepper := range [][]byte{nil, {}, {0}, idempotencyParityBytes(rng, 32), idempotencyParityBytes(rng, 64), idempotencyParityBytes(rng, 65), idempotencyParityBytes(rng, 200)} {
		for _, name := range names {
			secrets := newIdempotencyKeySecrets(pepper, name.scope, name.method, name.routeId, name.key)
			for label, secret := range map[string][32]byte{
				"urnetwork http idempotency record key v2":   secrets.recordKeySecret,
				"urnetwork http idempotency fingerprint v2":  secrets.fingerprintKey,
				"urnetwork http idempotency seal v2":         secrets.sealKey,
				"urnetwork http idempotency provider key v2": secrets.providerKeySecret,
			} {
				if want := idempotencyParitySubkey(t, pepper, name.scope, name.method, name.routeId, name.key, label); secret != want {
					t.Fatalf("the subkey %q of %+v is %x, the reference gives %x", label, name, secret, want)
				}
				// HMAC pads a short key with zeros, so no pepper, an empty one
				// and a zero byte are one
				use := fmt.Sprintf("%x %q %+v", bytes.TrimRight(pepper, "\x00"), label, name)
				if other, ok := seen[secret]; ok && other != use {
					t.Errorf("%s and %s share a subkey", use, other)
				}
				seen[secret] = use
			}

			fingerprint := [32]byte(idempotencyParityBytes(rng, 32))
			if recordKey, want := secrets.recordKey(fingerprint, false), idempotencyParityMac(secrets.recordKeySecret, []byte{0}); recordKey != want {
				t.Errorf("the record key is %x, the reference gives %x", recordKey, want)
			}
			recordKey := secrets.recordKey(fingerprint, true)
			if want := idempotencyParityMac(secrets.recordKeySecret, []byte{1}, fingerprint[:]); recordKey != want {
				t.Errorf("the folded record key is %x, the reference gives %x", recordKey, want)
			}

			// a version 4 UUID of the digest's first sixteen bytes
			digest := idempotencyParityMac(secrets.providerKeySecret, recordKey[:])
			want := uuid.UUID(digest[:16])
			want[6] = want[6]&0x0f | 0x40
			want[8] = want[8]&0x3f | 0x80
			providerKey := secrets.providerKey(recordKey)
			if parsed, err := uuid.Parse(providerKey); err != nil || providerKey != want.String() || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
				t.Errorf("the provider key is %q, the reference gives %q, %v", providerKey, want, err)
			}
		}
	}
}

// The fingerprint over each of a request's parts: several values of a header,
// a header named in another case and one that is absent, an escaped path, and
// bodies of many sizes.
func TestIdempotencyFingerprintParity(t *testing.T) {
	rng := newIdempotencyParityRand(t)
	secrets := newIdempotencyKeySecrets(idempotencyParityBytes(rng, 32), "network:a", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	seen := map[[32]byte]string{}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, target := range []string{"/", "/test", "/test?a=1", "/test?a=2&b", "/a%20b/%2F?q=%41"} {
			for _, headers := range []http.Header{
				{},
				{"X-Test": {""}},
				{"X-Test": {"a"}},
				{"X-Test": {"a", "b"}},
				{"X-Test": {"b", "a"}},
				{"X-Other": {"a"}},
			} {
				for _, body := range [][]byte{nil, []byte("{}"), idempotencyParityBytes(rng, 63), idempotencyParityBytes(rng, 5000)} {
					request := httptest.NewRequest(method, target, nil)
					request.Header = headers
					parsed, err := url.ParseRequestURI(target)
					if err != nil {
						t.Fatal(err)
					}
					names := []string{"x-test", "X-OTHER"}
					fields := []string{"urnetwork http idempotency fingerprint v2", method, "route", parsed.Path, parsed.RawQuery}
					for _, name := range []string{"X-Test", "X-Other"} {
						fields = append(fields, name, strings.Join(headers[name], "\x00"))
					}
					fields = append(fields, string(body))
					fingerprint := secrets.fingerprint(request, "route", names, body)
					if want := idempotencyParityMac(secrets.fingerprintKey, idempotencyParityFields(fields...)); fingerprint != want {
						t.Fatalf("the fingerprint of %q is %x, the reference gives %x", fields, fingerprint, want)
					}
					use := fmt.Sprintf("%q", fields)
					if other, ok := seen[fingerprint]; ok && other != use {
						t.Errorf("%s and %s share a fingerprint", use, other)
					}
					seen[fingerprint] = use
				}
			}
		}
	}
}

// The seal: answers of many sizes sealed by each side and opened by the other,
// then each changed byte and cut, and each other record, state, fingerprint
// and key; and a whole record's bytes.
func TestIdempotencySealParity(t *testing.T) {
	rng := newIdempotencyParityRand(t)
	for _, size := range []int{0, 1, 15, 16, 17, 100, 5000, 70000} {
		secrets := newIdempotencyKeySecrets(idempotencyParityBytes(rng, 32), "network:a", http.MethodPost, "route", string(idempotencyParityBytes(rng, 24)))
		recordKey := [32]byte(idempotencyParityBytes(rng, 32))
		fingerprint := [32]byte(idempotencyParityBytes(rng, 32))
		data := slices.Concat(recordKey[:], []byte{2, 2}, fingerprint[:])
		if sealData := idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint); !bytes.Equal(sealData, data) {
			t.Fatalf("the associated data is %x, want %x", sealData, data)
		}
		check := func(sealed []byte, data []byte) bool {
			t.Helper()
			opened, err := secrets.open(sealed, data)
			want, ok := idempotencyParityOpen(t, secrets.sealKey, sealed, data)
			if (err == nil) != ok || !bytes.Equal(opened, want) {
				t.Errorf("%x opens as %x, %v; the reference gives %x, %t", sealed, opened, err, want, ok)
			}
			return ok
		}
		plain := idempotencyParityBytes(rng, size)
		sealed := secrets.seal(plain, data)
		if opened, ok := idempotencyParityOpen(t, secrets.sealKey, sealed, data); !ok || !bytes.Equal(opened, plain) {
			t.Fatalf("the reference does not open what was sealed over %d bytes", size)
		}
		nonce := idempotencyParityBytes(rng, 12)
		sealedByReference := slices.Concat(nonce, idempotencyParityAead(t, secrets.sealKey).Seal(nil, nonce, plain, data))
		if !check(sealedByReference, data) {
			t.Errorf("what the reference sealed over %d bytes does not open", size)
		}
		for _, otherData := range [][]byte{
			nil,
			idempotencySealData(recordKey, idempotencyRecordClaimed, fingerprint),
			idempotencySealData(fingerprint, idempotencyRecordAnswered, recordKey),
			data[:len(data)-1],
			append(slices.Clone(data), 0),
		} {
			if check(sealed, otherData) {
				t.Errorf("a sealed answer opens with the associated data %x", otherData)
			}
		}

		answer := &idempotencyAnswer{status: 200, header: http.Header{"X-Test": {"a", "b"}, "A": {""}}, body: plain, retained: true}
		record := secrets.answerValue(recordKey, fingerprint, answer)
		// status, retained, the count of header pairs, each pair, the body
		encoded := []byte{0, 200, 1, 0, 3}
		for _, text := range []string{"A", "", "X-Test", "a", "X-Test", "b"} {
			encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(text)))
			encoded = append(encoded, text...)
		}
		encoded = append(encoded, plain...)
		if !bytes.Equal(record[:34], slices.Concat([]byte{2, 2}, fingerprint[:])) {
			t.Errorf("the record begins %x", record[:34])
		}
		if opened, ok := idempotencyParityOpen(t, secrets.sealKey, record[34:], data); !ok || !bytes.Equal(opened, encoded) {
			t.Errorf("the reference opens a record's answer as %x, %t, want %x", opened, ok, encoded)
		}

		if 100 < size {
			continue
		}
		for i := range sealed {
			changed := slices.Clone(sealed)
			changed[i] ^= 1 << rng.IntN(8)
			if check(changed, data) || check(sealed[:i], data) || check(append(slices.Clone(sealed), byte(i)), data) {
				t.Errorf("a changed seal over %d bytes opens", size)
			}
		}
	}
}

// The AES-256-GCM test cases of McGrew and Viega's GCM submission with a
// 96-bit nonce (13 to 16), through the seal's own opening.
func TestIdempotencySealParityPublishedVectors(t *testing.T) {
	unhex := func(s string) []byte {
		raw, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	const key = "feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308"
	const plain = "d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a721c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b391aafd255"
	const ciphertext = "522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662898015ad"
	for _, c := range []struct {
		key        string
		nonce      string
		plain      string
		data       string
		ciphertext string
		tag        string
	}{
		{key: strings.Repeat("00", 32), nonce: strings.Repeat("00", 12), tag: "530f8afbc74536b9a963b4f1c4cb738b"},
		{key: strings.Repeat("00", 32), nonce: strings.Repeat("00", 12), plain: strings.Repeat("00", 16), ciphertext: "cea7403d4d606b6e074ec5d3baf39d18", tag: "d0d1c8a799996bf0265b98b5d48ab919"},
		{key: key, nonce: "cafebabefacedbaddecaf888", plain: plain, ciphertext: ciphertext, tag: "b094dac5d93471bdec1a502270e3cc6c"},
		{key: key, nonce: "cafebabefacedbaddecaf888", plain: plain[:120], data: "feedfacedeadbeeffeedfacedeadbeefabaddad2", ciphertext: ciphertext[:120], tag: "76fc6ece0f4e1768cddf8853bb2d551b"},
	} {
		secrets := &idempotencyKeySecrets{sealKey: [32]byte(unhex(c.key))}
		sealed := unhex(c.nonce + c.ciphertext + c.tag)
		if opened, err := secrets.open(sealed, unhex(c.data)); err != nil || !bytes.Equal(opened, unhex(c.plain)) {
			t.Errorf("the published case with tag %s opens as %x, %v", c.tag, opened, err)
		}
	}
}

// The process's pepper is HKDF of the vault's text as written.
func TestIdempotencyPepperParity(t *testing.T) {
	for _, value := range []string{"k", " spaced ", strings.Repeat("long", 50), "synthetic \u00e9 pepper"} {
		pop := server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: "+strconv.Quote(value)+"\n"))
		pepper, err := loadIdempotencyPepper()
		pop()
		want := idempotencyParityRead(t, hkdf.New(sha256.New, []byte(value), nil, []byte("urnetwork http idempotency pepper v2")))
		if err != nil || !bytes.Equal(pepper, want[:]) {
			t.Errorf("the pepper of %q is %x, %v, the reference gives %x", value, pepper, err, want)
		}
	}
}
