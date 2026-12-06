package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	mmdb "github.com/oschwald/maxminddb-golang/v2"
)

func TestArinRegistrationNameKindReadsNetworkAndOwnerNames(t *testing.T) {
	for _, tc := range []struct{ network, owner, kind, source string }{
		{"CUST-BLOCK-1", "Example Hosting LLC", "hosting", "owner"},
		{"ISP-DATACENTER-2", "Synthetic Access Communications", "hosting", "network"},
		{"LVLT-VPS3", "Synthetic Carrier", "hosting", "network"},
		{"BIZ-BLOCK-4", "Example Dedicated Servers Inc", "hosting", "owner"},
		// ARIN names are hyphenated, so DATA CENTER is two words there.
		{"DATA-CENTER-1", "Synthetic Carrier", "hosting", "network"},
		{"CUST-BLOCK-7", "Example Data Centers LLC", "hosting", "owner"},
		{"LVLT-COLO-4", "Synthetic Carrier", "hosting", "network"},
		// An access token in either name cancels the hosting token.
		{"CLOUD-DSL-POOL", "Synthetic Carrier", "other", ""},
		{"CUST-BLOCK-5", "Example Hosting LLC FTTH", "other", ""},
		{"DENVER-CPE-10", "Synthetic Cable Communications", "access", ""},
		// Dedicated access is not a server; whole tokens only.
		{"BIZ-BLOCK-6", "Dedicated Internet Customer", "other", ""},
		{"NET-12", "Cloudsafe Lookalike Inc", "other", ""},
		{"", "", "other", ""},
	} {
		if got := arinRegistrationNameKind(tc.network, tc.owner); got != tc.kind {
			t.Fatalf("%q / %q: kind %s, want %s", tc.network, tc.owner, got, tc.kind)
		}
		if tc.kind == "hosting" {
			if got := arinRegistrationHostingNameSource(tc.network, tc.owner); got != tc.source {
				t.Fatalf("%q / %q: source %s, want %s", tc.network, tc.owner, got, tc.source)
			}
		}
	}
}

// An access ISP's direct allocation with reassignments inside it: a hosting
// customer, a datacenter block with a fibre pool reassigned inside it, an
// ordinary business customer, a name with both hosting and access tokens, and
// a referral record whose name is not a use.
const testArinHostingNamesSource = `<bulkwhois>
<org><handle>TEST-ISP</handle><name>Synthetic Access Communications</name><iso3166-1><code2>US</code2></iso3166-1></org>
<org><handle>C0TEST-HOST</handle><name>Example Hosting LLC</name><iso3166-1><code2>US</code2></iso3166-1></org>
<org><handle>C0TEST-SHOP</handle><name>Example Bakery</name><iso3166-1><code2>US</code2></iso3166-1></org>
<net><handle>NET-TEST-POOL</handle><name>ACCESS-POOL-1</name><orgHandle>TEST-ISP</orgHandle><netBlocks><netBlock><type>DA</type><cidrLength>24</cidrLength><startAddress>192.0.2.0</startAddress><endAddress>192.0.2.255</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-HOST</handle><name>CUST-BLOCK-1</name><parentNetHandle>NET-TEST-POOL</parentNetHandle><orgHandle>C0TEST-HOST</orgHandle><netBlocks><netBlock><type>S</type><cidrLength>27</cidrLength><startAddress>192.0.2.64</startAddress><endAddress>192.0.2.95</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-SHOP</handle><name>CUST-BLOCK-2</name><parentNetHandle>NET-TEST-POOL</parentNetHandle><orgHandle>C0TEST-SHOP</orgHandle><netBlocks><netBlock><type>S</type><cidrLength>29</cidrLength><startAddress>192.0.2.96</startAddress><endAddress>192.0.2.103</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-DC</handle><name>ISP-DATACENTER-2</name><parentNetHandle>NET-TEST-POOL</parentNetHandle><orgHandle>TEST-ISP</orgHandle><netBlocks><netBlock><type>S</type><cidrLength>26</cidrLength><startAddress>192.0.2.128</startAddress><endAddress>192.0.2.191</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-FTTH</handle><name>FTTH-POOL-3</name><parentNetHandle>NET-TEST-DC</parentNetHandle><orgHandle>TEST-ISP</orgHandle><netBlocks><netBlock><type>S</type><cidrLength>28</cidrLength><startAddress>192.0.2.160</startAddress><endAddress>192.0.2.175</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-MIXED</handle><name>CLOUD-DSL-POOL</name><parentNetHandle>NET-TEST-POOL</parentNetHandle><orgHandle>TEST-ISP</orgHandle><netBlocks><netBlock><type>S</type><cidrLength>28</cidrLength><startAddress>192.0.2.224</startAddress><endAddress>192.0.2.239</endAddress></netBlock></netBlocks></net>
<net><handle>NET-TEST-REF</handle><name>CLOUD-REFERRAL</name><orgHandle>TEST-ISP</orgHandle><netBlocks><netBlock><type>RN</type><cidrLength>29</cidrLength><startAddress>192.0.2.240</startAddress><endAddress>192.0.2.247</endAddress></netBlock></netBlocks></net>
</bulkwhois>`

const testArinPolicyTwoRules = `version: 1
quality_policy_version: 2
rules:
  - name: synthetic-unrelated-hosting
    org_handles: [TEST-UNRELATED]
    non_quality: true
    reason: synthetic rule that matches no fixture organization
    source: https://evidence.example/unrelated
`

// The registration build records the most-specific direct ARIN registration's
// hosting name, and the augmentation withholds the identified-ISP inference
// there: before, every reassignment inside a reviewed access ISP's routes was
// approved whatever ARIN named it.
func TestArinHostingNamedRegistrationWithholdsInferredApproval(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC)
	source := writeTestInput(t, filepath.Join(dir, "source.xml"), []byte(testArinHostingNamesSource))
	rules := writeTestInput(t, filepath.Join(dir, "rules.yml"), []byte(testArinPolicyTwoRules))
	geo := writeTestInput(t, filepath.Join(dir, "geolite2.mmdb"), testGeoDatabase(t))
	registration := filepath.Join(dir, "registration")
	if err := publishDirectory(registration, func(stage string) error {
		return buildArinDatabaseAt(t.Context(), source, geo, rules, stage, at.Add(-time.Hour))
	}); err != nil {
		t.Fatal(err)
	}
	base, err := mmdb.Open(filepath.Join(registration, "arin.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ address, name, source string }{
		{"192.0.2.10", "", ""},
		{"192.0.2.70", "CUST-BLOCK-1", "owner"},
		{"192.0.2.100", "", ""},
		{"192.0.2.130", "ISP-DATACENTER-2", "network"},
		{"192.0.2.165", "", ""},
		{"192.0.2.230", "", ""},
		{"192.0.2.241", "", ""},
	} {
		record := lookupSubscriberRecord(t, base, tc.address)
		name, _ := record[registrationHostingNameKey].(mmdbtype.String)
		nameSource, _ := record[registrationHostingNameSourceKey].(mmdbtype.String)
		kind, hasKind := record[registrationNameKindKey]
		if string(name) != tc.name || string(nameSource) != tc.source || hasKind != (tc.name != "") || hasKind && kind != mmdbtype.String("hosting") {
			t.Fatalf("registration %s: %+v", tc.address, record)
		}
		for key, value := range record {
			if value == mmdbtype.String("Example Hosting LLC") {
				t.Fatalf("registration %s stores the owner's name under %s", tc.address, key)
			}
		}
	}
	base.Close()
	manifest, err := os.ReadFile(filepath.Join(registration, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var counts struct {
		Allocations int `json:"registration_hosting_named_allocations"`
	}
	if err := json.Unmarshal(manifest, &counts); err != nil || counts.Allocations != 2 {
		t.Fatalf("registration manifest does not count hosting-named allocations: %s", manifest)
	}

	routes := subscriberFixtureGzip(t, at.Add(-time.Hour), "64500 192.0.2.0/24 40\n")
	writeTestInput(t, filepath.Join(dir, "origins.gz"), routes)
	catalogText := strings.NewReplacer("OBSERVED", at.Add(-time.Hour).Format(time.RFC3339), "EXPIRES", at.Add(time.Hour).Format(time.RFC3339), "SHA256_ROUTES", fixtureSha256(routes)).Replace(subscriberFixtureCatalogHeader + subscriberFixtureOperators)
	catalog := writeTestInput(t, filepath.Join(dir, "catalog.yml"), []byte(catalogText))
	augmented := filepath.Join(dir, "augmented")
	if err := publishDirectory(augmented, func(stage string) error {
		return augmentSubscriberDatabase(t.Context(), filepath.Join(registration, "arin.mmdb"), catalog, "", stage, at)
	}); err != nil {
		t.Fatal(err)
	}
	db, err := mmdb.Open(filepath.Join(augmented, "arin.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct{ address, state, netname string }{
		{"192.0.2.10", "subscriber", ""},
		{"192.0.2.70", "unknown", "CUST-BLOCK-1"},
		{"192.0.2.100", "subscriber", ""},
		{"192.0.2.130", "unknown", "ISP-DATACENTER-2"},
		// the fibre pool reassigned inside the datacenter block keeps its own name
		{"192.0.2.165", "subscriber", ""},
		{"192.0.2.230", "subscriber", ""},
		// a referral record names another registry, not a use
		{"192.0.2.241", "subscriber", ""},
	} {
		record := lookupSubscriberRecord(t, db, tc.address)
		netname, _ := record["registry_assignment_netname"].(mmdbtype.String)
		if record["quality_state"] != mmdbtype.String(tc.state) || string(netname) != tc.netname {
			t.Fatalf("%s: %+v", tc.address, record)
		}
		if tc.netname == "" {
			if record["subscriber_evidence_kind"] != mmdbtype.String("isp_inferred") {
				t.Fatalf("%s: the identified ISP is no longer inferred: %+v", tc.address, record)
			}
			continue
		}
		if record["non_quality"] != mmdbtype.Bool(true) || record["subscriber_evidence_kind"] != nil || record["origin_use_state"] != mmdbtype.String("withheld") ||
			record["origin_withheld_reason"] != mmdbtype.String("registry-hosting-assignment") || record["registry_assignment_source"] != mmdbtype.String("arin") {
			t.Fatalf("%s: hosting-named registration was not withheld: %+v", tc.address, record)
		}
	}
	augmentedManifest, err := os.ReadFile(filepath.Join(augmented, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var withheld struct {
		Withheld map[string]int `json:"withheld_partitions"`
	}
	if err := json.Unmarshal(augmentedManifest, &withheld); err != nil || withheld.Withheld["registry-hosting-assignment"] < 2 {
		t.Fatalf("augmentation manifest does not count the withheld cells: %s", augmentedManifest)
	}
}
