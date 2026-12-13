package router

import (
	"bytes"
	"testing"

	"github.com/urnetwork/server/v2026"
)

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
