package monitort3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/grafana"
)

var (
	// No promtool of the pinned version where the settings say.
	ErrT3DashboardPromtool = errors.New("t3 dashboard: the pinned promtool is not there")
	// A panel with several queries, or a query with a variable the test gave no value.
	ErrT3DashboardUnserved = errors.New("t3 dashboard: a panel this reader does not serve")
	// A panel the test expects nothing of, or one it expects that the dashboard has not.
	ErrT3DashboardPanels = errors.New("t3 dashboard: the panels are not those the test names")
	// A panel that shows something else.
	ErrT3DashboardShows = errors.New("t3 dashboard: the panels show something else")
)

// Names the pinned promtool, as the dashboards' own tests find it (grafana/promtool.sh).
const T3PromtoolVariable = "URNETWORK_PROMTOOL"

type T3DashboardSettings struct {
	// The pinned promtool's path, "" for a machine without one.
	Promtool string
	// What it answers for its version, the one grafana/promtool.sh pins.
	PromtoolVersion string
	// What the panels' variables stand for, by name.
	Variables map[string]string
}

func DefaultT3DashboardSettings() *T3DashboardSettings {
	return &T3DashboardSettings{
		Promtool:        os.Getenv(T3PromtoolVariable),
		PromtoolVersion: "3.5.0",
		Variables:       map[string]string{"env": "synthetic"},
	}
}

// One panel's query, its variables given their values.
type T3DashboardPanel struct {
	Id     int
	Title  string
	Legend string
	Expr   string
}

// One of the dashboards grafana.LoadDefaults uploads, its own expressions evaluated by the pinned promtool.
type T3Dashboard struct {
	settings *T3DashboardSettings
	panels   []*T3DashboardPanel
}

// The dashboard of one file, such as inference.json. nil settings takes the defaults.
func NewT3Dashboard(name string, settings *T3DashboardSettings) (*T3Dashboard, error) {
	if settings == nil {
		settings = DefaultT3DashboardSettings()
	}
	encoded, err := grafana.DefaultDashboard(name)
	if err != nil {
		return nil, err
	}
	dashboard := struct {
		Panels []struct {
			Id      int
			Title   string
			Targets []struct {
				Expr         string
				LegendFormat string
			}
		}
	}{}
	if err := json.Unmarshal(encoded, &dashboard); err != nil {
		return nil, err
	}
	self := &T3Dashboard{settings: settings}
	for _, panel := range dashboard.Panels {
		if len(panel.Targets) == 0 {
			// a row's title
			continue
		}
		if len(panel.Targets) != 1 {
			return nil, fmt.Errorf("%w: panel %d has %d queries", ErrT3DashboardUnserved, panel.Id, len(panel.Targets))
		}
		expr := panel.Targets[0].Expr
		for _, name := range slices.Sorted(maps.Keys(settings.Variables)) {
			expr = strings.ReplaceAll(expr, "$"+name, settings.Variables[name])
		}
		if strings.Contains(expr, "$") {
			return nil, fmt.Errorf("%w: panel %d reads a variable with no value", ErrT3DashboardUnserved, panel.Id)
		}
		self.panels = append(self.panels, &T3DashboardPanel{Id: panel.Id, Title: panel.Title, Legend: panel.Targets[0].LegendFormat, Expr: expr})
	}
	return self, nil
}

// Every panel that reads a metric, in the dashboard's order.
func (self *T3Dashboard) Panels() []*T3DashboardPanel {
	return slices.Clone(self.panels)
}

// The promtool test file that passes when, at a time past the series' start, each panel shows exactly the samples want
// gives its id, and want names every panel. series are a MetricsHistory's, sampled each interval.
func (self *T3Dashboard) TestFile(series []*sidecartest.PromtoolSeries, interval time.Duration, at time.Duration, want map[int][]*sidecartest.PromtoolSample) ([]byte, error) {
	expressions := []*sidecartest.PromtoolExpression{}
	for _, panel := range self.panels {
		samples, ok := want[panel.Id]
		if !ok {
			return nil, fmt.Errorf("%w: nothing is said of panel %d", ErrT3DashboardPanels, panel.Id)
		}
		expressions = append(expressions, &sidecartest.PromtoolExpression{Expr: panel.Expr, EvalTime: sidecartest.PromtoolDuration(at), Samples: samples})
	}
	if len(want) != len(self.panels) {
		return nil, fmt.Errorf("%w: %d are expected of %d", ErrT3DashboardPanels, len(want), len(self.panels))
	}
	return json.Marshal(sidecartest.NewPromtoolTestFile(interval, series, expressions...))
}

// nil when the pinned promtool passes TestFile's.
func (self *T3Dashboard) Check(ctx context.Context, series []*sidecartest.PromtoolSeries, interval time.Duration, at time.Duration, want map[int][]*sidecartest.PromtoolSample) error {
	encoded, err := self.TestFile(series, interval, at, want)
	if err != nil {
		return err
	}
	version, err := exec.CommandContext(ctx, self.settings.Promtool, "--version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(version), "promtool, version "+self.settings.PromtoolVersion+" ") {
		return fmt.Errorf("%w: %s names %q", ErrT3DashboardPromtool, T3PromtoolVariable, self.settings.Promtool)
	}
	folder, err := os.MkdirTemp("", "t3-dashboard-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(folder)
	path := filepath.Join(folder, "panels.yml")
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		return err
	}
	if output, err := exec.CommandContext(ctx, self.settings.Promtool, "test", "rules", path).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %w\n%s", ErrT3DashboardShows, err, output)
	}
	return nil
}
