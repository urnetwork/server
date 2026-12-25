package connect

import (
	"reflect"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
)

// connect's front runs with the public settings, which the parity harness
// compares with the lb's nginx, and adds only its own hooks. A setting changed
// here alone would leave the harness comparing a front nobody runs, as TLS 1.2
// on the api's names once did.
func TestFrontDefaultSettingsAddOnlyConnectsOwnToThePublicOnes(t *testing.T) {
	frontSettings := DefaultFrontServerSettings().Front
	if frontSettings.Limit.IdentifyRequest == nil || frontSettings.Limit.KnownExtender == nil || frontSettings.Tls.ApiConnectionObserver == nil {
		t.Fatal("connect's front has no request identifier, no known extenders or no api connection observer")
	}
	if fanOut := frontSettings.Limit.ExtenderLimitFanOut; fanOut != server.ExtenderLimitFanOut() || fanOut != 20 {
		t.Errorf("connect's front allows an extender %d times an address's limits, want the process's %d, 20", fanOut, server.ExtenderLimitFanOut())
	}
	frontSettings.Limit.IdentifyRequest = nil
	frontSettings.Limit.KnownExtender = nil
	frontSettings.Tls.ApiConnectionObserver = nil
	if want := nginx.PublicFrontSettings(); !reflect.DeepEqual(frontSettings, want) {
		t.Errorf("connect's front settings are\n%+v %+v %+v %+v %+v, want the public ones\n%+v %+v %+v %+v %+v",
			frontSettings.Tls, frontSettings.Forward, frontSettings.Body, frontSettings.Limit, frontSettings.Http,
			want.Tls, want.Forward, want.Body, want.Limit, want.Http)
	}
}
