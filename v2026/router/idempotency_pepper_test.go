package router

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Gives the test the pepper state of a process that has not read the pepper
// yet, with the default settings, until the test ends. Its RetryInterval.
func idempotencyTestFreshPepper(t testing.TB) time.Duration {
	settings := DefaultIdempotencyPepperSettings()
	process := idempotencyPepper
	idempotencyPepper = newIdempotencyPepperState(settings, loadIdempotencyPepper)
	t.Cleanup(func() {
		idempotencyPepper = process
	})
	return settings.RetryInterval
}

// The server pepper of the records is a vault secret of its own,
// idempotency.yml's idempotency_pepper (owner 2026-12-11). Rotating
// client.yml's client_ip_hash_pepper, the pepper of client addresses, leaves
// it, and so every record key and provider key derived from it, unchanged.
// Before, the pepper was derived from client_ip_hash_pepper: a rotation of
// the address pepper lost every record, and a repeat in flight ran again
// under new provider keys.
func TestIdempotencyPepperIsItsOwnVaultSecret(t *testing.T) {
	defer server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-idempotency-pepper-0001\n"))()
	popAddress := server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-address-pepper-0001\n"))
	before, err := loadIdempotencyPepper()
	popAddress()
	if err != nil {
		t.Fatalf("no pepper: %v", err)
	}
	defer server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-address-pepper-0002\n"))()
	afterAddressRotation, err := loadIdempotencyPepper()
	if err != nil {
		t.Fatalf("no pepper after the address pepper rotated: %v", err)
	}
	if !bytes.Equal(before, afterAddressRotation) {
		t.Fatal("rotating client_ip_hash_pepper changed the idempotency pepper: every record key and provider key changes with it")
	}

	defer server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-idempotency-pepper-0002\n"))()
	rotated, err := loadIdempotencyPepper()
	if err != nil {
		t.Fatalf("no pepper after it rotated: %v", err)
	}
	if bytes.Equal(before, rotated) {
		t.Fatal("the idempotency pepper did not follow idempotency.yml's idempotency_pepper")
	}
}

// A missing or blank pepper is refused, as before the dedicated secret: the
// records' secrets would then be computable from the key alone, so a keyed
// request runs as when the store is unavailable (idempotencyStoreUnavailable).
func TestIdempotencyPepperMissingOrBlankIsRefused(t *testing.T) {
	// the address pepper is no stand-in for it
	defer server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-address-pepper-0001\n"))()
	for _, idempotencyYml := range []string{
		"idempotency_pepper: \"\"\n",
		"idempotency_pepper: \"   \"\n",
		"other_secret: synthetic-other\n",
	} {
		pop := server.Vault.PushSimpleResource("idempotency.yml", []byte(idempotencyYml))
		pepper, err := loadIdempotencyPepper()
		pop()
		if err == nil || pepper != nil {
			t.Errorf("idempotency.yml %q gave a pepper (%v)", idempotencyYml, err)
		}
	}
}

// While the pepper is missing, the vault is read again once RetryInterval has
// passed since the last read, and not before, however often keyed requests
// ask; the read that finds it is kept for the process, and the vault is not
// read again.
func TestIdempotencyPepperMissingIsReadOncePerRetryInterval(t *testing.T) {
	settings := DefaultIdempotencyPepperSettings()
	reads := 0
	present := false
	state := newIdempotencyPepperState(settings, func() ([]byte, error) {
		reads += 1
		if !present {
			return nil, errors.New("synthetic missing pepper")
		}
		return []byte("synthetic-idempotency-pepper"), nil
	})
	start := time.Now()
	ask := func(at time.Duration, wantReads int, wantPepper bool) {
		t.Helper()
		pepper, err := state.get(start.Add(at))
		if (err == nil) != wantPepper || wantPepper && string(pepper) != "synthetic-idempotency-pepper" {
			t.Fatalf("at %s: pepper %q, %v", at, pepper, err)
		}
		if reads != wantReads {
			t.Fatalf("at %s: %d reads of the vault, want %d", at, reads, wantReads)
		}
	}
	// missing at the first request, and not read again within RetryInterval
	ask(0, 1, false)
	ask(settings.RetryInterval/2, 1, false)
	ask(settings.RetryInterval-time.Nanosecond, 1, false)
	// read again once RetryInterval has passed, still missing
	ask(settings.RetryInterval, 2, false)
	// put in place: found by the next read, not before it
	present = true
	ask(settings.RetryInterval+settings.RetryInterval/2, 2, false)
	ask(2*settings.RetryInterval, 3, true)
	// kept for the process
	ask(2*settings.RetryInterval, 3, true)
	ask(100*settings.RetryInterval, 3, true)
}

// A non-positive RetryInterval reads the missing pepper again for every keyed
// request.
func TestIdempotencyPepperNonPositiveRetryIntervalReadsEveryTime(t *testing.T) {
	settings := DefaultIdempotencyPepperSettings()
	settings.RetryInterval = 0
	reads := 0
	state := newIdempotencyPepperState(settings, func() ([]byte, error) {
		reads += 1
		return nil, errors.New("synthetic missing pepper")
	})
	now := time.Now()
	for range 3 {
		if _, err := state.get(now); err == nil {
			t.Fatal("a missing pepper was found")
		}
	}
	if reads != 3 {
		t.Fatalf("three keyed requests read the vault %d times, want 3", reads)
	}
}
