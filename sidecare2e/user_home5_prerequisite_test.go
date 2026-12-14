//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
)

// HOME-5's app must set and display this device's local cap. A phone backed by
// a different holder also needs the cache cap. Detect the public surface
// without starting a fixture or treating the hosted controls as this journey.
func TestE2eUserHome5(t *testing.T) {
	variant := os.Getenv("SIDECAR_E2E_VARIANT")
	required := []string{"SetCap", "Status"}
	switch variant {
	case "":
		variant = "store and island"
		required = append(required, "SetCacheCap")
	case "store":
		required = append(required, "SetCacheCap")
	case "island":
	default:
		t.Fatalf("HOME-5 has no %q variant", variant)
	}

	storage, ok := reflect.TypeFor[*sdk.Sidecar]().MethodByName("Storage")
	if !ok {
		t.Skipf("HOME-5 %s needs Sidecar.Storage() with %s", variant, strings.Join(required, ", "))
	}
	if storage.Type.NumIn() != 1 || storage.Type.NumOut() != 1 {
		t.Fatalf("HOME-5 %s found an unexpected Sidecar.Storage signature %s", variant, storage.Type)
	}
	var missing []string
	for _, method := range required {
		if _, ok := storage.Type.Out(0).MethodByName(method); !ok {
			missing = append(missing, method)
		}
	}
	if len(missing) != 0 {
		t.Skipf("HOME-5 %s needs Storage methods %s", variant, strings.Join(missing, ", "))
	}
	t.Fatalf("HOME-5 %s now exposes the app storage methods. Test the authoritative store's cap, status and acknowledged writes before qualifying it.", variant)
}
