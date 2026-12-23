package router

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A synthetic server pepper, never a vault's.
var idempotencyTestPepper = []byte("synthetic-idempotency-test-pepper-0001")

// The answers a repeat gets as recorded, and the ones that give the key back so
// a repeat runs again.
func TestIdempotencyAnswerFinal(t *testing.T) {
	for _, c := range []struct {
		status int
		final  bool
	}{
		{status: 100, final: false},
		{status: 200, final: true},
		{status: 201, final: true},
		{status: 303, final: true},
		{status: 400, final: true},
		{status: 401, final: false},
		{status: 402, final: false},
		{status: 403, final: false},
		{status: 404, final: true},
		{status: 408, final: false},
		{status: 409, final: false},
		{status: 412, final: false},
		{status: 413, final: true},
		{status: 422, final: true},
		{status: 425, final: false},
		{status: 429, final: false},
		{status: 500, final: false},
		{status: 502, final: false},
		{status: 503, final: false},
	} {
		if final := idempotencyAnswerFinal(c.status); final != c.final {
			t.Errorf("status %d final=%t, want %t", c.status, final, c.final)
		}
	}
}

// An answer is sealed with the secrets of its key: it round-trips with the
// key, another key opens nothing, and two keys or two callers of one key never
// share a record.
func TestIdempotencyAnswerSealedWithItsKey(t *testing.T) {
	answer := &idempotencyAnswer{
		status:   http.StatusOK,
		header:   http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
		body:     []byte(`{"by_client_jwt":"synthetic.token.value"}`),
		retained: true,
	}
	var fingerprint [32]byte
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "network:synthetic", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	recordKey := secrets.recordKey(fingerprint, false)
	data := idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint)
	sealed := secrets.seal(encodeIdempotencyAnswer(answer), data)
	if bytes.Contains(sealed, answer.body) || bytes.Contains(sealed, []byte("synthetic.token.value")) {
		t.Fatal("the sealed answer holds its body in the clear")
	}
	plaintext, err := secrets.open(sealed, data)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := decodeIdempotencyAnswer(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if opened.status != answer.status || !opened.retained || !bytes.Equal(opened.body, answer.body) ||
		opened.header.Get("Content-Type") != "application/json" || opened.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("the answer did not round-trip: %+v", opened)
	}
	other := newIdempotencyKeySecrets(idempotencyTestPepper, "network:synthetic", http.MethodPost, "POST ^/test$", "synthetic-key-0000000002")
	if _, err := other.open(sealed, data); err == nil {
		t.Fatal("another key opened the answer")
	}
	if other.recordKey(fingerprint, false) == recordKey {
		t.Fatal("two keys share a record")
	}
	otherScope := newIdempotencyKeySecrets(idempotencyTestPepper, "network:synthetic-other", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	if otherScope.recordKey(fingerprint, false) == recordKey {
		t.Fatal("two callers share a record for one key")
	}
}

// A record read from the store opens only with its client's key: the store
// holds the record key and the fingerprint (the associated data), so the
// seal's secret must come from the key itself, which the store never holds.
func TestIdempotencyRecordOpensOnlyWithTheClientKey(t *testing.T) {
	var fingerprint [32]byte
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "network:synthetic", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	recordKey := secrets.recordKey(fingerprint, false)
	data := idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint)
	sealed := secrets.seal([]byte(`{"by_client_jwt":"synthetic.token.value"}`), data)
	guess := newIdempotencyKeySecrets(idempotencyTestPepper, "network:synthetic", http.MethodPost, "POST ^/test$", "synthetic-key-0000000002")
	// what a copy of the store holds beside the sealed answer
	if _, err := guess.open(sealed, data); err == nil {
		t.Fatal("a record opened without its client's key")
	}
}

// The server pepper is part of every secret of a key: under another pepper the
// same caller and key name another record, fingerprint a request otherwise,
// open nothing and give a provider another key. So a copy of the store and a
// client's key do not find or open the client's record without the vault.
func TestIdempotencyRecordNeedsTheServerPepper(t *testing.T) {
	var fingerprint [32]byte
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	unpeppered := newIdempotencyKeySecrets(nil, "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	otherPepper := newIdempotencyKeySecrets([]byte("synthetic-idempotency-test-pepper-0002"), "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	recordKey := secrets.recordKey(fingerprint, false)
	data := idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint)
	sealed := secrets.seal([]byte(`{"secret":"synthetic"}`), data)
	request := httptest.NewRequest(http.MethodPost, "/test", nil)
	for name, guess := range map[string]*idempotencyKeySecrets{"no pepper": unpeppered, "another pepper": otherPepper} {
		if guess.recordKey(fingerprint, false) == recordKey {
			t.Errorf("%s: the same record key", name)
		}
		if guess.fingerprint(request, "POST ^/test$", nil, []byte("{}")) == secrets.fingerprint(request, "POST ^/test$", nil, []byte("{}")) {
			t.Errorf("%s: the same fingerprint", name)
		}
		if _, err := guess.open(sealed, data); err == nil {
			t.Errorf("%s: opened the answer", name)
		}
		if guess.providerKey(recordKey) == secrets.providerKey(recordKey) {
			t.Errorf("%s: the same provider key", name)
		}
	}
}

// Each use of a key's secret has its own subkey: the record key, the
// fingerprint's key and the seal's key differ, and none is the secret another
// one is derived from.
func TestIdempotencySubkeysAreSplit(t *testing.T) {
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	subkeys := map[string][32]byte{
		"record key secret":   secrets.recordKeySecret,
		"fingerprint key":     secrets.fingerprintKey,
		"seal key":            secrets.sealKey,
		"provider key secret": secrets.providerKeySecret,
	}
	seen := map[[32]byte]string{}
	for name, subkey := range subkeys {
		if other, ok := seen[subkey]; ok {
			t.Fatalf("the %s is the %s", name, other)
		}
		seen[subkey] = name
	}
}

// A sealed answer opens only in its own record, in the answered state, for
// the request its fingerprint names: the associated data covers the record's
// key, version, state and fingerprint.
func TestIdempotencyAnswerOpensOnlyWithItsFingerprintAndState(t *testing.T) {
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	var fingerprint, otherFingerprint [32]byte
	otherFingerprint[0] = 1
	recordKey := secrets.recordKey(fingerprint, false)
	otherRecordKey := secrets.recordKey(otherFingerprint, true)
	sealed := secrets.seal([]byte(`{"secret":"synthetic"}`), idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint))
	if _, err := secrets.open(sealed, idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint)); err != nil {
		t.Fatalf("the answer did not open in its own record: %v", err)
	}
	for name, data := range map[string][]byte{
		"another fingerprint": idempotencySealData(recordKey, idempotencyRecordAnswered, otherFingerprint),
		"another state":       idempotencySealData(recordKey, idempotencyRecordClaimed, fingerprint),
		"another record":      idempotencySealData(otherRecordKey, idempotencyRecordAnswered, fingerprint),
	} {
		if _, err := secrets.open(sealed, data); err == nil {
			t.Errorf("the answer opened with %s", name)
		}
	}
}

// A route that folds the fingerprint into the record key names one record per
// request: two bodies under one key are two records, the same body is one.
func TestIdempotencyFingerprintInRecordKeyNamesARecordPerRequest(t *testing.T) {
	secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "route", http.MethodPost, "POST ^/test$", "synthetic-key-0000000001")
	request := httptest.NewRequest(http.MethodPost, "/test", nil)
	first := secrets.fingerprint(request, "POST ^/test$", nil, []byte(`{"password":"synthetic-a"}`))
	again := secrets.fingerprint(request, "POST ^/test$", nil, []byte(`{"password":"synthetic-a"}`))
	other := secrets.fingerprint(request, "POST ^/test$", nil, []byte(`{"password":"synthetic-b"}`))
	if secrets.recordKey(first, true) != secrets.recordKey(again, true) || secrets.recordKey(first, true) == secrets.recordKey(other, true) {
		t.Fatal("a folded record key does not name one record per request")
	}
	if secrets.recordKey(first, false) != secrets.recordKey(other, false) {
		t.Fatal("an unfolded record key depends on the request")
	}
}

// The key arrives in either header, optionally quoted; two different values,
// a short key and a key with a space are refused.
func TestIdempotencyKeyOf(t *testing.T) {
	settings := DefaultIdempotencySettings()
	request := func(headers map[string][]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/test", strings.NewReader("{}"))
		for name, values := range headers {
			for _, value := range values {
				r.Header.Add(name, value)
			}
		}
		return r
	}
	for _, c := range []struct {
		headers map[string][]string
		key     string
		present bool
		valid   bool
	}{
		{headers: map[string][]string{}, present: false},
		{headers: map[string][]string{IdempotencyKeyHeader: {"synthetic-key-0000000001"}}, key: "synthetic-key-0000000001", present: true, valid: true},
		{headers: map[string][]string{IdempotencyKeyHeader: {`"synthetic-key-0000000001"`}}, key: "synthetic-key-0000000001", present: true, valid: true},
		{headers: map[string][]string{UrIdempotencyKeyHeader: {"synthetic-key-0000000001"}}, key: "synthetic-key-0000000001", present: true, valid: true},
		{headers: map[string][]string{IdempotencyKeyHeader: {"synthetic-key-0000000001"}, UrIdempotencyKeyHeader: {"synthetic-key-0000000001"}}, key: "synthetic-key-0000000001", present: true, valid: true},
		{headers: map[string][]string{IdempotencyKeyHeader: {"synthetic-key-0000000001"}, UrIdempotencyKeyHeader: {"synthetic-key-0000000002"}}, present: true, valid: false},
		{headers: map[string][]string{IdempotencyKeyHeader: {"short"}}, present: true, valid: false},
		{headers: map[string][]string{IdempotencyKeyHeader: {"synthetic key 00000001"}}, present: true, valid: false},
		{headers: map[string][]string{IdempotencyKeyHeader: {strings.Repeat("k", 256)}}, present: true, valid: false},
	} {
		key, present, err := idempotencyKeyOf(request(c.headers), settings)
		if present != c.present || (err == nil) != (c.valid || !c.present) || (c.valid && key != c.key) {
			t.Errorf("headers %v: key=%q present=%t err=%v", c.headers, key, present, err)
		}
	}
}

// The provider key is a UUID, the same for a record, and another for another
// record.
func TestIdempotencyProviderKeyIsAUuidPerKey(t *testing.T) {
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	var fingerprint [32]byte
	providerKey := func(key string) string {
		secrets := newIdempotencyKeySecrets(idempotencyTestPepper, "route", http.MethodPost, "POST ^/test$", key)
		return secrets.providerKey(secrets.recordKey(fingerprint, false))
	}
	first := providerKey("synthetic-key-0000000001")
	again := providerKey("synthetic-key-0000000001")
	other := providerKey("synthetic-key-0000000002")
	if !uuid.MatchString(first) || first != again || first == other {
		t.Fatalf("provider keys %q %q %q", first, again, other)
	}
}

// Neither key header ever reaches a log: the logged-header allowlist drops
// both, whatever else a request carries.
func TestIdempotencyKeyHeadersAreNeverLogged(t *testing.T) {
	header := http.Header{}
	header.Set(IdempotencyKeyHeader, "synthetic-key-0000000001")
	header.Set(UrIdempotencyKeyHeader, "synthetic-key-0000000001")
	header.Set("X-Idempotency-Key", "synthetic-key-0000000001")
	header.Set("Content-Type", "application/json")
	safe := server.SafeHttpHeadersForLog(header)
	for name, values := range safe {
		for _, value := range values {
			if strings.Contains(value, "synthetic-key") {
				t.Fatalf("the logged headers keep %s: %q", name, value)
			}
		}
	}
	if _, ok := safe["Content-Type"]; !ok {
		t.Fatal("the allowlist dropped the content type: the test no longer reads the allowlist")
	}
}
