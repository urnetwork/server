package proxy

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func trialShareTestSettings(from time.Time) *proxyTrialShareSettings {
	return &proxyTrialShareSettings{
		Key:                "synthetic_trial_percent",
		MaxPercent:         20,
		From:               from,
		Until:              from.Add(10 * time.Hour),
		MinProcessAge:      2 * time.Hour,
		ConfigReadInterval: time.Minute,
	}
}

// The config lowers what the release allows and never raises it, and whatever
// is not a percentage is none.
func TestProxyTrialShareIsNeverMoreThanTheReleaseAllows(t *testing.T) {
	from := time.Unix(1700000000, 0)
	for value, want := range map[string]int{
		"synthetic_trial_percent: 20":         20,
		"synthetic_trial_percent: 5":          5,
		"synthetic_trial_percent: 0":          0,
		"synthetic_trial_percent: 21":         20,
		"synthetic_trial_percent: 100":        20,
		"synthetic_trial_percent: 101":        0,
		"synthetic_trial_percent: -1":         0,
		"synthetic_trial_percent: 12.5":       0,
		"synthetic_trial_percent: \"20\"":     0,
		"synthetic_trial_percent: true":       0,
		"synthetic_trial_percent:":            0,
		"synthetic_trial_percent: {g1: 20}":   0,
		"another_trial_percent: 20":           0,
		"synthetic_trial_percent: [20":        0,
		"device_memory_budget: 32MiB":         0,
		"synthetic_trial_percent: 2026-01-02": 0,
	} {
		func() {
			defer server.Config.PushSimpleResource("proxy.yml", []byte(value+"\n"))()
			share := newProxyTrialShare(trialShareTestSettings(from), from.Add(-24*time.Hour))
			if percent := share.percent(from); percent != want {
				t.Errorf("%q gives %d percent, want %d", value, percent, want)
			}
		}()
	}
}

// Devices are drawn from the first hour the release names until the last, on a
// process that is old enough, whatever the config says.
func TestProxyTrialShareKeepsTheReleasesHours(t *testing.T) {
	defer server.Config.PushSimpleResource("proxy.yml", []byte("synthetic_trial_percent: 20\n"))()
	from := time.Unix(1700000000, 0)
	until := from.Add(10 * time.Hour)
	old := from.Add(-24 * time.Hour)
	restart := from.Add(3 * time.Hour)
	for _, test := range []struct {
		name         string
		processStart time.Time
		now          time.Time
		want         int
	}{
		{"before the first hour", old, from.Add(-time.Nanosecond), 0},
		{"at the first hour", old, from, 20},
		{"before the last", old, until.Add(-time.Nanosecond), 20},
		{"at the last", old, until, 0},
		{"long after", old, until.Add(1000 * time.Hour), 0},
		{"a process that just started", restart, restart, 0},
		{"a process too young by a moment", restart, restart.Add(2*time.Hour - time.Nanosecond), 0},
		{"a process just old enough", restart, restart.Add(2 * time.Hour), 20},
		{"a process old enough only after the end", until.Add(-time.Hour), until.Add(time.Hour), 0},
	} {
		share := newProxyTrialShare(trialShareTestSettings(from), test.processStart)
		if percent := share.percent(test.now); percent != test.want {
			t.Errorf("%s: %d percent, want %d", test.name, percent, test.want)
		}
	}
}

// A running process follows the config within the read interval, down and to
// nothing, and does not read it for every device in between.
func TestProxyTrialShareFollowsTheConfigWhileTheProcessRuns(t *testing.T) {
	from := time.Unix(1700000000, 0)
	share := newProxyTrialShare(trialShareTestSettings(from), from.Add(-24*time.Hour))
	pop := server.Config.PushSimpleResource("proxy.yml", []byte("synthetic_trial_percent: 20\n"))
	if percent := share.percent(from); percent != 20 {
		t.Fatalf("%d percent, want 20", percent)
	}
	pop()

	pop = server.Config.PushSimpleResource("proxy.yml", []byte("synthetic_trial_percent: 4\n"))
	if percent := share.percent(from.Add(59 * time.Second)); percent != 20 {
		t.Errorf("%d percent within the read interval, want the 20 that were read", percent)
	}
	if percent := share.percent(from.Add(time.Minute)); percent != 4 {
		t.Errorf("%d percent once the entry was read again, want 4", percent)
	}
	pop()

	defer server.Config.PushSimpleResource("proxy.yml", []byte("device_memory_budget: 32MiB\n"))()
	if percent := share.percent(from.Add(2 * time.Minute)); percent != 0 {
		t.Errorf("%d percent without the entry, want none", percent)
	}
}

// A clock that is set back does not keep an entry in force for longer than the
// read interval.
func TestProxyTrialShareReadsAgainWhenTheClockGoesBack(t *testing.T) {
	from := time.Unix(1700000000, 0)
	share := newProxyTrialShare(trialShareTestSettings(from), from.Add(-24*time.Hour))
	func() {
		defer server.Config.PushSimpleResource("proxy.yml", []byte("synthetic_trial_percent: 20\n"))()
		share.percent(from.Add(5 * time.Hour))
	}()
	defer server.Config.PushSimpleResource("proxy.yml", []byte("synthetic_trial_percent: 0\n"))()
	if percent := share.percent(from.Add(time.Hour)); percent != 0 {
		t.Errorf("%d percent after the clock went back, want the entry's none", percent)
	}
}
