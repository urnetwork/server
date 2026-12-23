package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
)

// The ingest decodes a run strictly, so a field it does not know refuses the
// whole run. This api knows the DNS phases every leg of a URL run may carry,
// as the prober's client writes them; and it refuses a field no release knows
// with the answer that client reads as a body that could not be decoded
// (ingest.Client.SubmitEgressHealth), which is how a prober deployed ahead of
// its api keeps its runs.
func TestProviderEgressHealthBodyAcceptsTheDnsPhasesOfEveryLeg(t *testing.T) {
	dns := func(resolver string) *egresshealth.UrlProbeDnsEvidence {
		return &egresshealth.UrlProbeDnsEvidence{
			Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: resolver, Plain: true, StartMillis: 2600, Millis: 40, Waves: 2, Tried: 5,
			Attempts: []egresshealth.UrlProbeDnsAttempts{
				{Servers: []string{"192.0.2.53", "203.0.113.53"}, Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, StartMillis: 250, Millis: 2250},
				{Servers: []string{"198.51.100.53"}, Plain: true, Wave: 1, Outcome: qualityprobe.UrlDnsAttemptReset, Stage: qualityprobe.UrlDnsStageResponse, StartMillis: 2600, Millis: 12},
			},
		}
	}
	evidence := &egresshealth.UrlProbeEvidence{
		Dns:  dns("198.51.100.1"),
		H3:   &egresshealth.UrlProbeH3Evidence{Dns: dns("198.51.100.2")},
		Ipv6: &egresshealth.UrlProbeIpv6Evidence{Dns: dns("198.51.100.3"), H3: &egresshealth.UrlProbeH3Evidence{Dns: dns("198.51.100.4")}},
	}
	encoded, err := json.Marshal(ingest.NewEgressHealthSubmission(server.NewId().String(), &egresshealth.Result{Total: 1, UrlProbeEvidence: evidence}))
	if err != nil {
		t.Fatal(err)
	}
	read := func(body []byte) (*SubmitProviderEgressHealthArgs, *httptest.ResponseRecorder, bool) {
		recorder := httptest.NewRecorder()
		var args SubmitProviderEgressHealthArgs
		ok := readStrictOperatorRequestBody(recorder, httptest.NewRequest(http.MethodPost, "/network/provider-egress-health", bytes.NewReader(body)), &args)
		return &args, recorder, ok
	}
	args, recorder, ok := read(encoded)
	if !ok {
		t.Fatalf("the strict body refused the DNS phases: %d %s", recorder.Code, recorder.Body.String())
	}
	decoded, err := json.Marshal(args.UrlProbeEvidence)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, want) || args.UrlProbeEvidence.Ipv6.H3.Dns.Resolver != "198.51.100.4" || args.UrlProbeEvidence.Dns.Attempts[0].Servers[1] != "203.0.113.53" {
		t.Fatalf("decoded evidence\n got %s\nwant %s", decoded, want)
	}

	_, recorder, ok = read(bytes.Replace(encoded, []byte(`"dns":`), []byte(`"dns_synthetic":`), 1))
	if ok || recorder.Code != http.StatusBadRequest || strings.TrimSpace(recorder.Body.String()) != "Bad request" {
		t.Fatalf("a field no release knows is answered %t %d %q", ok, recorder.Code, recorder.Body.String())
	}
}
