// Resolve a program page audience only from the current verified sharing policy.
package oauth

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Whether a page stands at the host now (model.ProgramSharePageStands). A test replaces it.
var programSharePageStands = model.ProgramSharePageStands

// A program host's endpoint where the network's verified log can't tell whose
// host it is: every one of a network that keeps its own log (local), and one
// that a share kept from the network's own storage after a move to ours. The
// sockets service judged the member's evidence before it let the page stand
// (DESIGN-COMPUTE §29.11, QD-1984), so a sign-in is offered while one stands
// and at no other time. The network's share setting, where api can read it,
// still caps the audience, and the page asks no visitor to pay.
func programShareStandingEndpoint(ctx context.Context, network server.Id, host string, port int, mode protocol.ProgramsShareMode, local bool) (*EdgeEndpoint, error) {
	if port != 443 {
		return nil, nil
	}
	audience, err := sidecar.ProgramShareAudience(mode, sidecar.ProgramShareAudienceAnyone)
	if err != nil {
		// the network shares no program
		return nil, nil
	}
	stands, err := programSharePageStands(ctx, network, host)
	if err != nil {
		return nil, fmt.Errorf("whether a program page stands at the origin: %w", err)
	}
	if !stands {
		return nil, nil
	}
	return &EdgeEndpoint{Audience: audience, VisitorPays: protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, OpenRoutes: true, Local: local, ProgramShare: true}, nil
}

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
