package mcp

// The seal of state threaded through the caller, compared with AES-256-GCM
// composed here from crypto/sha256, crypto/aes and crypto/cipher (owner rule,
// 2026-12-18: every crypto implementation has a full parity test with a vetted
// one). Every secret is made here.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newSealParityRand(t testing.TB) *rand.Rand {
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

func sealParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

// AES-256-GCM under SHA-256 of the label and the proxy secret.
func sealParityAead(t testing.TB, secret string) cipher.AEAD {
	t.Helper()
	key := sha256.Sum256([]byte("urnetwork-mcp-seal-v2" + secret))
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

// The blob of envelope, bound to label and binding.
func sealParitySeal(t testing.TB, secret string, nonce []byte, label string, binding string, envelope string) string {
	t.Helper()
	ciphertext := sealParityAead(t, secret).Seal(nil, nonce, []byte(envelope), []byte("2\x00"+label+"\x00"+binding))
	return base64.RawURLEncoding.EncodeToString(slices.Concat(nonce, ciphertext))
}

// The envelope of blob when the reference opens it. A blob has one spelling:
// the encoding of its own bytes.
func sealParityOpen(t testing.TB, secret string, label string, binding string, blob string) (envelope string, ok bool) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(blob)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != blob || len(raw) < 12 || binding == "" {
		return "", false
	}
	plain, err := sealParityAead(t, secret).Open(nil, raw[:12], raw[12:], []byte("2\x00"+label+"\x00"+binding))
	return string(plain), err == nil
}

// Compares unseal with the reference for a blob whose envelope is in date and
// well formed, so it opens exactly when its encryption does.
func checkSealParity(t testing.TB, secret string, label string, binding string, blob string) bool {
	t.Helper()
	var value any
	err := unseal(label, binding, blob, &value)
	envelope, ok := sealParityOpen(t, secret, label, binding, blob)
	if (err == nil) != ok {
		t.Errorf("unseal(%q, %q, %q) = %v; the reference opens it: %t (%s)", label, binding, blob, err, ok, envelope)
	}
	return ok
}

// States of many sizes, sealed by each side and opened by the other, then
// changed: each byte and each cut of a blob, its base64's spellings, the label,
// the binding and the secret.
func TestSealParity(t *testing.T) {
	rng := newSealParityRand(t)
	for _, secret := range []string{"k", " spaced ", strings.Repeat("long", 50), fmt.Sprintf("%x", sealParityBytes(rng, 32))} {
		setSealSecretsForTest(t, "secrets:\n  - "+strconv.Quote(secret)+"\n  - another-secret\n")
		for _, size := range []int{0, 1, 5, 16, 100, 5000} {
			state := map[string]any{"cookie": base64.StdEncoding.EncodeToString(sealParityBytes(rng, size)), "n": float64(size)}
			label := []string{sealLabelCookies, sealLabelContinuation, sealLabelProxy}[rng.IntN(3)]
			binding := fmt.Sprintf("network:%x\x00client", sealParityBytes(rng, 4))
			before := time.Now().Add(time.Hour).Unix()
			blob, err := seal(label, binding, state, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			after := time.Now().Add(time.Hour).Unix()

			envelope, ok := sealParityOpen(t, secret, label, binding, blob)
			if !ok {
				t.Fatalf("the reference does not open what was sealed over %d bytes", size)
			}
			var fields struct {
				Version   int            `json:"v"`
				Label     string         `json:"l"`
				ExpiresAt int64          `json:"e"`
				Payload   map[string]any `json:"p"`
			}
			if err := json.Unmarshal([]byte(envelope), &fields); err != nil {
				t.Fatal(err)
			}
			if fields.Version != 2 || fields.Label != label || fields.ExpiresAt < before || after < fields.ExpiresAt || !reflect.DeepEqual(fields.Payload, state) {
				t.Errorf("the sealed envelope is %s", envelope)
			}
			raw, err := base64.RawURLEncoding.DecodeString(blob)
			if err != nil {
				t.Fatal(err)
			}
			if again := sealParitySeal(t, secret, raw[:12], label, binding, envelope); again != blob {
				t.Errorf("sealed %q, the reference seals %q", blob, again)
			}

			payload, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			envelope = fmt.Sprintf(`{"v":2,"l":%q,"e":%d,"p":%s}`, label, after, payload)
			sealedByReference := sealParitySeal(t, secret, sealParityBytes(rng, 12), label, binding, envelope)
			var opened map[string]any
			if err := unseal(label, binding, sealedByReference, &opened); err != nil || !reflect.DeepEqual(opened, state) {
				t.Errorf("a blob the reference sealed over %d bytes opens as %v, %v", size, opened, err)
			}

			for _, other := range []struct {
				secret  string
				label   string
				binding string
			}{
				{secret: secret + "x", label: label, binding: binding},
				// only the first secret seals and opens
				{secret: "another-secret", label: label, binding: binding},
				{secret: secret, label: "other", binding: binding},
				{secret: secret, label: label, binding: binding + "x"},
				{secret: secret, label: label + "\x00network", binding: binding},
			} {
				otherBlob := sealParitySeal(t, other.secret, raw[:12], other.label, other.binding, envelope)
				if checkSealParity(t, secret, label, binding, otherBlob) {
					t.Errorf("a blob sealed for %+v opens", other)
				}
			}
			if checkSealParity(t, secret, label, "", blob) {
				t.Error("a blob opens with no binding")
			}
			if 100 < size {
				continue
			}
			for i := range raw {
				changed := slices.Clone(raw)
				changed[i] ^= 1 << rng.IntN(8)
				for _, changedRaw := range [][]byte{changed, raw[:i], append(slices.Clone(raw), raw[:i+1]...)} {
					if checkSealParity(t, secret, label, binding, base64.RawURLEncoding.EncodeToString(changedRaw)) {
						t.Errorf("a changed blob of %d bytes opens", size)
					}
				}
			}
			// other spellings of the same bytes: padded, the standard alphabet,
			// line breaks, and every last character
			for _, changed := range []string{"", blob + "=", blob + "==", blob + "\n", "\r" + blob, blob[:7] + "\r\n" + blob[7:], " " + blob, blob + "A", base64.RawStdEncoding.EncodeToString(raw)} {
				checkSealParity(t, secret, label, binding, changed)
			}
			for _, last := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
				changed := blob[:len(blob)-1] + string(last)
				if checkSealParity(t, secret, label, binding, changed) != (changed == blob) {
					t.Errorf("the spelling %q of %q opens", changed, blob)
				}
			}
		}
	}
}

// Envelopes the reference seals correctly that unseal must still refuse: the
// version, the label, the expiry and the json are checked after the opening.
func TestSealParityEnvelopes(t *testing.T) {
	rng := newSealParityRand(t)
	const secret = "synthetic-envelope-secret"
	setSealSecretsForTest(t, "secrets:\n  - "+secret+"\n")
	now := time.Now().Unix()
	for _, c := range []struct {
		envelope string
		opens    bool
		expired  bool
	}{
		{envelope: fmt.Sprintf(`{"v":2,"l":"cookies","e":%d,"p":{"a":1}}`, now+60), opens: true},
		{envelope: fmt.Sprintf(`{"v":2,"l":"cookies","e":%d,"p":{"a":1}}`, now-2), expired: true},
		{envelope: `{"v":2,"l":"cookies","e":0,"p":{"a":1}}`, expired: true},
		{envelope: `{"v":2,"l":"cookies","p":{"a":1}}`, expired: true},
		{envelope: fmt.Sprintf(`{"v":1,"l":"cookies","e":%d,"p":{"a":1}}`, now+60)},
		{envelope: fmt.Sprintf(`{"v":3,"l":"cookies","e":%d,"p":{"a":1}}`, now+60)},
		{envelope: fmt.Sprintf(`{"v":2,"l":"continuation","e":%d,"p":{"a":1}}`, now+60)},
		{envelope: fmt.Sprintf(`{"v":2,"l":"cookies","e":%d}`, now+60)},
		{envelope: fmt.Sprintf(`{"v":2,"l":"cookies","e":%d,"p":[]}`, now+60)},
		{envelope: ""},
		{envelope: "{"},
		{envelope: "not json"},
	} {
		blob := sealParitySeal(t, secret, sealParityBytes(rng, 12), "cookies", "synthetic-binding", c.envelope)
		opened := map[string]int{}
		err := unseal("cookies", "synthetic-binding", blob, &opened)
		if (err == nil) != c.opens || errors.Is(err, errSealExpired) != c.expired || (c.opens && opened["a"] != 1) {
			t.Errorf("the envelope %s opens as %v, %v", c.envelope, opened, err)
		}
	}
}
