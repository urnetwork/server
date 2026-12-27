// This file is the evidence of a URL turn's full test: a real download and the
// app's speed test, made over the tunnel of a turn whose URL just passed.
package egresshealth

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// Why a part of the full test is not_tested, so nothing about the provider.
const (
	// the pool names no file: the deployment has none, or every site rests
	UrlProbeNotTestedNoFile = "no_file"
	// the URL's loads left too little of the turn's budget
	UrlProbeNotTestedNoTime = "no_time"
	// the turn was ended
	UrlProbeNotTestedTurnEnded = "turn_ended"
	// the tunnel was gone, or never was one for the prober's own fault
	UrlProbeNotTestedPathGone = "path_gone"
	// the probing process stood still
	UrlProbeNotTestedStalled = "stalled"
	// download.ErrOnePiece
	UrlProbeNotTestedOnePiece = "one_piece"
)

// What a marked turn found beside its URL. Neither part changes the turn's
// outcome: they say how fast the provider carried an ordinary download, and
// whether it answers the app's speed test.
type UrlProbeFullTestEvidence struct {
	Download  UrlProbeDownloadEvidence  `json:"download"`
	SpeedTest UrlProbeSpeedTestEvidence `json:"speed_test"`
}

// One download of a part of a public file (package download).
type UrlProbeDownloadEvidence struct {
	Outcome download.Outcome `json:"outcome"`
	// Why it is not_tested (UrlProbeNotTested*); empty for every other.
	Reason string `json:"reason,omitempty"`
	// The site, public catalog data; empty when the deployment names none.
	Host string `json:"host,omitempty"`
	// The body's bytes that were read, whatever the outcome.
	ByteCount       int64   `json:"byte_count"`
	FirstByteMillis float64 `json:"first_byte_ms"`
	BodyMillis      float64 `json:"body_ms"`
	// 0 unless measured.
	BitsPerSecond float64 `json:"bits_per_second"`
}

// One /ping of the app's speed test (package speedtest).
type UrlProbeSpeedTestEvidence struct {
	Outcome speedtest.Outcome `json:"outcome"`
	// Why it is not_tested (UrlProbeNotTested*); empty for every other.
	Reason string `json:"reason,omitempty"`
	// The answered connection's time and the /ping's; 0 without.
	ConnectMillis float64 `json:"connect_ms"`
	PingMillis    float64 `json:"ping_ms"`
}

func UrlProbeDownloadEvidenceOf(host string, sample download.Sample) UrlProbeDownloadEvidence {
	return UrlProbeDownloadEvidence{
		Outcome:         sample.Outcome,
		Host:            host,
		ByteCount:       sample.ByteCount,
		FirstByteMillis: fullTestMillis(sample.FirstByte),
		BodyMillis:      fullTestMillis(sample.Body),
		BitsPerSecond:   8 * sample.BytesPerSecond,
	}
}

func UrlProbeSpeedTestEvidenceOf(answer speedtest.Answer) UrlProbeSpeedTestEvidence {
	return UrlProbeSpeedTestEvidence{
		Outcome:       answer.Outcome,
		ConnectMillis: fullTestMillis(answer.Connect),
		PingMillis:    fullTestMillis(answer.Ping),
	}
}

func fullTestMillis(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}

func (self *UrlProbeFullTestEvidence) validate() error {
	if self == nil {
		return nil
	}
	if !slices.Contains(download.Outcomes(), self.Download.Outcome) {
		return fmt.Errorf("URL full test: unknown download outcome %q", self.Download.Outcome)
	}
	if !slices.Contains(speedtest.Outcomes(), self.SpeedTest.Outcome) {
		return fmt.Errorf("URL full test: unknown speed test outcome %q", self.SpeedTest.Outcome)
	}
	// a reason this server does not know is one a newer prober has
	if (self.Download.Reason != "" && self.Download.Outcome != download.OutcomeNotTested) || (self.SpeedTest.Reason != "" && self.SpeedTest.Outcome != speedtest.OutcomeNotTested) ||
		64 < len(self.Download.Reason) || 64 < len(self.SpeedTest.Reason) {
		return fmt.Errorf("URL full test: a reason belongs to a part that was not tested")
	}
	if 253 < len(self.Download.Host) {
		return fmt.Errorf("URL full test: the download's host is too long")
	}
	for _, value := range []float64{
		self.Download.FirstByteMillis, self.Download.BodyMillis, self.Download.BitsPerSecond, float64(self.Download.ByteCount),
		self.SpeedTest.ConnectMillis, self.SpeedTest.PingMillis,
	} {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("URL full test: a value is not a finite, non-negative number")
		}
	}
	measured := self.Download.Outcome == download.OutcomeMeasured
	if measured != (0 < self.Download.BitsPerSecond) || (measured && (self.Download.Host == "" || self.Download.ByteCount == 0)) {
		return fmt.Errorf("URL full test: a %s download of %d bytes at %f bits per second", self.Download.Outcome, self.Download.ByteCount, self.Download.BitsPerSecond)
	}
	if !self.SpeedTest.Outcome.Supported() && self.SpeedTest.PingMillis != 0 {
		return fmt.Errorf("URL full test: a %s speed test with an answer", self.SpeedTest.Outcome)
	}
	return nil
}

func (self *UrlProbeEvidence) HasFullTest() bool {
	return self != nil && self.FullTest != nil
}

// The evidence for a server that predates the full test; self is unchanged.
func (self *UrlProbeEvidence) WithoutFullTest() *UrlProbeEvidence {
	if !self.HasFullTest() {
		return self
	}
	evidence := *self
	evidence.FullTest = nil
	return &evidence
}

// Whether the client's tunnel proves that a failure is the prober's own: its
// client never registered, got no contract, or could not write.
func ProviderPathUnavailable(client *http.Client) bool {
	if client == nil {
		return true
	}
	if unavailable, ok := client.Transport.(interface{ ProviderMeasurementUnavailable() bool }); ok && unavailable.ProviderMeasurementUnavailable() {
		return true
	}
	if unavailable, ok := client.Transport.(interface{ ProviderContractAcquisitionUnavailable() bool }); ok && unavailable.ProviderContractAcquisitionUnavailable() {
		return true
	}
	unavailable, ok := client.Transport.(interface{ ProviderLocalWriteUnavailable() bool })
	return ok && unavailable.ProviderLocalWriteUnavailable()
}
