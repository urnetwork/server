package egresshealth

import (
	"net/url"
	"testing"
)

// The mail ports a provider may refuse on its own host: TCP 25, which never
// leaves a provider, and the submission ports 465 and 587.
var mailPorts = []string{"25", "465", "587"}

// SN25 providers may refuse outbound mail (TCP 25, 465 and 587) on their own
// hosts with no loss of score, eligibility or quality (owner decision,
// 2026-12-17): no probe may measure a provider on a mail port. A probe
// destination on a mail port is refused when the catalog is read, and a
// redirect to one before it is fetched. The same destination on 443 is valid,
// so the port alone refuses it.
func TestProbeDestinationsNeverUseMailPorts(t *testing.T) {
	valid := Destination{Name: "mail-443", Class: ClassSite, Url: "https://mail.example/"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("the destination on 443 is refused: %v", err)
	}
	for _, port := range mailPorts {
		destination := Destination{Name: "mail-" + port, Class: ClassSite, Url: "https://mail.example:" + port + "/"}
		if err := destination.Validate(); err == nil {
			t.Errorf("a probe destination on mail port %s is valid", port)
		}
		target, err := url.Parse(destination.Url)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateUrlProbeTarget(target); err == nil {
			t.Errorf("a URL probe redirect to mail port %s is allowed", port)
		}
	}
}
