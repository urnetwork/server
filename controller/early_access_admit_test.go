// Test the UTC scheduling boundary and fail-closed path without a wall clock.
package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/model"
)

// A delayed task from yesterday cannot make up a missed day.
func TestEarlyAccessAdmitSchedule(t *testing.T) {
	config, err := model.ParseEarlyAccessConfig([]byte(`programs:
  sidecar: {mode: dry_run, run_at_utc: "15:00"}
  later: {mode: dry_run, run_at_utc: "18:00"}`), model.DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	defer model.Testing_SetEarlyAccessConfig(config)()
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	if !nextEarlyAccessAdmitAt(at.Add(-time.Second)).Equal(at) ||
		!nextEarlyAccessAdmitAt(at).Equal(at.Add(3*time.Hour)) ||
		!nextEarlyAccessAdmitAt(at.Add(3*time.Hour)).Equal(at.AddDate(0, 0, 1)) {
		t.Fatal("wrong next UTC run")
	}
	result, err := earlyAccessAdmitAt(&EarlyAccessAdmitArgs{At: at}, nil, at.AddDate(0, 0, 1))
	if err != nil || len(result.Runs) != 0 {
		t.Fatalf("missed day result %+v, %v", result, err)
	}
	defer model.Testing_SetEarlyAccessConfig(&model.EarlyAccessConfig{})()
	if !nextEarlyAccessAdmitAt(at).IsZero() {
		t.Fatal("absent config scheduled work")
	}
}
