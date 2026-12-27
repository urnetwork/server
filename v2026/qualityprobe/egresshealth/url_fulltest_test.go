package egresshealth

import (
	"encoding/json"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

func testFullTestEvidence() *UrlProbeFullTestEvidence {
	return &UrlProbeFullTestEvidence{
		Download: UrlProbeDownloadEvidenceOf("files.example", download.Sample{Outcome: download.OutcomeMeasured, ByteCount: 1 << 20,
			FirstByte: 200 * time.Millisecond, Body: 600 * time.Millisecond, BytesPerSecond: 2_000_000}),
		SpeedTest: UrlProbeSpeedTestEvidenceOf(speedtest.Answer{Outcome: speedtest.OutcomeServed, Connect: 120 * time.Millisecond, Ping: 60 * time.Millisecond}),
	}
}

// The document a server stores: its names are the server's to query.
func TestUrlProbeFullTestEvidenceWireForm(t *testing.T) {
	evidence := testFullTestEvidence()
	if err := evidence.validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(UrlProbeEvidence{FullTest: evidence})
	if err != nil {
		t.Fatal(err)
	}
	want := `"full_test":{"download":{"outcome":"measured","host":"files.example","byte_count":1048576,"first_byte_ms":200,"body_ms":600,"bits_per_second":16000000},` +
		`"speed_test":{"outcome":"served","connect_ms":120,"ping_ms":60}}`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("wire form %s, want %s", raw, want)
	}
	var decoded UrlProbeEvidence
	if err := json.Unmarshal(raw, &decoded); err != nil || !reflect.DeepEqual(decoded.FullTest, evidence) {
		t.Fatalf("decoded %+v %v", decoded.FullTest, err)
	}
	if raw, _ := json.Marshal(UrlProbeEvidence{}); strings.Contains(string(raw), "full_test") {
		t.Fatalf("a turn without a full test names one: %s", raw)
	}
}

// Every outcome of both parts is a document the server takes; a figure without
// a measurement, a measurement without a figure, and an unknown word are not.
func TestUrlProbeFullTestEvidenceValidates(t *testing.T) {
	for _, downloadOutcome := range download.Outcomes() {
		for _, speedTestOutcome := range speedtest.Outcomes() {
			evidence := testFullTestEvidence()
			if downloadOutcome != download.OutcomeMeasured {
				evidence.Download.Outcome, evidence.Download.BitsPerSecond = downloadOutcome, 0
			}
			if !speedTestOutcome.Supported() {
				evidence.SpeedTest = UrlProbeSpeedTestEvidence{Outcome: speedTestOutcome}
			}
			if err := evidence.validate(); err != nil {
				t.Errorf("%s, %s: %v", downloadOutcome, speedTestOutcome, err)
			}
		}
	}
	for name, change := range map[string]func(*UrlProbeFullTestEvidence){
		"unknown download":      func(evidence *UrlProbeFullTestEvidence) { evidence.Download.Outcome = "fast" },
		"unknown speed test":    func(evidence *UrlProbeFullTestEvidence) { evidence.SpeedTest.Outcome = "" },
		"no figure":             func(evidence *UrlProbeFullTestEvidence) { evidence.Download.BitsPerSecond = 0 },
		"no host":               func(evidence *UrlProbeFullTestEvidence) { evidence.Download.Host = "" },
		"a figure of a failure": func(evidence *UrlProbeFullTestEvidence) { evidence.Download.Outcome = download.OutcomeFailed },
		"negative time":         func(evidence *UrlProbeFullTestEvidence) { evidence.SpeedTest.ConnectMillis = -1 },
		"infinite":              func(evidence *UrlProbeFullTestEvidence) { evidence.Download.BitsPerSecond = math.Inf(1) },
		"a reason of a figure":  func(evidence *UrlProbeFullTestEvidence) { evidence.Download.Reason = UrlProbeNotTestedStalled },
		"a reason of an answer": func(evidence *UrlProbeFullTestEvidence) { evidence.SpeedTest.Reason = UrlProbeNotTestedStalled },
		"a long reason": func(evidence *UrlProbeFullTestEvidence) {
			evidence.SpeedTest = UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeNotTested, Reason: strings.Repeat("a", 65)}
		},
		"a refused answer": func(evidence *UrlProbeFullTestEvidence) { evidence.SpeedTest.Outcome = speedtest.OutcomeRefused },
	} {
		evidence := testFullTestEvidence()
		change(evidence)
		if err := evidence.validate(); err == nil {
			t.Errorf("%s was accepted: %+v", name, evidence)
		}
	}
}

// A newer prober's reason is taken as it is.
func TestUrlProbeFullTestEvidenceReason(t *testing.T) {
	evidence := &UrlProbeFullTestEvidence{
		Download:  UrlProbeDownloadEvidence{Outcome: download.OutcomeNotTested, Reason: "a_newer_one"},
		SpeedTest: UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeNotTested, Reason: UrlProbeNotTestedPathGone},
	}
	if err := evidence.validate(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(evidence.SpeedTest)
	if want := `{"outcome":"not_tested","reason":"path_gone","connect_ms":0,"ping_ms":0}`; string(raw) != want {
		t.Fatalf("wire form %s, want %s", raw, want)
	}
}

// A full test follows only an outcome whose IPv4 HTTPS leg passed, and it
// changes nothing about a valid one.
func TestUrlProbeFullTestFollowsAPassedLeg(t *testing.T) {
	passed := urlEvidenceTestSuccess()
	if err := passed.ValidateOutcome(1, 1, false); err != nil {
		t.Fatal(err)
	}
	passed.FullTest = testFullTestEvidence()
	if err := passed.ValidateOutcome(1, 1, false); err != nil {
		t.Errorf("a passed outcome with a full test: %v", err)
	}
	passed.FullTest.Download.Outcome = "fast"
	if err := passed.ValidateOutcome(1, 1, false); err == nil {
		t.Error("an unknown download outcome was accepted")
	}
	for name, counts := range map[string][2]int{"failed": {0, 1}, "not measured": {0, 0}} {
		evidence := urlEvidenceTestSuccess()
		evidence.FullTest = testFullTestEvidence()
		if err := evidence.ValidateOutcome(counts[0], counts[1], false); err == nil || !strings.Contains(err.Error(), "full test evidence follows") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUrlProbeEvidenceWithoutFullTest(t *testing.T) {
	evidence := &UrlProbeEvidence{StatusCode: 200, FullTest: testFullTestEvidence()}
	without := evidence.WithoutFullTest()
	if without.HasFullTest() || without.StatusCode != 200 || !evidence.HasFullTest() {
		t.Fatalf("without %+v, evidence %+v", without, evidence)
	}
	if without.WithoutFullTest() != without {
		t.Fatal("evidence without a full test was copied")
	}
	var none *UrlProbeEvidence
	if none.HasFullTest() || none.WithoutFullTest() != nil {
		t.Fatal("a run without evidence has a full test")
	}
}

type pathProofs struct {
	http.RoundTripper
	registration, contract, write bool
}

func (self pathProofs) ProviderMeasurementUnavailable() bool         { return self.registration }
func (self pathProofs) ProviderContractAcquisitionUnavailable() bool { return self.contract }
func (self pathProofs) ProviderLocalWriteUnavailable() bool          { return self.write }

func TestProviderPathUnavailable(t *testing.T) {
	for proofs, want := range map[pathProofs]bool{
		{}: false, {registration: true}: true, {contract: true}: true, {write: true}: true,
	} {
		if got := ProviderPathUnavailable(&http.Client{Transport: proofs}); got != want {
			t.Errorf("%+v: %t", proofs, got)
		}
	}
	if ProviderPathUnavailable(&http.Client{}) || !ProviderPathUnavailable(nil) {
		t.Error("a client without proofs, or no client")
	}
}

// The pool's downloads are held to their rules, and a pool without any serves
// no word of them.
func TestValidatePoolDownloads(t *testing.T) {
	pool := *testCatalogPool()
	if raw, err := json.Marshal(pool); err != nil || strings.Contains(string(raw), "downloads") {
		t.Fatalf("a pool without downloads names them: %v", err)
	}
	pool.Downloads = []download.Target{{Name: "file", Url: "https://files.example/big.iso", ByteCount: download.MinTargetByteCount}}
	if err := ValidatePool(&pool); err != nil {
		t.Fatal(err)
	}
	pool.Downloads = append(pool.Downloads, download.Target{Name: "file2", Url: "http://plain.example/big.iso", ByteCount: download.MinTargetByteCount})
	if err := ValidatePool(&pool); err == nil {
		t.Fatal("a plain http download was accepted")
	}
}
