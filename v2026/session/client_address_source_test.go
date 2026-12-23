package session

import (
	"flag"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The partition must stay closed: the resolver decides every value, so an
// extra child means a branch started deriving a label from request content.
//
// This runs before any resolution, so it catches a deleted init() loop and a
// label added to the const block -- not a branch that starts labelling from
// request content at runtime. TestForwardedUrHeaderIsNotCountedAsPeerAbsent
// is what fails for that; cardinality itself is bounded by the const block.
func TestClientAddressResolutionPartitionIsBounded(t *testing.T) {
	if count := testutil.CollectAndCount(clientAddressResolutionCounter); count != len(clientAddressSources) {
		t.Fatalf("client address resolution series = %d, want %d", count, len(clientAddressSources))
	}
}

func resolutionCounts() map[clientAddressSource]float64 {
	counts := map[clientAddressSource]float64{}
	for _, source := range clientAddressSources {
		counts[source] = testutil.ToFloat64(clientAddressResolutionCounter.WithLabelValues(string(source)))
	}
	return counts
}

// Every assertion below compares deltas, never absolute values: the rest of
// the package moves the same process-global counters. session/ declares no
// t.Parallel, which is what makes a delta well defined.
func TestAbsentUrForwardedHeaderIsCountedAsPeerAbsent(t *testing.T) {
	req := httptest.NewRequest("GET", "/hello", nil)
	req.RemoteAddr = "192.0.2.44:54321"

	before := resolutionCounts()
	got, err := ResolveClientAddress(req)
	if err != nil {
		t.Fatal(err)
	}
	after := resolutionCounts()

	// The resolved address is the contract; instrumentation may not move it.
	if got != "192.0.2.44:54321" {
		t.Fatalf("resolved address = %q, want the socket peer", got)
	}
	assertOnlyDelta(t, before, after, clientAddressSourcePeerAbsent)
}

func TestForwardedUrHeaderIsNotCountedAsPeerAbsent(t *testing.T) {
	req := httptest.NewRequest("POST", "/auth/network-create", nil)
	req.RemoteAddr = "65.49.70.82:52344"
	req.Header.Set("X-UR-Forwarded-For", "173.25.160.143:41001")

	before := resolutionCounts()
	got, err := ResolveClientAddress(req)
	if err != nil {
		t.Fatal(err)
	}
	after := resolutionCounts()

	if got != "173.25.160.143:41001" {
		t.Fatalf("resolved address = %q, want the ingress-supplied client address", got)
	}
	assertOnlyDelta(t, before, after, clientAddressSourceUrHeader)
}

// Each anomalous header shape has its own label, and none of them is
// peer_absent: an ingress that appends, or that interpolates an unresolved
// variable, is a different misconfiguration from one that never sets the
// header, and collapsing them would hide which one an operator has.
func TestAnomalousUrForwardedHeadersAreCountedSeparately(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		source clientAddressSource
	}{
		{"repeated", []string{"173.25.160.143:41001", "173.25.160.144:41002"}, clientAddressSourcePeerRepeated},
		{"empty", []string{""}, clientAddressSourcePeerEmpty},
		{"whitespace", []string{"   "}, clientAddressSourcePeerEmpty},
		{"malformed", []string{"not-an-address"}, clientAddressSourcePeerMalformed},
		{"bare ip", []string{"173.25.160.143"}, clientAddressSourcePeerMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/auth/login", nil)
			req.RemoteAddr = "65.49.70.82:52344"
			for _, value := range test.values {
				req.Header.Add("X-UR-Forwarded-For", value)
			}

			before := resolutionCounts()
			got, err := ResolveClientAddress(req)
			if err != nil {
				t.Fatal(err)
			}
			after := resolutionCounts()

			if got != "65.49.70.82:52344" {
				t.Fatalf("resolved address = %q, want the socket peer", got)
			}
			assertOnlyDelta(t, before, after, test.source)
		})
	}
}

// The session built by the HTTP entry point carries the same address, and one
// request counts exactly once wherever it enters.
func TestClientSessionFromRequestCountsOnce(t *testing.T) {
	req := httptest.NewRequest("GET", "/hello", nil)
	req.RemoteAddr = "192.0.2.44:54321"

	before := resolutionCounts()
	clientSession, err := NewClientSessionFromRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Cancel()
	after := resolutionCounts()

	if clientSession.ClientAddress != "192.0.2.44:54321" {
		t.Fatalf("session client address = %q, want the socket peer", clientSession.ClientAddress)
	}
	assertOnlyDelta(t, before, after, clientAddressSourcePeerAbsent)
}

// An unparseable peer resolves no address, so it joins no partition.
func TestUnresolvableRemoteAddressCountsNothing(t *testing.T) {
	req := httptest.NewRequest("GET", "/hello", nil)
	req.RemoteAddr = "not-an-address"

	before := resolutionCounts()
	if _, err := ResolveClientAddress(req); err == nil {
		t.Fatal("expected an unparseable remote address to fail")
	}
	after := resolutionCounts()

	for _, source := range clientAddressSources {
		if after[source] != before[source] {
			t.Fatalf("source %s moved by %v on an unresolved address, want 0", source, after[source]-before[source])
		}
	}
}

func assertOnlyDelta(t *testing.T, before map[clientAddressSource]float64, after map[clientAddressSource]float64, want clientAddressSource) {
	t.Helper()
	for _, source := range clientAddressSources {
		delta := after[source] - before[source]
		expected := float64(0)
		if source == want {
			expected = 1
		}
		if delta != expected {
			t.Errorf("source %s moved by %v, want %v", source, delta, expected)
		}
	}
}

// The resolver's lines name the header and never the peer: behind the lb the
// peer is the ingress, but a direct request's peer is the client (owner
// 2026-12-01: no logs, full stop). Each branch that logs is driven: the absent
// header (a V(1) line), a repeated header and a malformed one.
func TestClientAddressLinesNameNoPeer(t *testing.T) {
	var lines []string
	record := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	infof, errorf := clientAddressInfof, clientAddressErrorf
	clientAddressInfof, clientAddressErrorf = record, record
	defer func() {
		clientAddressInfof, clientAddressErrorf = infof, errorf
	}()
	verbosity := flag.Lookup("v")
	if verbosity == nil {
		t.Fatal("glog's -v flag is not registered")
	}
	previous := verbosity.Value.String()
	if err := verbosity.Value.Set("1"); err != nil {
		t.Fatal(err)
	}
	defer verbosity.Value.Set(previous)

	for _, values := range [][]string{
		nil,
		{"173.25.160.143:41001", "173.25.160.144:41002"},
		{"not-an-address"},
	} {
		req := httptest.NewRequest("GET", "/hello", nil)
		req.RemoteAddr = "192.0.2.44:54321"
		for _, value := range values {
			req.Header.Add("X-UR-Forwarded-For", value)
		}
		if _, err := ResolveClientAddress(req); err != nil {
			t.Fatal(err)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %q, want one for each of the three branches", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "X-UR-Forwarded-For") {
			t.Errorf("line %q does not name the header", line)
		}
		for _, value := range []string{"192.0.2.44", "54321", "173.25.160.143", "173.25.160.144", "not-an-address"} {
			if strings.Contains(line, value) {
				t.Errorf("line %q holds %q", line, value)
			}
		}
	}
}
