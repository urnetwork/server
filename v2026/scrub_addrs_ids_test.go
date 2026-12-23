package server

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// An id that ends in hex letters glued to an address: connect does not take
// it for an id while the address follows it, and the address scan takes the
// address away after the ids are hashed, so it went out raw, as
// `/x/<uuid>[scrubbed]` (2026-12-09 second review). The lb's case (warp
// nginx_log_ids_test.go) and its ipv6 and port forms, and an id that a hex
// digit touches. And an id that ends in a decimal digit: its token can too,
// and an ipv4 address glued after a digit reads as part of a number, so it
// stayed raw unless the scan starts one right after a token (scrub_addrs.go
// logIdTokenLength).
var testingIdsGluedToAddresses = []struct {
	id    string
	glued string
	want  string
}{
	{testingGluedUuid, "/x/" + testingGluedUuid + "192.0.2.1", "/x/%s[scrubbed]"},
	{testingGluedUuid, "/x/" + testingGluedUuid + "192.0.2.1:443", "/x/%s[scrubbed]:443"},
	{testingGluedUuid, "peer=" + testingGluedUuid + "2001:db8::1 up", "peer=%s[scrubbed] up"},
	// an id that a hex digit touches (connect log_id_scrub.go): an address
	// glued on before it took its first digits, and a letter left it raw
	{testingGluedUuid, "/x/192.0.2.1" + testingGluedUuid, "/x/[scrubbed]%s"},
	{testingGluedUuid, "/x/a" + testingGluedUuid, "/x/a%s"},
	{testingGluedDigitUuid, "/x/" + testingGluedDigitUuid + "192.0.2.1", "/x/%s[scrubbed]"},
	{testingGluedDigitUuid, "/x/" + testingGluedDigitUuid + "192.0.2.1:443", "/x/%s[scrubbed]:443"},
}

// a synthetic id whose text ends in hex letters, so an ipv4 address glued
// after it starts a new number
const testingGluedUuid = "01234567-89ab-cdef-0123-456789abcdef"

// a synthetic id whose text ends in a decimal digit, as does its token under
// testingLogIdKey in the week of testingGluedWeek, h:2030f77faf03 (the second
// review's case)
const testingGluedDigitUuid = "01234567-89ab-cdef-0123-456789abcde7"

var testingGluedWeek = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func testingGluedUuidTokens(t *testing.T, text string, before time.Time, after time.Time) []string {
	t.Helper()
	return testingLogTokens(connect.LogIdKindId, mustParseTestingId(t, text), before, after)
}

// ScrubLogLine hashes an id glued to an address once the address is gone, in
// a week whose token for the id that ends in a digit ends in a digit too.
func TestScrubLogLineHashesAnIdGluedToAnAddress(t *testing.T) {
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{
		Key:            testingLogIdKey,
		RotationPeriod: connect.DefaultLogIdHashSettings().RotationPeriod,
	})
	if token := string(hasher.Token(connect.LogIdKindId, mustParseTestingId(t, testingGluedDigitUuid), testingGluedWeek)); token != "h:2030f77faf03" {
		t.Fatalf("the digit id's token is %s, which the case's comment does not name", token)
	}
	for _, test := range testingIdsGluedToAddresses {
		got := string(ScrubLogLine(hasher, []byte(test.glued), testingGluedWeek))
		if want := strings.Replace(test.want, "%s", string(hasher.Token(connect.LogIdKindId, mustParseTestingId(t, test.id), testingGluedWeek)), 1); got != want {
			t.Errorf("%q scrubbed to %q, want %q", test.glued, got, want)
		}
	}
}

// The descriptor scrubber does the same: what reaches the descriptor holds
// the id's token and no part of the id or the address.
func TestScrubLoopHashesAnIdGluedToAnAddress(t *testing.T) {
	settings := DefaultLogScrubSettings()
	settings.IdHash.Key = testingLogIdKey
	for _, test := range testingIdsGluedToAddresses {
		before := time.Now()
		var captured bytes.Buffer
		newLogScrubber(settings).forward(strings.NewReader("synthetic "+test.glued+"\n"), &captured)
		after := time.Now()
		for _, part := range testingGluedParts(test.id) {
			if strings.Contains(captured.String(), part) {
				t.Fatalf("%q: %q reached the descriptor: %q", test.glued, part, captured.String())
			}
		}
		found := false
		for _, token := range testingGluedUuidTokens(t, test.id, before, after) {
			if captured.String() == "synthetic "+strings.Replace(test.want, "%s", token, 1)+"\n" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%q scrubbed to %q", test.glued, captured.String())
		}
	}
}

// Parts of a glued case that must not reach the output: the id's first and
// last groups, and the addresses' first bytes.
func testingGluedParts(id string) []string {
	return []string{id[:8], id[len(id)-12:], "192.0.2", "2001:db8"}
}

func mustParseTestingId(t *testing.T, text string) []byte {
	t.Helper()
	id, err := connect.ParseId(text)
	if err != nil {
		t.Fatal(err)
	}
	return id[:]
}
