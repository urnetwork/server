package dnshost

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// A dns.yml config holds for a documentation root, with §12.6's three open numbers set.
const dnsSettingsTestYaml = `roots: [zone.example]
signatures_per_second: 100
tcp: {connections_per_source: 4}
rrl: {responses_per_second: 10}
`

// smtpedge.yml's part LoadSendingAddresses reads, on documentation addresses.
const dnsSettingsTestSmtpEdgeYaml = `root: root.example
report_host: rpt.report.example
helo_domain: out.report.example
sending_addresses:
  - {address: 192.0.2.10, helo: o1.out.report.example}
`

// dns.yml loads from config with no smtpedge.yml, as an env with no sending address has none; with one, its
// sending addresses come beside it.
func TestLoadHostDnsSettingsReadsConfigsDnsYml(t *testing.T) {
	popDns := server.Config.PushSimpleResource(HostDnsFileName, []byte(dnsSettingsTestYaml))
	defer popDns()
	settings, err := LoadHostDnsSettings()
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Roots) != 1 || settings.Roots[0] != "zone.example." || len(settings.SendingAddresses) != 0 {
		t.Fatalf("settings %v %v", settings.Roots, settings.SendingAddresses)
	}

	popSmtp := server.Config.PushSimpleResource(HostSmtpEdgeFileName, []byte(dnsSettingsTestSmtpEdgeYaml))
	defer popSmtp()
	settings, err = LoadHostDnsSettings()
	if err != nil {
		t.Fatal(err)
	}
	want := []dnsservice.DnsSendingAddress{{Address: netip.MustParseAddr("192.0.2.10"), Name: "o1.out.report.example."}}
	if len(settings.SendingAddresses) != 1 || settings.SendingAddresses[0].Address != want[0].Address {
		t.Errorf("sending addresses %+v, want %+v", settings.SendingAddresses, want)
	}
}

// A dns.yml that does not load is refused, so nothing serves from it, while an smtpedge.yml that does not load
// costs only the sending addresses.
func TestLoadHostDnsSettingsRefusesADnsYmlThatDoesNotLoad(t *testing.T) {
	popDns := server.Config.PushSimpleResource(HostDnsFileName, []byte("roots: [zone.example]\nno_such_key: 1\n"))
	if _, err := LoadHostDnsSettings(); !errors.Is(err, dnsservice.ErrDnsSettingsRefused) {
		t.Errorf("an unknown key: %v", err)
	}
	popDns()
	popDns = server.Config.PushSimpleResource(HostDnsFileName, []byte("roots: [zone.example]\n"))
	if _, err := LoadHostDnsSettings(); !errors.Is(err, dnsservice.ErrDnsSettingsRefused) {
		t.Errorf("a dns.yml short of §12.6's numbers: %v", err)
	}
	popDns()

	popDns = server.Config.PushSimpleResource(HostDnsFileName, []byte(dnsSettingsTestYaml))
	defer popDns()
	popSmtp := server.Config.PushSimpleResource(HostSmtpEdgeFileName, []byte("sending_addresses: [{address: not-an-address}]\n"))
	defer popSmtp()
	settings, err := LoadHostDnsSettings()
	if err != nil || len(settings.SendingAddresses) != 0 {
		t.Errorf("a refused smtpedge.yml: %+v %v", settings, err)
	}
}
