// Unproved sharing policy must grant no audience, including on a Team network.
package oauth

import (
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// A wildcard and a syntactically valid hash without current member
// consent do not identify a program host on Community (QD-1984).
func TestEdgeEndpointShareHostNoneWithoutEvidence(t *testing.T) {
	for _, host := range []string{"programs-xzc4wjqf", "programs-short", "programs-xzc4wjqf.design"} {
		if CommunityEdgeEndpoint(host, 443) != nil {
			t.Fatal("issued a default audience for an unproved member host")
		}
	}
}

// The issuer and listener compare the same exact evidence without
// consulting a visitor's account or making any connection.
func testProgramShareEndpoint(t *testing.T, mode protocol.ProgramsShareMode) (*sidecar.ProgramShareEvidence, string) {
	t.Helper()
	member := sidecar.NewId()
	label, err := sidecar.ProgramCommunityShareHost(member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &sidecar.ProgramShareEvidence{Member: member, Mode: mode}, label
}

// Anyone with an account may request the graph. Visitors pay nothing.
func TestEdgeEndpointShareHostTakesAccounts(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE)
	endpoint := programShareAudience(evidence, host)
	if endpoint == nil || endpoint.Audience != protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS ||
		endpoint.VisitorPays != protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF || !endpoint.OpenRoutes || endpoint.Local {
		t.Fatal(endpoint)
	}
	if programShareAudience(evidence, host+".design") != nil {
		t.Fatal("a host acquired a scope without a binding")
	}
}

// A Team's scoped host is for members of that Team.
func TestEdgeEndpointShareHostTakesMembersUnderTeam(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM)
	evidence.Scoped = true
	evidence.Scope = sidecar.AclScope{MemberId: evidence.Member, Label: "design"}
	endpoint := programShareAudience(evidence, host+".design")
	if endpoint == nil || endpoint.Audience != protocol.AclAudience_ACL_AUDIENCE_MEMBERS ||
		endpoint.VisitorPays != protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF {
		t.Fatal(endpoint)
	}
	if programShareAudience(evidence, host) != nil {
		t.Fatal("a scoped host acquired a second audience")
	}
}

// No host under a disabled or unknown policy, even with the right hash.
func TestEdgeEndpointShareHostNoneUnderOff(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF)
	if programShareAudience(evidence, host) != nil {
		t.Fatal("issued under off")
	}
	evidence.Mode = protocol.ProgramsShareMode(99)
	if programShareAudience(evidence, host) != nil || programShareAudience(nil, host) != nil {
		t.Fatal("issued without known policy and current evidence")
	}
}
