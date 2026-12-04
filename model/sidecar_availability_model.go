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

// Reads one rollout snapshot. The preview check is the same as the mint's.
// An admitted network's components use the client-visible gate names of core sync,
// with compute's service gate, which also has a per-network rollout.
func GetSidecarAvailability(networkId server.Id) *SidecarAvailabilityResult {
	config := server.CurrentSidecarConfig()
	result := &SidecarAvailabilityResult{
		Version:    SidecarAvailabilityVersion,
		Components: []string{},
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
	if !result.Available {
		result.Reason = SidecarAvailabilityReasonGateClosed
	}
	return result
}
