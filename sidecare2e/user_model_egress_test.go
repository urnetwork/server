//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// MODEL-9's capability boundary while the user-selectable routes in DESIGN-COMPUTE §30.8 are being built.
package sidecare2e

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	userModelEgressPreferences       = `{"egress":{"default":"auto:us","chutes":"auto:de"}}`
	userModelEgressSDKNoBackend      = "models: this Sidecar has no core, local or remote"
	userModelEgressSDKUnknown        = `models: the request is malformed: json: unknown field "egress"`
	userModelEgressDaemonUnconfirmed = "models.set is a person's act, confirmed on /dev/tty or in an app"
	userModelEgressDaemonNoBackend   = "the model params do not decode: no network's sidecar"
	userModelEgressDaemonUnknown     = "the model params do not decode: the params do not decode"
	userModelEgressReadWarning       = "models.egress is not known to this build"
	userModelEgressStrictUnknown     = "models key invalid: an unknown field"
)

// A readiness selector never passes the journey by opening an automatic route.
func TestE2eUserModel9(t *testing.T) {
	var missing []string
	app := new(sdk.Sidecar)
	for _, name := range []string{"ModelEgresses", "Plans"} {
		if _, ok := reflect.TypeOf(app).MethodByName(name); !ok {
			missing = append(missing, "SDK Sidecar."+name)
		}
	}

	// These probes never bind a backend. The supported control change must
	// reach backend selection, and its no-backend result is not a save.
	models := app.Models()
	if models == nil {
		t.Fatal("the detached SDK did not construct its Models wrapper")
	}
	control := json.RawMessage(`{"tee_only":true}`)
	sdkControlErr := models.SetSettings(string(control))
	if sdkControlErr == nil || sdkControlErr.Error() != userModelEgressSDKNoBackend {
		t.Fatalf("the supported SDK setting did not reach backend selection: %v", sdkControlErr)
	}
	switch err := models.SetSettings(userModelEgressPreferences); {
	case errors.Is(err, sdkControlErr):
	case err != nil && err.Error() == userModelEgressSDKUnknown:
		missing = append(missing, "Models().SetSettings rejects egress")
	default:
		t.Fatalf("unexpected SDK egress decoding outcome: %v", err)
	}

	methods := sidecar.DaemonInferMethods(nil)
	n := slices.IndexFunc(methods, func(method *sidecar.DaemonMethod) bool {
		return method != nil && method.Name == sidecar.DaemonMethodModelsSet
	})
	if n < 0 || !methods[n].Confirm || !methods[n].Network || methods[n].Handler == nil {
		t.Fatal("the network-scoped confirmed models.set handler is missing")
	}
	decode := func(params json.RawMessage, confirmed bool) error {
		// Call only the handler, without a socket session, identity, or network Sidecar.
		reply, err := methods[n].Handler(t.Context(), &sidecar.DaemonCall{Confirmed: confirmed, Params: params})
		if reply != nil {
			t.Fatal("the unbound models.set handler unexpectedly produced a reply")
		}
		return err
	}
	if err := decode(control, false); err == nil || err.Error() != userModelEgressDaemonUnconfirmed {
		t.Fatalf("the unconfirmed daemon control did not hit the confirmation guard: %v", err)
	}
	daemonControlErr := decode(control, true)
	if daemonControlErr == nil || daemonControlErr.Error() != userModelEgressDaemonNoBackend {
		t.Fatalf("the confirmed daemon control did not reach backend selection: %v", daemonControlErr)
	}
	switch err := decode(json.RawMessage(userModelEgressPreferences), true); {
	case err != nil && err.Error() == daemonControlErr.Error():
	case err != nil && err.Error() == userModelEgressDaemonUnknown:
		missing = append(missing, "confirmed models.set rejects egress")
	default:
		t.Fatalf("unexpected daemon egress decoding outcome: %v", err)
	}

	limits, infer := sidecar.DefaultModelsKeySettings(), sidecar.DefaultInferSettings()
	if key, warnings, err := sidecar.ParseHarnessModelsKey(control, true, limits, infer); err != nil || key == nil ||
		!key.TeeOnly || len(warnings) != 0 {
		t.Fatalf("the supported models key did not parse cleanly: warnings %v, error %v", warnings, err)
	}
	preferences := json.RawMessage(userModelEgressPreferences)
	compatible, warnings, compatibleErr := sidecar.ParseHarnessModelsKey(preferences, false, limits, infer)
	strict, strictWarnings, strictErr := sidecar.ParseHarnessModelsKey(preferences, true, limits, infer)
	if compatibleErr != nil || compatible == nil {
		t.Fatalf("unexpected compatible models-key outcome: warnings %v, error %v", warnings, compatibleErr)
	}
	ignored := slices.Equal(warnings, []string{userModelEgressReadWarning})
	if len(warnings) != 0 && !ignored {
		t.Fatalf("unexpected compatible models-key warnings: %v", warnings)
	}
	refused := errors.Is(strictErr, sidecar.ErrModelsKeyInvalid) && strictErr.Error() == userModelEgressStrictUnknown
	if len(strictWarnings) != 0 || (strictErr != nil && !refused) || (strictErr == nil && strict == nil) ||
		(refused && strict != nil) {
		t.Fatalf("unexpected strict models-key outcome: warnings %v, error %v", strictWarnings, strictErr)
	}
	switch {
	case ignored && refused:
		missing = append(missing, "the models-key reader ignores egress and the strict writer refuses it")
	case ignored:
		missing = append(missing, "the models-key reader ignores egress")
	case refused:
		missing = append(missing, "the strict models-key writer refuses egress")
	case !reflect.DeepEqual(compatible, strict):
		t.Fatal("compatible and strict models-key reads disagree")
	}

	if len(missing) != 0 {
		t.Skipf("MODEL-9 product prerequisites missing: %s", strings.Join(missing, " / "))
	}
	t.Fatal("MODEL-9 now needs the hosted and store journey through saved choices, verified egress, outage, and team policy")
}
