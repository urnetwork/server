package connect

import (
	"reflect"
	"testing"

	"github.com/urnetwork/server/nginx"
)

// connect's front runs with the public settings, which the parity harness
// compares with the lb's nginx, and adds only its own hooks. A setting changed
// here alone would leave the harness comparing a front nobody runs, as TLS 1.2
// on the api's names once did.
func TestFrontDefaultSettingsAddOnlyConnectsOwnToThePublicOnes(t *testing.T) {
	frontSettings := DefaultFrontServerSettings().Front
	if frontSettings.Limit.IdentifyRequest == nil || frontSettings.Tls.ApiConnectionObserver == nil {
		t.Fatal("connect's front has no request identifier or no api connection observer")
	}
	frontSettings.Limit.IdentifyRequest = nil
	frontSettings.Tls.ApiConnectionObserver = nil
	if want := nginx.PublicFrontSettings(); !reflect.DeepEqual(frontSettings, want) {
		t.Errorf("connect's front settings are\n%+v %+v %+v %+v %+v, want the public ones\n%+v %+v %+v %+v %+v",
			frontSettings.Tls, frontSettings.Forward, frontSettings.Body, frontSettings.Limit, frontSettings.Http,
			want.Tls, want.Forward, want.Body, want.Limit, want.Http)
	}
}
