//go:build acklineagetrace

package perfvar

// The replays with a pinned identity repeat runs recorded before every
// measurement took the device packet MTU (1,280 bytes): an application packet
// had at most 1,100 bytes, and a profile's inner MTU was its outer MTU less
// the tunnel's 80 bytes. Scenario and trace identities cover both numbers, and
// a trace identity seeds every impairment, so a replay keeps the recorded
// ones: with today's it would be another run under the recorded one's name.
const (
	recordedReplayApplicationMtu   = 1100
	recordedReplayTunnelByteCount  = 80
	recordedReplayMinimumByteCount = 576
)

func recordedReplayProfile(profile networkProfile) networkProfile {
	outerMtu := min(profile.Forward.OuterMtu, profile.Reverse.OuterMtu)
	profile.InnerMtu = max(recordedReplayMinimumByteCount, outerMtu-recordedReplayTunnelByteCount)
	return profile
}

func recordedReplayScenario(scenario perfvarScenario) perfvarScenario {
	scenario.ApplicationMtu = recordedReplayApplicationMtu
	scenario.Profile = recordedReplayProfile(scenario.Profile)
	scenario.ProviderAccessProfile = recordedReplayProfile(scenario.ProviderAccessProfile)
	return scenario
}
