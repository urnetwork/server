// Package download measures how fast a provider carries one ordinary download:
// a part of a large public file, over https, in one connection.
//
// The question is whether a provider is too slow for a person, not the most it
// could carry (package bandwidth asks that, with parallel streams). So the
// part is small, and the start of it is left out of the figure: a connection
// begins slowly and speeds up a round trip at a time, which says how far away
// the provider is, not how fast. The read also ends after a fixed time, so a
// slow provider's part costs less than a fast one's.
//
// The files are the deployment's (qualityprobe.yml downloads), drawn at random
// for each measurement, with a random part of the file: the provider sees a
// host name and an amount. A figure mixes the provider's speed with the
// site's, and since every provider's site is random, a site's middle figure
// over all providers shows a slow site by itself.
package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// One large public file.
type Target struct {
	Name string `json:"name"`
	Url  string `json:"url"`
	// The file's size at least: parts are drawn from its first ByteCount bytes.
	ByteCount int64 `json:"byte_count"`
}

// The smallest file a deployment may name, so parts differ from one another.
const MinTargetByteCount = 8 * 1024 * 1024

func (self Target) Validate() error {
	if strings.TrimSpace(self.Name) == "" || 256 < len(self.Name) || 4096 < len(self.Url) {
		return errors.New("a download needs a name, and a name and url of bounded length")
	}
	u, err := url.Parse(self.Url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil {
		return fmt.Errorf("download %q: the url must be https on the default port, without credentials", self.Name)
	}
	if self.ByteCount < MinTargetByteCount {
		return fmt.Errorf("download %q: a file under %d bytes", self.Name, MinTargetByteCount)
	}
	return nil
}

// Reports why a deployment's files cannot be served, or nil. Hosts are unique,
// so each site gets an even share of the downloads.
func ValidateTargets(targets []Target) error {
	names := map[string]bool{}
	hosts := map[string]bool{}
	for _, target := range targets {
		if err := target.Validate(); err != nil {
			return err
		}
		if names[target.Name] || hosts[target.Host()] {
			return fmt.Errorf("download %q: repeats a name or a host", target.Name)
		}
		names[target.Name] = true
		hosts[target.Host()] = true
	}
	return nil
}

// The host dialed, "" for a url that does not parse.
func (self Target) Host() string {
	u, err := url.Parse(self.Url)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// How a download ended.
type Outcome string

const (
	// a figure
	OutcomeMeasured Outcome = "measured"
	// the provider's path did not carry it: no connection, no answer, or a
	// body that broke off
	OutcomeFailed Outcome = "failed"
	// the site answered and did not serve the file: nothing about the provider
	OutcomeRefusedBySite Outcome = "refused_by_site"
	// nothing about the provider or the site: the tunnel was gone, the turn
	// had no time left, this process stood still, or ErrOnePiece
	OutcomeNotTested Outcome = "not_tested"
)

// Every outcome, in the order of the constants.
func Outcomes() []Outcome {
	return []Outcome{OutcomeMeasured, OutcomeFailed, OutcomeRefusedBySite, OutcomeNotTested}
}

// The whole body was there at once, so no time passed to measure it by: a
// proof of no bad path.
var ErrOnePiece = errors.New("the body came in one piece")

type Settings struct {
	// The bytes asked for, and those of its start the figure leaves out.
	ByteCount     int64
	SkipByteCount int64
	// How long the body's first byte may take, from the request on. The read
	// has its own time after it, so a slow start leaves a slow provider's
	// figure one, not a failure.
	FirstByteTimeout time.Duration
	// The read ends this long after the body's first byte.
	ReadDuration time.Duration
	// The fewest bytes behind a figure.
	MinByteCount int64
}

func DefaultSettings() Settings {
	return Settings{
		ByteCount:        1024 * 1024,
		SkipByteCount:    512 * 1024,
		FirstByteTimeout: 7 * time.Second,
		ReadDuration:     3 * time.Second,
		MinByteCount:     64 * 1024,
	}
}

// The longest a Measure takes.
func (self Settings) Budget() time.Duration {
	return self.FirstByteTimeout + self.ReadDuration
}

// What a download found.
type Sample struct {
	Outcome Outcome
	// The bytes of the body that were read, whatever the outcome.
	ByteCount int64
	// From the request to the body's first byte, and from there to its last.
	FirstByte time.Duration
	Body      time.Duration
	// 0 unless measured.
	BytesPerSecond float64
	// Why there is no figure; nil when there is.
	Err error
}

// Downloads one random part of the target through client.
func Measure(ctx context.Context, client *http.Client, target Target, header http.Header, settings Settings) Sample {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	firstByteTimer := time.AfterFunc(settings.FirstByteTimeout, cancel)
	defer firstByteTimer.Stop()
	start := int64(0)
	if last := target.ByteCount - settings.ByteCount; 0 < last {
		start = rand.Int64N(last + 1)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.Url, nil)
	if err != nil {
		return Sample{Outcome: OutcomeNotTested, Err: err}
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+settings.ByteCount-1))
	// a site that sends the file elsewhere no longer serves it: another host
	// is not the one the tunnel was opened for
	direct := *client
	direct.Jar = nil
	direct.Timeout = 0
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	startTime := time.Now()
	response, err := direct.Do(request)
	if err != nil {
		return Sample{Outcome: OutcomeFailed, Err: err}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return Sample{Outcome: OutcomeRefusedBySite, Err: fmt.Errorf("download %q: status %d", target.Name, response.StatusCode)}
	}
	return readBody(response.Body, firstByteTimer, cancel, startTime, settings)
}

// Reads the body to its part's end or for ReadDuration, which ends a read that
// waits through stop. The first byte ends firstByteTimer.
func readBody(body io.Reader, firstByteTimer *time.Timer, stop func(), startTime time.Time, settings Settings) Sample {
	sample := Sample{}
	buffer := make([]byte, 16*1024)
	var firstTime, lastTime, skipTime time.Time
	// the bytes there were at skipTime, which starts the figure's clock
	skipByteCount := int64(0)
	timeUp := false
	var readErr error
	for sample.ByteCount < settings.ByteCount {
		var n int
		n, readErr = body.Read(buffer[:min(int64(len(buffer)), settings.ByteCount-sample.ByteCount)])
		readTime := time.Now()
		if 0 < n {
			sample.ByteCount += int64(n)
			lastTime = readTime
			if firstTime.IsZero() {
				firstTime, skipTime = readTime, readTime
				skipByteCount = sample.ByteCount
				firstByteTimer.Stop()
				readTimer := time.AfterFunc(settings.ReadDuration, stop)
				defer readTimer.Stop()
			}
			if skipByteCount < settings.SkipByteCount && settings.SkipByteCount <= sample.ByteCount {
				skipTime = readTime
				skipByteCount = sample.ByteCount
			}
		}
		if !firstTime.IsZero() && settings.ReadDuration <= readTime.Sub(firstTime) {
			// a provider that stopped sending is timed to here, not to its
			// last byte
			lastTime = firstTime.Add(settings.ReadDuration)
			timeUp = true
			break
		}
		if readErr != nil {
			break
		}
	}
	if firstTime.IsZero() {
		sample.Outcome, sample.Err = OutcomeFailed, errors.New("no byte of the body came")
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			sample.Err = readErr
		}
		return sample
	}
	sample.FirstByte = firstTime.Sub(startTime)
	sample.Body = lastTime.Sub(firstTime)
	if !timeUp && sample.ByteCount < settings.ByteCount {
		// ended early: broke off, or a file shorter than the deployment says
		sample.Outcome, sample.Err = OutcomeFailed, io.ErrUnexpectedEOF
		if errors.Is(readErr, io.EOF) {
			sample.Outcome = OutcomeRefusedBySite
		}
		return sample
	}
	elapsed := lastTime.Sub(skipTime)
	byteCount := sample.ByteCount - skipByteCount
	if byteCount < settings.MinByteCount && timeUp {
		// too slow to get past the start in the time there is, so all of it
		// is the figure
		elapsed = sample.Body
		byteCount = sample.ByteCount
	}
	if elapsed <= 0 || byteCount <= 0 {
		sample.Outcome, sample.Err = OutcomeNotTested, ErrOnePiece
		return sample
	}
	sample.Outcome = OutcomeMeasured
	sample.BytesPerSecond = float64(byteCount) / elapsed.Seconds()
	return sample
}
