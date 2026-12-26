package providertunnel

import (
	"github.com/urnetwork/connect/v2026"
	"reflect"
	"testing"
)

func TestDataOnlyProbeSettingsAreExplicit(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		got := providerTunnelMultiClientSettingsForConfig(Config{DataOnlyProbe: enabled})
		want := connect.DefaultMultiClientSettings()
		want.ProviderProbe = false
		want.DataOnlyProviderProbe = enabled
		want.FixedDestinationRetryMin = 0
		want.DownloadStartWindowByteCount = 0
		allowDirect := false
		want.OverrideAllowDirect = &allowDirect
		// the probe's egress verdicts (TestProviderTunnelSecurityPolicyKeepsTheNetworkVerdicts)
		if reflect.ValueOf(got.SecurityPolicyGenerator).Pointer() != reflect.ValueOf(newProviderTunnelSecurityPolicy).Pointer() {
			t.Fatal("security generator changed")
		}
		got.SecurityPolicyGenerator = nil
		want.SecurityPolicyGenerator = nil
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("settings beyond explicit data mode changed: %t", enabled)
		}
	}
	if providerTunnelMultiClientSettings().DataOnlyProviderProbe {
		t.Fatal("standalone default changed")
	}
}
