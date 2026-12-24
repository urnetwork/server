// A URL load's stored evidence carries the DNS phase its tunnel's resolver
// recorded, whole stack: egresshealth over the tunnel's HTTP client.
package providertunnel

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// One URL turn over resolver, as the taskworker runs it, and the evidence it
// submits as the operator ingest reads it.
func dnsEvidenceTestTurn(t *testing.T, resolver *providerUrlResolver) (*egresshealth.Result, map[string]any) {
	t.Helper()
	client := httpClientOverDialerWithResolver(nil, resolver, map[string][]string{dnsTestHost: {"synthetic-pin"}}, nil, time.Minute)
	defer client.CloseIdleConnections()
	result, err := egresshealth.Check(t.Context(), client, egresshealth.Options{
		UrlProbe: true, LoadAttempts: 1, Concurrency: 1, PerRequestTimeout: 10 * time.Second,
		ColdStartTimeout: 10 * time.Second, Budget: time.Minute,
		Destinations: []egresshealth.Destination{{Name: "synthetic", Class: egresshealth.ClassSite, Url: "https://" + dnsTestHost + "/"}},
	})
	if err != nil || result == nil || len(result.Checks) != 1 || result.UrlProbeEvidence == nil {
		t.Fatalf("no URL turn: result=%+v err=%v", result, err)
	}
	if err := result.UrlProbeEvidence.ValidateOutcome(result.OkCount, result.Total, result.TlsAuthenticationFailure); err != nil {
		t.Fatalf("evidence refused: %v", err)
	}
	encoded, err := json.Marshal(result.UrlProbeEvidence)
	if err != nil {
		t.Fatal(err)
	}
	evidence := map[string]any{}
	if err := json.Unmarshal(encoded, &evidence); err != nil {
		t.Fatal(err)
	}
	return result, evidence
}

func dnsEvidenceTestJson(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The evidence of a load whose first lookup times out and whose second
// answers says that it took two waves, where dns_ms alone said 2.5 s.
func TestUrlProbeEvidenceRecordsTheWavesOfItsDnsPhase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queries := 0
		_, evidence := dnsEvidenceTestTurn(t, &providerUrlResolver{
			query: func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
				queries++
				if queries == 1 {
					<-ctx.Done()
					return nil, false
				}
				return []netip.Addr{netip.MustParseAddr("192.0.2.80")}, true
			},
			dial: func(context.Context, string, string, []netip.Addr) (net.Conn, error) {
				return nil, errors.New("synthetic target socket refused")
			},
			publicAddress: func(netip.Addr, int) bool { return true },
		})
		if queries != 2 {
			t.Fatalf("%d lookups, want 2", queries)
		}
		dns, recorded := evidence["dns"]
		if !recorded {
			t.Fatalf("URL evidence records no DNS phase: %s", dnsEvidenceTestJson(t, evidence))
		}
		if got, want := dnsEvidenceTestJson(t, dns), `{"outcome":"answer","resolver":"unattributed","tried":0,"waves":2}`; got != want {
			t.Fatalf("DNS evidence %s, want %s", got, want)
		}
	})
}

// The evidence of a load nothing answers names the resolver servers tried and
// how far each got: the DNS timeout the URL probe could not explain.
func TestUrlProbeEvidenceNamesTheResolverServersOfATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		result, evidence := dnsEvidenceTestTurn(t, path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			for _, server := range []netip.AddrPort{dnsTestServerA, dnsTestServerB, dnsTestServerC} {
				path.sendSegment(server, dnsTestSyn, 0, false)
			}
			<-time.After(50 * time.Millisecond)
			path.returnSegment(dnsTestServerB, dnsTestSyn|dnsTestAck, 0)
			<-ctx.Done()
			return nil, false
		}))
		if stage := result.Checks[0].FailureStage; stage != "dial_dns" {
			t.Fatalf("failure stage %s", stage)
		}
		want := `{"attempts":[` +
			`{"ms":2500,"outcome":"timeout","servers":["192.0.2.53","203.0.113.53"],"stage":"connect","start_ms":0},` +
			`{"ms":2500,"outcome":"timeout","servers":["198.51.100.53"],"stage":"response","start_ms":0}],` +
			`"outcome":"timeout","tried":3,"waves":2}`
		if got := dnsEvidenceTestJson(t, evidence["dns"]); got != want {
			t.Fatalf("DNS evidence\n got %s\nwant %s", got, want)
		}
	})
}

// The evidence of a load another server answers lists the one that answered
// and the one its connection never reached; the ones beaten once connected
// are counted alone.
func TestUrlProbeEvidenceNamesTheAnsweringServerAndTheUnreachedOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		_, evidence := dnsEvidenceTestTurn(t, path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			path.sendSegment(dnsTestServerC, dnsTestSyn, 0, false)
			path.returnSegment(dnsTestServerC, dnsTestSyn|dnsTestAck, 0)
			path.connectAndReply(dnsTestServerB, 30*time.Millisecond)
			path.answer(path.answers, dnsTestServerB, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		}))
		want := `{"attempts":[{"ms":60,"outcome":"beaten","servers":["192.0.2.53"],"stage":"connect","start_ms":0}],` +
			`"ms":60,"outcome":"answer","resolver":"198.51.100.53","tried":3,"waves":1}`
		if got := dnsEvidenceTestJson(t, evidence["dns"]); got != want {
			t.Fatalf("DNS evidence\n got %s\nwant %s", got, want)
		}
	})
}
