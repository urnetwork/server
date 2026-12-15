//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// App SDK prerequisites for the ENC-5 fake-clouds journey.

package sidecare2e

import (
	"reflect"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
)

// The cloud wizard and the store-indexer control are both required.
func TestE2eUserEnc5CloudSetupReadiness(t *testing.T) {
	sidecarType := reflect.TypeFor[*sdk.Sidecar]()
	var missingMethods []string
	if _, ok := sidecarType.MethodByName("CloudSetup"); !ok {
		missingMethods = append(missingMethods, "Sidecar.CloudSetup()")
	}
	hasStoreIndexer := false
	if storage, ok := sidecarType.MethodByName("Storage"); ok && storage.Type.NumOut() == 1 {
		_, hasStoreIndexer = storage.Type.Out(0).MethodByName("SetStoreIndexer")
	}
	if !hasStoreIndexer {
		missingMethods = append(missingMethods, "Sidecar.Storage().SetStoreIndexer()")
	}
	if len(missingMethods) > 0 {
		t.Skipf("ENC-5 is waiting for %s in the app SDK", strings.Join(missingMethods, " and "))
	}
	t.Fatal("The ENC-5 app SDK entry points are available. Implement the fake-clouds journey.")
}
