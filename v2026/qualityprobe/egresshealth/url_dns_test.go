// The DNS phase of each URL leg reaches the load's evidence from the leg's own
// request, whatever the leg's outcome, and can never cost that outcome.
package egresshealth

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe"
)

// A leg whose transport's resolver records phase before inner answers.
func dnsTestLeg(phase qualityprobe.UrlDnsPhase, inner http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		qualityprobe.UrlDnsRecorderOf(request.Context()).Record(phase)
		return inner.RoundTrip(request)
	})
}

// A phase answered by server.
func dnsTestAnswered(server string) qualityprobe.UrlDnsPhase {
	return qualityprobe.UrlDnsPhase{
		Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: server, Waves: 1,
		Attempts: []qualityprobe.UrlDnsAttempt{{Server: server, Outcome: qualityprobe.UrlDnsAttemptAnswer, Start: 250 * time.Millisecond, Elapsed: 40600 * time.Microsecond}},
	}
}

// Each leg's evidence carries the DNS phase of its own request, and the
// load's check the whole of it, which the metrics read.
func TestUrlProbeDnsEvidenceIsEachLegsOwn(t *testing.T) {
	phases := []qualityprobe.UrlDnsPhase{
		dnsTestAnswered("192.0.2.53"), dnsTestAnswered("198.51.100.53"), dnsTestAnswered("203.0.113.53"), dnsTestAnswered("2001:db8::53"),
	}
	result := familyTestCheck(t, familyTestPath(
		dnsTestLeg(phases[0], familyTestContent()), dnsTestLeg(phases[1], familyTestContent()),
		dnsTestLeg(phases[2], familyTestContent()), dnsTestLeg(phases[3], familyTestContent()),
	), familyTestDualCatalog, IpFamilyDualstack, false)
	if result.OkCount != 1 {
		t.Fatalf("the load did not pass: %+v", result.Checks)
	}
	check, evidence := result.Checks[0], result.UrlProbeEvidence
	for i, leg := range []struct {
		name     string
		check    *qualityprobe.UrlDnsPhase
		evidence *UrlProbeDnsEvidence
	}{
		{name: "IPv4 HTTPS", check: check.Dns, evidence: evidence.Dns},
		{name: "IPv6 HTTPS", check: check.Ipv6.Dns, evidence: evidence.Ipv6.Dns},
		{name: "IPv4 HTTP/3", check: check.H3.Dns, evidence: evidence.H3.Dns},
		{name: "IPv6 HTTP/3", check: check.Ipv6.H3.Dns, evidence: evidence.Ipv6.H3.Dns},
	} {
		if leg.check == nil || !reflect.DeepEqual(*leg.check, phases[i]) {
			t.Errorf("%s leg checked %+v, want %+v", leg.name, leg.check, phases[i])
		}
		if want := (&UrlProbeDnsEvidence{Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: phases[i].Resolver, StartMillis: 250, Millis: 41, Waves: 1, Tried: 1}); !reflect.DeepEqual(leg.evidence, want) {
			t.Errorf("%s leg's evidence %+v, want %+v", leg.name, leg.evidence, want)
		}
	}
}

// A load that fails at DNS is the one the evidence is for; a transport that
// records no phase leaves the document as it was.
func TestUrlProbeDnsEvidenceOfAFailedAndOfAnUnrecordedLoad(t *testing.T) {
	failed := qualityprobe.UrlDnsPhase{
		Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1,
		Attempts: []qualityprobe.UrlDnsAttempt{
			{Server: "192.0.2.53", Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Start: 250100 * time.Microsecond, Elapsed: 4749900 * time.Microsecond},
			{Server: "198.51.100.53", Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Start: 250300 * time.Microsecond, Elapsed: 4749700 * time.Microsecond},
			{Server: "203.0.113.53", Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageResponse, Start: 250400 * time.Microsecond, Elapsed: 4749600 * time.Microsecond},
		},
	}
	result := familyTestCheck(t, familyTestPath(dnsTestLeg(failed, familyTestFails("dial_dns")), nil, nil, nil), familyTestIpv4Catalog, IpFamilyV4Only, false)
	encoded, err := json.Marshal(result.UrlProbeEvidence.Dns)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"outcome":"timeout","waves":1,"tried":3,"attempts":[` +
		`{"servers":["192.0.2.53","198.51.100.53"],"outcome":"timeout","stage":"connect","start_ms":250,"ms":4750},` +
		`{"servers":["203.0.113.53"],"outcome":"timeout","stage":"response","start_ms":250,"ms":4750}]}`
	if result.OkCount != 0 || result.UrlProbeEvidence.FailureStage != "dial_dns" || string(encoded) != want {
		t.Fatalf("failed load's DNS evidence %s, want %s", encoded, want)
	}
	result = familyTestCheck(t, familyTestPath(familyTestContent(), nil, familyTestContent(), nil), familyTestIpv4Catalog, IpFamilyV4Only, false)
	encoded, err = json.Marshal(result.UrlProbeEvidence)
	if err != nil {
		t.Fatal(err)
	}
	if result.Checks[0].Dns != nil || result.UrlProbeEvidence.HasDns() || strings.Contains(string(encoded), `"dns"`) {
		t.Fatalf("an unrecorded load's evidence changed: %s", encoded)
	}
}

// Every hop of a redirect resolves its own host, and the evidence is the
// final hop's, as the rest of it is.
func TestUrlProbeDnsEvidenceIsTheFinalHops(t *testing.T) {
	result := familyTestCheck(t, familyTestPath(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/" {
			qualityprobe.UrlDnsRecorderOf(request.Context()).Record(dnsTestAnswered("192.0.2.53"))
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"/final"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		qualityprobe.UrlDnsRecorderOf(request.Context()).Record(dnsTestAnswered("198.51.100.53"))
		return familyTestContent().RoundTrip(request)
	}), nil, familyTestContent(), nil), familyTestIpv4Catalog, IpFamilyV4Only, false)
	if dns := result.UrlProbeEvidence.Dns; result.UrlProbeEvidence.RedirectCount != 1 || dns == nil || dns.Resolver != "198.51.100.53" {
		t.Fatalf("a redirected load's DNS evidence %+v", dns)
	}
}

// The evidence names the server that answered apart, and lists the others but
// the ones beaten once they had connected, which it counts. Those that ended
// alike are together, and those that differ in anything are not.
func TestUrlProbeDnsEvidenceListsTheServersThatEndedAlikeTogether(t *testing.T) {
	attempt := func(server string, outcome string, stage string) qualityprobe.UrlDnsAttempt {
		return qualityprobe.UrlDnsAttempt{Server: server, Outcome: outcome, Stage: stage, Start: time.Second, Elapsed: time.Millisecond}
	}
	answer := attempt("192.0.2.53", qualityprobe.UrlDnsAttemptAnswer, "")
	answer.Plain, answer.Elapsed = true, 35*time.Millisecond
	connecting := func(server string) qualityprobe.UrlDnsAttempt {
		return attempt(server, qualityprobe.UrlDnsAttemptTimeout, qualityprobe.UrlDnsStageConnect)
	}
	plain, wave, start, elapsed := connecting("192.0.2.71"), connecting("192.0.2.72"), connecting("192.0.2.73"), connecting("192.0.2.74")
	plain.Plain, wave.Wave, start.Start, elapsed.Elapsed = true, 1, 2*time.Second, 2*time.Millisecond
	evidence := urlProbeDnsEvidenceOf(&qualityprobe.UrlDnsPhase{
		Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: "192.0.2.53", Waves: 2,
		Attempts: []qualityprobe.UrlDnsAttempt{
			connecting("192.0.2.60"), answer,
			attempt("192.0.2.54", qualityprobe.UrlDnsAttemptBeaten, qualityprobe.UrlDnsStageAnswer),
			attempt("192.0.2.55", qualityprobe.UrlDnsAttemptBeaten, qualityprobe.UrlDnsStageResponse),
			attempt("192.0.2.56", qualityprobe.UrlDnsAttemptBeaten, qualityprobe.UrlDnsStageConnect),
			connecting("192.0.2.61"),
			attempt("192.0.2.57", qualityprobe.UrlDnsAttemptReset, qualityprobe.UrlDnsStageConnect),
			attempt("192.0.2.58", qualityprobe.UrlDnsAttemptUnsent, ""),
			attempt("192.0.2.59", qualityprobe.UrlDnsAttemptTimeout, qualityprobe.UrlDnsStageAnswer),
			plain, wave, start, elapsed,
			// an answer the phase did not use
			attempt("192.0.2.75", qualityprobe.UrlDnsAttemptAnswer, ""),
		},
	})
	encoded, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"outcome":"answer","resolver":"192.0.2.53","plain":true,"start_ms":1000,"ms":35,"waves":2,"tried":14,"attempts":[` +
		`{"servers":["192.0.2.60","192.0.2.61"],"outcome":"timeout","stage":"connect","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.56"],"outcome":"beaten","stage":"connect","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.57"],"outcome":"reset","stage":"connect","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.58"],"outcome":"unsent","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.59"],"outcome":"timeout","stage":"answer","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.71"],"plain":true,"outcome":"timeout","stage":"connect","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.72"],"wave":1,"outcome":"timeout","stage":"connect","start_ms":1000,"ms":1},` +
		`{"servers":["192.0.2.73"],"outcome":"timeout","stage":"connect","start_ms":2000,"ms":1},` +
		`{"servers":["192.0.2.74"],"outcome":"timeout","stage":"connect","start_ms":1000,"ms":2},` +
		`{"servers":["192.0.2.75"],"outcome":"answer","start_ms":1000,"ms":1}]}`
	if string(encoded) != want {
		t.Fatalf("DNS evidence\n got %s\nwant %s", encoded, want)
	}
	if err := evidence.validate("synthetic"); err != nil {
		t.Fatal(err)
	}
}

// No phase a transport may record has its evidence refused, which would cost
// the outcome it is beside.
func TestUrlProbeDnsEvidenceOfAnyPhaseIsValid(t *testing.T) {
	long := strings.Repeat("x", 4096)
	many := qualityprobe.UrlDnsPhase{Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1 << 20}
	for range 1000 {
		many.Attempts = append(many.Attempts, qualityprobe.UrlDnsAttempt{Server: "2001:db8::53", Outcome: qualityprobe.UrlDnsAttemptTimeout, Wave: 1 << 20, Elapsed: math.MaxInt64})
	}
	for i, phase := range []*qualityprobe.UrlDnsPhase{
		nil,
		{},
		{Outcome: qualityprobe.UrlDnsOutcomeTimeout},
		{Outcome: long, Resolver: long, Waves: -1},
		{Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: "resolver.example", Attempts: []qualityprobe.UrlDnsAttempt{
			{}, {Server: "resolver.example", Outcome: qualityprobe.UrlDnsAttemptAnswer, Elapsed: math.MinInt64}, {Server: "resolver.example", Outcome: long}, {Server: "fe80::1%" + long, Outcome: qualityprobe.UrlDnsAttemptReset},
			{Server: "192.0.2.53", Outcome: long, Stage: long, Wave: -1, Start: -time.Second, Elapsed: math.MinInt64},
		}},
		&many,
	} {
		evidence := urlProbeDnsEvidenceOf(phase)
		if err := evidence.validate("synthetic"); err != nil {
			t.Errorf("phase %d: its evidence is refused: %v", i, err)
		}
		if (evidence == nil) != (phase == nil || phase.Outcome == "") {
			t.Errorf("phase %d: evidence %+v", i, evidence)
		}
	}
	if evidence := urlProbeDnsEvidenceOf(&many); len(evidence.Attempts) != 1 || len(evidence.Attempts[0].Servers) != urlProbeDnsMaxServers ||
		evidence.Tried != urlProbeDnsMaxServers || evidence.Waves != urlProbeDnsMaxWaves {
		t.Fatalf("unbounded evidence: %+v", evidence)
	}
}

// Evidence outside the bounds is refused in every leg, a resolver server
// named by other than an address with it.
func TestUrlProbeDnsEvidenceValidation(t *testing.T) {
	valid := func() *UrlProbeDnsEvidence {
		return &UrlProbeDnsEvidence{Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1, Tried: 2, Attempts: []UrlProbeDnsAttempts{
			{Servers: []string{"192.0.2.53"}, Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Millis: 5000},
			{Servers: []string{"2001:db8::53"}, Outcome: qualityprobe.UrlDnsAttemptUnsent},
		}}
	}
	load := func() *UrlProbeEvidence {
		return familyTestCheck(t, familyTestPath(familyTestContent(), familyTestContent(), familyTestContent(), familyTestContent()),
			familyTestDualCatalog, IpFamilyDualstack, false).UrlProbeEvidence
	}
	legs := map[string]func(evidence *UrlProbeEvidence, dns *UrlProbeDnsEvidence){
		"IPv4 HTTPS":  func(evidence *UrlProbeEvidence, dns *UrlProbeDnsEvidence) { evidence.Dns = dns },
		"IPv4 HTTP/3": func(evidence *UrlProbeEvidence, dns *UrlProbeDnsEvidence) { evidence.H3.Dns = dns },
		"IPv6 HTTPS":  func(evidence *UrlProbeEvidence, dns *UrlProbeDnsEvidence) { evidence.Ipv6.Dns = dns },
		"IPv6 HTTP/3": func(evidence *UrlProbeEvidence, dns *UrlProbeDnsEvidence) { evidence.Ipv6.H3.Dns = dns },
	}
	long := strings.Repeat("x", urlProbeDnsMaxTokenLength+1)
	for legName, set := range legs {
		evidence := load()
		set(evidence, valid())
		if err := evidence.Validate(); err != nil {
			t.Errorf("%s: valid DNS evidence refused: %v", legName, err)
		}
		for name, change := range map[string]func(dns *UrlProbeDnsEvidence){
			"no outcome":             func(dns *UrlProbeDnsEvidence) { dns.Outcome = "" },
			"long outcome":           func(dns *UrlProbeDnsEvidence) { dns.Outcome = long },
			"long resolver":          func(dns *UrlProbeDnsEvidence) { dns.Resolver = long },
			"negative start":         func(dns *UrlProbeDnsEvidence) { dns.StartMillis = -1 },
			"negative time":          func(dns *UrlProbeDnsEvidence) { dns.Millis = -1 },
			"negative waves":         func(dns *UrlProbeDnsEvidence) { dns.Waves = -1 },
			"too many waves":         func(dns *UrlProbeDnsEvidence) { dns.Waves = urlProbeDnsMaxWaves + 1 },
			"negative tried":         func(dns *UrlProbeDnsEvidence) { dns.Attempts, dns.Tried = nil, -1 },
			"fewer tried":            func(dns *UrlProbeDnsEvidence) { dns.Tried = 1 },
			"too many tried":         func(dns *UrlProbeDnsEvidence) { dns.Tried = urlProbeDnsMaxServers + 1 },
			"a server by name":       func(dns *UrlProbeDnsEvidence) { dns.Attempts[1].Servers[0] = "resolver.example" },
			"an empty server":        func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Servers[0] = "" },
			"a long server":          func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Servers[0] = "fe80::1%" + long },
			"no servers":             func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Servers = nil },
			"no attempt outcome":     func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Outcome = "" },
			"long attempt outcome":   func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Outcome = long },
			"long stage":             func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Stage = long },
			"negative wave":          func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Wave = -1 },
			"too late a wave":        func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].Wave = urlProbeDnsMaxWaves + 1 },
			"negative attempt":       func(dns *UrlProbeDnsEvidence) { dns.Attempts[1].Millis = -1 },
			"negative attempt start": func(dns *UrlProbeDnsEvidence) { dns.Attempts[0].StartMillis = -1 },
		} {
			dns := valid()
			change(dns)
			evidence := load()
			set(evidence, dns)
			if err := evidence.Validate(); err == nil {
				t.Errorf("%s: DNS evidence with %s is taken", legName, name)
			}
		}
	}
}

// A server that predates the DNS phases is sent the document it always was,
// and the evidence itself keeps them.
func TestUrlProbeEvidenceWithoutDns(t *testing.T) {
	load := func(legs ...qualityprobe.UrlDnsPhase) *UrlProbeEvidence {
		transports := []http.RoundTripper{familyTestContent(), familyTestContent(), familyTestContent(), familyTestContent()}
		for i, phase := range legs {
			if phase.Outcome != "" {
				transports[i] = dnsTestLeg(phase, transports[i])
			}
		}
		return familyTestCheck(t, familyTestPath(transports[0], transports[1], transports[2], transports[3]), familyTestDualCatalog, IpFamilyDualstack, false).UrlProbeEvidence
	}
	var none *UrlProbeEvidence
	if none.HasDns() || none.WithoutDns() != nil {
		t.Fatal("no evidence has DNS phases")
	}
	if plain := load(); plain.HasDns() || plain.WithoutDns() != plain {
		t.Fatal("evidence without DNS phases is not itself")
	}
	none1 := qualityprobe.UrlDnsPhase{}
	answered := dnsTestAnswered("192.0.2.53")
	for i, evidence := range []*UrlProbeEvidence{
		load(answered), load(none1, answered), load(none1, none1, answered), load(none1, none1, none1, answered), load(answered, answered, answered, answered),
	} {
		before, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		without := evidence.WithoutDns()
		encoded, err := json.Marshal(without)
		if err != nil {
			t.Fatal(err)
		}
		if after, err := json.Marshal(evidence); err != nil || string(after) != string(before) {
			t.Errorf("load %d: the evidence lost its DNS phases", i)
		}
		if !evidence.HasDns() || without.HasDns() || strings.Contains(string(encoded), `"dns"`) || !strings.Contains(string(before), `"dns"`) {
			t.Errorf("load %d: %s keeps DNS phases", i, encoded)
		}
		// everything else is kept
		restored := map[string]any{}
		original := map[string]any{}
		if json.Unmarshal(encoded, &restored) != nil || json.Unmarshal(before, &original) != nil {
			t.Fatal("evidence is not JSON")
		}
		dnsTestDrop(original)
		if !reflect.DeepEqual(restored, original) {
			t.Errorf("load %d: the document without DNS phases lost more:\n%v\n%v", i, restored, original)
		}
	}
}

// Drops every leg's DNS phase from a decoded document.
func dnsTestDrop(document map[string]any) {
	delete(document, "dns")
	for _, leg := range []string{"h3", "ipv6"} {
		if nested, ok := document[leg].(map[string]any); ok {
			dnsTestDrop(nested)
		}
	}
}
