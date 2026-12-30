// This file is the full test of a URL turn the claim marked for it
// (prober.Provider.FullTest): how fast the provider carries an ordinary
// download, and whether it answers the app's speed test. It rides the turn's
// own tunnel, after the URL's result is fixed and only when its IPv4 HTTPS leg
// passed, so it opens no tunnel, asks for no contract of its own and never
// changes the outcome.
package fleetprobe

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// The addresses of the speed test a turn draws from, as many as an app's
// window has exits.
const urlProbeSpeedTestAddressCount = 32

type urlProbeFullTest struct {
	// The file the download loads a part of; nil when the pool names none.
	target    *download.Target
	header    http.Header
	download  download.Settings
	speedTest speedtest.Settings
	// See FullOptions.LocalStall.
	localStall func(from time.Time, to time.Time) bool
}

// Draws the turn's file, before the tunnel opens: its host joins the hosts the
// tunnel may dial.
func newUrlProbeFullTest(pool *egresshealth.Pool, localStall func(from time.Time, to time.Time) bool) *urlProbeFullTest {
	fullTest := &urlProbeFullTest{
		header:     http.Header{},
		download:   download.DefaultSettings(),
		speedTest:  speedtest.DefaultSettings(),
		localStall: localStall,
	}
	// The download before it just used the path, so a slow first answer is
	// not a path that wakes up: the second try waits no longer than the first.
	fullTest.speedTest.RetryConnectTimeout = fullTest.speedTest.ConnectTimeout
	if 0 < len(pool.Downloads) {
		target := pool.Downloads[rand.IntN(len(pool.Downloads))]
		fullTest.target = &target
	}
	profile := profileOf(pool)
	for name, value := range profile.Headers {
		fullTest.header.Set(name, value)
	}
	if profile.UserAgent != "" {
		fullTest.header.Set("User-Agent", profile.UserAgent)
	}
	return fullTest
}

func (self *urlProbeFullTest) hosts() []string {
	if self.target == nil {
		return nil
	}
	return []string{self.target.Host()}
}

// The longest a measure takes.
func (self *urlProbeFullTest) budget() time.Duration {
	return self.download.Budget() + self.speedTest.AskBudget()
}

// Adds the full test to the turn's evidence. The turn's budget covers its
// loads' worst case and a lease counts on it (model
// ProviderUrlProbeRenewalHeadroom), so a turn too near its deadline tries
// nothing and says so.
func (self *urlProbeFullTest) measure(ctx context.Context, path *probePath, result *egresshealth.Result, deadline time.Time) {
	if result == nil || result.UrlProbeEvidence == nil || result.Total != 1 || !result.UrlProbeEvidence.HttpsOk(result.OkCount) {
		return
	}
	evidence := &egresshealth.UrlProbeFullTestEvidence{
		Download:  egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeNotTested, Reason: egresshealth.UrlProbeNotTestedNoTime},
		SpeedTest: egresshealth.UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeNotTested, Reason: egresshealth.UrlProbeNotTestedNoTime},
	}
	result.UrlProbeEvidence.FullTest = evidence
	if time.Until(deadline) < self.budget() {
		return
	}
	if self.target != nil {
		evidence.Download = self.measureDownload(ctx, path)
	} else {
		evidence.Download.Reason = egresshealth.UrlProbeNotTestedNoFile
	}
	// last: its address is the one a provider recognizes most easily
	evidence.SpeedTest = self.measureSpeedTest(ctx, path)
}

func (self *urlProbeFullTest) measureDownload(ctx context.Context, path *probePath) egresshealth.UrlProbeDownloadEvidence {
	client, lost := path.Current()
	startTime := time.Now()
	sample := download.Measure(ctx, client, *self.target, self.header, self.download)
	reason := ""
	switch sample.Outcome {
	case download.OutcomeMeasured, download.OutcomeFailed:
		failed := sample.Outcome == download.OutcomeFailed
		switch {
		case self.stalled(startTime):
			reason = egresshealth.UrlProbeNotTestedStalled
		case failed && ctx.Err() != nil:
			reason = egresshealth.UrlProbeNotTestedTurnEnded
		case failed && (lost.Err() != nil || egresshealth.ProviderPathUnavailable(client)):
			reason = egresshealth.UrlProbeNotTestedPathGone
		}
	case download.OutcomeNotTested:
		// the file is one the pool's checks took, so its request is well formed
		reason = egresshealth.UrlProbeNotTestedOnePiece
	}
	if reason != "" {
		sample.Outcome = download.OutcomeNotTested
		sample.BytesPerSecond = 0
	}
	evidence := egresshealth.UrlProbeDownloadEvidenceOf(self.target.Host(), sample)
	evidence.Reason = reason
	return evidence
}

func (self *urlProbeFullTest) measureSpeedTest(ctx context.Context, path *probePath) egresshealth.UrlProbeSpeedTestEvidence {
	startTime := time.Now()
	answer := speedtest.Ask(ctx, path.dialSpeedTest, speedtest.Address(rand.IntN(urlProbeSpeedTestAddressCount)), self.speedTest)
	reason := ""
	if answer.Outcome != speedtest.OutcomeServed && self.stalled(startTime) {
		answer = speedtest.Answer{Outcome: speedtest.OutcomeNotTested}
		reason = egresshealth.UrlProbeNotTestedStalled
	} else if answer.Outcome == speedtest.OutcomeNotTested {
		reason = egresshealth.UrlProbeNotTestedPathGone
		if ctx.Err() != nil {
			reason = egresshealth.UrlProbeNotTestedTurnEnded
		}
	}
	evidence := egresshealth.UrlProbeSpeedTestEvidenceOf(answer)
	evidence.Reason = reason
	return evidence
}

// Whether the probing process stood still since startTime, so its clock timed
// itself.
func (self *urlProbeFullTest) stalled(startTime time.Time) bool {
	return self.localStall != nil && self.localStall(startTime, time.Now())
}

// Dials the speed test over the path's current tunnel.
func (self *probePath) dialSpeedTest(ctx context.Context, address string) (net.Conn, error) {
	var tunnel probeTunnel
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		tunnel = self.tunnel
	}()
	dialer, ok := tunnel.(interface {
		DialSpeedTest(ctx context.Context, address string) (net.Conn, error)
	})
	if !ok {
		return nil, fmt.Errorf("%w: the tunnel has no dial for it", speedtest.ErrPathGone)
	}
	return dialer.DialSpeedTest(ctx, address)
}
