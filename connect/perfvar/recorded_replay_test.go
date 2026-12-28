//go:build acklineagetrace

package perfvar

// The replays with a pinned identity repeat runs recorded before every
// measurement took the device packet MTU (1,280 bytes): an application packet
// had at most 1,100 bytes, a clean network's inner MTU was 1,440 bytes of its
// outer 1,500, and a cell edge's was its outer MTU less the tunnel's 80 bytes.
// Scenario and trace identities cover these numbers, and a trace identity
// seeds every impairment, so a replay keeps the recorded ones: with today's it
// would be another run under the recorded one's name.
const (
	recordedReplayApplicationMtu  = 1100
	recordedReplayCleanOuterMtu   = 1500
	recordedReplayCleanInnerMtu   = 1440
	recordedReplayTunnelByteCount = 80
)

func recordedReplayProfile(profile networkProfile) networkProfile {
	outerMtu := min(profile.Forward.OuterMtu, profile.Reverse.OuterMtu)
	if outerMtu == recordedReplayCleanOuterMtu {
		profile.InnerMtu = recordedReplayCleanInnerMtu
	} else {
		profile.InnerMtu = outerMtu - recordedReplayTunnelByteCount
	}
	return profile
}

func recordedReplayScenario(scenario perfvarScenario) perfvarScenario {
	scenario.ApplicationMtu = recordedReplayApplicationMtu
	scenario.Profile = recordedReplayProfile(scenario.Profile)
	scenario.ProviderAccessProfile = recordedReplayProfile(scenario.ProviderAccessProfile)
	return scenario
}
