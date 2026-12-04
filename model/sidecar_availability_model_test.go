package model

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

func TestSidecarAvailabilitySharesTheMintPreviewDecision(t *testing.T) {
	listed, unlisted := server.NewId(), server.NewId()
	defer server.Testing_PushSidecarConfig(fmt.Sprintf(`sidecar:
  preview_networks: [%q]
  evs: {enabled: true, networks: [%q]}
  gkm: {enabled: true, networks: [%q]}
`, listed, listed, unlisted))()

	for _, test := range []struct {
		name       string
		networkId  server.Id
		stage2     bool
		reason     string
		components []string
	}{
		{name: "listed", networkId: listed, components: []string{"evs"}},
		{name: "unlisted", networkId: unlisted, reason: "not_preview"},
		{name: "unlisted in stage 2", networkId: unlisted, stage2: true, components: []string{"gkm"}},
		{name: "listed in stage 2", networkId: listed, stage2: true, components: []string{"evs"}},
	} {
		func() {
			defer Testing_SetSidecarStage2Live(test.stage2)()
			result := GetSidecarAvailability(test.networkId)
			if result.Version != 1 || result.Available != (test.reason == "") ||
				result.Reason != test.reason || result.Components == nil || !slices.Equal(result.Components, test.components) {
				t.Errorf("%s: availability = %+v", test.name, result)
			}
			_, code := refuseClientMarks(test.networkId, clientMarks{strictExp: true}, false)
			if code != test.reason {
				t.Errorf("%s: mint preview refusal %q, availability reason %q", test.name, code, test.reason)
			}
		}()
	}
}

func TestSidecarAvailabilityReportsEachOpenComponent(t *testing.T) {
	defer Testing_SetSidecarStage2Live(false)()
	networkId := server.NewId()
	componentNames := []string{"evs", "format2", "gkm", "sockets", "tlsedge", "mxedge", "smtpedge", "dns", "push", "bridge", "compute"}
	for _, closed := range componentNames {
		var config strings.Builder
		fmt.Fprintf(&config, "sidecar:\n  preview_networks: [%q]\n", networkId)
		for _, name := range componentNames {
			switch name {
			case "dns", "push", "bridge":
				fmt.Fprintf(&config, "  %s: {enabled: %t}\n", name, name != closed)
			default:
				fmt.Fprintf(&config, "  %s: {enabled: %t, percent: 100}\n", name, name != closed)
			}
		}
		// Operator-only switches never appear in the client answer.
		config.WriteString("  wake: {enabled: true}\n  certs: {enabled: true}\n  dnsedge: {enabled: true}\n")

		func() {
			defer server.Testing_PushSidecarConfig(config.String())()
			result := GetSidecarAvailability(networkId)
			want := slices.DeleteFunc(slices.Clone(componentNames), func(name string) bool { return name == closed })
			if !result.Available || result.Reason != "" || !slices.Equal(result.Components, want) {
				t.Errorf("%s closed: availability = %+v, want %v", closed, result, want)
			}
		}()
	}
}

func TestSidecarAvailabilityKeepsClosedGatesClosedInStage2(t *testing.T) {
	defer Testing_SetSidecarStage2Live(true)()
	networkId, otherNetworkId := server.NewId(), server.NewId()
	defer server.Testing_PushSidecarConfig(fmt.Sprintf(`sidecar:
  evs: {enabled: true, networks: [%q]}
  sockets: {enabled: false, percent: 100}
  compute: {enabled: true, percent: %d}
  wake: {enabled: true}
`, otherNetworkId, server.SidecarGateBucket(networkId)))()

	result := GetSidecarAvailability(networkId)
	if result.Available || result.Reason != "gate_closed" || result.Components == nil || len(result.Components) != 0 {
		t.Fatalf("availability = %+v, want gate_closed", result)
	}
}
