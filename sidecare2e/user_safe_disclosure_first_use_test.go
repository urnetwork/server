//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SAFE-2 requires a public connector entry point as well as the signed notice surfaces.
package sidecare2e

import (
	"reflect"
	"testing"

	"github.com/urnetwork/sdk"
)

// Records the missing first-use capability without opening a connector or starting a Sidecar.
func TestE2eUserSafe2(t *testing.T) {
	connectionsType := reflect.TypeOf((*sdk.Sidecar).Connections).Out(0)
	if _, available := connectionsType.MethodByName("Connect"); !available {
		t.Skip("SAFE-2 requires the public Connections.Connect entry point and signed first-use disclosures in the phone and desktop apps, ur.io and the terminal")
	}
	t.Fatal("SAFE-2 detected the public Connections.Connect entry point. Add the complete signed first-use disclosure journey across app settings, connector sign-in, ur.io and the terminal before qualifying this selector")
}
