//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The plan sign-in journeys require the SDK's public Plans.Connect entry point.
package sidecare2e

import (
	"reflect"
	"testing"

	"github.com/urnetwork/sdk"
)

// ChatGPT sign-in and use across devices begin in Account Plans.
func TestE2eUserModel7(t *testing.T) {
	requireUserPlanSignIn(t, "ChatGPT")
	t.Fatal("MODEL-7 needs a private issuer fixture for the exposed ChatGPT Plans interface")
}

// Grok device-code sign-in and the notice must run through Account Plans.
func TestE2eUserModel8(t *testing.T) {
	requireUserPlanSignIn(t, "Grok")
	t.Fatal("MODEL-8 needs a private issuer fixture for the exposed Grok Plans interface")
}

// Checks the exported method set without opening a provider session.
func requireUserPlanSignIn(t *testing.T, provider string) {
	t.Helper()
	plans, available := reflect.TypeFor[*sdk.Sidecar]().MethodByName("Plans")
	if !available || plans.Type.NumOut() == 0 {
		t.Skipf("%s sign-in requires the public Plans method on the Sidecar SDK", provider)
	}
	if _, available := plans.Type.Out(0).MethodByName("Connect"); !available {
		t.Skipf("%s sign-in requires the public Plans.Connect method", provider)
	}
}
