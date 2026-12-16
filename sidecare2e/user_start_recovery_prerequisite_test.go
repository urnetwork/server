//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Prerequisite for the app-driven recovery journeys.

package sidecare2e

import (
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/urnetwork/sdk"
)

// No fixture starts here. Neither the SDK binding fixture nor the terminal
// recovery companions qualify the absent app journeys.
func TestE2eUserStart5(t *testing.T) {
	reason, err := start5ReadinessHold(os.Getenv("SIDECAR_E2E_VARIANT"),
		reflect.TypeOf((*sdk.Sidecar).GetApprovals).Out(0), reflect.TypeFor[*sdk.Sidecar]())
	if err != nil {
		t.Fatal(err)
	}
	t.Skip(reason)
}

// Check the existing public surfaces without assuming a name or a signature
// for the app's unshipped code-entry action.
func start5ReadinessHold(variant string, approvalsType, appType reflect.Type) (string, error) {
	switch variant {
	case "", "hosted", "island":
	default:
		return "", fmt.Errorf("START-5 does not define this fixture variant")
	}

	create, ok := approvalsType.MethodByName("CreateRecoveryCode")
	if !ok {
		return "START-5 requires the app SDK method Sidecar.GetApprovals().CreateRecoveryCode, which is unavailable", nil
	}
	want := reflect.TypeFor[func(*sdk.SidecarApprovals, sdk.SidecarResultCallback)]()
	if create.Type != want {
		return "", fmt.Errorf("START-5 needs CreateRecoveryCode with signature %s, not %s", want, create.Type)
	}

	if variant == "island" {
		storage, ok := appType.MethodByName("Storage")
		if !ok {
			return "START-5 island recovery requires the app SDK's Storage.Export and Storage.Import", nil
		}
		if storage.Type.NumIn() != 1 || storage.Type.In(0) != appType || storage.Type.NumOut() != 1 {
			return "", fmt.Errorf("START-5 island recovery found an unexpected Sidecar.Storage signature %s", storage.Type)
		}
		storageType := storage.Type.Out(0)
		if storageType.Kind() != reflect.Pointer || storageType.Elem().Kind() != reflect.Struct {
			return "", fmt.Errorf("START-5 island recovery needs Sidecar.Storage to return a pointer to the SDK storage facade, not %s", storageType)
		}
		// §18.5 names *sdk.SidecarStorage. Its type cannot be named in this
		// build until the SDK publishes it, so recognize the real facade here.
		if appType == reflect.TypeFor[*sdk.Sidecar]() &&
			(storageType.Elem().Name() != "SidecarStorage" || storageType.Elem().PkgPath() != appType.Elem().PkgPath()) {
			return "", fmt.Errorf("START-5 island recovery needs Sidecar.Storage to return *sdk.SidecarStorage, not %s", storageType)
		}
		storageAct := reflect.FuncOf([]reflect.Type{storageType, reflect.TypeFor[string](), reflect.TypeFor[sdk.SidecarResultCallback]()}, nil, false)
		var missing []string
		for _, name := range []string{"Export", "Import"} {
			method, ok := storageType.MethodByName(name)
			if !ok {
				missing = append(missing, name)
				continue
			}
			if method.Type != storageAct {
				return "", fmt.Errorf("START-5 island recovery needs Storage.%s with signature %s, not %s", name, storageAct, method.Type)
			}
		}
		switch len(missing) {
		case 2:
			return "START-5 island recovery requires the app SDK's Storage.Export and Storage.Import", nil
		case 1:
			return fmt.Sprintf("START-5 island recovery requires the app SDK's Storage.%s", missing[0]), nil
		}
		return "START-5 island requires the shipped app's attended Recover flow and signed readback from a Community export without the old holder or hosted storage", nil
	}

	return "START-5 hosted requires public attended recovery-code entry in the shipped app and the signed recovery readback journey. CreateRecoveryCode only binds a code", nil
}
