// Resolve a program page audience only from the current verified sharing policy.
package oauth

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Resolve only a current member's canonical host on the fixed port.
// Absent, stale or incomplete projections never supply an audience.
func programShareEndpoint(snapshot *sidecar.AclGateSnapshot, network server.Id, host string, port int, now time.Time) *EdgeEndpoint {
	if snapshot == nil || snapshot.Config == nil || snapshot.Acl == nil || port != 443 {
		return nil
	}
	if _, _, ok := sidecar.ParseProgramShareHost(host); !ok {
		return nil
	}
	for _, device := range snapshot.Config.SidecarIds() {
		evidence := snapshot.ProgramShareEvidence(sidecar.Id(network), device, now)
		if endpoint := programShareAudience(evidence, host); endpoint != nil {
			return endpoint
		}
	}
	return nil
}

// The fixed page's description is public. Its signed-in routes never
// charge visitors. One host serves all of a member's shares, each with an
// audience of its own, so the endpoint's is the widest the network's setting
// allows any of them, and each sign-in takes the narrower of that and what
// its front's request asks (withAudience).
func programShareAudience(evidence *sidecar.ProgramShareEvidence, host string) *EdgeEndpoint {
	if !evidence.Holds(host) {
		return nil
	}
	audience, err := sidecar.ProgramShareAudience(evidence.Mode, sidecar.ProgramShareAudienceAnyone)
	if err != nil {
		return nil
	}
	return &EdgeEndpoint{Audience: audience, VisitorPays: protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, OpenRoutes: true, ProgramShare: true}
}
