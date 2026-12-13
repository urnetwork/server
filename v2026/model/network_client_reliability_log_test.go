package model

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A rollup that drops a malformed reliability field logs why and nothing of
// the field: a field holds the client address hash and the network and client
// ids, and a malformed id can still be most of one. The lines printed the
// field, ids and all (2026-12-09 review). Every field here is dropped before
// the database is reached.
func TestReliabilityRollupLogsNoMalformedField(t *testing.T) {
	addressHash := strings.Repeat("5a", 32)
	networkId := server.NewId()
	clientId := server.NewId()
	// a packed field whose counter index is out of range
	packed := strings.Repeat("\x5a", 32) + string(networkId.Bytes()) + string(clientId.Bytes()) + "\xff"
	nearNetworkId := networkId.String()[:35] + "z"
	nearClientId := clientId.String()[:35] + "z"
	fields := map[string]string{
		packed: "1",
		addressHash + ":" + networkId.String() + ":" + clientId.String():              "1",
		addressHash + ":" + networkId.String() + ":" + clientId.String() + ":x":       "1",
		addressHash + ":" + networkId.String() + ":" + clientId.String() + ":0":       "not a count",
		addressHash + ":" + nearNetworkId + ":" + clientId.String() + ":1":            "1",
		addressHash + ":" + networkId.String() + ":" + nearClientId + ":2":            "1",
		addressHash[:63] + "z:" + networkId.String() + ":" + clientId.String() + ":3": "1",
	}
	output := captureStderr(t, func() {
		upsertClientReliabilityStatsBlock(context.Background(), 1, fields)
	})
	for _, want := range []string{
		"[ncr]rollup drop malformed packed field\n",
		"[ncr]rollup drop malformed field\n",
		"[ncr]rollup drop malformed count \"not a count\"\n",
		"[ncr]rollup drop malformed network id\n",
		"[ncr]rollup drop malformed client id\n",
		"[ncr]rollup drop malformed client address hash\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the rollup did not log %q: %q", want, output)
		}
	}
	for _, part := range []string{
		networkId.String(),
		clientId.String(),
		networkId.String()[:35],
		clientId.String()[:35],
		hex.EncodeToString(networkId.Bytes()),
		hex.EncodeToString(clientId.Bytes()),
		addressHash[:16],
	} {
		if strings.Contains(output, part) {
			t.Fatalf("the rollup's log holds part of a field (%q): %q", part, output)
		}
	}
}
