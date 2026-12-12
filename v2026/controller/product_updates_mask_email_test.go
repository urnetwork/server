package controller

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// maskEmail logs an email as the token the services' logs give it under the
// deployment's key: the same token each time the address is logged in a
// rotation, and nothing of the address. Without a key it is the email marker.
// It kept the domain and masked only the local part, and its test checked only
// that the result was not empty (2026-12-09 review).
func TestMaskEmailIsTheLogsToken(t *testing.T) {
	email := "synthetic.person@example.com"
	logIdKey := []byte("synthetic-log-id-key-for-tests-only-0123456789")
	pop := server.Vault.PushSimpleResource("log.yml", []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(logIdKey)+"\n"))
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{Key: logIdKey, RotationPeriod: 7 * 24 * time.Hour})
	before := server.NowUtc()
	masked := maskEmail(email)
	maskedUpper := maskEmail(strings.ToUpper(email))
	after := server.NowUtc()
	pop()
	isToken := func(value string) bool {
		return value == hasher.HashEmail(email, before) || value == hasher.HashEmail(email, after)
	}
	// the address in another case is the same address
	if !isToken(masked) || !isToken(maskedUpper) {
		t.Fatalf("maskEmail = %q and %q, want the logs' token of the address", masked, maskedUpper)
	}

	pop = server.Vault.PushSimpleResource("log.yml", []byte("id_hash_key: \"\"\n"))
	defer pop()
	if unkeyed := maskEmail(email); unkeyed != "[email]" {
		t.Fatalf("maskEmail without a key = %q, want the email marker", unkeyed)
	}
}
