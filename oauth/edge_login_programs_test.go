package oauth

import "testing"

// A wildcard and a syntactically valid hash without current member
// consent do not identify a program host on Community (QD-1984).
func TestEdgeEndpointShareHostNoneWithoutEvidence(t *testing.T) {
	for _, host := range []string{"programs-xzc4wjqf", "programs-short", "programs-xzc4wjqf.design"} {
		if CommunityEdgeEndpoint(host, 443) != nil {
			t.Fatal("issued a default audience for an unproved member host")
		}
	}
}
