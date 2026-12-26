package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A body that arrives in steps on the test's clock.
type step struct {
	wait      time.Duration
	byteCount int
}

type steppedBody struct {
	ctx   context.Context
	steps []step
	// after the last step: this error, or wait for the context when nil
	end error
	// bytes of the current step not read yet
	left int
}

func (self *steppedBody) Read(p []byte) (int, error) {
	for self.left == 0 {
		if len(self.steps) == 0 {
			if self.end != nil {
				return 0, self.end
			}
			<-self.ctx.Done()
			return 0, self.ctx.Err()
		}
		next := self.steps[0]
		self.steps = self.steps[1:]
		select {
		case <-time.After(next.wait):
		case <-self.ctx.Done():
			return 0, self.ctx.Err()
		}
		self.left = next.byteCount
	}
	n := min(len(p), self.left)
	self.left -= n
	return n, nil
}

func (self *steppedBody) Close() error { return nil }

type answer func(request *http.Request) (*http.Response, error)

func (self answer) RoundTrip(request *http.Request) (*http.Response, error) { return self(request) }

const kib = 1024

var testTarget = Target{Name: "file", Url: "https://files.example/big.iso", ByteCount: 64 * 1024 * kib}

// Steps of 64 KiB, one each wait.
func paced(byteCount int, wait time.Duration) []step {
	steps := []step{}
	for range byteCount / (64 * kib) {
		steps = append(steps, step{wait: wait, byteCount: 64 * kib})
	}
	return steps
}

// The figure is the whole part's speed, from its first byte on: a slow half
// counts wherever it is, the read ends by time for a slow provider, and an
// answer that says nothing about the provider is told from one that does.
func TestMeasure(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		steps  []step
		end    error
		err    error
		// before the answer; 0 is 100 ms
		wait time.Duration
		// what is wanted
		outcome        Outcome
		byteCount      int64
		bytesPerSecond float64
	}{
		{name: "steady", steps: paced(1024*kib, 50*time.Millisecond), end: io.EOF,
			outcome: OutcomeMeasured, byteCount: 1024 * kib, bytesPerSecond: 1024 * kib / 0.75},
		{name: "slow start", steps: append(paced(512*kib, 200*time.Millisecond), paced(512*kib, 25*time.Millisecond)...), end: io.EOF,
			outcome: OutcomeMeasured, byteCount: 1024 * kib, bytesPerSecond: 1024 * kib / 1.6},
		{name: "slow end", steps: append(paced(512*kib, 25*time.Millisecond), paced(512*kib, 200*time.Millisecond)...), end: io.EOF,
			outcome: OutcomeMeasured, byteCount: 1024 * kib, bytesPerSecond: 1024 * kib / 1.775},
		{name: "a site that ignores the range", status: http.StatusOK, steps: paced(4096*kib, 50*time.Millisecond),
			outcome: OutcomeMeasured, byteCount: 1024 * kib, bytesPerSecond: 1024 * kib / 0.75},
		// seven steps in the three seconds
		{name: "too slow for the whole part", steps: paced(1024*kib, 490*time.Millisecond),
			outcome: OutcomeMeasured, byteCount: 7 * 64 * kib, bytesPerSecond: 7 * 64 * kib / 3.0},
		// 640 KiB at once, then nothing more until the time is up
		{name: "stops after the start", steps: []step{{byteCount: 16 * kib}, {wait: time.Second, byteCount: 624 * kib}},
			outcome: OutcomeMeasured, byteCount: 640 * kib, bytesPerSecond: 640 * kib / 3.0},
		// the read has its own three seconds, however long the start took
		{name: "slow to answer and slow", wait: 6 * time.Second, steps: paced(1024*kib, 490*time.Millisecond),
			outcome: OutcomeMeasured, byteCount: 7 * 64 * kib, bytesPerSecond: 7 * 64 * kib / 3.0},
		{name: "there at once", steps: []step{{byteCount: 1024 * kib}}, end: io.EOF, outcome: OutcomeNotTested, byteCount: 1024 * kib},
		{name: "breaks off", steps: paced(256*kib, 50*time.Millisecond), end: errors.New("reset"), outcome: OutcomeFailed, byteCount: 256 * kib},
		{name: "a file that became short", steps: paced(256*kib, 50*time.Millisecond), end: io.EOF, outcome: OutcomeRefusedBySite, byteCount: 256 * kib},
		{name: "no body", end: io.EOF, outcome: OutcomeFailed},
		{name: "a body that never starts", outcome: OutcomeFailed},
		{name: "refused", status: http.StatusTooManyRequests, end: io.EOF, outcome: OutcomeRefusedBySite},
		{name: "sent elsewhere", status: http.StatusFound, end: io.EOF, outcome: OutcomeRefusedBySite},
		{name: "no connection", err: errors.New("no route"), outcome: OutcomeFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requestCount := 0
				client := &http.Client{Transport: answer(func(request *http.Request) (*http.Response, error) {
					requestCount += 1
					var start, last int64
					if _, err := fmt.Sscanf(request.Header.Get("Range"), "bytes=%d-%d", &start, &last); err != nil ||
						last-start+1 != 1024*kib || start < 0 || testTarget.ByteCount <= last {
						t.Errorf("range %q of a file of %d bytes", request.Header.Get("Range"), testTarget.ByteCount)
					}
					if request.Header.Get("User-Agent") != "browser" || request.URL.String() != testTarget.Url {
						t.Errorf("request %s %v", request.URL, request.Header)
					}
					if c.err != nil {
						return nil, c.err
					}
					time.Sleep(max(c.wait, 100*time.Millisecond))
					status := c.status
					if status == 0 {
						status = http.StatusPartialContent
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example/"}},
						Body: &steppedBody{ctx: request.Context(), steps: c.steps, end: c.end}}, nil
				})}
				startTime := time.Now()
				sample := Measure(t.Context(), client, testTarget, http.Header{"User-Agent": {"browser"}}, DefaultSettings())
				if sample.Outcome != c.outcome || sample.ByteCount != c.byteCount || 0.02 < math.Abs(sample.BytesPerSecond-c.bytesPerSecond)/max(1, c.bytesPerSecond) {
					t.Errorf("sample %+v, want %s, %d bytes, %.0f a second", sample, c.outcome, c.byteCount, c.bytesPerSecond)
				}
				if (sample.Outcome == OutcomeMeasured) != (sample.Err == nil) || (sample.Outcome == OutcomeMeasured) != (0 < sample.BytesPerSecond) {
					t.Errorf("an outcome beside its figure and error: %+v", sample)
				}
				if requestCount != 1 {
					t.Errorf("%d requests", requestCount)
				}
				if elapsed := time.Since(startTime); DefaultSettings().Budget() < elapsed {
					t.Errorf("took %s", elapsed)
				}
			})
		})
	}
}

// Parts are drawn from the whole file, so a site or a cache on the way never
// serves the same one each time.
func TestMeasureDrawsItsPart(t *testing.T) {
	parts := map[string]bool{}
	client := &http.Client{Transport: answer(func(request *http.Request) (*http.Response, error) {
		parts[request.Header.Get("Range")] = true
		return nil, errors.New("no route")
	})}
	for range 64 {
		Measure(t.Context(), client, testTarget, nil, DefaultSettings())
	}
	if len(parts) < 60 {
		t.Fatalf("%d parts in 64 downloads", len(parts))
	}
}

func TestValidateTargets(t *testing.T) {
	other := Target{Name: "other", Url: "https://other.example/file", ByteCount: MinTargetByteCount}
	if err := ValidateTargets([]Target{testTarget, other}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTargets(nil); err != nil {
		t.Fatal(err)
	}
	for _, target := range []Target{
		{Name: "", Url: "https://c.example/f", ByteCount: MinTargetByteCount},
		{Name: "plain", Url: "http://c.example/f", ByteCount: MinTargetByteCount},
		{Name: "port", Url: "https://c.example:8443/f", ByteCount: MinTargetByteCount},
		{Name: "credentials", Url: "https://user@c.example/f", ByteCount: MinTargetByteCount},
		{Name: "no host", Url: "https:///f", ByteCount: MinTargetByteCount},
		{Name: "small", Url: "https://c.example/f", ByteCount: MinTargetByteCount - 1},
		{Name: "long", Url: "https://c.example/" + strings.Repeat("f", 4096), ByteCount: MinTargetByteCount},
		{Name: "file", Url: "https://c.example/f", ByteCount: MinTargetByteCount},
		{Name: "same host", Url: "https://FILES.example/g", ByteCount: MinTargetByteCount},
	} {
		if err := ValidateTargets([]Target{testTarget, other, target}); err == nil {
			t.Errorf("%+v was accepted", target)
		}
	}
}
