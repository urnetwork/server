package model

import (
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"
)

// The MCP enclave's name in a network zone's system set (sidecar DESIGN-MCP.md §51.10, §51.22; R-AG-19, AGENT-31 step
// 1): with the enclave key set listed (G-ECH-enclave open) the set holds mcp's HTTPS record with the config list and
// alpn, its A and AAAA of kind edge, and the null MX and SPF that refuse mail there at once, with or without mail, every
// row managed, so a closed gate takes them back;
// with none listed the set is the one it was.
func TestDnsSystemRecordsCarryTheMcpEnclavesName(t *testing.T) {
	settings := dnsservice.DefaultDnsSettings()
	settings.McpEnclave.EchConfigList = "AEX+DQBBAQAgACDY"
	ttl := settings.Ttl
	root := "zone.example."
	apex := "abcdefghij.zone.example."
	want := []string{
		"mcp.abcdefghij.zone.example. A edge ",
		"mcp.abcdefghij.zone.example. AAAA edge ",
		`mcp.abcdefghij.zone.example. HTTPS system 1 . alpn="h2,http/1.1" ech="AEX+DQBBAQAgACDY"`,
		"mcp.abcdefghij.zone.example. MX system 0 .",
		`mcp.abcdefghij.zone.example. TXT system "v=spf1 -all"`,
	}
	for _, mail := range []bool{false, true} {
		sets := testDnsSystemRecords(t, &DnsZoneState{Root: root, Apex: apex, Mail: mail, McpEnclaveHttps: settings.McpEnclave.HttpsRdata()}, &ttl)
		lines := dnsSystemRecordLines(sets)
		for _, line := range want {
			if !slices.Contains(lines, line) {
				t.Errorf("mail %v: no %q in %q", mail, line, lines)
			}
		}
		managed := dnsZoneSystemKeys(apex)
		for _, set := range sets {
			if !slices.Contains(managed, set.Key()) {
				t.Errorf("%s is written and not managed", set.Owner)
			}
		}
		without := dnsSystemRecordLines(testDnsSystemRecords(t, &DnsZoneState{Root: root, Apex: apex, Mail: mail}, &ttl))
		if len(without)+len(want) != len(lines) {
			t.Errorf("mail %v: the record changed more than mcp's rows: %q against %q", mail, lines, without)
		}
	}
	closed := testDnsSystemRecords(t, &DnsZoneState{Root: root, Apex: apex}, &ttl)
	if !slices.Equal(dnsSystemRecordLines(closed), dnsTestMailOffLines) {
		t.Fatalf("with G-ECH-enclave closed the set is %q", dnsSystemRecordLines(closed))
	}
}
