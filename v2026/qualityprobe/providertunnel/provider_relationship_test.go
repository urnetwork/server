package providertunnel

import (
	"net"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// A probed provider is a public exit of another network. Declaring the
// Network relationship made connect treat it as a same-network peer, whose
// sequences request their next contract at take: one unused 32.75 MiB
// contract per probe (TestProviderTunnelProbesOpenOneOriginContractEach).
func TestProviderTunnelRelationshipIsPublic(t *testing.T) {
	if providerTunnelRelationship != protocol.ProvideMode_Public {
		t.Fatalf("relationship = %v, want %v", providerTunnelRelationship, protocol.ProvideMode_Public)
	}
}

// Packets a probe may send or receive, with synthetic documentation and
// private addresses only.
func providerRelationshipTestPaths() []*connect.IpPath {
	path := func(protocol connect.IpProtocol, destination string, port int) *connect.IpPath {
		destinationIp := net.ParseIP(destination)
		version := 4
		if destinationIp.To4() == nil {
			version = 6
		}
		source := "192.0.2.10"
		if version == 6 {
			source = "2001:db8::10"
		}
		return &connect.IpPath{
			Version:         version,
			Protocol:        protocol,
			SourceIp:        net.ParseIP(source),
			SourcePort:      40000,
			DestinationIp:   destinationIp,
			DestinationPort: port,
		}
	}
	return []*connect.IpPath{
		// a site over https, http/3 and http
		path(connect.IpProtocolTcp, "203.0.113.7", 443),
		path(connect.IpProtocolUdp, "203.0.113.7", 443),
		path(connect.IpProtocolTcp, "2001:db8::7", 443),
		path(connect.IpProtocolTcp, "203.0.113.7", 80),
		// a resolver over udp, tcp and tls
		path(connect.IpProtocolUdp, "198.51.100.53", 53),
		path(connect.IpProtocolTcp, "198.51.100.53", 53),
		path(connect.IpProtocolTcp, "198.51.100.53", 853),
		// a privileged port the public rules drop
		path(connect.IpProtocolTcp, "203.0.113.7", 22),
		// what the local test providers serve on
		path(connect.IpProtocolTcp, "127.0.0.1", 443),
		path(connect.IpProtocolTcp, "10.1.2.3", 8443),
	}
}

// The relationship changed, the probe's packets did not: each one gets the
// verdict it got under the Network relationship, so what reaches the provider
// and every measurement of it stay the same. The public rules would have
// dropped some of them (DNS over TCP, a privileged port, the local test
// providers), which is why the tunnel does not use connect's default policy
// as is. Returns keep the default policy's verdict for the provide mode of the
// contract they arrive on.
func TestProviderTunnelSecurityPolicyKeepsTheNetworkVerdicts(t *testing.T) {
	policy := newProviderTunnelSecurityPolicy(t.Context(), connect.DefaultSecurityPolicyStatsCollector())
	reference := connect.DefaultSecurityPolicyWithStats(t.Context(), connect.DefaultSecurityPolicyStatsCollector())

	publicDrops := 0
	for _, path := range providerRelationshipTestPaths() {
		want, wantErr := reference.InspectEgress(protocol.ProvideMode_Network, path, nil)
		got, err := policy.InspectEgress(providerTunnelRelationship, path, nil)
		if got != want || (err == nil) != (wantErr == nil) {
			t.Fatalf("egress %v:%d/%v = %v %v, want the Network verdict %v %v",
				path.DestinationIp, path.DestinationPort, path.Protocol, got, err, want, wantErr)
		}
		if got != connect.SecurityPolicyResultAllow {
			t.Fatalf("egress %v:%d/%v = %v, want allowed", path.DestinationIp, path.DestinationPort, path.Protocol, got)
		}
		if public, _ := reference.InspectEgress(protocol.ProvideMode_Public, path, nil); public != connect.SecurityPolicyResultAllow {
			publicDrops += 1
		}

		for _, provideMode := range []protocol.ProvideMode{protocol.ProvideMode_Public, protocol.ProvideMode_Network} {
			want, wantErr := reference.InspectIngress(provideMode, path, nil)
			got, err := policy.InspectIngress(provideMode, path, nil)
			if got != want || (err == nil) != (wantErr == nil) {
				t.Fatalf("ingress %v %v:%d/%v = %v %v, want the default %v %v",
					provideMode, path.DestinationIp, path.DestinationPort, path.Protocol, got, err, want, wantErr)
			}
		}
	}
	if publicDrops == 0 {
		t.Fatal("test precondition: the public rules allow every path, so the table proves nothing about the policy")
	}
}
