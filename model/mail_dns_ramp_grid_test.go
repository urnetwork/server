package model

import (
	"fmt"
	"testing"
	"time"
)

// One input of the ramp, written out only when it fails.
type mailDmarcRampCase struct {
	own    string
	step   string
	age    int
	window mailDmarcWindow
}

// The input in words, for the failure that names it.
func (self mailDmarcRampCase) String() string {
	return fmt.Sprintf("from %q at %q, day %d, %d reporters on %d days, %d of %d messages failing",
		self.own, self.step, self.age, self.window.reporters, self.window.days, self.window.failingCount, self.window.messages)
}

// Whatever a Team's own policy says and whatever a run of its reports looks like, a step of Manage for me never writes a
// p, sp or np below the one before it or the one the Team chose, and only a full window of clean reports, thirty days
// after the last step, writes anything at all. Every limit is tried on both of its sides.
func TestMailDnsDmarcRampNeverWeakensAPolicy(t *testing.T) {
	limits := DefaultMailDnsSettings()
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	const report = "mailto:token@rpt.example"
	tags := []string{"p", "sp", "np"}
	levels := func(value string) [3]int {
		t.Helper()
		policy, err := parseMailDmarcPolicy(value)
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		levels := [3]int{}
		for i, tag := range tags {
			levels[i] = mailDmarcLevel(policy.effective(tag))
		}
		return levels
	}

	owns := []string{""}
	policies := []string{"none", "quarantine", "reject"}
	for _, p := range policies {
		for _, sp := range append([]string{""}, policies...) {
			for _, np := range append([]string{""}, policies...) {
				for _, pct := range []string{"", "50", "100"} {
					own := "v=DMARC1; p=" + p
					for _, tag := range [][2]string{{"sp", sp}, {"np", np}, {"pct", pct}} {
						if tag[1] != "" {
							own += "; " + tag[0] + "=" + tag[1]
						}
					}
					owns = append(owns, own)
				}
			}
		}
	}

	type month struct {
		window mailDmarcWindow
		age    int
		clean  bool
	}
	months := []*month{}
	for _, age := range []int{0, limits.PolicyStepDays - 1, limits.PolicyStepDays, limits.PolicyStepDays + 1} {
		for _, days := range []int{0, limits.ReportMinDays - 1, limits.ReportMinDays, limits.ReportWindowDays} {
			for _, reporters := range []int{0, limits.ReportMinSources - 1, limits.ReportMinSources} {
				for _, messages := range []int64{0, limits.ReportMinMessages - 1, limits.ReportMinMessages, 2000, 2001} {
					for _, failing := range []int64{0, limits.ReportMinFailures - 1, limits.ReportMinFailures, limits.ReportMinFailures + 1, messages} {
						if messages < failing {
							continue
						}
						enough := limits.ReportMinDays <= days && limits.ReportMinSources <= reporters && limits.ReportMinMessages <= messages
						holds := limits.ReportMinFailures <= failing && messages <= failing*limits.ReportFailureDenominator
						months = append(months, &month{
							window: mailDmarcWindow{days: days, reporters: reporters, messages: messages, failingCount: failing, failingPrefix: "203.0.113.0/24"},
							age:    age, clean: limits.PolicyStepDays <= age && enough && !holds,
						})
					}
				}
			}
		}
	}

	stepCount := 0
	for _, own := range owns {
		floor := levels(own)
		step, _, err := managedMailDmarcPolicy(own, own, report)
		if err != nil {
			t.Fatalf("Manage for me from %q: %v", own, err)
		}
		// at most a test mode, then quarantine, then reject
		for range 4 {
			before := levels(step)
			clean := step
			for _, month := range months {
				next, hold, err := month.window.next(step, now.AddDate(0, 0, -month.age), now)
				what := mailDmarcRampCase{own: own, step: step, age: month.age, window: month.window}
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				if !month.clean {
					if next != step {
						t.Fatalf("%s: stepped to %q", what, next)
					}
					continue
				}
				if hold != "" {
					t.Fatalf("%s: a clean month holds at %q", what, hold)
				}
				kept, served, err := managedMailDmarcPolicy(next, own, report)
				if err != nil {
					t.Fatalf("%s: %q: %v", what, next, err)
				}
				for _, written := range []string{next, kept, served} {
					after := levels(written)
					for i, tag := range tags {
						if after[i] < before[i] || after[i] < floor[i] {
							t.Fatalf("%s: %s fell in %q", what, tag, written)
						}
					}
				}
				clean = next
				stepCount++
			}
			step = clean
		}
		if end := levels(step); end != levels("v=DMARC1; p=reject") {
			t.Fatalf("from %q clean months end at %q", own, step)
		}
	}
	if stepCount == 0 {
		t.Fatal("no month was clean")
	}
}
