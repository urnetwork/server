package model

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// However many sites the lists hold, a judgement reads each day of a tally once,
// for the sites that need it, and only days that some site's window or the recent
// days need. Each site's sums hold its own days.
func TestCountrySiteEvidenceReadsEachDayOnce(t *testing.T) {
	day := func(day int) time.Time { return time.Date(2026, time.December, day, 0, 0, 0, 0, time.UTC) }
	recentStart := day(26)
	key := func(name string) ProviderEgressCountrySiteKey {
		return ProviderEgressCountrySiteKey{Name: name, CountryCode: "de"}
	}
	starts := map[ProviderEgressCountrySiteKey]time.Time{
		// the hour of a start does not matter, only its day
		key("whole-window"): day(20).Add(13 * time.Hour), key("late"): day(25), key("after-the-recent-start"): day(27), key("scored"): day(24),
	}
	for i := range 60 {
		starts[key(fmt.Sprintf("site-%d", i))] = day(20)
	}
	scored := map[ProviderEgressCountrySiteKey]bool{key("scored"): true}
	networkId := server.NewId()
	reads := map[string]map[time.Time]int{}
	evidence := sumProviderEgressCountryTallyDays(starts, scored, recentStart, func(tallyTable string, readDay time.Time, keys []ProviderEgressCountrySiteKey) []providerEgressCountryTallyDayEvidence {
		if reads[tallyTable] == nil {
			reads[tallyTable] = map[time.Time]int{}
		}
		reads[tallyTable][readDay]++
		days := []providerEgressCountryTallyDayEvidence{}
		for i, readKey := range keys {
			if readDay.Before(starts[readKey].Truncate(24*time.Hour)) && readDay.Before(recentStart) {
				t.Errorf("%s was read for %s, which starts %s", readDay, readKey, starts[readKey])
			}
			if scored[readKey] != (tallyTable == providerEgressCountryScoredTallyTable) {
				t.Errorf("%s was read in %s", readKey, tallyTable)
			}
			// a day has as many providers as its date, but the last one two
			providers := readDay.Day()
			if readDay.Equal(day(27)) {
				providers = 2
			}
			days = append(days, providerEgressCountryTallyDayEvidence{site: i, networkId: networkId, pairedLoads: 10, pairedOk: 7, expectedOk: 7.5, providers: providers})
		}
		return days
	})
	for tallyTable, first := range map[string]int{providerEgressCountryTrialTallyTable: 20, providerEgressCountryScoredTallyTable: 24} {
		if len(reads[tallyTable]) != 27-first+1 {
			t.Errorf("%s was read for %d days, want the %d from %s", tallyTable, len(reads[tallyTable]), 27-first+1, day(first))
		}
		for readDay, count := range reads[tallyTable] {
			if count != 1 {
				t.Errorf("%s was read %d times for %s", tallyTable, count, readDay)
			}
		}
	}
	for _, c := range []struct {
		name            string
		days, providers int
	}{
		{"whole-window", 8, 26}, {"site-59", 8, 26}, {"late", 3, 26}, {"after-the-recent-start", 1, 2}, {"scored", 4, 26},
	} {
		networks := evidence[key(c.name)]
		want := ProviderEgressCountrySiteNetworkEvidence{
			NetworkId: networkId, PairedLoads: 10 * c.days, PairedOk: 7 * c.days, ExpectedOk: 7.5 * float64(c.days), Providers: c.providers,
			RecentPairedLoads: 20, RecentPairedOk: 14, RecentExpectedOk: 15,
		}
		if len(networks) != 1 || networks[0] != want {
			t.Errorf("%s: %+v, want %+v", c.name, networks, want)
		}
	}

	// a day that cannot be read ends the whole read
	raised := func() (raised any) {
		defer func() { raised = recover() }()
		sumProviderEgressCountryTallyDays(starts, scored, recentStart, func(tallyTable string, readDay time.Time, keys []ProviderEgressCountrySiteKey) []providerEgressCountryTallyDayEvidence {
			if readDay.Equal(day(25)) {
				panic("synthetic")
			}
			return nil
		})
		return nil
	}()
	if raised != "synthetic" {
		t.Errorf("a failed day raised %v", raised)
	}
}
