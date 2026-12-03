package nginx

// listen.dns_port, the front's optional dns socket on tcp (sidecar DESIGN
// §19.5's W9): warpctl writes it only while services.yml's lb.lb_alt_dns_tcp
// is on, so the shared fixture has none, and a file without it keeps the
// bytes and revision it had before the field existed.

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The fixture has no dns port, and parses with none, so the front binds no
// dns socket. Written, it parses into its field and encodes back as written,
// after whodis_port, the schema's order.
func TestParseRouteTableReadsTheOptionalDnsPort(t *testing.T) {
	routeTable, err := ParseRouteTable(routeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if routeTable.Listen.DnsPort != 0 {
		t.Fatalf("dns_port %d without it in the file", routeTable.Listen.DnsPort)
	}

	tree := routeFixtureTree(t)
	listen := routeTreeValue(t, tree, "listen").(map[string]any)
	// service port 4053's internal port on tcp, whodis_port's number
	listen["dns_port"] = listen["whodis_port"]
	routeTable, err = ParseRouteTable(append(encodeRouteTree(t, tree), '\n'))
	if err != nil {
		t.Fatal(err)
	}
	want := RouteListen{HttpPort: 7080, HttpsPort: 7443, QuicPort: 7443, WhodisPort: 7453, DnsPort: 7453}
	if got := *routeTable.Listen; !reflect.DeepEqual(got, want) {
		t.Fatalf("listen = %#v, want %#v", got, want)
	}

	encoded, err := json.MarshalIndent(routeTable, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	encodedText := string(encoded)
	whodisIndex := strings.Index(encodedText, `"whodis_port": 7453`)
	dnsIndex := strings.Index(encodedText, `"dns_port": 7453`)
	if whodisIndex < 0 || dnsIndex <= whodisIndex {
		t.Fatal("dns_port is out of order or missing in the encoding")
	}
	reparsed, err := ParseRouteTable(append(encoded, '\n'))
	if err != nil {
		t.Fatal(err)
	}
	reencoded, err := json.MarshalIndent(reparsed, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reencoded, encoded) {
		t.Fatal("a table with a dns port doesn't encode back to its file")
	}

	// a written zero is the same as none: no dns socket
	listen["dns_port"] = 0
	routeTable, err = ParseRouteTable(encodeRouteTree(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	if routeTable.Listen.DnsPort != 0 {
		t.Fatalf("dns_port %d for a written zero", routeTable.Listen.DnsPort)
	}
}

// A dns port outside 1-65535, or another tcp listen port's, is refused, and
// so is a null one; whodis_port's, which is udp, is the expected value.
func TestParseRouteTableValidatesTheDnsPort(t *testing.T) {
	for _, c := range []struct {
		value   any
		message string
	}{
		{value: -1, message: "1-65535"},
		{value: 65536, message: "1-65535"},
		{value: 7080, message: "listen.http_port"},
		{value: 7443, message: "listen.https_port"},
		{value: nil, message: "must not be null"},
	} {
		tree := routeFixtureTree(t)
		routeTreeValue(t, tree, "listen").(map[string]any)["dns_port"] = c.value
		_, err := ParseRouteTable(encodeRouteTree(t, tree))
		fieldError := routeFieldErrorOf(err)
		if fieldError == nil || fieldError.fieldPath != "listen.dns_port" || !strings.Contains(fieldError.message, c.message) {
			t.Errorf("dns_port %v: err = %v, want listen.dns_port refused: %s", c.value, err, c.message)
		}
	}
	for _, value := range []int{1, 65535, 7453} {
		tree := routeFixtureTree(t)
		routeTreeValue(t, tree, "listen").(map[string]any)["dns_port"] = value
		if _, err := ParseRouteTable(encodeRouteTree(t, tree)); err != nil {
			t.Errorf("dns_port %d: %v", value, err)
		}
	}
}
