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
  availability: {enabled: true}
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
			result := sidecarAvailabilityForNetwork(test.networkId, true)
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
		fmt.Fprintf(&config, "sidecar:\n  availability: {enabled: true}\n  preview_networks: [%q]\n", networkId)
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
			result := sidecarAvailabilityForNetwork(networkId, true)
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
  availability: {enabled: true}
  evs: {enabled: true, networks: [%q]}
  sockets: {enabled: false, percent: 100}
  compute: {enabled: true, percent: %d}
  wake: {enabled: true}
`, otherNetworkId, server.SidecarGateBucket(networkId)))()

	result := sidecarAvailabilityForNetwork(networkId, true)
	if result.Available || result.Reason != "gate_closed" || result.Components == nil || len(result.Components) != 0 {
		t.Fatalf("availability = %+v, want gate_closed", result)
	}
}

func TestSidecarAvailabilityIsUniformlyClosedUntilActivation(t *testing.T) {
	listed, unlisted := server.NewId(), server.NewId()
	rollout := fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n  evs: {enabled: true, percent: 100}\n", listed)
	disabled := "  availability: {enabled: false}\n"
	for _, test := range []struct {
		name       string
		stage2     bool
		switchYaml string
	}{
		{name: "absent before stage 2"},
		{name: "disabled before stage 2", switchYaml: disabled},
		{name: "absent in stage 2", stage2: true},
		{name: "disabled in stage 2", stage2: true, switchYaml: disabled},
	} {
		func() {
			defer Testing_SetSidecarStage2Live(test.stage2)()
			defer server.Testing_PushSidecarConfig(rollout + test.switchYaml)()
			if !SidecarPreviewAllowed(listed) || !server.CurrentSidecarConfig().Service(server.SidecarGateEvs).Admits(listed) {
				t.Fatalf("%s: the availability switch affected the mint or the evs gate", test.name)
			}
			for _, networkId := range []server.Id{listed, unlisted} {
				result := sidecarAvailabilityForNetwork(networkId, true)
				if result.Available || result.Reason != "gate_closed" || result.Components == nil || len(result.Components) != 0 {
					t.Errorf("%s: availability = %+v, want gate_closed with no components", test.name, result)
				}
			}
		}()
	}
}

func TestSidecarAvailabilityRequiresEnrollmentAndBindingSupport(t *testing.T) {
	defer Testing_SetSidecarStage2Live(true)()
	networkId := server.NewId()
	defer server.Testing_PushSidecarConfig("sidecar:\n  availability: {enabled: true}\n  evs: {enabled: true, percent: 100}\n")()

	result := sidecarAvailabilityForNetwork(networkId, false)
	if result.Available || result.Reason != "gate_closed" || result.Components == nil || len(result.Components) != 0 {
		t.Fatalf("an unlinked build reported %+v with an open evs gate", result)
	}
	got := GetSidecarAvailability(networkId)
	enrollmentLinked := server.SidecarMg0Linked() && server.SidecarMg1Linked()
	want := sidecarAvailabilityForNetwork(networkId, enrollmentLinked)
	if got.Available != enrollmentLinked || got.Reason != want.Reason || !slices.Equal(got.Components, want.Components) {
		t.Fatalf("availability = %+v with enrollment linked = %t, want %+v", got, enrollmentLinked, want)
	}
}
