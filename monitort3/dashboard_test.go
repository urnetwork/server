package monitort3

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

// The inference dashboard is read whole with its environment's name in every query, and a panel the test leaves out,
// one the dashboard has not, a variable without a value and a missing promtool are each named.
func TestT3DashboardPanels(t *testing.T) {
	dashboard, err := NewT3Dashboard("inference.json", &T3DashboardSettings{Promtool: t.TempDir() + "/promtool", PromtoolVersion: "3.5.0", Variables: map[string]string{"env": "synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int][]*sidecartest.PromtoolSample{}
	for i, panel := range dashboard.Panels() {
		if panel.Id != i+1 || !strings.Contains(panel.Expr, `env="synthetic"`) || strings.Contains(panel.Expr, "$") {
			t.Errorf("panel %d of %q reads %s", panel.Id, panel.Title, panel.Expr)
		}
		want[panel.Id] = nil
	}
	if len(want) != 9 {
		t.Fatalf("%d panels", len(want))
	}
	if err := dashboard.Check(t.Context(), nil, time.Minute, time.Hour, want); !errors.Is(err, ErrT3DashboardPromtool) {
		t.Errorf("without a promtool: %v", err)
	}
	want[10] = nil
	if err := dashboard.Check(t.Context(), nil, time.Minute, time.Hour, want); !errors.Is(err, ErrT3DashboardPanels) {
		t.Errorf("a panel the dashboard has not: %v", err)
	}
	delete(want, 9)
	if err := dashboard.Check(t.Context(), nil, time.Minute, time.Hour, want); !errors.Is(err, ErrT3DashboardPanels) {
		t.Errorf("a panel nothing is said of: %v", err)
	}
	if _, err := NewT3Dashboard("inference.json", &T3DashboardSettings{}); !errors.Is(err, ErrT3DashboardUnserved) {
		t.Errorf("a variable without a value: %v", err)
	}
}
