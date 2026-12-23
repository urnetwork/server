package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The addresses of one synthetic day by class, day 0 being now.
type residentialShareFixture struct {
	day   string
	class string
	keys  string
	// how long before the run the sample was evaluated
	age time.Duration
}

// The current addresses, and the same usual addresses on each earlier day.
func residentialShareFixtures(residential float64, other float64, usualResidential float64, usualOther float64, usualDays int) []residentialShareFixture {
	fixtures := []residentialShareFixture{}
	add := func(day int, residential float64, other float64) {
		if 0 < residential {
			// the gauge has no residential series while no address is one
			fixtures = append(fixtures, residentialShareFixture{day: strconv.Itoa(day), class: "residential", keys: fmt.Sprintf("%g", residential)})
		}
		fixtures = append(fixtures, residentialShareFixture{day: strconv.Itoa(day), class: "other", keys: fmt.Sprintf("%g", other)})
	}
	add(0, residential, other)
	for day := 1; day <= usualDays; day++ {
		add(day, usualResidential, usualOther)
	}
	return fixtures
}

// Runs the registered signal over a Mimir vector, checking the query it sends.
func runResidentialShareFixtures(t *testing.T, fixtures []residentialShareFixture) Alerts {
	t.Helper()
	now := time.Date(2026, 12, 23, 7, 30, 0, 0, time.UTC)
	result := []map[string]any{}
	for _, fixture := range fixtures {
		result = append(result, map[string]any{
			"metric": map[string]string{"monitor_day": fixture.day, "class": fixture.class},
			"value":  []any{float64(now.Add(-fixture.age).Unix()), fixture.keys},
		})
	}
	payload, err := json.Marshal(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "vector", "result": result},
	})
	if err != nil {
		t.Fatal(err)
	}
	source := &syntheticSource{hostFn: func(host HostSettings, command string) (string, error) {
		for _, want := range []string{
			"urnetwork_proxy_unique_exit_supply_class_keys",
			"urnetwork_proxy_unique_exit_supply_class_snapshot_timestamp_seconds",
			"%22synthetic%22",
			"offset+1d",
			"offset+7d",
			"%3C+1500",
		} {
			if !strings.Contains(command, want) {
				return "", fmt.Errorf("residential share query missing %q: %s", want, command)
			}
		}
		if strings.Contains(command, "offset+8d") {
			return "", fmt.Errorf("residential share query reads more than 7 earlier days: %s", command)
		}
		return string(payload), nil
	}}
	settings := syntheticSettings(source)
	settings.Now = func() time.Time { return now }
	settings.Hosts = append(settings.Hosts, HostSettings{Name: "metrics-1", Roles: []string{"services"}})
	signals, err := IncludeSignals(NewSignals(), "residential-share")
	if err != nil {
		t.Fatal(err)
	}
	alerts, err := signals[0].Run(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

// The usual share, one that rose, and one at three quarters of the usual are
// healthy, and so is a share that holds while both classes shrink: the size
// of the pool is §2.9f's.
func TestResidentialShareSignalSyntheticHealthy(t *testing.T) {
	for name, fixtures := range map[string][]residentialShareFixture{
		"usual":                     residentialShareFixtures(3000, 17000, 3000, 17000, 7),
		"risen":                     residentialShareFixtures(5000, 20000, 3000, 17000, 7),
		"three quarters of usual":   residentialShareFixtures(1500, 8500, 2000, 8000, 7),
		"both classes at a quarter": residentialShareFixtures(750, 4250, 3000, 17000, 7),
		"three earlier days":        residentialShareFixtures(3000, 17000, 3000, 17000, 3),
		"never any residential":     residentialShareFixtures(0, 17000, 0, 17000, 7),
	} {
		if alerts := runResidentialShareFixtures(t, fixtures); len(alerts) != 0 {
			t.Errorf("%s alerted: %+v", name, alerts)
		}
	}
}

// The share falls because residential addresses went missing, because their
// class was lost, because every one is gone, or because many others joined.
// The warning gives both counts beside their usual values, which tell the
// cases apart.
func TestResidentialShareSignalSyntheticLow(t *testing.T) {
	for _, c := range []struct {
		name     string
		fixtures []residentialShareFixture
		want     []string
	}{
		{
			name:     "residential addresses missing",
			fixtures: residentialShareFixtures(1200, 17000, 3000, 17000, 7),
			want: []string{
				"6.6% of the provider egress addresses are residential, usually 15.0% at this hour",
				"residential_addresses=1200 usual_residential_addresses=3000 other_addresses=17000 usual_other_addresses=17000 usual_days=7",
			},
		},
		{
			name:     "their class lost",
			fixtures: residentialShareFixtures(1000, 19000, 3000, 17000, 7),
			want:     []string{"residential_addresses=1000 usual_residential_addresses=3000 other_addresses=19000 usual_other_addresses=17000"},
		},
		{
			name:     "none left, so no series",
			fixtures: residentialShareFixtures(0, 20000, 3000, 17000, 7),
			want:     []string{"0.0% of the provider egress addresses are residential", "residential_addresses=0 "},
		},
		{
			name:     "many others joined",
			fixtures: residentialShareFixtures(3000, 27000, 3000, 17000, 7),
			want:     []string{"residential_addresses=3000 usual_residential_addresses=3000 other_addresses=27000 usual_other_addresses=17000"},
		},
	} {
		alerts := runResidentialShareFixtures(t, c.fixtures)
		alert := requireAlertClass(t, alerts, "provider-residential-share-low")
		if len(alerts) != 1 || alert.SignalNumber != "2.9g" || alert.SignalKey != "residential-share" || alert.Severity != SeverityWarn || alert.Sustain != 2 {
			t.Fatalf("%s: wrong alert identity: %+v", c.name, alerts)
		}
		for _, want := range append(c.want, "SIGNALS.md §2.9g") {
			if !strings.Contains(alert.Markdown(), want) {
				t.Errorf("%s: the alert does not say %q:\n%s", c.name, want, alert.Markdown())
			}
		}
	}
}

// Earlier days as low as today do not hide a fall while most days were not.
func TestResidentialShareSignalUsualIsTheMedianDay(t *testing.T) {
	fixtures := residentialShareFixtures(1000, 19000, 3000, 17000, 7)
	for i := range fixtures {
		if fixtures[i].class == "residential" && (fixtures[i].day == "1" || fixtures[i].day == "2" || fixtures[i].day == "3") {
			fixtures[i].keys = "1000"
		}
	}
	requireAlertClass(t, runResidentialShareFixtures(t, fixtures), "provider-residential-share-low")
}

// A frame without a current count, with too few earlier days or with samples
// that cannot be read is unknown, and never a healthy or a low share.
func TestResidentialShareSignalUnobservable(t *testing.T) {
	usual := func() []residentialShareFixture { return residentialShareFixtures(3000, 17000, 3000, 17000, 7) }
	with := func(change func(fixture *residentialShareFixture)) []residentialShareFixture {
		fixtures := usual()
		change(&fixtures[0])
		return fixtures
	}
	for _, c := range []struct {
		name     string
		fixtures []residentialShareFixture
		reason   string
	}{
		{"no series", nil, "no_current_count"},
		{"no fresh snapshot now", usual()[2:], "no_current_count"},
		{"residential without other", append(usual()[:1:1], usual()[2:]...), "no_current_count"},
		{"a pool too small for a share", residentialShareFixtures(10, 900, 3000, 17000, 7), "no_current_count"},
		{"two earlier days", residentialShareFixtures(100, 17000, 3000, 17000, 2), "too_few_earlier_days"},
		{"earlier days too small for a share", residentialShareFixtures(100, 17000, 100, 100, 7), "too_few_earlier_days"},
		{"a repeated series", append(usual(), usual()[0]), "duplicate_series"},
		{"a repeated day in another spelling", append(usual(), residentialShareFixture{day: "00", class: "other", keys: "17000"}), "duplicate_series"},
		{"a day outside the query", with(func(fixture *residentialShareFixture) { fixture.day = "8" }), "unknown_day"},
		{"no day", with(func(fixture *residentialShareFixture) { fixture.day = "" }), "unknown_day"},
		{"another class", with(func(fixture *residentialShareFixture) { fixture.class = "synthetic" }), "unknown_class"},
		{"a negative count", with(func(fixture *residentialShareFixture) { fixture.keys = "-1" }), "invalid_or_stale_metric"},
		{"not a number", with(func(fixture *residentialShareFixture) { fixture.keys = "NaN" }), "invalid_or_stale_metric"},
		{"an old evaluation", with(func(fixture *residentialShareFixture) { fixture.age = 6 * time.Minute }), "invalid_or_stale_metric"},
		{"an evaluation ahead", with(func(fixture *residentialShareFixture) { fixture.age = -time.Minute }), "invalid_or_stale_metric"},
	} {
		alerts := runResidentialShareFixtures(t, c.fixtures)
		alert := requireAlertClass(t, alerts, "provider-residential-share-unobservable")
		if len(alerts) != 1 || alert.Sustain != 2 || !strings.Contains(alert.Markdown(), "visibility_reason="+c.reason+" ") {
			t.Errorf("%s: want only %s:\n%+v", c.name, c.reason, alerts)
		}
	}
}

// A failed or incomplete answer stays an error.
func TestResidentialShareSignalQueryErrorsRemainErrors(t *testing.T) {
	for name, answer := range map[string]string{
		"malformed":  "{",
		"not vector": `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		"incomplete": `{"status":"success","warnings":["synthetic"],"data":{"resultType":"vector","result":[]}}`,
		"failed":     `{"status":"error","error":"synthetic"}`,
	} {
		settings := syntheticSettings(&syntheticSource{hostFn: func(HostSettings, string) (string, error) { return answer, nil }})
		settings.Hosts = append(settings.Hosts, HostSettings{Name: "metrics-1", Roles: []string{"services"}})
		if alerts, err := NewResidentialShareSignal().Run(context.Background(), settings); err == nil || len(alerts) != 0 {
			t.Errorf("%s did not remain an error: %+v", name, alerts)
		}
	}
	if _, err := NewResidentialShareSignal().Run(context.Background(), syntheticSettings(&syntheticSource{})); err == nil {
		t.Error("an inventory without a services host did not remain an error")
	}
}
