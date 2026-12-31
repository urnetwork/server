package nginx

// The session ticket keys fronts share, compared with RFC 5869's HKDF written
// here over crypto/hmac and with golang.org/x/crypto/hkdf (owner rule,
// 2026-12-18: every crypto implementation has a full parity test with a vetted
// one). Every secret is made here. crypto/tls itself seals the tickets.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newTlsTicketParityRand(t testing.TB) *rand.Rand {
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

func tlsTicketParityMac(key []byte, data ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, part := range data {
		mac.Write(part)
	}
	return mac.Sum(nil)
}

// RFC 5869's extract and expand.
func tlsTicketParityHkdf(salt []byte, secret []byte, info []byte, size int) []byte {
	prk := tlsTicketParityMac(salt, secret)
	out := []byte{}
	previous := []byte{}
	for i := byte(1); len(out) < size; i += 1 {
		previous = tlsTicketParityMac(prk, previous, info, []byte{i})
		out = append(out, previous...)
	}
	return out[:size]
}

// The key of the UTC date, whose days count from 1970-01-01.
func tlsTicketParityKey(t testing.TB, secret []byte, day int64) [32]byte {
	t.Helper()
	date := time.Date(1970, time.January, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, int(day)).Format("2006-01-02")
	info := []byte("urnetwork lbalt session ticket key " + date)
	key := tlsTicketParityHkdf(nil, secret, info, 32)
	byLibrary := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, info), byLibrary); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key, byLibrary) {
		t.Fatalf("the references derive %x and %x", key, byLibrary)
	}
	return [32]byte(key)
}

// RFC 5869's SHA-256 test cases, which show that the reference is HKDF.
func TestTlsTicketParityPublishedVectors(t *testing.T) {
	unhex := func(s string) []byte {
		raw, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	sequence := func(from int, to int) []byte {
		out := []byte{}
		for i := from; i <= to; i += 1 {
			out = append(out, byte(i))
		}
		return out
	}
	for _, c := range []struct {
		secret []byte
		salt   []byte
		info   []byte
		okm    string
	}{
		{secret: bytes.Repeat([]byte{0x0b}, 22), salt: sequence(0x00, 0x0c), info: sequence(0xf0, 0xf9), okm: "3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865"},
		{secret: sequence(0x00, 0x4f), salt: sequence(0x60, 0xaf), info: sequence(0xb0, 0xff), okm: "b11e398dc80327a1c8e7f78c596a49344f012eda2d4efad8a050cc4c19afa97c59045a99cac7827271cb41c65e590e09da3275600c2f09b8367793a9aca3db71cc30c58179ec3e87c14c01d5c1f3434f1d87"},
		{secret: bytes.Repeat([]byte{0x0b}, 22), okm: "8da4e775a563c18f715f802a063c5a31b8a11f5c5ee1879ec3454e5f3c738d2d9d201395faa4b61a96c8"},
	} {
		okm := unhex(c.okm)
		if derived := tlsTicketParityHkdf(c.salt, c.secret, c.info, len(okm)); !bytes.Equal(derived, okm) {
			t.Errorf("the reference derives %x, want %x", derived, okm)
		}
	}
}

// Secrets of every size around the least allowed and past a hash block, on
// days across the calendar: leap days, year ends, the epoch and before it.
func TestTlsTicketKeyParity(t *testing.T) {
	rng := newTlsTicketParityRand(t)
	days := []int64{-719162, -1, 0, 1, 58, 59, 11015, 11016, 11017, 20777, 2932896}
	for range 200 {
		days = append(days, rng.Int64N(60000)-10000)
	}
	for _, size := range []int{0, 1, 31, 32, 33, 63, 64, 65, 200} {
		secret := make([]byte, size)
		for i := range secret {
			secret[i] = byte(rng.Uint32())
		}
		for _, day := range days {
			if key, want := tlsTicketKey(secret, day), tlsTicketParityKey(t, secret, day); key != want {
				t.Fatalf("the key of %x on day %d is %x, the reference gives %x", secret, day, key, want)
			}
		}
	}
	for count := range TlsTicketSecretMaxCount + 1 {
		secrets := [][]byte{}
		for i := range count {
			secrets = append(secrets, bytes.Repeat([]byte{byte(i + 1)}, 32))
		}
		day := rng.Int64N(60000)
		want := [][32]byte{}
		for _, secret := range secrets {
			want = append(want, tlsTicketParityKey(t, secret, day), tlsTicketParityKey(t, secret, day-1), tlsTicketParityKey(t, secret, day+1))
		}
		keys := tlsTicketKeysOfDay(secrets, day)
		if len(keys) != len(want) {
			t.Fatalf("%d secrets give %d keys, want %d", count, len(keys), len(want))
		}
		for i := range want {
			if keys[i] != want[i] {
				t.Errorf("key %d of %d secrets is %x, the reference gives %x", i, count, keys[i], want[i])
			}
		}
	}
}

// The day of a time is its UTC date's count from 1970-01-01, in any zone, at
// each side of midnight, and before the epoch.
func TestTlsTicketDayParity(t *testing.T) {
	rng := newTlsTicketParityRand(t)
	check := func(at time.Time) {
		t.Helper()
		year, month, date := at.UTC().Date()
		midnight := time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
		want := int64(math.Round(midnight.Sub(time.Unix(0, 0)).Hours() / 24))
		if day := tlsTicketDay(at); day != want {
			t.Errorf("%s is day %d, the calendar gives %d", at, day, want)
		}
	}
	for range 2000 {
		// within the 292 years a duration spans
		midnight := time.Unix((rng.Int64N(140000)-50000)*86400, 0)
		for _, offset := range []time.Duration{-time.Second, -1, 0, 1, time.Second, 12 * time.Hour, 24*time.Hour - 1} {
			zone := time.FixedZone("test", rng.IntN(28*3600)-14*3600)
			check(midnight.Add(offset).In(zone))
		}
	}
}
