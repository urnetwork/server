package model

import "github.com/urnetwork/server"

const (
	SidecarAvailabilityVersion = 1

	SidecarAvailabilityReasonGateClosed = "gate_closed"
	// Reserved for a client compatibility check. The v1 request carries no compatibility signal.
	SidecarAvailabilityReasonClientUnsupported = "client_unsupported"
)

// The rollout status of the credential's own network before enrollment.
type SidecarAvailabilityResult struct {
	Version    int32    `json:"v"`
	Available  bool     `json:"available"`
	Reason     string   `json:"reason"`
	Components []string `json:"components"`
}

// The network can enroll only when the build supports marked client mints (MG0)
// and sidecar enrollment and binding (MG1).
func GetSidecarAvailability(networkId server.Id) *SidecarAvailabilityResult {
	return sidecarAvailabilityForNetwork(networkId, server.SidecarMg0Linked() && server.SidecarMg1Linked())
}

// Reads one rollout snapshot. Preview eligibility uses the mint's check. The
// components are the gates visible in core sync and compute's per-network gate.
func sidecarAvailabilityForNetwork(networkId server.Id, enrollmentLinked bool) *SidecarAvailabilityResult {
	result := &SidecarAvailabilityResult{
		Version:    SidecarAvailabilityVersion,
		Reason:     SidecarAvailabilityReasonGateClosed,
		Components: []string{},
	}
	if !enrollmentLinked {
		return result
	}
	config := server.CurrentSidecarRollout()
	if !config.Switch(server.SidecarSwitchAvailability) {
		return result
	}
	if !sidecarPreviewAllowed(networkId, config) {
		result.Reason = NetworkEnrollCodeNotPreview
		return result
	}

	result.Components = config.GatesFor(networkId)
	if config.Service(server.SidecarGateCompute).Admits(networkId) {
		result.Components = append(result.Components, server.SidecarGateCompute)
	}
	result.Available = len(result.Components) != 0
	if result.Available {
		result.Reason = ""
	}
	return result
}
