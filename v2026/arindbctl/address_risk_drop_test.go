package main

import (
	"fmt"
	"strings"
	"testing"
)

// DROP is one JSON object per network and a final metadata object; the record
// count binds the networks read, so truncation and appended objects fail.
func TestSpamhausDropListParsesNetworksAgainstItsMetadata(t *testing.T) {
	list := `{"cidr":"203.0.113.96/28","sblid":"SBL000001","rir":"ripencc"}
{"cidr":"198.51.100.0/24","sblid":"SBL000002","rir":"arin"}
` + spamhausDropFixtureMetadata(2) + "\n"
	entries, err := readAddressRiskList(t.Context(), "spamhaus-drop-json", strings.NewReader(list))
	if err != nil || fmt.Sprint(entries) != "[203.0.113.96/28 198.51.100.0/24]" {
		t.Fatalf("DROP networks: %v %v", entries, err)
	}
	for name, body := range map[string]string{
		"truncated before the metadata": `{"cidr":"203.0.113.96/28","sblid":"SBL000001","rir":"ripencc"}` + "\n",
		"record count mismatch":         `{"cidr":"203.0.113.96/28","sblid":"SBL000001","rir":"ripencc"}` + "\n" + spamhausDropFixtureMetadata(2) + "\n",
		"object after the metadata":     spamhausDropFixtureMetadata(0) + "\n" + `{"cidr":"203.0.113.96/28"}` + "\n",
		"unknown object":                `{"asn":64500}` + "\n" + spamhausDropFixtureMetadata(0) + "\n",
		"malformed network":             `{"cidr":"203.0.113.96/33"}` + "\n" + spamhausDropFixtureMetadata(1) + "\n",
		"no networks":                   spamhausDropFixtureMetadata(0) + "\n",
	} {
		if _, err := readAddressRiskList(t.Context(), "spamhaus-drop-json", strings.NewReader(body)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
