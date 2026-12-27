//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the close says of an alarm beyond its kind: the repo, the peer that showed it and the two heads it holds against
// each other, so that a finding names what disagreed and not only that something did.

package sidecare2e

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Ends a pattern that states an alarm by what it says of itself, whatever repo and peer caseAlarmWords names after that.
const caseAlarmEnd = `( repo \S+)?( peer \S+)?$`

// What an alarm says of itself: why it fired, whichever of an event's fields holds that. A pattern can state the one
// reason a case causes only if the text names it.
func caseAlarmSaid(reasons ...string) string {
	said := slices.DeleteFunc(slices.Clone(reasons), func(reason string) bool { return reason == "" })
	return strings.Join(said, " ")
}

// An alarm's words: what it says of itself, then of which repo and by which peer, "" for none, and its evidence.
func caseAlarmWords(said string, repoId string, peerId string, evidence [2][]byte) string {
	words := []string{}
	if said = strings.TrimSpace(said); said != "" {
		words = append(words, said)
	}
	if repoId != "" {
		words = append(words, "repo "+repoId)
	}
	if peerId != "" {
		words = append(words, "peer "+peerId)
	}
	if len(evidence[0]) != 0 || len(evidence[1]) != 0 {
		words = append(words, "held "+caseHeadWords(evidence[0]), "shown "+caseHeadWords(evidence[1]))
	}
	return strings.Join(words, " ")
}

// A head_alarm's evidence, an AuthPin or a RefHead: its version, 0 where the wire leaves it out, and the start of its
// chain value. Other evidence is its length.
func caseHeadWords(evidence []byte) string {
	if len(evidence) == 0 {
		return "nothing"
	}
	version, chain := uint64(0), []byte(nil)
	for rest := evidence; 0 < len(rest); {
		_, wireType, tagByteCount := protowire.ConsumeTag(rest)
		if tagByteCount < 0 {
			return fmt.Sprintf("%d bytes", len(evidence))
		}
		rest = rest[tagByteCount:]
		byteCount := 0
		switch wireType {
		case protowire.VarintType:
			version, byteCount = protowire.ConsumeVarint(rest)
		case protowire.BytesType:
			var value []byte
			if value, byteCount = protowire.ConsumeBytes(rest); len(value) == 32 {
				chain = value
			}
		default:
			byteCount = -1
		}
		if byteCount < 0 {
			return fmt.Sprintf("%d bytes", len(evidence))
		}
		rest = rest[byteCount:]
	}
	if chain == nil {
		return fmt.Sprintf("%d bytes", len(evidence))
	}
	return fmt.Sprintf("v%d %x", version, chain[:4])
}

// Both kinds of head read as their version and chain, a head at version 0 included, and what is neither as its length.
func TestE2eCaseCloseSaysWhichHeadsAnAlarmHolds(t *testing.T) {
	id, chain := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{0xab}, 32)
	encode := func(message proto.Message) []byte {
		encoded, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	for _, check := range []struct {
		evidence []byte
		words    string
	}{
		{evidence: encode(&protocol.RefHead{RepoId: id, RefId: id, Version: 12, Chain: chain}), words: "v12 abababab"},
		{evidence: encode(&protocol.RefHead{RepoId: id, RefId: id, Chain: make([]byte, 32)}), words: "v0 00000000"},
		{evidence: encode(&bridge.AuthPin{Version: 3, Chain: chain}), words: "v3 abababab"},
		{evidence: []byte("no head"), words: "7 bytes"},
		{evidence: nil, words: "nothing"},
	} {
		if words := caseHeadWords(check.evidence); words != check.words {
			t.Errorf("%x reads %q, not %q", check.evidence, words, check.words)
		}
	}
	said := caseAlarmWords(" fork", "r", "", [2][]byte{encode(&bridge.AuthPin{Version: 3, Chain: chain}), nil})
	if said != "fork repo r held v3 abababab shown nothing" {
		t.Errorf("an alarm reads %q", said)
	}
	if said := caseAlarmWords(" ", "", "", [2][]byte{}); said != "" {
		t.Errorf("an alarm with nothing to say reads %q", said)
	}
	if said := caseAlarmSaid("", "listed", "", "other"); said != "listed other" {
		t.Errorf("an alarm says %q of itself", said)
	}
	stated := regexp.MustCompile("^record_alarm path_rule" + caseAlarmEnd)
	for said, matches := range map[string]bool{
		"record_alarm path_rule":                         true,
		"record_alarm path_rule repo r peer p":           true,
		"record_alarm path_rule peer p":                  true,
		"record_alarm path_rule_other repo r peer p":     false,
		"record_alarm path_rule repo r held v3 shown v4": false,
		"another alarm: record_alarm path_rule repo r":   false,
	} {
		if stated.MatchString(said) != matches {
			t.Errorf("%q matches the pattern: %t", said, !matches)
		}
	}
}
