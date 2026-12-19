package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	mmdb "github.com/oschwald/maxminddb-golang/v2"
)

// A route is marked mobile only when every origin is a mobile ASN, in every
// state the decision takes, and the mark changes no classification.
func TestSubscriberOriginMobileMarksOnlyAllMobileRoutes(t *testing.T) {
	byASN := subscriberFixtureByASN()
	mobileAsns := map[uint32]bool{64500: true, 64501: true, 64503: true}
	for _, c := range []struct {
		asns   []uint32
		peers  uint32
		mobile bool
	}{
		// a reviewed subscriber ISP, inferred clean
		{asns: []uint32{64500}, peers: 50, mobile: true},
		// an unreviewed origin: state unknown keeps only the identity
		{asns: []uint32{64501}, peers: 50, mobile: true},
		// withheld for visibility
		{asns: []uint32{64500}, peers: 1, mobile: true},
		// a reviewed hosting origin is excluded and still on its network
		{asns: []uint32{64503}, peers: 50, mobile: true},
		// another operator announces it too
		{asns: []uint32{64500, 64502}, peers: 50, mobile: false},
		// no origin is mobile
		{asns: []uint32{64502}, peers: 50, mobile: false},
	} {
		route := subscriberFixtureRoute(c.peers, c.asns...)
		unmarked := subscriberOriginDecision(route, byASN, defaultMinimumOriginPeers)
		decision := markSubscriberOriginMobile(subscriberOriginDecision(route, byASN, defaultMinimumOriginPeers), route, mobileAsns)
		if (decision["mobile"] == mmdbtype.Bool(true)) != c.mobile {
			t.Fatalf("%v: decision %+v, want mobile %t", c.asns, decision, c.mobile)
		}
		for _, prior := range []string{"subscriber", "unknown", "excluded", "ambiguous"} {
			got, err := augmentSubscriberRecord(subscriberFixtureRecord(prior, false), decision)
			if err != nil {
				t.Fatal(err)
			}
			if (got["origin_mobile"] == mmdbtype.Bool(true)) != c.mobile {
				t.Fatalf("%v from %s: record %+v, want origin_mobile %t", c.asns, prior, got, c.mobile)
			}
			// the mark is the only difference from the unmarked decision's record
			want, err := augmentSubscriberRecord(subscriberFixtureRecord(prior, false), unmarked)
			if err != nil {
				t.Fatal(err)
			}
			delete(got, "origin_mobile")
			if len(got) != len(want) {
				t.Fatalf("%v from %s: the mark changed the record: %+v, want %+v", c.asns, prior, got, want)
			}
			for key, value := range want {
				if got[key] == nil || !value.Equal(got[key]) {
					t.Fatalf("%v from %s: the mark changed %s: %+v, want %+v", c.asns, prior, key, got[key], value)
				}
			}
		}
	}
	// without a mobile tag list nothing is marked
	route := subscriberFixtureRoute(50, 64500)
	if decision := markSubscriberOriginMobile(subscriberOriginDecision(route, byASN, defaultMinimumOriginPeers), route, nil); decision["mobile"] != nil {
		t.Fatalf("a build without the mobile tag marked %+v", decision)
	}
}

// The build reads the catalog's pinned bgp.tools mobile tag list, marks the
// addresses of mobile-only routes origin_mobile, and records both counts in
// its manifest; a catalog without the list marks nothing.
func TestSubscriberOriginBuildMarksMobileRoutesFromThePinnedTag(t *testing.T) {
	mobileTag := []byte("AS64500,Synthetic Mobile Carrier\nAS64501,Synthetic Unreviewed Mobile\n")
	source := "  - id: mobile\n    url: https://labels.example/mobile.csv\n    file: mobile.csv\n    sha256: SHA256_MOBILE_CSV\n    observed_at: OBSERVED\n    expires_at: EXPIRES\n    format: " + labelFormatBgpToolsTag + "\n    tag: mobile\n"
	routes := "64500 192.0.2.0/25 40\n64501 192.0.2.128/26 40\n64500 192.0.2.192/26 40\n64502 192.0.2.192/26 40\n64502 198.51.100.0/24 40\n"
	fixture := newSubscriberBuildFixture(t, routes, map[string][]byte{"mobile.csv": mobileTag}, subscriberFixtureCatalogHeader+"label_sources:\n"+source+subscriberFixtureOperators)
	out, err := fixture.augment(t, "out", "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := mmdb.Open(filepath.Join(out, "arin.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for address, mobile := range map[string]bool{
		// the reviewed mobile ISP
		"192.0.2.1": true,
		// an unreviewed mobile origin
		"192.0.2.129": true,
		// announced by a mobile and another origin
		"192.0.2.193": false,
		// another operator
		"198.51.100.1": false,
		// unrouted
		"203.0.113.1": false,
	} {
		record := lookupSubscriberRecord(t, db, address)
		if (record["origin_mobile"] == mmdbtype.Bool(true)) != mobile {
			t.Fatalf("%s: %+v, want origin_mobile %t", address, record, mobile)
		}
	}
	readManifest := func(dir string) map[string]any {
		content, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		manifest := map[string]any{}
		if err := json.Unmarshal(content, &manifest); err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	manifest := readManifest(out)
	if manifest["mobile_asns"] != float64(2) || manifest["origin_mobile_partitions"].(float64) < 2 {
		t.Fatalf("manifest lacks the mobile counts: %+v", manifest)
	}

	plain := newSubscriberBuildFixture(t, routes, nil, subscriberFixtureCatalogHeader+subscriberFixtureOperators)
	plainOut, err := plain.augment(t, "out", "")
	if err != nil {
		t.Fatal(err)
	}
	plainDb, err := mmdb.Open(filepath.Join(plainOut, "arin.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer plainDb.Close()
	if record := lookupSubscriberRecord(t, plainDb, "192.0.2.1"); record["origin_mobile"] != nil {
		t.Fatalf("a catalog without the mobile tag marked %+v", record)
	}
	plainManifest := readManifest(plainOut)
	if _, ok := plainManifest["mobile_asns"]; ok || plainManifest["origin_mobile_partitions"] != float64(0) {
		t.Fatalf("a catalog without the mobile tag reported %+v", plainManifest)
	}
}

// A mobile tag list the build cannot read marks nothing and says why in the
// manifest; the release is not failed for an auxiliary mark.
func TestSubscriberOriginBuildWithAnUnreadableMobileTagMarksNothing(t *testing.T) {
	// a row without an ASN, which the tag reader refuses
	mobileTag := []byte("not-an-asn,Synthetic Mobile Carrier\n")
	source := "  - id: mobile\n    url: https://labels.example/mobile.csv\n    file: mobile.csv\n    sha256: SHA256_MOBILE_CSV\n    observed_at: OBSERVED\n    expires_at: EXPIRES\n    format: " + labelFormatBgpToolsTag + "\n    tag: mobile\n"
	fixture := newSubscriberBuildFixture(t, "64500 192.0.2.0/25 40\n", map[string][]byte{"mobile.csv": mobileTag}, subscriberFixtureCatalogHeader+"label_sources:\n"+source+subscriberFixtureOperators)
	out, err := fixture.augment(t, "out", "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := mmdb.Open(filepath.Join(out, "arin.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if record := lookupSubscriberRecord(t, db, "192.0.2.1"); record["origin_mobile"] != nil {
		t.Fatalf("an unreadable mobile tag list marked %+v", record)
	}
	content, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{}
	if err := json.Unmarshal(content, &manifest); err != nil {
		t.Fatal(err)
	}
	if _, ok := manifest["mobile_asns"]; ok || manifest["mobile_asns_unavailable"] == nil || manifest["origin_mobile_partitions"] != float64(0) {
		t.Fatalf("the manifest does not say the mobile list was unavailable: %+v", manifest)
	}
}
