// Verify the public mail interface projection against synthetic active inventory.
package server

import (
	"strings"
	"testing"
)

// Port overrides take precedence over the active defaults, never over a later version.
func TestServicesMailInterfaces(t *testing.T) {
	const source = `domain: zone.example
versions:
  - lb:
      tcp_stream_port_services: {25: mxedge}
      interfaces:
        a-edge-one.zone.example:
          primary:
            ipv4: 192.0.2.1
            ipv6: "2001:db8::1"
          platform:
            ipv4: 192.0.2.2
            tcp_stream_port_services: {25: mxedge-platform, 2525: mxedge}
          bypass:
            ipv4: 192.0.2.3
            transparent: true
          none: {}
        a-storage-one:
          local: {ipv4: 192.0.2.4}
  - lb:
      interfaces:
        a-edge-one:
          old: {ipv4: 192.0.2.5}
`
	for _, port := range []int{25, 2525} {
		rows, err := ParseServicesMailInterfaces([]byte(source), port)
		if err != nil || len(rows) != 2 {
			t.Fatalf("active interfaces %v, %v", rows, err)
		}
		for _, row := range rows {
			if row.Host != "a-edge-one" {
				t.Fatalf("unexpected host %s", row.Host)
			}
			switch row.Interface {
			case "primary":
				if row.Ipv4.String() != "192.0.2.1" || row.Ipv6.String() != "2001:db8::1" || row.Router != (port == 25) {
					t.Fatalf("primary on %d: %+v", port, row)
				}
			case "platform":
				if row.Ipv4.String() != "192.0.2.2" || row.Ipv6.IsValid() || row.Router != (port == 2525) {
					t.Fatalf("platform on %d: %+v", port, row)
				}
			default:
				t.Fatalf("unexpected public interface %s", row.Interface)
			}
		}
	}
	for _, bad := range []string{
		"",
		strings.Replace(source, "192.0.2.1", "unknown", 1),
		strings.Replace(source, "2001:db8::1", "192.0.2.1", 1),
		strings.Replace(source, "2001:db8::1", "::ffff:192.0.2.1", 1),
		strings.Replace(source, "a-storage-one:", "a-edge-one:\n          primary: {ipv4: 192.0.2.9}", 1),
	} {
		if rows, err := ParseServicesMailInterfaces([]byte(bad), 25); err == nil || len(rows) != 0 {
			t.Fatalf("malformed source yielded %+v", rows)
		}
	}
	// a part that this reader alone reads, and an error that quotes none of it
	refused := strings.Replace(source, "tcp_stream_port_services: {25: mxedge}", "tcp_stream_port_services: Zqxjk-synthetic", 1)
	if _, err := ParseServicesMailInterfaces([]byte(refused), 25); err == nil || err.Error() != "services.yml: line 4 does not decode" {
		t.Fatalf("a source that does not decode answered %v", err)
	}
}
