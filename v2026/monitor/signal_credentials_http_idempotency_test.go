package monitor

import (
	"reflect"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The server pepper of the api's idempotency records is a vault secret of its
// own, idempotency.yml's idempotency_pepper (router/idempotency.go, owner
// decision 2026-12-11), which main must hold before the release that reads it:
// without it every keyed request on a Redis route runs unrecorded and every
// keyed money request is refused 503. Main requires it, and a vault without
// it, or with it blank, is reported.
func TestHttpIdempotencyPepperIsARequiredCredential(t *testing.T) {
	t.Setenv("WARP_ENV", "main")
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	t.Setenv("WARP_CONFIG_HOME", t.TempDir())

	missing := credentialRequirementByKey(t, loadCredentialRequirements("main", false, nil), "http-idempotency")
	if !missing.Required || missing.Present || missing.Resource != "idempotency.yml" {
		t.Fatalf("a vault without idempotency.yml: %+v", missing)
	}

	popBlank := server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: \"\"\n"))
	blank := credentialRequirementByKey(t, loadCredentialRequirements("main", false, nil), "http-idempotency")
	popBlank()
	if !reflect.DeepEqual(blank.MissingFields, []string{"idempotency_pepper"}) {
		t.Fatalf("a blank idempotency_pepper: missing fields %v", blank.MissingFields)
	}

	popComplete := server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-idempotency-pepper\n"))
	complete := credentialRequirementByKey(t, loadCredentialRequirements("main", false, nil), "http-idempotency")
	popComplete()
	if !complete.Present || len(complete.MissingFields) != 0 {
		t.Fatalf("a complete idempotency.yml: %+v", complete)
	}
}
